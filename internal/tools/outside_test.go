package tools

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestOutsideRootWalkAndMove(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "a.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := NewRunner(ws, nil, nil)
	ops := NewFileOps(r)
	env, _ := ops.Run(context.Background(), "file_walk", map[string]any{"path": outside})
	if env.Status == "ok" {
		t.Fatal("outside walk without approval must fail")
	}
	ops = NewFileOps(r.WithAllowedRoots([]string{outside}, false))
	env, _ = ops.Run(context.Background(), "file_walk", map[string]any{"path": outside})
	if env.Status != "ok" {
		t.Fatalf("approved outside walk: %+v", env)
	}
	env, _ = ops.Run(context.Background(), "file_move", map[string]any{
		"plan": []any{map[string]any{
			"from": filepath.Join(outside, "a.txt"),
			"to":   filepath.Join(outside, "docs", "a.txt")}}})
	if env.Status != "ok" {
		t.Fatalf("approved outside move: %+v", env)
	}
	if _, err := os.Stat(filepath.Join(outside, "docs", "a.txt")); err != nil {
		t.Fatal(err)
	}
}

// P1-4: file_copy onto a symlink must replace the link, never
// follow it and truncate the target outside the workspace.
func TestFileCopySymlinkDoesNotWriteThrough(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	victim := filepath.Join(outside, "important.txt")
	if err := os.WriteFile(victim, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "evil.txt"), []byte("evil"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(ws, "link.txt")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	ops := NewFileOps(NewRunner(ws, nil, nil))
	env, _ := ops.Run(context.Background(), "file_copy", map[string]any{
		"from": "evil.txt", "to": "link.txt", "overwrite": true})
	if env.Status != "ok" {
		t.Fatalf("copy onto symlink should replace link: %+v", env)
	}
	raw, err := os.ReadFile(victim)
	if err != nil || string(raw) != "original" {
		t.Fatalf("outside target must be untouched, got %q err=%v", raw, err)
	}
	if fi, err := os.Lstat(filepath.Join(ws, "link.txt")); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("link.txt should now be a regular file: %v %v", fi, err)
	}
}
