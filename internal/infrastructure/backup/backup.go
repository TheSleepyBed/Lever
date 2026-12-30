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
	"bytes"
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

	"lever/internal/infrastructure/sqlite"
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

// DefaultSources is the one production backup set under a data
// root (M12 step 7 / M10: the whitelist lives here, not in
// compose, and there is no second, opposite "default").
// state.db is the single database source — copied with VACUUM
// INTO, so approval cards (approval_cards), tasks and workflows
// are one consistent image; approvals.json is NOT a source
// anymore (it is retired import material, re-exportable
// read-only for downgrade). Secrets are excluded by design:
// auth/model-settings/2FA files are never copied, so a restore
// keeps the current credentials and model config.
func DefaultSources(root string) []Source {
	rels := []string{
		"state.db",
		"memory", "knowledge",
		"skills.json", "mcp.json", "cron.json",
		"custom-nodes.json", "templates", "capabilities",
		"recipes.json",
	}
	out := make([]Source, 0, len(rels))
	for _, rel := range rels {
		out = append(out, Source{Rel: rel, Abs: filepath.Join(root, rel)})
	}
	return out
}

// ManifestFormatVersion is the current manifest shape version.
// Manifests written before versioning have 0 and restore with
// the legacy rules (warn-by-absence, never refuse on 0).
const ManifestFormatVersion = 1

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
	// FormatVersion/SchemaVersion/AppVersion stamp what wrote
	// the snapshot (M12 step 7). Absent (0/"") in pre-versioning
	// manifests; Restore refuses only a positively newer
	// format/schema than this build understands.
	FormatVersion int    `json:"format_version,omitempty"`
	SchemaVersion int    `json:"schema_version,omitempty"`
	AppVersion    string `json:"app_version,omitempty"`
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
	// AppVersion/SchemaVersion stamp new manifests and gate
	// Restore (a snapshot from a newer schema is refused
	// before anything is written). Zero = unstamped/ungated
	// (tests, partial assemblies).
	AppVersion    string
	SchemaVersion int
	// OnRestore, when set, is called after a successful restore
	// (outside the manager lock) with the restored manifest. The
	// caller must use it to reload in-memory state / restart:
	// restored files do not update already-open stores, DB
	// connections or caches by themselves (R04-16).
	OnRestore func(Manifest)
	mu        sync.Mutex
	// restoringID is the snapshot currently being restored;
	// retention pruning must never delete it (the pre-restore
	// snapshot taken inside Restore triggers a prune, and the
	// restore target may be the oldest of its kind).
	restoringID string
	now         func() time.Time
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
			if isSQLiteSidecar(src.Abs) {
				// -wal/-shm/-journal of a real SQLite DB: its
				// content is folded into the VACUUM INTO copy of
				// the DB itself; copying the sidecar separately
				// could replay stale frames over the restored DB.
				continue
			}
			e, err := copySourceFile(src.Abs, filepath.Join(filesDir, src.Rel), src.Rel)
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
			if isSQLiteSidecar(path) {
				return nil // folded into the DB's VACUUM INTO copy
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
			e, err := copySourceFile(path, filepath.Join(filesDir, rel),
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
	man := Manifest{ID: id, Kind: kind, CreatedAt: now, Files: entries,
		FormatVersion: ManifestFormatVersion,
		SchemaVersion: m.SchemaVersion, AppVersion: m.AppVersion}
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

// copySourceFile copies one source file into a snapshot. A real
// SQLite database (*.db with the SQLite header) is copied with
// VACUUM INTO instead of a raw file copy: the DB may be open and
// mid-transaction in the daemon, and a raw copy can be torn or
// miss committed WAL frames (R04-16 checkpoint). Non-SQLite files
// (including placeholder .db files) copy verbatim.
func copySourceFile(src, dst, rel string) (FileEntry, error) {
	if strings.HasSuffix(strings.ToLower(src), ".db") && isSQLiteFile(src) {
		if err := vacuumInto(src, dst); err != nil {
			return FileEntry{}, fmt.Errorf("backup: consistent copy of %s: %w", rel, err)
		}
		sum, size, err := hashFile(dst)
		if err != nil {
			return FileEntry{}, err
		}
		return FileEntry{Path: rel, Size: size, SHA256: sum}, nil
	}
	return copyFile(src, dst, rel)
}

var sqliteHeader = []byte("SQLite format 3\x00")

func isSQLiteFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, len(sqliteHeader))
	if _, err := io.ReadFull(f, buf); err != nil {
		return false
	}
	return bytes.Equal(buf, sqliteHeader)
}

// isSQLiteSidecar reports whether path is a -wal/-shm/-journal
// sidecar of an existing SQLite database.
func isSQLiteSidecar(path string) bool {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if strings.HasSuffix(path, suffix) {
			db := strings.TrimSuffix(path, suffix)
			return strings.HasSuffix(strings.ToLower(db), ".db") && isSQLiteFile(db)
		}
	}
	return false
}

func vacuumInto(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	// VACUUM INTO refuses to overwrite an existing file.
	if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
		return err
	}
	db, err := sqlite.Open(src, sqlite.ReadOnlySource())
	if err != nil {
		return err
	}
	defer db.Close()
	escaped := strings.ReplaceAll(dst, "'", "''")
	if _, err := db.Exec("VACUUM INTO '" + escaped + "'"); err != nil {
		return err
	}
	return os.Chmod(dst, 0o600)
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
	man, err := m.Verify(id)
	if err != nil {
		m.mu.Unlock()
		return Manifest{}, fmt.Errorf("backup: refusing restore: %w", err)
	}
	if man.FormatVersion > ManifestFormatVersion {
		m.mu.Unlock()
		return Manifest{}, fmt.Errorf("backup: refusing restore: snapshot manifest format %d is newer than this build supports (%d); upgrade Lever first", man.FormatVersion, ManifestFormatVersion)
	}
	if man.SchemaVersion > 0 && m.SchemaVersion > 0 && man.SchemaVersion > m.SchemaVersion {
		m.mu.Unlock()
		return Manifest{}, fmt.Errorf("backup: refusing restore: snapshot state.db schema version %d is newer than this build supports (%d); upgrade Lever first", man.SchemaVersion, m.SchemaVersion)
	}
	// The pre-restore snapshot below runs retention pruning; the
	// restore target itself must be exempt or prune can delete
	// the very snapshot being restored (R04-16).
	m.restoringID = id
	pre, err := m.snapshotLocked(PreRestore)
	if err != nil {
		m.restoringID = ""
		m.mu.Unlock()
		return Manifest{}, fmt.Errorf("backup: pre-restore snapshot: %w", err)
	}
	if err := m.applyLocked(man); err != nil {
		// Best-effort rollback; report both errors.
		rbErr := m.applyLocked(pre)
		m.restoringID = ""
		m.mu.Unlock()
		if rbErr != nil {
			return pre, fmt.Errorf("backup: restore failed (%v) and rollback failed (%v); pre-restore snapshot %s kept", err, rbErr, pre.ID)
		}
		return pre, fmt.Errorf("backup: restore failed, rolled back to %s: %w", pre.ID, err)
	}
	m.restoringID = ""
	onRestore := m.OnRestore
	m.mu.Unlock()
	if onRestore != nil {
		onRestore(man)
	}
	return pre, nil
}

// applyLocked writes every manifest file back, then aligns the
// captured trees: files present under a source tree the manifest
// captured, but absent from the manifest, are deleted — otherwise
// a restore leaves behind files created after the snapshot (stale
// skill packages, recipes, DB sidecars) and the result is a mix of
// two points in time (R04-16). A source tree the manifest captured
// nothing from is left alone: the snapshot may predate that source
// being added to the list, and wiping it would destroy data the
// snapshot never claimed to cover. The pre-restore snapshot makes
// every deletion recoverable.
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
	return m.alignLocked(man)
}

// alignLocked deletes files under captured source trees that the
// manifest does not contain (see applyLocked). DB sidecars of a
// restored database are always removed when not in the manifest:
// a stale -wal would replay post-snapshot frames over the
// restored DB.
func (m *Manager) alignLocked(man Manifest) error {
	inManifest := make(map[string]bool, len(man.Files))
	for _, e := range man.Files {
		inManifest[e.Path] = true
	}
	for _, e := range man.Files {
		if strings.HasSuffix(strings.ToLower(e.Path), ".db") {
			for _, suffix := range []string{"-wal", "-shm", "-journal"} {
				if !inManifest[e.Path+suffix] {
					_ = os.Remove(filepath.Join(m.Root,
						filepath.FromSlash(e.Path+suffix)))
				}
			}
		}
	}
	for _, src := range m.Sources {
		relSlash := filepath.ToSlash(src.Rel)
		// Only align trees this manifest actually captured from.
		captured := false
		for _, e := range man.Files {
			if e.Path == relSlash || strings.HasPrefix(e.Path, relSlash+"/") {
				captured = true
				break
			}
		}
		if !captured {
			continue
		}
		rootPath := filepath.Join(m.Root, filepath.FromSlash(relSlash))
		if rootPath != m.Root &&
			!strings.HasPrefix(rootPath, m.Root+string(os.PathSeparator)) {
			continue // source outside Root: never delete there
		}
		info, err := os.Lstat(rootPath)
		if err != nil {
			continue // nothing on disk to align
		}
		if !info.IsDir() {
			continue // file source: just written from the manifest
		}
		var dirs []string
		err = filepath.WalkDir(rootPath, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				dirs = append(dirs, path)
				return nil
			}
			rel, err := filepath.Rel(m.Root, path)
			if err != nil {
				return err
			}
			if !inManifest[filepath.ToSlash(rel)] {
				return os.Remove(path)
			}
			return nil
		})
		if err != nil {
			return err
		}
		// Remove directories left empty by alignment, deepest
		// first; non-empty ones (still holding manifest files)
		// simply fail Remove and stay.
		sort.Sort(sort.Reverse(sort.StringSlice(dirs)))
		for _, dir := range dirs {
			if dir != rootPath {
				_ = os.Remove(dir)
			}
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
		if man.ID == m.restoringID {
			continue // never prune the snapshot being restored (R04-16)
		}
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
