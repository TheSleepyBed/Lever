package task

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lever/internal/lease"
	"lever/internal/storage"
)

func newFailureService(t *testing.T, exec Executor, grace time.Duration) *Service {
	t.Helper()
	db, err := storage.Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	svc := NewService(db, lease.New(db, 5*time.Second), exec, nil, nil, nil,
		Options{HeartbeatInterval: 50 * time.Millisecond, AutoMaxLevel: 1, CancelGrace: grace})
	if _, err := svc.Recover(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go svc.Run(ctx)
	t.Cleanup(cancel)
	return svc
}

func TestExecutorPanicFailsVisiblyAndReleasesLease(t *testing.T) {
	exec := &fakeExec{fn: func(ctx context.Context, t *storage.Task) (Envelope, error) {
		panic("boom in subagent")
	}}
	svc := newFailureService(t, exec, time.Second)
	task, err := svc.Submit(SubmitRequest{Role: "researcher", Objective: "panic please"})
	if err != nil {
		t.Fatal(err)
	}
	env := waitTask(t, svc, task.ID)
	if env.Status != EnvelopeFailed || !strings.Contains(env.Summary, "boom in subagent") {
		t.Fatalf("env = %+v, want failed with panic cause", env)
	}
	got, _ := svc.Get(task.ID)
	if got.Status != string(StatusFailed) || got.ErrorCode != "executor_panic" {
		t.Fatalf("task = %s/%s, want failed/executor_panic", got.Status, got.ErrorCode)
	}
	if got.FinishedAt == nil {
		t.Fatal("finished_at not recorded")
	}
	if snap := svc.Lease(); snap.Held {
		t.Fatalf("lease still held after failure: %+v", snap)
	}
}

func TestExecutorErrorCodePreserved(t *testing.T) {
	exec := &fakeExec{fn: func(ctx context.Context, t *storage.Task) (Envelope, error) {
		env := Failed("子 Agent 已启动但无输出", "缩小任务")
		env.Data = map[string]any{"error_code": "subagent_no_output", "error": "空回复"}
		return env, nil
	}}
	svc := newFailureService(t, exec, time.Second)
	task, _ := svc.Submit(SubmitRequest{Role: "researcher", Objective: "empty"})
	waitTask(t, svc, task.ID)
	got, _ := svc.Get(task.ID)
	if got.Status != string(StatusFailed) || got.ErrorCode != "subagent_no_output" {
		t.Fatalf("task = %s/%s, want failed/subagent_no_output", got.Status, got.ErrorCode)
	}
	if snap := svc.Lease(); snap.Held {
		t.Fatalf("lease still held: %+v", snap)
	}
}

func TestUnresponsiveExecutorTimesOutVisibly(t *testing.T) {
	release := make(chan struct{})
	exec := &fakeExec{fn: func(ctx context.Context, t *storage.Task) (Envelope, error) {
		<-release // ignores ctx entirely: zombie sub-agent
		return OK("too late"), nil
	}}
	svc := newFailureService(t, exec, 100*time.Millisecond)
	task, _ := svc.Submit(SubmitRequest{Role: "researcher", Objective: "hang", TimeoutMs: 100})
	env := waitTask(t, svc, task.ID)
	if env.Status != EnvelopeFailed {
		t.Fatalf("env = %+v, want failed envelope", env)
	}
	// v0.27 (review 01 P0-2): a zombie executor is unknown, not
	// failed — its side effects are unconfirmed, so retry is not
	// known-safe — and the model lease stays held until the
	// goroutine actually returns. The old assertion (failed +
	// lease released) encoded the serial-lease violation.
	got, _ := svc.Get(task.ID)
	if got.Status != string(StatusUnknown) || got.ErrorCode != "executor_unresponsive" {
		t.Fatalf("task = %s/%s (%s), want unknown/executor_unresponsive",
			got.Status, got.ErrorCode, env.Summary)
	}
	if snap := svc.Lease(); !snap.Held || snap.Holder != task.ID {
		t.Fatalf("lease must stay held by zombie task: %+v", snap)
	}
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for svc.Lease().Held && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if snap := svc.Lease(); snap.Held {
		t.Fatalf("lease still held after zombie returned: %+v", snap)
	}
}
