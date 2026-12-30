package state_test

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"lever/internal/infrastructure/state"
	"lever/internal/kernel"
	"lever/internal/workflow/workflow"
)

// P2-4: ListWorkflowsByStatus must return every non-terminal
// workflow regardless of how much newer terminal history exists.
func TestListWorkflowsByStatusBeyond200(t *testing.T) {
	s := openTemp(t)
	base := time.Now().Add(-48 * time.Hour)
	mk := func(id string, status kernel.WorkflowStatus, created time.Time) {
		wf := sampleWorkflow(id)
		wf.Status = status
		wf.CreatedAt = created
		wf.UpdatedAt = created
		if err := s.CreateWorkflow(wf); err != nil {
			t.Fatalf("CreateWorkflow %s: %v", id, err)
		}
	}
	mk("wf-old-awaiting", kernel.WorkflowStatusAwaitingApproval, base)
	for i := 0; i < 205; i++ {
		mk(fmt.Sprintf("wf-done-%03d", i), kernel.WorkflowStatusCompleted,
			base.Add(time.Duration(i+1)*time.Minute))
	}
	got, err := s.ListWorkflowsByStatus(
		kernel.WorkflowStatusReady, kernel.WorkflowStatusRunning,
		kernel.WorkflowStatusAwaitingApproval, kernel.WorkflowStatusPaused)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "wf-old-awaiting" {
		t.Fatalf("ListWorkflowsByStatus = %v, want only wf-old-awaiting", got)
	}
	if empty, err := s.ListWorkflowsByStatus(); err != nil || len(empty) != 0 {
		t.Fatalf("no statuses = %v, %v; want empty", empty, err)
	}
}

// P2-10: status writes are CAS on the status read, so two Store
// handles on the same file (daemon + stray second process) racing
// out of the same state produce exactly one winner; the loser gets
// ErrInvalidTransition instead of overwriting a terminal state.
func TestConcurrentStatusTransitionsExactlyOneWins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.db")
	s1, err := state.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s1.Close()
	s2, err := state.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	for round := 0; round < 20; round++ {
		id := fmt.Sprintf("wf-race-%d", round)
		wf := sampleWorkflow(id)
		wf.Status = kernel.WorkflowStatusRunning
		if err := s1.CreateWorkflow(wf); err != nil {
			t.Fatal(err)
		}
		runID := id + "-run"
		if err := s1.StartNodeRun(&workflow.NodeRun{RunID: runID, WorkflowID: id,
			NodeID: "n1", InputHash: "h"}); err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		start := make(chan struct{})
		wfErrs := make([]error, 2)
		runErrs := make([]error, 2)
		wg.Add(4)
		go func() {
			defer wg.Done()
			<-start
			wfErrs[0] = s1.SetWorkflowStatus(id, kernel.WorkflowStatusCompleted)
		}()
		go func() {
			defer wg.Done()
			<-start
			wfErrs[1] = s2.SetWorkflowStatus(id, kernel.WorkflowStatusFailed)
		}()
		go func() {
			defer wg.Done()
			<-start
			runErrs[0] = s1.FinishNodeRun(runID, kernel.NodeStatusSucceeded,
				&kernel.Envelope{Status: "ok", Summary: "done"}, "")
		}()
		go func() {
			defer wg.Done()
			<-start
			runErrs[1] = s2.FinishNodeRun(runID, kernel.NodeStatusFailed,
				&kernel.Envelope{Status: "failed", Summary: "boom"}, "boom")
		}()
		close(start)
		wg.Wait()

		assertOneWinner := func(kind string, errs []error) {
			t.Helper()
			wins := 0
			for _, e := range errs {
				if e == nil {
					wins++
				} else if !errors.Is(e, state.ErrInvalidTransition) {
					t.Fatalf("round %d %s loser err = %v, want ErrInvalidTransition", round, kind, e)
				}
			}
			if wins != 1 {
				t.Fatalf("round %d %s winners = %d, want exactly 1 (errs=%v)", round, kind, wins, errs)
			}
		}
		assertOneWinner("workflow", wfErrs)
		assertOneWinner("node run", runErrs)
	}
}
