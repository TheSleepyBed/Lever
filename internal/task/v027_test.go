package task

// v0.27 regression tests (review 01 P0-1/P0-2/P1-9, review 02
// P1-3/P1-8 task side).

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lever/internal/lease"
	"lever/internal/storage"
)

func v027Service(t *testing.T, exec Executor, ttl time.Duration) *Service {
	t.Helper()
	db, err := storage.Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	svc := NewService(db, lease.New(db, ttl), exec, nil, nil, nil,
		Options{HeartbeatInterval: 50 * time.Millisecond, AutoMaxLevel: 1,
			CancelGrace: 100 * time.Millisecond})
	if _, err := svc.Recover(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go svc.Run(ctx)
	t.Cleanup(cancel)
	return svc
}

func waitStatus(t *testing.T, svc *Service, id string, want Status) *storage.Task {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, err := svc.Get(id)
		if err == nil && Status(got.Status) == want {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	got, _ := svc.Get(id)
	t.Fatalf("task %s status = %v, want %s", id, got, want)
	return nil
}

// P0-1 + P1-9: a task waiting in planning for a lease held longer
// than the TTL must not be reaped as unknown, and cancelling it in
// that window must prevent execution entirely.
func TestPlanningWaitHeartbeatsAndCancelPreventsExecution(t *testing.T) {
	var calls atomic.Int32
	exec := &fakeExec{fn: func(ctx context.Context, t *storage.Task) (Envelope, error) {
		calls.Add(1)
		return OK("ran"), nil
	}}
	svc := v027Service(t, exec, 300*time.Millisecond)
	release, err := svc.AcquireModelLease(context.Background(), "chat")
	if err != nil {
		t.Fatal(err)
	}
	task, err := svc.Submit(SubmitRequest{Role: "researcher", Objective: "queued behind chat"})
	if err != nil {
		t.Fatal(err)
	}
	waitStatus(t, svc, task.ID, StatusPlanning)
	// Hold the lease well past 2x TTL: planning heartbeat must
	// keep the task alive (not unknown, not requeued-then-lost).
	time.Sleep(700 * time.Millisecond)
	got, _ := svc.Get(task.ID)
	if Status(got.Status) != StatusPlanning {
		t.Fatalf("planning task after >2xTTL lease wait = %s, want planning", got.Status)
	}
	if err := svc.Cancel(task.ID); err != nil {
		t.Fatal(err)
	}
	release()
	waitStatus(t, svc, task.ID, StatusCancelled)
	time.Sleep(200 * time.Millisecond)
	if calls.Load() != 0 {
		t.Fatalf("cancelled planning task executed %d times", calls.Load())
	}
}

// P1-9 gate side: cancelling the queue head while the resource
// gate is closed must not block the next task once it opens.
func TestGateWaitCancelSkipsHead(t *testing.T) {
	var mu sync.Mutex
	var ran []string
	exec := &fakeExec{fn: func(ctx context.Context, t *storage.Task) (Envelope, error) {
		mu.Lock()
		ran = append(ran, t.Objective)
		mu.Unlock()
		return OK("done"), nil
	}}
	svc := v027Service(t, exec, 5*time.Second)
	var gateOpen atomic.Bool
	svc.SetDispatchGate(func() (bool, string) {
		return gateOpen.Load(), "resource danger"
	})
	a, _ := svc.Submit(SubmitRequest{Role: "researcher", Objective: "head"})
	time.Sleep(150 * time.Millisecond) // Run dequeues a, parks at gate
	if err := svc.Cancel(a.ID); err != nil {
		t.Fatal(err)
	}
	b, _ := svc.Submit(SubmitRequest{Role: "researcher", Objective: "next"})
	gateOpen.Store(true)
	if env := waitTask(t, svc, b.ID); env.Status != EnvelopeOK {
		t.Fatalf("next task env = %+v", env)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ran) != 1 || ran[0] != "next" {
		t.Fatalf("executed = %v, want only [next]", ran)
	}
}

// 02 P1-3: permission modes gate the task path.
func TestPermissionModesGateTasks(t *testing.T) {
	exec := &fakeExec{fn: func(ctx context.Context, t *storage.Task) (Envelope, error) {
		if !t.Approved && t.Role == "coder" {
			return Envelope{}, &NeedsApprovalError{Request: ApprovalRequest{Level: 2, Subject: "code"}}
		}
		return OK("done " + t.Role), nil
	}}
	svc := v027Service(t, exec, 5*time.Second)
	mode := "readonly"
	svc.SetPermissionModeProvider(func() string { return mode })

	if _, err := svc.Submit(SubmitRequest{Role: "writer", Objective: "write file"}); err == nil {
		t.Fatal("readonly must reject writer")
	}
	if _, err := svc.SubmitInternal(SubmitRequest{Role: "writer", Objective: "write"}, true); err == nil {
		t.Fatal("readonly must reject writer even pre-approved internally")
	}
	ro, err := svc.Submit(SubmitRequest{Role: "researcher", Objective: "read"})
	if err != nil {
		t.Fatal(err)
	}
	if env := waitTask(t, svc, ro.ID); env.Status != EnvelopeOK {
		t.Fatalf("readonly researcher env = %+v", env)
	}

	mode = "approval"
	w, err := svc.Submit(SubmitRequest{Role: "writer", Objective: "write file"})
	if err != nil {
		t.Fatal(err)
	}
	if env := waitTask(t, svc, w.ID); env.Status != EnvelopeNeedsApproval {
		t.Fatalf("approval-mode writer must card, env = %+v", env)
	}
	if err := svc.Approve(w.ID, true, "user"); err != nil {
		t.Fatal(err)
	}
	if env := waitTask(t, svc, w.ID); env.Status != EnvelopeOK {
		t.Fatalf("approved writer env = %+v", env)
	}
	got, _ := svc.Get(w.ID)
	if got.Approved {
		t.Fatal("approved flag must be consumed (one-time) after execution")
	}

	mode = "full"
	c, err := svc.Submit(SubmitRequest{Role: "coder", Objective: "code it"})
	if err != nil {
		t.Fatal(err)
	}
	if env := waitTask(t, svc, c.ID); env.Status != EnvelopeOK {
		t.Fatalf("full-mode coder must not card, env = %+v", env)
	}
}

// P0-2: while a zombie executor has not returned, the next task
// must not acquire the lease or run.
func TestZombieBlocksNextTaskUntilReturn(t *testing.T) {
	release := make(chan struct{})
	started := make(chan string, 4)
	exec := &fakeExec{fn: func(ctx context.Context, t *storage.Task) (Envelope, error) {
		started <- t.Objective
		if t.Objective == "hang" {
			<-release
		}
		return OK("done " + t.Objective), nil
	}}
	svc := v027Service(t, exec, 5*time.Second)
	hang, _ := svc.Submit(SubmitRequest{Role: "researcher", Objective: "hang", TimeoutMs: 100})
	<-started
	waitStatus(t, svc, hang.ID, StatusUnknown)
	next, _ := svc.Submit(SubmitRequest{Role: "researcher", Objective: "next"})
	select {
	case obj := <-started:
		t.Fatalf("task %q started while zombie still held the lease", obj)
	case <-time.After(400 * time.Millisecond):
	}
	close(release)
	if env := waitTask(t, svc, next.ID); env.Status != EnvelopeOK {
		t.Fatalf("next after zombie return env = %+v", env)
	}
}
