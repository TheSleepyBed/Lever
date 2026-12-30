package compose

// Integration test: full assembly with a mock OpenAI-compatible
// model (dsh path forced absent -> provider fallback), exercising
// auth, workflow execution across node types, approval suspend /
// resume, memory, capabilities, backup, templates, cron, system.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"context"

	"lever/internal/agent/daemon"
	"lever/internal/api"
	"lever/internal/infrastructure/config"
	"lever/internal/infrastructure/state"
	"lever/internal/model/provider"
	"lever/internal/observability/obs"
)

type testEnv struct {
	srv    *httptest.Server
	cookie string
	app    *App
	data   string
	ws     string
}

func setupEnv(t *testing.T) *testEnv {
	t.Helper()
	// Isolate dsh discovery (auto-detection searches PATH/HOME
	// package-manager locations; a real install on the dev
	// machine must not reroute llm nodes away from the mock).
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	// Mock model: always returns a valid envelope.
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			fmt.Fprint(w, `{"data":[{"id":"mock-model"}]}`)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"status\":\"ok\",\"summary\":\"mock done\",\"data\":{\"answer\":42},\"artifacts\":[],\"next_hint\":\"\"}"}}]}`)
	}))
	t.Cleanup(mock.Close)

	data := t.TempDir()
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "hello.txt"), []byte("hello world"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.DataDir = data
	cfg.WorkspaceDir = ws
	cfg.DSH.Path = filepath.Join(data, "no-such-dsh") // force provider fallback
	cfg.Model.BaseURL = mock.URL + "/v1"
	cfg.Model.Name = "mock-model"
	cfg.Watchdog.Enabled = false
	cfg.Limits.DaemonRSSHardMB = 8192 // test binary RSS > daemon budget; gate itself is unit-tested
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	log := obs.NopLogger{}
	metrics := obs.NewMetrics()
	bus := obs.NewBus()
	store, err := state.Open(filepath.Join(data, "state.db"), log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	llm := provider.NewWithSettings(provider.Settings{
		BaseURL: cfg.Model.BaseURL, Model: "mock-model",
		Temperature: -1, MaxInputTokens: 8192, MaxOutputTokens: 512,
		RequestTimeoutMs: 10000,
	}, log, metrics)
	core, err := daemon.OpenCore(cfg, data, ws, log, bus)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { core.Close() })
	app, err := Build(cfg, data, ws, log, metrics, bus, llm, store, core)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go app.Run(ctx)

	srv := httptest.NewServer(app.Handler())
	t.Cleanup(srv.Close)
	e := &testEnv{srv: srv, app: app, data: data, ws: ws}

	// Unauthenticated must be rejected (setup_required or 401).
	code, _ := e.do("GET", "/api/tasks", nil)
	if code != 401 && code != 403 {
		t.Fatalf("unauth /api/tasks = %d, want 401/403", code)
	}
	// Setup with one-time code.
	raw, err := os.ReadFile(filepath.Join(data, "setup-code.txt"))
	if err != nil {
		t.Fatal(err)
	}
	code, body := e.do("POST", "/api/setup", map[string]any{
		"code": strings.TrimSpace(string(raw)), "password": "test-password-123",
	})
	if code != 200 {
		t.Fatalf("setup = %d %s", code, body)
	}
	return e
}

func (e *testEnv) do(method, path string, body any) (int, string) {
	var reader io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, reader)
	req.Header.Set("Content-Type", "application/json")
	if e.cookie != "" {
		req.Header.Set("Cookie", e.cookie)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	for _, c := range resp.Cookies() {
		if c.Name == "agent_session" && c.Value != "" {
			e.cookie = "agent_session=" + c.Value
		}
	}
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func (e *testEnv) mustJSON(t *testing.T, method, path string, body any, want int) map[string]any {
	t.Helper()
	code, raw := e.do(method, path, body)
	if code != want {
		t.Fatalf("%s %s = %d, want %d: %s", method, path, code, want, raw)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("%s %s bad json: %v (%s)", method, path, err, raw)
	}
	return out
}

func waitWorkflow(t *testing.T, e *testEnv, id, want string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		out := e.mustJSON(t, "GET", "/api/workflows/"+id, nil, 200)
		wf, _ := out["workflow"].(map[string]any)
		if wf["status"] == want {
			return out
		}
		time.Sleep(100 * time.Millisecond)
	}
	out := e.mustJSON(t, "GET", "/api/workflows/"+id, nil, 200)
	t.Fatalf("workflow %s never reached %s: %v", id, want, out["workflow"])
	return out
}

func TestIntegrationEndToEnd(t *testing.T) {
	e := setupEnv(t)

	me := e.mustJSON(t, "GET", "/api/me", nil, 200)
	if me["authenticated"] != true {
		t.Fatalf("me = %v", me)
	}
	// Index serves the Vue build shell; its JS bundle retains demo mode.
	code, body := e.do("GET", "/", nil)
	if code != 200 || !strings.Contains(body, "assets/index-") {
		t.Fatalf("index = %d, vue bundle missing", code)
	}
	asset := body[strings.Index(body, "assets/index-"):]
	asset = "/" + asset[:strings.Index(asset, "\"")]
	if code, js := e.do("GET", asset, nil); code != 200 || !strings.Contains(js, "演示数据模式") {
		t.Fatalf("bundle = %d, demo marker missing", code)
	}

	// Workflow: file_read -> llm -> approval -> file_write (canvas shape).
	created := e.mustJSON(t, "POST", "/api/workflows", map[string]any{
		"title": "集成测试工作流",
		"nodes": []any{
			map[string]any{"id": "read", "type": "file", "preset": "file_read",
				"inputs": map[string]any{"path": "hello.txt"}},
			map[string]any{"id": "think", "type": "llm", "preset": "researcher",
				"name": "思考", "objective": "总结 hello.txt", "depends_on": []string{"read"}},
			map[string]any{"id": "gate", "type": "approval", "preset": "approve",
				"objective": "确认后保存", "depends_on": []string{"think"}},
			map[string]any{"id": "save", "type": "file", "preset": "file_write",
				"inputs":     map[string]any{"path": "out.md", "content": "{{think.output}}"},
				"depends_on": []string{"gate"}},
		},
	}, 201)
	wfID, _ := created["id"].(string)
	if wfID == "" {
		t.Fatalf("no workflow id: %v", created)
	}
	// Suspends at approval (save is L2 write, gate is approval node).
	waitWorkflow(t, e, wfID, "awaiting_approval")
	approvals := e.mustJSON(t, "GET", "/api/approvals", nil, 200)
	list, _ := approvals["approvals"].([]any)
	if len(list) == 0 {
		t.Fatal("no pending approvals while suspended")
	}
	// Approve gate, then save node approval.
	for i := 0; i < 4; i++ {
		approvals = e.mustJSON(t, "GET", "/api/approvals", nil, 200)
		list, _ = approvals["approvals"].([]any)
		if len(list) == 0 {
			break
		}
		first, _ := list[0].(map[string]any)
		e.mustJSON(t, "POST", "/api/approvals/"+fmt.Sprint(first["id"])+"/approve",
			map[string]any{}, 200)
		time.Sleep(200 * time.Millisecond)
	}
	waitWorkflow(t, e, wfID, "completed")
	if _, err := os.Stat(filepath.Join(e.ws, "out.md")); err != nil {
		t.Fatalf("out.md not written: %v", err)
	}

	// Memory CRUD + candidate.
	e.mustJSON(t, "POST", "/api/memory", map[string]any{"key": "测试键", "value": "测试值"}, 201)
	mem := e.mustJSON(t, "GET", "/api/memory", nil, 200)
	if items, _ := mem["memory"].([]any); len(items) == 0 {
		t.Fatal("memory list empty after create")
	}

	// Capabilities: register skill -> approve -> toggle.
	e.mustJSON(t, "POST", "/api/capabilities/skills", map[string]any{
		"manifest": map[string]any{"id": "echo-skill", "name": "Echo", "version": "1",
			"description": "echo", "capabilities": []string{"echo"}, "permissions": []string{"read_only"}},
		"content": "# Echo skill\nRepeat the input.",
	}, 201)
	// Toggle before approval must fail closed.
	code, _ = e.do("POST", "/api/capabilities/echo-skill/toggle", map[string]any{"enabled": true})
	if code != 403 {
		t.Fatalf("toggle unapproved = %d, want 403", code)
	}
	e.mustJSON(t, "POST", "/api/capabilities/echo-skill/approve", map[string]any{}, 200)
	e.mustJSON(t, "POST", "/api/capabilities/echo-skill/toggle", map[string]any{"enabled": true}, 200)
	caps := e.mustJSON(t, "GET", "/api/capabilities", nil, 200)
	// echo-skill + factory workflow-api skill
	if skills, _ := caps["skills"].([]any); len(skills) != 2 {
		t.Fatalf("capabilities skills = %v", caps["skills"])
	}

	// Templates + text2workflow preview.
	tpls := e.mustJSON(t, "GET", "/api/templates", nil, 200)
	if list, _ := tpls["templates"].([]any); len(list) < 8 {
		t.Fatalf("templates = %d, want >=8", len(list))
	}
	draft := e.mustJSON(t, "POST", "/api/workflows/text2workflow",
		map[string]any{"text": "帮我调研 SearXNG 本地部署"}, 200)
	if draft["needs_confirmation"] != true {
		t.Fatalf("draft must need confirmation: %v", draft)
	}

	// Backup create/list/verify; restore requires confirm.
	created2 := e.mustJSON(t, "POST", "/api/backup", map[string]any{"kind": "manual"}, 201)
	backupObj, _ := created2["backup"].(map[string]any)
	backupID, _ := backupObj["id"].(string)
	if backupID == "" {
		t.Fatalf("backup id missing: %v", created2)
	}
	e.mustJSON(t, "GET", "/api/backup/"+backupID, nil, 200)
	code, _ = e.do("POST", "/api/backup/"+backupID+"/restore", map[string]any{})
	if code != 400 {
		t.Fatalf("restore without confirm = %d, want 400", code)
	}

	// Cron add/list/delete.
	e.mustJSON(t, "POST", "/api/cron", map[string]any{
		"id": "patrol", "expr": "0 9 * * *", "objective": "巡检", "enabled": true,
	}, 201)
	cron := e.mustJSON(t, "GET", "/api/cron", nil, 200)
	if jobs, _ := cron["jobs"].([]any); len(jobs) != 1 {
		t.Fatalf("cron jobs = %v", cron)
	}
	e.mustJSON(t, "DELETE", "/api/cron/patrol", nil, 200)

	// System + metrics + browser status + settings.
	sys := e.mustJSON(t, "GET", "/api/system", nil, 200)
	if sys["version"] == nil || sys["lease"] == nil {
		t.Fatalf("system = %v", sys)
	}
	e.mustJSON(t, "GET", "/api/metrics", nil, 200)
	e.mustJSON(t, "GET", "/api/browser/status", nil, 200)
	e.mustJSON(t, "GET", "/api/settings/model", nil, 200)
	e.mustJSON(t, "GET", "/api/tasks", nil, 200)

	// Task create (ACP absent: will fail structurally, but CRUD works).
	taskCreated := e.mustJSON(t, "POST", "/api/tasks", map[string]any{
		"title": "测试任务", "objective": "只回复 OK", "role": "researcher",
	}, 201)
	taskID, _ := taskCreated["id"].(string)
	if taskID == "" {
		t.Fatalf("task id missing: %v", taskCreated)
	}
	e.mustJSON(t, "GET", "/api/tasks/"+taskID, nil, 200)
	// ACP-absent task may fail before cancel lands; either outcome is fine.
	if code, _ := e.do("POST", "/api/tasks/"+taskID+"/cancel", map[string]any{}); code != 200 && code != 400 {
		t.Fatalf("cancel = %d, want 200 or 400 (already terminal)", code)
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		got := e.mustJSON(t, "GET", "/api/tasks/"+taskID, nil, 200)
		taskObj, _ := got["task"].(map[string]any)
		switch taskObj["status"] {
		case "completed", "failed", "cancelled", "unknown":
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("task never reached terminal state")
}

var _ = api.New
