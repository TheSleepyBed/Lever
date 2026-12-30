package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func resetAgentUI() {
	agentUIMu.Lock()
	defer agentUIMu.Unlock()
	agentUICommands = nil
	agentUIClients = map[string]*agentUIClient{}
	agentUIDesired = map[string]any{}
}

func TestAgentUIManifestStateAndValidation(t *testing.T) {
	resetAgentUI()
	h, dataDir := newTestServer(t)
	cookie := setupAndLogin(t, h, dataDir)

	rec := doReq(t, h, "GET", "/api/agent-ui", "", cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "open_view") ||
		!strings.Contains(rec.Body.String(), "canvas") {
		t.Fatalf("manifest status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Unknown action / bad view / no arbitrary JS.
	for _, body := range []string{
		`{"action":"eval","message":"alert(1)"}`,
		`{"action":"click","message":"#run"}`,
		`{"action":"open_view","view":"../../etc"}`,
		`{"action":"run_workflow"}`,
		`{"action":"toast","message":""}`,
	} {
		rec = doReq(t, h, "POST", "/api/agent-ui/commands", body, cookie)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("command %s status=%d body=%s", body, rec.Code, rec.Body.String())
		}
	}
	// Unauthenticated rejected.
	if rec = doReq(t, h, "GET", "/api/agent-ui/state", ""); rec.Code == http.StatusOK {
		t.Fatal("unauthenticated state must not succeed")
	}
	rec = doReq(t, h, "GET", "/api/agent-ui/state", "", cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "connected_clients") {
		t.Fatalf("state status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestAgentUICommandAckAndSnapshot(t *testing.T) {
	resetAgentUI()
	h, dataDir := newTestServer(t)
	cookie := setupAndLogin(t, h, dataDir)

	// No page open: command is recorded as no_client + desired.
	rec := doReq(t, h, "POST", "/api/agent-ui/commands",
		`{"action":"open_view","view":"canvas"}`, cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "no_client") {
		t.Fatalf("no-client command status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Bridge hello: presence + desired intent returned once.
	rec = doReq(t, h, "POST", "/api/agent-ui/report",
		`{"hello":true,"client_id":"tab-1","view":"chat","snapshot":{"view":"chat","title":"对话中心","buttons":["发送"],"evil":"<script>","node_count":3}}`,
		cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "open_view") {
		t.Fatalf("hello status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Now a command dispatches; ack flips it to acknowledged.
	rec = doReq(t, h, "POST", "/api/agent-ui/commands",
		`{"action":"snapshot"}`, cookie)
	var cmdBody struct {
		Command agentUICommand `json:"command"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &cmdBody); err != nil {
		t.Fatal(err)
	}
	if cmdBody.Command.Status != "dispatched" || cmdBody.Command.ID == "" {
		t.Fatalf("command = %+v", cmdBody.Command)
	}
	rec = doReq(t, h, "POST", "/api/agent-ui/report",
		`{"client_id":"tab-1","command_id":"`+cmdBody.Command.ID+
			`","ok":true,"view":"canvas","snapshot":{"view":"canvas","title":"工作流画布","headings":["工作流"],"buttons":["运行工作流"],"node_count":2,"edge_count":1,"viewport_w":1280,"viewport_h":800}}`,
		cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("ack status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, "GET", "/api/agent-ui/state", "", cookie)
	body := rec.Body.String()
	for _, want := range []string{`"connected_clients":1`, "acknowledged",
		"工作流画布", `"node_count":2`} {
		if !strings.Contains(body, want) {
			t.Errorf("state missing %q: %s", want, body)
		}
	}
	if strings.Contains(body, "evil") || strings.Contains(body, "<script>") {
		t.Errorf("snapshot must drop unknown fields: %s", body)
	}
	// Acking the desired open_view clears the replay slot: a
	// later tab's hello must not re-execute the old intent.
	var desiredID string
	agentUIMu.Lock()
	desiredID, _ = agentUIDesired["command_id"].(string)
	agentUIMu.Unlock()
	if desiredID == "" {
		t.Fatal("desired intent not recorded for no-client open_view")
	}
	rec = doReq(t, h, "POST", "/api/agent-ui/report",
		`{"client_id":"tab-1","command_id":"`+desiredID+`","ok":true,"view":"canvas"}`, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("desired ack status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, "POST", "/api/agent-ui/report",
		`{"hello":true,"client_id":"tab-2","view":"chat","snapshot":{"view":"chat"}}`, cookie)
	if strings.Contains(rec.Body.String(), "open_view") {
		t.Fatalf("acknowledged desired intent replayed to a new tab: %s", rec.Body.String())
	}
}

func TestAgentUILoadRecipeAndRunGuards(t *testing.T) {
	resetAgentUI()
	h, dataDir := newTestServer(t)
	cookie := setupAndLogin(t, h, dataDir)

	// Save a recipe, then load it onto the canvas via agent-ui.
	rec := doReq(t, h, "POST", "/api/recipes",
		`{"name":"甲流程","recipe":`+zipRecipeA+`}`, cookie)
	saved := decodeRecipe(t, rec, http.StatusCreated)

	rec = doReq(t, h, "POST", "/api/agent-ui/commands",
		`{"action":"load_recipe","recipe_id":"`+saved.ID+`"}`, cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "load_recipe") ||
		!strings.Contains(rec.Body.String(), "甲流程") {
		t.Fatalf("load_recipe status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "sk-zip-secret") {
		t.Fatal("load_recipe leaked stripped secret")
	}
	// Unknown recipe 404; run without scheduler 503 (never fakes a run).
	rec = doReq(t, h, "POST", "/api/agent-ui/commands",
		`{"action":"load_recipe","recipe_id":"rcp_nope"}`, cookie)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("load missing status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, "POST", "/api/agent-ui/commands",
		`{"action":"run_workflow","recipe_id":"`+saved.ID+`"}`, cookie)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("run without scheduler status=%d body=%s", rec.Code, rec.Body.String())
	}
}
