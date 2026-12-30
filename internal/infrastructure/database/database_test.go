package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	_ "modernc.org/sqlite"
)

// rawExec builds a legacy fixture directly, bypassing database
// (the fixture must look like what an old build left on disk).
func rawExec(t *testing.T, path, script string) {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(script); err != nil {
		t.Fatalf("fixture: %v", err)
	}
}

func queryInt(t *testing.T, db *DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.SQL().QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func queryString(t *testing.T, db *DB, query string, args ...any) string {
	t.Helper()
	var s string
	if err := db.SQL().QueryRow(query, args...).Scan(&s); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return s
}

func snapshotsIn(t *testing.T, dir string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, "pre-migrate-*.db"))
	if err != nil {
		t.Fatal(err)
	}
	return matches
}

// Post-v5 schema (M12 step 7): dead tables dropped.
var wantUnionTables = []string{
	"schema_migrations", "tasks", "workflows",
	"approvals", "events", "model_lease", "node_runs",
	"approval_cards", "migration_state",
}

func assertUnionSchema(t *testing.T, db *DB) {
	t.Helper()
	names, err := db.TableNames()
	if err != nil {
		t.Fatal(err)
	}
	set := map[string]bool{}
	for _, n := range names {
		set[n] = true
	}
	for _, w := range wantUnionTables {
		if !set[w] {
			t.Errorf("missing table %s (have %v)", w, names)
		}
	}
	for _, idx := range []string{
		"idx_tasks_idempotency", "idx_tasks_status_seq",
		"idx_approvals_status",
		"idx_events_task", "idx_events_workflow", "idx_node_runs_workflow",
		"idx_approval_cards_node", "idx_approval_cards_status",
		"idx_approval_cards_pending_node", "idx_approvals_task_status",
	} {
		if n := queryInt(t, db,
			`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, idx); n != 1 {
			t.Errorf("missing index %s", idx)
		}
	}
	if v, err := db.Version(); err != nil || v != CurrentVersion {
		t.Errorf("version = %d, %v; want %d", v, err, CurrentVersion)
	}
	// events.task_id widened regardless of legacy shape; the
	// dead columns are gone after the v5 rebuild.
	cols, err := tableColumns(context.Background(), db.SQL(), "events")
	if err != nil {
		t.Fatal(err)
	}
	if !cols["task_id"] {
		t.Errorf("events.task_id missing after migration")
	}
	for _, dead := range DroppedDeadTables {
		if set[dead] {
			t.Errorf("dead table %s still present after v5", dead)
		}
	}
	for _, dc := range DroppedDeadColumns {
		table, col, _ := strings.Cut(dc, ".")
		cols, err := tableColumns(context.Background(), db.SQL(), table)
		if err != nil {
			t.Fatal(err)
		}
		if cols[col] {
			t.Errorf("dead column %s still present after v5", dc)
		}
	}
}

func TestOpenFreshUnionSchemaAndPragmas(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	assertUnionSchema(t, db)
	// Durable posture unchanged: DELETE journal / FULL / FK /
	// busy_timeout 5000 / single connection.
	if mode := queryString(t, db, `PRAGMA journal_mode`); mode != "delete" {
		t.Errorf("journal_mode = %q, want delete", mode)
	}
	if n := queryInt(t, db, `PRAGMA synchronous`); n != 2 {
		t.Errorf("synchronous = %d, want 2 (FULL)", n)
	}
	if n := queryInt(t, db, `PRAGMA foreign_keys`); n != 1 {
		t.Errorf("foreign_keys = %d, want 1", n)
	}
	if n := queryInt(t, db, `PRAGMA busy_timeout`); n != 5000 {
		t.Errorf("busy_timeout = %d, want 5000", n)
	}
	if n := db.SQL().Stats().MaxOpenConnections; n != 1 {
		t.Errorf("MaxOpenConnections = %d, want 1", n)
	}
	if n := queryInt(t, db, `SELECT COUNT(*) FROM model_lease WHERE id=1`); n != 1 {
		t.Errorf("model_lease seed rows = %d, want 1", n)
	}
	if got := snapshotsIn(t, dir); len(got) != 0 {
		t.Errorf("fresh open took snapshots %v, want none", got)
	}
	// Reopen at current version: no migration, no snapshot.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	assertUnionSchema(t, db2)
	if got := snapshotsIn(t, dir); len(got) != 0 {
		t.Errorf("current-version reopen took snapshots %v, want none", got)
	}
}

// Old state-only database: narrow workflows/events + node_runs,
// no schema_migrations, plus approvals.json beside it. Upgrade
// must preserve rows, widen tables, snapshot db + approvals.
func TestUpgradeNarrowStateOnlyFixture(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	rawExec(t, path, `
CREATE TABLE workflows (id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL, nodes_json TEXT NOT NULL DEFAULT '[]',
 created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE TABLE node_runs (run_id TEXT PRIMARY KEY,
 workflow_id TEXT NOT NULL REFERENCES workflows(id), node_id TEXT NOT NULL,
 attempt INTEGER NOT NULL, status TEXT NOT NULL, started_at TEXT,
 finished_at TEXT, input_hash TEXT NOT NULL DEFAULT '', output_json TEXT,
 error_code TEXT NOT NULL DEFAULT '', side_effect_state TEXT NOT NULL DEFAULT '',
 UNIQUE (workflow_id, node_id, attempt));
CREATE TABLE events (id INTEGER PRIMARY KEY AUTOINCREMENT,
 workflow_id TEXT NOT NULL DEFAULT '', node_id TEXT NOT NULL DEFAULT '',
 kind TEXT NOT NULL, detail TEXT NOT NULL DEFAULT '', at TEXT NOT NULL);
INSERT INTO workflows VALUES ('wf1','old','completed','[]','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z');
INSERT INTO node_runs (run_id,workflow_id,node_id,attempt,status) VALUES ('r1','wf1','n1',1,'succeeded');
INSERT INTO events (workflow_id,node_id,kind,detail,at) VALUES ('wf1','n1','done','','2026-01-01T00:00:00Z');`)
	approvals := []byte(`[{"id":"ap_wf1_n1","status":"pending"}]`)
	if err := os.WriteFile(filepath.Join(dir, "approvals.json"), approvals, 0o600); err != nil {
		t.Fatal(err)
	}

	db, err := Open(path)
	if err != nil {
		t.Fatalf("upgrade narrow fixture: %v", err)
	}
	defer db.Close()
	assertUnionSchema(t, db)
	if got := queryString(t, db, `SELECT title FROM workflows WHERE id='wf1'`); got != "old" {
		t.Errorf("legacy workflow title = %q", got)
	}
	if got := queryString(t, db, `SELECT status FROM node_runs WHERE run_id='r1'`); got != "succeeded" {
		t.Errorf("legacy node run status = %q", got)
	}
	if n := queryInt(t, db, `SELECT COUNT(*) FROM events WHERE workflow_id='wf1' AND task_id=''`); n != 1 {
		t.Errorf("legacy event rows = %d, want 1 with default task_id", n)
	}
	// Snapshot pair exists; the db snapshot is the pre-migration
	// image (no tasks table), approvals copy is byte-identical.
	snaps := snapshotsIn(t, dir)
	if len(snaps) != 1 || !strings.Contains(filepath.Base(snaps[0]), "pre-migrate-0-") {
		t.Fatalf("snapshots = %v, want one pre-migrate-0-*", snaps)
	}
	snapDB, err := sql.Open("sqlite", "file:"+snaps[0]+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer snapDB.Close()
	var n int
	if err := snapDB.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='tasks'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("snapshot already migrated (tasks table present)")
	}
	if err := snapDB.QueryRow(`SELECT COUNT(*) FROM workflows WHERE id='wf1'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("snapshot lost legacy workflow: n=%d err=%v", n, err)
	}
	copies, _ := filepath.Glob(filepath.Join(dir, "approvals.json.pre-migrate-*"))
	if len(copies) != 1 {
		t.Fatalf("approvals copies = %v, want 1", copies)
	}
	if raw, err := os.ReadFile(copies[0]); err != nil || string(raw) != string(approvals) {
		t.Errorf("approvals copy = %q, %v", raw, err)
	}
	// M12 step 5: the legacy card was imported into
	// approval_cards and the file retired to .migrated-*
	// (kept as rollback material, byte-identical).
	if n := queryInt(t, db,
		`SELECT COUNT(*) FROM approval_cards WHERE id='ap_wf1_n1' AND status='pending'`); n != 1 {
		t.Errorf("imported approval cards = %d, want 1 pending", n)
	}
	if _, err := os.Stat(filepath.Join(dir, "approvals.json")); !os.IsNotExist(err) {
		t.Errorf("approvals.json still live after import: %v", err)
	}
	migrated, _ := filepath.Glob(filepath.Join(dir, "approvals.json.migrated-*"))
	if len(migrated) != 1 {
		t.Fatalf("migrated approvals files = %v, want 1", migrated)
	}
	if raw, err := os.ReadFile(migrated[0]); err != nil || string(raw) != string(approvals) {
		t.Errorf("migrated approvals copy = %q, %v", raw, err)
	}
}

// Old storage-only database (collab-first): wide tables,
// schema_migrations version 1 without checksum, no node_runs.
// Upgrade adds the state side and backfills the v1 checksum.
func TestUpgradeWideStorageOnlyFixture(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	rawExec(t, path, `
CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL);
INSERT INTO schema_migrations VALUES (1, '2026-01-01T00:00:00Z');
CREATE TABLE workflows (id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL, nodes_json TEXT NOT NULL DEFAULT '[]',
 definition_json TEXT NOT NULL DEFAULT '', version INTEGER NOT NULL DEFAULT 1,
 created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE TABLE events (id INTEGER PRIMARY KEY AUTOINCREMENT,
 workflow_id TEXT NOT NULL DEFAULT '', node_id TEXT NOT NULL DEFAULT '',
 task_id TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL,
 detail TEXT NOT NULL DEFAULT '', at TEXT NOT NULL);
CREATE TABLE tasks (id TEXT PRIMARY KEY, seq INTEGER NOT NULL,
 parent_id TEXT NOT NULL DEFAULT '', workflow_id TEXT NOT NULL DEFAULT '',
 role TEXT NOT NULL DEFAULT '', title TEXT NOT NULL DEFAULT '',
 objective TEXT NOT NULL DEFAULT '', context TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL, approved INTEGER NOT NULL DEFAULT 0,
 cancel_requested INTEGER NOT NULL DEFAULT 0,
 idempotency_key TEXT NOT NULL DEFAULT '', result_json TEXT NOT NULL DEFAULT '',
 error_code TEXT NOT NULL DEFAULT '', usage_json TEXT NOT NULL DEFAULT '',
 timeout_ms INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL, started_at TEXT, finished_at TEXT);
INSERT INTO workflows VALUES ('wf1','wide','ready','[]','',1,'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z');
INSERT INTO events (task_id,kind,at) VALUES ('t1','task_queued','2026-01-01T00:00:00Z');`)

	db, err := Open(path)
	if err != nil {
		t.Fatalf("upgrade wide fixture: %v", err)
	}
	defer db.Close()
	assertUnionSchema(t, db)
	if got := queryString(t, db, `SELECT title FROM workflows WHERE id='wf1'`); got != "wide" {
		t.Errorf("legacy workflow title = %q", got)
	}
	if n := queryInt(t, db, `SELECT COUNT(*) FROM events WHERE task_id='t1'`); n != 1 {
		t.Errorf("legacy task event rows = %d", n)
	}
	// v1 checksum backfilled, v2 recorded with checksum.
	for _, m := range migrations {
		if got := queryString(t, db,
			`SELECT checksum FROM schema_migrations WHERE version=?`, m.version); got != m.checksum() {
			t.Errorf("version %d checksum = %q, want %q", m.version, got, m.checksum())
		}
	}
	if snaps := snapshotsIn(t, dir); len(snaps) != 1 ||
		!strings.Contains(filepath.Base(snaps[0]), "pre-migrate-1-") {
		t.Errorf("snapshots = %v, want one pre-migrate-1-*", snaps)
	}
}

// Version gate: a database from a newer build is refused
// before any write — no snapshot, version row untouched.
func TestVersionGateRefusesNewerDatabase(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	rawExec(t, path, `
CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL, checksum TEXT NOT NULL DEFAULT '');
INSERT INTO schema_migrations VALUES (999, '2027-01-01T00:00:00Z', 'future');`)
	db, err := Open(path)
	if err == nil {
		db.Close()
		t.Fatal("Open succeeded on version 999 database")
	}
	if !errors.Is(err, ErrVersionTooNew) {
		t.Fatalf("err = %v, want ErrVersionTooNew", err)
	}
	if snaps := snapshotsIn(t, dir); len(snaps) != 0 {
		t.Errorf("gate refusal took snapshots %v", snaps)
	}
	raw, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var tables int
	if err := raw.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='tasks'`).Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if tables != 0 {
		t.Errorf("gate refusal still migrated (tasks table created)")
	}
}

func TestChecksumMismatchRefused(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL().Exec(
		`UPDATE schema_migrations SET checksum='tampered' WHERE version=?`, CurrentVersion); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := Open(path); !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("err = %v, want ErrChecksumMismatch", err)
	}
}

// Snapshot failure is fail-closed: migration refused, database
// left at its old version, retry succeeds once writable.
func TestSnapshotFailureRefusesMigration(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	rawExec(t, path, `
CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL);
INSERT INTO schema_migrations VALUES (1, '2026-01-01T00:00:00Z');`)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	_, err := Open(path)
	_ = os.Chmod(dir, 0o700)
	if err == nil {
		t.Fatal("Open migrated despite snapshot failure")
	}
	if !strings.Contains(err.Error(), "snapshot") {
		t.Fatalf("err = %v, want snapshot failure", err)
	}
	raw, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	var maxV int
	if err := raw.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&maxV); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	if maxV != 1 {
		t.Fatalf("version after refused migration = %d, want 1", maxV)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatalf("retry after fixing permissions: %v", err)
	}
	defer db.Close()
	assertUnionSchema(t, db)
}

// Snapshot retention: only the newest two survive.
func TestSnapshotRetentionKeepsTwo(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 3; i++ {
		name := filepath.Join(dir, fmt.Sprintf("pre-migrate-0-2-2026010%dT000000.000000000Z.db", i+1))
		if err := os.WriteFile(name, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, "state.db")
	rawExec(t, path, `
CREATE TABLE workflows (id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL, nodes_json TEXT NOT NULL DEFAULT '[]',
 created_at TEXT NOT NULL, updated_at TEXT NOT NULL);`)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if snaps := snapshotsIn(t, dir); len(snaps) != 2 {
		t.Errorf("snapshots after prune = %v, want 2", snaps)
	}
}

// Concurrent first-opens of a legacy database (in-process
// handles; the cross-process variant is below) must all
// succeed with one migrated result — no duplicate-column race.
func TestConcurrentFirstOpenLegacy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	rawExec(t, path, `
CREATE TABLE workflows (id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL, nodes_json TEXT NOT NULL DEFAULT '[]',
 created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE TABLE events (id INTEGER PRIMARY KEY AUTOINCREMENT,
 workflow_id TEXT NOT NULL DEFAULT '', node_id TEXT NOT NULL DEFAULT '',
 kind TEXT NOT NULL, detail TEXT NOT NULL DEFAULT '', at TEXT NOT NULL);
INSERT INTO workflows VALUES ('wf1','old','ready','[]','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z');`)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			db, err := Open(path)
			if err != nil {
				errs <- err
				return
			}
			defer db.Close()
			if v, err := db.Version(); err != nil || v != CurrentVersion {
				errs <- fmt.Errorf("version %d %v", v, err)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	assertUnionSchema(t, db)
	if n := queryInt(t, db, `SELECT COUNT(*) FROM workflows WHERE id='wf1'`); n != 1 {
		t.Errorf("legacy workflow rows = %d", n)
	}
}

// TestHelperProcess is the child half of the cross-process
// tests: it opens the database named by the environment and
// exits 0, or exits 3 when the version gate refuses.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("LEVER_DB_HELPER") != "1" {
		t.Skip("helper only")
	}
	db, err := Open(os.Getenv("LEVER_DB_HELPER_PATH"))
	if err != nil {
		if errors.Is(err, ErrVersionTooNew) {
			os.Exit(3)
		}
		fmt.Fprintln(os.Stderr, "helper open:", err)
		os.Exit(1)
	}
	_ = db.Close()
	os.Exit(0)
}

func runHelpers(t *testing.T, path string, n int) []error {
	t.Helper()
	cmds := make([]*exec.Cmd, n)
	for i := range cmds {
		cmd := exec.Command(os.Args[0], "-test.run=TestHelperProcess", "-test.v")
		cmd.Env = append(os.Environ(),
			"LEVER_DB_HELPER=1", "LEVER_DB_HELPER_PATH="+path)
		cmds[i] = cmd
	}
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i, cmd := range cmds {
		wg.Add(1)
		go func(i int, cmd *exec.Cmd) {
			defer wg.Done()
			out, err := cmd.CombinedOutput()
			if err != nil {
				errs[i] = fmt.Errorf("%v\n%s", err, out)
			}
		}(i, cmd)
	}
	wg.Wait()
	return errs
}

// Daemon + collab simultaneous first-open of a legacy database
// (separate processes, as in production): all succeed, schema
// ends at the union, legacy data intact.
func TestCrossProcessFirstOpenLegacy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	rawExec(t, path, `
CREATE TABLE workflows (id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL, nodes_json TEXT NOT NULL DEFAULT '[]',
 created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE TABLE events (id INTEGER PRIMARY KEY AUTOINCREMENT,
 workflow_id TEXT NOT NULL DEFAULT '', node_id TEXT NOT NULL DEFAULT '',
 kind TEXT NOT NULL, detail TEXT NOT NULL DEFAULT '', at TEXT NOT NULL);
INSERT INTO workflows VALUES ('wf1','old','ready','[]','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z');`)
	for i, err := range runHelpers(t, path, 4) {
		if err != nil {
			t.Errorf("helper %d: %v", i, err)
		}
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	assertUnionSchema(t, db)
	if n := queryInt(t, db, `SELECT COUNT(*) FROM workflows WHERE id='wf1'`); n != 1 {
		t.Errorf("legacy workflow rows = %d", n)
	}
}

// The version gate holds in a separate (older) process too:
// the helper must exit with the gate code, not migrate.
func TestCrossProcessVersionGate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	rawExec(t, path, `
CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL, checksum TEXT NOT NULL DEFAULT '');
INSERT INTO schema_migrations VALUES (999, '2027-01-01T00:00:00Z', 'future');`)
	errs := runHelpers(t, path, 1)
	if errs[0] == nil || !strings.Contains(errs[0].Error(), "exit status 3") {
		t.Fatalf("helper err = %v, want exit status 3 (version gate)", errs[0])
	}
}
