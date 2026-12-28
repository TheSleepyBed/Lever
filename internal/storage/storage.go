// Package storage is the SQLite persistence layer for the final
// architecture (P0-05): tasks, task_steps, workflows,
// workflow_templates, approvals, events, artifacts, memory_index,
// mcp_registry, skill_registry, sessions, snapshots, plus the
// cross-process model lease row.
//
// It shares the database file with the legacy internal/state store:
// migrations add missing columns to pre-existing workflows/events
// tables instead of replacing them, so old data survives. Rollback
// journal (not WAL — see internal/state Store: a short-lived
// collaboration MCP process closing its handle unlinks -wal/-shm
// under the daemon's idle handles, orphaning their writes), one
// pooled connection, busy_timeout: the daemon and the collaboration
// MCP process may both open the file; writers serialize through
// SQLite, never through in-process locks alone.
//
// Large payloads never enter BLOBs: artifacts store path+hash+size.
package storage

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"lever/internal/obs"
)

var ErrNotFound = errors.New("storage: not found")

// ErrClosed is returned after Close (shutdown races must not panic).
var ErrClosed = errors.New("storage: closed")

// SchemaVersion is the current migration level.
const SchemaVersion = 1

type DB struct {
	db        *sql.DB // never nilled: methods read it unlocked; closed handle errors, not panics
	mu        sync.Mutex
	closeOnce sync.Once
	closeErr  error
}

// Open opens (creating if needed) the database at path and migrates.
func Open(path string) (*DB, error) {
	if path == "" {
		return nil, errors.New("storage: empty database path")
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("storage: create data dir: %w", err)
		}
	}
	dsn := "file:" + path +
		"?_pragma=journal_mode(DELETE)" +
		"&_pragma=busy_timeout(5000)" +
		"&_pragma=cache_size(-2000)" +
		"&_pragma=synchronous(FULL)" +
		"&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("storage: open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("storage: ping sqlite: %w", err)
	}
	d := &DB{db: db}
	if err := d.Migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return d, nil
}

// Close is idempotent and safe concurrently with use: in-flight
// queries finish or fail with "database is closed", never panic.
func (d *DB) Close() error {
	d.closeOnce.Do(func() { d.closeErr = d.db.Close() })
	return d.closeErr
}

// SQL exposes the handle for sibling packages' narrow queries
// (lease claim, task claim). Callers must not close it.
func (d *DB) SQL() *sql.DB { return d.db }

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

// tables: name -> CREATE statement for a fresh database. Column
// additions for legacy tables are handled in addMissingColumns.
var tables = []string{
	`CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS tasks (
		id TEXT PRIMARY KEY,
		seq INTEGER NOT NULL,
		parent_id TEXT NOT NULL DEFAULT '',
		workflow_id TEXT NOT NULL DEFAULT '',
		role TEXT NOT NULL DEFAULT '',
		title TEXT NOT NULL DEFAULT '',
		objective TEXT NOT NULL DEFAULT '',
		context TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL,
		approved INTEGER NOT NULL DEFAULT 0,
		cancel_requested INTEGER NOT NULL DEFAULT 0,
		idempotency_key TEXT NOT NULL DEFAULT '',
		result_json TEXT NOT NULL DEFAULT '',
		error_code TEXT NOT NULL DEFAULT '',
		usage_json TEXT NOT NULL DEFAULT '',
		timeout_ms INTEGER NOT NULL DEFAULT 0,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		started_at TEXT,
		finished_at TEXT)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_tasks_idempotency
		ON tasks(idempotency_key) WHERE idempotency_key <> ''`,
	`CREATE INDEX IF NOT EXISTS idx_tasks_status_seq ON tasks(status, seq)`,
	`CREATE TABLE IF NOT EXISTS task_steps (
		id TEXT PRIMARY KEY,
		task_id TEXT NOT NULL REFERENCES tasks(id),
		seq INTEGER NOT NULL,
		kind TEXT NOT NULL,
		status TEXT NOT NULL,
		detail_json TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL)`,
	`CREATE INDEX IF NOT EXISTS idx_task_steps_task ON task_steps(task_id, seq)`,
	`CREATE TABLE IF NOT EXISTS workflows (
		id TEXT PRIMARY KEY,
		title TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL,
		nodes_json TEXT NOT NULL DEFAULT '[]',
		definition_json TEXT NOT NULL DEFAULT '',
		version INTEGER NOT NULL DEFAULT 1,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS workflow_templates (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL DEFAULT '',
		description TEXT NOT NULL DEFAULT '',
		definition_json TEXT NOT NULL DEFAULT '',
		version INTEGER NOT NULL DEFAULT 1,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS approvals (
		id TEXT PRIMARY KEY,
		task_id TEXT NOT NULL DEFAULT '',
		workflow_id TEXT NOT NULL DEFAULT '',
		level INTEGER NOT NULL DEFAULT 2,
		subject TEXT NOT NULL DEFAULT '',
		detail TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'pending',
		decided_by TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		decided_at TEXT,
		expires_at TEXT)`,
	`CREATE INDEX IF NOT EXISTS idx_approvals_status ON approvals(status, created_at)`,
	`CREATE TABLE IF NOT EXISTS events (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		workflow_id TEXT NOT NULL DEFAULT '',
		node_id TEXT NOT NULL DEFAULT '',
		task_id TEXT NOT NULL DEFAULT '',
		kind TEXT NOT NULL,
		detail TEXT NOT NULL DEFAULT '',
		at TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS artifacts (
		id TEXT PRIMARY KEY,
		task_id TEXT NOT NULL DEFAULT '',
		workflow_id TEXT NOT NULL DEFAULT '',
		path TEXT NOT NULL,
		sha256 TEXT NOT NULL DEFAULT '',
		size_bytes INTEGER NOT NULL DEFAULT 0,
		kind TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS memory_index (
		id TEXT PRIMARY KEY,
		path TEXT NOT NULL,
		title TEXT NOT NULL DEFAULT '',
		summary TEXT NOT NULL DEFAULT '',
		sha256 TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS mcp_registry (
		name TEXT PRIMARY KEY,
		command TEXT NOT NULL DEFAULT '',
		args_json TEXT NOT NULL DEFAULT '[]',
		version TEXT NOT NULL DEFAULT '',
		sha256 TEXT NOT NULL DEFAULT '',
		approved INTEGER NOT NULL DEFAULT 0,
		tools_json TEXT NOT NULL DEFAULT '[]',
		updated_at TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS skill_registry (
		name TEXT PRIMARY KEY,
		path TEXT NOT NULL DEFAULT '',
		version TEXT NOT NULL DEFAULT '',
		sha256 TEXT NOT NULL DEFAULT '',
		approved INTEGER NOT NULL DEFAULT 0,
		permissions_json TEXT NOT NULL DEFAULT '[]',
		updated_at TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS sessions (
		id TEXT PRIMARY KEY,
		task_id TEXT NOT NULL DEFAULT '',
		kind TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		closed_at TEXT)`,
	`CREATE TABLE IF NOT EXISTS snapshots (
		id TEXT PRIMARY KEY,
		kind TEXT NOT NULL DEFAULT '',
		path TEXT NOT NULL DEFAULT '',
		sha256 TEXT NOT NULL DEFAULT '',
		size_bytes INTEGER NOT NULL DEFAULT 0,
		created_at TEXT NOT NULL)`,
	// Single-row cross-process model lease (id is always 1).
	`CREATE TABLE IF NOT EXISTS model_lease (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		holder TEXT NOT NULL DEFAULT '',
		acquired_at TEXT NOT NULL DEFAULT '',
		heartbeat_at TEXT NOT NULL DEFAULT '',
		expires_at TEXT NOT NULL DEFAULT '')`,
	`INSERT OR IGNORE INTO model_lease (id) VALUES (1)`,
}

// legacyColumns are added to tables that may already exist from the
// old state store with a narrower schema.
var legacyColumns = map[string]map[string]string{
	"workflows": {
		"definition_json": `ALTER TABLE workflows ADD COLUMN definition_json TEXT NOT NULL DEFAULT ''`,
		"version":         `ALTER TABLE workflows ADD COLUMN version INTEGER NOT NULL DEFAULT 1`,
	},
	"events": {
		"task_id": `ALTER TABLE events ADD COLUMN task_id TEXT NOT NULL DEFAULT ''`,
	},
}

// Migrate is idempotent: safe on every startup, on fresh and legacy
// databases alike.
func (d *DB) Migrate() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, stmt := range tables {
		if _, err := d.db.Exec(stmt); err != nil {
			return fmt.Errorf("storage: migrate: %w\n%s", err, firstLine(stmt))
		}
	}
	for table, cols := range legacyColumns {
		existing, err := d.tableColumns(table)
		if err != nil {
			return err
		}
		for col, ddl := range cols {
			if !existing[col] {
				if _, err := d.db.Exec(ddl); err != nil {
					return fmt.Errorf("storage: migrate add %s.%s: %w", table, col, err)
				}
			}
		}
	}
	// The events task index can only be created once task_id exists
	// (legacy events tables gain it above).
	if _, err := d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_events_task ON events(task_id, id)`); err != nil {
		return fmt.Errorf("storage: migrate events index: %w", err)
	}
	if _, err := d.db.Exec(
		`INSERT OR IGNORE INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
		SchemaVersion, nowStr()); err != nil {
		return fmt.Errorf("storage: record migration: %w", err)
	}
	return nil
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func (d *DB) tableColumns(table string) (map[string]bool, error) {
	rows, err := d.db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return nil, fmt.Errorf("storage: pragma %s: %w", table, err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}

// Version returns the highest applied migration version.
func (d *DB) Version() (int, error) {
	var v sql.NullInt64
	err := d.db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&v)
	if err != nil {
		return 0, err
	}
	return int(v.Int64), nil
}

// TableNames lists user tables (diagnostics/tests).
func (d *DB) TableNames() ([]string, error) {
	rows, err := d.db.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// AppendEvent records a durable event (human-readable kind + detail;
// callers must not put secrets in detail).
func (d *DB) AppendEvent(taskID, workflowID, kind, detail string) error {
	_, err := d.db.Exec(
		`INSERT INTO events (task_id, workflow_id, kind, detail, at) VALUES (?, ?, ?, ?, ?)`,
		taskID, workflowID, kind, detail, nowStr())
	return err
}

// DeleteTask removes a task row with its steps and events in one
// transaction. Approval rows are kept (decided history); pending
// ones must be cancelled by the caller first.
func (d *DB) DeleteTask(id string) (bool, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`DELETE FROM events WHERE task_id = ?`,
		`DELETE FROM task_steps WHERE task_id = ?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return false, err
		}
	}
	res, err := tx.Exec(`DELETE FROM tasks WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 0 {
		return false, nil
	}
	return true, tx.Commit()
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
