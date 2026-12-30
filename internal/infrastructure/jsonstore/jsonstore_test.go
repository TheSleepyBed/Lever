package jsonstore

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

type doc struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

func TestWriteFormatsByteShape(t *testing.T) {
	dir := t.TempDir()
	v := doc{Name: "x", Count: 1}
	cases := []struct {
		format Format
		want   string
	}{
		{Indented, "{\n  \"name\": \"x\",\n  \"count\": 1\n}"},
		{IndentedNewline, "{\n  \"name\": \"x\",\n  \"count\": 1\n}\n"},
		{Compact, `{"name":"x","count":1}`},
	}
	for i, c := range cases {
		path := filepath.Join(dir, "f.json")
		if err := Write(path, v, c.format); err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(path)
		if string(raw) != c.want {
			t.Fatalf("case %d: %q, want %q", i, raw, c.want)
		}
		if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
			t.Fatalf("case %d perm %v, want 0600", i, info.Mode().Perm())
		}
	}
}

func TestReadMissingAndCorrupt(t *testing.T) {
	dir := t.TempDir()
	var v doc
	if err := Read(filepath.Join(dir, "absent.json"), &v); !os.IsNotExist(err) {
		t.Fatalf("missing: %v", err)
	}
	path := filepath.Join(dir, "bad.json")
	_ = os.WriteFile(path, []byte("{nope"), 0o600)
	if err := Read(path, &v); err == nil || os.IsNotExist(err) {
		t.Fatalf("corrupt: %v", err)
	}
}

// Concurrent Update calls on one path must serialize the whole
// read-modify-write: no lost increments.
func TestUpdateSerializesReadModifyWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "counter.json")
	const n = 32
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := Update(path, Compact, func(d *doc) error {
				d.Count++
				return nil
			}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	var v doc
	if err := Read(path, &v); err != nil {
		t.Fatal(err)
	}
	if v.Count != n {
		t.Fatalf("count %d, want %d (lost update)", v.Count, n)
	}
}

func TestUpdateCorruptDoesNotReset(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.json")
	_ = os.WriteFile(path, []byte("{nope"), 0o600)
	called := false
	err := Update(path, Compact, func(d *doc) error { called = true; return nil })
	if err == nil || called {
		t.Fatalf("err %v called %v; corrupt file must not be silently reset", err, called)
	}
	raw, _ := os.ReadFile(path)
	if string(raw) != "{nope" {
		t.Fatalf("corrupt bytes overwritten: %q", raw)
	}
}
