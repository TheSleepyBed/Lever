// Package secrets is a leaf technical capability: the single
// 0600 file (data/secrets.json) holding secret values typed into
// the settings page (model/search/embedding/Telegram keys).
// config.toml never contains secret values — only env var NAMES
// for the optional environment override — so the config file
// stays safe to copy/share, and secrets stay out of backups
// (backup sources exclude this file by name).
//
// Semantics: a stored value wins over the environment variable
// only when the caller resolves it that way (app/settings owns
// precedence + source labelling); this package only stores.
// Values are write-only over HTTP: no caller may echo them into
// responses or logs.
package secrets

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"lever/internal/infrastructure/jsonstore"
)

// FileName is the secrets file inside the data directory.
const FileName = "secrets.json"

// Store is a concurrency-safe handle on one secrets file.
type Store struct {
	path string
	mu   sync.Mutex
}

// New returns a store rooted at dataDir (file created lazily on
// first write, 0600 via jsonstore).
func New(dataDir string) *Store {
	return &Store{path: filepath.Join(dataDir, FileName)}
}

// Path returns the backing file path (diagnostics/tests).
func (s *Store) Path() string { return s.path }

func validName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_') {
			return false
		}
	}
	return true
}

func (s *Store) load() (map[string]string, error) {
	out := map[string]string{}
	if err := jsonstore.Read(s.path, &out); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, nil
		}
		// Corrupt secrets fail closed: never silently reset a
		// key the user typed.
		return nil, fmt.Errorf("secrets: read %s: %w", FileName, err)
	}
	return out, nil
}

// Get returns one stored secret. The caller must never log or
// return the value to a client.
func (s *Store) Get(name string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all, err := s.load()
	if err != nil {
		return "", false, err
	}
	v, ok := all[name]
	return v, ok && v != "", nil
}

// Names returns which secret names are set (never values), for
// masked settings display.
func (s *Store) Names() (map[string]bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all, err := s.load()
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(all))
	for k, v := range all {
		out[k] = v != ""
	}
	return out, nil
}

// Set applies updates atomically: a non-empty value stores it,
// an empty value clears (deletes) the entry. Names not present
// in updates are kept. All names/values are validated before
// anything is written.
func (s *Store) Set(updates map[string]string) error {
	for name, v := range updates {
		if !validName(name) {
			return fmt.Errorf("secrets: invalid secret name %q", name)
		}
		if len(v) > 8192 || strings.ContainsAny(v, "\n\r\x00") {
			return fmt.Errorf("secrets: invalid value for %s", name)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	all, err := s.load()
	if err != nil {
		return err
	}
	for name, v := range updates {
		if strings.TrimSpace(v) == "" {
			delete(all, name)
		} else {
			all[name] = v
		}
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	return jsonstore.Write(s.path, all, jsonstore.IndentedNewline)
}
