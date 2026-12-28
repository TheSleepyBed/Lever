package compose

import (
	"context"
	"os/exec"
	"testing"

	"lever/internal/customnode"
	"lever/internal/provider"
	"lever/internal/workflow"
)

func customTestNode(t *testing.T, def *customnode.Definition,
	configInputs, inputs map[string]any, approved bool) workflow.Node {
	t.Helper()
	def.Normalize()
	if err := def.Validate(); err != nil {
		t.Fatal(err)
	}
	if def.ID == "" {
		def.ID = "test-def"
	}
	def.Hash = def.ComputeHash()
	config := map[string]any{
		"custom_node_id":    def.ID,
		"custom_hash":       def.Hash,
		"custom_definition": def.Snapshot(),
		"inputs":            configInputs,
	}
	if approved {
		config["approved"] = true
	}
	return workflow.Node{
		ID: "n1", Type: workflow.NodeCustom, Preset: def.ID,
		Outputs: def.OutputNames(), Config: config, Inputs: inputs,
	}
}

// Code custom node: approval gate inherited, declared inputs reach
// stdin, stdout JSON maps onto the declared output ports.
func TestCustomCodeNodeExecution(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		if _, err := exec.LookPath("python"); err != nil {
			t.Skip("no python interpreter")
		}
	}
	app := &App{dataDir: t.TempDir()}
	h := &handlers{app: app}
	def := &customnode.Definition{
		Name:    "价格格式化",
		Inputs:  []customnode.Field{{Name: "amount", Type: "number", Required: true}},
		Outputs: []customnode.Port{{Name: "formatted"}, {Name: "raw"}},
		Execution: customnode.Execution{Kind: customnode.KindCode, Language: "python",
			Code: "import sys, json\nd = json.load(sys.stdin)\n" +
				"print(json.dumps({'formatted': f\"{d['amount']:,.2f}\", 'raw': d['amount']}))"},
	}
	// Unapproved: needs_approval, code does not run.
	node := customTestNode(t, def, map[string]any{"amount": "1234.5"}, nil, false)
	env, err := h.custom(context.Background(), node, node.Inputs)
	if err != nil || env.Status != workflow.StatusNeedsApproval {
		t.Fatalf("unapproved env = %+v err=%v", env, err)
	}
	// Approved: runs, string input coerced to number, ports filled.
	node = customTestNode(t, def, map[string]any{"amount": "1234.5"}, nil, true)
	env, err = h.custom(context.Background(), node, node.Inputs)
	if err != nil || env.Status != workflow.StatusOK {
		t.Fatalf("approved env = %+v err=%v", env, err)
	}
	if env.Data["formatted"] != "1,234.50" || env.Data["raw"] != 1234.5 ||
		env.Data["output"] != "1,234.50" || env.Data["custom_node_name"] != "价格格式化" {
		t.Fatalf("data = %v", env.Data)
	}
	// Missing required input fails before any execution.
	node = customTestNode(t, def, map[string]any{}, nil, true)
	env, _ = h.custom(context.Background(), node, node.Inputs)
	if env.Status != workflow.StatusFailed || env.Data["error_code"] != "custom_node_missing_input" {
		t.Fatalf("missing input env = %+v", env)
	}
	// Tampered snapshot hash refuses to run.
	node = customTestNode(t, def, map[string]any{"amount": 1}, nil, true)
	node.Config["custom_hash"] = "sha256:0000"
	env, _ = h.custom(context.Background(), node, node.Inputs)
	if env.Status != workflow.StatusFailed || env.Data["error_code"] != "custom_node_hash_mismatch" {
		t.Fatalf("tampered env = %+v", env)
	}
}

// HTTP custom node: approval + SSRF guard inherited from the http
// handler (private target rejected even when approved).
func TestCustomHTTPNodeInheritsGuards(t *testing.T) {
	app := &App{dataDir: t.TempDir()}
	h := &handlers{app: app}
	def := &customnode.Definition{
		Name:    "查内网",
		Outputs: []customnode.Port{{Name: "body"}},
		Execution: customnode.Execution{Kind: customnode.KindHTTP, Method: "GET",
			URL: "http://127.0.0.1:9/secret"},
	}
	node := customTestNode(t, def, nil, nil, false)
	env, _ := h.custom(context.Background(), node, node.Inputs)
	if env.Status != workflow.StatusNeedsApproval {
		t.Fatalf("unapproved http env = %+v", env)
	}
	node = customTestNode(t, def, nil, nil, true)
	env, _ = h.custom(context.Background(), node, node.Inputs)
	if env.Status != workflow.StatusFailed || env.Data["error_code"] != "http_blocked" {
		t.Fatalf("approved private http env = %+v", env)
	}
}

// Id-only reference resolves from the library; deleted definition
// fails with a clear error instead of running anything.
func TestCustomNodeIDOnlyResolution(t *testing.T) {
	dir := t.TempDir()
	app := &App{dataDir: dir, llm: provider.New("", "", 0, nil, nil)}
	h := &handlers{app: app}
	created, err := customnode.Create(dir, &customnode.Definition{
		Name:      "回声",
		Inputs:    []customnode.Field{{Name: "text", Required: true}},
		Outputs:   []customnode.Port{{Name: "echo"}},
		Execution: customnode.Execution{Kind: customnode.KindPrompt, Prompt: "复述 {{text}}"},
	})
	if err != nil {
		t.Fatal(err)
	}
	node := workflow.Node{ID: "n1", Type: workflow.NodeCustom, Preset: created.ID,
		Config: map[string]any{"custom_node_id": created.ID},
		Inputs: map[string]any{}}
	// Prompt kind resolves and reaches the llm delegate, which
	// fails cleanly here (no model configured on the bare App).
	env, _ := h.custom(context.Background(), node, map[string]any{"text": "hi"})
	if env.Data["error_code"] == "custom_node_not_found" ||
		env.Data["error_code"] == "custom_node_missing_input" {
		t.Fatalf("id-only prompt did not resolve: %+v", env)
	}
	if err := customnode.Delete(dir, created.ID); err != nil {
		t.Fatal(err)
	}
	env, _ = h.custom(context.Background(), node, map[string]any{"text": "hi"})
	if env.Status != workflow.StatusFailed || env.Data["error_code"] != "custom_node_not_found" {
		t.Fatalf("deleted def env = %+v", env)
	}
}
