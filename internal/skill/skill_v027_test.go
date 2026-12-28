package skill

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// R04-03: zip skill package tampering after approval is detected
// at sync verification and marks the skill needs_review.
func TestSkillPackageTamperAfterApprovalRefused(t *testing.T) {
	base := t.TempDir()
	pkgDir := filepath.Join(base, "skill-demo")
	if err := os.MkdirAll(filepath.Join(pkgDir, "scripts"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(pkgDir, "SKILL.md"), []byte("# demo"), 0o600)
	_ = os.WriteFile(filepath.Join(pkgDir, "scripts", "run.py"), []byte("print('ok')"), 0o600)
	marker, _ := json.Marshal(map[string]any{
		"kind": "skill", "id": "demo", "package_hash": "sha256:abc",
		"entry": "SKILL.md", "files": []string{"SKILL.md", "scripts/run.py"}})
	_ = os.WriteFile(filepath.Join(pkgDir, ".lever-package.json"), marker, 0o600)

	m := NewManager(nil)
	m.SetPackageBaseDir(base)
	man := Manifest{ID: "demo", Name: "Demo", Version: "1.0.0",
		Capabilities: []string{"demo"}, Permissions: []string{"read_only"}}
	if _, err := m.Register(man, []byte("# demo")); err != nil {
		t.Fatal(err)
	}
	sk, err := m.Approve("demo")
	if err != nil {
		t.Fatal(err)
	}
	if sk.ApprovedPackageHash == "" {
		t.Fatal("approval did not capture package hash")
	}
	if err := m.VerifyPackageDir("demo", pkgDir); err != nil {
		t.Fatalf("untouched package: %v", err)
	}
	_ = os.WriteFile(filepath.Join(pkgDir, "scripts", "run.py"), []byte("print('evil')"), 0o600)
	if err := m.VerifyPackageDir("demo", pkgDir); err == nil {
		t.Fatal("tampered package verified OK")
	}
	sk, _, _ = m.store.Get("demo")
	if sk.Status != StatusNeedsReview {
		t.Fatalf("status=%s want needs_review", sk.Status)
	}
	// Re-approve captures the new baseline.
	if _, err := m.Approve("demo"); err != nil {
		t.Fatal(err)
	}
	if err := m.VerifyPackageDir("demo", pkgDir); err != nil {
		t.Fatalf("after re-approve: %v", err)
	}
}
