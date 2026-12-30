package capabilities

import (
	"testing"

	"lever/internal/tools/mcp"
	"lever/internal/tools/skill"
)

type manageToggles struct{ skillOn, mcpOn map[string]bool }

func (f *manageToggles) SkillEnabled(id string) bool        { return f.skillOn[id] }
func (f *manageToggles) SetSkillEnabled(id string, on bool) { f.skillOn[id] = on }
func (f *manageToggles) SkillContent(string) (string, bool) { return "", false }
func (f *manageToggles) SetSkillContent(string, string)     {}
func (f *manageToggles) MCPEnabled(n string) bool           { return f.mcpOn[n] }
func (f *manageToggles) SetMCPEnabled(n string, on bool)    { f.mcpOn[n] = on }

func TestManageDecisionFlow(t *testing.T) {
	toggles := &manageToggles{skillOn: map[string]bool{}, mcpOn: map[string]bool{}}
	snapshots := 0
	svc := &Service{
		Skills: skill.NewManager(nil), MCP: mcp.NewManager(nil),
		Toggles:  toggles,
		Snapshot: func() { snapshots++ },
	}
	// Register pending; snapshot runs after the registry write.
	out, merr0 := svc.RegisterSkill(Manifest{
		ID: "demo", Name: "demo", Version: "1.0.0",
		Capabilities: []string{"demo"}, Permissions: []string{"read_only"},
	}, "正文")
	if merr0 != nil || out["status"] == "" || snapshots != 1 {
		t.Fatalf("register: %v %v snapshots=%d", out, merr0, snapshots)
	}
	// Enable before approve: fail-closed 403, no snapshot.
	on := true
	if _, _, merr := svc.Decide("toggle", "demo", "", &on); merr == nil ||
		merr.Status != 403 || merr.Code != "not_approved" || snapshots != 1 {
		t.Fatalf("toggle unapproved: %+v snapshots=%d", merr, snapshots)
	}
	// Toggle without enabled: 400.
	if _, _, merr := svc.Decide("toggle", "demo", "", nil); merr == nil ||
		merr.Code != "bad_request" {
		t.Fatalf("toggle nil enabled: %+v", merr)
	}
	// Unknown id: 404.
	if _, _, merr := svc.Decide("approve", "nope", "", nil); merr == nil ||
		merr.Status != 404 {
		t.Fatalf("unknown: %+v", merr)
	}
	// Approve (snapshot) then enable works and records the toggle.
	kind, _, merr := svc.Decide("approve", "demo", "", nil)
	if merr != nil || kind != "skill" || snapshots != 2 {
		t.Fatalf("approve: %s %+v snapshots=%d", kind, merr, snapshots)
	}
	if _, _, merr := svc.Decide("toggle", "demo", "", &on); merr != nil ||
		!toggles.SkillEnabled("demo") {
		t.Fatalf("toggle approved: %+v", merr)
	}
	// List shows it enabled + node capabilities.
	list := svc.List()
	skills, _ := list["skills"].([]any)
	if len(skills) != 1 || list["node_capabilities"] == nil {
		t.Fatalf("list: %v", list)
	}
	// MCP install without command: needs_command, after snapshot.
	if _, err := svc.Install(InstallRequest{Name: "x", Kind: "mcp"}); err == nil {
		t.Fatal("mcp install without command must fail")
	} else if merr, ok := err.(*ManageError); !ok || merr.Code != "needs_command" {
		t.Fatalf("mcp install: %v", err)
	}
	// Register validation errors keep their codes.
	if _, merr := svc.RegisterSkill(Manifest{}, ""); merr == nil || merr.Code != "bad_request" {
		t.Fatalf("register skill no id: %+v", merr)
	}
	if _, merr := svc.RegisterMCP(ServerConfig{Name: "x"}); merr == nil || merr.Code != "bad_request" {
		t.Fatalf("register mcp no command: %+v", merr)
	}
}
