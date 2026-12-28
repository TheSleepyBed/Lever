package api

// Saved recipe library (已保存配方库): named recipes persisted in
// dataDir/recipes.json so the canvas can save / reopen / rename /
// duplicate / delete them across restarts. What is stored is the
// cleaned preview produced by validateRecipe (secrets and
// runtime-reserved fields already stripped) — never the raw upload.
// Importing a file into the library is just the frontend calling
// POST /api/recipes after the import preview; the import flow
// itself is unchanged and still persists nothing.

import (
	"archive/zip"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	recipesFileName    = "recipes.json"
	maxSavedRecipes    = 200
	maxRecipeNameRunes = 120
	// Body cap for save requests: validateRecipe caps the recipe
	// itself at 1MB; the wrapper (name + escaped text form) needs
	// headroom above that.
	maxRecipeBodyBytes = 2 << 20
)

// recipesMu serializes every load-modify-save of the library.
// Package-level (not per-Server) so two Server instances on the
// same dataDir in one process cannot interleave writes either.
// A single daemon owns dataDir; cross-process locking is out of
// scope, same as auth.json / model-settings.json.
var recipesMu sync.Mutex

type savedRecipe struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
	Preview   *recipePreview `json:"preview"`
}

type recipesFile struct {
	Version int            `json:"version"`
	Recipes []*savedRecipe `json:"recipes"`
}

// loadRecipes reads the library. A missing file is an empty
// library; a corrupt file is an error and is never silently
// cleared or overwritten (callers surface the error instead).
func loadRecipes(dataDir string) ([]*savedRecipe, error) {
	raw, err := os.ReadFile(filepath.Join(dataDir, recipesFileName))
	if errors.Is(err, os.ErrNotExist) {
		return []*savedRecipe{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取配方库失败：%w", err)
	}
	var f recipesFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("配方库文件 %s 已损坏（%v），未自动清空，请检查或移走该文件", recipesFileName, err)
	}
	if f.Recipes == nil {
		f.Recipes = []*savedRecipe{}
	}
	seen := map[string]bool{}
	for _, e := range f.Recipes {
		if e == nil || e.ID == "" || e.Preview == nil || seen[e.ID] {
			return nil, fmt.Errorf("配方库文件 %s 已损坏（条目缺 id/preview 或 id 重复），未自动清空", recipesFileName)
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

// saveRecipes atomically persists the library (tmp file + rename,
// 0600) so a crash mid-write cannot truncate it.
func saveRecipes(dataDir string, recipes []*savedRecipe) error {
	if recipes == nil {
		recipes = []*savedRecipe{}
	}
	raw, err := json.MarshalIndent(recipesFile{Version: 1, Recipes: recipes}, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	tmpFile, err := os.CreateTemp(dataDir, recipesFileName+".tmp-*")
	if err != nil {
		return err
	}
	tmp := tmpFile.Name()
	defer os.Remove(tmp) // no-op once renamed
	if _, err := tmpFile.Write(raw); err != nil {
		tmpFile.Close()
		return err
	}
	// CreateTemp already creates 0600; force it regardless of umask.
	_ = tmpFile.Chmod(0o600)
	if err := tmpFile.Sync(); err != nil {
		tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	dst := filepath.Join(dataDir, recipesFileName)
	if err := os.Rename(tmp, dst); err != nil {
		// Windows rename-over-existing can fail; fall back to a
		// direct write (still 0600), as auth/settings saving does.
		if werr := os.WriteFile(dst, raw, 0o600); werr != nil {
			return werr
		}
	}
	_ = os.Chmod(dst, 0o600)
	return nil
}

// meta is the list/rename shape; full adds the stored preview.
func (e *savedRecipe) meta() map[string]any {
	return map[string]any{
		"id": e.ID, "name": e.Name,
		"node_count": len(e.Preview.Nodes),
		"edge_count": len(e.Preview.Edges),
		"created_at": e.CreatedAt.UTC().Format(time.RFC3339),
		"updated_at": e.UpdatedAt.UTC().Format(time.RFC3339),
	}
}

func (e *savedRecipe) full() map[string]any {
	m := e.meta()
	m["preview"] = e.Preview
	return m
}

func findRecipe(recipes []*savedRecipe, id string) (int, *savedRecipe) {
	for i, e := range recipes {
		if e.ID == id {
			return i, e
		}
	}
	return -1, nil
}

// sortRecipes orders by updated_at descending (newest first),
// with deterministic tie-breaks.
func sortRecipes(recipes []*savedRecipe) {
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
func nextRecipeTime(recipes []*savedRecipe) time.Time {
	now := time.Now().UTC()
	for _, e := range recipes {
		if !now.After(e.UpdatedAt) {
			now = e.UpdatedAt.Add(time.Millisecond)
		}
	}
	return now
}

func touchRecipe(recipes []*savedRecipe, e *savedRecipe) {
	e.UpdatedAt = nextRecipeTime(recipes)
}

// newRecipeID returns an unguessable random id (128-bit).
func newRecipeID(recipes []*savedRecipe) (string, error) {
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

// cleanRecipeName trims and enforces non-empty + length cap.
func cleanRecipeName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", &recipeError{"recipe_name_required", "配方名称不能为空"}
	}
	if utf8.RuneCountInString(name) > maxRecipeNameRunes {
		return "", &recipeError{"recipe_name_too_long",
			fmt.Sprintf("配方名称超过 %d 字上限", maxRecipeNameRunes)}
	}
	return name, nil
}

// resolveRecipeName: explicit name wins, else the recipe's own
// name (preview.name); still empty is rejected.
func resolveRecipeName(requested string, preview *recipePreview) (string, error) {
	if strings.TrimSpace(requested) == "" {
		requested = preview.Name
	}
	return cleanRecipeName(requested)
}

// sanitizePreviewForStorage closes the one gap in validateRecipe:
// dependencies are copied verbatim there, so strip secret/reserved
// keys from them here before anything reaches disk. Nodes/edges
// are already rebuilt from cleaned values by validateRecipe.
func sanitizePreviewForStorage(p *recipePreview) {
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
func duplicateRecipeName(base string, recipes []*savedRecipe) string {
	taken := map[string]bool{}
	for _, e := range recipes {
		taken[e.Name] = true
	}
	fit := func(suffix string) string {
		b := base
		if over := utf8.RuneCountInString(b) + utf8.RuneCountInString(suffix) - maxRecipeNameRunes; over > 0 {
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

type recipeSaveRequest struct {
	Name   *string         `json:"name"`
	Recipe json.RawMessage `json:"recipe"`
	Text   string          `json:"text"`
}

func (req *recipeSaveRequest) requestedName() string {
	if req.Name == nil {
		return ""
	}
	return *req.Name
}

// rawRecipe mirrors handleImportRecipe: a non-empty text (pasted
// JSON) wins over the recipe object.
func (req *recipeSaveRequest) rawRecipe() []byte {
	if strings.TrimSpace(req.Text) != "" {
		return []byte(req.Text)
	}
	return req.Recipe
}

func decodeRecipeSaveRequest(w http.ResponseWriter, r *http.Request) (*recipeSaveRequest, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRecipeBodyBytes))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "recipe_too_large", "请求超过上限，已拒绝（配方本身上限 1MB）")
		return nil, false
	}
	var req recipeSaveRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", "请求体不是合法 JSON")
		return nil, false
	}
	return &req, true
}

// writeRecipeErr surfaces validation/name errors like the import
// handler does: 400 with the recipeError code.
func writeRecipeErr(w http.ResponseWriter, err error) {
	code := "recipe_invalid"
	var re *recipeError
	if errors.As(err, &re) {
		code = re.code
	}
	writeErr(w, http.StatusBadRequest, code, err.Error())
}

func writeRecipeStoreErr(w http.ResponseWriter, err error) {
	writeErr(w, http.StatusInternalServerError, "recipe_store_error", err.Error())
}

func writeRecipeNotFound(w http.ResponseWriter) {
	writeErr(w, http.StatusNotFound, "not_found", "配方不存在")
}

func writeRecipeLibraryFull(w http.ResponseWriter) {
	writeErr(w, http.StatusConflict, "recipe_library_full",
		fmt.Sprintf("配方库已满（上限 %d 条），请先删除旧配方", maxSavedRecipes))
}

// normalizeBlankRecipeName fixes one validateRecipe edge: a
// recipe whose own name/title is whitespace-only fails its
// internal workflow gate ("title 不能为空") even when the caller
// supplied an explicit library name. Blank name/title fields are
// replaced by the requested name, or dropped so validateRecipe's
// "导入的配方" default applies (same as the import flow). Recipes
// with a real name are returned byte-for-byte untouched.
func normalizeBlankRecipeName(raw []byte, requested string) []byte {
	var root map[string]any
	if json.Unmarshal(raw, &root) != nil || root == nil {
		return raw // validateRecipe reports the real error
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

// validateSaveRequest decodes + validates + sanitizes a save body.
func validateSaveRequest(w http.ResponseWriter, r *http.Request) (*recipeSaveRequest, *recipePreview, bool) {
	req, ok := decodeRecipeSaveRequest(w, r)
	if !ok {
		return nil, nil, false
	}
	preview, err := validateRecipe(normalizeBlankRecipeName(req.rawRecipe(), req.requestedName()))
	if err != nil {
		writeRecipeErr(w, err)
		return nil, nil, false
	}
	sanitizePreviewForStorage(preview)
	return req, preview, true
}

// GET /api/recipes — meta list, updated_at descending.
func (s *Server) handleListRecipes(w http.ResponseWriter, r *http.Request) {
	recipesMu.Lock()
	defer recipesMu.Unlock()
	recipes, err := loadRecipes(s.dataDir)
	if err != nil {
		writeRecipeStoreErr(w, err)
		return
	}
	sortRecipes(recipes)
	out := make([]any, 0, len(recipes))
	for _, e := range recipes {
		out = append(out, e.meta())
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "recipes": out})
}

// POST /api/recipes — validate and save a new named recipe.
// Body: {name, recipe:{...}} or {name, text:"<JSON>"}.
func (s *Server) handleCreateRecipe(w http.ResponseWriter, r *http.Request) {
	req, preview, ok := validateSaveRequest(w, r)
	if !ok {
		return
	}
	name, err := resolveRecipeName(req.requestedName(), preview)
	if err != nil {
		writeRecipeErr(w, err)
		return
	}
	recipesMu.Lock()
	defer recipesMu.Unlock()
	recipes, err := loadRecipes(s.dataDir)
	if err != nil {
		writeRecipeStoreErr(w, err)
		return
	}
	if len(recipes) >= maxSavedRecipes {
		writeRecipeLibraryFull(w)
		return
	}
	id, err := newRecipeID(recipes)
	if err != nil {
		writeRecipeStoreErr(w, err)
		return
	}
	now := nextRecipeTime(recipes)
	preview.Name = name // preview.name always mirrors the library name
	entry := &savedRecipe{
		ID: id, Name: name, CreatedAt: now, UpdatedAt: now, Preview: preview,
	}
	if err := saveRecipes(s.dataDir, append(recipes, entry)); err != nil {
		writeRecipeStoreErr(w, err)
		return
	}
	s.inc("recipes_saved_total", nil)
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "recipe": entry.full()})
}

// GET /api/recipes/{id} — meta + stored preview.
func (s *Server) handleGetRecipe(w http.ResponseWriter, r *http.Request) {
	recipesMu.Lock()
	defer recipesMu.Unlock()
	recipes, err := loadRecipes(s.dataDir)
	if err != nil {
		writeRecipeStoreErr(w, err)
		return
	}
	_, entry := findRecipe(recipes, r.PathValue("id"))
	if entry == nil {
		writeRecipeNotFound(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "recipe": entry.full()})
}

// PATCH /api/recipes/{id} — rename. Body: {name}. Returns meta.
func (s *Server) handleRenameRecipe(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name *string `json:"name"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	if body.Name == nil {
		writeRecipeErr(w, &recipeError{"recipe_name_required", "配方名称不能为空"})
		return
	}
	name, err := cleanRecipeName(*body.Name)
	if err != nil {
		writeRecipeErr(w, err)
		return
	}
	recipesMu.Lock()
	defer recipesMu.Unlock()
	recipes, err := loadRecipes(s.dataDir)
	if err != nil {
		writeRecipeStoreErr(w, err)
		return
	}
	_, entry := findRecipe(recipes, r.PathValue("id"))
	if entry == nil {
		writeRecipeNotFound(w)
		return
	}
	entry.Name = name
	entry.Preview.Name = name
	touchRecipe(recipes, entry)
	if err := saveRecipes(s.dataDir, recipes); err != nil {
		writeRecipeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "recipe": entry.meta()})
}

// PUT /api/recipes/{id} — overwrite content (save an already-named
// recipe). Body: {name?, recipe:{...}} (text also accepted, as in
// POST). An absent/empty name keeps the existing name; id and
// created_at are preserved.
func (s *Server) handleUpdateRecipe(w http.ResponseWriter, r *http.Request) {
	req, preview, ok := validateSaveRequest(w, r)
	if !ok {
		return
	}
	var newName string
	if strings.TrimSpace(req.requestedName()) != "" {
		name, err := cleanRecipeName(req.requestedName())
		if err != nil {
			writeRecipeErr(w, err)
			return
		}
		newName = name
	}
	recipesMu.Lock()
	defer recipesMu.Unlock()
	recipes, err := loadRecipes(s.dataDir)
	if err != nil {
		writeRecipeStoreErr(w, err)
		return
	}
	_, entry := findRecipe(recipes, r.PathValue("id"))
	if entry == nil {
		writeRecipeNotFound(w)
		return
	}
	if newName != "" {
		entry.Name = newName
	}
	preview.Name = entry.Name
	entry.Preview = preview
	touchRecipe(recipes, entry)
	if err := saveRecipes(s.dataDir, recipes); err != nil {
		writeRecipeStoreErr(w, err)
		return
	}
	s.inc("recipes_saved_total", nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "recipe": entry.full()})
}

// DELETE /api/recipes/{id}
func (s *Server) handleDeleteRecipe(w http.ResponseWriter, r *http.Request) {
	recipesMu.Lock()
	defer recipesMu.Unlock()
	recipes, err := loadRecipes(s.dataDir)
	if err != nil {
		writeRecipeStoreErr(w, err)
		return
	}
	idx, entry := findRecipe(recipes, r.PathValue("id"))
	if entry == nil {
		writeRecipeNotFound(w)
		return
	}
	recipes = append(recipes[:idx], recipes[idx+1:]...)
	if err := saveRecipes(s.dataDir, recipes); err != nil {
		writeRecipeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// POST /api/recipes/{id}/duplicate — copy under "<name> 副本"
// (numbered on collision). Returns the new recipe meta+preview.
func (s *Server) handleDuplicateRecipe(w http.ResponseWriter, r *http.Request) {
	recipesMu.Lock()
	defer recipesMu.Unlock()
	recipes, err := loadRecipes(s.dataDir)
	if err != nil {
		writeRecipeStoreErr(w, err)
		return
	}
	_, src := findRecipe(recipes, r.PathValue("id"))
	if src == nil {
		writeRecipeNotFound(w)
		return
	}
	if len(recipes) >= maxSavedRecipes {
		writeRecipeLibraryFull(w)
		return
	}
	// Deep-copy the preview so renaming the copy can never mutate
	// the original entry that is saved in the same file write.
	raw, err := json.Marshal(src.Preview)
	if err != nil {
		writeRecipeStoreErr(w, err)
		return
	}
	var preview recipePreview
	if err := json.Unmarshal(raw, &preview); err != nil {
		writeRecipeStoreErr(w, err)
		return
	}
	id, err := newRecipeID(recipes)
	if err != nil {
		writeRecipeStoreErr(w, err)
		return
	}
	now := nextRecipeTime(recipes)
	name := duplicateRecipeName(src.Name, recipes)
	preview.Name = name
	entry := &savedRecipe{
		ID: id, Name: name, CreatedAt: now, UpdatedAt: now, Preview: &preview,
	}
	if err := saveRecipes(s.dataDir, append(recipes, entry)); err != nil {
		writeRecipeStoreErr(w, err)
		return
	}
	s.inc("recipes_saved_total", nil)
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "recipe": entry.full()})
}

// POST /api/recipes/export-zip {ids:[...]} — batch export selected
// saved workflows as one zip of recipe JSON files.
func (s *Server) handleExportRecipesZip(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs []string `json:"ids"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if len(req.IDs) == 0 {
		writeErr(w, 400, "no_selection", "请先勾选要导出的工作流")
		return
	}
	recipesMu.Lock()
	defer recipesMu.Unlock()
	recipes, err := loadRecipes(s.dataDir)
	if err != nil {
		writeRecipeStoreErr(w, err)
		return
	}
	byID := map[string]*savedRecipe{}
	for _, e := range recipes {
		byID[e.ID] = e
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	used := map[string]bool{}
	count := 0
	for _, id := range req.IDs {
		e := byID[id]
		if e == nil {
			continue
		}
		name := strings.Map(func(r rune) rune {
			if strings.ContainsRune(`\/:*?"<>|`, r) {
				return '_'
			}
			return r
		}, e.Name)
		if name == "" {
			name = "workflow"
		}
		fn := name + ".json"
		for i := 2; used[fn]; i++ {
			fn = fmt.Sprintf("%s-%d.json", name, i)
		}
		used[fn] = true
		raw, _ := json.MarshalIndent(e.Preview, "", "  ")
		fw, err := zw.Create(fn)
		if err != nil {
			writeRecipeStoreErr(w, err)
			return
		}
		if _, err := fw.Write(append(raw, '\n')); err != nil {
			writeRecipeStoreErr(w, err)
			return
		}
		count++
	}
	if count == 0 {
		writeErr(w, 404, "not_found", "所选配方不存在")
		return
	}
	if err := zw.Close(); err != nil {
		writeRecipeStoreErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="lever-workflows.zip"`)
	_, _ = w.Write(buf.Bytes())
}
