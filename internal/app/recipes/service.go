package recipes

// Recipe use cases. Each method is the business half of one former
// api handler, in the same order of operations (validate -> lock ->
// load -> mutate -> save -> register bundled custom nodes ->
// metrics); the api handler decodes the request, calls one method,
// and maps the typed error to a status code.

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"strings"

	"lever/internal/app/convert"
	"lever/internal/app/customnodes"
	"lever/internal/infrastructure/errcode"
	"lever/internal/workflow/customnode"
)

// PreviewImport validates a recipe and returns its preview.
// Nothing is persisted or executed.
func (s *Service) PreviewImport(raw []byte) (*Preview, error) {
	preview, err := Validate(raw)
	if err != nil {
		return nil, err
	}
	s.inc("recipe_import_previews_total", nil)
	return preview, nil
}

// List returns the library, updated_at descending.
func (s *Service) List() ([]*Saved, error) {
	defer Lock(s.DataDir)()
	recipes, err := Load(s.DataDir)
	if err != nil {
		return nil, &StoreError{err}
	}
	sortRecipes(recipes)
	return recipes, nil
}

// validateForSave validates + sanitizes a save payload.
func validateForSave(requestedName string, raw []byte) (*Preview, error) {
	preview, err := Validate(normalizeBlankRecipeName(raw, requestedName))
	if err != nil {
		return nil, err
	}
	sanitizePreviewForStorage(preview)
	return preview, nil
}

// Create validates and saves a new named recipe. An empty
// requestedName falls back to the recipe's own name.
func (s *Service) Create(requestedName string, raw []byte) (*Saved, []customnodes.ImportResult, error) {
	preview, err := validateForSave(requestedName, raw)
	if err != nil {
		return nil, nil, err
	}
	name, err := ResolveName(requestedName, preview)
	if err != nil {
		return nil, nil, err
	}
	defer Lock(s.DataDir)()
	recipes, err := Load(s.DataDir)
	if err != nil {
		return nil, nil, &StoreError{err}
	}
	if len(recipes) >= MaxSaved {
		return nil, nil, libraryFull()
	}
	id, err := newRecipeID(recipes)
	if err != nil {
		return nil, nil, &StoreError{err}
	}
	now := nextRecipeTime(recipes)
	preview.Name = name // preview.name always mirrors the library name
	entry := &Saved{
		ID: id, Name: name, CreatedAt: now, UpdatedAt: now, Preview: preview,
	}
	if err := Save(s.DataDir, append(recipes, entry)); err != nil {
		return nil, nil, &StoreError{err}
	}
	customResults := s.registerPreviewCustomNodes(preview)
	s.inc("recipes_saved_total", nil)
	return entry, customResults, nil
}

// Get returns one saved recipe. Loading from the library is an
// import path too: recipes saved before bundled definitions
// registered on save still get their external definitions into
// the review list (hash-deduped).
func (s *Service) Get(id string) (*Saved, []customnodes.ImportResult, error) {
	defer Lock(s.DataDir)()
	recipes, err := Load(s.DataDir)
	if err != nil {
		return nil, nil, &StoreError{err}
	}
	_, entry := Find(recipes, id)
	if entry == nil {
		return nil, nil, ErrNotFound
	}
	customResults := s.registerPreviewCustomNodes(entry.Preview)
	return entry, customResults, nil
}

// Rename renames one saved recipe (preview.name mirrors it).
func (s *Service) Rename(id, name string) (*Saved, error) {
	name, err := CleanName(name)
	if err != nil {
		return nil, err
	}
	defer Lock(s.DataDir)()
	recipes, err := Load(s.DataDir)
	if err != nil {
		return nil, &StoreError{err}
	}
	_, entry := Find(recipes, id)
	if entry == nil {
		return nil, ErrNotFound
	}
	entry.Name = name
	entry.Preview.Name = name
	touchRecipe(recipes, entry)
	if err := Save(s.DataDir, recipes); err != nil {
		return nil, &StoreError{err}
	}
	return entry, nil
}

// Update overwrites a saved recipe's content. An absent/empty
// requestedName keeps the existing name; id and created_at are
// preserved.
func (s *Service) Update(id, requestedName string, raw []byte) (*Saved, []customnodes.ImportResult, error) {
	preview, err := validateForSave(requestedName, raw)
	if err != nil {
		return nil, nil, err
	}
	var newName string
	if strings.TrimSpace(requestedName) != "" {
		name, err := CleanName(requestedName)
		if err != nil {
			return nil, nil, err
		}
		newName = name
	}
	defer Lock(s.DataDir)()
	recipes, err := Load(s.DataDir)
	if err != nil {
		return nil, nil, &StoreError{err}
	}
	_, entry := Find(recipes, id)
	if entry == nil {
		return nil, nil, ErrNotFound
	}
	if newName != "" {
		entry.Name = newName
	}
	preview.Name = entry.Name
	entry.Preview = preview
	touchRecipe(recipes, entry)
	if err := Save(s.DataDir, recipes); err != nil {
		return nil, nil, &StoreError{err}
	}
	customResults := s.registerPreviewCustomNodes(preview)
	s.inc("recipes_saved_total", nil)
	return entry, customResults, nil
}

// Delete removes one saved recipe.
func (s *Service) Delete(id string) error {
	defer Lock(s.DataDir)()
	recipes, err := Load(s.DataDir)
	if err != nil {
		return &StoreError{err}
	}
	idx, entry := Find(recipes, id)
	if entry == nil {
		return ErrNotFound
	}
	recipes = append(recipes[:idx], recipes[idx+1:]...)
	if err := Save(s.DataDir, recipes); err != nil {
		return &StoreError{err}
	}
	return nil
}

// Duplicate copies a recipe under "<name> 副本" (numbered on
// collision).
func (s *Service) Duplicate(id string) (*Saved, []customnodes.ImportResult, error) {
	defer Lock(s.DataDir)()
	recipes, err := Load(s.DataDir)
	if err != nil {
		return nil, nil, &StoreError{err}
	}
	_, src := Find(recipes, id)
	if src == nil {
		return nil, nil, ErrNotFound
	}
	if len(recipes) >= MaxSaved {
		return nil, nil, libraryFull()
	}
	// Deep-copy the preview so renaming the copy can never mutate
	// the original entry that is saved in the same file write.
	raw, err := json.Marshal(src.Preview)
	if err != nil {
		return nil, nil, &StoreError{err}
	}
	var preview Preview
	if err := json.Unmarshal(raw, &preview); err != nil {
		return nil, nil, &StoreError{err}
	}
	newID, err := newRecipeID(recipes)
	if err != nil {
		return nil, nil, &StoreError{err}
	}
	now := nextRecipeTime(recipes)
	name := duplicateRecipeName(src.Name, recipes)
	preview.Name = name
	entry := &Saved{
		ID: newID, Name: name, CreatedAt: now, UpdatedAt: now, Preview: &preview,
	}
	if err := Save(s.DataDir, append(recipes, entry)); err != nil {
		return nil, nil, &StoreError{err}
	}
	customResults := s.registerPreviewCustomNodes(&preview)
	s.inc("recipes_saved_total", nil)
	return entry, customResults, nil
}

// ExportZip batch-exports selected saved workflows as one zip of
// recipe JSON files.
func (s *Service) ExportZip(ids []string) ([]byte, error) {
	if len(ids) == 0 {
		return nil, ErrNoSelection
	}
	defer Lock(s.DataDir)()
	recipes, err := Load(s.DataDir)
	if err != nil {
		return nil, &StoreError{err}
	}
	byID := map[string]*Saved{}
	for _, e := range recipes {
		byID[e.ID] = e
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	used := map[string]bool{}
	count := 0
	for _, id := range ids {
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
			return nil, &StoreError{err}
		}
		if _, err := fw.Write(append(raw, '\n')); err != nil {
			return nil, &StoreError{err}
		}
		count++
	}
	if count == 0 {
		return nil, ErrExportNoneFound
	}
	if err := zw.Close(); err != nil {
		return nil, &StoreError{err}
	}
	return buf.Bytes(), nil
}

// ZipPreview scans a workflow zip package; persists and executes
// nothing.
func (s *Service) ZipPreview(raw []byte, filename string) (*ZipPackage, error) {
	pkg, err := ScanZip(raw, filename)
	if err != nil {
		return nil, err
	}
	s.inc("recipe_zip_previews_total", nil)
	return pkg, nil
}

// ZipSaveResult is the outcome of a batch zip save. Saved is empty
// when nothing was saveable (no ok items / select missed), which
// the api layer reports as a 200 with the full item list.
type ZipSaveResult struct {
	Package     *ZipPackage
	Saved       []any
	Failed      []*ZipItem
	CustomNodes []customnodes.ImportResult
}

// ImportZipSave batch-saves selected ok items into the recipe
// library (one atomic write; name collisions get a numeric
// suffix; invalid/skipped selections are reported, not saved;
// library capacity is checked all-or-nothing up front). An empty
// select means every ok item.
func (s *Service) ImportZipSave(raw []byte, filename string, sel []string, names map[string]string) (*ZipSaveResult, error) {
	pkg, err := ScanZip(raw, filename)
	if err != nil {
		return nil, err
	}
	selected := map[string]bool{}
	for _, p := range sel {
		selected[strings.TrimSpace(p)] = true
	}
	toSave := []*ZipItem{}
	failed := []*ZipItem{}
	known := map[string]bool{}
	for _, it := range pkg.Items {
		known[it.Path] = true
		if len(selected) > 0 && !selected[it.Path] {
			continue
		}
		if it.Status == "ok" {
			toSave = append(toSave, it)
		} else if len(selected) > 0 {
			failed = append(failed, it) // explicitly picked but unusable
		}
	}
	for p := range selected {
		if !known[p] {
			failed = append(failed, &ZipItem{
				Path: p, Status: "invalid", Code: errcode.NotInPackage,
				Reason: "select 指向包内不存在的路径"})
		}
	}
	if len(toSave) == 0 {
		return &ZipSaveResult{Package: pkg, Failed: failed}, nil
	}

	defer Lock(s.DataDir)()
	recipes, err := Load(s.DataDir)
	if err != nil {
		return nil, &StoreError{err}
	}
	if len(recipes)+len(toSave) > MaxSaved {
		return nil, &LibraryFullError{Msg: fmt.Sprintf(
			"配方库剩余容量 %d 条，不足以批量存入 %d 条，未保存任何一条，请先删除旧配方或缩小 select",
			MaxSaved-len(recipes), len(toSave))}
	}
	taken := map[string]bool{}
	for _, e := range recipes {
		taken[e.Name] = true
	}
	saved := make([]any, 0, len(toSave))
	entries := recipes
	for _, it := range toSave {
		name := ""
		if names != nil {
			name = names[it.Path]
		}
		if strings.TrimSpace(name) == "" {
			name = it.Preview.Name
		}
		if name == "导入的配方" { // generic: prefer the file name
			name = strings.TrimSuffix(path.Base(it.Path), path.Ext(it.Path))
		}
		name = uniqueRecipeName(name, taken)
		id, err := newRecipeID(entries)
		if err != nil {
			return nil, &StoreError{err}
		}
		now := nextRecipeTime(entries)
		it.Preview.Name = name
		entry := &Saved{
			ID: id, Name: name, CreatedAt: now, UpdatedAt: now, Preview: it.Preview,
		}
		entries = append(entries, entry)
		saved = append(saved, map[string]any{
			"path": it.Path, "recipe": entry.Meta(),
		})
	}
	if err := Save(s.DataDir, entries); err != nil {
		return nil, &StoreError{err}
	}
	// Bundled custom definitions ride along as pending review
	// (exact-hash duplicates are not re-reviewed).
	var customResults []customnodes.ImportResult
	if s.CustomNodes != nil {
		for _, it := range toSave {
			if len(it.Preview.CustomNodes) == 0 {
				continue
			}
			defs := make([]customnode.Definition, 0, len(it.Preview.CustomNodes))
			for _, d := range it.Preview.CustomNodes {
				defs = append(defs, *d)
			}
			customResults = append(customResults,
				s.CustomNodes.ImportDefinitions(defs, "import", it.Path)...)
		}
	}
	s.inc("recipe_zip_imports_total", nil)
	s.logInfo("recipe_zip_imported", "filename", filename,
		"saved", len(saved), "failed", len(failed), "sha256", pkg.SHA256)
	return &ZipSaveResult{
		Package: pkg, Saved: saved, Failed: failed, CustomNodes: customResults,
	}, nil
}

// Lookup returns one saved recipe without the bundled-custom-node
// registration Get performs: read-only callers (agent-ui load/run)
// must not mutate the custom-node library as a side effect of
// looking a recipe up (migration M6).
func (s *Service) Lookup(id string) (*Saved, error) {
	defer Lock(s.DataDir)()
	recipes, err := Load(s.DataDir)
	if err != nil {
		return nil, &StoreError{err}
	}
	_, entry := Find(recipes, id)
	if entry == nil {
		return nil, ErrNotFound
	}
	return entry, nil
}

// Count is the saved-recipe count (agent-ui state snapshot).
func (s *Service) Count() (int, error) {
	defer Lock(s.DataDir)()
	recipes, err := Load(s.DataDir)
	if err != nil {
		return 0, &StoreError{err}
	}
	return len(recipes), nil
}

// RunEdge is one workflow edge in the shape convert.BuildWorkflow
// accepts.
type RunEdge = convert.Edge

// RunInput converts a stored recipe preview into the nodes/edges
// shape convert.BuildWorkflow accepts (same as canvas run).
func (p *Preview) RunInput() ([]json.RawMessage, []RunEdge) {
	nodes := make([]json.RawMessage, 0, len(p.Nodes))
	for _, n := range p.Nodes {
		raw, _ := json.Marshal(n)
		nodes = append(nodes, raw)
	}
	var edges []RunEdge
	raw, _ := json.Marshal(p.Edges)
	_ = json.Unmarshal(raw, &edges)
	return nodes, edges
}
