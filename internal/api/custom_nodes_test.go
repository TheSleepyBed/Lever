package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"lever/internal/app/convert"
)

const customCodeDef = `{
  "name": "价格格式化", "description": "把金额格式化成带千分位的文本",
  "created_by": "agent",
  "inputs": [{"name": "amount", "label": "金额", "type": "number", "required": true}],
  "outputs": [{"name": "formatted"}, {"name": "raw"}],
  "execution": {"kind": "code", "language": "python",
    "code": "import sys, json\nd = json.load(sys.stdin)\nprint(json.dumps({'formatted': f\"{d['amount']:,.2f}\", 'raw': d['amount']}))"}
}`

func TestCustomNodeCRUDAndInstantiate(t *testing.T) {
	h, dataDir := newTestServer(t)
	cookie := setupAndLogin(t, h, dataDir)

	// Unauthenticated is rejected.
	if rec := doReq(t, h, "GET", "/api/custom-nodes", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth list status = %d", rec.Code)
	}
	// Empty library is [] not null.
	rec := doReq(t, h, "GET", "/api/custom-nodes", "", cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"custom_nodes":[]`) {
		t.Fatalf("empty list = %d %s", rec.Code, rec.Body.String())
	}
	// Create (agent-registered code node).
	rec = doReq(t, h, "POST", "/api/custom-nodes", customCodeDef, cookie)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", rec.Code, rec.Body.String())
	}
	var created struct {
		OK         bool `json:"ok"`
		CustomNode struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Version int    `json:"version"`
			Hash    string `json:"hash"`
		} `json:"custom_node"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || !created.OK {
		t.Fatalf("create body = %s err=%v", rec.Body.String(), err)
	}
	id := created.CustomNode.ID
	if !strings.HasPrefix(id, "cn_") || created.CustomNode.Version != 1 ||
		!strings.HasPrefix(created.CustomNode.Hash, "sha256:") {
		t.Fatalf("created = %+v", created.CustomNode)
	}
	if fi, err := os.Stat(filepath.Join(dataDir, "custom-nodes.json")); err != nil ||
		fi.Mode().Perm() != 0o600 {
		t.Fatalf("custom-nodes.json perm/err = %v %v", fi, err)
	}
	// Duplicate name conflicts.
	rec = doReq(t, h, "POST", "/api/custom-nodes", customCodeDef, cookie)
	if rec.Code != http.StatusConflict || errCode(t, rec) != "custom_node_conflict" {
		t.Fatalf("dup status = %d body=%s", rec.Code, rec.Body.String())
	}
	// Get + list.
	rec = doReq(t, h, "GET", "/api/custom-nodes/"+id, "", cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "价格格式化") {
		t.Fatalf("get = %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, "GET", "/api/custom-nodes", "", cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), id) {
		t.Fatalf("list = %d %s", rec.Code, rec.Body.String())
	}
	// Instantiate: canvas node template with snapshot + ports.
	rec = doReq(t, h, "POST", "/api/custom-nodes/"+id+"/instantiate", "", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("instantiate = %d %s", rec.Code, rec.Body.String())
	}
	var inst struct {
		Node struct {
			Type    string   `json:"type"`
			Preset  string   `json:"preset"`
			Outputs []string `json:"outputs"`
			Config  struct {
				CustomHash       string         `json:"custom_hash"`
				CustomDefinition map[string]any `json:"custom_definition"`
				Inputs           map[string]any `json:"inputs"`
			} `json:"config"`
		} `json:"node"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &inst); err != nil {
		t.Fatal(err)
	}
	if inst.Node.Type != "custom" || inst.Node.Preset != id ||
		len(inst.Node.Outputs) != 2 || inst.Node.Config.CustomHash != created.CustomNode.Hash ||
		inst.Node.Config.CustomDefinition["name"] != "价格格式化" {
		t.Fatalf("instantiate node = %+v", inst.Node)
	}
	// The instantiated node passes workflow creation validation
	// (snapshot hash pinned, side effect forced external for code).
	nodeJSON, _ := json.Marshal(map[string]any{
		"id": "n1", "type": "custom", "name": "价格格式化", "preset": id,
		"outputs": inst.Node.Outputs,
		"config": map[string]any{
			"custom_node_id":    id,
			"custom_hash":       inst.Node.Config.CustomHash,
			"custom_definition": inst.Node.Config.CustomDefinition,
			"inputs":            map[string]any{"amount": 1234.5},
		},
	})
	rawNodes := []json.RawMessage{nodeJSON}
	wf, err := convert.BuildWorkflow("custom-wf", "", rawNodes, nil)
	if err != nil {
		t.Fatalf("BuildWorkflow with custom node: %v", err)
	}
	if wf.Nodes[0].SideEffect != "external" || wf.Nodes[0].Inputs["amount"] != 1234.5 {
		t.Fatalf("workflow node = %+v", wf.Nodes[0])
	}
	// Tampered snapshot hash is rejected at workflow build.
	tampered := strings.ReplaceAll(string(nodeJSON), created.CustomNode.Hash,
		"sha256:0000000000000000000000000000000000000000000000000000000000000000")
	if _, err := convert.BuildWorkflow("custom-wf", "",
		[]json.RawMessage{json.RawMessage(tampered)}, nil); err == nil {
		t.Fatal("tampered snapshot hash accepted")
	}
	// Update bumps version; delete removes from library.
	updated := strings.Replace(customCodeDef, "价格格式化", "金额格式化", 1)
	rec = doReq(t, h, "PUT", "/api/custom-nodes/"+id, updated, cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"version":2`) {
		t.Fatalf("update = %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, "DELETE", "/api/custom-nodes/"+id, "", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, "GET", "/api/custom-nodes/"+id, "", cookie)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("get after delete = %d", rec.Code)
	}
}

func TestCustomNodeValidationErrors(t *testing.T) {
	h, dataDir := newTestServer(t)
	cookie := setupAndLogin(t, h, dataDir)
	cases := []struct{ body, code string }{
		{`{"name":"x","outputs":["a"],"execution":{"kind":"shell"}}`, "custom_node_bad_kind"},
		{`{"name":"x","outputs":[],"execution":{"kind":"prompt","prompt":"hi"}}`, "custom_node_no_outputs"},
		{`{"name":"x","outputs":["a"],"execution":{"kind":"http","url":"https://example.com","headers":{"Authorization":"Bearer s"}}}`, "custom_node_secret_header"},
		{`not json`, "bad_json"},
	}
	for _, tc := range cases {
		rec := doReq(t, h, "POST", "/api/custom-nodes", tc.body, cookie)
		if rec.Code != http.StatusBadRequest || errCode(t, rec) != tc.code {
			t.Errorf("body %s: status=%d code=%s, want 400/%s",
				tc.body, rec.Code, errCode(t, rec), tc.code)
		}
	}
	// Prompt + http definitions register fine (shorthand ports too).
	for _, body := range []string{
		`{"id":"summarize","name":"总结","inputs":["text"],"outputs":["summary"],
		  "execution":{"kind":"prompt","prompt":"总结 {{text}}"}}`,
		`{"name":"查天气","inputs":[{"name":"city","required":true}],"outputs":["body","status"],
		  "execution":{"kind":"http","method":"GET","url":"https://example.com/weather?city={{city}}"}}`,
	} {
		rec := doReq(t, h, "POST", "/api/custom-nodes", body, cookie)
		if rec.Code != http.StatusCreated {
			t.Errorf("create %s: status=%d body=%s", body, rec.Code, rec.Body.String())
		}
	}
}
