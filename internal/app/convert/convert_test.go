package convert

import (
	"encoding/json"
	"testing"
)

// Hand-authored canvas parameters live in config; handlers that read
// inputs must still see them after conversion.
func TestNormalizeNodeLiftsConfigParams(t *testing.T) {
	n, err := NormalizeNode(json.RawMessage(`{
		"id":"f1","type":"file","name":"写报告","preset":"file_write",
		"config":{"path":"docs/report.md","content":"# hi","overwrite":true}}`), 0)
	if err != nil {
		t.Fatal(err)
	}
	if n.Inputs["path"] != "docs/report.md" || n.Inputs["content"] != "# hi" ||
		n.Inputs["overwrite"] != true {
		t.Fatalf("config params not lifted into inputs: %v", n.Inputs)
	}
	// Existing inputs win over config.
	n, err = NormalizeNode(json.RawMessage(`{
		"id":"f2","type":"file","preset":"file_read",
		"inputs":{"path":"inputs.md"},"config":{"path":"config.md"}}`), 0)
	if err != nil {
		t.Fatal(err)
	}
	if n.Inputs["path"] != "inputs.md" {
		t.Fatalf("inputs must win over config, got %v", n.Inputs["path"])
	}
}

func TestNormalizeNodeLegacyStringMapsAndRole(t *testing.T) {
	n, err := NormalizeNode(json.RawMessage(`{
		"id":"h1","type":"http","preset":"request",
		"config":{"url":"https://example.com","method":"POST",
			"headers":"Content-Type: application/json\nX-Trace: 1"}}`), 0)
	if err != nil {
		t.Fatal(err)
	}
	headers, ok := n.Config["headers"].(map[string]any)
	if !ok || headers["Content-Type"] != "application/json" {
		t.Fatalf("legacy headers string not parsed: %v", n.Config["headers"])
	}
	n, err = NormalizeNode(json.RawMessage(`{
		"id":"l1","type":"llm","preset":"accurate","objective":"改代码",
		"config":{"role":"coder"}}`), 0)
	if err != nil {
		t.Fatal(err)
	}
	if n.Role != "coder" {
		t.Fatalf("config.role not honoured, role=%q", n.Role)
	}
	n, err = NormalizeNode(json.RawMessage(`{
		"id":"d1","type":"doc_extract","preset":"extract",
		"config":{"source":"docs/a.pdf","format":"pdf"}}`), 0)
	if err != nil {
		t.Fatal(err)
	}
	if n.Inputs["path"] != "docs/a.pdf" {
		t.Fatalf("doc_extract source alias not lifted: %v", n.Inputs)
	}
}

// An edge leaving a condition/classifier branch handle gates the
// downstream node on that branch value.
func TestBuildWorkflowBranchEdges(t *testing.T) {
	nodes := []json.RawMessage{
		json.RawMessage(`{"id":"c1","type":"condition","preset":"if_else",
			"config":{"expression":"contains:完成"}}`),
		json.RawMessage(`{"id":"ok","type":"llm","preset":"accurate","objective":"收尾"}`),
		json.RawMessage(`{"id":"retry","type":"llm","preset":"accurate","objective":"重试"}`),
		json.RawMessage(`{"id":"end","type":"end","preset":"end","config":{}}`),
	}
	wf, err := BuildWorkflow("branch", "", nodes, []Edge{
		{From: "c1", To: "ok", Branch: "true"},
		{From: "c1", To: "retry", SourcePort: "false"},
		{From: "ok", To: "end"},
		{From: "retry", To: "end"},
	})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]int{}
	for i, n := range wf.Nodes {
		byID[n.ID] = i
	}
	branches := func(id string) []any {
		b, _ := wf.Nodes[byID[id]].Config["branches"].([]any)
		return b
	}
	if got := branches("ok"); len(got) != 1 || got[0] != "true" {
		t.Fatalf("ok gate = %v, want [true]", got)
	}
	if got := branches("retry"); len(got) != 1 || got[0] != "false" {
		t.Fatalf("retry gate = %v, want [false]", got)
	}
	if got := branches("end"); len(got) != 0 {
		t.Fatalf("end must be ungated, got %v", got)
	}
}

func TestUnresolvedParamPlaceholders(t *testing.T) {
	nodes := []json.RawMessage{
		json.RawMessage(`{"id":"a","inputs":{"q":"{{param.question}} {{param.top_k}}"}}`),
		json.RawMessage(`{"id":"b","inputs":{"q":"{{param.question}} {{a.output}}"}}`),
	}
	got := UnresolvedParamPlaceholders(nodes)
	if len(got) != 2 || got[0] != "question" || got[1] != "top_k" {
		t.Fatalf("got %v", got)
	}
}
