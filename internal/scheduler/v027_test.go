package scheduler

// v0.27 regression tests (review 01 P0-2/P1-3/P1-6/P1-8,
// review 02 P1-8 scheduler side).

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"lever/internal/acp"
	"lever/internal/state"
	"lever/internal/storage"
	"lever/internal/task"
)

// P1-3: binding-only dependency (no depends_on, no edge) orders
// execution; unknown binding target is rejected at Submit.
func TestBindingRefsBecomeDependencies(t *testing.T) {
	store := newFakeStore()
	exec := &fakeExecutor{}
	s := newWithStore(store, exec, nil, nil, nil)
	runScheduler(t, s)
	b := llmNode("b")
	b.Inputs = map[string]any{"prompt": "use {{a.output}}"}
	a := llmNode("a")
	if err := s.Submit(&state.Workflow{ID: "wf-bind", Nodes: []state.Node{b, a}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "workflow completed", func() bool {
		return store.wfStatus("wf-bind") == state.WorkflowStatusCompleted
	})
	calls := exec.calls()
	if len(calls) != 2 || calls[0] != "wf-bind/a" || calls[1] != "wf-bind/b" {
		t.Fatalf("order = %v, want a before b", calls)
	}
	bad := llmNode("x")
	bad.Inputs = map[string]any{"prompt": "{{ghost.output}}"}
	if err := s.Submit(&state.Workflow{ID: "wf-bad", Nodes: []state.Node{bad}}); err == nil {
		t.Fatal("unknown binding target must be rejected at submit")
	}
}

// P1-8: a timer node in one workflow must not block another
// workflow's nodes for its whole wait.
func TestTimerNodeDoesNotBlockOtherWorkflows(t *testing.T) {
	store := newFakeStore()
	var mu sync.Mutex
	doneAt := map[string]time.Time{}
	exec := &fakeExecutor{fn: func(ctx context.Context, wf *state.Workflow, n state.Node, up map[string]*state.Envelope) (*state.Envelope, error) {
		if n.Type == state.NodeTimer {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(600 * time.Millisecond):
			}
		}
		mu.Lock()
		doneAt[wf.ID+"/"+n.ID] = time.Now()
		mu.Unlock()
		return &state.Envelope{Status: "ok", Summary: "did " + n.ID}, nil
	}}
	s := newWithStore(store, exec, nil, nil, nil)
	runScheduler(t, s)
	timer := state.Node{ID: "wait", Type: state.NodeTimer, Preset: "delay", SideEffect: state.SideEffectReadOnly}
	if err := s.Submit(&state.Workflow{ID: "wf-timer", Nodes: []state.Node{timer}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Submit(&state.Workflow{ID: "wf-fast", Nodes: []state.Node{llmNode("fast")}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "fast workflow completed while timer waits", func() bool {
		return store.wfStatus("wf-fast") == state.WorkflowStatusCompleted &&
			store.wfStatus("wf-timer") != state.WorkflowStatusCompleted
	})
	waitFor(t, "timer workflow eventually completes", func() bool {
		return store.wfStatus("wf-timer") == state.WorkflowStatusCompleted
	})
	mu.Lock()
	defer mu.Unlock()
	if !doneAt["wf-fast/fast"].Before(doneAt["wf-timer/wait"]) {
		t.Fatalf("fast finished %v, timer %v — timer blocked the queue",
			doneAt["wf-fast/fast"], doneAt["wf-timer/wait"])
	}
}

// 02 P1-8: approval binds content; changing upstream output after
// approval re-suspends instead of executing, and approval is
// consumed by one dispatch.
func TestApprovalHashBindingAndOneTimeConsume(t *testing.T) {
	store := newFakeStore()
	var mu sync.Mutex
	bRuns := 0
	exec := &fakeExecutor{fn: func(ctx context.Context, wf *state.Workflow, n state.Node, up map[string]*state.Envelope) (*state.Envelope, error) {
		if n.ID == "b" {
			mu.Lock()
			bRuns++
			mu.Unlock()
			if approved, _ := n.Config["approved"].(bool); !approved {
				return &state.Envelope{Status: "needs_approval", Summary: "card"}, nil
			}
		}
		return &state.Envelope{Status: "ok", Summary: "did " + n.ID}, nil
	}}
	gateOpen := true
	s := newWithStore(store, exec, nil, nil, nil,
		WithAdmissionGate(func() (bool, string) { return gateOpen, "test gate" }))
	runScheduler(t, s)
	if err := s.Submit(&state.Workflow{ID: "wf-appr", Nodes: []state.Node{
		llmNode("a"), llmNode("b", "a"),
	}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "b awaiting approval", func() bool {
		return len(s.PendingApprovals()) == 1
	})
	// Hold dispatch, approve, then change the approved content.
	s.mu.Lock()
	gateOpen = false
	s.mu.Unlock()
	if err := s.Approve("wf-appr", "b", true); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.wfs["wf-appr"].nodes["a"].output = &state.Envelope{Status: "ok", Summary: "TAMPERED"}
	gateOpen = true
	s.mu.Unlock()
	s.signal()
	// Must re-suspend, not execute b with tampered input.
	waitFor(t, "b re-suspended after content change", func() bool {
		return len(s.PendingApprovals()) == 1
	})
	mu.Lock()
	runs := bRuns
	mu.Unlock()
	if runs != 1 {
		t.Fatalf("b executed %d times, want 1 (only the pre-approval attempt)", runs)
	}
	if err := s.Approve("wf-appr", "b", true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "workflow completed after fresh approval", func() bool {
		return store.wfStatus("wf-appr") == state.WorkflowStatusCompleted
	})
	s.mu.Lock()
	approved := s.wfs["wf-appr"].nodes["b"].approved
	s.mu.Unlock()
	if approved {
		t.Fatal("approval must be consumed after dispatch")
	}
}

// P0-2 scheduler side: zombie model node pauses its workflow as
// unknown and blocks other model nodes until it returns, while
// non-model nodes proceed.
func TestZombieBlocksModelDispatch(t *testing.T) {
	store := newFakeStore()
	release := make(chan struct{})
	exec := &fakeExecutor{fn: func(ctx context.Context, wf *state.Workflow, n state.Node, up map[string]*state.Envelope) (*state.Envelope, error) {
		if n.ID == "hang" {
			<-release // ignores ctx: zombie
		}
		return &state.Envelope{Status: "ok", Summary: "did " + n.ID}, nil
	}}
	s := newWithStore(store, exec, nil, nil, nil, WithCancelGrace(50*time.Millisecond))
	runScheduler(t, s)
	hang := llmNode("hang")
	hang.TimeoutMs = 50
	if err := s.Submit(&state.Workflow{ID: "wf-zombie", Nodes: []state.Node{hang}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "zombie workflow paused unknown", func() bool {
		return store.wfStatus("wf-zombie") == state.WorkflowStatusPaused
	})
	tpl := state.Node{ID: "tpl", Type: state.NodeTemplate, Preset: "render", SideEffect: state.SideEffectReadOnly}
	if err := s.Submit(&state.Workflow{ID: "wf-other", Nodes: []state.Node{tpl, llmNode("model", "tpl")}}); err != nil {
		t.Fatal(err)
	}
	// Non-model node runs; model node must not start.
	waitFor(t, "template ran", func() bool {
		for _, c := range exec.calls() {
			if c == "wf-other/tpl" {
				return true
			}
		}
		return false
	})
	time.Sleep(250 * time.Millisecond)
	for _, c := range exec.calls() {
		if c == "wf-other/model" {
			t.Fatal("model node dispatched while zombie executor still running")
		}
	}
	close(release)
	waitFor(t, "other workflow completes after zombie returns", func() bool {
		return store.wfStatus("wf-other") == state.WorkflowStatusCompleted
	})
}

// P1-6: write-capable roles never auto-retry a transient/empty
// ACP result; read-only roles still retry once.
func TestACPNoRetryForWriteRoles(t *testing.T) {
	for _, role := range []string{"writer", "coder", "operator"} {
		calls := 0
		exec := &ACPExecutor{AutoMaxLevel: 3, retryDelay: time.Millisecond}
		exec.runTask = func(ctx context.Context, cwd, prompt string) (*acp.Result, error) {
			calls++
			return nil, &acp.Error{Code: "dsh_exit", Message: "exited after writing"}
		}
		env, err := exec.Execute(context.Background(),
			&storage.Task{ID: "t", Role: role, Objective: "x", Approved: true},
			task.DefaultRoles()[role])
		if err != nil || calls != 1 || env.Status != task.EnvelopeFailed {
			t.Fatalf("%s: calls=%d env=%+v err=%v, want 1 call failed", role, calls, env, err)
		}
		if !strings.Contains(env.Summary, "dsh_exit") && env.Data["error_code"] != "dsh_exit" {
			t.Fatalf("%s: failure must keep cause: %+v", role, env)
		}
	}
	// Empty output, writer: also no retry.
	calls := 0
	exec := &ACPExecutor{AutoMaxLevel: 3, retryDelay: time.Millisecond}
	exec.runTask = func(ctx context.Context, cwd, prompt string) (*acp.Result, error) {
		calls++
		return &acp.Result{Text: ""}, nil
	}
	env, _ := exec.Execute(context.Background(),
		&storage.Task{ID: "t", Role: "writer", Objective: "x", Approved: true},
		task.DefaultRoles()["writer"])
	if calls != 1 || env.Status != task.EnvelopeFailed {
		t.Fatalf("writer empty: calls=%d env=%+v", calls, env)
	}
}
