package compose

import (
	"context"
	"testing"

	"lever/internal/infrastructure/config"
	"lever/internal/kernel"
	"lever/internal/policy/approval"
	"lever/internal/workflow/workflow"
)

// ADR-0008 approval chain at the outer node gate, end to end:
// request -> policy check -> card -> human approval -> execute
// with the pinned parameters; parameters substituted after
// approval refuse execution and card again instead of running.
func TestNodeApprovalChainHashPinned(t *testing.T) {
	runs := 0
	app := &App{
		cfg: config.Default(), dataDir: t.TempDir(), workspace: t.TempDir(),
		approvals: approval.NewEngine(nil),
		executor: &workflow.Executor{MaxParallel: 1,
			Handlers: map[workflow.NodeType]workflow.NodeHandler{
				workflow.NodeCode: func(ctx context.Context, n workflow.Node,
					inputs map[string]any) (*workflow.Envelope, error) {
					runs++
					return workflow.OKEnvelope("ran", nil, nil), nil
				},
			}},
	}
	exec := app.newNodeExecutor()
	node := func(code string, approved bool) workflow.Node {
		cfg := map[string]any{"code": code}
		if approved {
			cfg["approved"] = true
		}
		return workflow.Node{ID: "c1", Type: kernel.NodeCode, Preset: "python",
			SideEffect: kernel.SideEffectExternal, Config: cfg,
			Inputs: map[string]any{}}
	}
	wf := &workflow.WorkflowRun{ID: "wf1", Nodes: []workflow.Node{node("print(1)", false)}}
	run := func(n workflow.Node) *kernel.Envelope {
		env, err := exec.Execute(context.Background(), wf, n, nil)
		if err != nil {
			t.Fatal(err)
		}
		return env
	}
	approvePending := func() {
		pending, err := app.approvals.Pending()
		if err != nil || len(pending) != 1 {
			t.Fatalf("pending=%v err=%v, want exactly one card", pending, err)
		}
		if pending[0].ContentHash == "" {
			t.Fatal("card carries no content hash pin")
		}
		if _, err := app.approvals.Decide(pending[0].ID, true, "ui", ""); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Unapproved risk node: policy cards it, handler never runs.
	if env := run(node("print(1)", false)); env.Status != kernel.EnvelopeNeedsApproval || runs != 0 {
		t.Fatalf("unapproved: env=%+v runs=%d", env, runs)
	}
	// 2. Approved with the exact pinned parameters: executes.
	approvePending()
	if env := run(node("print(1)", true)); env.Status != kernel.EnvelopeOK || runs != 1 {
		t.Fatalf("approved exact: env=%+v runs=%d", env, runs)
	}
	// 3. Approved flag but substituted code: hash mismatch refuses
	// execution and cards again.
	if env := run(node("print(2)", true)); env.Status != kernel.EnvelopeNeedsApproval || runs != 1 {
		t.Fatalf("approved substituted: env=%+v runs=%d, want re-card without running", env, runs)
	}
	// 4. The new card approves the new parameters: executes.
	approvePending()
	if env := run(node("print(2)", true)); env.Status != kernel.EnvelopeOK || runs != 2 {
		t.Fatalf("re-approved exact: env=%+v runs=%d", env, runs)
	}
}
