package api

import (
	"net/http"
	"strings"
	"testing"
	"time"

	appapprovals "lever/internal/app/approvals"
	"lever/internal/app/capabilities"
	"lever/internal/infrastructure/config"
	"lever/internal/observability/obs"
	"lever/internal/policy/approval"
	"lever/internal/tools/mcp"
	"lever/internal/tools/skill"
)

type fakeToggles struct {
	skillOn   map[string]bool
	mcpOn     map[string]bool
	content   map[string]string
	syncCalls int
}

func newFakeToggles() *fakeToggles {
	return &fakeToggles{skillOn: map[string]bool{}, mcpOn: map[string]bool{},
		content: map[string]string{}}
}
func (f *fakeToggles) SkillEnabled(id string) bool        { return f.skillOn[id] }
func (f *fakeToggles) SetSkillEnabled(id string, on bool) { f.skillOn[id] = on }
func (f *fakeToggles) SkillContent(id string) (string, bool) {
	c, ok := f.content[id]
	return c, ok
}
func (f *fakeToggles) SetSkillContent(id, c string)    { f.content[id] = c }
func (f *fakeToggles) MCPEnabled(n string) bool        { return f.mcpOn[n] }
func (f *fakeToggles) SetMCPEnabled(n string, on bool) { f.mcpOn[n] = on }

// Full enterprise flow: preview -> import (pending, switch off)
// -> enable before approve 403 -> approve -> manual enable ->
// dsh sync sees it; approval card carries files/commands/hash/
// expiry, reject needs a reason, history records it.
func TestCapabilityImportFlowAndApprovalCard(t *testing.T) {
	dataDir := t.TempDir()
	cfg := &config.Config{}
	cfg.UI.Mode = "local"
	cfg.UI.Listen = "127.0.0.1:8787"
	toggles := newFakeToggles()
	engine := approval.NewEngine(nil)
	srv := New(Options{CFOrigin: cfg.UI.CFOrigin, WorkspaceDir: cfg.WorkspaceDir, HasWorkspace: true, Log: stubLogger{}, Metrics: obs.NewMetrics(), Bus: obs.NewBus(), DataDir: dataDir})
	srv.WithServices(&Services{
		Approvals: &appapprovals.Service{Engine: engine},
		Capabilities: &capabilities.Service{
			DataDir: dataDir,
			Skills:  skill.NewManager(nil), MCP: mcp.NewManager(nil),
			Toggles: toggles,
			SyncHook: func() map[string]any {
				toggles.syncCalls++
				return map[string]any{"ok": true, "note": "synced",
					"mcp": []string{}, "skills": []string{"code-explore"}}
			},
		},
	})
	h := srv.Handler()
	cookie := setupAndLogin(t, h, dataDir)

	body := `{"kind":"skill","content":"---\nname: code-explore\ndescription: 定位\npermissions: read_only\n---\n正文"}`
	rec := doReq(t, h, "POST", "/api/capabilities/preview", body, cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "sha256:") {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, "POST", "/api/capabilities/import", body, cookie)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), "pending") {
		t.Fatalf("import: %d %s", rec.Code, rec.Body.String())
	}
	if toggles.SkillEnabled("code-explore") {
		t.Fatal("imported skill must start with manual switch off")
	}
	rec = doReq(t, h, "POST", "/api/capabilities/code-explore/toggle",
		`{"enabled":true,"kind":"skill"}`, cookie)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("enable before approve: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, "POST", "/api/capabilities/code-explore/approve",
		`{"kind":"skill"}`, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, "POST", "/api/capabilities/code-explore/toggle",
		`{"enabled":true,"kind":"skill"}`, cookie)
	if rec.Code != http.StatusOK || !toggles.SkillEnabled("code-explore") {
		t.Fatalf("manual enable: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, "GET", "/api/capabilities", "", cookie)
	if !strings.Contains(rec.Body.String(), `"dsh_synced":true`) ||
		!strings.Contains(rec.Body.String(), `"manual_enabled":true`) {
		t.Fatalf("capabilities DTO missing sync/manual state: %s", rec.Body.String())
	}

	// Approval card completeness + reject reason + history.
	req, err := engine.Create(approval.Request{
		WorkflowID: "wf1", NodeID: "n1", Title: "写文件", Risk: "L3",
		Scope: "写 internal/auth/", Files: []string{"internal/auth/token.go"},
		Commands: []string{"go test ./..."}, Hash: "sha256:abc",
		ExpiresAt: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	rec = doReq(t, h, "GET", "/api/approvals", "", cookie)
	for _, want := range []string{"internal/auth/token.go", "go test ./...",
		"sha256:abc", "expires_at", "history"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("approval card missing %q: %s", want, rec.Body.String())
		}
	}
	rec = doReq(t, h, "POST", "/api/approvals/"+req.ID+"/reject", `{}`, cookie)
	if rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "reason_required") {
		t.Fatalf("reject without reason: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, "POST", "/api/approvals/"+req.ID+"/reject",
		`{"reason":"范围太大"}`, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("reject with reason: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, "GET", "/api/approvals", "", cookie)
	if !strings.Contains(rec.Body.String(), "范围太大") ||
		!strings.Contains(rec.Body.String(), `"status":"rejected"`) {
		t.Fatalf("history missing rejection reason: %s", rec.Body.String())
	}
}
