package backup_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"private-agent/internal/backup"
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
	write("config.toml", "[ui]\nmode=\"local\"\n")
	write("memory/profile.md", "# profile\n\n- owner\n")
	write("workflows/nightly.json", `{"nodes":[]}`)
	write("skills.json", `["a"]`)
	write("mcp.json", `["b"]`)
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
	victim := filepath.Join(mgr.BackupDir, man.ID, "files", "config.toml")
	if err := os.WriteFile(victim, []byte("evil"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Verify(man.ID); err == nil {
		t.Fatal("tampered snapshot verified")
	}
	before, _ := os.ReadFile(filepath.Join(root, "config.toml"))
	if _, err := mgr.Restore(man.ID); err == nil {
		t.Fatal("tampered restore accepted")
	}
	after, _ := os.ReadFile(filepath.Join(root, "config.toml"))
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
	raw = []byte(strings.Replace(string(raw), "config.toml",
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
