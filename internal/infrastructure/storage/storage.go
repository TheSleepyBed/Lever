// Package storage is the task/approval/lease repository over
// state.db: tasks, approvals (task approvals), events and the
// cross-process model lease row. Schema, opening and migration
// belong to infrastructure/database (M12) — this package
// contains no DDL and shares the one database handle with the
// state repository in the daemon process; the collaboration MCP
// process opens its own handle to the same file through the
// same database.Open (via daemon.OpenCore).
//
// Rollback journal (not WAL — see internal/infrastructure/state
// Store: a short-lived collaboration MCP process closing its
// handle unlinks -wal/-shm under the daemon's idle handles,
// orphaning their writes), one pooled connection, busy_timeout:
// writers serialize through SQLite, never through in-process
// locks alone.
//
// Large payloads never enter BLOBs: artifacts store path+hash+size.
package storage

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"lever/internal/infrastructure/approvalstore"
	"lever/internal/infrastructure/conversationstore"
	"lever/internal/infrastructure/database"
	"lever/internal/observability/obs"
)

var ErrNotFound = errors.New("storage: not found")

// ErrClosed is returned after Close (shutdown races must not panic).
var ErrClosed = errors.New("storage: closed")

// SchemaVersion is the current migration level, owned by
// infrastructure/database.
const SchemaVersion = database.CurrentVersion

type DB struct {
	db        *sql.DB // never nilled: methods read it unlocked; closed handle errors, not panics
	handle    *database.DB
	owner     *database.DB // non-nil only when Open created the handle
	mu        sync.Mutex
	closeOnce sync.Once
	closeErr  error
}

// Open opens (creating if needed) the database at path through
// infrastructure/database — the same entry the collaboration
// MCP process uses via daemon.OpenCore — migrating as needed,
// and returns a DB owning that handle.
func Open(path string) (*DB, error) {
	if path == "" {
		return nil, errors.New("storage: empty database path")
	}
	handle, err := database.Open(path)
	if err != nil {
		return nil, err
	}
	d := New(handle)
	d.owner = handle
	return d, nil
}

// New returns a DB borrowing an already-open database handle
// (M12 step 2: one handle per process, shared with state).
// Close on a borrowing DB does not close the handle; the opener
// owns its lifetime.
func New(handle *database.DB) *DB {
	return &DB{db: handle.SQL(), handle: handle}
}

// ApprovalCards returns the NodeApproval card repository
// over the same shared handle (M12 step 5).
func (d *DB) ApprovalCards(log obs.Logger) *approvalstore.Store {
	return approvalstore.New(d.handle, log)
}

// Conversations returns the canonical conversation-history
// repository over the same shared handle (Phase 1).
func (d *DB) Conversations(log obs.Logger) *conversationstore.Store {
	return conversationstore.New(d.handle, log)
}

// Close releases the handle only when this DB opened it (Open);
// a borrowing DB (New) leaves the shared handle to its owner.
// Idempotent and safe concurrently with use: in-flight queries
// finish or fail with "database is closed", never panic.
func (d *DB) Close() error {
	d.closeOnce.Do(func() {
		if d.owner != nil {
			d.closeErr = d.owner.Close()
		}
	})
	return d.closeErr
}

// Migrate re-checks the version gate and applies any pending
// migrations via infrastructure/database. Idempotent.
func (d *DB) Migrate() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.handle.Migrate()
}

// Version returns the highest applied migration version.
func (d *DB) Version() (int, error) {
	return d.handle.Version()
}

// TableNames lists user tables (diagnostics/tests).
func (d *DB) TableNames() ([]string, error) {
	return d.handle.TableNames()
}

func fmtTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }
func nowStr() string             { return fmtTime(time.Now()) }

func parseTime(v sql.NullString) *time.Time {
	if !v.Valid || v.String == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, v.String)
	if err != nil {
		return nil
	}
	return &t
}

// AppendEvent records a durable event (human-readable kind + detail;
// callers must not put secrets in detail).
func (d *DB) AppendEvent(taskID, workflowID, kind, detail string) error {
	return appendEvent(context.Background(), d.db, taskID, workflowID, kind, detail)
}

// DeleteTask removes a task row with its events in one
// transaction. Approval rows are kept (decided history); pending
// ones must be cancelled by the caller first.
func (d *DB) DeleteTask(id string) (bool, error) {
	deleted := false
	err := d.InTx(func(tx *Tx) error {
		var err error
		deleted, err = tx.DeleteTaskRows(id)
		return err
	})
	return deleted, err
}

type Event struct {
	ID         int64  `json:"id"`
	TaskID     string `json:"task_id,omitempty"`
	WorkflowID string `json:"workflow_id,omitempty"`
	Kind       string `json:"kind"`
	// Type mirrors Kind for consumers keyed on the SSE event shape.
	Type   string    `json:"type"`
	Detail string    `json:"detail,omitempty"`
	At     time.Time `json:"at"`
	// Diagnostics classification (obs.Classify): level info|warn|
	// error, code machine-readable (always set on errors), source
	// the emitting subsystem.
	Level  string `json:"level"`
	Code   string `json:"code"`
	Source string `json:"source"`
}

func (d *DB) ListEvents(taskID string, limit int) ([]Event, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	q := `SELECT id, task_id, workflow_id, kind, detail, at FROM events`
	args := []any{}
	if taskID != "" {
		q += ` WHERE task_id = ?`
		args = append(args, taskID)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := d.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var at string
		if err := rows.Scan(&e.ID, &e.TaskID, &e.WorkflowID, &e.Kind, &e.Detail, &at); err != nil {
			return nil, err
		}
		if t := parseTime(sql.NullString{String: at, Valid: true}); t != nil {
			e.At = *t
		}
		e.Type = e.Kind
		e.Level, e.Code, e.Source = obs.Classify(e.Kind, e.Detail)
		out = append(out, e)
	}
	return out, rows.Err()
}
