package task

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"lever/internal/lease"
	"lever/internal/storage"
)

type fakeExec struct {
	mu      sync.Mutex
	order   []string
	active  int
	maxSeen int
	fn      func(ctx context.Context, t *storage.Task) (Envelope, error)
}

func (f *fakeExec) Execute(ctx context.Context, t *storage.Task, preset RolePreset) (Envelope, error) {
	f.mu.Lock()
	f.active++
	if f.active > f.maxSeen {
		f.maxSeen = f.active
	}
	f.order = append(f.order, t.Objective)
	f.mu.Unlock()
	defer func() { f.mu.Lock(); f.active--; f.mu.Unlock() }()
	if f.fn != nil {
		return f.fn(ctx, t)
	}
	return OK("done " + t.Objective), nil
}

func newTestService(t *testing.T, exec Executor) (*Service, context.CancelFunc) {
	t.Helper()
	db, err := storage.Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	svc := NewService(db, lease.New(db, 5*time.Second), exec, nil, nil, nil,
		Options{HeartbeatInterval: 100 * time.Millisecond, AutoMaxLevel: 1})
	if _, err := svc.Recover(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go svc.Run(ctx)
	t.Cleanup(cancel)
	return svc, cancel
}

func waitTask(t *testing.T, svc *Service, id string) Envelope {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	env, task, err := svc.Wait(ctx, id)
	if err != nil {
		t.Fatalf("wait %s: %v (status %v)", id, err, task)
	}
	return env
}

func TestSerialFIFOExecution(t *testing.T) {
	exec := &fakeExec{fn: func(ctx context.Context, t *storage.Task) (Envelope, error) {
		time.Sleep(30 * time.Millisecond)
		return OK("done " + t.Objective), nil
	}}
	svc, _ := newTestService(t, exec)
	var ids []string
	for _, obj := range []string{"first", "second", "third"} {
		task, err := svc.Submit(SubmitRequest{Role: "researcher", Objective: obj})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, task.ID)
	}
	for _, id := range ids {
		if env := waitTask(t, svc, id); env.Status != EnvelopeOK {
			t.Fatalf("task %s env %+v", id, env)
		}
	}
	exec.mu.Lock()
	defer exec.mu.Unlock()
	if exec.maxSeen != 1 {
		t.Fatalf("max concurrent executions = %d, want 1 (strict serial)", exec.maxSeen)
	}
	if strings.Join(exec.order, ",") != "first,second,third" {
		t.Fatalf("execution order = %v, want FIFO", exec.order)
	}
	// Timeline in events proves lease intervals do not overlap:
	// each lease_acquired is followed by its task completion before
	// the next lease_acquired.
	events, err := svc.store.ListEvents("", 100)
	if err != nil {
		t.Fatal(err)
	}
	held := ""
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		switch e.Kind {
		case "lease_acquired":
			if held != "" {
				t.Fatalf("lease acquired by %s while %s held it", e.TaskID, held)
			}
			held = e.TaskID
		case "task_completed", "task_failed", "task_cancelled", "task_waiting_approval":
			if held == e.TaskID {
				held = ""
			}
		}
	}
}

func TestApprovalDoesNotBlockQueueOrHoldLease(t *testing.T) {
	exec := &fakeExec{fn: func(ctx context.Context, t *storage.Task) (Envelope, error) {
		if t.Objective == "needs-approval" && !t.Approved {
			return Envelope{}, &NeedsApprovalError{Request: ApprovalRequest{
				Level: 2, Subject: "overwrite file", Detail: "x"}}
		}
		return OK("done " + t.Objective), nil
	}}
	svc, _ := newTestService(t, exec)
	a, _ := svc.Submit(SubmitRequest{Role: "coder", Objective: "needs-approval"})
	b, _ := svc.Submit(SubmitRequest{Role: "writer", Objective: "unrelated"})

	env := waitTask(t, svc, a.ID)
	if env.Status != EnvelopeNeedsApproval {
		t.Fatalf("a env = %+v", env)
	}
	// b completes while a waits: approval holds neither queue nor lease.
	if env := waitTask(t, svc, b.ID); env.Status != EnvelopeOK {
		t.Fatalf("b blocked by approval wait: %+v", env)
	}
	if holder := svc.Lease().Holder; holder == a.ID {
		t.Fatal("waiting_approval task still holds lease")
	}
	approvals, _ := svc.store.ListApprovals("pending", 10)
	if len(approvals) != 1 || approvals[0].TaskID != a.ID {
		t.Fatalf("approvals = %+v", approvals)
	}
	if err := svc.Approve(a.ID, true, "user"); err != nil {
		t.Fatal(err)
	}
	if env := waitTask(t, svc, a.ID); env.Status != EnvelopeOK {
		t.Fatalf("approved task env = %+v", env)
	}
}

func TestApprovalRejectAndAutoApprove(t *testing.T) {
	exec := &fakeExec{fn: func(ctx context.Context, t *storage.Task) (Envelope, error) {
		if !t.Approved {
			level := 3
			if t.Objective == "low" {
				level = 1 // at auto ceiling
			}
			return Envelope{}, &NeedsApprovalError{Request: ApprovalRequest{Level: level, Subject: "s"}}
		}
		return OK("proceeded"), nil
	}}
	svc, _ := newTestService(t, exec)
	low, _ := svc.Submit(SubmitRequest{Role: "researcher", Objective: "low"})
	if env := waitTask(t, svc, low.ID); env.Status != EnvelopeOK {
		t.Fatalf("auto-approved task = %+v", env)
	}
	high, _ := svc.Submit(SubmitRequest{Role: "operator", Objective: "high"})
	if env := waitTask(t, svc, high.ID); env.Status != EnvelopeNeedsApproval {
		t.Fatalf("high = %+v", env)
	}
	if err := svc.Approve(high.ID, false, "user"); err != nil {
		t.Fatal(err)
	}
	got, _ := svc.Get(high.ID)
	if got.Status != string(StatusFailed) {
		t.Fatalf("rejected task status = %s", got.Status)
	}
}

func TestCancelRunningAndQueued(t *testing.T) {
	started := make(chan struct{}, 1)
	exec := &fakeExec{fn: func(ctx context.Context, t *storage.Task) (Envelope, error) {
		if t.Objective == "long" {
			started <- struct{}{}
			<-ctx.Done()
			return Envelope{}, ctx.Err()
		}
		return OK("done"), nil
	}}
	svc, _ := newTestService(t, exec)
	long, _ := svc.Submit(SubmitRequest{Role: "coder", Objective: "long"})
	queued, _ := svc.Submit(SubmitRequest{Role: "writer", Objective: "queued-one"})
	<-started
	if err := svc.Cancel(queued.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := svc.Get(queued.ID); got.Status != string(StatusCancelled) {
		t.Fatalf("queued cancel status = %s", got.Status)
	}
	if err := svc.Cancel(long.ID); err != nil {
		t.Fatal(err)
	}
	waitTask(t, svc, long.ID)
	if got, _ := svc.Get(long.ID); got.Status != string(StatusCancelled) {
		t.Fatalf("running cancel status = %s", got.Status)
	}
	// Lease freed: a new task runs.
	next, _ := svc.Submit(SubmitRequest{Role: "writer", Objective: "after"})
	if env := waitTask(t, svc, next.ID); env.Status != EnvelopeOK {
		t.Fatalf("after cancel: %+v", env)
	}
}

func TestSubmitValidationAndTransitions(t *testing.T) {
	svc, _ := newTestService(t, &fakeExec{})
	if _, err := svc.Submit(SubmitRequest{Role: "invented", Objective: "x"}); err == nil {
		t.Fatal("invented role accepted")
	}
	if _, err := svc.Submit(SubmitRequest{Role: "coder", Objective: "  "}); err == nil {
		t.Fatal("empty objective accepted")
	}
	if ValidTransition(StatusCompleted, StatusRunning) {
		t.Fatal("completed -> running must be illegal")
	}
	if !ValidTransition(StatusRunning, StatusWaitingApproval) ||
		!ValidTransition(StatusWaitingApproval, StatusQueued) ||
		!ValidTransition(StatusRunning, StatusUnknown) {
		t.Fatal("legal transitions rejected")
	}
	if ValidTransition(Status("bogus"), StatusQueued) {
		t.Fatal("bogus state accepted")
	}
}

func TestRolesFileRoundTrip(t *testing.T) {
	roles, err := LoadRoles(filepath.Join("..", "..", "configs", "roles.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(roles) != len(Roles) {
		t.Fatalf("roles = %d, want %d", len(roles), len(Roles))
	}
	for _, name := range Roles {
		r, ok := roles[name]
		if !ok || r.SystemPrompt == "" || len(r.Tools) == 0 {
			t.Errorf("role %s incomplete: %+v", name, r)
		}
	}
}

// AcquireModelLease serializes chat-discussion model calls with
// each other (same holder label included) and with queued tasks:
// the second acquisition blocks until release, heartbeat keeps
// the lease past its TTL, release is idempotent, and a cancelled
// waiter gives up without disturbing the holder.
func TestAcquireModelLeaseSerializesAndHeartbeats(t *testing.T) {
	db, err := storage.Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	// Short TTL vs heartbeat: without heartbeat renewal the lease
	// would expire mid-hold and a second holder could steal it.
	svc := NewService(db, lease.New(db, 300*time.Millisecond), &fakeExec{}, nil, nil, nil,
		Options{HeartbeatInterval: 50 * time.Millisecond, AutoMaxLevel: 1})

	ctx := context.Background()
	release1, err := svc.AcquireModelLease(ctx, "chat")
	if err != nil {
		t.Fatal(err)
	}
	if holder := svc.Lease().Holder; !strings.HasPrefix(holder, "chat-") {
		t.Fatalf("lease holder = %q, want chat-*", holder)
	}

	// Second chat, same label: must block, not renew-steal.
	acquired := make(chan func(), 1)
	go func() {
		rel, err := svc.AcquireModelLease(ctx, "chat")
		if err != nil {
			acquired <- nil
			return
		}
		acquired <- rel
	}()
	select {
	case <-acquired:
		t.Fatal("second AcquireModelLease did not block while first held")
	case <-time.After(200 * time.Millisecond):
	}

	// Hold past the 300ms TTL: heartbeat must keep it ours.
	time.Sleep(500 * time.Millisecond)
	if ok, err := svc.lease.TryAcquire("thief"); err != nil || ok {
		t.Fatalf("lease stolen after TTL despite heartbeat: ok=%v err=%v", ok, err)
	}
	select {
	case <-acquired:
		t.Fatal("second waiter acquired while heartbeat held the lease")
	default:
	}

	// A waiter whose ctx ends gives up; holder undisturbed.
	waitCtx, cancelWait := context.WithTimeout(ctx, 150*time.Millisecond)
	if _, err := svc.AcquireModelLease(waitCtx, "chat"); err == nil {
		t.Fatal("cancelled waiter must error")
	}
	cancelWait()

	release1()
	release1() // idempotent: no panic, no double-free of next holder
	var release2 func()
	select {
	case release2 = <-acquired:
		if release2 == nil {
			t.Fatal("second waiter errored after release")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second waiter never acquired after release")
	}
	// The double release above must not have freed holder 2.
	if ok, _ := svc.lease.TryAcquire("thief"); ok {
		t.Fatal("double release freed the next holder's lease")
	}
	release2()
	if ok, _ := svc.lease.TryAcquire("thief"); !ok {
		t.Fatal("lease not free after release2")
	}
	_ = svc.lease.Release("thief")
}

// A queued task and a chat lease exclude each other: while chat
// holds the lease the dispatched task waits; after release it runs.
func TestAcquireModelLeaseBlocksDispatchedTask(t *testing.T) {
	exec := &fakeExec{}
	svc, _ := newTestService(t, exec)
	release, err := svc.AcquireModelLease(context.Background(), "chat")
	if err != nil {
		t.Fatal(err)
	}
	queued, err := svc.Submit(SubmitRequest{Role: "researcher", Objective: "behind-chat"})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	exec.mu.Lock()
	ran := len(exec.order)
	exec.mu.Unlock()
	if ran != 0 {
		t.Fatalf("task executed %d times while chat held the model lease", ran)
	}
	release()
	if env := waitTask(t, svc, queued.ID); env.Status != EnvelopeOK {
		t.Fatalf("task after chat release = %+v", env)
	}
}
