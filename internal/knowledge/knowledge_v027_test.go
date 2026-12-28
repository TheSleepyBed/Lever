package knowledge

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// R04-05: a truncated index.json must fail Open and be preserved,
// never silently start empty and overwrite it on the next save.
func TestOpenCorruptIndexPreservedAndErrors(t *testing.T) {
	dir := t.TempDir()
	truncated := []byte(`{"docs":[{"id":"d1"}],"chunks":[{"doc_id":"d1","text":"hel`)
	if err := os.WriteFile(filepath.Join(dir, "index.json"), truncated, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, EmbedConfig{}); err == nil {
		t.Fatal("Open accepted corrupt index.json")
	}
	entries, _ := os.ReadDir(dir)
	found := false
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "index.json.corrupt-") {
			found = true
			raw, _ := os.ReadFile(filepath.Join(dir, e.Name()))
			if string(raw) != string(truncated) {
				t.Fatalf("corrupt file content changed: %q", raw)
			}
		}
		if e.Name() == "index.json" {
			t.Fatal("corrupt index.json still in place (would be overwritten by next save)")
		}
	}
	if !found {
		t.Fatalf("no .corrupt file preserved, dir=%v", entries)
	}
	// After preservation a fresh Open works (empty library by the
	// operator's explicit act of moving the corrupt file aside).
	if _, err := Open(dir, EmbedConfig{}); err != nil {
		t.Fatalf("Open after preserve: %v", err)
	}
}

func TestOpenCorruptCandidatesPreservedAndErrors(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "candidates.json"), []byte(`[{"id":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, EmbedConfig{}); err == nil {
		t.Fatal("Open accepted corrupt candidates.json")
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "candidates.json.corrupt-") {
			return
		}
	}
	t.Fatalf("no candidates .corrupt file, dir=%v", entries)
}

// saveLocked is atomic: no tmp litter, content round-trips.
func TestSaveAtomicRoundTripNoTmpLitter(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, EmbedConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Import("t", "t.txt", "", nil, []byte("hello atomic world")); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Fatalf("tmp litter left: %s", e.Name())
		}
	}
	s2, err := Open(dir, EmbedConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if len(s2.Docs()) != 1 {
		t.Fatalf("docs after reopen = %d", len(s2.Docs()))
	}
}
