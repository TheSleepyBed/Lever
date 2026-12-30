package tasks

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"lever/internal/app/convert"
	"lever/internal/app/recipes"
	"lever/internal/infrastructure/storage"
	"lever/internal/kernel"
	"lever/internal/workflow/workflow"
)

func TestTaskDTOCenterFields(t *testing.T) {
	started := time.Now().Add(-90 * time.Second)
	finished := started.Add(60 * time.Second)
	task := &storage.Task{
		ID: "task-1", Title: "查资料", Objective: "查资料", Role: "researcher",
		Status: "failed", WorkflowID: "wf_1", ErrorCode: "subagent_no_output",
		ResultJSON: `{"status":"failed","summary":"子 Agent 无输出","artifacts":[],"next_hint":"缩小任务","data":{"error_code":"subagent_no_output","error":"子 Agent 已启动但无输出","reasoning":"想了想","content":"正文","output":"正文"}}`,
		UsageJSON:  `{"input_tokens":100,"output_tokens":50}`,
		CreatedAt:  started.Add(-time.Minute), UpdatedAt: finished,
		StartedAt: &started, FinishedAt: &finished,
	}
	dto := TaskDTO(task, 0)
	for k, want := range map[string]any{
		"kind": "task", "workflow_id": "wf_1", "progress": 100,
		"error_code": "subagent_no_output", "error": "子 Agent 已启动但无输出",
		"reasoning": "想了想", "content": "正文", "output": "正文",
		"next_hint": "缩小任务", "duration_ms": int64(60000),
		"tokens_used": int64(150),
	} {
		if dto[k] != want {
			t.Errorf("dto[%s] = %v (%T), want %v", k, dto[k], dto[k], want)
		}
	}
	if dto["started_at"] == "" || dto["finished_at"] == "" || dto["progress_label"] == "" {
		t.Errorf("missing time/label fields: %v", dto)
	}
}

func TestWorkflowTaskDTOProgressErrorTokens(t *testing.T) {
	now := time.Now()
	started := now.Add(-2 * time.Minute)
	finished := now.Add(-time.Minute)
	wf := &workflow.WorkflowRun{
		ID: "wf_9", Title: "流水线", Status: kernel.WorkflowStatusFailed,
		CreatedAt: started.Add(-time.Minute), UpdatedAt: finished,
		Nodes: []workflow.Node{{ID: "a", Type: kernel.NodeLLM}, {ID: "b", Type: kernel.NodeDispatch}},
	}
	runs := []*workflow.NodeRun{
		{RunID: "r1", WorkflowID: "wf_9", NodeID: "a", Status: kernel.NodeStatusSucceeded,
			StartedAt: &started, FinishedAt: &finished,
			Output: &kernel.Envelope{Status: "ok", Summary: "第一步完成",
				Data: map[string]any{"output": "中间结果", "reasoning": "思考A",
					"usage": `{"total_tokens":42}`}}},
		{RunID: "r2", WorkflowID: "wf_9", NodeID: "b", Status: kernel.NodeStatusFailed,
			StartedAt: &started, FinishedAt: &finished, ErrorCode: "timeout",
			Output: &kernel.Envelope{Status: "failed", Summary: "超时", NextHint: "缩小范围",
				Error: &kernel.ErrInfo{Code: "timeout", Message: "节点超时 timeout_ms=1000"},
				Data:  map[string]any{}}},
	}
	dto := WorkflowTaskDTO(wf, runs)
	for k, want := range map[string]any{
		"kind": "workflow", "workflow_id": "wf_9", "status": "failed",
		"progress": 100, "error_code": "timeout", "next_hint": "缩小范围",
		"output": "中间结果", "reasoning": "思考A", "tokens_used": int64(42),
		"duration_ms": int64(60000), "nodes_done": 2, "nodes_failed": 1,
	} {
		if dto[k] != want {
			t.Errorf("dto[%s] = %v (%T), want %v", k, dto[k], dto[k], want)
		}
	}
	if !strings.Contains(dto["error"].(string), "节点 b") {
		t.Errorf("error should name the failed node: %v", dto["error"])
	}
	// Node DTO carries failure identity + exposed default.
	wfDTO := WorkflowDTOWithRuns(wf, runs)
	nodes := wfDTO["nodes"].([]any)
	b := nodes[1].(map[string]any)
	if b["error_code"] != "timeout" || b["error_message"] != "节点超时 timeout_ms=1000" ||
		b["next_hint"] != "缩小范围" || b["exposed"] != true {
		t.Errorf("node b DTO missing error/exposed fields: %v", b)
	}
	if wfDTO["progress"] != 100 || wfDTO["error_code"] != "timeout" {
		t.Errorf("workflow DTO aggregate fields: %v", wfDTO)
	}
}

func TestExposedMissingDefaultsTrueExplicitFalseKept(t *testing.T) {
	preview, err := recipes.Validate([]byte(`{"name":"x","nodes":[
		{"id":"a","type":"llm","objective":"hi"},
		{"id":"b","type":"llm","objective":"hi","exposed":false},
		{"id":"c","type":"llm","objective":"hi","exposed":true}],
		"edges":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := []bool{true, false, true}
	for i, n := range preview.Nodes {
		if n["exposed"] != want[i] {
			t.Errorf("recipe node %d exposed = %v, want %v", i, n["exposed"], want[i])
		}
	}
	for i, raw := range []string{
		`{"id":"a","type":"llm","objective":"hi"}`,
		`{"id":"b","type":"llm","objective":"hi","exposed":false}`,
	} {
		node, err := convert.NormalizeNode(json.RawMessage(raw), i)
		if err != nil {
			t.Fatal(err)
		}
		if node.Config["exposed"] != want[i] {
			t.Errorf("NormalizeNode %d exposed = %v, want %v", i, node.Config["exposed"], want[i])
		}
	}
}

// Node run timing must reach the canvas DTO so the params panel can
// show elapsed time (the node card itself never shows it).
func TestWorkflowDTOCarriesNodeTiming(t *testing.T) {
	start := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	finish := start.Add(65 * time.Second)
	wf := &workflow.WorkflowRun{ID: "wf1", Title: "t",
		Nodes: []workflow.Node{{ID: "n1", Type: "llm", Goal: "g"}}}
	runs := []*workflow.NodeRun{{NodeID: "n1", Status: kernel.NodeStatusSucceeded,
		StartedAt: &start, FinishedAt: &finish}}
	dto := WorkflowDTOWithRuns(wf, runs)
	nodes, ok := dto["nodes"].([]any)
	if !ok || len(nodes) != 1 {
		t.Fatalf("nodes = %#v", dto["nodes"])
	}
	node, ok := nodes[0].(map[string]any)
	if !ok {
		t.Fatalf("node = %#v", nodes[0])
	}
	if node["started_at"] != start.Format(time.RFC3339) {
		t.Errorf("started_at = %v", node["started_at"])
	}
	if node["finished_at"] != finish.Format(time.RFC3339) {
		t.Errorf("finished_at = %v", node["finished_at"])
	}
	if node["duration_ms"] != int64(65000) {
		t.Errorf("duration_ms = %v (%T)", node["duration_ms"], node["duration_ms"])
	}
}
