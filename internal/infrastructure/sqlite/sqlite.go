// Package sqlite is the single place SQLite databases are
// opened (P2-3, ADR-0011) and the only package importing the
// modernc.org/sqlite driver. Before this package four sites
// hand-built DSNs: storage and state (identical durable
// pragmas), the memory index (WAL), and backup's read-only
// VACUUM INTO source.
//
// The pragma differences are deliberate and preserved per
// preset; see state.Store for why the shared state.db must use
// a rollback journal instead of WAL (short-lived collaboration
// MCP process unlinking -wal/-shm under the daemon).
package sqlite

import (
	"database/sql"
	"fmt"
	"strings"

	_ "modernc.org/sqlite"
)

// Options describes one database open. The zero value is a
// plain read-write open with busy_timeout only.
type Options struct {
	// Label prefixes open/ping errors ("storage: open sqlite:
	// ...") preserving the callers' historical error text.
	// Empty returns the raw driver error (memory index, backup).
	Label string
	// JournalMode is the journal_mode pragma ("DELETE", "WAL");
	// empty leaves the database default.
	JournalMode string
	// Synchronous is the synchronous pragma ("FULL", "NORMAL");
	// empty leaves the default.
	Synchronous string
	// ForeignKeys enables foreign_keys(1).
	ForeignKeys bool
	// CacheSizeKiB is the cache_size pragma magnitude; the DSN
	// form is negative (KiB). 0 leaves the default. The tree
	// uses 2000 (2 MiB page cache) everywhere it sets one.
	CacheSizeKiB int
	// BusyTimeoutMs is busy_timeout; 0 means the tree-wide 5000.
	BusyTimeoutMs int
	// ReadOnly opens mode=ro (backup VACUUM INTO source).
	ReadOnly bool
	// Ping verifies the handle before returning; the durable
	// stores ping, the memory index and backup rely on their
	// first statement instead (historical behaviour).
	Ping bool
}

// Durable is the shared state.db posture (storage + state):
// rollback journal, synchronous FULL, foreign keys, 2 MiB
// cache, pinged. label is "storage" or "state".
func Durable(label string) Options {
	return Options{
		Label: label, JournalMode: "DELETE", Synchronous: "FULL",
		ForeignKeys: true, CacheSizeKiB: 2000, Ping: true,
	}
}

// Index is the memory-index posture: WAL (single-process
// rebuildable index, no cross-process sidecar hazard),
// synchronous NORMAL, 2 MiB cache, not pinged.
func Index() Options {
	return Options{JournalMode: "WAL", Synchronous: "NORMAL", CacheSizeKiB: 2000}
}

// ReadOnlySource is backup's VACUUM INTO source posture:
// mode=ro + busy_timeout, not pinged.
func ReadOnlySource() Options {
	return Options{ReadOnly: true}
}

func (o Options) dsn(path string) string {
	var b strings.Builder
	b.WriteString("file:")
	b.WriteString(path)
	sep := "?"
	add := func(s string) {
		b.WriteString(sep)
		b.WriteString(s)
		sep = "&"
	}
	if o.ReadOnly {
		add("mode=ro")
	}
	if o.JournalMode != "" {
		add("_pragma=journal_mode(" + o.JournalMode + ")")
	}
	busy := o.BusyTimeoutMs
	if busy == 0 {
		busy = 5000
	}
	add(fmt.Sprintf("_pragma=busy_timeout(%d)", busy))
	if o.CacheSizeKiB != 0 {
		add(fmt.Sprintf("_pragma=cache_size(-%d)", o.CacheSizeKiB))
	}
	if o.Synchronous != "" {
		add("_pragma=synchronous(" + o.Synchronous + ")")
	}
	if o.ForeignKeys {
		add("_pragma=foreign_keys(1)")
	}
	return b.String()
}

// Open opens the database at path with a single pooled
// connection (single writer at the pool level too — every
// site in the tree capped the pool at 1). Schema creation and
// migration stay with the owning package.
func Open(path string, o Options) (*sql.DB, error) {
	db, err := sql.Open("sqlite", o.dsn(path))
	if err != nil {
		if o.Label != "" {
			return nil, fmt.Errorf("%s: open sqlite: %w", o.Label, err)
		}
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if o.Ping {
		if err := db.Ping(); err != nil {
			db.Close()
			if o.Label != "" {
				return nil, fmt.Errorf("%s: ping sqlite: %w", o.Label, err)
			}
			return nil, err
		}
	}
	return db, nil
}
