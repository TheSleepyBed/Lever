// Package backup implements P6 snapshots: config, workflows, memory,
// Skill/MCP manifests and the SQLite database, taken daily / weekly /
// before a change / manually, with SHA-256 manifest verification and
// a restore that snapshots the current state first and never destroys
// it on failure.
//
// A snapshot is a directory <backupDir>/<id>/ containing files/ (the
// copied tree, paths relative to the data root) and manifest.json
// (kind, time, per-file size+sha256). Manifest paths are validated on
// restore, so a tampered manifest cannot write outside the data root.
package backup

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Kind is why a snapshot was taken; retention is per kind.
type Kind string

const (
	Daily      Kind = "daily"
	Weekly     Kind = "weekly"
	PreChange  Kind = "pre-change"
	PreRestore Kind = "pre-restore"
	Manual     Kind = "manual"
)

func (k Kind) valid() bool {
	switch k {
	case Daily, Weekly, PreChange, PreRestore, Manual:
		return true
	}
	return false
}

// Source is one thing to snapshot: Abs is read from, Rel is where it
// lands inside the snapshot (and where restore puts it back, relative
// to the manager's Root). A missing source is skipped, not an error:
// e.g. no workflows dir yet on a fresh install.
type Source struct {
	Rel string
	Abs string
}

// DefaultSources covers the P6-01 set under a data root. Callers with
// a different layout pass their own.
func DefaultSources(root string) []Source {
	rels := []string{
		"config.toml", "auth.json", "auth-2fa.json", "model-settings.json",
		// NOTE: auth-2fa/model-settings may hold secrets. The backup
		// dir is 0700 and snapshots must be treated as secret-bearing:
		// never share/commit a snapshot. Restoring without them would
		// silently drop 2FA / model config, so they are included.
		"workflows", "templates", "memory",
		"skills.json", "mcp.json", "skill-manifest.json", "mcp-manifest.json",
		"agent.db", "agent.db-wal", "state.db", "state.db-wal",
	}
	out := make([]Source, 0, len(rels))
	for _, rel := range rels {
		out = append(out, Source{Rel: rel, Abs: filepath.Join(root, rel)})
	}
	return out
}

// FileEntry is one manifest row.
type FileEntry struct {
	Path   string `json:"path"` // slash-separated, relative
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Manifest describes a snapshot.
type Manifest struct {
	ID        string      `json:"id"`
	Kind      Kind        `json:"kind"`
	CreatedAt time.Time   `json:"created_at"`
	Files     []FileEntry `json:"files"`
	TotalSize int64       `json:"total_size"`
}

// Retention is how many snapshots of each kind to keep (newest win).
// Zero means keep all of that kind.
type Retention struct {
	Daily      int
	Weekly     int
	PreChange  int
	PreRestore int
	Manual     int
}

func DefaultRetention() Retention {
	return Retention{Daily: 7, Weekly: 4, PreChange: 10, PreRestore: 5, Manual: 0}
}

// Manager owns a backup directory. Safe for concurrent use; snapshot
// and restore are serialized.
type Manager struct {
	Root      string // data root restore writes back into
	BackupDir string
	Sources   []Source
	Retention Retention
	mu        sync.Mutex
	now       func() time.Time
}

func New(root, backupDir string, sources []Source) (*Manager, error) {
	if root == "" || backupDir == "" {
		return nil, errors.New("backup: root and backup dir required")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	absBackup, err := filepath.Abs(backupDir)
	if err != nil {
		return nil, err
	}
	// Refuse a backup dir inside a snapshotted tree: recursive copies.
	if sources == nil {
		sources = DefaultSources(absRoot)
	}
	for i, src := range sources {
		if err := validateRel(src.Rel); err != nil {
			return nil, err
		}
		// Store sources absolute: snapshot walks src.Abs and computes
		// paths relative to the (absolute) Root, so a relative source
		// (e.g. data_dir="./data") would make filepath.Rel fail.
		absSrc, err := filepath.Abs(src.Abs)
		if err != nil {
			return nil, err
		}
		sources[i].Abs = absSrc
		if absBackup == absSrc || strings.HasPrefix(absBackup, absSrc+string(os.PathSeparator)) {
			return nil, fmt.Errorf("backup: backup dir inside source %s", src.Rel)
		}
	}
	if err := os.MkdirAll(absBackup, 0o700); err != nil {
		return nil, err
	}
	return &Manager{Root: absRoot, BackupDir: absBackup, Sources: sources,
		Retention: DefaultRetention(), now: time.Now}, nil
}

func validateRel(rel string) error {
	if rel == "" || filepath.IsAbs(rel) {
		return fmt.Errorf("backup: invalid relative path %q", rel)
	}
	clean := filepath.Clean(rel)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return fmt.Errorf("backup: path escapes root %q", rel)
	}
	return nil
}

// Snapshot copies all sources into a new snapshot, hashes every file,
// writes the manifest, then applies retention. The snapshot is built
// in a temp dir and renamed into place, so a crash never leaves a
// half snapshot that looks valid.
func (m *Manager) Snapshot(kind Kind) (Manifest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.snapshotLocked(kind)
}

func (m *Manager) snapshotLocked(kind Kind) (Manifest, error) {
	if !kind.valid() {
		return Manifest{}, fmt.Errorf("backup: unknown kind %q", kind)
	}
	now := m.now().UTC()
	id := now.Format("20060102T150405.000000000Z") + "-" + string(kind)
	tmpDir := filepath.Join(m.BackupDir, ".tmp-"+id)
	filesDir := filepath.Join(tmpDir, "files")
	if err := os.MkdirAll(filesDir, 0o700); err != nil {
		return Manifest{}, err
	}
	cleanup := func(err error) (Manifest, error) {
		_ = os.RemoveAll(tmpDir)
		return Manifest{}, err
	}
	var entries []FileEntry
	for _, src := range m.Sources {
		info, err := os.Stat(src.Abs)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return cleanup(err)
		}
		if !info.IsDir() {
			e, err := copyFile(src.Abs, filepath.Join(filesDir, src.Rel), src.Rel)
			if err != nil {
				return cleanup(err)
			}
			entries = append(entries, e)
			continue
		}
		err = filepath.WalkDir(src.Abs, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == ".versions" {
					// Version history is included: memory rollback
					// must survive a restore. Only skip temp files.
					return nil
				}
				return nil
			}
			if strings.HasSuffix(d.Name(), ".tmp") ||
				strings.HasPrefix(d.Name(), "memory-index.db") {
				// Temp files are noise; the memory index DB is
				// rebuildable from the Markdown files. The main state
				// DB + WAL are top-level sources, kept.
				return nil
			}
			rel, err := filepath.Rel(m.Root, path)
			if err != nil {
				return err
			}
			// Sources outside Root keep their declared Rel prefix.
			if strings.HasPrefix(rel, "..") {
				sub, err := filepath.Rel(src.Abs, path)
				if err != nil {
					return err
				}
				rel = filepath.Join(src.Rel, sub)
			}
			e, err := copyFile(path, filepath.Join(filesDir, rel),
				filepath.ToSlash(rel))
			if err != nil {
				return err
			}
			entries = append(entries, e)
			return nil
		})
		if err != nil {
			return cleanup(err)
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	man := Manifest{ID: id, Kind: kind, CreatedAt: now, Files: entries}
	for _, e := range entries {
		man.TotalSize += e.Size
	}
	raw, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return cleanup(err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "manifest.json"), raw, 0o600); err != nil {
		return cleanup(err)
	}
	finalDir := filepath.Join(m.BackupDir, id)
	if err := os.Rename(tmpDir, finalDir); err != nil {
		return cleanup(err)
	}
	if err := m.pruneLocked(); err != nil {
		// Snapshot succeeded; retention failure is reported but the
		// snapshot stands.
		return man, fmt.Errorf("backup: retention prune: %w", err)
	}
	return man, nil
}

func copyFile(src, dst, rel string) (FileEntry, error) {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return FileEntry{}, err
	}
	in, err := os.Open(src)
	if err != nil {
		return FileEntry{}, err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return FileEntry{}, err
	}
	h := sha256.New()
	size, err := io.Copy(io.MultiWriter(out, h), in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return FileEntry{}, err
	}
	return FileEntry{Path: rel, Size: size,
		SHA256: hex.EncodeToString(h.Sum(nil))}, nil
}

func hashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	size, err := io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), size, err
}

// List returns manifests newest first. Corrupt snapshot dirs are
// skipped (and never silently treated as valid).
func (m *Manager) List() ([]Manifest, error) {
	dirs, err := os.ReadDir(m.BackupDir)
	if err != nil {
		return nil, err
	}
	var out []Manifest
	for _, d := range dirs {
		if !d.IsDir() || strings.HasPrefix(d.Name(), ".tmp-") {
			continue
		}
		man, err := m.readManifest(d.Name())
		if err != nil {
			continue
		}
		out = append(out, man)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out, nil
}

func (m *Manager) readManifest(id string) (Manifest, error) {
	if id == "" || strings.ContainsAny(id, `/\`) || strings.Contains(id, "..") {
		return Manifest{}, fmt.Errorf("backup: invalid snapshot id %q", id)
	}
	raw, err := os.ReadFile(filepath.Join(m.BackupDir, id, "manifest.json"))
	if err != nil {
		return Manifest{}, err
	}
	var man Manifest
	if err := json.Unmarshal(raw, &man); err != nil {
		return Manifest{}, fmt.Errorf("backup: corrupt manifest %s: %w", id, err)
	}
	if man.ID != id {
		return Manifest{}, fmt.Errorf("backup: manifest id mismatch %s", id)
	}
	return man, nil
}

// Verify re-hashes every file in a snapshot against its manifest.
func (m *Manager) Verify(id string) (Manifest, error) {
	man, err := m.readManifest(id)
	if err != nil {
		return Manifest{}, err
	}
	for _, e := range man.Files {
		if err := validateRel(filepath.FromSlash(e.Path)); err != nil {
			return man, fmt.Errorf("backup: manifest path escapes: %s", e.Path)
		}
		sum, size, err := hashFile(filepath.Join(m.BackupDir, id, "files",
			filepath.FromSlash(e.Path)))
		if err != nil {
			return man, fmt.Errorf("backup: verify %s: %w", e.Path, err)
		}
		if sum != e.SHA256 || size != e.Size {
			return man, fmt.Errorf("backup: hash mismatch %s", e.Path)
		}
	}
	return man, nil
}

// Restore verifies the snapshot, snapshots the current state
// (pre-restore), then writes files back. Any failure before the write
// phase leaves current state untouched; a failure mid-write triggers
// a best-effort rollback from the pre-restore snapshot.
// Returns the pre-restore snapshot manifest.
func (m *Manager) Restore(id string) (Manifest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	man, err := m.Verify(id)
	if err != nil {
		return Manifest{}, fmt.Errorf("backup: refusing restore: %w", err)
	}
	pre, err := m.snapshotLocked(PreRestore)
	if err != nil {
		return Manifest{}, fmt.Errorf("backup: pre-restore snapshot: %w", err)
	}
	if err := m.applyLocked(man); err != nil {
		// Best-effort rollback; report both errors.
		rbErr := m.applyLocked(pre)
		if rbErr != nil {
			return pre, fmt.Errorf("backup: restore failed (%v) and rollback failed (%v); pre-restore snapshot %s kept", err, rbErr, pre.ID)
		}
		return pre, fmt.Errorf("backup: restore failed, rolled back to %s: %w", pre.ID, err)
	}
	return pre, nil
}

func (m *Manager) applyLocked(man Manifest) error {
	for _, e := range man.Files {
		rel := filepath.FromSlash(e.Path)
		if err := validateRel(rel); err != nil {
			return err
		}
		src := filepath.Join(m.BackupDir, man.ID, "files", rel)
		dst := filepath.Join(m.Root, rel)
		// Defence in depth: resolved dst must stay under Root.
		if dst != m.Root && !strings.HasPrefix(dst, m.Root+string(os.PathSeparator)) {
			return fmt.Errorf("backup: restore path escapes root: %s", e.Path)
		}
		if _, err := copyFile(src, dst+".restore-tmp", e.Path); err != nil {
			return err
		}
		if err := os.Rename(dst+".restore-tmp", dst); err != nil {
			if _, cerr := copyFile(src, dst, e.Path); cerr != nil {
				_ = os.Remove(dst + ".restore-tmp")
				return cerr
			}
			_ = os.Remove(dst + ".restore-tmp")
		}
	}
	return nil
}

func (m *Manager) pruneLocked() error {
	keep := map[Kind]int{
		Daily: m.Retention.Daily, Weekly: m.Retention.Weekly,
		PreChange: m.Retention.PreChange, PreRestore: m.Retention.PreRestore,
		Manual: m.Retention.Manual,
	}
	list, err := m.List()
	if err != nil {
		return err
	}
	counts := map[Kind]int{}
	for _, man := range list { // newest first
		limit := keep[man.Kind]
		if limit <= 0 {
			continue
		}
		counts[man.Kind]++
		if counts[man.Kind] > limit {
			if err := os.RemoveAll(filepath.Join(m.BackupDir, man.ID)); err != nil {
				return err
			}
		}
	}
	return nil
}

// LastSnapshot returns the newest snapshot time of a kind (zero if none).
func (m *Manager) LastSnapshot(kind Kind) (time.Time, error) {
	list, err := m.List()
	if err != nil {
		return time.Time{}, err
	}
	for _, man := range list {
		if man.Kind == kind {
			return man.CreatedAt, nil
		}
	}
	return time.Time{}, nil
}

// Due reports whether a scheduled snapshot is due: daily once per
// calendar day, weekly once per ISO week (local time of `now`).
func Due(kind Kind, last, now time.Time) bool {
	if last.IsZero() {
		return true
	}
	switch kind {
	case Daily:
		ly, lm, ld := last.In(now.Location()).Date()
		ny, nm, nd := now.Date()
		return ly != ny || lm != nm || ld != nd
	case Weekly:
		ly, lw := last.In(now.Location()).ISOWeek()
		ny, nw := now.ISOWeek()
		return ly != ny || lw != nw
	}
	return false
}

// MaybeScheduled takes daily/weekly snapshots that are due. Intended
// to be called from the cron scheduler / watchdog tick.
func (m *Manager) MaybeScheduled(now time.Time) ([]Manifest, error) {
	var out []Manifest
	for _, kind := range []Kind{Daily, Weekly} {
		last, err := m.LastSnapshot(kind)
		if err != nil {
			return out, err
		}
		if Due(kind, last, now) {
			man, err := m.Snapshot(kind)
			if err != nil {
				return out, err
			}
			out = append(out, man)
		}
	}
	return out, nil
}
