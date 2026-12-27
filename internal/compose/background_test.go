package compose

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"private-agent/internal/obs"
	"private-agent/internal/state"
	"private-agent/internal/watchdog"
)

// TestHealRecoveryCheckDoesNotMarkRunningUnknown: the watchdog
// recovery_check heal must never run crash recovery against a live
// daemon — it would mark the in-flight node unknown, its succeeded
// receipt would then be rejected, downstream would still create its
// approval, and after restart the node would resurrect as an
// unknown_review beside that approval (two pending approvals).
func TestHealRecoveryCheckDoesNotMarkRunningUnknown(t *testing.T) {
	dir := t.TempDir()
	log, err := obs.NewLogger(filepath.Join(dir, "agent.log"), 1<<20, 1)
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(filepath.Join(dir, "state.db"), log)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	wf := &state.Workflow{ID: "wf1", Title: "digest",
		Status: state.WorkflowStatusRunning,
		Nodes: []state.Node{{ID: "llm", Type: state.NodeLLM,
			SideEffect: state.SideEffectReadOnly}}}
	if err := store.CreateWorkflow(wf); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := store.StartNodeRun(&state.NodeRun{RunID: "r1",
		WorkflowID: "wf1", NodeID: "llm", Attempt: 1,
		Status: state.NodeStatusRunning, StartedAt: &now}); err != nil {
		t.Fatal(err)
	}
	a := &App{log: log, store: store}
	if err := a.heal(context.Background(), watchdog.State,
		watchdog.ActionRecoveryCheck); err != nil {
		t.Fatal(err)
	}
	runs, err := store.NodeRuns("wf1")
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs=%+v err=%v", runs, err)
	}
	if runs[0].Status != state.NodeStatusRunning {
		t.Fatalf("live heal changed in-flight run to %s, want running", runs[0].Status)
	}
	// And its succeeded receipt must still land afterwards.
	if err := store.FinishNodeRun("r1", state.NodeStatusSucceeded,
		&state.Envelope{Status: "ok", Summary: "摘要"}, ""); err != nil {
		t.Fatalf("succeeded receipt after live heal: %v", err)
	}
}
