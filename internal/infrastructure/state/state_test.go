package state_test

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"lever/internal/infrastructure/instancelock"
	"lever/internal/infrastructure/state"
	"lever/internal/kernel"
	"lever/internal/workflow/workflow"
)

func TestNodeTransitions(t *testing.T) {
	valid := [][2]kernel.NodeStatus{
		{kernel.NodeStatusPending, kernel.NodeStatusReady},
		{kernel.NodeStatusReady, kernel.NodeStatusRunning},
		{kernel.NodeStatusRunning, kernel.NodeStatusSucceeded},
		{kernel.NodeStatusRunning, kernel.NodeStatusFailed},
		{kernel.NodeStatusRunning, kernel.NodeStatusAwaitingApproval},
		{kernel.NodeStatusAwaitingApproval, kernel.NodeStatusReady},
		{kernel.NodeStatusAwaitingApproval, kernel.NodeStatusCancelled},
		{kernel.NodeStatusRunning, kernel.NodeStatusUnknown},
		{kernel.NodeStatusUnknown, kernel.NodeStatusFailed},
		{kernel.NodeStatusUnknown, kernel.NodeStatusCancelled},
		{kernel.NodeStatusUnknown, kernel.NodeStatusReady},
		{kernel.NodeStatusPending, kernel.NodeStatusSkipped},
		{kernel.NodeStatusRunning, kernel.NodeStatusRunning}, // identity
	}
	for _, tc := range valid {
		if !workflow.ValidNodeRunTransition(tc[0], tc[1]) {
			t.Errorf("want valid %s -> %s", tc[0], tc[1])
		}
	}
	invalid := [][2]kernel.NodeStatus{
		{kernel.NodeStatusPending, kernel.NodeStatusRunning},   // must pass ready
		{kernel.NodeStatusPending, kernel.NodeStatusSucceeded}, // no skipping execution
		{kernel.NodeStatusSucceeded, kernel.NodeStatusRunning}, // terminal
		{kernel.NodeStatusFailed, kernel.NodeStatusReady},      // terminal; retry = new attempt
		{kernel.NodeStatusCancelled, kernel.NodeStatusReady},
		{kernel.NodeStatusSkipped, kernel.NodeStatusRunning},
		{kernel.NodeStatusUnknown, kernel.NodeStatusSucceeded}, // no fabricated receipt
		{kernel.NodeStatusUnknown, kernel.NodeStatusRunning},   // no auto-rerun
		{kernel.NodeStatusReady, kernel.NodeStatusSucceeded},
		{kernel.NodeStatus("bogus"), kernel.NodeStatusReady},
		{kernel.NodeStatusReady, kernel.NodeStatus("bogus")},
	}
	for _, tc := range invalid {
		if workflow.ValidNodeRunTransition(tc[0], tc[1]) {
			t.Errorf("want invalid %s -> %s", tc[0], tc[1])
		}
	}
}

func TestWorkflowTransitions(t *testing.T) {
	valid := [][2]kernel.WorkflowStatus{
		{kernel.WorkflowStatusDraft, kernel.WorkflowStatusAwaitingApproval},
		{kernel.WorkflowStatusAwaitingApproval, kernel.WorkflowStatusReady},
		{kernel.WorkflowStatusReady, kernel.WorkflowStatusRunning},
		{kernel.WorkflowStatusRunning, kernel.WorkflowStatusPaused},
		{kernel.WorkflowStatusPaused, kernel.WorkflowStatusRunning},
		{kernel.WorkflowStatusRunning, kernel.WorkflowStatusCompleted},
		{kernel.WorkflowStatusRunning, kernel.WorkflowStatusFailed},
		{kernel.WorkflowStatusFailed, kernel.WorkflowStatusReady}, // explicit retry
	}
	for _, tc := range valid {
		if !workflow.ValidWorkflowRunTransition(tc[0], tc[1]) {
			t.Errorf("want valid %s -> %s", tc[0], tc[1])
		}
	}
	invalid := [][2]kernel.WorkflowStatus{
		{kernel.WorkflowStatusDraft, kernel.WorkflowStatusRunning},
		{kernel.WorkflowStatusDraft, kernel.WorkflowStatusCompleted},
		{kernel.WorkflowStatusCompleted, kernel.WorkflowStatusRunning},
		{kernel.WorkflowStatusCancelled, kernel.WorkflowStatusReady},
		{kernel.WorkflowStatusReady, kernel.WorkflowStatusCompleted},
		{kernel.WorkflowStatus("bogus"), kernel.WorkflowStatusReady},
	}
	for _, tc := range invalid {
		if workflow.ValidWorkflowRunTransition(tc[0], tc[1]) {
			t.Errorf("want invalid %s -> %s", tc[0], tc[1])
		}
	}
}

func openTemp(t *testing.T) *state.Store {
	t.Helper()
	s, err := state.Open(filepath.Join(t.TempDir(), "agent.db"), nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func sampleWorkflow(id string) *workflow.WorkflowRun {
	return &workflow.WorkflowRun{
		ID:    id,
		Title: "demo",
		Nodes: []workflow.Node{
			{ID: "n1", Type: kernel.NodeTool, Preset: "file_list", SideEffect: kernel.SideEffectReadOnly},
			{ID: "n2", Type: kernel.NodeLLM, Preset: "fast", DependsOn: []string{"n1"}},
		},
	}
}

func TestStoreWorkflowLifecycleAndIdempotency(t *testing.T) {
	s := openTemp(t)
	wf := sampleWorkflow("wf1")
	if err := s.CreateWorkflow(wf); err != nil {
		t.Fatalf("CreateWorkflow: %v", err)
	}
	if wf.Status != kernel.WorkflowStatusDraft {
		t.Fatalf("default status = %s, want draft", wf.Status)
	}
	// Idempotent replay of the same create.
	if err := s.CreateWorkflow(sampleWorkflow("wf1")); err != nil {
		t.Fatalf("idempotent CreateWorkflow: %v", err)
	}
	// Same id, different content: conflict.
	other := sampleWorkflow("wf1")
	other.Title = "changed"
	if err := s.CreateWorkflow(other); !errors.Is(err, state.ErrAlreadyExists) {
		t.Fatalf("conflicting create err = %v, want ErrAlreadyExists", err)
	}

	got, err := s.GetWorkflow("wf1")
	if err != nil || len(got.Nodes) != 2 || got.Nodes[1].DependsOn[0] != "n1" {
		t.Fatalf("GetWorkflow = %+v, %v", got, err)
	}
	if _, err := s.GetWorkflow("nope"); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("GetWorkflow missing err = %v", err)
	}

	// Illegal jump draft -> running is rejected; legal path works.
	if err := s.SetWorkflowStatus("wf1", kernel.WorkflowStatusRunning); !errors.Is(err, state.ErrInvalidTransition) {
		t.Fatalf("draft->running err = %v", err)
	}
	for _, st := range []kernel.WorkflowStatus{
		kernel.WorkflowStatusAwaitingApproval, kernel.WorkflowStatusReady,
		kernel.WorkflowStatusRunning, kernel.WorkflowStatusCompleted,
	} {
		if err := s.SetWorkflowStatus("wf1", st); err != nil {
			t.Fatalf("SetWorkflowStatus %s: %v", st, err)
		}
	}
	if err := s.SetWorkflowStatus("wf1", kernel.WorkflowStatusCompleted); err != nil {
		t.Fatalf("identity SetWorkflowStatus: %v", err)
	}
	list, err := s.ListWorkflows(10)
	if err != nil || len(list) != 1 {
		t.Fatalf("ListWorkflows = %v, %v", list, err)
	}
}

func TestNodeRunLifecycleAndIdempotency(t *testing.T) {
	s := openTemp(t)
	if err := s.CreateWorkflow(sampleWorkflow("wf1")); err != nil {
		t.Fatal(err)
	}
	run := &workflow.NodeRun{RunID: "r1", WorkflowID: "wf1", NodeID: "n1", InputHash: "h1"}
	if err := s.StartNodeRun(run); err != nil {
		t.Fatalf("StartNodeRun: %v", err)
	}
	if run.Status != kernel.NodeStatusRunning || run.Attempt != 1 || run.StartedAt == nil {
		t.Fatalf("defaults not applied: %+v", run)
	}
	// Replay same run / same attempt slot with same input: no-op.
	if err := s.StartNodeRun(&workflow.NodeRun{RunID: "r1", WorkflowID: "wf1", NodeID: "n1", InputHash: "h1"}); err != nil {
		t.Fatalf("idempotent StartNodeRun: %v", err)
	}
	// Same attempt slot, different input: conflict.
	if err := s.StartNodeRun(&workflow.NodeRun{RunID: "rX", WorkflowID: "wf1", NodeID: "n1", InputHash: "h2"}); !errors.Is(err, state.ErrAlreadyExists) {
		t.Fatalf("conflicting StartNodeRun err = %v", err)
	}
	// Unknown workflow.
	if err := s.StartNodeRun(&workflow.NodeRun{RunID: "r9", WorkflowID: "ghost", NodeID: "n1"}); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("StartNodeRun ghost wf err = %v", err)
	}

	env := &kernel.Envelope{Status: "ok", Summary: "done"}
	if err := s.FinishNodeRun("r1", kernel.NodeStatusSucceeded, env, ""); err != nil {
		t.Fatalf("FinishNodeRun: %v", err)
	}
	// Idempotent same finish; different finish rejected (terminal).
	if err := s.FinishNodeRun("r1", kernel.NodeStatusSucceeded, env, ""); err != nil {
		t.Fatalf("idempotent FinishNodeRun: %v", err)
	}
	if err := s.FinishNodeRun("r1", kernel.NodeStatusFailed, nil, "x"); !errors.Is(err, state.ErrInvalidTransition) {
		t.Fatalf("terminal re-finish err = %v", err)
	}
	if err := s.FinishNodeRun("ghost", kernel.NodeStatusFailed, nil, ""); !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("FinishNodeRun ghost err = %v", err)
	}

	runs, err := s.NodeRuns("wf1")
	if err != nil || len(runs) != 1 {
		t.Fatalf("NodeRuns = %v, %v", runs, err)
	}
	r := runs[0]
	if r.Status != kernel.NodeStatusSucceeded || r.SideEffectState != "committed" ||
		r.FinishedAt == nil || r.Output == nil || r.Output.Summary != "done" {
		t.Fatalf("stored run wrong: %+v", r)
	}
}

// TestRecoverRunningUnknown is the scheme 16.3 crash case: a run left in
// running at restart becomes unknown (never auto-rerun), its workflow is
// paused, and a human can then resolve unknown -> ready/failed/cancelled.
func TestRecoverRunningUnknown(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.db")
	s, err := state.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateWorkflow(sampleWorkflow("wf1")); err != nil {
		t.Fatal(err)
	}
	for _, st := range []kernel.WorkflowStatus{kernel.WorkflowStatusReady, kernel.WorkflowStatusRunning} {
		if err := s.SetWorkflowStatus("wf1", st); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.StartNodeRun(&workflow.NodeRun{RunID: "r1", WorkflowID: "wf1", NodeID: "n1", InputHash: "h"}); err != nil {
		t.Fatal(err)
	}
	if err := s.StartNodeRun(&workflow.NodeRun{RunID: "r2", WorkflowID: "wf1", NodeID: "n2", InputHash: "h"}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishNodeRun("r2", kernel.NodeStatusSucceeded, &kernel.Envelope{Status: "ok"}, ""); err != nil {
		t.Fatal(err)
	}
	s.Close() // simulate crash with r1 still running

	s2, err := state.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	n, err := s2.RecoverRunning()
	if err != nil || n != 1 {
		t.Fatalf("RecoverRunning = %d, %v; want 1", n, err)
	}
	// Second recovery is a no-op.
	if n, err := s2.RecoverRunning(); err != nil || n != 0 {
		t.Fatalf("second RecoverRunning = %d, %v; want 0", n, err)
	}
	runs, _ := s2.NodeRuns("wf1")
	byID := map[string]*workflow.NodeRun{}
	for _, r := range runs {
		byID[r.RunID] = r
	}
	if byID["r1"].Status != kernel.NodeStatusUnknown || byID["r1"].SideEffectState != "unknown" {
		t.Fatalf("r1 after recovery: %+v", byID["r1"])
	}
	if byID["r2"].Status != kernel.NodeStatusSucceeded {
		t.Fatalf("r2 must be untouched: %+v", byID["r2"])
	}
	wf, _ := s2.GetWorkflow("wf1")
	if wf.Status != kernel.WorkflowStatusPaused {
		t.Fatalf("workflow status = %s, want paused", wf.Status)
	}
	// Human resolution paths; unknown -> succeeded stays forbidden.
	if err := s2.FinishNodeRun("r1", kernel.NodeStatusSucceeded, nil, ""); !errors.Is(err, state.ErrInvalidTransition) {
		t.Fatalf("unknown->succeeded err = %v", err)
	}
	if err := s2.FinishNodeRun("r1", kernel.NodeStatusReady, nil, ""); err != nil {
		t.Fatalf("unknown->ready (verified, rerun): %v", err)
	}
	events, err := s2.Events("wf1", 100)
	if err != nil {
		t.Fatal(err)
	}
	foundUnknown := false
	for _, e := range events {
		if e["kind"] == "node_unknown" {
			foundUnknown = true
		}
	}
	if !foundUnknown {
		t.Fatalf("node_unknown event missing: %v", events)
	}
}

func TestEventsAppendAndLimit(t *testing.T) {
	s := openTemp(t)
	if err := s.CreateWorkflow(sampleWorkflow("wf1")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if err := s.AppendEvent("wf1", "n1", "note", strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AppendEvent("wf1", "", "", "x"); err == nil {
		t.Fatal("empty kind must error")
	}
	events, err := s.Events("wf1", 3)
	if err != nil || len(events) != 3 {
		t.Fatalf("Events limit = %v, %v", events, err)
	}
	// Most recent 3, chronological: details 2,3,4.
	for i, want := range []string{"2", "3", "4"} {
		if events[i]["detail"] != want {
			t.Fatalf("events[%d] = %v, want detail %s", i, events[i], want)
		}
	}
}

func TestInstanceLockDoubleAcquireAndStale(t *testing.T) {
	dir := t.TempDir()
	release, err := instancelock.Acquire(dir)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	// Second instance (same live pid in the file) must be refused.
	if _, err := instancelock.Acquire(dir); err == nil {
		t.Fatal("second acquire while held must fail")
	}
	release()
	release() // idempotent
	// After release, re-acquire works.
	release2, err := instancelock.Acquire(dir)
	if err != nil {
		t.Fatalf("re-acquire after release: %v", err)
	}
	release2()

	// Stale lock from a dead pid is reclaimed.
	lockPath := filepath.Join(dir, instancelock.FileName)
	if err := os.WriteFile(lockPath, []byte("999999\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	release3, err := instancelock.Acquire(dir)
	if err != nil {
		t.Fatalf("stale lock reclaim: %v", err)
	}
	release3()

	// Garbage lock content is treated as stale, not fatal.
	if err := os.WriteFile(lockPath, []byte("not-a-pid"), 0o600); err != nil {
		t.Fatal(err)
	}
	release4, err := instancelock.Acquire(dir)
	if err != nil {
		t.Fatalf("garbage lock reclaim: %v", err)
	}
	release4()
}

// TestStartNodeRunTerminalRowPersistsOutput: rows created directly in
// a terminal/suspended state (skipped, reconciled succeeded) must
// keep their envelope, finished_at and error_code; otherwise a
// restart restores the node without the output downstream needs.
func TestStartNodeRunTerminalRowPersistsOutput(t *testing.T) {
	s := openTemp(t)
	if err := s.CreateWorkflow(sampleWorkflow("wf1")); err != nil {
		t.Fatal(err)
	}
	if err := s.StartNodeRun(&workflow.NodeRun{
		RunID: "r9", WorkflowID: "wf1", NodeID: "n1", Attempt: 3,
		Status: kernel.NodeStatusSucceeded, InputHash: "h",
		Output:    &kernel.Envelope{Status: "ok", Summary: "摘要"},
		ErrorCode: "reconciled_prior_success", SideEffectState: "none",
	}); err != nil {
		t.Fatal(err)
	}
	runs, err := s.NodeRuns("wf1")
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs=%+v err=%v", runs, err)
	}
	r := runs[0]
	if r.Status != kernel.NodeStatusSucceeded || r.Output == nil ||
		r.Output.Summary != "摘要" || r.ErrorCode != "reconciled_prior_success" {
		t.Fatalf("terminal row lost fields: %+v output=%+v", r, r.Output)
	}
}
