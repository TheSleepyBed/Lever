package storage

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"private-agent/internal/state"
)

var wantTables = []string{
	"tasks", "task_steps", "workflows", "workflow_templates", "approvals",
	"events", "artifacts", "memory_index", "mcp_registry", "skill_registry",
	"sessions", "snapshots",
}

func TestMigrateFreshIdempotentAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	names, err := db.TableNames()
	if err != nil {
		t.Fatal(err)
	}
	set := map[string]bool{}
	for _, n := range names {
		set[n] = true
	}
	for _, w := range wantTables {
		if !set[w] {
			t.Errorf("missing table %s (have %v)", w, names)
		}
	}
	if v, _ := db.Version(); v != SchemaVersion {
		t.Errorf("version = %d", v)
	}
	task := &Task{ID: "t1", Role: "researcher", Objective: "x", Status: "queued", IdempotencyKey: "k1"}
	created, err := db.CreateTask(task)
	if err != nil || !created || task.Seq != 1 {
		t.Fatalf("create: %v created=%v seq=%d", err, created, task.Seq)
	}
	dup := &Task{ID: "t2", Objective: "x", Status: "queued", IdempotencyKey: "k1"}
	created, err = db.CreateTask(dup)
	if err != nil || created || dup.ID != "t1" {
		t.Fatalf("idempotent resubmit: %v created=%v id=%s", err, created, dup.ID)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db2, err := Open(path) // restart recovery: data survives
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	got, err := db2.GetTask("t1")
	if err != nil || got.Objective != "x" {
		t.Fatalf("after reopen: %v %+v", err, got)
	}
}

func TestLegacyStateDBMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	// Old internal/state schema (workflows/events/node_runs only).
	if _, err := raw.Exec(`
CREATE TABLE workflows (id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL, nodes_json TEXT NOT NULL DEFAULT '[]',
 created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE TABLE events (id INTEGER PRIMARY KEY AUTOINCREMENT,
 workflow_id TEXT NOT NULL DEFAULT '', node_id TEXT NOT NULL DEFAULT '',
 kind TEXT NOT NULL, detail TEXT NOT NULL DEFAULT '', at TEXT NOT NULL);
INSERT INTO workflows VALUES ('wf1','old','completed','[]','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z');
INSERT INTO events (workflow_id,kind,detail,at) VALUES ('wf1','done','','2026-01-01T00:00:00Z');`); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	db, err := Open(path)
	if err != nil {
		t.Fatalf("migrate legacy: %v", err)
	}
	defer db.Close()
	var title string
	if err := db.SQL().QueryRow(`SELECT title FROM workflows WHERE id='wf1'`).Scan(&title); err != nil || title != "old" {
		t.Fatalf("legacy workflow lost: %v %q", err, title)
	}
	if err := db.AppendEvent("t1", "wf1", "task_queued", "hi"); err != nil {
		t.Fatal(err)
	}
	evs, err := db.ListEvents("t1", 10)
	if err != nil || len(evs) != 1 {
		t.Fatalf("events: %v %v", err, evs)
	}
}

func TestTransitionCASAndRecovery(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, id := range []string{"a", "b", "c"} {
		if _, err := db.CreateTask(&Task{ID: id, Objective: id, Status: "queued"}); err != nil {
			t.Fatal(err)
		}
	}
	head, _ := db.OldestQueued()
	if head == nil || head.ID != "a" {
		t.Fatalf("FIFO head = %+v", head)
	}
	ok, _ := db.TransitionTask("a", "queued", "planning", nil)
	if !ok {
		t.Fatal("claim a failed")
	}
	ok, _ = db.TransitionTask("a", "queued", "planning", nil)
	if ok {
		t.Fatal("second claim must lose the CAS")
	}
	if _, err := db.TransitionTask("a", "planning", "running", nil); err != nil {
		t.Fatal(err)
	}
	n, err := db.RecoverInterrupted(time.Now().Add(time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("recover: %v n=%d", err, n)
	}
	got, _ := db.GetTask("a")
	if got.Status != "unknown" {
		t.Errorf("interrupted task = %s, want unknown", got.Status)
	}
	// A fresh running task (another process executing it) must
	// NOT be recovered by a second process starting up.
	if _, err := db.CreateTask(&Task{ID: "live", Objective: "x", Status: "queued"}); err != nil {
		t.Fatal(err)
	}
	db.TransitionTask("live", "queued", "planning", nil)
	db.TransitionTask("live", "planning", "running", nil)
	if n, err := db.RecoverInterrupted(time.Now().Add(-time.Minute)); err != nil || n != 0 {
		t.Fatalf("fresh running task reaped: n=%d err=%v", n, err)
	}
	got, _ = db.GetTask("b")
	if got.Status != "queued" {
		t.Errorf("queued task touched by recovery: %s", got.Status)
	}
}

func TestLeaseRowExpiry(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ok, _ := db.LeaseTryAcquire("one", 50*time.Millisecond)
	if !ok {
		t.Fatal("first acquire")
	}
	ok, _ = db.LeaseTryAcquire("two", time.Minute)
	if ok {
		t.Fatal("second acquire while held")
	}
	time.Sleep(70 * time.Millisecond)
	ok, _ = db.LeaseTryAcquire("two", time.Minute)
	if !ok {
		t.Fatal("acquire after expiry")
	}
	if err := db.LeaseRelease("one"); err != nil {
		t.Fatal(err)
	}
	cur, _ := db.LeaseCurrent()
	if cur.Holder != "two" {
		t.Errorf("release by non-holder stole lease: %q", cur.Holder)
	}
}

func TestRegistriesAndApprovals(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.UpsertWorkflow("w1", "t", "draft", "{}"); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertTemplate("tpl1", "research", "", "{}"); err != nil {
		t.Fatal(err)
	}
	if err := db.AddArtifact("a1", "t1", "", "/tmp/x", "abc", 3, "report"); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertMemoryIndex("m1", "memory/profile.md", "p", "s", "h"); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertMCP("collab", "agent", "[]", "1", "h", true, "[]"); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSkill("s1", "/x", "1", "h", false, "[]"); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertSession("sess1", "t1", "acp", "open"); err != nil {
		t.Fatal(err)
	}
	if err := db.AddSnapshot("snap1", "db", "/tmp/s", "h", 10); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateApproval(&Approval{ID: "ap1", TaskID: "t1", Level: 2, Subject: "write"}); err != nil {
		t.Fatal(err)
	}
	ok, _ := db.DecideApproval("ap1", "approved", "user")
	if !ok {
		t.Fatal("decide")
	}
	ok, _ = db.DecideApproval("ap1", "rejected", "user")
	if ok {
		t.Fatal("double decide must fail")
	}
}

// Regression (2026-12-27 loop trial): dsh spawns the collaboration
// MCP process, kills it ~90ms later and respawns it. The killed
// process's DB close checkpointed and unlinked state.db-wal/-shm
// while the daemon's two idle handles (state + storage) still had
// them open, so every later node_run/event write went to a deleted
// inode: visible via the API, absent on disk and after restart.
// The file therefore uses a rollback journal, not WAL. This test
// pins that: a third handle opening+closing (the killed collab)
// must not orphan the long-lived handles' later writes.
func TestShortLivedHandleCloseDoesNotOrphanWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	st, err := state.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	core, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	wf := &state.Workflow{ID: "wf1", Title: "t", Status: state.WorkflowStatusReady,
		Nodes: []state.Node{{ID: "n1", Type: "start", Preset: "start"}}}
	if err := st.CreateWorkflow(wf); err != nil {
		t.Fatal(err)
	}
	// Short-lived third handle: opens, migrates, closes.
	short, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := short.Close(); err != nil {
		t.Fatal(err)
	}
	// Long-lived handles keep writing after the close.
	if err := st.AppendEvent("wf1", "n1", "node_finished", "after short-lived close"); err != nil {
		t.Fatal(err)
	}
	if err := core.AppendEvent("", "wf1", "core_after_close", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.SetWorkflowStatus("wf1", state.WorkflowStatusRunning); err != nil {
		t.Fatal(err)
	}
	// A fresh external handle must see all of it.
	ext, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer ext.Close()
	var mode string
	if err := ext.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "delete" {
		t.Fatalf("journal_mode = %q, want delete (WAL side files get orphaned)", mode)
	}
	var status string
	if err := ext.QueryRow(`SELECT status FROM workflows WHERE id='wf1'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "running" {
		t.Fatalf("external status = %q, want running", status)
	}
	for _, kind := range []string{"node_finished", "core_after_close"} {
		var n int
		if err := ext.QueryRow(`SELECT COUNT(*) FROM events WHERE kind=?`, kind).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("external events kind=%s count=%d, want 1", kind, n)
		}
	}
}
