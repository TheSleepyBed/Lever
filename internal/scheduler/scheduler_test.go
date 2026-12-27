package scheduler

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"private-agent/internal/obs"
	"private-agent/internal/state"
)

// fakeStore is an in-memory storeIface that also enforces the state
// machines, so illegal transitions by the scheduler fail the test.
type fakeStore struct {
	mu        sync.Mutex
	workflows map[string]*state.Workflow
	runs      map[string]*state.NodeRun
	events    []string
}

func newFakeStore() *fakeStore {
	return &fakeStore{workflows: map[string]*state.Workflow{}, runs: map[string]*state.NodeRun{}}
}

func (f *fakeStore) CreateWorkflow(w *state.Workflow) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, dup := f.workflows[w.ID]; dup {
		return fmt.Errorf("duplicate workflow %s", w.ID)
	}
	cp := *w
	f.workflows[w.ID] = &cp
	return nil
}

func (f *fakeStore) ListWorkflows(limit int) ([]*state.Workflow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []*state.Workflow{}
	for _, w := range f.workflows {
		cp := *w
		out = append(out, &cp)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (f *fakeStore) SetWorkflowStatus(id string, s state.WorkflowStatus) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	w, ok := f.workflows[id]
	if !ok {
		return fmt.Errorf("unknown workflow %s", id)
	}
	if !state.ValidWorkflowTransition(w.Status, s) {
		return fmt.Errorf("illegal workflow transition %s -> %s", w.Status, s)
	}
	w.Status = s
	return nil
}

func (f *fakeStore) StartNodeRun(r *state.NodeRun) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, dup := f.runs[r.RunID]; dup {
		return fmt.Errorf("duplicate run %s", r.RunID)
	}
	cp := *r
	f.runs[r.RunID] = &cp
	return nil
}

func (f *fakeStore) FinishNodeRun(runID string, s state.NodeStatus, out *state.Envelope, errCode string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.runs[runID]
	if !ok {
		return fmt.Errorf("unknown run %s", runID)
	}
	if !state.ValidNodeTransition(r.Status, s) {
		return fmt.Errorf("illegal node transition %s -> %s", r.Status, s)
	}
	r.Status = s
	r.Output = out
	r.ErrorCode = errCode
	now := time.Now()
	r.FinishedAt = &now
	return nil
}

func (f *fakeStore) NodeRuns(workflowID string) ([]*state.NodeRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []*state.NodeRun{}
	for _, r := range f.runs {
		if r.WorkflowID == workflowID {
			cp := *r
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (f *fakeStore) AppendEvent(workflowID, nodeID, kind, detail string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, workflowID+"/"+nodeID+"/"+kind)
	return nil
}

func (f *fakeStore) wfStatus(id string) state.WorkflowStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	if w, ok := f.workflows[id]; ok {
		return w.Status
	}
	return ""
}

func (f *fakeStore) runFor(workflowID, nodeID string) *state.NodeRun {
	f.mu.Lock()
	defer f.mu.Unlock()
	var best *state.NodeRun
	for _, r := range f.runs {
		if r.WorkflowID == workflowID && r.NodeID == nodeID {
			if best == nil || r.Attempt >= best.Attempt {
				cp := *r
				best = &cp
			}
		}
	}
	return best
}

// fakeExecutor records call order and delegates to fn.
type fakeExecutor struct {
	mu    sync.Mutex
	order []string
	fn    func(ctx context.Context, wf *state.Workflow, n state.Node, upstream map[string]*state.Envelope) (*state.Envelope, error)
}

func (e *fakeExecutor) Execute(ctx context.Context, wf *state.Workflow, n state.Node, upstream map[string]*state.Envelope) (*state.Envelope, error) {
	e.mu.Lock()
	e.order = append(e.order, wf.ID+"/"+n.ID)
	e.mu.Unlock()
	if e.fn != nil {
		return e.fn(ctx, wf, n, upstream)
	}
	return &state.Envelope{Status: "ok", Summary: "did " + n.ID}, nil
}

func (e *fakeExecutor) calls() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.order...)
}

func runScheduler(t *testing.T, s *Scheduler) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("scheduler Run did not stop after cancel")
		}
	})
	return cancel
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func llmNode(id string, deps ...string) state.Node {
	return state.Node{ID: id, Type: state.NodeLLM, Preset: "fast", DependsOn: deps, SideEffect: state.SideEffectReadOnly}
}

func TestDependencyChainOrder(t *testing.T) {
	store := newFakeStore()
	var upstreamForC map[string]*state.Envelope
	exec := &fakeExecutor{fn: func(ctx context.Context, wf *state.Workflow, n state.Node, upstream map[string]*state.Envelope) (*state.Envelope, error) {
		if n.ID == "c" {
			upstreamForC = upstream
		}
		return &state.Envelope{Status: "ok", Summary: "did " + n.ID}, nil
	}}
	s := newWithStore(store, exec, nil, obs.NewMetrics(), obs.NewBus())
	// Nodes deliberately listed out of dependency order.
	wf := &state.Workflow{ID: "wf1", Title: "chain", Nodes: []state.Node{
		llmNode("c", "b"), llmNode("a"), llmNode("b", "a"),
	}}
	if err := s.Submit(wf); err != nil {
		t.Fatal(err)
	}
	runScheduler(t, s)
	waitFor(t, "workflow completed", func() bool { return store.wfStatus("wf1") == state.WorkflowStatusCompleted })

	want := []string{"wf1/a", "wf1/b", "wf1/c"}
	got := exec.calls()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("execution order = %v, want %v", got, want)
	}
	if upstreamForC["a"] == nil || upstreamForC["b"] == nil {
		t.Fatalf("upstream for c missing a/b: %v", upstreamForC)
	}
	for _, id := range []string{"a", "b", "c"} {
		if r := store.runFor("wf1", id); r == nil || r.Status != state.NodeStatusSucceeded {
			t.Fatalf("run for %s = %+v, want succeeded", id, r)
		}
	}
	if s.QueueDepth() != 0 {
		t.Fatalf("QueueDepth = %d, want 0", s.QueueDepth())
	}
}

func TestApprovalSuspendsOnlyOwnWorkflow(t *testing.T) {
	store := newFakeStore()
	exec := &fakeExecutor{}
	s := newWithStore(store, exec, nil, obs.NewMetrics(), obs.NewBus())
	wf1 := &state.Workflow{ID: "wf1", Title: "needs approval", Nodes: []state.Node{
		{ID: "gate", Type: state.NodeApproval, Preset: "确认写入"},
		llmNode("x", "gate"),
	}}
	wf2 := &state.Workflow{ID: "wf2", Title: "independent", Nodes: []state.Node{llmNode("y")}}
	if err := s.Submit(wf1); err != nil {
		t.Fatal(err)
	}
	if err := s.Submit(wf2); err != nil {
		t.Fatal(err)
	}
	runScheduler(t, s)

	// wf2 must finish while wf1 is parked on approval.
	waitFor(t, "wf2 completed while wf1 awaits approval", func() bool {
		return store.wfStatus("wf2") == state.WorkflowStatusCompleted &&
			store.wfStatus("wf1") == state.WorkflowStatusAwaitingApproval
	})
	pending := s.PendingApprovals()
	if len(pending) != 1 || pending[0]["workflow_id"] != "wf1" || pending[0]["node_id"] != "gate" || pending[0]["kind"] != "approval" {
		t.Fatalf("PendingApprovals = %v", pending)
	}
	for _, c := range exec.calls() {
		if c == "wf1/x" {
			t.Fatal("wf1/x executed before approval")
		}
	}
	if err := s.Approve("wf1", "gate", true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "wf1 completed after approval", func() bool {
		return store.wfStatus("wf1") == state.WorkflowStatusCompleted
	})
	if len(s.PendingApprovals()) != 0 {
		t.Fatalf("pending approvals after completion: %v", s.PendingApprovals())
	}
}

func TestApprovalRejectedCancelsWorkflow(t *testing.T) {
	store := newFakeStore()
	exec := &fakeExecutor{}
	s := newWithStore(store, exec, nil, nil, nil)
	wf := &state.Workflow{ID: "wf1", Nodes: []state.Node{
		{ID: "gate", Type: state.NodeApproval},
		llmNode("x", "gate"),
	}}
	if err := s.Submit(wf); err != nil {
		t.Fatal(err)
	}
	runScheduler(t, s)
	waitFor(t, "awaiting approval", func() bool { return len(s.PendingApprovals()) == 1 })
	if err := s.Approve("wf1", "gate", false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "workflow cancelled", func() bool { return store.wfStatus("wf1") == state.WorkflowStatusCancelled })
	if len(exec.calls()) != 0 {
		t.Fatalf("executor called despite rejection: %v", exec.calls())
	}
	if err := s.Approve("wf1", "gate", true); err == nil {
		t.Fatal("Approve on resolved node should error")
	}
}

func TestExecutorAwaitingApprovalReexecutesApproved(t *testing.T) {
	store := newFakeStore()
	exec := &fakeExecutor{fn: func(ctx context.Context, wf *state.Workflow, n state.Node, upstream map[string]*state.Envelope) (*state.Envelope, error) {
		if n.Config["approved"] == true {
			return &state.Envelope{Status: "ok", Summary: "written"}, nil
		}
		return &state.Envelope{Status: "awaiting_approval", Summary: "write file a.txt?"}, nil
	}}
	s := newWithStore(store, exec, nil, nil, nil)
	wf := &state.Workflow{ID: "wf1", Nodes: []state.Node{
		{ID: "w", Type: state.NodeTool, Preset: "file_write", SideEffect: state.SideEffectWrite},
	}}
	if err := s.Submit(wf); err != nil {
		t.Fatal(err)
	}
	runScheduler(t, s)
	waitFor(t, "pending approval", func() bool { return len(s.PendingApprovals()) == 1 })
	if err := s.Approve("wf1", "w", true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "completed", func() bool { return store.wfStatus("wf1") == state.WorkflowStatusCompleted })
	if got := len(exec.calls()); got != 2 {
		t.Fatalf("executor calls = %d, want 2 (suspend + approved re-run)", got)
	}
}

func TestNodeTimeoutFailsAndSkipsDownstream(t *testing.T) {
	store := newFakeStore()
	exec := &fakeExecutor{fn: func(ctx context.Context, wf *state.Workflow, n state.Node, upstream map[string]*state.Envelope) (*state.Envelope, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	s := newWithStore(store, exec, nil, nil, nil)
	slow := llmNode("slow")
	slow.TimeoutMs = 50
	wf := &state.Workflow{ID: "wf1", Nodes: []state.Node{slow, llmNode("after", "slow")}}
	if err := s.Submit(wf); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	runScheduler(t, s)
	waitFor(t, "workflow failed", func() bool { return store.wfStatus("wf1") == state.WorkflowStatusFailed })
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("timeout took %v, want prompt failure", elapsed)
	}
	if r := store.runFor("wf1", "slow"); r == nil || r.Status != state.NodeStatusFailed || r.ErrorCode != "timeout" {
		t.Fatalf("slow run = %+v, want failed/timeout", r)
	}
	if r := store.runFor("wf1", "after"); r == nil || r.Status != state.NodeStatusSkipped {
		t.Fatalf("downstream run = %+v, want skipped", r)
	}
}

func TestExecutorErrorFailsWorkflow(t *testing.T) {
	store := newFakeStore()
	exec := &fakeExecutor{fn: func(ctx context.Context, wf *state.Workflow, n state.Node, upstream map[string]*state.Envelope) (*state.Envelope, error) {
		return nil, errors.New("boom")
	}}
	s := newWithStore(store, exec, nil, nil, nil)
	if err := s.Submit(&state.Workflow{ID: "wf1", Nodes: []state.Node{llmNode("a"), llmNode("b", "a")}}); err != nil {
		t.Fatal(err)
	}
	runScheduler(t, s)
	waitFor(t, "workflow failed", func() bool { return store.wfStatus("wf1") == state.WorkflowStatusFailed })
	if r := store.runFor("wf1", "a"); r == nil || r.ErrorCode != "executor_error" {
		t.Fatalf("run a = %+v", r)
	}
}

func TestAdmissionControlPausesDispatch(t *testing.T) {
	store := newFakeStore()
	exec := &fakeExecutor{}
	// 1-byte limit: any real process RSS exceeds it.
	s := newWithStore(store, exec, nil, obs.NewMetrics(), obs.NewBus(), WithMemoryLimitBytes(1))
	if err := s.Submit(&state.Workflow{ID: "wf1", Nodes: []state.Node{llmNode("a")}}); err != nil {
		t.Fatal(err)
	}
	runScheduler(t, s)
	time.Sleep(350 * time.Millisecond)
	if len(exec.calls()) != 0 {
		t.Fatalf("dispatched despite admission limit: %v", exec.calls())
	}
	if st := store.wfStatus("wf1"); st == state.WorkflowStatusFailed {
		t.Fatal("admission block must pause, not fail, the workflow")
	}
	s.SetMemoryLimitBytes(0)
	waitFor(t, "completed after limit lifted", func() bool {
		return store.wfStatus("wf1") == state.WorkflowStatusCompleted
	})
}

func TestHeartbeatPublishedWhileNodeRuns(t *testing.T) {
	store := newFakeStore()
	bus := obs.NewBus()
	events := bus.Subscribe()
	exec := &fakeExecutor{fn: func(ctx context.Context, wf *state.Workflow, n state.Node, upstream map[string]*state.Envelope) (*state.Envelope, error) {
		select {
		case <-time.After(180 * time.Millisecond):
			return &state.Envelope{Status: "ok", Summary: "done"}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}
	s := newWithStore(store, exec, nil, nil, bus, WithHeartbeatInterval(20*time.Millisecond))
	if err := s.Submit(&state.Workflow{ID: "wf1", Nodes: []state.Node{llmNode("a")}}); err != nil {
		t.Fatal(err)
	}
	runScheduler(t, s)
	heartbeats := 0
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-events:
			if ev.Type == "node_heartbeat" && ev.WorkflowID == "wf1" && ev.NodeID == "a" {
				heartbeats++
			}
			if ev.Type == "workflow_completed" {
				if heartbeats == 0 {
					t.Fatal("no heartbeat events during long node")
				}
				return
			}
		case <-deadline:
			t.Fatalf("timed out; heartbeats=%d", heartbeats)
		}
	}
}

func TestSubmitValidation(t *testing.T) {
	s := newWithStore(newFakeStore(), &fakeExecutor{}, nil, nil, nil)
	cases := map[string]*state.Workflow{
		"empty":        {ID: "e"},
		"duplicate id": {ID: "d", Nodes: []state.Node{llmNode("a"), llmNode("a")}},
		"unknown dep":  {ID: "u", Nodes: []state.Node{llmNode("a", "ghost")}},
		"cycle":        {ID: "c", Nodes: []state.Node{llmNode("a", "b"), llmNode("b", "a")}},
		"self dep":     {ID: "s", Nodes: []state.Node{llmNode("a", "a")}},
		"terminal":     {ID: "t", Status: state.WorkflowStatusCompleted, Nodes: []state.Node{llmNode("a")}},
	}
	for name, wf := range cases {
		if err := s.Submit(wf); err == nil {
			t.Errorf("%s: Submit succeeded, want error", name)
		}
	}
}

func TestRecoveryResumesReadyWorkflow(t *testing.T) {
	store := newFakeStore()
	// Simulate a previous daemon that finished node a, then died.
	wf := &state.Workflow{ID: "wf1", Title: "resumed", Status: state.WorkflowStatusRunning,
		Nodes: []state.Node{llmNode("a"), llmNode("b", "a")}, CreatedAt: time.Now()}
	if err := store.CreateWorkflow(wf); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := store.StartNodeRun(&state.NodeRun{RunID: "r1", WorkflowID: "wf1", NodeID: "a",
		Attempt: 1, Status: state.NodeStatusRunning, StartedAt: &now}); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishNodeRun("r1", state.NodeStatusSucceeded,
		&state.Envelope{Status: "ok", Summary: "did a"}, ""); err != nil {
		t.Fatal(err)
	}
	exec := &fakeExecutor{}
	s := newWithStore(store, exec, nil, nil, nil)
	runScheduler(t, s)
	waitFor(t, "resumed workflow completed", func() bool {
		return store.wfStatus("wf1") == state.WorkflowStatusCompleted
	})
	if got := exec.calls(); fmt.Sprint(got) != "[wf1/b]" {
		t.Fatalf("executor calls = %v, want only wf1/b (a already succeeded)", got)
	}
}

// TestRecoveryUnknownWithPriorSuccessAndDownstreamApproval is the
// restart case: llm attempt 1 succeeded, a later attempt was left
// unknown by a kill, and the downstream save_candidate already sits
// in awaiting_approval on the strength of attempt 1's output. The
// read-only llm must be reconciled to its succeeded attempt instead
// of generating a second (unknown_review) approval next to the
// downstream L2 approval, and the workflow must not pause.
func TestRecoveryUnknownWithPriorSuccessAndDownstreamApproval(t *testing.T) {
	store := newFakeStore()
	save := state.Node{ID: "save_candidate", Type: state.NodeKnowledge,
		Preset: "write_candidate", DependsOn: []string{"llm"},
		SideEffect: state.SideEffectWrite}
	wf := &state.Workflow{ID: "wf1", Title: "digest",
		Status:    state.WorkflowStatusAwaitingApproval,
		Nodes:     []state.Node{llmNode("llm"), save},
		CreatedAt: time.Now()}
	if err := store.CreateWorkflow(wf); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	runs := []*state.NodeRun{
		{RunID: "r1", WorkflowID: "wf1", NodeID: "llm", Attempt: 1,
			Status: state.NodeStatusSucceeded, StartedAt: &now,
			Output: &state.Envelope{Status: "ok", Summary: "摘要"}},
		{RunID: "r2", WorkflowID: "wf1", NodeID: "llm", Attempt: 2,
			Status: state.NodeStatusUnknown, StartedAt: &now},
		{RunID: "r3", WorkflowID: "wf1", NodeID: "save_candidate", Attempt: 1,
			Status: state.NodeStatusAwaitingApproval, StartedAt: &now,
			Output: &state.Envelope{Status: "needs_approval", Summary: "L2"}},
	}
	for _, r := range runs {
		if err := store.StartNodeRun(r); err != nil {
			t.Fatal(err)
		}
	}
	exec := &fakeExecutor{}
	s := newWithStore(store, exec, nil, nil, nil)
	runScheduler(t, s)
	waitFor(t, "only downstream approval pending", func() bool {
		p := s.PendingApprovals()
		return len(p) == 1 && p[0]["node_id"] == "save_candidate" &&
			p[0]["kind"] == "approval"
	})
	if got := store.wfStatus("wf1"); got == state.WorkflowStatusPaused {
		t.Fatalf("workflow paused on reconciled unknown, status=%s", got)
	}
	if calls := exec.calls(); len(calls) != 0 {
		t.Fatalf("executor re-ran nodes after recovery: %v", calls)
	}
	// The persisted latest llm run must agree (canvas reads node_runs):
	// no stale unknown as the latest attempt.
	if latest := store.runFor("wf1", "llm"); latest == nil ||
		latest.Status != state.NodeStatusSucceeded {
		t.Fatalf("latest llm run = %+v, want succeeded", latest)
	}
}

// failFinishStore fails FinishNodeRun for one target status, simulating
// a persistence error (or a row already moved to unknown by a stray
// live recovery pass) at the moment a node succeeds.
type failFinishStore struct {
	*fakeStore
	failStatus state.NodeStatus
}

func (f *failFinishStore) FinishNodeRun(runID string, s state.NodeStatus,
	out *state.Envelope, errCode string) error {
	if s == f.failStatus {
		return errors.New("simulated finish persist failure")
	}
	return f.fakeStore.FinishNodeRun(runID, s, out, errCode)
}

// TestFinishPersistFailureDoesNotAdvanceDownstream: if the succeeded
// receipt cannot be persisted, the node must not advance in memory
// either — otherwise downstream creates its approval, and after a
// restart the node resurrects as unknown next to that approval
// (two pending approvals for one chain).
func TestFinishPersistFailureDoesNotAdvanceDownstream(t *testing.T) {
	store := &failFinishStore{fakeStore: newFakeStore(),
		failStatus: state.NodeStatusSucceeded}
	exec := &fakeExecutor{}
	s := newWithStore(store, exec, nil, nil, nil)
	runScheduler(t, s)
	wf := &state.Workflow{ID: "wf1", Title: "chain",
		Nodes: []state.Node{llmNode("llm"), llmNode("save_candidate", "llm")}}
	if err := s.Submit(wf); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "llm unknown_review pending", func() bool {
		p := s.PendingApprovals()
		return len(p) == 1 && p[0]["node_id"] == "llm" &&
			p[0]["kind"] == "unknown_review"
	})
	// Give the scheduler a chance to (incorrectly) dispatch downstream.
	time.Sleep(150 * time.Millisecond)
	for _, c := range exec.calls() {
		if c == "wf1/save_candidate" {
			t.Fatalf("downstream executed despite unpersisted success: %v", exec.calls())
		}
	}
}
