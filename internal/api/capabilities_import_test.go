package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"lever/internal/approval"
	"lever/internal/config"
	"lever/internal/mcp"
	"lever/internal/obs"
	"lever/internal/skill"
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

func TestParseCapabilityImport(t *testing.T) {
	sk, err := parseCapabilityImport(capabilityImportRequest{Kind: "skill",
		Content: "---\nname: code-explore\ndescription: 定位调用点\nversion: 2.0.0\npermissions: read_only, file_read\n---\n# 正文\n只读探索。"})
	if err != nil {
		t.Fatal(err)
	}
	if sk.Manifest.ID != "code-explore" || sk.Manifest.Version != "2.0.0" ||
		len(sk.Manifest.Permissions) != 2 || !strings.HasPrefix(sk.hash(), "sha256:") {
		t.Fatalf("skill parse: %+v hash=%s", sk.Manifest, sk.hash())
	}
	// mcpServers: env values dropped, names allowlisted.
	m, err := parseCapabilityImport(capabilityImportRequest{Kind: "mcp",
		Content: `{"mcpServers":{"search":{"command":"npx","args":["-y","pkg"],"env":{"API_KEY":"secret-value"}}}}`})
	if err != nil {
		t.Fatal(err)
	}
	if m.Config.Name != "search" || len(m.Config.EnvAllowlist) != 1 ||
		m.Config.EnvAllowlist[0] != "API_KEY" {
		t.Fatalf("mcp parse: %+v", m.Config)
	}
	raw, _ := json.Marshal(m.previewDTO())
	if strings.Contains(string(raw), "secret-value") {
		t.Fatal("preview leaks env value")
	}
	if _, err := parseCapabilityImport(capabilityImportRequest{
		Kind: "skill", Content: "  "}); err == nil {
		t.Fatal("empty content must fail")
	}
}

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
	srv := New(cfg, nil, nil, nil, stubLogger{}, obs.NewMetrics(), obs.NewBus(), dataDir)
	srv.WithDeps(&Deps{
		Skills: skill.NewManager(nil), MCP: mcp.NewManager(nil),
		Toggles: toggles, Approvals: engine,
		SyncCapabilities: func() map[string]any {
			toggles.syncCalls++
			return map[string]any{"ok": true, "note": "synced",
				"mcp": []string{}, "skills": []string{"code-explore"}}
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
