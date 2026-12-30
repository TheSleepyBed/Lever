package database

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// M12 step 7 fixture: a v4 database exactly as the previous
// build left it — dead tables with rows, wide workflows,
// approvals with expires_at, node_runs FK into workflows,
// schema_migrations 1-4. Upgrade must preserve live rows, drop
// dead tables/columns, add the approvals CHECK, keep the FK
// intact, and leave a pre-migration snapshot (rollback unit).
func v4Fixture(t *testing.T, path string, approvalStatus string) {
	t.Helper()
	rawExec(t, path, `
CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL, checksum TEXT NOT NULL DEFAULT '');
INSERT INTO schema_migrations VALUES (1,'2026-01-01T00:00:00Z',''),(2,'2026-01-01T00:00:00Z',''),(3,'2026-01-01T00:00:00Z',''),(4,'2026-01-01T00:00:00Z','');
CREATE TABLE tasks (id TEXT PRIMARY KEY, seq INTEGER NOT NULL, parent_id TEXT NOT NULL DEFAULT '',
 workflow_id TEXT NOT NULL DEFAULT '', role TEXT NOT NULL DEFAULT '', title TEXT NOT NULL DEFAULT '',
 objective TEXT NOT NULL DEFAULT '', context TEXT NOT NULL DEFAULT '', status TEXT NOT NULL,
 approved INTEGER NOT NULL DEFAULT 0, cancel_requested INTEGER NOT NULL DEFAULT 0,
 idempotency_key TEXT NOT NULL DEFAULT '', result_json TEXT NOT NULL DEFAULT '',
 error_code TEXT NOT NULL DEFAULT '', usage_json TEXT NOT NULL DEFAULT '',
 timeout_ms INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
 started_at TEXT, finished_at TEXT);
INSERT INTO tasks (id,seq,objective,status,created_at,updated_at) VALUES ('t1',1,'x','queued','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z');
CREATE TABLE workflows (id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT '', status TEXT NOT NULL,
 nodes_json TEXT NOT NULL DEFAULT '[]', definition_json TEXT NOT NULL DEFAULT '',
 version INTEGER NOT NULL DEFAULT 1, created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
INSERT INTO workflows VALUES ('wf1','keep','ready','[{"id":"n1"}]','{"dead":1}',7,'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z');
CREATE TABLE node_runs (run_id TEXT PRIMARY KEY, workflow_id TEXT NOT NULL REFERENCES workflows(id),
 node_id TEXT NOT NULL, attempt INTEGER NOT NULL, status TEXT NOT NULL, started_at TEXT,
 finished_at TEXT, input_hash TEXT NOT NULL DEFAULT '', output_json TEXT,
 error_code TEXT NOT NULL DEFAULT '', side_effect_state TEXT NOT NULL DEFAULT '',
 UNIQUE (workflow_id, node_id, attempt));
INSERT INTO node_runs (run_id,workflow_id,node_id,attempt,status) VALUES ('r1','wf1','n1',1,'succeeded');
CREATE TABLE approvals (id TEXT PRIMARY KEY, task_id TEXT NOT NULL DEFAULT '',
 workflow_id TEXT NOT NULL DEFAULT '', level INTEGER NOT NULL DEFAULT 2,
 subject TEXT NOT NULL DEFAULT '', detail TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL DEFAULT 'pending', decided_by TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL, decided_at TEXT, expires_at TEXT);
INSERT INTO approvals VALUES ('ap1','t1','wf1',2,'subj','det','`+approvalStatus+`','','2026-01-01T00:00:00Z',NULL,'2026-01-02T00:00:00Z');
CREATE TABLE events (id INTEGER PRIMARY KEY AUTOINCREMENT, workflow_id TEXT NOT NULL DEFAULT '', node_id TEXT NOT NULL DEFAULT '', task_id TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL, detail TEXT NOT NULL DEFAULT '', at TEXT NOT NULL);
CREATE INDEX idx_events_task ON events(task_id, id);
CREATE INDEX idx_events_workflow ON events(workflow_id, id);
CREATE TABLE task_steps (id TEXT PRIMARY KEY, task_id TEXT NOT NULL, seq INTEGER NOT NULL, kind TEXT NOT NULL, status TEXT NOT NULL, detail_json TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
INSERT INTO task_steps VALUES ('s1','t1',1,'k','done','','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z');
CREATE TABLE workflow_templates (id TEXT PRIMARY KEY, name TEXT NOT NULL DEFAULT '', description TEXT NOT NULL DEFAULT '', definition_json TEXT NOT NULL DEFAULT '', version INTEGER NOT NULL DEFAULT 1, created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE TABLE artifacts (id TEXT PRIMARY KEY, task_id TEXT NOT NULL DEFAULT '', workflow_id TEXT NOT NULL DEFAULT '', path TEXT NOT NULL, sha256 TEXT NOT NULL DEFAULT '', size_bytes INTEGER NOT NULL DEFAULT 0, kind TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL);
CREATE TABLE memory_index (id TEXT PRIMARY KEY, path TEXT NOT NULL, title TEXT NOT NULL DEFAULT '', summary TEXT NOT NULL DEFAULT '', sha256 TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL);
CREATE TABLE mcp_registry (name TEXT PRIMARY KEY, command TEXT NOT NULL DEFAULT '', args_json TEXT NOT NULL DEFAULT '[]', version TEXT NOT NULL DEFAULT '', sha256 TEXT NOT NULL DEFAULT '', approved INTEGER NOT NULL DEFAULT 0, tools_json TEXT NOT NULL DEFAULT '[]', updated_at TEXT NOT NULL);
CREATE TABLE skill_registry (name TEXT PRIMARY KEY, path TEXT NOT NULL DEFAULT '', version TEXT NOT NULL DEFAULT '', sha256 TEXT NOT NULL DEFAULT '', approved INTEGER NOT NULL DEFAULT 0, permissions_json TEXT NOT NULL DEFAULT '[]', updated_at TEXT NOT NULL);
CREATE TABLE sessions (id TEXT PRIMARY KEY, task_id TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL, closed_at TEXT);
CREATE TABLE snapshots (id TEXT PRIMARY KEY, kind TEXT NOT NULL DEFAULT '', path TEXT NOT NULL DEFAULT '', sha256 TEXT NOT NULL DEFAULT '', size_bytes INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL);
`)
}

func TestUpgradeV4FixtureCleanup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	v4Fixture(t, path, "pending")

	db, err := Open(path)
	if err != nil {
		t.Fatalf("upgrade v4 fixture: %v", err)
	}
	defer db.Close()
	if v, _ := db.Version(); v != 5 {
		t.Errorf("version = %d, want 5", v)
	}
	assertUnionSchema(t, db)
	// Live rows preserved through both rebuilds.
	if got := queryString(t, db, `SELECT title FROM workflows WHERE id='wf1'`); got != "keep" {
		t.Errorf("workflow title = %q", got)
	}
	if got := queryString(t, db, `SELECT nodes_json FROM workflows WHERE id='wf1'`); got != `[{"id":"n1"}]` {
		t.Errorf("workflow nodes_json = %q", got)
	}
	if got := queryString(t, db, `SELECT status FROM node_runs WHERE run_id='r1'`); got != "succeeded" {
		t.Errorf("node_run status = %q", got)
	}
	if got := queryString(t, db, `SELECT subject FROM approvals WHERE id='ap1'`); got != "subj" {
		t.Errorf("approval subject = %q", got)
	}
	if n := queryInt(t, db, `SELECT COUNT(*) FROM tasks WHERE id='t1'`); n != 1 {
		t.Errorf("tasks = %d", n)
	}
	// FK still enforced after the workflows rebuild.
	if _, err := db.SQL().Exec(
		`INSERT INTO node_runs (run_id,workflow_id,node_id,attempt,status) VALUES ('r2','nope','n1',1,'ready')`); err == nil {
		t.Error("node_runs FK not enforced after workflows rebuild")
	}
	// Approvals CHECK enforced.
	if _, err := db.SQL().Exec(
		`INSERT INTO approvals (id,status,created_at) VALUES ('bad','bogus','2026-01-01T00:00:00Z')`); err == nil {
		t.Error("approvals CHECK not enforced after rebuild")
	}
	// Indexes recreated.
	for _, idx := range []string{"idx_approvals_status", "idx_approvals_task_status"} {
		if n := queryInt(t, db,
			`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, idx); n != 1 {
			t.Errorf("index %s missing after rebuild", idx)
		}
	}
	// Snapshot is the pre-migration (v4) image: dead table present.
	snaps := snapshotsIn(t, dir)
	if len(snaps) != 1 || !strings.Contains(filepath.Base(snaps[0]), "pre-migrate-4-5-") {
		t.Fatalf("snapshots = %v, want one pre-migrate-4-5-*", snaps)
	}
	snapDB, err := sql.Open("sqlite", "file:"+snaps[0]+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer snapDB.Close()
	var n int
	if err := snapDB.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='task_steps'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Error("snapshot is not the v4 image (task_steps missing)")
	}
	// Reopen is a no-op (idempotent; no second snapshot).
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	if got := snapshotsIn(t, dir); len(got) != 1 {
		t.Errorf("reopen took snapshots %v", got)
	}
}

// Rollback: an approvals row outside the status vocabulary
// aborts v5; the database stays exactly at v4 (dead tables and
// expires_at intact), and fixing the row lets the upgrade run.
func TestCleanupV5RollbackOnBadStatus(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	v4Fixture(t, path, "bogus")

	db, err := Open(path)
	if err == nil {
		db.Close()
		t.Fatal("Open succeeded with bogus approvals status")
	}
	if !strings.Contains(err.Error(), "outside pending/approved") {
		t.Fatalf("err = %v", err)
	}
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	var version, dead int
	if err := raw.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 4 {
		t.Errorf("version after failed v5 = %d, want 4 (rolled back)", version)
	}
	if err := raw.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='task_steps'`).Scan(&dead); err != nil {
		t.Fatal(err)
	}
	if dead != 1 {
		t.Error("dead table dropped despite v5 rollback")
	}
	var cols int
	if err := raw.QueryRow(
		`SELECT COUNT(*) FROM pragma_table_info('approvals') WHERE name='expires_at'`).Scan(&cols); err != nil {
		t.Fatal(err)
	}
	if cols != 1 {
		t.Error("approvals.expires_at gone despite v5 rollback")
	}
	if _, err := raw.Exec(`UPDATE approvals SET status='cancelled' WHERE id='ap1'`); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	db2, err := Open(path)
	if err != nil {
		t.Fatalf("upgrade after fixing row: %v", err)
	}
	defer db2.Close()
	if v, _ := db2.Version(); v != 5 {
		t.Errorf("version = %d, want 5", v)
	}
}
