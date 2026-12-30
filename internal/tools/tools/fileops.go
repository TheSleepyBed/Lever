package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"lever/internal/infrastructure/atomicfile"
	"lever/internal/infrastructure/errcode"
	"lever/internal/kernel"
)

// File node operations (P1-12): write / move / copy / walk / trash,
// confined to the workspace exactly like file_list/file_read.
// There is no permanent-delete operation: file_trash moves into
// .trash/ inside the workspace. Overwriting requires explicit
// overwrite=true. Every mutating op returns artifact metadata
// (path + SHA-256 + size) for the artifact index; contents stay on
// disk, never in model context beyond bounded reads.

const (
	// MaxWriteBytes caps one file_write payload.
	MaxWriteBytes = 8 << 20
	// MaxWalkEntries caps file_walk output.
	MaxWalkEntries = 2000
	// TrashDirName is the in-workspace recycle bin.
	TrashDirName = ".trash"
)

// ArtifactInfo describes one produced file for the artifact index.
type ArtifactInfo struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// FileOps extends Runner with mutating file presets. It shares the
// Runner's workspace confinement.
type FileOps struct{ r *Runner }

func NewFileOps(r *Runner) *FileOps { return &FileOps{r: r} }

// Presets lists file node presets.
func FilePresets() []string {
	return []string{"file_list", "file_read", "file_write", "file_move",
		"file_copy", "file_walk", "file_trash"}
}

// Run executes one file preset. Inputs by preset:
//
//	file_write {path, content, overwrite?}
//	file_move  {from, to, overwrite?}   (also {plan:[{from,to}...]} batch)
//	file_copy  {from, to, overwrite?}
//	file_walk  {path?, max_entries?}
//	file_trash {path}
//
// file_list/file_read delegate to the Runner. Expected failures
// return a failed envelope; unknown preset returns an error.
func (f *FileOps) Run(ctx context.Context, preset string, inputs map[string]any) (*kernel.Envelope, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f.r.initErr != nil {
		return failed(errcode.WorkspaceUnavailable, f.r.initErr.Error(), ""), nil
	}
	switch preset {
	case "file_list", "file_read":
		return f.r.Run(ctx, preset, inputs)
	case "file_write":
		return f.fileWrite(inputs), nil
	case "file_move":
		return f.fileMove(inputs), nil
	case "file_copy":
		return f.fileCopy(inputs), nil
	case "file_walk":
		return f.fileWalk(inputs), nil
	case "file_trash":
		return f.fileTrash(inputs), nil
	default:
		return nil, fmt.Errorf("tools: unknown file preset %q", preset)
	}
}

// resolveNew confines a destination path that may not exist yet: the
// parent must resolve inside the workspace, and the final element
// must be a plain name (no separators, no ..).
func (r *Runner) resolveNew(p string) (string, error) {
	if p == "" || strings.ContainsRune(p, '\x00') {
		return "", fmt.Errorf("path is empty or contains NUL")
	}
	clean := filepath.Clean(p)
	joined := ""
	if filepath.IsAbs(p) || isWindowsAbs(p) {
		joined = clean
		if !r.withinAny(joined) {
			return "", fmt.Errorf("absolute path outside workspace: %q (needs approval/whitelist for this path)", p)
		}
	} else {
		joined = filepath.Join(r.workspace, clean)
	}
	if !r.withinAny(joined) {
		return "", fmt.Errorf("path escapes workspace: %q", p)
	}
	// The parent may not exist yet (write creates it). Resolve the
	// nearest existing ancestor and check confinement there; the
	// remaining tail is plain names under it.
	ancestor := filepath.Dir(joined)
	var tail []string
	for {
		realAncestor, err := filepath.EvalSymlinks(ancestor)
		if err == nil {
			if !r.withinAny(realAncestor) {
				return "", fmt.Errorf("path escapes workspace via symlink: %q", p)
			}
			parts := append([]string{realAncestor}, tail...)
			parts = append(parts, filepath.Base(joined))
			return filepath.Join(parts...), nil
		}
		parent := filepath.Dir(ancestor)
		if parent == ancestor {
			return "", fmt.Errorf("parent directory of %q: %w", p, err)
		}
		tail = append([]string{filepath.Base(ancestor)}, tail...)
		ancestor = parent
	}
}

func boolInput(inputs map[string]any, key string) bool {
	v, _ := inputs[key].(bool)
	return v
}

func hashBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hashPath(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	size, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), size, nil
}

func (f *FileOps) artifact(abs string) ArtifactInfo {
	hash, size, err := hashPath(abs)
	if err != nil {
		return ArtifactInfo{Path: f.r.relToWorkspace(abs)}
	}
	return ArtifactInfo{Path: f.r.relToWorkspace(abs), SHA256: hash, Size: size}
}

func artifactData(a ArtifactInfo) map[string]any {
	return map[string]any{"path": a.Path, "sha256": a.SHA256, "size": a.Size}
}

func (f *FileOps) fileWrite(inputs map[string]any) *kernel.Envelope {
	p, ok := stringInput(inputs, "path")
	if !ok || p == "" {
		return failed(errcode.InvalidInput, "path (string) is required", "")
	}
	content, ok := stringInput(inputs, "content")
	if !ok {
		return failed(errcode.InvalidInput, "content (string) is required", "")
	}
	if len(content) > MaxWriteBytes {
		return failed(errcode.TooLarge, fmt.Sprintf("content %d bytes exceeds cap %d", len(content), MaxWriteBytes), "write in chunks or via a tool")
	}
	dest, err := f.r.resolveNew(p)
	if err != nil {
		return failed(errcode.PathRejected, err.Error(), "use a path inside the workspace")
	}
	if _, err := os.Lstat(dest); err == nil && !boolInput(inputs, "overwrite") {
		return failed(errcode.AlreadyExists, fmt.Sprintf("%q already exists; pass overwrite=true to replace", p), "")
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return failed(errcode.MkdirFailed, err.Error(), "")
	}
	// Atomic replace (strict: rename replaces a symlink dest
	// itself instead of following it outside the workspace).
	if err := atomicfile.WriteFileStrict(dest, []byte(content), 0o600); err != nil {
		return failed(errcode.WriteFailed, err.Error(), "")
	}
	a := ArtifactInfo{Path: f.r.relToWorkspace(dest), SHA256: hashBytes([]byte(content)), Size: int64(len(content))}
	return succeeded(fmt.Sprintf("wrote %d bytes to %s", a.Size, a.Path),
		map[string]any{"artifact": artifactData(a)}, []string{a.Path})
}

func (f *FileOps) moveOne(from, to string, overwrite bool) (ArtifactInfo, error) {
	src, err := f.r.resolve(from)
	if err != nil {
		return ArtifactInfo{}, err
	}
	dest, err := f.r.resolveNew(to)
	if err != nil {
		return ArtifactInfo{}, err
	}
	if src == dest {
		return ArtifactInfo{}, fmt.Errorf("source and destination are the same")
	}
	if _, err := os.Lstat(dest); err == nil && !overwrite {
		return ArtifactInfo{}, fmt.Errorf("destination %q already exists; pass overwrite=true", to)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return ArtifactInfo{}, err
	}
	if err := os.Rename(src, dest); err != nil {
		return ArtifactInfo{}, err
	}
	return f.artifact(dest), nil
}

func (f *FileOps) fileMove(inputs map[string]any) *kernel.Envelope {
	overwrite := boolInput(inputs, "overwrite")
	// Batch form from folder-organize plans: {plan:[{from,to},...]}.
	if rawPlan, ok := inputs["plan"]; ok {
		plan, ok := rawPlan.([]any)
		if !ok {
			if typed, tok := rawPlan.([]map[string]any); tok {
				plan = make([]any, len(typed))
				for i, m := range typed {
					plan[i] = m
				}
				ok = true
			}
		}
		if !ok {
			return failed(errcode.InvalidInput, "plan must be an array of {from,to}", "")
		}
		if len(plan) == 0 {
			return failed(errcode.InvalidInput, "plan is empty: model produced no moves", "check plan node output data.moves")
		}
		if len(plan) > MaxWalkEntries {
			return failed(errcode.TooLarge, "plan exceeds entry cap", "")
		}
		// Validate every move before performing any (all-or-nothing
		// as far as path checks can guarantee).
		type mv struct{ from, to string }
		var moves []mv
		for i, item := range plan {
			m, ok := item.(map[string]any)
			if !ok {
				return failed(errcode.InvalidInput, fmt.Sprintf("plan[%d] must be an object", i), "")
			}
			from, _ := m["from"].(string)
			to, _ := m["to"].(string)
			if from == "" || to == "" {
				return failed(errcode.InvalidInput, fmt.Sprintf("plan[%d] needs from and to", i), "")
			}
			if _, err := f.r.resolve(from); err != nil {
				return failed(errcode.PathRejected, fmt.Sprintf("plan[%d].from: %s", i, err), "")
			}
			if _, err := f.r.resolveNew(to); err != nil {
				return failed(errcode.PathRejected, fmt.Sprintf("plan[%d].to: %s", i, err), "")
			}
			moves = append(moves, mv{from, to})
		}
		var artifacts []string
		var infos []map[string]any
		for _, m := range moves {
			a, err := f.moveOne(m.from, m.to, overwrite)
			if err != nil {
				return failed(errcode.MoveFailed,
					fmt.Sprintf("moved %d of %d then failed: %s", len(artifacts), len(moves), err), "")
			}
			artifacts = append(artifacts, a.Path)
			infos = append(infos, artifactData(a))
		}
		return succeeded(fmt.Sprintf("moved %d files", len(moves)),
			map[string]any{"artifacts": infos}, artifacts)
	}
	from, _ := stringInput(inputs, "from")
	to, _ := stringInput(inputs, "to")
	if from == "" || to == "" {
		return failed(errcode.InvalidInput, "from and to (strings) are required", "")
	}
	a, err := f.moveOne(from, to, overwrite)
	if err != nil {
		return failed(errcode.MoveFailed, err.Error(), "")
	}
	return succeeded(fmt.Sprintf("moved %s to %s", from, a.Path),
		map[string]any{"artifact": artifactData(a)}, []string{a.Path})
}

func (f *FileOps) fileCopy(inputs map[string]any) *kernel.Envelope {
	from, _ := stringInput(inputs, "from")
	to, _ := stringInput(inputs, "to")
	if from == "" || to == "" {
		return failed(errcode.InvalidInput, "from and to (strings) are required", "")
	}
	src, err := f.r.resolve(from)
	if err != nil {
		return failed(errcode.PathRejected, err.Error(), "")
	}
	st, err := os.Stat(src)
	if err != nil || !st.Mode().IsRegular() {
		return failed(errcode.NotARegularFile, fmt.Sprintf("%q is not a regular file", from), "")
	}
	dest, err := f.r.resolveNew(to)
	if err != nil {
		return failed(errcode.PathRejected, err.Error(), "")
	}
	if _, err := os.Lstat(dest); err == nil && !boolInput(inputs, "overwrite") {
		return failed(errcode.AlreadyExists, fmt.Sprintf("%q already exists; pass overwrite=true", to), "")
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return failed(errcode.MkdirFailed, err.Error(), "")
	}
	if st, err := os.Lstat(dest); err == nil && st.IsDir() {
		return failed(errcode.AlreadyExists, fmt.Sprintf("destination %q is a directory", to), "")
	}
	in, err := os.Open(src)
	if err != nil {
		return failed(errcode.OpenFailed, err.Error(), "")
	}
	defer in.Close()
	// Atomic replace (strict, like file_write): if dest is a
	// symlink, rename replaces the link itself instead of
	// following it and truncating a target outside the
	// workspace (P1-4).
	if err := atomicfile.CopyFileStrict(dest, in, 0o600); err != nil {
		return failed(errcode.CopyFailed, err.Error(), "")
	}
	a := f.artifact(dest)
	return succeeded(fmt.Sprintf("copied %s to %s (%d bytes)", from, a.Path, a.Size),
		map[string]any{"artifact": artifactData(a)}, []string{a.Path})
}

func (f *FileOps) fileWalk(inputs map[string]any) *kernel.Envelope {
	p, ok := stringInput(inputs, "path")
	if !ok || p == "" {
		p = "."
	}
	maxEntries := MaxWalkEntries
	if n, present, err := intInput(inputs, "max_entries"); err == nil && present && n > 0 {
		if int(n) < maxEntries {
			maxEntries = int(n)
		}
	}
	root, err := f.r.resolve(p)
	if err != nil {
		return failed(errcode.PathRejected, err.Error(), "")
	}
	var entries []map[string]any
	truncated := false
	walkErr := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable entries are skipped, not fatal
		}
		if path == root {
			return nil
		}
		// Never descend into the trash bin or through symlinks.
		if d.IsDir() && d.Name() == TrashDirName && filepath.Dir(path) == f.r.workspace {
			return filepath.SkipDir
		}
		if len(entries) >= maxEntries {
			truncated = true
			return filepath.SkipAll
		}
		item := map[string]any{
			"path":   f.r.relToWorkspace(path),
			"is_dir": d.IsDir(),
		}
		if info, err := d.Info(); err == nil {
			item["size"] = info.Size()
			item["is_symlink"] = info.Mode()&os.ModeSymlink != 0
		}
		entries = append(entries, item)
		return nil
	})
	if walkErr != nil {
		return failed(errcode.WalkFailed, walkErr.Error(), "")
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i]["path"].(string) < entries[j]["path"].(string)
	})
	if entries == nil {
		entries = []map[string]any{}
	}
	return succeeded(fmt.Sprintf("walked %d entries under %s", len(entries), f.r.relToWorkspace(root)),
		map[string]any{"entries": entries, "truncated": truncated}, []string{})
}

func (f *FileOps) fileTrash(inputs map[string]any) *kernel.Envelope {
	p, ok := stringInput(inputs, "path")
	if !ok || p == "" {
		return failed(errcode.InvalidInput, "path (string) is required", "")
	}
	src, err := f.r.resolve(p)
	if err != nil {
		return failed(errcode.PathRejected, err.Error(), "")
	}
	if src == f.r.workspace {
		return failed(errcode.PathRejected, "refusing to trash the workspace root", "")
	}
	trashDir := filepath.Join(f.r.workspace, TrashDirName)
	if err := os.MkdirAll(trashDir, 0o755); err != nil {
		return failed(errcode.MkdirFailed, err.Error(), "")
	}
	dest := filepath.Join(trashDir,
		fmt.Sprintf("%s-%d", filepath.Base(src), time.Now().UnixNano()))
	if err := os.Rename(src, dest); err != nil {
		return failed(errcode.TrashFailed, err.Error(), "")
	}
	rel := f.r.relToWorkspace(dest)
	return succeeded(fmt.Sprintf("moved %s to trash (%s); not permanently deleted", p, rel),
		map[string]any{"trashed_to": rel}, []string{rel})
}
