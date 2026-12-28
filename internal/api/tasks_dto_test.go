package api

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"lever/internal/lease"
	"lever/internal/state"
	"lever/internal/storage"
	"lever/internal/task"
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
	dto := taskDTO(task, 0)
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
	wf := &state.Workflow{
		ID: "wf_9", Title: "流水线", Status: state.WorkflowStatusFailed,
		CreatedAt: started.Add(-time.Minute), UpdatedAt: finished,
		Nodes: []state.Node{{ID: "a", Type: state.NodeLLM}, {ID: "b", Type: state.NodeDispatch}},
	}
	runs := []*state.NodeRun{
		{RunID: "r1", WorkflowID: "wf_9", NodeID: "a", Status: state.NodeStatusSucceeded,
			StartedAt: &started, FinishedAt: &finished,
			Output: &state.Envelope{Status: "ok", Summary: "第一步完成",
				Data: map[string]any{"output": "中间结果", "reasoning": "思考A",
					"usage": `{"total_tokens":42}`}}},
		{RunID: "r2", WorkflowID: "wf_9", NodeID: "b", Status: state.NodeStatusFailed,
			StartedAt: &started, FinishedAt: &finished, ErrorCode: "timeout",
			Output: &state.Envelope{Status: "failed", Summary: "超时", NextHint: "缩小范围",
				Error: &state.ErrInfo{Code: "timeout", Message: "节点超时 timeout_ms=1000"},
				Data:  map[string]any{}}},
	}
	dto := workflowTaskDTO(wf, runs)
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
	wfDTO := workflowDTOWithRuns(wf, runs)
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
	preview, err := validateRecipe([]byte(`{"name":"x","nodes":[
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
		node, err := normalizeNode(json.RawMessage(raw), i)
		if err != nil {
			t.Fatal(err)
		}
		if node.Config["exposed"] != want[i] {
			t.Errorf("normalizeNode %d exposed = %v, want %v", i, node.Config["exposed"], want[i])
		}
	}
}

// GET /api/tasks must list submitted workflows (kind=workflow)
// alongside dispatch tasks, and GET /api/tasks/{workflow_id} must
// resolve its progress/output/failure.
func TestListTasksIncludesWorkflows(t *testing.T) {
	dir := t.TempDir()
	store, err := state.Open(dir+"/state.db", stubLogger{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	db, err := storage.Open(dir + "/state.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	wf := &state.Workflow{ID: "wf_list1", Title: "提交的工作流",
		Status: state.WorkflowStatusReady,
		Nodes:  []state.Node{{ID: "n1", Type: state.NodeLLM, Goal: "g"}}}
	if err := store.CreateWorkflow(wf); err != nil {
		t.Fatal(err)
	}
	svc := task.NewService(db, lease.New(db, time.Minute), nil, nil, nil, nil, task.Options{})
	if _, err := svc.Submit(task.SubmitRequest{Role: "researcher", Objective: "普通任务"}); err != nil {
		t.Fatal(err)
	}
	srv := &Server{store: store, dataDir: dir}
	srv.WithDeps(&Deps{Tasks: svc, Storage: db})

	rec := httptest.NewRecorder()
	srv.handleListTasks(rec, httptest.NewRequest("GET", "/api/tasks", nil))
	if rec.Code != 200 {
		t.Fatalf("list status %d body %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Tasks []map[string]any `json:"tasks"`
		Lease map[string]any   `json:"lease"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	kinds := map[string]map[string]any{}
	for _, it := range body.Tasks {
		kinds[it["kind"].(string)] = it
		for _, k := range []string{"workflow_id", "progress", "progress_label",
			"error", "error_code", "output", "started_at", "finished_at",
			"duration_ms", "tokens_used"} {
			if _, ok := it[k]; !ok {
				t.Errorf("item %v missing field %s", it["id"], k)
			}
		}
	}
	if kinds["workflow"] == nil || kinds["workflow"]["id"] != "wf_list1" {
		t.Fatalf("workflow missing from task list: %v", body.Tasks)
	}
	if kinds["task"] == nil {
		t.Fatalf("dispatch task missing: %v", body.Tasks)
	}
	if body.Lease["held"] != false {
		t.Errorf("lease = %v, want held=false", body.Lease)
	}

	req := httptest.NewRequest("GET", "/api/tasks/wf_list1", nil)
	req.SetPathValue("id", "wf_list1")
	rec = httptest.NewRecorder()
	srv.handleGetTask(rec, req)
	if rec.Code != 200 {
		t.Fatalf("workflow detail status %d body %s", rec.Code, rec.Body.String())
	}
	var detail map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"task", "result", "events", "reasoning", "content", "output"} {
		if _, ok := detail[k]; !ok {
			t.Errorf("workflow detail missing %s: %v", k, detail)
		}
	}
}
