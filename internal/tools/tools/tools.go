// Package tools implements the two P0 built-in tools (file_list,
// file_read — both read-only, confined to the workspace) and
// RunLimited, a subprocess runner that kills the whole process tree
// on timeout/cancellation and caps captured output.
//
// Security posture (design §16.5): this is "prevent accidents", not a
// sandbox against malicious code. Path confinement is checked on the
// fully resolved real path (symlinks evaluated), which stops ../,
// absolute paths and symlink escapes, but there is an inherent
// TOCTOU window between checking and opening; RunLimited's process
// group / Job Object stops runaway children, not a process that
// deliberately breaks away (setsid / breakaway). Real isolation needs
// a low-privilege account + ACLs, per the design doc.
package tools

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"lever/internal/infrastructure/errcode"
	"lever/internal/kernel"
	"lever/internal/observability/obs"
)

const (
	// MaxReadBytes caps file_read output (and the max_bytes input).
	MaxReadBytes = 256 << 10
	// DefaultReadBytes is used when max_bytes is not supplied.
	DefaultReadBytes = 64 << 10
	// MaxListEntries caps file_list output.
	MaxListEntries = 1000
)

// Runner executes built-in tool presets inside one workspace.
type Runner struct {
	workspace string // absolute, symlink-resolved; "" if initErr != nil
	// allowedRoots are extra absolute roots outside the workspace
	// the human explicitly approved / whitelisted (v0.24). Empty
	// by default: outside paths stay rejected.
	allowedRoots []string
	allowAny     bool // full-access mode only
	initErr      error
	log          obs.Logger
	metrics      *obs.Metrics
}

// WithAllowedRoots returns a clone confined to workspace + roots
// (or anywhere when allowAny, full-access mode). Roots are
// symlink-resolved when they exist.
func (r *Runner) WithAllowedRoots(roots []string, allowAny bool) *Runner {
	c := *r
	c.allowAny = allowAny
	for _, root := range roots {
		if root == "" {
			continue
		}
		abs, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		if real, err := filepath.EvalSymlinks(abs); err == nil {
			abs = real
		}
		c.allowedRoots = append(c.allowedRoots, filepath.Clean(abs))
	}
	return &c
}

func (r *Runner) withinAny(path string) bool {
	if r.allowAny {
		return true
	}
	if within(r.workspace, path) {
		return true
	}
	for _, root := range r.allowedRoots {
		if within(root, path) {
			return true
		}
	}
	return false
}

// NewRunner resolves workspace to its real absolute path. It never
// fails at construction (per contract signature); if the workspace is
// missing or not a directory, every Run fails closed with that error.
func NewRunner(workspace string, log obs.Logger, m *obs.Metrics) *Runner {
	r := &Runner{log: obs.OrNop(log), metrics: m}
	abs, err := filepath.Abs(workspace)
	if err != nil {
		r.initErr = fmt.Errorf("tools: workspace %q: %w", workspace, err)
		return r
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		r.initErr = fmt.Errorf("tools: workspace %q: %w", workspace, err)
		return r
	}
	st, err := os.Stat(real)
	if err != nil {
		r.initErr = fmt.Errorf("tools: workspace %q: %w", workspace, err)
		return r
	}
	if !st.IsDir() {
		r.initErr = fmt.Errorf("tools: workspace %q is not a directory", workspace)
		return r
	}
	r.workspace = real
	return r
}

// Run executes one preset. Expected tool failures (missing file, path
// escape, wrong type) return a failed Envelope and a nil error, so the
// summary reaches the node output; an unknown preset or a cancelled
// context returns a nil Envelope and an error (programming/policy
// faults, not tool results).
func (r *Runner) Run(ctx context.Context, preset string, inputs map[string]any) (*kernel.Envelope, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.initErr != nil {
		return failed(errcode.WorkspaceUnavailable, r.initErr.Error(), "fix the workspace directory and retry"), nil
	}
	start := time.Now()
	var env *kernel.Envelope
	var err error
	switch preset {
	case "file_list":
		env = r.fileList(inputs)
	case "file_read":
		env = r.fileRead(inputs)
	default:
		err = fmt.Errorf("tools: unknown preset %q", preset)
	}
	if r.metrics != nil {
		status := "error"
		if env != nil {
			status = env.Status
		}
		r.metrics.Inc("tool_runs_total", map[string]string{"preset": preset, "status": status})
		r.metrics.Observe("tool_duration_seconds", time.Since(start).Seconds(),
			map[string]string{"preset": preset})
	}
	if err != nil {
		r.log.Warn("tool.run_rejected", "preset", preset, "error", err.Error())
	} else {
		r.log.Info("tool.run", "preset", preset, "status", env.Status)
	}
	return env, err
}

func succeeded(summary string, data map[string]any, artifacts []string) *kernel.Envelope {
	if data == nil {
		data = map[string]any{}
	}
	if artifacts == nil {
		artifacts = []string{}
	}
	return &kernel.Envelope{Status: "ok", Summary: summary, Artifacts: artifacts, Data: data}
}

func failed(code, message, hint string) *kernel.Envelope {
	return &kernel.Envelope{
		Status:    "failed",
		Summary:   message,
		Artifacts: []string{},
		Data:      map[string]any{},
		Error:     &kernel.ErrInfo{Code: code, Message: message},
		NextHint:  hint,
	}
}

// resolve confines a user-supplied relative path to the workspace and
// returns its real absolute path. It rejects empty/NUL paths, absolute
// paths (POSIX, Windows drive and UNC forms, on any OS), lexical ../
// escapes, and — after evaluating symlinks — any real path outside
// the workspace. The target must exist.
func (r *Runner) resolve(p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("path is empty")
	}
	if strings.ContainsRune(p, '\x00') {
		return "", fmt.Errorf("path contains NUL")
	}
	joined := ""
	if filepath.IsAbs(p) || isWindowsAbs(p) {
		// Absolute paths INSIDE the workspace are allowed (v0.23
		// real-device bug); outside still rejected.
		joined = filepath.Clean(p)
		if !r.withinAny(joined) {
			return "", fmt.Errorf("absolute path outside workspace: %q (needs approval/whitelist for this path)", p)
		}
	} else {
		joined = filepath.Join(r.workspace, filepath.Clean(p))
	}
	if !r.withinAny(joined) {
		return "", fmt.Errorf("path escapes workspace: %q", p)
	}
	real, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return "", err
	}
	if !r.withinAny(real) {
		return "", fmt.Errorf("path escapes workspace via symlink: %q", p)
	}
	return real, nil
}

// isWindowsAbs catches C:\..., C:/... and \\server\share forms even
// when running on Linux, so a path crafted on one OS cannot slip
// through on the other.
func isWindowsAbs(p string) bool {
	if strings.HasPrefix(p, `\\`) {
		return true
	}
	return len(p) >= 3 && isASCIILetter(p[0]) && p[1] == ':' && (p[2] == '\\' || p[2] == '/')
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// within reports whether path is root itself or inside root.
// Both must be absolute and cleaned.
func within(root, path string) bool {
	if strings.EqualFold(path, root) ||
		strings.HasPrefix(strings.ToLower(path), strings.ToLower(root)+string(filepath.Separator)) {
		return true
	}
	if path == root {
		return true
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// relToWorkspace renders an absolute in-workspace path as a
// slash-separated relative path for envelopes/artifacts.
func (r *Runner) relToWorkspace(abs string) string {
	if !within(r.workspace, abs) {
		return filepath.ToSlash(abs) // approved outside root: keep absolute
	}
	rel, err := filepath.Rel(r.workspace, abs)
	if err != nil {
		return abs
	}
	return filepath.ToSlash(rel)
}

func stringInput(inputs map[string]any, key string) (string, bool) {
	v, ok := inputs[key]
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

// intInput accepts the numeric shapes JSON/programmatic callers use.
func intInput(inputs map[string]any, key string) (int64, bool, error) {
	v, ok := inputs[key]
	if !ok {
		return 0, false, nil
	}
	switch n := v.(type) {
	case int:
		return int64(n), true, nil
	case int64:
		return n, true, nil
	case float64:
		return int64(n), true, nil
	case float32:
		return int64(n), true, nil
	default:
		return 0, true, fmt.Errorf("%s must be a number, got %T", key, v)
	}
}

func (r *Runner) fileList(inputs map[string]any) *kernel.Envelope {
	p, ok := stringInput(inputs, "path")
	if !ok {
		if _, present := inputs["path"]; present {
			return failed(errcode.InvalidInput, "path must be a string", "pass path as a workspace-relative string")
		}
		p = "."
	}
	real, err := r.resolve(p)
	if err != nil {
		return failed(errcode.PathRejected, err.Error(), "use a path inside the workspace")
	}
	st, err := os.Stat(real)
	if err != nil {
		return failed(errcode.StatFailed, err.Error(), "")
	}
	if !st.IsDir() {
		return failed(errcode.NotADirectory, fmt.Sprintf("%q is not a directory", p), "use file_read for files")
	}
	entries, err := os.ReadDir(real)
	if err != nil {
		return failed(errcode.ReadFailed, err.Error(), "")
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	truncated := len(entries) > MaxListEntries
	if truncated {
		entries = entries[:MaxListEntries]
	}
	list := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		item := map[string]any{"name": e.Name(), "is_dir": e.IsDir()}
		// Lstat: report the link itself, never follow it (a symlink
		// may point outside; listing must not leak its target).
		if info, err := e.Info(); err == nil {
			// DirEntry.Info is lstat-equivalent for the entry itself
			// when it comes from ReadDir on most platforms; be explicit:
			if lst, lerr := os.Lstat(filepath.Join(real, e.Name())); lerr == nil {
				info = lst
			}
			item["size"] = info.Size()
			item["mod_time"] = info.ModTime().UTC().Format(time.RFC3339)
			item["is_symlink"] = info.Mode()&os.ModeSymlink != 0
		}
		list = append(list, item)
	}
	rel := r.relToWorkspace(real)
	return succeeded(
		fmt.Sprintf("listed %d entries in %s", len(list), rel),
		map[string]any{"path": rel, "entries": list, "truncated": truncated},
		[]string{},
	)
}

func (r *Runner) fileRead(inputs map[string]any) *kernel.Envelope {
	p, ok := stringInput(inputs, "path")
	if !ok || p == "" {
		return failed(errcode.InvalidInput, "path (string) is required", "pass a workspace-relative file path")
	}
	maxBytes := int64(DefaultReadBytes)
	if n, present, err := intInput(inputs, "max_bytes"); err != nil {
		return failed(errcode.InvalidInput, err.Error(), "")
	} else if present {
		if n <= 0 {
			return failed(errcode.InvalidInput, "max_bytes must be > 0", "")
		}
		maxBytes = n
	}
	if maxBytes > MaxReadBytes {
		maxBytes = MaxReadBytes
	}
	real, err := r.resolve(p)
	if err != nil {
		return failed(errcode.PathRejected, err.Error(), "use a path inside the workspace")
	}
	f, err := os.Open(real)
	if err != nil {
		return failed(errcode.OpenFailed, err.Error(), "")
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return failed(errcode.StatFailed, err.Error(), "")
	}
	if !st.Mode().IsRegular() {
		return failed(errcode.NotARegularFile, fmt.Sprintf("%q is not a regular file", p),
			"use file_list for directories; devices/pipes are not readable")
	}
	// Read one extra byte to detect truncation without loading the file.
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return failed(errcode.ReadFailed, err.Error(), "")
	}
	truncated := int64(len(data)) > maxBytes
	if truncated {
		data = data[:maxBytes]
	}
	rel := r.relToWorkspace(real)
	out := map[string]any{
		"path":      rel,
		"size":      st.Size(),
		"truncated": truncated,
	}
	if utf8.Valid(data) {
		out["encoding"] = "utf-8"
		out["content"] = string(data)
	} else {
		out["encoding"] = "base64"
		out["content"] = base64.StdEncoding.EncodeToString(data)
	}
	return succeeded(
		fmt.Sprintf("read %d bytes from %s (file size %d, truncated=%v)", len(data), rel, st.Size(), truncated),
		out,
		[]string{rel},
	)
}
