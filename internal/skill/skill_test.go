package skill

import "testing"

func manifest() Manifest {
	return Manifest{
		ID: "video-understanding", Name: "Video Understanding", Version: "2.0.0",
		Capabilities: []string{"video_analyze"}, Permissions: []string{"file_read"},
	}
}

func TestSkillApprovalLockingAndReReview(t *testing.T) {
	m := NewManager(nil)
	content := []byte("skill body v1")
	sk, err := m.Register(manifest(), content)
	if err != nil {
		t.Fatal(err)
	}
	if sk.Loadable() {
		t.Fatal("pending skill must not be loadable")
	}
	if _, err := m.CheckLoadable(sk.Manifest.ID, content); err == nil {
		t.Fatal("unapproved skill loaded")
	}
	if _, err := m.Approve(sk.Manifest.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.CheckLoadable(sk.Manifest.ID, content); err != nil {
		t.Fatalf("approved skill refused: %v", err)
	}
	// Tampered content at load time forces re-review.
	if _, err := m.CheckLoadable(sk.Manifest.ID, []byte("tampered")); err == nil {
		t.Fatal("tampered content loaded")
	}
	sk, _, _ = m.store.Get(sk.Manifest.ID)
	if sk.Status != StatusNeedsReview {
		t.Fatalf("status=%s want needs_review", sk.Status)
	}
	// Re-approve the new hash, then Update with different content.
	if _, err := m.Approve(sk.Manifest.ID); err != nil {
		t.Fatal(err)
	}
	updated := manifest()
	updated.Version = "2.1.0"
	sk, err = m.Update(updated, []byte("skill body v2"))
	if err != nil {
		t.Fatal(err)
	}
	if sk.Status != StatusNeedsReview || sk.Loadable() {
		t.Fatalf("update did not trigger re-review: %+v", sk)
	}
	// Capabilities only list loadable skills.
	caps, _ := m.Capabilities()
	if len(caps) != 0 {
		t.Fatalf("unapproved skill in capabilities: %v", caps)
	}
	if _, err := m.Approve(sk.Manifest.ID); err != nil {
		t.Fatal(err)
	}
	caps, _ = m.Capabilities()
	if len(caps) != 1 || caps[0]["risk"] != "L0" {
		t.Fatalf("capabilities=%v", caps)
	}
	// Uninstall removes it.
	if err := m.Uninstall(sk.Manifest.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.CheckLoadable(sk.Manifest.ID, content); err == nil {
		t.Fatal("uninstalled skill loaded")
	}
}

func TestSkillValidation(t *testing.T) {
	m := NewManager(nil)
	bad := []Manifest{
		{ID: "Bad ID", Name: "x", Version: "1", Capabilities: []string{"a"}},
		{ID: "ok", Name: "", Version: "1", Capabilities: []string{"a"}},
		{ID: "ok", Name: "x", Version: "1"},
		{ID: "ok", Name: "x", Version: "1", Capabilities: []string{"a"}, Permissions: []string{"root"}},
		{ID: "ok", Name: "x", Version: "1", Capabilities: []string{"a"}, Dependencies: []string{"ok"}},
	}
	for i, mf := range bad {
		if _, err := m.Register(mf, []byte("x")); err == nil {
			t.Errorf("case %d accepted: %+v", i, mf)
		}
	}
	if _, err := m.Register(manifest(), []byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Register(manifest(), []byte("x")); err == nil {
		t.Fatal("duplicate register accepted")
	}
	// Risk levels.
	sk := &Skill{Manifest: Manifest{Permissions: []string{"external"}}}
	if sk.RiskLevel() != "L3" {
		t.Fatalf("risk=%s", sk.RiskLevel())
	}
	sk.Manifest.Permissions = []string{"destructive"}
	if sk.RiskLevel() != "L4" {
		t.Fatalf("risk=%s", sk.RiskLevel())
	}
}
