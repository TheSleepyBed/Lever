package compose

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"lever/internal/mcp"
	"lever/internal/skill"
)

// R04-03 at the sync layer: a tampered zip skill/MCP package is
// excluded from the synced set and marked needs_review, even
// though the registry still says approved+enabled. (core is nil
// here, so sync stops after verification — exactly the gate
// being tested.)
func TestSyncExcludesTamperedPackages(t *testing.T) {
	dataDir := t.TempDir()
	skillStore := openSkillStore(dataDir)
	mcpStore := openMCPStore(dataDir)
	a := &App{
		dataDir: dataDir,
		skills:  skill.NewManager(skillStore),
		mcp:     mcp.NewManager(mcpStore),
		toggles: toggles{skills: skillStore, mcps: mcpStore},
	}
	a.skills.SetPackageBaseDir(filepath.Join(dataDir, "capabilities"))

	// Zip skill with a bundled script.
	pkgDir := filepath.Join(dataDir, "capabilities", "skill-demo")
	if err := os.MkdirAll(pkgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(pkgDir, "SKILL.md"), []byte("# demo"), 0o600)
	_ = os.WriteFile(filepath.Join(pkgDir, "run.py"), []byte("print('ok')"), 0o600)
	marker, _ := json.Marshal(map[string]any{
		"kind": "skill", "id": "demo", "package_hash": "sha256:abc",
		"entry": "SKILL.md", "files": []string{"SKILL.md", "run.py"}})
	_ = os.WriteFile(filepath.Join(pkgDir, ".lever-package.json"), marker, 0o600)
	man := skill.Manifest{ID: "demo", Name: "Demo", Version: "1.0.0",
		Capabilities: []string{"demo"}, Permissions: []string{"read_only"}}
	if _, err := a.skills.Register(man, []byte("# demo")); err != nil {
		t.Fatal(err)
	}
	if _, err := a.skills.Approve("demo"); err != nil {
		t.Fatal(err)
	}
	a.toggles.SetSkillContent("demo", "# demo")
	a.toggles.SetSkillEnabled("demo", true)

	// Zip MCP server.
	mcpDir := filepath.Join(dataDir, "capabilities", "mcp-pkg")
	if err := os.MkdirAll(mcpDir, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(mcpDir, "server.js"), []byte("// ok"), 0o600)
	_ = os.WriteFile(filepath.Join(mcpDir, "mcp.json"), []byte(`{}`), 0o600)
	marker, _ = json.Marshal(map[string]any{
		"kind": "mcp", "id": "pkg", "package_hash": "sha256:def",
		"entry": "mcp.json", "files": []string{"mcp.json", "server.js"}})
	_ = os.WriteFile(filepath.Join(mcpDir, ".lever-package.json"), marker, 0o600)
	if _, err := a.mcp.Register(mcp.ServerConfig{
		Name: "pkg", Command: "node", Args: []string{"server.js"},
		Cwd: mcpDir, PackageHash: "sha256:def",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.mcp.Approve("pkg"); err != nil {
		t.Fatal(err)
	}
	a.toggles.SetMCPEnabled("pkg", true)

	// Untouched: both pass verification (sync then stops at
	// core==nil, but they are in the synced set).
	out := a.syncCapabilitiesToDSH()
	if got := out["skills"].([]string); len(got) != 1 || got[0] != "demo" {
		t.Fatalf("untouched skill not in sync set: %v note=%v", got, out["note"])
	}
	if got := out["mcp"].([]string); len(got) != 1 || got[0] != "pkg" {
		t.Fatalf("untouched mcp not in sync set: %v note=%v", got, out["note"])
	}

	// Tamper both packages after approval.
	_ = os.WriteFile(filepath.Join(pkgDir, "run.py"), []byte("print('evil')"), 0o600)
	_ = os.WriteFile(filepath.Join(mcpDir, "server.js"), []byte("// evil"), 0o600)
	out = a.syncCapabilitiesToDSH()
	if got := out["skills"].([]string); len(got) != 0 {
		t.Fatalf("tampered skill synced: %v", got)
	}
	if got := out["mcp"].([]string); len(got) != 0 {
		t.Fatalf("tampered mcp synced: %v", got)
	}
	if note, _ := out["note"].(string); !strings.Contains(note, "needs_review") {
		t.Fatalf("note should surface verification failure: %q", note)
	}
	skills, _ := a.skills.List()
	if len(skills) != 1 || skills[0].Status != skill.StatusNeedsReview {
		t.Fatalf("skill status=%v want needs_review", skills)
	}
	servers, _ := a.mcp.List()
	if len(servers) != 1 || servers[0].Status != mcp.StatusNeedsReview {
		t.Fatalf("mcp status=%v want needs_review", servers)
	}
}
