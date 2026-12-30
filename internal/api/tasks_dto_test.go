package api

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	apptasks "lever/internal/app/tasks"
	"lever/internal/infrastructure/state"
	"lever/internal/infrastructure/storage"
	"lever/internal/kernel"
	"lever/internal/model/lease"
	"lever/internal/task/task"
	"lever/internal/workflow/workflow"
)

type testEventStore struct{ db *storage.DB }

func (a testEventStore) ListEvents(taskID string, limit int) ([]apptasks.Event, error) {
	rows, err := a.db.ListEvents(taskID, limit)
	if err != nil {
		return nil, err
	}
	out := make([]apptasks.Event, 0, len(rows))
	for _, r := range rows {
		out = append(out, apptasks.Event{
			ID: r.ID, TaskID: r.TaskID, WorkflowID: r.WorkflowID,
			Kind: r.Kind, Type: r.Type, Detail: r.Detail, At: r.At,
			Level: r.Level, Code: r.Code, Source: r.Source,
		})
	}
	return out, nil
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
	wf := &workflow.WorkflowRun{ID: "wf_list1", Title: "提交的工作流",
		Status: kernel.WorkflowStatusReady,
		Nodes:  []workflow.Node{{ID: "n1", Type: kernel.NodeLLM, Goal: "g"}}}
	if err := store.CreateWorkflow(wf); err != nil {
		t.Fatal(err)
	}
	svc := task.NewService(db, lease.New(db, time.Minute), nil, nil, nil, nil, task.Options{})
	if _, err := svc.Submit(task.SubmitRequest{Role: "researcher", Objective: "普通任务"}); err != nil {
		t.Fatal(err)
	}
	srv := &Server{dataDir: dir}
	srv.WithServices(&Services{Tasks: &apptasks.Service{
		Tasks: svc, Events: testEventStore{db}, Store: store,
	}})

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
