package api

// Zip package import for Skills-MCP: a .zip is unpacked and
// validated entirely in memory (nothing is written to disk,
// nothing is executed). Guards: package/entry/total size caps,
// entry count cap, zip-slip (absolute or .. paths), symlinks,
// duplicate paths, and a compression-ratio sanity check against
// zip bombs. The entry manifest (SKILL.md for skills, an MCP JSON
// for MCP) is located inside the package — a single wrapping
// folder is fine — and then flows through the same preview ->
// pending-approval path as pasted content. Bundled extra files
// (scripts etc.) are inventoried in the preview and folded into
// the skill content hash, but are never extracted or run.

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
)

const (
	maxZipPackageBytes = 20 << 20 // decoded .zip size
	maxZipEntries      = 500
	maxZipEntryBytes   = 10 << 20
	maxZipTotalBytes   = 50 << 20
	// capability import bodies carry base64 zip payloads.
	maxCapabilityBodyBytes = 32 << 20
	// Wall-clock budget for unpacking one package; past it the
	// import fails explicitly instead of hanging the handler.
	zipUnpackTimeout = 30 * time.Second
)

type zipEntryData struct {
	Name string
	Data []byte
}

type zipPackage struct {
	Entries     []zipEntryData // all files, for managed-dir extraction on import
	EntryText   string         // manifest content fed to the normal parser
	EntryName   string         // manifest path inside the zip
	Files       []string       // all regular files, sorted
	PackageHash string         // sha256 of the raw zip bytes
	Warnings    []string
}

func decodeCapabilityBody(w http.ResponseWriter, r *http.Request, v any) bool {
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(2 * time.Minute))
	r.Body = http.MaxBytesReader(w, r.Body, maxCapabilityBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", "请求体不是合法 JSON 或超过大小上限")
		return false
	}
	return true
}

// extractCapabilityZip validates and unpacks a base64 zip package,
// returning the manifest text for the requested kind ("" = sniff:
// SKILL.md wins, else MCP JSON).
func extractCapabilityZip(kind, b64 string) (*zipPackage, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return nil, fmt.Errorf("zip 内容不是合法 base64")
	}
	if len(raw) == 0 || len(raw) > maxZipPackageBytes {
		return nil, fmt.Errorf("zip 包大小须在 1B–%dMB 之间（当前 %d 字节）",
			maxZipPackageBytes>>20, len(raw))
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, fmt.Errorf("不是合法 zip 包：%w", err)
	}
	if len(zr.File) > maxZipEntries {
		return nil, fmt.Errorf("zip 内文件数 %d 超过上限 %d", len(zr.File), maxZipEntries)
	}
	sum := sha256.Sum256(raw)
	pkg := &zipPackage{PackageHash: "sha256:" + hex.EncodeToString(sum[:])}

	seen := map[string]bool{}
	// Windows-made zips often carry GBK-encoded entry names and
	// SKILL.md bodies; decode instead of surfacing mojibake.
	decodeText := func(b []byte) string {
		b = bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF}) // UTF-8 BOM
		if utf8.Valid(b) {
			return string(b)
		}
		if out, err := simplifiedchinese.GBK.NewDecoder().Bytes(b); err == nil {
			return string(out)
		}
		return string(b)
	}
	var total uint64
	var actualTotal uint64
	deadline := time.Now().Add(zipUnpackTimeout)
	type entry struct {
		name string
		data []byte
	}
	var entries []entry
	for _, f := range zr.File {
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("zip_import_timeout: zip 解压超过 %s 时限，已拒绝整包（请减小包体积或拆分导入）", zipUnpackTimeout)
		}
		name := strings.ReplaceAll(decodeText([]byte(f.Name)), "\\", "/")
		if strings.HasSuffix(name, "/") {
			continue // directory entry
		}
		name = strings.TrimPrefix(name, "./")
		if strings.HasPrefix(name, "__MACOSX/") || path.Base(name) == ".DS_Store" {
			continue // macOS packaging junk, not part of the package
		}
		clean := path.Clean(name)
		if clean != name || strings.HasPrefix(clean, "/") ||
			clean == ".." || strings.HasPrefix(clean, "../") {
			return nil, fmt.Errorf("zip 内含不安全路径 %q，已拒绝整包", f.Name)
		}
		if f.Mode()&0o170000 == 0o120000 { // symlink
			return nil, fmt.Errorf("zip 内含符号链接 %q，已拒绝整包", f.Name)
		}
		if seen[strings.ToLower(clean)] {
			return nil, fmt.Errorf("zip 内含重复路径 %q，已拒绝整包", clean)
		}
		seen[strings.ToLower(clean)] = true
		if f.UncompressedSize64 > maxZipEntryBytes {
			return nil, fmt.Errorf("zip 内文件 %q 解压后超过 %dMB 上限", clean, maxZipEntryBytes>>20)
		}
		total += f.UncompressedSize64
		if total > maxZipTotalBytes {
			return nil, fmt.Errorf("zip 解压总大小超过 %dMB 上限（疑似 zip 炸弹）", maxZipTotalBytes>>20)
		}
		if f.CompressedSize64 > 0 && f.UncompressedSize64 > (1<<20) &&
			f.UncompressedSize64/f.CompressedSize64 > 200 {
			return nil, fmt.Errorf("zip 内文件 %q 压缩比异常（疑似 zip 炸弹）", clean)
		}
		rc, err := f.Open()
		if err != nil {
			return nil, fmt.Errorf("zip 内文件 %q 打不开（加密包不支持）：%w", clean, err)
		}
		data, err := io.ReadAll(io.LimitReader(rc, maxZipEntryBytes+1))
		rc.Close()
		if err != nil || len(data) > maxZipEntryBytes {
			return nil, fmt.Errorf("zip 内文件 %q 读取失败或超限", clean)
		}
		actualTotal += uint64(len(data))
		if actualTotal > maxZipTotalBytes {
			return nil, fmt.Errorf("zip 实际解压总大小超过 %dMB 上限（疑似 zip 炸弹），已拒绝整包", maxZipTotalBytes>>20)
		}
		entries = append(entries, entry{clean, data})
		pkg.Entries = append(pkg.Entries, zipEntryData{clean, data})
		pkg.Files = append(pkg.Files, clean)
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("zip 包是空的")
	}
	sort.Strings(pkg.Files)

	base := func(n string) string { return strings.ToLower(path.Base(n)) }
	depth := func(n string) int { return strings.Count(n, "/") }
	// pick returns the shallowest entry matching pred; ambiguity at
	// the same depth is an error rather than a guess.
	pick := func(pred func(string) bool) (*entry, error) {
		var best *entry
		ambiguous := false
		for i := range entries {
			if !pred(entries[i].name) {
				continue
			}
			if best == nil || depth(entries[i].name) < depth(best.name) {
				best, ambiguous = &entries[i], false
			} else if depth(entries[i].name) == depth(best.name) {
				ambiguous = true
			}
		}
		if ambiguous {
			return nil, fmt.Errorf("zip 内有多个同级候选清单文件，请只保留一个或改用单文件导入")
		}
		return best, nil
	}

	var chosen *entry
	if kind != "mcp" {
		var err error
		chosen, err = pick(func(n string) bool { return base(n) == "skill.md" })
		if err != nil {
			return nil, err
		}
		if chosen == nil && kind == "skill" {
			// Fall back to a lone markdown / skill manifest JSON.
			chosen, err = pick(func(n string) bool {
				b := base(n)
				return b == "skill.json" || b == "manifest.json"
			})
			if err != nil {
				return nil, err
			}
		}
		if chosen == nil && kind == "skill" {
			var mds []entry
			for _, e := range entries {
				if strings.HasSuffix(base(e.name), ".md") && base(e.name) != "readme.md" {
					mds = append(mds, e)
				}
			}
			if len(mds) == 1 {
				chosen = &mds[0]
			}
		}
	}
	if chosen == nil && kind != "skill" {
		// MCP: prefer well-known names, else any JSON that parses
		// as an MCP config (mcpServers / command).
		var err error
		chosen, err = pick(func(n string) bool {
			switch base(n) {
			case "mcp.json", "mcp-servers.json", "server.json", ".mcp.json":
				return true
			}
			return false
		})
		if err != nil {
			return nil, err
		}
		if chosen == nil {
			for i := range entries {
				if !strings.HasSuffix(base(entries[i].name), ".json") {
					continue
				}
				s := string(entries[i].data)
				if strings.Contains(s, "mcpServers") || strings.Contains(s, `"command"`) {
					if chosen != nil {
						return nil, fmt.Errorf("zip 内有多个 MCP 配置 JSON，请只保留一个")
					}
					chosen = &entries[i]
				}
			}
		}
	}
	if chosen == nil {
		if kind == "mcp" {
			return nil, fmt.Errorf("zip 内没找到 MCP 配置（需要 mcp.json 或含 mcpServers/command 的 JSON；包内文件：%s）",
				strings.Join(pkg.Files, ", "))
		}
		return nil, fmt.Errorf("zip 内没找到 SKILL.md（包内文件：%s）", strings.Join(pkg.Files, ", "))
	}
	pkg.EntryName = chosen.name
	pkg.EntryText = decodeText(chosen.data)
	if len(pkg.Files) > 1 {
		pkg.Warnings = append(pkg.Warnings, fmt.Sprintf(
			"zip 包含 %d 个文件，以 %s 为清单；确认导入后整包解压到受管目录，预览阶段不落盘、不执行",
			len(pkg.Files), chosen.name))
	}
	return pkg, nil
}

// extractZipPackageToManagedDir writes a validated zip package to
// dataDir/capabilities/<kind>-<id>/ (entry's wrapping folder
// stripped), so bundled scripts/references actually exist for
// dsh. Paths were already zip-slip/symlink validated; re-checked
// here against the destination root. Returns the absolute dir.
func (s *Server) extractZipPackageToManagedDir(parsed *parsedCapability, id string) (string, error) {
	if len(parsed.Entries) == 0 {
		return "", nil
	}
	base := filepath.Join(s.dataDir, "capabilities", parsed.Kind+"-"+id)
	abs, err := filepath.Abs(base)
	if err != nil {
		return "", err
	}
	if err := os.RemoveAll(abs); err != nil {
		return "", err
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return "", err
	}
	root := ""
	if i := strings.LastIndex(parsed.Entry, "/"); i >= 0 {
		root = parsed.Entry[:i+1]
	}
	for _, e := range parsed.Entries {
		rel := strings.TrimPrefix(e.Name, root)
		if rel == "" || strings.HasPrefix(rel, "../") {
			continue
		}
		dst := filepath.Join(abs, filepath.FromSlash(rel))
		if dst != abs && !strings.HasPrefix(dst, abs+string(filepath.Separator)) {
			return "", fmt.Errorf("zip 路径逃逸受管目录：%q", e.Name)
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return "", err
		}
		if err := os.WriteFile(dst, e.Data, 0o600); err != nil {
			return "", err
		}
	}
	marker, _ := json.Marshal(map[string]any{
		"kind": parsed.Kind, "id": id, "package_hash": parsed.PkgHash,
		"entry": parsed.Entry, "files": parsed.Files, "managed_by": "lever"})
	_ = os.WriteFile(filepath.Join(abs, ".lever-package.json"), marker, 0o600)
	return abs, nil
}
