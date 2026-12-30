package database

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// M12 step 5 fixture: an old approvals.json with pending /
// decided / expired / -r cards upgrades into approval_cards
// field-for-field, and the file is retired, not deleted.
func TestImportApprovalsJSONFixture(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	fixture := `[
 {"id":"ap_wf1_gate","workflow_id":"wf1","node_id":"gate","title":"保存文件",
  "detail":"写入 a.txt","risk":"L3","scope":"workspace 内","files":["a.txt"],
  "commands":["cp a b"],"hash":"sha256:aaa","content_hash":"sha256:aaa",
  "role":"executor","action":"file_write","path":"a.txt","reversible":false,
  "status":"pending","created_at":"2026-12-01T10:00:00+08:00",
  "expires_at":"2026-12-02T10:00:00+08:00"},
 {"id":"ap_wf2_gate","workflow_id":"wf2","node_id":"gate","title":"旧卡",
  "status":"rejected","reversible":true,
  "created_at":"2026-11-01T10:00:00Z","decided_at":"2026-11-01T11:00:00Z",
  "decided_by":"ui","reason":"范围太大"},
 {"id":"ap_wf2_gate-r123456","workflow_id":"wf2","node_id":"gate","title":"重问",
  "status":"pending","reversible":true,"created_at":"2026-12-03T10:00:00Z"},
 {"id":"apr-1700000000-7","workflow_id":"wf3","node_id":"n1","title":"过期卡",
  "status":"expired","reversible":true,"created_at":"2026-10-01T10:00:00Z",
  "expires_at":"2026-10-02T10:00:00Z","decided_at":"2026-10-02T10:00:01Z",
  "reason":"approval timed out (fail-closed)"},
 {"id":"ap_wf4_n","workflow_id":"wf4","node_id":"n","title":"已批",
  "status":"approved","reversible":true,"created_at":"2026-09-01T10:00:00Z",
  "decided_at":"2026-09-01T10:05:00Z","decided_by":"ui"}
]`
	if err := os.WriteFile(filepath.Join(dir, "approvals.json"), []byte(fixture), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if n := queryInt(t, db, `SELECT COUNT(*) FROM approval_cards`); n != 5 {
		t.Fatalf("imported cards = %d, want 5", n)
	}
	// Pending card: every field survives; +08:00 instant is
	// stored as the same instant in UTC.
	var title, risk, files, hash, created, expires string
	var reversible int
	if err := db.SQL().QueryRow(`SELECT title, risk, files_json, content_hash,
		reversible, created_at, expires_at FROM approval_cards
		WHERE id='ap_wf1_gate'`).Scan(&title, &risk, &files, &hash,
		&reversible, &created, &expires); err != nil {
		t.Fatal(err)
	}
	if title != "保存文件" || risk != "L3" || files != `["a.txt"]` ||
		hash != "sha256:aaa" || reversible != 0 {
		t.Errorf("pending card fields lost: %q %q %q %q rev=%d", title, risk, files, hash, reversible)
	}
	if created != "2026-12-01T02:00:00Z" || expires != "2026-12-02T02:00:00Z" {
		t.Errorf("times = %q %q, want UTC instants", created, expires)
	}
	// Decided/expired/-r cards keep terminal state and audit.
	for id, want := range map[string]string{
		"ap_wf2_gate": "rejected", "ap_wf2_gate-r123456": "pending",
		"apr-1700000000-7": "expired", "ap_wf4_n": "approved",
	} {
		if got := queryString(t, db,
			`SELECT status FROM approval_cards WHERE id=?`, id); got != want {
			t.Errorf("card %s status = %q, want %q", id, got, want)
		}
	}
	if got := queryString(t, db,
		`SELECT reason FROM approval_cards WHERE id='ap_wf2_gate'`); got != "范围太大" {
		t.Errorf("rejected reason = %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "approvals.json")); !os.IsNotExist(err) {
		t.Errorf("approvals.json not retired: %v", err)
	}
	if migrated, _ := filepath.Glob(filepath.Join(dir, "approvals.json.migrated-*")); len(migrated) != 1 {
		t.Errorf("migrated files = %v, want 1", migrated)
	}

	// Idempotent: reopening imports nothing twice, and even
	// restoring the identical file content is a no-op
	// (content-hash marker), not a duplicate/overwrite.
	db.Close()
	if err := os.WriteFile(filepath.Join(dir, "approvals.json"), []byte(fixture), 0o600); err != nil {
		t.Fatal(err)
	}
	db2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	if n := queryInt(t, db2, `SELECT COUNT(*) FROM approval_cards`); n != 5 {
		t.Errorf("cards after identical re-import = %d, want 5", n)
	}
}

// Corrupt approvals.json: preserved aside, open proceeds
// empty (legacy behaviour), no card rows invented.
func TestImportApprovalsJSONCorruptPreserved(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "approvals.json"),
		[]byte(`[{"id": broken`), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if n := queryInt(t, db, `SELECT COUNT(*) FROM approval_cards`); n != 0 {
		t.Errorf("cards = %d, want 0", n)
	}
	kept, _ := filepath.Glob(filepath.Join(dir, "approvals.json.corrupt-*"))
	if len(kept) != 1 {
		t.Fatalf("corrupt preserves = %v, want 1", kept)
	}
	if raw, _ := os.ReadFile(kept[0]); !strings.Contains(string(raw), "broken") {
		t.Errorf("preserved bytes = %q", raw)
	}
}

// Crash mid-import (fault injected before commit): the whole
// import rolls back — no cards, no marker, file untouched —
// and the next open imports cleanly exactly once.
func TestImportApprovalsJSONCrashRerun(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	fixture := `[{"id":"ap_w_n","workflow_id":"w","node_id":"n","title":"t",
		"status":"pending","reversible":true,"created_at":"2026-12-01T10:00:00Z"}]`
	if err := os.WriteFile(filepath.Join(dir, "approvals.json"), []byte(fixture), 0o600); err != nil {
		t.Fatal(err)
	}
	importFailHook = func() error { return errors.New("simulated crash") }
	_, err := Open(path)
	importFailHook = nil
	if err == nil {
		t.Fatal("Open succeeded despite injected import crash")
	}
	if _, err := os.Stat(filepath.Join(dir, "approvals.json")); err != nil {
		t.Fatalf("approvals.json lost on crashed import: %v", err)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatalf("rerun after crash: %v", err)
	}
	defer db.Close()
	if n := queryInt(t, db, `SELECT COUNT(*) FROM approval_cards WHERE id='ap_w_n'`); n != 1 {
		t.Errorf("cards after rerun = %d, want exactly 1", n)
	}
}

// ID conflict: a JSON card whose id already exists in the DB
// with different content never overwrites the DB row (least
// of all a terminal one); it is isolated to the conflicts
// file while other cards import.
func TestImportApprovalsJSONIDConflictIsolated(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL().Exec(`INSERT INTO approval_cards
		(id, workflow_id, node_id, title, status, created_at, decided_at, decided_by)
		VALUES ('ap_w_n','w','n','DB 已批','approved',
			'2026-12-01T10:00:00Z','2026-12-01T11:00:00Z','ui')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	fixture := `[
	 {"id":"ap_w_n","workflow_id":"w","node_id":"n","title":"JSON 旧 pending",
	  "status":"pending","reversible":true,"created_at":"2026-12-01T10:00:00Z"},
	 {"id":"ap_w2_n","workflow_id":"w2","node_id":"n","title":"新卡",
	  "status":"pending","reversible":true,"created_at":"2026-12-02T10:00:00Z"},
	 {"id":"ap_bad","workflow_id":"w3","node_id":"n","title":"未知状态",
	  "status":"maybe","reversible":true,"created_at":"2026-12-02T10:00:00Z"},
	 {"id":"ap_badtime","workflow_id":"w4","node_id":"n","title":"坏时间",
	  "status":"pending","reversible":true,"created_at":"not-a-time"}
	]`
	if err := os.WriteFile(filepath.Join(dir, "approvals.json"), []byte(fixture), 0o600); err != nil {
		t.Fatal(err)
	}
	db2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	if got := queryString(t, db2,
		`SELECT status || '/' || title FROM approval_cards WHERE id='ap_w_n'`); got != "approved/DB 已批" {
		t.Errorf("terminal DB card overwritten by import: %q", got)
	}
	if n := queryInt(t, db2, `SELECT COUNT(*) FROM approval_cards WHERE id='ap_w2_n'`); n != 1 {
		t.Errorf("non-conflicting card not imported")
	}
	if n := queryInt(t, db2,
		`SELECT COUNT(*) FROM approval_cards WHERE id IN ('ap_bad','ap_badtime')`); n != 0 {
		t.Errorf("invalid cards imported: %d", n)
	}
	conflicts, _ := filepath.Glob(filepath.Join(dir, "approvals-import-conflicts-*.json"))
	if len(conflicts) != 1 {
		t.Fatalf("conflicts files = %v, want 1", conflicts)
	}
	raw, _ := os.ReadFile(conflicts[0])
	for _, want := range []string{"ap_w_n", "ap_bad", "ap_badtime"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("conflicts file missing %s: %s", want, raw)
		}
	}
}

// Pending unique-index conflict on import: two pending cards
// for one node keep the newest pending; the older becomes
// cancelled/superseded-by-import. Duplicate ids in the file
// keep the newest too.
func TestImportApprovalsJSONPendingConflictKeepsNewest(t *testing.T) {
	dir := t.TempDir()
	fixture := `[
	 {"id":"ap_w_n","workflow_id":"w","node_id":"n","title":"旧 pending",
	  "status":"pending","reversible":true,"created_at":"2026-12-01T10:00:00Z"},
	 {"id":"ap_w_n-r99","workflow_id":"w","node_id":"n","title":"新 pending",
	  "status":"pending","reversible":true,"created_at":"2026-12-02T10:00:00Z"},
	 {"id":"ap_w2_n","workflow_id":"w2","node_id":"n","title":"dup 旧",
	  "status":"rejected","reversible":true,"created_at":"2026-12-01T10:00:00Z",
	  "decided_at":"2026-12-01T11:00:00Z"},
	 {"id":"ap_w2_n","workflow_id":"w2","node_id":"n","title":"dup 新",
	  "status":"approved","reversible":true,"created_at":"2026-12-03T10:00:00Z",
	  "decided_at":"2026-12-03T11:00:00Z"}
	]`
	if err := os.WriteFile(filepath.Join(dir, "approvals.json"), []byte(fixture), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := queryString(t, db,
		`SELECT status || '/' || reason FROM approval_cards WHERE id='ap_w_n'`); got != "cancelled/superseded-by-import" {
		t.Errorf("older pending = %q, want cancelled/superseded-by-import", got)
	}
	if got := queryString(t, db,
		`SELECT status FROM approval_cards WHERE id='ap_w_n-r99'`); got != "pending" {
		t.Errorf("newest pending = %q, want pending", got)
	}
	if got := queryString(t, db,
		`SELECT status || '/' || title FROM approval_cards WHERE id='ap_w2_n'`); got != "approved/dup 新" {
		t.Errorf("duplicate id kept %q, want newest", got)
	}
	if n := queryInt(t, db,
		`SELECT COUNT(*) FROM approval_cards WHERE status='pending'`); n != 1 {
		t.Errorf("pending cards = %d, want exactly 1", n)
	}
}

// Cross-process: daemon + collab opening simultaneously with
// a legacy file import it exactly once between them.
func TestImportApprovalsJSONCrossProcess(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	fixture := `[{"id":"ap_w_n","workflow_id":"w","node_id":"n","title":"t",
		"status":"pending","reversible":true,"created_at":"2026-12-01T10:00:00Z"}]`
	if err := os.WriteFile(filepath.Join(dir, "approvals.json"), []byte(fixture), 0o600); err != nil {
		t.Fatal(err)
	}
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
	if n := queryInt(t, db, `SELECT COUNT(*) FROM approval_cards`); n != 1 {
		t.Errorf("cards after cross-process import = %d, want 1", n)
	}
	if migrated, _ := filepath.Glob(filepath.Join(dir, "approvals.json.migrated-*")); len(migrated) != 1 {
		t.Errorf("migrated files = %v, want exactly 1", migrated)
	}
}
