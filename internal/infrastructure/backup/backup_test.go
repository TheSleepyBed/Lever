package backup_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lever/internal/infrastructure/backup"

	_ "modernc.org/sqlite"
)

func setup(t *testing.T) (*backup.Manager, string) {
	t.Helper()
	root := t.TempDir()
	write := func(rel, content string) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// config.toml/auth files exist on disk but are NOT backup
	// sources (secrets excluded, M12 step 7).
	write("config.toml", "[ui]\nmode=\"local\"\n")
	write("auth.json", `{"secret":true}`)
	write("approvals.json", `[]`)
	write("memory/profile.md", "# profile\n\n- owner\n")
	write("knowledge/doc.md", "# doc\n")
	write("skills.json", `["a"]`)
	write("mcp.json", `["b"]`)
	write("cron.json", `[]`)
	write("recipes.json", `{"recipes":[]}`)
	write("state.db", "fake-sqlite-bytes")
	mgr, err := backup.New(root, filepath.Join(t.TempDir(), "backups"), nil)
	if err != nil {
		t.Fatal(err)
	}
	return mgr, root
}

func TestSnapshotVerifyRestore(t *testing.T) {
	mgr, root := setup(t)
	man, err := mgr.Snapshot(backup.Manual)
	if err != nil {
		t.Fatal(err)
	}
	if len(man.Files) < 6 {
		t.Fatalf("snapshot files=%d (%+v)", len(man.Files), man.Files)
	}
	if _, err := mgr.Verify(man.ID); err != nil {
		t.Fatal(err)
	}
	// Damage current state, then restore.
	if err := os.WriteFile(filepath.Join(root, "memory/profile.md"),
		[]byte("corrupted"), 0o600); err != nil {
		t.Fatal(err)
	}
	pre, err := mgr.Restore(man.ID)
	if err != nil {
		t.Fatal(err)
	}
	if pre.Kind != backup.PreRestore {
		t.Fatalf("pre-restore snapshot kind=%s", pre.Kind)
	}
	got, _ := os.ReadFile(filepath.Join(root, "memory/profile.md"))
	if !strings.Contains(string(got), "owner") {
		t.Fatalf("restore failed: %q", got)
	}
	// The corrupted state is itself recoverable from pre-restore.
	if _, err := mgr.Verify(pre.ID); err != nil {
		t.Fatal(err)
	}
}

func TestTamperedSnapshotRefusedAndStateUntouched(t *testing.T) {
	mgr, root := setup(t)
	man, err := mgr.Snapshot(backup.Daily)
	if err != nil {
		t.Fatal(err)
	}
	// Tamper with a snapshot file: hash must catch it.
	victim := filepath.Join(mgr.BackupDir, man.ID, "files", "skills.json")
	if err := os.WriteFile(victim, []byte("evil"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Verify(man.ID); err == nil {
		t.Fatal("tampered snapshot verified")
	}
	before, _ := os.ReadFile(filepath.Join(root, "skills.json"))
	if _, err := mgr.Restore(man.ID); err == nil {
		t.Fatal("tampered restore accepted")
	}
	after, _ := os.ReadFile(filepath.Join(root, "skills.json"))
	if string(before) != string(after) {
		t.Fatal("failed restore modified current state")
	}
}

func TestManifestPathEscapeRefused(t *testing.T) {
	mgr, _ := setup(t)
	man, err := mgr.Snapshot(backup.Manual)
	if err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(mgr.BackupDir, man.ID, "manifest.json")
	raw, _ := os.ReadFile(manifestPath)
	raw = []byte(strings.Replace(string(raw), "skills.json",
		"../escape.toml", 1))
	if err := os.WriteFile(manifestPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Restore(man.ID); err == nil {
		t.Fatal("escaping manifest path accepted")
	}
	if _, err := mgr.Restore("../etc"); err == nil {
		t.Fatal("escaping snapshot id accepted")
	}
	if _, err := mgr.Snapshot(backup.Kind("bogus")); err == nil {
		t.Fatal("bogus kind accepted")
	}
}

func TestRetentionAndDue(t *testing.T) {
	mgr, _ := setup(t)
	mgr.Retention = backup.Retention{Daily: 2}
	for i := 0; i < 4; i++ {
		if _, err := mgr.Snapshot(backup.Daily); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond) // distinct IDs
	}
	list, err := mgr.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("retention kept %d, want 2", len(list))
	}
	now := time.Date(2026, 12, 27, 4, 0, 0, 0, time.UTC)
	if !backup.Due(backup.Daily, time.Time{}, now) {
		t.Error("never-backed-up must be due")
	}
	if backup.Due(backup.Daily, now.Add(-time.Hour), now) {
		t.Error("same-day daily not due")
	}
	if !backup.Due(backup.Daily, now.AddDate(0, 0, -1), now) {
		t.Error("yesterday daily due")
	}
	if backup.Due(backup.Weekly, now.AddDate(0, 0, -1), now) &&
		now.Weekday() != time.Monday {
		// Only due if ISO week rolled over.
		ly, lw := now.AddDate(0, 0, -1).ISOWeek()
		ny, nw := now.ISOWeek()
		if ly == ny && lw == nw {
			t.Error("same-week weekly not due")
		}
	}
	made, err := mgr.MaybeScheduled(now)
	if err != nil {
		t.Fatal(err)
	}
	// Daily already exists today (real clock may differ); just ensure
	// no error and kinds are scheduled kinds.
	for _, m := range made {
		if m.Kind != backup.Daily && m.Kind != backup.Weekly {
			t.Fatalf("unexpected kind %s", m.Kind)
		}
	}
}

func TestBackupDirInsideSourceRefused(t *testing.T) {
	root := t.TempDir()
	if _, err := backup.New(root, filepath.Join(root, "memory", "backups"), nil); err == nil {
		t.Fatal("backup dir inside memory source accepted")
	}
}

// Regression: compose passes relative sources when data_dir="./data"
// (the shipped default). Snapshot must not fail in filepath.Rel.
func TestRelativeRootAndSources(t *testing.T) {
	base := t.TempDir()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(base); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(cwd) })
	if err := os.MkdirAll(filepath.Join("data", "memory"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("data", "memory", "corrections.md"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("data", "state.db"), []byte("db"), 0o600); err != nil {
		t.Fatal(err)
	}
	sources := []backup.Source{
		{Rel: "state.db", Abs: filepath.Join("data", "state.db")},
		{Rel: "memory", Abs: filepath.Join("data", "memory")},
	}
	mgr, err := backup.New("data", filepath.Join("data", "backups"), sources)
	if err != nil {
		t.Fatal(err)
	}
	man, err := mgr.Snapshot(backup.Daily)
	if err != nil {
		t.Fatal(err)
	}
	if len(man.Files) != 2 {
		t.Fatalf("snapshot files=%d (%+v)", len(man.Files), man.Files)
	}
}

// R04-16: restore aligns captured trees — files created after the
// snapshot under a captured tree are deleted; trees the snapshot
// captured nothing from are left alone; OnRestore fires.
func TestRestoreAlignsCapturedTreesAndNotifies(t *testing.T) {
	mgr, root := setup(t)
	// capabilities + recipes are in the default source list.
	rels := map[string]bool{}
	for _, s := range backup.DefaultSources(root) {
		rels[s.Rel] = true
	}
	if !rels["capabilities"] || !rels["recipes.json"] {
		t.Fatalf("default sources missing capabilities/recipes: %v", rels)
	}
	write := func(rel, content string) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("capabilities/skill-a/SKILL.md", "a")
	write("recipes.json", `{"recipes":[]}`)
	man, err := mgr.Snapshot(backup.Manual)
	if err != nil {
		t.Fatal(err)
	}
	// Post-snapshot additions inside captured trees + a tree the
	// snapshot never captured (use a
	// fresh uncaptured dir via templates which setup lacks).
	write("capabilities/skill-b/SKILL.md", "b")
	write("memory/new-note.md", "new")
	write("templates/later.json", "{}")
	var restoredID string
	mgr.OnRestore = func(m backup.Manifest) { restoredID = m.ID }
	if _, err := mgr.Restore(man.ID); err != nil {
		t.Fatal(err)
	}
	if restoredID != man.ID {
		t.Fatalf("OnRestore not called with %s (got %q)", man.ID, restoredID)
	}
	for _, rel := range []string{"capabilities/skill-b/SKILL.md", "memory/new-note.md"} {
		if _, err := os.Stat(filepath.Join(root, rel)); !os.IsNotExist(err) {
			t.Errorf("post-snapshot file %s survived restore alignment", rel)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "capabilities/skill-a/SKILL.md")); err != nil {
		t.Errorf("captured file lost: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "templates/later.json")); err != nil {
		t.Errorf("uncaptured tree was wiped: %v", err)
	}
}

// R04-16: the pre-restore snapshot's retention prune must not
// delete the snapshot being restored, even when it is the oldest
// of its kind and over the retention limit.
func TestRestoreTargetExemptFromPrune(t *testing.T) {
	mgr, root := setup(t)
	target, err := mgr.Snapshot(backup.PreRestore)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	if _, err := mgr.Snapshot(backup.PreRestore); err != nil {
		t.Fatal(err)
	}
	// Now tighten retention so the next prune would delete target.
	mgr.Retention = backup.Retention{PreRestore: 1}
	if err := os.WriteFile(filepath.Join(root, "skills.json"),
		[]byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Restore(target.ID); err != nil {
		t.Fatalf("restore of prune-exempt target failed: %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(root, "skills.json"))
	if !strings.Contains(string(got), `"a"`) {
		t.Fatalf("skills not restored: %q", got)
	}
	if _, err := mgr.Verify(target.ID); err != nil {
		t.Fatalf("restore target was pruned: %v", err)
	}
}

// R04-16 checkpoint: a live SQLite DB (WAL, connection held open)
// is snapshotted via VACUUM INTO — manifest has the DB but no
// -wal sidecar, the copy is readable with committed rows, and a
// stale sidecar present at restore time is removed.
func TestSnapshotSQLiteConsistentCopy(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "state.db")
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE t (v TEXT); INSERT INTO t VALUES ('committed')`); err != nil {
		t.Fatal(err)
	}
	sources := []backup.Source{
		{Rel: "state.db", Abs: dbPath},
		{Rel: "state.db-wal", Abs: dbPath + "-wal"},
	}
	mgr, err := backup.New(root, filepath.Join(t.TempDir(), "backups"), sources)
	if err != nil {
		t.Fatal(err)
	}
	man, err := mgr.Snapshot(backup.Manual)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range man.Files {
		if strings.HasSuffix(e.Path, "-wal") {
			t.Fatalf("wal sidecar in manifest: %+v", man.Files)
		}
	}
	// The snapshot copy itself is a readable DB with the row.
	copyDB, err := sql.Open("sqlite", "file:"+filepath.Join(mgr.BackupDir, man.ID, "files", "state.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	var v string
	if err := copyDB.QueryRow(`SELECT v FROM t`).Scan(&v); err != nil || v != "committed" {
		t.Fatalf("snapshot DB row=%q err=%v", v, err)
	}
	copyDB.Close()
	// Stale sidecar at restore time must not survive.
	if err := os.WriteFile(dbPath+"-wal", []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Close the live DB first: restore replaces the file (the
	// daemon must restart/reload after restore, see OnRestore).
	db.Close()
	if _, err := mgr.Restore(man.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dbPath + "-wal"); !os.IsNotExist(err) {
		t.Fatal("stale -wal survived restore")
	}
	restored, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if err := restored.QueryRow(`SELECT v FROM t`).Scan(&v); err != nil || v != "committed" {
		t.Fatalf("restored DB row=%q err=%v", v, err)
	}
}

// M12 step 7 backup口径: DefaultSources is the production set —
// state.db single DB source, no approvals.json, no secrets.
func TestDefaultSourcesProductionSet(t *testing.T) {
	rels := map[string]bool{}
	for _, src := range backup.DefaultSources("root") {
		rels[src.Rel] = true
	}
	for _, want := range []string{"state.db", "memory", "knowledge", "skills.json",
		"mcp.json", "cron.json", "custom-nodes.json", "templates", "capabilities", "recipes.json"} {
		if !rels[want] {
			t.Errorf("DefaultSources missing %s", want)
		}
	}
	for _, banned := range []string{"approvals.json", "auth.json", "auth-2fa.json",
		"model-settings.json", "config.toml", "agent.db", "state.db-wal"} {
		if rels[banned] {
			t.Errorf("DefaultSources must not include %s", banned)
		}
	}
	// A snapshot of the setup tree contains none of the banned
	// files even though they exist on disk.
	mgr, _ := setup(t)
	man, err := mgr.Snapshot(backup.Manual)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range man.Files {
		switch e.Path {
		case "approvals.json", "auth.json", "config.toml":
			t.Errorf("snapshot contains %s", e.Path)
		}
	}
}

// Manifest versioning: new snapshots are stamped; restoring a
// snapshot from a newer schema is refused before any write;
// a pre-versioning manifest (0) still restores.
func TestManifestVersionsAndRestoreGate(t *testing.T) {
	mgr, root := setup(t)
	mgr.AppVersion = "v0.40"
	mgr.SchemaVersion = 5
	man, err := mgr.Snapshot(backup.Manual)
	if err != nil {
		t.Fatal(err)
	}
	if man.FormatVersion != backup.ManifestFormatVersion ||
		man.SchemaVersion != 5 || man.AppVersion != "v0.40" {
		t.Fatalf("manifest not stamped: %+v", man)
	}
	// Simulate a snapshot written by a newer build.
	manifestPath := filepath.Join(mgr.BackupDir, man.ID, "manifest.json")
	raw, _ := os.ReadFile(manifestPath)
	raw = []byte(strings.Replace(string(raw), `"schema_version": 5`,
		`"schema_version": 99`, 1))
	if err := os.WriteFile(manifestPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(root, "skills.json"))
	if _, err := mgr.Restore(man.ID); err == nil ||
		!strings.Contains(err.Error(), "schema version 99") {
		t.Fatalf("newer-schema restore err = %v", err)
	}
	after, _ := os.ReadFile(filepath.Join(root, "skills.json"))
	if string(before) != string(after) {
		t.Fatal("refused restore modified state")
	}
	// Pre-versioning manifest (fields absent = 0) restores.
	raw = []byte(strings.Replace(string(raw), `"schema_version": 99`,
		`"schema_version": 0`, 1))
	if err := os.WriteFile(manifestPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Restore(man.ID); err != nil {
		t.Fatalf("legacy manifest restore: %v", err)
	}
}
