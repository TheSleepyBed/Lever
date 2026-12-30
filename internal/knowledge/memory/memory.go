// Package memory implements P5 long-term memory: human-editable Markdown
// files are the source of truth, SQLite is only a rebuildable index.
//
// Layout under the memory dir:
//
//	profile.md  preferences.md  corrections.md
//	projects/<slug>.md  workflows/<slug>.md
//	.versions/<relpath>/<version-id>.md   (prior content, for rollback)
//	.candidates.json                      (pending candidate queue)
//	memory-index.db                       (SQLite index, rebuildable)
//
// Every write snapshots the prior content into .versions first, so any
// edit (including a confirmed candidate or a correction) is reversible.
// Corrections always carry source + timestamp and are appended, never
// silently overwriting the corrected text.
package memory

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"lever/internal/infrastructure/atomicfile"
	"lever/internal/infrastructure/sqlite"
)

var (
	ErrInvalidPath = errors.New("memory: invalid path")
	ErrNotFound    = errors.New("memory: not found")
	ErrConflict    = errors.New("memory: candidate conflicts with existing memory")
	ErrDuplicate   = errors.New("memory: duplicate")
)

// Categories are the top-level memory buckets.
var Categories = []string{"profile", "preferences", "corrections", "projects", "workflows"}

var slugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// IndexEntry is one row of the SQLite index (also returned by List).
type IndexEntry struct {
	Path      string    `json:"path"` // slash-separated, relative to memory dir
	Category  string    `json:"category"`
	Title     string    `json:"title"`
	SHA256    string    `json:"sha256"`
	Size      int64     `json:"size"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Index is the SQLite-index interface; the default implementation is
// sqliteIndex. Tests / callers may supply a fake via OpenWithIndex.
type Index interface {
	Upsert(IndexEntry) error
	Delete(path string) error
	List() ([]IndexEntry, error)
	Search(query string, limit int) ([]IndexEntry, error)
	Close() error
}

// Version is one historical snapshot of a file.
type Version struct {
	ID        string    `json:"id"`
	Path      string    `json:"path"`
	SHA256    string    `json:"sha256"`
	Size      int64     `json:"size"`
	Source    string    `json:"source"`
	CreatedAt time.Time `json:"created_at"`
}

// Store is a Markdown memory store. Safe for concurrent use.
type Store struct {
	dir       string
	index     Index
	mu        sync.Mutex
	closeOnce sync.Once
	closeErr  error
	now       func() time.Time
}

// Open creates the layout under dir (0600/0700) and opens the SQLite
// index at dir/memory-index.db, then reindexes from the files so a
// hand-edited file is picked up.
func Open(dir string) (*Store, error) {
	if dir == "" {
		return nil, errors.New("memory: empty dir")
	}
	if err := ensureLayout(dir); err != nil {
		return nil, err
	}
	idx, err := openSQLiteIndex(filepath.Join(dir, "memory-index.db"))
	if err != nil {
		return nil, err
	}
	s := &Store{dir: dir, index: idx, now: time.Now}
	if err := s.Reindex(); err != nil {
		idx.Close()
		return nil, err
	}
	return s, nil
}

// OpenWithIndex is Open with a caller-supplied index (tests, fakes).
func OpenWithIndex(dir string, idx Index) (*Store, error) {
	if dir == "" || idx == nil {
		return nil, errors.New("memory: empty dir or nil index")
	}
	if err := ensureLayout(dir); err != nil {
		return nil, err
	}
	s := &Store{dir: dir, index: idx, now: time.Now}
	if err := s.Reindex(); err != nil {
		return nil, err
	}
	return s, nil
}

func ensureLayout(dir string) error {
	for _, sub := range []string{"", "projects", "workflows", ".versions"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			return err
		}
	}
	for _, name := range []string{"profile", "preferences", "corrections"} {
		p := filepath.Join(dir, name+".md")
		if _, err := os.Stat(p); os.IsNotExist(err) {
			title := "# " + name + "\n\n"
			if err := os.WriteFile(p, []byte(title), 0o600); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		if s.index != nil {
			s.closeErr = s.index.Close()
		}
	})
	return s.closeErr
}

// Dir returns the memory root.
func (s *Store) Dir() string { return s.dir }

// ValidatePath checks a slash-separated relative memory path and
// returns its category. Only the documented layout is allowed; this is
// the traversal guard for every read/write/rollback.
func ValidatePath(rel string) (string, error) {
	if rel == "" || strings.Contains(rel, "\\") || strings.HasPrefix(rel, "/") {
		return "", ErrInvalidPath
	}
	parts := strings.Split(rel, "/")
	switch len(parts) {
	case 1:
		base := strings.TrimSuffix(parts[0], ".md")
		if parts[0] != base+".md" {
			return "", ErrInvalidPath
		}
		for _, c := range []string{"profile", "preferences", "corrections"} {
			if base == c {
				return c, nil
			}
		}
		return "", ErrInvalidPath
	case 2:
		if parts[0] != "projects" && parts[0] != "workflows" {
			return "", ErrInvalidPath
		}
		base := strings.TrimSuffix(parts[1], ".md")
		if parts[1] != base+".md" || !slugRe.MatchString(base) {
			return "", ErrInvalidPath
		}
		return parts[0], nil
	}
	return "", ErrInvalidPath
}

// PathFor builds a validated path for a category (+ slug for
// projects/workflows).
func PathFor(category, slug string) (string, error) {
	switch category {
	case "profile", "preferences", "corrections":
		if slug != "" {
			return "", ErrInvalidPath
		}
		return category + ".md", nil
	case "projects", "workflows":
		if !slugRe.MatchString(slug) {
			return "", ErrInvalidPath
		}
		return category + "/" + slug + ".md", nil
	}
	return "", ErrInvalidPath
}

func (s *Store) abs(rel string) string {
	return filepath.Join(s.dir, filepath.FromSlash(rel))
}

// Read returns a file's content.
func (s *Store) Read(rel string) (string, error) {
	if _, err := ValidatePath(rel); err != nil {
		return "", err
	}
	raw, err := os.ReadFile(s.abs(rel))
	if os.IsNotExist(err) {
		return "", ErrNotFound
	}
	return string(raw), err
}

// Delete removes one memory file and reindexes (best-effort, as the
// API handler did inline before ADR-0009). A missing file is not an
// error; an invalid path is ErrInvalidPath.
func (s *Store) Delete(rel string) error {
	if _, err := ValidatePath(rel); err != nil {
		return err
	}
	if err := os.Remove(s.abs(rel)); err != nil && !os.IsNotExist(err) {
		return err
	}
	_ = s.Reindex()
	return nil
}

// List returns index entries sorted by path.
func (s *Store) List() ([]IndexEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := s.index.List()
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	return entries, nil
}

// Search finds files whose title/path/content contain query
// (case-insensitive). Content scan is over the (small) Markdown files;
// the index narrows by title/path first via Index.Search when it hits.
func (s *Store) Search(query string, limit int) ([]IndexEntry, error) {
	if limit <= 0 {
		limit = 20
	}
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return nil, errors.New("memory: empty search query")
	}
	entries, err := s.List()
	if err != nil {
		return nil, err
	}
	var out []IndexEntry
	for _, e := range entries {
		if strings.Contains(strings.ToLower(e.Path+" "+e.Title), q) {
			out = append(out, e)
			continue
		}
		if raw, err := os.ReadFile(s.abs(e.Path)); err == nil &&
			strings.Contains(strings.ToLower(string(raw)), q) {
			out = append(out, e)
		}
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// Write replaces a file, snapshotting prior content as a version.
// source records who/why (user, candidate:<id>, correction, rollback).
func (s *Store) Write(rel, content, source string) (Version, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeLocked(rel, content, source)
}

func (s *Store) writeLocked(rel, content, source string) (Version, error) {
	cat, err := ValidatePath(rel)
	if err != nil {
		return Version{}, err
	}
	if len(content) > 1<<20 {
		return Version{}, errors.New("memory: content over 1MiB")
	}
	abs := s.abs(rel)
	var ver Version
	if old, err := os.ReadFile(abs); err == nil && string(old) != content {
		ver, err = s.snapshotLocked(rel, old, source)
		if err != nil {
			return Version{}, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return Version{}, err
	}
	if err := atomicfile.WriteFile(abs, []byte(content), 0o600); err != nil {
		return Version{}, err
	}
	sum := sha256.Sum256([]byte(content))
	entry := IndexEntry{
		Path: rel, Category: cat, Title: titleOf(content, rel),
		SHA256: hex.EncodeToString(sum[:]), Size: int64(len(content)),
		UpdatedAt: s.now().UTC(),
	}
	if err := s.index.Upsert(entry); err != nil {
		return ver, fmt.Errorf("memory: index upsert: %w", err)
	}
	return ver, nil
}

// Append adds a paragraph to a file (creating projects/workflows files).
func (s *Store) Append(rel, text, source string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, err := s.Read(rel)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if cur != "" && !strings.HasSuffix(cur, "\n") {
		cur += "\n"
	}
	_, err = s.writeLocked(rel, cur+"\n"+strings.TrimSpace(text)+"\n", source)
	return err
}

// AppendCorrection records a correction with mandatory source and
// timestamp. The corrected claim is kept verbatim for audit.
func (s *Store) AppendCorrection(corrected, correction, source string) error {
	if strings.TrimSpace(correction) == "" || strings.TrimSpace(source) == "" {
		return errors.New("memory: correction and source are required")
	}
	entry := fmt.Sprintf("- [%s] source=%s\n  - was: %s\n  - now: %s",
		s.now().UTC().Format(time.RFC3339), oneLine(source),
		oneLine(corrected), oneLine(correction))
	return s.Append("corrections.md", entry, "correction:"+source)
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func titleOf(content, rel string) string {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "# ") {
			return strings.TrimSpace(line[2:])
		}
		if line != "" {
			break
		}
	}
	return rel
}

// --- versions ---

func (s *Store) snapshotLocked(rel string, old []byte, source string) (Version, error) {
	now := s.now().UTC()
	sum := sha256.Sum256(old)
	id := now.Format("20060102T150405.000000000Z") + "-" + hex.EncodeToString(sum[:4])
	dir := filepath.Join(s.dir, ".versions", filepath.FromSlash(rel))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Version{}, err
	}
	// Content + a sidecar with source, so history survives index loss.
	if err := os.WriteFile(filepath.Join(dir, id+".md"), old, 0o600); err != nil {
		return Version{}, err
	}
	meta := fmt.Sprintf("source=%s\nsha256=%s\n", oneLine(source), hex.EncodeToString(sum[:]))
	_ = os.WriteFile(filepath.Join(dir, id+".meta"), []byte(meta), 0o600)
	return Version{ID: id, Path: rel, SHA256: hex.EncodeToString(sum[:]),
		Size: int64(len(old)), Source: source, CreatedAt: now}, nil
}

// History lists versions of a file, newest first.
func (s *Store) History(rel string) ([]Version, error) {
	if _, err := ValidatePath(rel); err != nil {
		return nil, err
	}
	dir := filepath.Join(s.dir, ".versions", filepath.FromSlash(rel))
	files, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Version
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".md") {
			continue
		}
		id := strings.TrimSuffix(f.Name(), ".md")
		info, _ := f.Info()
		v := Version{ID: id, Path: rel}
		if info != nil {
			v.Size, v.CreatedAt = info.Size(), info.ModTime().UTC()
		}
		if meta, err := os.ReadFile(filepath.Join(dir, id+".meta")); err == nil {
			for _, line := range strings.Split(string(meta), "\n") {
				if strings.HasPrefix(line, "source=") {
					v.Source = line[7:]
				}
				if strings.HasPrefix(line, "sha256=") {
					v.SHA256 = line[7:]
				}
			}
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out, nil
}

var versionIDRe = regexp.MustCompile(`^[0-9TZ.\-]+-[0-9a-f]{8}$`)

// Rollback restores a version; the current content is itself
// snapshotted first, so rollback is reversible.
func (s *Store) Rollback(rel, versionID, source string) error {
	if !versionIDRe.MatchString(versionID) {
		return ErrInvalidPath
	}
	if _, err := ValidatePath(rel); err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(s.dir, ".versions",
		filepath.FromSlash(rel), versionID+".md"))
	if os.IsNotExist(err) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	_, err = s.Write(rel, string(raw), "rollback:"+source)
	return err
}

// Reindex rebuilds index rows from the files on disk and drops rows
// whose files vanished. Files win over the index, always.
func (s *Store) Reindex() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var rels []string
	for _, name := range []string{"profile.md", "preferences.md", "corrections.md"} {
		if _, err := os.Stat(s.abs(name)); err == nil {
			rels = append(rels, name)
		}
	}
	for _, cat := range []string{"projects", "workflows"} {
		files, _ := os.ReadDir(filepath.Join(s.dir, cat))
		for _, f := range files {
			if strings.HasSuffix(f.Name(), ".md") {
				rels = append(rels, cat+"/"+f.Name())
			}
		}
	}
	seen := map[string]bool{}
	for _, rel := range rels {
		raw, err := os.ReadFile(s.abs(rel))
		if err != nil {
			return err
		}
		cat, _ := ValidatePath(rel)
		sum := sha256.Sum256(raw)
		var mtime time.Time
		if info, err := os.Stat(s.abs(rel)); err == nil {
			mtime = info.ModTime().UTC()
		}
		if err := s.index.Upsert(IndexEntry{
			Path: rel, Category: cat, Title: titleOf(string(raw), rel),
			SHA256: hex.EncodeToString(sum[:]), Size: int64(len(raw)),
			UpdatedAt: mtime,
		}); err != nil {
			return err
		}
		seen[rel] = true
	}
	existing, err := s.index.List()
	if err != nil {
		return err
	}
	for _, e := range existing {
		if !seen[e.Path] {
			if err := s.index.Delete(e.Path); err != nil {
				return err
			}
		}
	}
	return nil
}

// --- SQLite index ---

type sqliteIndex struct {
	db        *sql.DB
	closeOnce sync.Once
	closeErr  error
}

func openSQLiteIndex(path string) (*sqliteIndex, error) {
	db, err := sqlite.Open(path, sqlite.Index())
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS memory_index(
		path TEXT PRIMARY KEY, category TEXT NOT NULL, title TEXT NOT NULL,
		sha256 TEXT NOT NULL, size INTEGER NOT NULL, updated_at TEXT NOT NULL);
		CREATE INDEX IF NOT EXISTS idx_memory_category ON memory_index(category);`)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &sqliteIndex{db: db}, nil
}

func (ix *sqliteIndex) Upsert(e IndexEntry) error {
	_, err := ix.db.Exec(`INSERT INTO memory_index(path,category,title,sha256,size,updated_at)
		VALUES(?,?,?,?,?,?) ON CONFLICT(path) DO UPDATE SET
		category=excluded.category,title=excluded.title,sha256=excluded.sha256,
		size=excluded.size,updated_at=excluded.updated_at`,
		e.Path, e.Category, e.Title, e.SHA256, e.Size,
		e.UpdatedAt.UTC().Format(time.RFC3339Nano))
	return err
}

func (ix *sqliteIndex) Delete(path string) error {
	_, err := ix.db.Exec(`DELETE FROM memory_index WHERE path=?`, path)
	return err
}

func scanEntries(rows *sql.Rows) ([]IndexEntry, error) {
	defer rows.Close()
	var out []IndexEntry
	for rows.Next() {
		var e IndexEntry
		var ts string
		if err := rows.Scan(&e.Path, &e.Category, &e.Title, &e.SHA256, &e.Size, &ts); err != nil {
			return nil, err
		}
		e.UpdatedAt, _ = time.Parse(time.RFC3339Nano, ts)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (ix *sqliteIndex) List() ([]IndexEntry, error) {
	rows, err := ix.db.Query(`SELECT path,category,title,sha256,size,updated_at
		FROM memory_index ORDER BY path`)
	if err != nil {
		return nil, err
	}
	return scanEntries(rows)
}

func (ix *sqliteIndex) Search(query string, limit int) ([]IndexEntry, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := ix.db.Query(`SELECT path,category,title,sha256,size,updated_at
		FROM memory_index WHERE lower(path) LIKE ? OR lower(title) LIKE ?
		ORDER BY path LIMIT ?`,
		"%"+strings.ToLower(query)+"%", "%"+strings.ToLower(query)+"%", limit)
	if err != nil {
		return nil, err
	}
	return scanEntries(rows)
}

func (ix *sqliteIndex) Close() error {
	ix.closeOnce.Do(func() { ix.closeErr = ix.db.Close() })
	return ix.closeErr
}
