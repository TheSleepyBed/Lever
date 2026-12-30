package dsh

import (
	"os"
	"path/filepath"
	"testing"

	"lever/internal/agent/runtime"
)

func TestSyncCapabilitiesConversion(t *testing.T) {
	dir := t.TempDir()
	skillsDir := filepath.Join(dir, "skills")
	// stale managed dir should be pruned, unmanaged kept
	_ = os.MkdirAll(filepath.Join(skillsDir, "old"), 0o700)
	_ = os.WriteFile(filepath.Join(skillsDir, "old", leverMarker), []byte("{}"), 0o600)
	_ = os.MkdirAll(filepath.Join(skillsDir, "user-own"), 0o700)

	var gotMounts []runtime.CapabilityMount
	a := &Adapter{Hooks: Hooks{
		SyncMounts: func(m []runtime.CapabilityMount) error { gotMounts = m; return nil },
		SkillsDir:  func() string { return skillsDir },
		Import: func() runtime.ProfileImport {
			return runtime.ProfileImport{Found: true, BaseURL: "http://x/v1", Model: "m", APIKeyEnv: "K"}
		},
		State: func() (string, bool) { return "running", true },
	}}
	err := a.SyncCapabilities(
		[]runtime.CapabilityMount{{Name: "srv", Command: "cmd", Args: []string{"-x"}}},
		[]runtime.SkillRef{{ID: "sk1", Name: "S", Hash: "sha256:a",
			Materialize: func(d string) error {
				if err := os.MkdirAll(d, 0o700); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(d, "SKILL.md"), []byte("hi"), 0o600)
			}}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotMounts) != 1 || gotMounts[0].Name != "srv" {
		t.Fatalf("mounts %+v", gotMounts)
	}
	if _, err := os.Stat(filepath.Join(skillsDir, "sk1", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(skillsDir, "index.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(skillsDir, "old")); !os.IsNotExist(err) {
		t.Fatal("stale managed not pruned")
	}
	if _, err := os.Stat(filepath.Join(skillsDir, "user-own")); err != nil {
		t.Fatal("unmanaged pruned")
	}

	imp, err := a.ImportProfile()
	if err != nil || !imp.Found || imp.Model != "m" {
		t.Fatalf("import %+v %v", imp, err)
	}
	st := a.Status()
	if !st.Running || st.State != "running" || !st.Found {
		t.Fatalf("status %+v", st)
	}
}

func TestSyncCapabilitiesNoHooks(t *testing.T) {
	a := &Adapter{}
	if err := a.SyncCapabilities(nil, nil); err != nil {
		t.Fatal(err)
	}
	if imp, _ := a.ImportProfile(); imp.Found {
		t.Fatal("unexpected import")
	}
	if a.Status().Running {
		t.Fatal("unexpected running")
	}
}
