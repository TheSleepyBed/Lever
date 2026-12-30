// Package customnodes is the application layer for the custom
// node library (自定义节点库): register / replace / approve /
// instantiate / export / import use cases over the domain store
// (internal/workflow/customnode, persisted in
// dataDir/custom-nodes.json). The api layer only decodes requests
// and writes responses; provenance and approval rules live here:
//
//   - owner-created definitions (actor "user") are approved
//     immediately, no review;
//   - external definitions (agent / import) register as pending
//     one owner review, exact-hash duplicates are not re-reviewed;
//   - approval never travels with an exported file.
package customnodes

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"
	"time"

	"lever/internal/infrastructure/zipguard"
	"lever/internal/workflow/customnode"
)

// Service is the custom-node use-case set over one dataDir.
type Service struct {
	DataDir string
}

// ErrPendingApproval: an external definition was instantiated
// before the owner review that locks its hash.
var ErrPendingApproval = errors.New("外部自定义节点待主人审核一次后才能使用（POST /api/custom-nodes/{id}/approve）")

// List returns every definition, updated_at descending.
func (s *Service) List() ([]*customnode.Definition, error) {
	return customnode.List(s.DataDir)
}

// Create registers a definition. Provenance is decided by the
// caller from the authenticated request (actor "user" | "agent"),
// never claimed by the definition itself; owner-created
// definitions are approved on the spot.
func (s *Service) Create(def *customnode.Definition, actor string) (*customnode.Definition, error) {
	def.CreatedBy = actor
	created, err := customnode.Create(s.DataDir, def)
	if err != nil {
		return nil, err
	}
	if actor == "user" {
		created, err = customnode.Approve(s.DataDir, created.ID)
		if err != nil {
			return nil, err
		}
	}
	return created, nil
}

// Get returns one definition by id.
func (s *Service) Get(id string) (*customnode.Definition, error) {
	return customnode.Get(s.DataDir, id)
}

// Update fully replaces a definition (id immutable, version
// bumps, hash recomputed; existing canvas snapshots unaffected).
// Owner edits re-approve immediately, like Create.
func (s *Service) Update(id string, def *customnode.Definition, actor string) (*customnode.Definition, error) {
	def.CreatedBy = actor
	updated, err := customnode.Update(s.DataDir, id, def)
	if err != nil {
		return nil, err
	}
	if actor == "user" {
		updated, err = customnode.Approve(s.DataDir, updated.ID)
		if err != nil {
			return nil, err
		}
	}
	return updated, nil
}

// Delete removes the library entry only; instantiated canvas
// nodes keep their snapshot.
func (s *Service) Delete(id string) error {
	return customnode.Delete(s.DataDir, id)
}

// Approve is the owner review of an external definition: it locks
// the reviewed hash. The owner's own definitions never need it.
func (s *Service) Approve(id string) (*customnode.Definition, error) {
	return customnode.Approve(s.DataDir, id)
}

// Instantiate returns the definition and its canvas node template
// (type custom, preset=id, declared input defaults, output port
// names, hash-pinned snapshot). Unapproved external definitions
// are refused with ErrPendingApproval.
func (s *Service) Instantiate(id string) (*customnode.Definition, map[string]any, error) {
	def, err := customnode.Get(s.DataDir, id)
	if err != nil {
		return nil, nil, err
	}
	if !def.IsApproved() {
		return nil, nil, ErrPendingApproval
	}
	return def, def.Instantiate(), nil
}

// Export returns portable copies of one definition (id != "") or
// the whole library, with server-owned fields (approved_hash,
// timestamps) stripped so the bundle can be imported elsewhere.
func (s *Service) Export(id string) ([]*customnode.Definition, error) {
	var defs []*customnode.Definition
	if id != "" {
		def, err := customnode.Get(s.DataDir, id)
		if err != nil {
			return nil, err
		}
		defs = []*customnode.Definition{def}
	} else {
		var err error
		defs, err = customnode.List(s.DataDir)
		if err != nil {
			return nil, err
		}
	}
	out := make([]*customnode.Definition, 0, len(defs))
	for _, d := range defs {
		c := *d
		c.ApprovedHash = ""
		c.CreatedAt = time.Time{}
		c.UpdatedAt = time.Time{}
		out = append(out, &c)
	}
	return out, nil
}

// ZipBundle packs exported definitions as one zip of
// {"custom_nodes":[definition]} JSON files, one per definition.
func ZipBundle(defs []*customnode.Definition) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	used := map[string]bool{}
	for _, d := range defs {
		fn := d.ID + ".json"
		for i := 2; used[fn]; i++ {
			fn = fmt.Sprintf("%s-%d.json", d.ID, i)
		}
		used[fn] = true
		raw, _ := json.MarshalIndent(map[string]any{"custom_nodes": []*customnode.Definition{d}}, "", "  ")
		fw, err := zw.Create(fn)
		if err != nil {
			return nil, err
		}
		_, _ = fw.Write(append(raw, '\n'))
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ImportResult is one imported definition's outcome.
type ImportResult struct {
	ID     string `json:"id,omitempty"`
	Name   string `json:"name,omitempty"`
	Path   string `json:"path,omitempty"` // zip entry, when from a package
	Status string `json:"status"`         // pending_review | existing_approved | existing_pending | error
	Error  string `json:"error,omitempty"`
}

// ImportDefinitions registers external definitions (file,
// zip, workflow package, agent) as pending one owner review.
// A definition whose exact hash is already in the library is not
// duplicated and not re-reviewed. Owner-created definitions never
// pass through here (create/update are approval-free).
func (s *Service) ImportDefinitions(defs []customnode.Definition, source, zipPath string) []ImportResult {
	// Package definitions bundle inner definitions
	// (execution.workflow.custom_nodes + inner snapshots): those
	// register for review alongside the package, recursively.
	defs = flattenNestedCustomDefinitions(defs)
	results := make([]ImportResult, 0, len(defs))
	existing, _ := customnode.List(s.DataDir)
	byHash := map[string]*customnode.Definition{}
	for _, e := range existing {
		byHash[e.ComputeHash()] = e
	}
	for i := range defs {
		def := &defs[i]
		def.Version, def.Hash, def.ApprovedHash = 0, "", ""
		def.CreatedAt, def.UpdatedAt = time.Time{}, time.Time{}
		def.CreatedBy = source
		def.Normalize()
		if err := def.Validate(); err != nil {
			results = append(results, ImportResult{ID: def.ID, Name: def.Name, Path: zipPath, Status: "error", Error: err.Error()})
			continue
		}
		if e, ok := byHash[def.ComputeHash()]; ok {
			st := "existing_pending"
			if e.IsApproved() {
				st = "existing_approved"
			}
			results = append(results, ImportResult{ID: e.ID, Name: e.Name, Path: zipPath, Status: st})
			continue
		}
		created, err := customnode.Create(s.DataDir, def)
		if err != nil {
			results = append(results, ImportResult{ID: def.ID, Name: def.Name, Path: zipPath, Status: "error", Error: err.Error()})
			continue
		}
		byHash[created.ComputeHash()] = created
		results = append(results, ImportResult{ID: created.ID, Name: created.Name, Path: zipPath, Status: "pending_review"})
	}
	return results
}

// flattenNestedCustomDefinitions expands each definition with the
// definitions nested inside it (package custom_nodes and inner
// snapshots, recursively), outer first. Exact duplicates are left
// in place; ImportDefinitions dedupes by hash against the
// library as it registers.
func flattenNestedCustomDefinitions(defs []customnode.Definition) []customnode.Definition {
	out := make([]customnode.Definition, 0, len(defs))
	for i := range defs {
		out = append(out, defs[i])
		for _, nested := range defs[i].NestedDefinitions() {
			out = append(out, *nested)
		}
	}
	return out
}

// ParseJSON extracts definitions from one JSON document:
// {"custom_nodes":[...]}, a bare array, one definition, or a
// workflow recipe carrying custom_nodes.
func ParseJSON(body []byte) ([]customnode.Definition, error) {
	var bundle struct {
		CustomNodes []customnode.Definition `json:"custom_nodes"`
	}
	if json.Unmarshal(body, &bundle) == nil && len(bundle.CustomNodes) > 0 {
		return bundle.CustomNodes, nil
	}
	var defs []customnode.Definition
	if json.Unmarshal(body, &defs) == nil && len(defs) > 0 {
		return defs, nil
	}
	var one customnode.Definition
	if err := json.Unmarshal(body, &one); err != nil {
		return nil, err
	}
	return []customnode.Definition{one}, nil
}

// ImportZip scans a zip package in memory (same safety rules
// as workflow zip import: no zip-slip/symlinks/bombs, nothing
// extracted) and imports every .json entry's definitions.
func (s *Service) ImportZip(raw []byte, source string) ([]ImportResult, error) {
	if len(raw) == 0 || len(raw) > zipguard.MaxBytes {
		return nil, fmt.Errorf("zip 包大小须在 1B–%dMB 之间", zipguard.MaxBytes>>20)
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, fmt.Errorf("不是合法 zip 包：%w", err)
	}
	if len(zr.File) > zipguard.MaxEntries {
		return nil, fmt.Errorf("zip 内条目数超过上限 %d", zipguard.MaxEntries)
	}
	var results []ImportResult
	var total uint64
	seen := map[string]bool{}
	for _, f := range zr.File {
		name := strings.ReplaceAll(f.Name, "\\", "/")
		if strings.HasSuffix(name, "/") {
			continue
		}
		name = strings.TrimPrefix(name, "./")
		if strings.HasPrefix(name, "__MACOSX/") || path.Base(name) == ".DS_Store" {
			continue
		}
		if zipguard.UnsafePath(f.Name) || path.Clean(name) != name {
			return nil, fmt.Errorf("zip 内含不安全路径 %q，已拒绝整包", f.Name)
		}
		if f.Mode()&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("zip 内含符号链接 %q，已拒绝整包", name)
		}
		if seen[strings.ToLower(name)] {
			return nil, fmt.Errorf("zip 内含重复路径 %q，已拒绝整包", name)
		}
		seen[strings.ToLower(name)] = true
		total += f.UncompressedSize64
		if total > zipguard.MaxTotalBytes {
			return nil, fmt.Errorf("zip 解压总大小超过上限（疑似 zip 炸弹），已拒绝整包")
		}
		if !strings.HasSuffix(strings.ToLower(name), ".json") {
			results = append(results, ImportResult{Path: name, Status: "skipped", Error: "非 JSON 文件，已跳过"})
			continue
		}
		if f.UncompressedSize64 > 1<<20 {
			results = append(results, ImportResult{Path: name, Status: "error", Error: "单个文件超过 1MB 上限"})
			continue
		}
		rc, err := f.Open()
		if err != nil {
			results = append(results, ImportResult{Path: name, Status: "error", Error: err.Error()})
			continue
		}
		data, err := io.ReadAll(io.LimitReader(rc, (1<<20)+1))
		rc.Close()
		if err != nil || len(data) > 1<<20 {
			results = append(results, ImportResult{Path: name, Status: "error", Error: "条目读取失败或超限"})
			continue
		}
		data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
		defs, err := ParseJSON(data)
		if err != nil {
			results = append(results, ImportResult{Path: name, Status: "error", Error: "不是自定义节点 JSON：" + err.Error()})
			continue
		}
		results = append(results, s.ImportDefinitions(defs, source, name)...)
		if len(results) > 200 {
			return nil, fmt.Errorf("一次最多导入 200 个自定义节点")
		}
	}
	return results, nil
}
