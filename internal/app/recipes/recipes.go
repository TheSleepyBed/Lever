// Package recipes is the application layer for workflow recipes
// （配方）: validation/secret-stripping, the saved-recipe library
// (dataDir/recipes.json), zip batch import/export, and registering
// bundled custom-node definitions for owner review. The api layer
// only decodes requests and writes responses; status-code mapping
// of the typed errors below stays there.
package recipes

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"lever/internal/app/customnodes"
	"lever/internal/infrastructure/jsonstore"
	"lever/internal/observability/obs"
	"lever/internal/workflow/customnode"
)

// Service is the recipe use-case set over one dataDir. CustomNodes
// registers bundled definitions; Metrics/Log may be nil.
type Service struct {
	DataDir     string
	CustomNodes *customnodes.Service
	Metrics     *obs.Metrics
	Log         obs.Logger
}

func (s *Service) inc(name string, labels map[string]string) {
	if s.Metrics != nil {
		s.Metrics.Inc(name, labels)
	}
}

func (s *Service) logInfo(event string, kv ...any) {
	if s.Log != nil {
		s.Log.Info(event, kv...)
	}
}

// StoreError wraps a library load/save failure (api: 500).
type StoreError struct{ Err error }

func (e *StoreError) Error() string { return e.Err.Error() }
func (e *StoreError) Unwrap() error { return e.Err }

// LibraryFullError: the saved-recipe library is at capacity
// (api: 409). Msg is the exact user-facing text.
type LibraryFullError struct{ Msg string }

func (e *LibraryFullError) Error() string { return e.Msg }

// ErrNotFound: no saved recipe with that id (api: 404).
var ErrNotFound = errors.New("配方不存在")

// ErrNoSelection: export-zip with no ids selected (api: 400).
var ErrNoSelection = errors.New("请先勾选要导出的工作流")

// ErrExportNoneFound: none of the selected ids exist (api: 404).
var ErrExportNoneFound = errors.New("所选配方不存在")

func libraryFull() error {
	return &LibraryFullError{Msg: fmt.Sprintf(
		"配方库已满（上限 %d 条），请先删除旧配方", MaxSaved)}
}

// Saved recipe library （已保存配方库）: named recipes persisted in
// dataDir/recipes.json so the canvas can save / reopen / rename /
// duplicate / delete them across restarts. What is stored is the
// cleaned preview produced by Validate (secrets and
// runtime-reserved fields already stripped) — never the raw upload.
// Importing a file into the library is just the frontend calling
// POST /api/recipes after the import preview; the import flow
// itself is unchanged and still persists nothing.

const (
	// FileName is the library file inside dataDir.
	FileName = "recipes.json"
	// MaxSaved caps the library size.
	MaxSaved = 200
	// MaxNameRunes caps a recipe name's length.
	MaxNameRunes = 120
)

// Lock serializes every load-modify-save of the library
// via the jsonstore per-path lock, so two Server instances on
// the same dataDir in one process cannot interleave writes
// either. A single daemon owns dataDir; cross-process locking
// is out of scope, same as auth.json / model-settings.json.
func Lock(dataDir string) func() {
	return jsonstore.Lock(filepath.Join(dataDir, FileName))
}

type Saved struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	Preview   *Preview  `json:"preview"`
}

type recipesFile struct {
	Version int      `json:"version"`
	Recipes []*Saved `json:"recipes"`
}

// Load reads the library. A missing file is an empty
// library; a corrupt file is an error and is never silently
// cleared or overwritten (callers surface the error instead).
func Load(dataDir string) ([]*Saved, error) {
	var f recipesFile
	if err := jsonstore.Read(filepath.Join(dataDir, FileName), &f); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []*Saved{}, nil
		}
		var de *jsonstore.DecodeError
		if errors.As(err, &de) {
			return nil, fmt.Errorf("配方库文件 %s 已损坏（%v），未自动清空，请检查或移走该文件", FileName, de.Err)
		}
		return nil, fmt.Errorf("读取配方库失败：%w", err)
	}
	if f.Recipes == nil {
		f.Recipes = []*Saved{}
	}
	seen := map[string]bool{}
	for _, e := range f.Recipes {
		if e == nil || e.ID == "" || e.Preview == nil || seen[e.ID] {
			return nil, fmt.Errorf("配方库文件 %s 已损坏（条目缺 id/preview 或 id 重复），未自动清空", FileName)
		}
		seen[e.ID] = true
		if e.Preview.Nodes == nil {
			e.Preview.Nodes = []map[string]any{}
		}
		if e.Preview.Edges == nil {
			e.Preview.Edges = []map[string]any{}
		}
	}
	return f.Recipes, nil
}

// Save atomically persists the library (jsonstore:
// tmp file + fsync + rename, 0600) so a crash mid-write cannot
// truncate it.
func Save(dataDir string, recipes []*Saved) error {
	if recipes == nil {
		recipes = []*Saved{}
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	return jsonstore.Write(filepath.Join(dataDir, FileName),
		recipesFile{Version: 1, Recipes: recipes}, jsonstore.IndentedNewline)
}

// meta is the list/rename shape; full adds the stored preview.
func (e *Saved) Meta() map[string]any {
	return map[string]any{
		"id": e.ID, "name": e.Name,
		"node_count": len(e.Preview.Nodes),
		"edge_count": len(e.Preview.Edges),
		"created_at": e.CreatedAt.UTC().Format(time.RFC3339),
		"updated_at": e.UpdatedAt.UTC().Format(time.RFC3339),
	}
}

func (e *Saved) Full() map[string]any {
	m := e.Meta()
	m["preview"] = e.Preview
	return m
}

func Find(recipes []*Saved, id string) (int, *Saved) {
	for i, e := range recipes {
		if e.ID == id {
			return i, e
		}
	}
	return -1, nil
}

// sortRecipes orders by updated_at descending (newest first),
// with deterministic tie-breaks.
func sortRecipes(recipes []*Saved) {
	sort.SliceStable(recipes, func(i, j int) bool {
		a, b := recipes[i], recipes[j]
		if !a.UpdatedAt.Equal(b.UpdatedAt) {
			return a.UpdatedAt.After(b.UpdatedAt)
		}
		if !a.CreatedAt.Equal(b.CreatedAt) {
			return a.CreatedAt.After(b.CreatedAt)
		}
		return a.ID < b.ID
	})
}

// nextRecipeTime returns a timestamp strictly after every existing
// entry's updated_at, so list order always matches operation
// recency even for operations inside the same millisecond.
func nextRecipeTime(recipes []*Saved) time.Time {
	now := time.Now().UTC()
	for _, e := range recipes {
		if !now.After(e.UpdatedAt) {
			now = e.UpdatedAt.Add(time.Millisecond)
		}
	}
	return now
}

func touchRecipe(recipes []*Saved, e *Saved) {
	e.UpdatedAt = nextRecipeTime(recipes)
}

// newRecipeID returns an unguessable random id (128-bit).
func newRecipeID(recipes []*Saved) (string, error) {
	taken := map[string]bool{}
	for _, e := range recipes {
		taken[e.ID] = true
	}
	for i := 0; i < 8; i++ {
		buf := make([]byte, 16)
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		id := "rcp_" + hex.EncodeToString(buf)
		if !taken[id] {
			return id, nil
		}
	}
	return "", errors.New("生成配方 id 失败")
}

// CleanName trims and enforces non-empty + length cap.
func CleanName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", &Error{"recipe_name_required", "配方名称不能为空"}
	}
	if utf8.RuneCountInString(name) > MaxNameRunes {
		return "", &Error{"recipe_name_too_long",
			fmt.Sprintf("配方名称超过 %d 字上限", MaxNameRunes)}
	}
	return name, nil
}

// ResolveName: explicit name wins, else the recipe's own
// name (preview.name); still empty is rejected.
func ResolveName(requested string, preview *Preview) (string, error) {
	if strings.TrimSpace(requested) == "" {
		requested = preview.Name
	}
	return CleanName(requested)
}

// sanitizePreviewForStorage closes the one gap in Validate:
// dependencies are copied verbatim there, so strip secret/reserved
// keys from them here before anything reaches disk. Nodes/edges
// are already rebuilt from cleaned values by Validate.
func sanitizePreviewForStorage(p *Preview) {
	if len(p.Dependencies) == 0 {
		return
	}
	var extra []string
	if deps, ok := stripRecipeValue(p.Dependencies, "dependencies", &extra).([]any); ok {
		p.Dependencies = deps
	}
	if len(extra) > 0 {
		p.Stripped = append(p.Stripped, extra...)
		sort.Strings(p.Stripped)
	}
}

// duplicateRecipeName: "<name> 副本", then "<name> 副本 2", 3, ...
// until free. The base is truncated if needed to stay within the
// name length cap.
func duplicateRecipeName(base string, recipes []*Saved) string {
	taken := map[string]bool{}
	for _, e := range recipes {
		taken[e.Name] = true
	}
	fit := func(suffix string) string {
		b := base
		if over := utf8.RuneCountInString(b) + utf8.RuneCountInString(suffix) - MaxNameRunes; over > 0 {
			r := []rune(b)
			b = strings.TrimSpace(string(r[:len(r)-over]))
		}
		return b + suffix
	}
	if candidate := fit(" 副本"); !taken[candidate] {
		return candidate
	}
	for n := 2; ; n++ {
		if candidate := fit(fmt.Sprintf(" 副本 %d", n)); !taken[candidate] {
			return candidate
		}
	}
}

// normalizeBlankRecipeName fixes one Validate edge: a
// recipe whose own name/title is whitespace-only fails its
// internal workflow gate ("title 不能为空") even when the caller
// supplied an explicit library name. Blank name/title fields are
// replaced by the requested name, or dropped so Validate's
// "导入的配方" default applies (same as the import flow). Recipes
// with a real name are returned byte-for-byte untouched.
func normalizeBlankRecipeName(raw []byte, requested string) []byte {
	var root map[string]any
	if json.Unmarshal(raw, &root) != nil || root == nil {
		return raw // Validate reports the real error
	}
	target := root
	if _, hasNodes := root["nodes"]; !hasNodes {
		for _, key := range []string{"recipe", "workflow"} {
			if inner, ok := root[key].(map[string]any); ok {
				target = inner
				break
			}
		}
	}
	changed := false
	for _, key := range []string{"name", "title"} {
		if v, ok := target[key].(string); ok && strings.TrimSpace(v) == "" {
			if key == "name" && strings.TrimSpace(requested) != "" {
				target[key] = strings.TrimSpace(requested)
			} else {
				delete(target, key)
			}
			changed = true
		}
	}
	if !changed {
		return raw
	}
	out, err := json.Marshal(root)
	if err != nil {
		return raw
	}
	return out
}

// registerPreviewCustomNodes registers a recipe's bundled custom
// definitions as pending one owner review (created_by=import,
// exact-hash duplicates not re-reviewed) — the same path zip
// batch import and custom-nodes/import use. Every route that
// persists or loads a recipe must call it, or external definitions
// land on the canvas without ever entering the review list.
func (s *Service) registerPreviewCustomNodes(preview *Preview) []customnodes.ImportResult {
	if preview == nil || len(preview.CustomNodes) == 0 {
		return nil
	}
	defs := make([]customnode.Definition, 0, len(preview.CustomNodes))
	for _, d := range preview.CustomNodes {
		if d != nil {
			defs = append(defs, *d)
		}
	}
	if len(defs) == 0 {
		return nil
	}
	if s.CustomNodes == nil {
		return nil
	}
	return s.CustomNodes.ImportDefinitions(defs, "import", "")
}
