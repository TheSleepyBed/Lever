package recipes

// Workflow zip import （工作流压缩包一键导入）: one .zip may carry many
// recipe/workflow JSON files (any folder depth). The package is
// validated entirely in memory — nothing is extracted to disk and
// nothing is executed — then every .json entry is classified:
//
//   ok       a valid workflow recipe (full preview, secrets stripped
//            by the same Validate gate as single-file import)
//   invalid  looks like a workflow (has nodes) but failed validation
//   skipped  not a workflow at all (non-JSON, nested zip, JSON
//            without nodes, macOS junk) — listed, never fatal
//
// An unsafe package (zip-slip paths, symlinks, duplicates, size /
// entry-count / compression-ratio bombs) is rejected whole. Preview
// persists nothing; batch save writes only the selected ok items
// into the saved-recipe library in one atomic library write.

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"lever/internal/infrastructure/errcode"
	"lever/internal/infrastructure/zipguard"
)

const (
	maxRecipeZipWorkflows = 100 // .json candidates per package
	recipeZipBombRatio    = 200
	// Hard wall-clock budget for scanning/decompressing one
	// package: a crafted zip must fail with an explicit timeout
	// error instead of pinning the request handler.
	recipeZipScanTimeout    = 30 * time.Second
	recipeZipBombFloorBytes = 1 << 20
)

type ZipItem struct {
	Path      string   `json:"path"`
	Status    string   `json:"status"` // ok | invalid | skipped
	Code      string   `json:"code,omitempty"`
	Reason    string   `json:"reason,omitempty"`
	Name      string   `json:"name,omitempty"`
	NodeCount int      `json:"node_count,omitempty"`
	EdgeCount int      `json:"edge_count,omitempty"`
	SizeBytes int      `json:"size_bytes"`
	Preview   *Preview `json:"preview,omitempty"`
	raw       []byte   // validated source, batch-save only
}

type ZipPackage struct {
	Filename   string     `json:"filename,omitempty"`
	SHA256     string     `json:"sha256"`
	EntryCount int        `json:"entry_count"`
	JSONCount  int        `json:"json_count"`
	Items      []*ZipItem `json:"items"`
	OKCount    int        `json:"ok_count"`
	InvalidCnt int        `json:"invalid_count"`
	SkippedCnt int        `json:"skipped_count"`
}

// scanRecipeZip validates the package and classifies every entry.
// A non-nil error means the whole package is unsafe/unreadable;
// per-file problems land in Items instead.
func ScanZip(raw []byte, filename string) (*ZipPackage, error) {
	if len(raw) == 0 || len(raw) > zipguard.MaxBytes {
		return nil, &Error{"recipe_zip_too_large",
			fmt.Sprintf("zip 包大小须在 1B–%dMB 之间（当前 %d 字节）", zipguard.MaxBytes>>20, len(raw))}
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, &Error{"recipe_zip_invalid", "不是合法 zip 包：" + err.Error()}
	}
	if len(zr.File) > zipguard.MaxEntries {
		return nil, &Error{"recipe_zip_too_many_entries",
			fmt.Sprintf("zip 内条目数 %d 超过上限 %d", len(zr.File), zipguard.MaxEntries)}
	}
	sum := sha256.Sum256(raw)
	pkg := &ZipPackage{
		Filename: filename, SHA256: "sha256:" + hex.EncodeToString(sum[:]),
		EntryCount: len(zr.File), Items: []*ZipItem{},
	}
	seen := map[string]bool{}
	var total uint64
	var actualTotal uint64
	jsonCandidates := 0
	deadline := time.Now().Add(recipeZipScanTimeout)
	for _, f := range zr.File {
		if time.Now().After(deadline) {
			return nil, &Error{"recipe_zip_timeout",
				fmt.Sprintf("zip 扫描/解压超过 %s 时限，已拒绝整包（请减小包体积或拆分导入）", recipeZipScanTimeout)}
		}
		name := strings.ReplaceAll(f.Name, "\\", "/")
		if strings.HasSuffix(name, "/") {
			continue // directory entry
		}
		name = strings.TrimPrefix(name, "./")
		if strings.HasPrefix(name, "__MACOSX/") || path.Base(name) == ".DS_Store" {
			pkg.Items = append(pkg.Items, &ZipItem{
				Path: name, Status: "skipped", Code: errcode.PackagingJunk,
				Reason: "打包附带文件，已跳过"})
			continue
		}
		if zipguard.UnsafePath(f.Name) || path.Clean(name) != name {
			return nil, &Error{"recipe_zip_unsafe_path",
				fmt.Sprintf("zip 内含不安全路径 %q，已拒绝整包", f.Name)}
		}
		if f.Mode()&fs.ModeSymlink != 0 {
			return nil, &Error{"recipe_zip_symlink",
				fmt.Sprintf("zip 内含符号链接 %q，已拒绝整包", name)}
		}
		if f.Flags&0x1 != 0 { // encrypted entry
			return nil, &Error{"recipe_zip_encrypted",
				fmt.Sprintf("zip 内文件 %q 已加密，不支持，已拒绝整包", name)}
		}
		if seen[strings.ToLower(name)] {
			return nil, &Error{"recipe_zip_duplicate",
				fmt.Sprintf("zip 内含重复路径 %q，已拒绝整包", name)}
		}
		seen[strings.ToLower(name)] = true
		total += f.UncompressedSize64
		if total > zipguard.MaxTotalBytes {
			return nil, &Error{"recipe_zip_bomb",
				fmt.Sprintf("zip 解压总大小超过 %dMB 上限（疑似 zip 炸弹），已拒绝整包", zipguard.MaxTotalBytes>>20)}
		}
		if f.CompressedSize64 > 0 && f.UncompressedSize64 > recipeZipBombFloorBytes &&
			f.UncompressedSize64/f.CompressedSize64 > recipeZipBombRatio {
			return nil, &Error{"recipe_zip_bomb",
				fmt.Sprintf("zip 内文件 %q 压缩比异常（疑似 zip 炸弹），已拒绝整包", name)}
		}

		item := &ZipItem{Path: name, SizeBytes: int(f.UncompressedSize64)}
		lower := strings.ToLower(name)
		switch {
		case strings.HasSuffix(lower, ".zip"):
			item.Status, item.Code = errcode.Skipped, "nested_zip"
			item.Reason = "嵌套 zip 不递归展开，请单独导入"
			pkg.Items = append(pkg.Items, item)
			continue
		case !strings.HasSuffix(lower, ".json"):
			item.Status, item.Code = errcode.Skipped, "not_json"
			item.Reason = "非 JSON 文件，已跳过"
			pkg.Items = append(pkg.Items, item)
			continue
		}
		jsonCandidates++
		if jsonCandidates > maxRecipeZipWorkflows {
			return nil, &Error{"recipe_zip_too_many_workflows",
				fmt.Sprintf("zip 内 JSON 超过 %d 个上限，请分包导入", maxRecipeZipWorkflows)}
		}
		if f.UncompressedSize64 > 1<<20 { // Validate's own cap
			item.Status, item.Code = errcode.Invalid, "recipe_too_large"
			item.Reason = "单个配方超过 1MB 上限"
			pkg.Items = append(pkg.Items, item)
			continue
		}
		rc, err := f.Open()
		if err != nil {
			item.Status, item.Code = errcode.Invalid, "recipe_zip_unreadable"
			item.Reason = "条目打不开：" + err.Error()
			pkg.Items = append(pkg.Items, item)
			continue
		}
		data, err := io.ReadAll(io.LimitReader(rc, (1<<20)+1))
		rc.Close()
		if err != nil || len(data) > 1<<20 {
			item.Status, item.Code = errcode.Invalid, "recipe_zip_unreadable"
			item.Reason = "条目读取失败或超限"
			pkg.Items = append(pkg.Items, item)
			continue
		}
		actualTotal += uint64(len(data))
		if actualTotal > zipguard.MaxTotalBytes {
			return nil, &Error{"recipe_zip_bomb",
				fmt.Sprintf("zip 实际解压总大小超过 %dMB 上限，已拒绝整包", zipguard.MaxTotalBytes>>20)}
		}
		data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF}) // UTF-8 BOM
		preview, verr := Validate(data)
		if verr != nil {
			code := errcode.RecipeInvalid
			var re *Error
			if errors.As(verr, &re) {
				code = re.Code
			}
			// JSON without nodes is some other config that rode
			// along in the package, not a broken workflow.
			if code == errcode.RecipeNoNodes || code == errcode.RecipeBadJSON && !looksLikeWorkflow(data) {
				item.Status, item.Code = errcode.Skipped, "not_workflow"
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

func (pkg *ZipPackage) Summary() map[string]any {
	return map[string]any{
		"filename": pkg.Filename, "sha256": pkg.SHA256,
		"entry_count": pkg.EntryCount, "json_count": pkg.JSONCount,
		"ok_count": pkg.OKCount, "invalid_count": pkg.InvalidCnt,
		"skipped_count": pkg.SkippedCnt,
	}
}

// POST /api/workflows/import-recipe-zip — preview every workflow in

// uniqueRecipeName: base, then "base 2", "base 3", ... within the
// name cap; taken is updated with the result.
func uniqueRecipeName(base string, taken map[string]bool) string {
	base = strings.TrimSpace(base)
	if base == "" {
		base = "导入的配方"
	}
	fit := func(suffix string) string {
		b := base
		if over := utf8.RuneCountInString(b) + utf8.RuneCountInString(suffix) - MaxNameRunes; over > 0 {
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
