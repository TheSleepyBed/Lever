// Package jsonstore is the single home for JSON file storage
// (P2-3, ADR-0011): read, write (via atomicfile), and the
// read-modify-write lock. Before this package every JSON store
// hand-rolled marshal + tmp + rename and invented its own mutex
// (recipesMu, canvasMu, loopProgressFileMu, per-store mu fields).
//
// Two usage shapes, matching the two shapes already in the tree:
//
//   - Stateless files (recipes, canvas, settings, permissions):
//     Read / Write, with Lock(path) held across a load-modify-save
//     sequence. Lock is keyed by canonical file path, so two
//     different files never block each other and the same file is
//     serialized no matter which package touches it. Update
//     packages the common load-modify-save under that lock.
//   - Stateful stores that keep the data in memory under their own
//     mutex (skill/mcp/cron registries, knowledge, auth sessions):
//     they keep their mutex (it also guards the in-memory copy)
//     and call Write for the persistence step only.
//
// Format differences between existing files (indent vs compact,
// trailing newline) are explicit in Format so on-disk bytes do
// not change when a site migrates.
package jsonstore

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"

	"lever/internal/infrastructure/atomicfile"
)

// Format pins the on-disk byte shape of one JSON file.
type Format struct {
	Indent  bool        // MarshalIndent(v, "", "  ") instead of Marshal
	Newline bool        // append a trailing '\n'
	Perm    os.FileMode // 0 means 0o600
}

// Indented is the common human-readable shape (no trailing
// newline): recipes, canvas, registries, settings, candidates.
var Indented = Format{Indent: true}

// IndentedNewline is Indented plus a trailing newline: recipes /
// custom-node library / provider settings / permissions files
// historically end with '\n'.
var IndentedNewline = Format{Indent: true, Newline: true}

// Compact is the machine-only shape: sessions, 2FA state,
// idempotency records, loop progress, knowledge index/candidates.
var Compact = Format{}

// DecodeError marks a file that was read but is not valid JSON
// for the target shape, so callers can keep their distinct
// "corrupt file" message/policy apart from plain read errors
// (missing, permission) exactly as the hand-rolled loaders did.
type DecodeError struct{ Err error }

func (e *DecodeError) Error() string { return e.Err.Error() }
func (e *DecodeError) Unwrap() error { return e.Err }

// Read loads the JSON file at path into v. Read errors are the
// raw os errors; decode failures come back as *DecodeError.
// Callers keep their own missing/corrupt policy.
func Read(path string, v any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return &DecodeError{Err: err}
	}
	return nil
}

// Write marshals v in format f and atomically replaces path
// (atomicfile.WriteFile). The parent directory is not created.
func Write(path string, v any, f Format) error {
	var raw []byte
	var err error
	if f.Indent {
		raw, err = json.MarshalIndent(v, "", "  ")
	} else {
		raw, err = json.Marshal(v)
	}
	if err != nil {
		return err
	}
	if f.Newline {
		raw = append(raw, '\n')
	}
	perm := f.Perm
	if perm == 0 {
		perm = 0o600
	}
	return atomicfile.WriteFile(path, raw, perm)
}

// Per-path locks for stateless read-modify-write sequences. The
// registry only grows by distinct store paths (a handful), so
// entries are never evicted.
var (
	locksMu sync.Mutex
	locks   = map[string]*sync.Mutex{}
)

func lockFor(path string) *sync.Mutex {
	key := path
	if abs, err := filepath.Abs(path); err == nil {
		key = abs
	}
	locksMu.Lock()
	defer locksMu.Unlock()
	mu, ok := locks[key]
	if !ok {
		mu = &sync.Mutex{}
		locks[key] = mu
	}
	return mu
}

// Lock serializes access to the JSON file at path and returns the
// unlock function. Hold it across a whole load-modify-save
// sequence; it is not reentrant.
func Lock(path string) func() {
	mu := lockFor(path)
	mu.Lock()
	return mu.Unlock
}

// Update is the packaged read-modify-write: under Lock(path) it
// reads the file into a fresh T (a missing file starts from
// zero), applies fn, and writes the result back in format f.
// fn returning an error aborts without writing. A corrupt file
// is an error, never silently reset — callers with a
// preserve-corrupt policy use Read/Write directly.
func Update[T any](path string, f Format, fn func(*T) error) error {
	unlock := Lock(path)
	defer unlock()
	var v T
	if err := Read(path, &v); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := fn(&v); err != nil {
		return err
	}
	return Write(path, v, f)
}
