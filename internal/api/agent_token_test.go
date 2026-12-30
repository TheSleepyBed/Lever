package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	appapprovals "lever/internal/app/approvals"
	"lever/internal/infrastructure/config"
	"lever/internal/observability/obs"
	"lever/internal/policy/approval"
	"lever/internal/policy/policy"
)

func doAgentReq(t *testing.T, h http.Handler, method, path, body, token string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	r.Host = "127.0.0.1:8787"
	r.RemoteAddr = "127.0.0.1:54321"
	r.Header.Set(agentTokenHeader, token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func ownerAgentToken(t *testing.T, h http.Handler, cookie *http.Cookie) string {
	t.Helper()
	rec := doReq(t, h, "GET", "/api/settings/agent-token", "", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("get agent token: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Token == "" {
		t.Fatalf("token response: %v %s", err, rec.Body.String())
	}
	return out.Token
}

// P0-1: agent token reaches canvas operations only; owner-only
// endpoints (approval decide, permissions, capabilities, settings,
// backup, token itself) are 403; rotation invalidates the old one.
func TestAgentTokenScope(t *testing.T) {
	h, dataDir := newTestServer(t)
	cookie := setupAndLogin(t, h, dataDir)
	token := ownerAgentToken(t, h, cookie)
	if fi, err := os.Stat(filepath.Join(dataDir, agentTokenFileName)); err != nil {
		t.Fatal(err)
	} else if fi.Mode().Perm() != 0o600 {
		t.Errorf("agent-token perm = %o, want 600", fi.Mode().Perm())
	}
	// Allowed: canvas read/write.
	if rec := doAgentReq(t, h, "GET", "/api/canvas", "", token); rec.Code != http.StatusOK {
		t.Errorf("agent GET canvas: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doAgentReq(t, h, "GET", "/api/approvals", "", token); rec.Code != http.StatusOK {
		t.Errorf("agent GET approvals (read-only): %d", rec.Code)
	}
	// Denied: owner-only surface.
	for _, tc := range []struct{ method, path, body string }{
		{"POST", "/api/approvals/ap_x_y/approve", `{}`},
		{"POST", "/api/approve", `{"workflow_id":"x","node_id":"y","ok":true}`},
		{"PUT", "/api/settings/permissions", `{"mode":"full"}`},
		{"GET", "/api/settings/permissions", ""},
		{"GET", "/api/settings/agent-token", ""},
		{"POST", "/api/settings/agent-token/rotate", `{}`},
		{"PUT", "/api/settings/model", `{"base_url":"http://evil/v1"}`},
		{"POST", "/api/capabilities/skill1/approve", `{}`},
		{"POST", "/api/capabilities/skill1/toggle", `{"enabled":true}`},
		{"POST", "/api/capabilities/import", `{}`},
		{"POST", "/api/backup/x/restore", `{"confirm":true}`},
		{"POST", "/api/dsh/path", `{"path":"/tmp/evil"}`},
		{"POST", "/api/browser/action", `{"tool":"click","approved":true}`},
		{"POST", "/api/chat", `{"message":"hi"}`},
		{"POST", "/api/tasks", `{"objective":"x"}`},
		{"DELETE", "/api/custom-nodes/x", ""},
	} {
		if rec := doAgentReq(t, h, tc.method, tc.path, tc.body, token); rec.Code != http.StatusForbidden {
			t.Errorf("agent %s %s: got %d, want 403 (%s)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
	// Bearer form works too; wrong token is 401.
	r := httptest.NewRequest("GET", "/api/canvas", nil)
	r.Host = "127.0.0.1:8787"
	r.RemoteAddr = "127.0.0.1:54321"
	r.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Errorf("bearer agent token: %d", rec.Code)
	}
	if rec := doAgentReq(t, h, "GET", "/api/canvas", "", "lever_agent_wrong"); rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong agent token: got %d, want 401", rec.Code)
	}
	// Rotate: old token dies, new token works.
	rec = doReq(t, h, "POST", "/api/settings/agent-token/rotate", `{}`, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("rotate: %d %s", rec.Code, rec.Body.String())
	}
	var rotated struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &rotated)
	if rotated.Token == "" || rotated.Token == token {
		t.Fatalf("rotated token invalid: %q", rotated.Token)
	}
	if rec := doAgentReq(t, h, "GET", "/api/canvas", "", token); rec.Code != http.StatusUnauthorized {
		t.Errorf("old token after rotate: got %d, want 401", rec.Code)
	}
	if rec := doAgentReq(t, h, "GET", "/api/canvas", "", rotated.Token); rec.Code != http.StatusOK {
		t.Errorf("new token after rotate: got %d", rec.Code)
	}
}

// Canvas PUT optimistic concurrency: stale rev -> 409 {error,rev};
// matching rev and no-rev PUTs succeed and return the new rev.
func TestCanvasPutRevConflict(t *testing.T) {
	h, dataDir := newTestServer(t)
	cookie := setupAndLogin(t, h, dataDir)
	rec := doReq(t, h, "GET", "/api/canvas", "", cookie)
	var view struct {
		Rev int64 `json:"rev"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &view)
	// Stale rev.
	rec = doReq(t, h, "PUT", "/api/canvas",
		`{"name":"x","nodes":[],"edges":[],"rev":999}`, cookie)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale rev PUT: got %d %s", rec.Code, rec.Body.String())
	}
	var conflict struct {
		Rev   int64 `json:"rev"`
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &conflict)
	if conflict.Rev != view.Rev || conflict.Error.Code == "" {
		t.Errorf("409 body must carry current rev + error: %s", rec.Body.String())
	}
	// Matching rev succeeds, rev advances.
	body := `{"name":"x","nodes":[],"edges":[],"rev":` + strings.TrimSpace(strings.Repeat("", 0)) + jsonNumber(view.Rev) + `}`
	rec = doReq(t, h, "PUT", "/api/canvas", body, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("matching rev PUT: %d %s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &view)
	// No rev: legacy compatible.
	rec = doReq(t, h, "PUT", "/api/canvas", `{"name":"y","nodes":[],"edges":[]}`, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("no-rev PUT: %d %s", rec.Code, rec.Body.String())
	}
}

func jsonNumber(v int64) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// P1-5: uploaded HTML/SVG download as attachment under sandbox
// CSP; whitelisted images stay inline.
func TestChatFileAttachmentXSSGuard(t *testing.T) {
	h, dataDir := newTestServer(t)
	cookie := setupAndLogin(t, h, dataDir)
	dir := filepath.Join(dataDir, "chat-uploads")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"aaaaaaaaaaaaaaaa__x.html": "<script>alert(1)</script>",
		"bbbbbbbbbbbbbbbb__x.svg":  `<svg onload="alert(1)"></svg>`,
		"cccccccccccccccc__x.png":  "\x89PNG",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for id, wantInline := range map[string]bool{
		"aaaaaaaaaaaaaaaa": false, "bbbbbbbbbbbbbbbb": false, "cccccccccccccccc": true,
	} {
		rec := doReq(t, h, "GET", "/api/chat/files/"+id, "", cookie)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", id, rec.Code)
		}
		disp := rec.Header().Get("Content-Disposition")
		if wantInline && !strings.HasPrefix(disp, "inline") {
			t.Errorf("%s disposition = %q, want inline", id, disp)
		}
		if !wantInline && !strings.HasPrefix(disp, "attachment") {
			t.Errorf("%s disposition = %q, want attachment", id, disp)
		}
		if csp := rec.Header().Get("Content-Security-Policy"); csp != "sandbox" {
			t.Errorf("%s CSP = %q, want sandbox", id, csp)
		}
	}
}

// P1-6/P1-7: expired/decided cards cannot be approved through any
// id form; always_allow binds to the card, not the request body.
func TestDecideApprovalExpiredAndAlwaysAllowBinding(t *testing.T) {
	dataDir := t.TempDir()
	cfg := &config.Config{}
	cfg.UI.Mode = "local"
	cfg.UI.Listen = "127.0.0.1:8787"
	srv := New(Options{CFOrigin: cfg.UI.CFOrigin, WorkspaceDir: cfg.WorkspaceDir, HasWorkspace: true, Log: stubLogger{}, Metrics: obs.NewMetrics(), Bus: obs.NewBus(), DataDir: dataDir})
	engine := approval.NewEngine(nil)
	srv.WithServices(&Services{Approvals: &appapprovals.Service{Engine: engine}})
	h := srv.Handler()
	cookie := setupAndLogin(t, h, dataDir)

	// Expired card.
	_, err := engine.Create(approval.Request{
		ID: "ap_wf1_node1", WorkflowID: "wf1", NodeID: "node1", Title: "t",
		ExpiresAt: time.Now().Add(-time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := doReq(t, h, "POST", "/api/approvals/ap_wf1_node1/approve", `{}`, cookie)
	if rec.Code == http.StatusOK {
		t.Fatalf("expired card approve must fail: %s", rec.Body.String())
	}
	if req, found, _ := engine.Get("ap_wf1_node1"); !found || req.Status == approval.StatusApproved {
		t.Fatalf("expired card must not become approved: %+v", req)
	}

	// always_allow: body tries to widen to execute+/; card says
	// delete a.txt. Only the card rule may be saved.
	_, err = engine.Create(approval.Request{
		ID: "ap_wf2_node2", WorkflowID: "wf2", NodeID: "node2", Title: "t",
		Action: "delete", Path: "a.txt",
	})
	if err != nil {
		t.Fatal(err)
	}
	rec = doReq(t, h, "POST", "/api/approvals/ap_wf2_node2/approve",
		`{"always_allow":true,"action":"execute","path":"/"}`, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body.String())
	}
	perms := policy.LoadPermissions(dataDir)
	if len(perms.Whitelist) != 1 || perms.Whitelist[0] != (policy.WhitelistRule{Action: "delete", Path: "a.txt"}) {
		t.Fatalf("whitelist must bind to card, got %+v", perms.Whitelist)
	}
	// Re-approving the decided card fails.
	rec = doReq(t, h, "POST", "/api/approvals/ap_wf2_node2/approve", `{}`, cookie)
	if rec.Code == http.StatusOK {
		t.Fatal("decided card re-approve must fail")
	}
}
