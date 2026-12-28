package api

// Workflow zip import (工作流压缩包一键导入): one .zip may carry many
// recipe/workflow JSON files (any folder depth). The package is
// validated entirely in memory — nothing is extracted to disk and
// nothing is executed — then every .json entry is classified:
//
//   ok       a valid workflow recipe (full preview, secrets stripped
//            by the same validateRecipe gate as single-file import)
//   invalid  looks like a workflow (has nodes) but failed validation
//   skipped  not a workflow at all (non-JSON, nested zip, JSON
//            without nodes, macOS junk) — listed, never fatal
//
// An unsafe package (zip-slip paths, symlinks, duplicates, size /
// entry-count / compression-ratio bombs) is rejected whole. Preview
// persists nothing; batch save writes only the selected ok items
// into the saved-recipe library in one atomic library write.
//
// Accepted request shapes (both endpoints):
//   multipart/form-data   file=<zip> [, select=<json array|comma list>]
//   application/zip       raw zip bytes (?select=a.json,b.json)
//   application/json      {filename, zip_base64|content_base64,
//                          select:[paths], names:{path:name}}

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxRecipeZipBytes      = 20 << 20 // decoded .zip size
	maxRecipeZipEntries    = 500
	maxRecipeZipTotalBytes = 50 << 20 // declared uncompressed total
	maxRecipeZipWorkflows  = 100      // .json candidates per package
	maxRecipeZipBodyBytes  = 32 << 20 // base64/multipart request cap
	recipeZipBombRatio     = 200
	// Hard wall-clock budget for scanning/decompressing one
	// package: a crafted zip must fail with an explicit timeout
	// error instead of pinning the request handler.
	recipeZipScanTimeout    = 30 * time.Second
	recipeZipBombFloorBytes = 1 << 20
)

type recipeZipItem struct {
	Path      string         `json:"path"`
	Status    string         `json:"status"` // ok | invalid | skipped
	Code      string         `json:"code,omitempty"`
	Reason    string         `json:"reason,omitempty"`
	Name      string         `json:"name,omitempty"`
	NodeCount int            `json:"node_count,omitempty"`
	EdgeCount int            `json:"edge_count,omitempty"`
	SizeBytes int            `json:"size_bytes"`
	Preview   *recipePreview `json:"preview,omitempty"`
	raw       []byte         // validated source, batch-save only
}

type recipeZipPackage struct {
	Filename   string           `json:"filename,omitempty"`
	SHA256     string           `json:"sha256"`
	EntryCount int              `json:"entry_count"`
	JSONCount  int              `json:"json_count"`
	Items      []*recipeZipItem `json:"items"`
	OKCount    int              `json:"ok_count"`
	InvalidCnt int              `json:"invalid_count"`
	SkippedCnt int              `json:"skipped_count"`
}

type recipeZipRequest struct {
	Filename      string            `json:"filename"`
	ZipBase64     string            `json:"zip_base64"`
	ContentBase64 string            `json:"content_base64"`
	Select        []string          `json:"select"`
	Names         map[string]string `json:"names"`
}

// readRecipeZipRequest normalizes multipart / raw-zip / JSON-base64
// bodies into (zip bytes, filename, select, names).
func readRecipeZipRequest(w http.ResponseWriter, r *http.Request) ([]byte, *recipeZipRequest, bool) {
	// Bounded upload read: a stalled/slow body fails explicitly
	// instead of pinning the handler (SSE/chat are unaffected —
	// this deadline is per-connection read side, set only here).
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(2 * time.Minute))
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	req := &recipeZipRequest{}
	switch {
	case ct == "multipart/form-data":
		r.Body = http.MaxBytesReader(w, r.Body, maxRecipeZipBodyBytes)
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			writeErr(w, http.StatusBadRequest, "recipe_zip_bad_upload", "上传解析失败或超过上限："+err.Error())
			return nil, nil, false
		}
		defer r.MultipartForm.RemoveAll()
		file, header, err := r.FormFile("file")
		if err != nil {
			writeErr(w, http.StatusBadRequest, "recipe_zip_no_file", "缺少 file 字段（zip 文件）")
			return nil, nil, false
		}
		defer file.Close()
		raw, err := io.ReadAll(io.LimitReader(file, maxRecipeZipBytes+1))
		if err != nil || len(raw) > maxRecipeZipBytes {
			writeErr(w, http.StatusBadRequest, "recipe_zip_too_large", "zip 包超过 20MB 上限，已拒绝")
			return nil, nil, false
		}
		req.Filename = header.Filename
		req.Select = parseSelectField(r.FormValue("select"))
		if v := r.FormValue("names"); v != "" {
			_ = json.Unmarshal([]byte(v), &req.Names)
		}
		return raw, req, true
	case ct == "application/zip" || ct == "application/octet-stream" ||
		ct == "application/x-zip-compressed":
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRecipeZipBytes+1))
		if err != nil || len(raw) > maxRecipeZipBytes {
			writeErr(w, http.StatusBadRequest, "recipe_zip_too_large", "zip 包超过 20MB 上限，已拒绝")
			return nil, nil, false
		}
		req.Filename = r.URL.Query().Get("filename")
		req.Select = parseSelectField(r.URL.Query().Get("select"))
		return raw, req, true
	default: // JSON envelope with base64 payload (agent-friendly)
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRecipeZipBodyBytes))
		if err != nil {
			writeErr(w, http.StatusBadRequest, "recipe_zip_too_large", "请求超过上限，已拒绝（zip 本身上限 20MB）")
			return nil, nil, false
		}
		if err := json.Unmarshal(body, req); err != nil {
			writeErr(w, http.StatusBadRequest, "bad_json",
				"请求体须为 JSON {zip_base64}, multipart file, 或 application/zip 原始字节")
			return nil, nil, false
		}
		b64 := strings.TrimSpace(req.ZipBase64)
		if b64 == "" {
			b64 = strings.TrimSpace(req.ContentBase64)
		}
		if i := strings.Index(b64, ";base64,"); i >= 0 { // data URL
			b64 = b64[i+len(";base64,"):]
		}
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil || len(raw) == 0 {
			writeErr(w, http.StatusBadRequest, "recipe_zip_bad_base64", "zip_base64 不是合法 base64 或为空")
			return nil, nil, false
		}
		if len(raw) > maxRecipeZipBytes {
			writeErr(w, http.StatusBadRequest, "recipe_zip_too_large", "zip 包超过 20MB 上限，已拒绝")
			return nil, nil, false
		}
		return raw, req, true
	}
}

func parseSelectField(v string) []string {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	var arr []string
	if json.Unmarshal([]byte(v), &arr) == nil {
		return arr
	}
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// unsafeZipPath reports zip-slip shapes: absolute, drive-letter,
// backslash traversal, or any .. segment after cleaning.
func unsafeZipPath(name string) bool {
	if name == "" || strings.ContainsRune(name, 0) {
		return true
	}
	slash := strings.ReplaceAll(name, "\\", "/")
	if strings.HasPrefix(slash, "/") {
		return true
	}
	if len(slash) >= 2 && slash[1] == ':' { // C:/... or C:...
		return true
	}
	for _, seg := range strings.Split(slash, "/") {
		if seg == ".." {
			return true
		}
	}
	clean := path.Clean(slash)
	return clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/")
}

// scanRecipeZip validates the package and classifies every entry.
// A non-nil error means the whole package is unsafe/unreadable;
// per-file problems land in Items instead.
func scanRecipeZip(raw []byte, filename string) (*recipeZipPackage, error) {
	if len(raw) == 0 || len(raw) > maxRecipeZipBytes {
		return nil, &recipeError{"recipe_zip_too_large",
			fmt.Sprintf("zip 包大小须在 1B–%dMB 之间（当前 %d 字节）", maxRecipeZipBytes>>20, len(raw))}
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, &recipeError{"recipe_zip_invalid", "不是合法 zip 包：" + err.Error()}
	}
	if len(zr.File) > maxRecipeZipEntries {
		return nil, &recipeError{"recipe_zip_too_many_entries",
			fmt.Sprintf("zip 内条目数 %d 超过上限 %d", len(zr.File), maxRecipeZipEntries)}
	}
	sum := sha256.Sum256(raw)
	pkg := &recipeZipPackage{
		Filename: filename, SHA256: "sha256:" + hex.EncodeToString(sum[:]),
		EntryCount: len(zr.File), Items: []*recipeZipItem{},
	}
	seen := map[string]bool{}
	var total uint64
	var actualTotal uint64
	jsonCandidates := 0
	deadline := time.Now().Add(recipeZipScanTimeout)
	for _, f := range zr.File {
		if time.Now().After(deadline) {
			return nil, &recipeError{"recipe_zip_timeout",
				fmt.Sprintf("zip 扫描/解压超过 %s 时限，已拒绝整包（请减小包体积或拆分导入）", recipeZipScanTimeout)}
		}
		name := strings.ReplaceAll(f.Name, "\\", "/")
		if strings.HasSuffix(name, "/") {
			continue // directory entry
		}
		name = strings.TrimPrefix(name, "./")
		if strings.HasPrefix(name, "__MACOSX/") || path.Base(name) == ".DS_Store" {
			pkg.Items = append(pkg.Items, &recipeZipItem{
				Path: name, Status: "skipped", Code: "packaging_junk",
				Reason: "打包附带文件，已跳过"})
			continue
		}
		if unsafeZipPath(f.Name) || path.Clean(name) != name {
			return nil, &recipeError{"recipe_zip_unsafe_path",
				fmt.Sprintf("zip 内含不安全路径 %q，已拒绝整包", f.Name)}
		}
		if f.Mode()&fs.ModeSymlink != 0 {
			return nil, &recipeError{"recipe_zip_symlink",
				fmt.Sprintf("zip 内含符号链接 %q，已拒绝整包", name)}
		}
		if f.Flags&0x1 != 0 { // encrypted entry
			return nil, &recipeError{"recipe_zip_encrypted",
				fmt.Sprintf("zip 内文件 %q 已加密，不支持，已拒绝整包", name)}
		}
		if seen[strings.ToLower(name)] {
			return nil, &recipeError{"recipe_zip_duplicate",
				fmt.Sprintf("zip 内含重复路径 %q，已拒绝整包", name)}
		}
		seen[strings.ToLower(name)] = true
		total += f.UncompressedSize64
		if total > maxRecipeZipTotalBytes {
			return nil, &recipeError{"recipe_zip_bomb",
				fmt.Sprintf("zip 解压总大小超过 %dMB 上限（疑似 zip 炸弹），已拒绝整包", maxRecipeZipTotalBytes>>20)}
		}
		if f.CompressedSize64 > 0 && f.UncompressedSize64 > recipeZipBombFloorBytes &&
			f.UncompressedSize64/f.CompressedSize64 > recipeZipBombRatio {
			return nil, &recipeError{"recipe_zip_bomb",
				fmt.Sprintf("zip 内文件 %q 压缩比异常（疑似 zip 炸弹），已拒绝整包", name)}
		}

		item := &recipeZipItem{Path: name, SizeBytes: int(f.UncompressedSize64)}
		lower := strings.ToLower(name)
		switch {
		case strings.HasSuffix(lower, ".zip"):
			item.Status, item.Code = "skipped", "nested_zip"
			item.Reason = "嵌套 zip 不递归展开，请单独导入"
			pkg.Items = append(pkg.Items, item)
			continue
		case !strings.HasSuffix(lower, ".json"):
			item.Status, item.Code = "skipped", "not_json"
			item.Reason = "非 JSON 文件，已跳过"
			pkg.Items = append(pkg.Items, item)
			continue
		}
		jsonCandidates++
		if jsonCandidates > maxRecipeZipWorkflows {
			return nil, &recipeError{"recipe_zip_too_many_workflows",
				fmt.Sprintf("zip 内 JSON 超过 %d 个上限，请分包导入", maxRecipeZipWorkflows)}
		}
		if f.UncompressedSize64 > 1<<20 { // validateRecipe's own cap
			item.Status, item.Code = "invalid", "recipe_too_large"
			item.Reason = "单个配方超过 1MB 上限"
			pkg.Items = append(pkg.Items, item)
			continue
		}
		rc, err := f.Open()
		if err != nil {
			item.Status, item.Code = "invalid", "recipe_zip_unreadable"
			item.Reason = "条目打不开：" + err.Error()
			pkg.Items = append(pkg.Items, item)
			continue
		}
		data, err := io.ReadAll(io.LimitReader(rc, (1<<20)+1))
		rc.Close()
		if err != nil || len(data) > 1<<20 {
			item.Status, item.Code = "invalid", "recipe_zip_unreadable"
			item.Reason = "条目读取失败或超限"
			pkg.Items = append(pkg.Items, item)
			continue
		}
		actualTotal += uint64(len(data))
		if actualTotal > maxRecipeZipTotalBytes {
			return nil, &recipeError{"recipe_zip_bomb",
				fmt.Sprintf("zip 实际解压总大小超过 %dMB 上限，已拒绝整包", maxRecipeZipTotalBytes>>20)}
		}
		data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF}) // UTF-8 BOM
		preview, verr := validateRecipe(data)
		if verr != nil {
			code := "recipe_invalid"
			var re *recipeError
			if errors.As(verr, &re) {
				code = re.code
			}
			// JSON without nodes is some other config that rode
			// along in the package, not a broken workflow.
			if code == "recipe_no_nodes" || code == "recipe_bad_json" && !looksLikeWorkflow(data) {
				item.Status, item.Code = "skipped", "not_workflow"
				item.Reason = "不是工作流配方（无 nodes），已跳过"
			} else {
				item.Status, item.Code, item.Reason = "invalid", code, verr.Error()
			}
			pkg.Items = append(pkg.Items, item)
			continue
		}
		sanitizePreviewForStorage(preview)
		item.Status = "ok"
		item.Name = preview.Name
		item.NodeCount = len(preview.Nodes)
		item.EdgeCount = len(preview.Edges)
		item.Preview = preview
		item.raw = data
		pkg.Items = append(pkg.Items, item)
	}
	sort.SliceStable(pkg.Items, func(i, j int) bool {
		return pkg.Items[i].Path < pkg.Items[j].Path
	})
	for _, it := range pkg.Items {
		switch it.Status {
		case "ok":
			pkg.OKCount++
		case "invalid":
			pkg.InvalidCnt++
		default:
			pkg.SkippedCnt++
		}
		if strings.HasSuffix(strings.ToLower(it.Path), ".json") {
			pkg.JSONCount++
		}
	}
	return pkg, nil
}

func looksLikeWorkflow(data []byte) bool {
	return bytes.Contains(data, []byte(`"nodes"`))
}

func (pkg *recipeZipPackage) summary() map[string]any {
	return map[string]any{
		"filename": pkg.Filename, "sha256": pkg.SHA256,
		"entry_count": pkg.EntryCount, "json_count": pkg.JSONCount,
		"ok_count": pkg.OKCount, "invalid_count": pkg.InvalidCnt,
		"skipped_count": pkg.SkippedCnt,
	}
}

// POST /api/workflows/import-recipe-zip — preview every workflow in
// the package; persists and executes nothing.
func (s *Server) handleImportRecipeZipPreview(w http.ResponseWriter, r *http.Request) {
	raw, req, ok := readRecipeZipRequest(w, r)
	if !ok {
		return
	}
	pkg, err := scanRecipeZip(raw, req.Filename)
	if err != nil {
		writeRecipeErr(w, err)
		return
	}
	s.inc("recipe_zip_previews_total", nil)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "package": pkg.summary(), "items": pkg.Items,
		"hint": "逐个核对 items[].preview 后，POST /api/recipes/import-zip 带 select:[path...] 批量存入配方库（不带 select = 全部 ok 项）",
	})
}

// uniqueRecipeName: base, then "base 2", "base 3", ... within the
// name cap; taken is updated with the result.
func uniqueRecipeName(base string, taken map[string]bool) string {
	base = strings.TrimSpace(base)
	if base == "" {
		base = "导入的配方"
	}
	fit := func(suffix string) string {
		b := base
		if over := utf8.RuneCountInString(b) + utf8.RuneCountInString(suffix) - maxRecipeNameRunes; over > 0 {
			runes := []rune(b)
			b = strings.TrimSpace(string(runes[:len(runes)-over]))
		}
		return b + suffix
	}
	if candidate := fit(""); !taken[candidate] {
		taken[candidate] = true
		return candidate
	}
	for n := 2; ; n++ {
		if candidate := fit(fmt.Sprintf(" %d", n)); !taken[candidate] {
			taken[candidate] = true
			return candidate
		}
	}
}

// POST /api/recipes/import-zip — batch-save selected ok items into
// the recipe library (one atomic write; name collisions get a
// numeric suffix; invalid/skipped selections are reported, not
// saved; library capacity is checked all-or-nothing up front).
func (s *Server) handleImportRecipeZipSave(w http.ResponseWriter, r *http.Request) {
	raw, req, ok := readRecipeZipRequest(w, r)
	if !ok {
		return
	}
	pkg, err := scanRecipeZip(raw, req.Filename)
	if err != nil {
		writeRecipeErr(w, err)
		return
	}
	selected := map[string]bool{}
	for _, p := range req.Select {
		selected[strings.TrimSpace(p)] = true
	}
	toSave := []*recipeZipItem{}
	failed := []*recipeZipItem{}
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
			failed = append(failed, &recipeZipItem{
				Path: p, Status: "invalid", Code: "not_in_package",
				Reason: "select 指向包内不存在的路径"})
		}
	}
	if len(toSave) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "package": pkg.summary(), "saved": []any{},
			"failed": failed, "items": pkg.Items,
			"hint": "没有可保存的工作流（ok_count=0 或 select 未命中 ok 项）",
		})
		return
	}

	recipesMu.Lock()
	defer recipesMu.Unlock()
	recipes, err := loadRecipes(s.dataDir)
	if err != nil {
		writeRecipeStoreErr(w, err)
		return
	}
	if len(recipes)+len(toSave) > maxSavedRecipes {
		writeErr(w, http.StatusConflict, "recipe_library_full",
			fmt.Sprintf("配方库剩余容量 %d 条，不足以批量存入 %d 条，未保存任何一条，请先删除旧配方或缩小 select",
				maxSavedRecipes-len(recipes), len(toSave)))
		return
	}
	taken := map[string]bool{}
	for _, e := range recipes {
		taken[e.Name] = true
	}
	saved := make([]any, 0, len(toSave))
	entries := recipes
	for _, it := range toSave {
		name := ""
		if req.Names != nil {
			name = req.Names[it.Path]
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
			writeRecipeStoreErr(w, err)
			return
		}
		now := nextRecipeTime(entries)
		it.Preview.Name = name
		entry := &savedRecipe{
			ID: id, Name: name, CreatedAt: now, UpdatedAt: now, Preview: it.Preview,
		}
		entries = append(entries, entry)
		saved = append(saved, map[string]any{
			"path": it.Path, "recipe": entry.meta(),
		})
	}
	if err := saveRecipes(s.dataDir, entries); err != nil {
		writeRecipeStoreErr(w, err)
		return
	}
	s.inc("recipe_zip_imports_total", nil)
	s.logInfo("recipe_zip_imported", "filename", req.Filename,
		"saved", len(saved), "failed", len(failed), "sha256", pkg.SHA256)
	writeJSON(w, http.StatusCreated, map[string]any{
		"ok": true, "package": pkg.summary(),
		"saved": saved, "failed": failed,
	})
}
