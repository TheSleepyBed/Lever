package atomicfile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteFileReplacesWithPermAndNoTempLeft(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "store.json")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(path, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "new" {
		t.Fatalf("content %q err %v", raw, err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("perm %v, want 0600", info.Mode().Perm())
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}
}

func TestWriteFileMissingDirErrors(t *testing.T) {
	// Directory creation is the caller's job; a missing dir is an
	// error, never a silent MkdirAll with guessed permissions.
	if err := WriteFile(filepath.Join(t.TempDir(), "nope", "f"), []byte("x"), 0o600); err == nil {
		t.Fatal("expected error for missing directory")
	}
}

func TestPreserveCorruptKeepsBothCopies(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "index.json")
	if err := os.WriteFile(path, []byte("bad1"), 0o600); err != nil {
		t.Fatal(err)
	}
	kept1 := PreserveCorrupt(path)
	if kept1 == path {
		t.Fatal("corrupt file not moved aside")
	}
	if err := os.WriteFile(path, []byte("bad2"), 0o600); err != nil {
		t.Fatal(err)
	}
	kept2 := PreserveCorrupt(path)
	if kept2 == kept1 || kept2 == path {
		t.Fatalf("second preserve overwrote first: %s vs %s", kept1, kept2)
	}
	for p, want := range map[string]string{kept1: "bad1", kept2: "bad2"} {
		raw, err := os.ReadFile(p)
		if err != nil || string(raw) != want {
			t.Fatalf("%s = %q err %v, want %q", p, raw, err, want)
		}
	}
}
