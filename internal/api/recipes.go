package api

// Recipe HTTP handlers: request decoding + response writing only.
// Validation, the saved-recipe library, zip import/export and
// bundled custom-node registration live in internal/app/recipes
// (application layer); error-to-status mapping is writeRecipesErr.

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"time"

	"lever/internal/app/recipes"
	"lever/internal/app/upload"
	"lever/internal/infrastructure/errcode"
	"lever/internal/infrastructure/zipguard"
)

// Body cap for save requests: recipes.Validate caps the recipe
// itself at 1MB; the wrapper (name + escaped text form) needs
// headroom above that.
const maxRecipeBodyBytes = 2 << 20

// recipesSvc returns the compose-assembled service, or a
// dataDir-only fallback for partial assemblies/tests.
func (s *Server) recipesSvc() *recipes.Service {
	if s.services != nil && s.services.Recipes != nil {
		return s.services.Recipes
	}
	return &recipes.Service{
		DataDir:     s.dataDir,
		CustomNodes: s.customNodesSvc(),
		Metrics:     s.metrics,
		Log:         s.log,
	}
}

func decodeRecipeSaveRequest(w http.ResponseWriter, r *http.Request) (*recipes.SaveRequest, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRecipeBodyBytes))
	if err != nil {
		writeErr(w, http.StatusBadRequest, errcode.RecipeTooLarge, "请求超过上限，已拒绝（配方本身上限 1MB）")
		return nil, false
	}
	req, err := recipes.DecodeSaveRequest(body)
	if err != nil {
		writeErr(w, http.StatusBadRequest, errcode.BadJSON, "请求体不是合法 JSON")
		return nil, false
	}
	return req, true
}

// writeRecipesErr maps the application layer's typed errors to
// the exact status/code/message the handlers always returned.
func writeRecipesErr(w http.ResponseWriter, err error) {
	var re *recipes.Error
	var full *recipes.LibraryFullError
	switch {
	case errors.As(err, &re):
		writeErr(w, http.StatusBadRequest, re.Code, err.Error())
	case errors.Is(err, recipes.ErrNotFound):
		writeErr(w, http.StatusNotFound, errcode.NotFound, err.Error())
	case errors.As(err, &full):
		writeErr(w, http.StatusConflict, errcode.RecipeLibraryFull, err.Error())
	case errors.Is(err, recipes.ErrNoSelection):
		writeErr(w, http.StatusBadRequest, errcode.NoSelection, err.Error())
	case errors.Is(err, recipes.ErrExportNoneFound):
		writeErr(w, http.StatusNotFound, errcode.NotFound, err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, errcode.RecipeStoreError, err.Error())
	}
}

// handleImportRecipe validates a recipe and returns a preview.
// Body: the recipe JSON itself, {"recipe": {...}}, or
// {"text": "<pasted JSON>"}.
func (s *Server) handleImportRecipe(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		writeErr(w, http.StatusBadRequest, errcode.RecipeTooLarge, "配方超过 1MB 上限，已拒绝")
		return
	}
	raw := body
	var wrapper struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(body, &wrapper) == nil && wrapper.Text != "" {
		raw = []byte(wrapper.Text)
	}
	preview, err := s.recipesSvc().PreviewImport(raw)
	if err != nil {
		code := errcode.RecipeInvalid
		var re *recipes.Error
		if errors.As(err, &re) {
			code = re.Code
		}
		writeErr(w, http.StatusBadRequest, code, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "preview": preview})
}

// GET /api/recipes — meta list, updated_at descending.
func (s *Server) handleListRecipes(w http.ResponseWriter, r *http.Request) {
	list, err := s.recipesSvc().List()
	if err != nil {
		writeRecipesErr(w, err)
		return
	}
	out := make([]any, 0, len(list))
	for _, e := range list {
		out = append(out, e.Meta())
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "recipes": out})
}

// POST /api/recipes — validate and save a new named recipe.
// Body: {name, recipe:{...}} or {name, text:"<JSON>"}.
func (s *Server) handleCreateRecipe(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeRecipeSaveRequest(w, r)
	if !ok {
		return
	}
	entry, customResults, err := s.recipesSvc().Create(req.RequestedName(), req.RawRecipe())
	if err != nil {
		writeRecipesErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "recipe": entry.Full(), "custom_nodes": customResults})
}

// GET /api/recipes/{id} — meta + stored preview.
func (s *Server) handleGetRecipe(w http.ResponseWriter, r *http.Request) {
	entry, customResults, err := s.recipesSvc().Get(r.PathValue("id"))
	if err != nil {
		writeRecipesErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "recipe": entry.Full(), "custom_nodes": customResults})
}

// PATCH /api/recipes/{id} — rename. Body: {name}. Returns meta.
func (s *Server) handleRenameRecipe(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name *string `json:"name"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	// A missing name reaches Rename as "" and CleanName rejects
	// it with recipe_name_required, same as an empty name.
	name := ""
	if body.Name != nil {
		name = *body.Name
	}
	entry, err := s.recipesSvc().Rename(r.PathValue("id"), name)
	if err != nil {
		writeRecipesErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "recipe": entry.Meta()})
}

// PUT /api/recipes/{id} — overwrite content (save an already-named
// recipe). Body: {name?, recipe:{...}} (text also accepted, as in
// POST). An absent/empty name keeps the existing name; id and
// created_at are preserved.
func (s *Server) handleUpdateRecipe(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeRecipeSaveRequest(w, r)
	if !ok {
		return
	}
	entry, customResults, err := s.recipesSvc().Update(r.PathValue("id"), req.RequestedName(), req.RawRecipe())
	if err != nil {
		writeRecipesErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "recipe": entry.Full(), "custom_nodes": customResults})
}

// DELETE /api/recipes/{id}
func (s *Server) handleDeleteRecipe(w http.ResponseWriter, r *http.Request) {
	if err := s.recipesSvc().Delete(r.PathValue("id")); err != nil {
		writeRecipesErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// POST /api/recipes/{id}/duplicate — copy under "<name> 副本"
// (numbered on collision). Returns the new recipe meta+preview.
func (s *Server) handleDuplicateRecipe(w http.ResponseWriter, r *http.Request) {
	entry, customResults, err := s.recipesSvc().Duplicate(r.PathValue("id"))
	if err != nil {
		writeRecipesErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "recipe": entry.Full(), "custom_nodes": customResults})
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
	raw, err := s.recipesSvc().ExportZip(req.IDs)
	if err != nil {
		writeRecipesErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="lever-workflows.zip"`)
	_, _ = w.Write(raw)
}

// Zip import request shapes (shared by the recipe-zip and
// custom-node import endpoints; normalization lives in
// internal/app/upload, migration M3):
//   multipart/form-data   file=<zip> [, select=<json array|comma list>]
//   application/zip       raw zip bytes (?select=a.json,b.json)
//   application/json      {filename, zip_base64|content_base64,
//                          select:[paths], names:{path:name}}

// readZipUpload is the HTTP half of the normalization: it reads
// the multipart/raw bytes (bounded, with a read deadline) and
// delegates the JSON-envelope decoding to app/upload.
func readZipUpload(w http.ResponseWriter, r *http.Request) ([]byte, *upload.ZipRequest, bool) {
	// Bounded upload read: a stalled/slow body fails explicitly
	// instead of pinning the handler (SSE/chat are unaffected —
	// this deadline is per-connection read side, set only here).
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(2 * time.Minute))
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	req := &upload.ZipRequest{}
	switch {
	case ct == "multipart/form-data":
		r.Body = http.MaxBytesReader(w, r.Body, zipguard.MaxBodyBytes)
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			writeErr(w, http.StatusBadRequest, errcode.RecipeZipBadUpload, "上传解析失败或超过上限："+err.Error())
			return nil, nil, false
		}
		defer r.MultipartForm.RemoveAll()
		file, header, err := r.FormFile("file")
		if err != nil {
			writeErr(w, http.StatusBadRequest, errcode.RecipeZipNoFile, "缺少 file 字段（zip 文件）")
			return nil, nil, false
		}
		defer file.Close()
		raw, err := io.ReadAll(io.LimitReader(file, zipguard.MaxBytes+1))
		if err != nil || len(raw) > zipguard.MaxBytes {
			writeErr(w, http.StatusBadRequest, errcode.RecipeZipTooLarge, "zip 包超过 20MB 上限，已拒绝")
			return nil, nil, false
		}
		req.Filename = header.Filename
		req.Select = upload.ParseSelectField(r.FormValue("select"))
		if v := r.FormValue("names"); v != "" {
			_ = json.Unmarshal([]byte(v), &req.Names)
		}
		return raw, req, true
	case ct == "application/zip" || ct == "application/octet-stream" ||
		ct == "application/x-zip-compressed":
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, zipguard.MaxBytes+1))
		if err != nil || len(raw) > zipguard.MaxBytes {
			writeErr(w, http.StatusBadRequest, errcode.RecipeZipTooLarge, "zip 包超过 20MB 上限，已拒绝")
			return nil, nil, false
		}
		req.Filename = r.URL.Query().Get("filename")
		req.Select = upload.ParseSelectField(r.URL.Query().Get("select"))
		return raw, req, true
	default: // JSON envelope with base64 payload (agent-friendly)
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, zipguard.MaxBodyBytes))
		if err != nil {
			writeErr(w, http.StatusBadRequest, errcode.RecipeZipTooLarge, "请求超过上限，已拒绝（zip 本身上限 20MB）")
			return nil, nil, false
		}
		raw, env, uerr := upload.DecodeEnvelope(body)
		if uerr != nil {
			writeErr(w, uerr.Status, uerr.Code, uerr.Msg)
			return nil, nil, false
		}
		return raw, env, true
	}
}

// unsafeZipPath reports zip-slip shapes: absolute, drive-letter,
// backslash traversal, or any .. segment after cleaning.

// POST /api/workflows/import-recipe-zip — preview every workflow in
// the package; persists and executes nothing.
func (s *Server) handleImportRecipeZipPreview(w http.ResponseWriter, r *http.Request) {
	raw, req, ok := readZipUpload(w, r)
	if !ok {
		return
	}
	pkg, err := s.recipesSvc().ZipPreview(raw, req.Filename)
	if err != nil {
		writeRecipesErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "package": pkg.Summary(), "items": pkg.Items,
		"hint": "逐个核对 items[].preview 后，POST /api/recipes/import-zip 带 select:[path...] 批量存入配方库（不带 select = 全部 ok 项）",
	})
}

// POST /api/recipes/import-zip — batch-save selected ok items into
// the recipe library (one atomic write; name collisions get a
// numeric suffix; invalid/skipped selections are reported, not
// saved; library capacity is checked all-or-nothing up front).
func (s *Server) handleImportRecipeZipSave(w http.ResponseWriter, r *http.Request) {
	raw, req, ok := readZipUpload(w, r)
	if !ok {
		return
	}
	res, err := s.recipesSvc().ImportZipSave(raw, req.Filename, req.Select, req.Names)
	if err != nil {
		writeRecipesErr(w, err)
		return
	}
	if len(res.Saved) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "package": res.Package.Summary(), "saved": []any{},
			"failed": res.Failed, "items": res.Package.Items,
			"hint": "没有可保存的工作流（ok_count=0 或 select 未命中 ok 项）",
		})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"ok": true, "package": res.Package.Summary(),
		"saved": res.Saved, "failed": res.Failed,
		"custom_nodes": res.CustomNodes,
	})
}
