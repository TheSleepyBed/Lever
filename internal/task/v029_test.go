package task

import (
	"context"
	"testing"
	"time"

	"lever/internal/storage"
)

// v0.29: cancelling a task cancels its pending approval card;
// terminal cards can be deleted, live ones cannot.
func TestCancelCancelsApprovalAndDeleteTerminal(t *testing.T) {
	exec := &fakeExec{fn: func(ctx context.Context, t *storage.Task) (Envelope, error) {
		return Envelope{}, &NeedsApprovalError{Request: ApprovalRequest{
			Level: 3, Subject: "needs approval", Detail: t.Objective,
		}}
	}}
	svc := v027Service(t, exec, 5*time.Second)
	task, err := svc.Submit(SubmitRequest{Role: "researcher", Objective: "approve me"})
	if err != nil {
		t.Fatal(err)
	}
	waitStatus(t, svc, task.ID, StatusWaitingApproval)
	pending, err := svc.store.ListApprovals("pending", 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending approvals = %v, %v", pending, err)
	}
	if err := svc.Delete(task.ID); err == nil {
		t.Fatal("delete of waiting_approval task must fail")
	}
	if err := svc.Cancel(task.ID); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, svc, task.ID, StatusCancelled)
	pending, _ = svc.store.ListApprovals("pending", 10)
	if len(pending) != 0 {
		t.Fatalf("approval card still pending after cancel: %v", pending)
	}
	cancelled, _ := svc.store.ListApprovals("cancelled", 10)
	if len(cancelled) != 1 {
		t.Fatalf("cancelled approvals = %v, want 1", cancelled)
	}
	if err := svc.Delete(task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Get(task.ID); err == nil {
		t.Fatal("deleted task still readable")
	}
}
