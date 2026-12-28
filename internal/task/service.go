package task

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"lever/internal/lease"
	"lever/internal/obs"
	"lever/internal/queue"
	"lever/internal/storage"
)

// Executor runs one task under the model lease. Implementations
// must honour ctx cancellation (cancel/timeout/lease loss) and
// return a NeedsApprovalError to suspend for human approval.
type Executor interface {
	Execute(ctx context.Context, t *storage.Task, preset RolePreset) (Envelope, error)
}

// UsageReporter may be implemented by an Executor to attach token
// usage to the finished task row.
type UsageReporter interface {
	LastUsageJSON() string
}

type SubmitRequest struct {
	Role           string
	Title          string
	Objective      string
	Context        string
	ParentID       string
	WorkflowID     string
	IdempotencyKey string
	TimeoutMs      int
}

type Options struct {
	HeartbeatInterval time.Duration
	DefaultTimeoutMs  int
	MaxQueueDepth     int
	AutoMaxLevel      int // approvals at/below this level auto-pass
}

type Service struct {
	store *storage.DB
	lease *lease.Manager
	queue *queue.Queue
	exec  Executor
	roles map[string]RolePreset
	log   obs.Logger
	bus   *obs.Bus
	opts  Options

	mu       sync.Mutex
	running  map[string]context.CancelFunc
	waiters  map[string][]chan struct{}
	stopping bool
	gate     func() (allow bool, reason string)
}

// SetDispatchGate installs the resource gate: while it returns
// allow=false, queued tasks are not dispatched (approval waits and
// running tasks are unaffected). Nil clears the gate.
func (s *Service) SetDispatchGate(gate func() (bool, string)) {
	s.mu.Lock()
	s.gate = gate
	s.mu.Unlock()
}

func (s *Service) dispatchAllowed() (bool, string) {
	s.mu.Lock()
	g := s.gate
	s.mu.Unlock()
	if g == nil {
		return true, ""
	}
	return g()
}

func NewService(store *storage.DB, lm *lease.Manager, exec Executor,
	roles map[string]RolePreset, log obs.Logger, bus *obs.Bus, opts Options) *Service {
	if roles == nil {
		roles = DefaultRoles()
	}
	if opts.HeartbeatInterval <= 0 {
		opts.HeartbeatInterval = 10 * time.Second
	}
	return &Service{
		store: store, lease: lm, queue: queue.New(opts.MaxQueueDepth),
		exec: exec, roles: roles, log: obs.OrNop(log), bus: bus, opts: opts,
		running: map[string]context.CancelFunc{}, waiters: map[string][]chan struct{}{},
	}
}

func newID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

// Submit validates and persists a queued task, then enqueues it.
// Unknown roles and empty objectives are rejected before anything
// is written (fail-closed: a model cannot invent a preset).
func (s *Service) Submit(req SubmitRequest) (*storage.Task, error) {
	if strings.TrimSpace(req.Objective) == "" {
		return nil, errors.New("task: objective is required")
	}
	if req.Role == "" {
		req.Role = "researcher"
	}
	if _, ok := s.roles[req.Role]; !ok || !ValidRole(req.Role) {
		return nil, fmt.Errorf("task: unknown role preset %q (want one of %s)",
			req.Role, strings.Join(Roles, ", "))
	}
	if s.queue.Len() >= s.opts.MaxQueueDepth && s.opts.MaxQueueDepth > 0 {
		return nil, queue.ErrFull
	}
	t := &storage.Task{
		ID: newID("task-"), Role: req.Role, Title: req.Title,
		Objective: req.Objective, Context: req.Context,
		ParentID: req.ParentID, WorkflowID: req.WorkflowID,
		Status: string(StatusQueued), IdempotencyKey: req.IdempotencyKey,
		TimeoutMs: req.TimeoutMs,
	}
	created, err := s.store.CreateTask(t)
	if err != nil {
		return nil, err
	}
	if created {
		s.event(t.ID, "task_queued", req.Role+": "+truncate(req.Objective, 120))
		if _, err := s.queue.Enqueue(t.ID); err != nil && !errors.Is(err, queue.ErrFull) {
			s.log.Warn("task_enqueue_failed", "task", t.ID, "err", err.Error())
		}
	}
	return t, nil
}

func (s *Service) Get(id string) (*storage.Task, error) { return s.store.GetTask(id) }

func (s *Service) List(status string, limit int) ([]*storage.Task, error) {
	return s.store.ListTasks(status, limit)
}

func (s *Service) QueueSnapshot() []string { return s.queue.Snapshot() }
func (s *Service) Lease() lease.Snapshot   { return s.lease.Current() }

// AcquireModelLease blocks until the single-model lease is free
// (or ctx ends), then holds it with a background heartbeat until
// release is called. It exists for model callers outside the task
// queue — the chat discussion mode — which otherwise ran
// concurrently with a dispatched task against the same local
// model, breaking the one-request-at-a-time lease rule. The
// caller must call release (defer it) when the model call is
// done; release is idempotent, stops the heartbeat first, then
// frees the lease for the next waiter (task or chat).
//
// holder is a label for diagnostics (e.g. "chat"); a unique
// suffix is appended per acquisition, so two chats passing the
// same label still serialize instead of being read as one holder
// renewing its own lease.
func (s *Service) AcquireModelLease(ctx context.Context, holder string) (release func(), err error) {
	if s.lease == nil {
		return nil, errors.New("task: model lease not configured")
	}
	if strings.TrimSpace(holder) == "" {
		holder = "chat"
	}
	effective := holder + "-" + newID("")
	if err := s.lease.Acquire(ctx, effective); err != nil {
		return nil, err
	}
	interval := s.opts.HeartbeatInterval
	if interval <= 0 {
		interval = 10 * time.Second
	}
	// Never heartbeat slower than the lease TTL allows, or the
	// lease expires between beats and another holder steals it
	// mid-chat.
	if ttl := s.lease.TTL(); ttl > 0 && interval > ttl/3 {
		interval = ttl / 3
	}
	if interval <= 0 {
		interval = time.Millisecond
	}
	stop := make(chan struct{})
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		tick := time.NewTicker(interval)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				if ok, herr := s.lease.Heartbeat(effective); herr != nil || !ok {
					// Lost (expired and reclaimed): heartbeating
					// a holder we no longer own cannot steal it
					// back, so stop and leave a trace. The
					// caller's release stays a safe no-op.
					s.log.Warn("model_lease_heartbeat_lost", "holder", effective)
					return
				}
			}
		}
	}()
	var once sync.Once
	release = func() {
		once.Do(func() {
			close(stop)
			<-hbDone
			_ = s.lease.Release(effective)
		})
	}
	return release, nil
}
func (s *Service) Roles() map[string]RolePreset {
	out := make(map[string]RolePreset, len(s.roles))
	for k, v := range s.roles {
		out[k] = v
	}
	return out
}

// Result returns the stored envelope for a task, synthesizing one
// from status when the task has not finished.
func (s *Service) Result(id string) (Envelope, *storage.Task, error) {
	t, err := s.store.GetTask(id)
	if err != nil {
		return Envelope{}, nil, err
	}
	if t.ResultJSON != "" {
		var env Envelope
		if err := json.Unmarshal([]byte(t.ResultJSON), &env); err == nil {
			env.TaskID = t.ID
			return env.Normalize(), t, nil
		}
	}
	env := Envelope{Artifacts: []string{}, TaskID: t.ID}
	switch Status(t.Status) {
	case StatusWaitingApproval:
		env.Status = EnvelopeNeedsApproval
		env.Summary = "任务等待人工审批"
	case StatusCompleted:
		env.Status = EnvelopeOK
		env.Summary = "任务已完成"
	case StatusFailed, StatusCancelled, StatusUnknown:
		env.Status = EnvelopeFailed
		env.Summary = "任务状态：" + t.Status
		if t.ErrorCode != "" {
			env.Summary += "（" + t.ErrorCode + "）"
		}
	default:
		env.Status = EnvelopeFailed
		env.Summary = "任务尚未完成，当前状态：" + t.Status
		env.NextHint = "用 wait 等待或 status 查询"
	}
	return env, t, nil
}

// Wait blocks until the task reaches a terminal or waiting_approval
// state, or ctx ends. It polls the store so cross-process
// completions (daemon vs collaboration MCP) are observed too.
func (s *Service) Wait(ctx context.Context, id string) (Envelope, *storage.Task, error) {
	for {
		env, t, err := s.Result(id)
		if err != nil {
			return env, t, err
		}
		st := Status(t.Status)
		if st.Terminal() || st == StatusWaitingApproval || st == StatusUnknown {
			return env, t, nil
		}
		select {
		case <-ctx.Done():
			return env, t, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Cancel terminates a task: queued/waiting tasks transition
// immediately; a running task gets its context cancelled (the
// executor must stop; ACP cancel is sent by the executor) and the
// cross-process flag is set for executors in another process.
func (s *Service) Cancel(id string) error {
	t, err := s.store.GetTask(id)
	if err != nil {
		return err
	}
	st := Status(t.Status)
	if st.Terminal() {
		return fmt.Errorf("task: %s already %s", id, st)
	}
	_ = s.store.SetCancelRequested(id)
	s.queue.Remove(id)
	s.mu.Lock()
	cancel := s.running[id]
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if st == StatusQueued || st == StatusWaitingApproval {
		env := Failed("任务已取消", "")
		env.TaskID = id
		ok, err := s.store.TransitionTask(id, t.Status, string(StatusCancelled),
			map[string]any{"result_json": mustJSON(env), "error_code": "cancelled"})
		if err != nil {
			return err
		}
		if ok {
			s.event(id, "task_cancelled", "")
			s.notify(id)
		}
	}
	// planning/running: the execution loop observes ctx/flag and
	// writes the cancelled transition itself.
	return nil
}

// Approve resolves a waiting_approval task: approved re-queues it
// (executor sees Approved=true), rejected fails it. The lease is
// not held while waiting, so this never blocks other tasks.
func (s *Service) Approve(id string, approved bool, by string) error {
	t, err := s.store.GetTask(id)
	if err != nil {
		return err
	}
	if Status(t.Status) != StatusWaitingApproval {
		return fmt.Errorf("task: %s is %s, not waiting_approval", id, t.Status)
	}
	// Decide the pending approval row(s) for this task.
	if approvals, err := s.store.ListApprovals("pending", 200); err == nil {
		for _, a := range approvals {
			if a.TaskID == id {
				status := "rejected"
				if approved {
					status = "approved"
				}
				_, _ = s.store.DecideApproval(a.ID, status, by)
			}
		}
	}
	if approved {
		ok, err := s.store.TransitionTask(id, t.Status, string(StatusQueued),
			map[string]any{"approved": 1, "cancel_requested": 0})
		if err != nil || !ok {
			return fmt.Errorf("task: requeue approved %s: ok=%v err=%w", id, ok, err)
		}
		s.event(id, "task_approved", by)
		_, _ = s.queue.Enqueue(id)
		return nil
	}
	env := Failed("审批被拒绝，任务终止", "如需继续请重新派发并说明")
	env.TaskID = id
	ok, err := s.store.TransitionTask(id, t.Status, string(StatusFailed),
		map[string]any{"result_json": mustJSON(env), "error_code": "approval_rejected"})
	if err != nil || !ok {
		return fmt.Errorf("task: reject %s: ok=%v err=%w", id, ok, err)
	}
	s.event(id, "task_approval_rejected", by)
	s.notify(id)
	return nil
}

// Recover marks interrupted tasks unknown and re-enqueues queued
// ones. Call once at startup before Run.
func (s *Service) Recover() (unknown int, err error) {
	unknown, err = s.store.RecoverInterrupted(time.Now().Add(-s.lease.TTL()))
	if err != nil {
		return 0, err
	}
	if unknown > 0 {
		s.log.Warn("tasks_recovered_unknown", "count", unknown)
	}
	queued, err := s.store.ListTasks(string(StatusQueued), 1000)
	if err != nil {
		return unknown, err
	}
	for _, t := range queued {
		_, _ = s.queue.Enqueue(t.ID)
	}
	return unknown, nil
}

// Run is the serial dispatch loop: FIFO head -> claim (CAS) ->
// lease -> execute -> record. One goroutine, one model request at
// a time, by construction. It also polls the store so tasks
// submitted by another process enter the same FIFO.
func (s *Service) Run(ctx context.Context) {
	go s.pollStore(ctx)
	for {
		id, err := s.queue.Dequeue(ctx)
		if err != nil {
			return
		}
		// Resource gate: hold dispatch (task stays claimed by us,
		// still queued in the store) until resources recover.
		for {
			allow, reason := s.dispatchAllowed()
			if allow {
				break
			}
			s.log.Warn("task_dispatch_paused_resource", "task", id, "reason", reason)
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
		s.executeOne(ctx, id)
	}
}

func (s *Service) pollStore(ctx context.Context) {
	tick := time.NewTicker(300 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			// Reap tasks whose executor died (heartbeat stale
			// beyond lease TTL): unknown, never auto-rerun.
			if n, err := s.store.RecoverInterrupted(time.Now().Add(-s.lease.TTL())); err == nil && n > 0 {
				s.log.Warn("tasks_reaped_unknown", "count", n)
			}
			queued, err := s.store.ListTasks(string(StatusQueued), 256)
			if err != nil {
				continue
			}
			for _, t := range queued {
				_, _ = s.queue.Enqueue(t.ID)
			}
			// Cross-process cancel for a task running here.
			s.mu.Lock()
			running := make([]string, 0, len(s.running))
			for id := range s.running {
				running = append(running, id)
			}
			s.mu.Unlock()
			for _, id := range running {
				if t, err := s.store.GetTask(id); err == nil && t.CancelRequested {
					s.mu.Lock()
					if cancel := s.running[id]; cancel != nil {
						cancel()
					}
					s.mu.Unlock()
				}
			}
		}
	}
}

func (s *Service) executeOne(ctx context.Context, id string) {
	t, err := s.store.GetTask(id)
	if err != nil || Status(t.Status) != StatusQueued {
		return // claimed/cancelled elsewhere
	}
	// Claim before lease: FIFO head holds its place; approval
	// waits are not in this queue, so they cannot block it.
	ok, err := s.store.TransitionTask(id, string(StatusQueued), string(StatusPlanning), nil)
	if err != nil || !ok {
		return
	}
	s.event(id, "task_planning", t.Role)
	if err := s.lease.Acquire(ctx, id); err != nil {
		// Shutting down or cancelled while waiting for the lease:
		// put it back for the next start.
		_, _ = s.store.TransitionTask(id, string(StatusPlanning), string(StatusQueued), nil)
		return
	}
	defer s.lease.Release(id)
	s.event(id, "lease_acquired", id)

	if _, err := s.store.TransitionTask(id, string(StatusPlanning), string(StatusRunning), nil); err != nil {
		s.log.Error("task_running_transition_failed", "task", id, "err", err.Error())
		return
	}
	s.event(id, "task_running", t.Role)
	t, _ = s.store.GetTask(id)

	timeout := t.TimeoutMs
	if timeout <= 0 {
		timeout = s.opts.DefaultTimeoutMs
	}
	if preset, ok := s.roles[t.Role]; ok && preset.TimeoutMs > 0 && (timeout <= 0 || preset.TimeoutMs < timeout) {
		timeout = preset.TimeoutMs
	}
	execCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		execCtx, cancel = context.WithTimeout(ctx, time.Duration(timeout)*time.Millisecond)
	} else {
		execCtx, cancel = context.WithCancel(ctx)
	}
	s.mu.Lock()
	s.running[id] = cancel
	s.mu.Unlock()
	// Heartbeat keeps the lease ours; losing it cancels execution.
	hbDone := make(chan struct{})
	go func() {
		tick := time.NewTicker(s.opts.HeartbeatInterval)
		defer tick.Stop()
		for {
			select {
			case <-hbDone:
				return
			case <-tick.C:
				_ = s.store.TouchTask(id)
				if ok, err := s.lease.Heartbeat(id); err != nil || !ok {
					s.log.Warn("lease_lost", "task", id)
					cancel()
					return
				}
			}
		}
	}()

	preset := s.roles[t.Role]
	env, execErr := s.exec.Execute(execCtx, t, preset)
	close(hbDone)
	s.mu.Lock()
	delete(s.running, id)
	s.mu.Unlock()
	cancelled := execCtx.Err() == context.Canceled
	timedOut := execCtx.Err() == context.DeadlineExceeded
	cancel()

	fresh, _ := s.store.GetTask(id)
	if fresh != nil && fresh.CancelRequested {
		cancelled = true
	}

	usage := ""
	if ur, ok := s.exec.(UsageReporter); ok {
		usage = ur.LastUsageJSON()
	}

	switch {
	case cancelled && ctx.Err() == nil:
		env = Failed("任务已取消", "")
		s.finish(id, StatusCancelled, env, "cancelled", usage)
	case timedOut:
		env = Failed("任务超时，已终止执行", "可缩小任务范围后重新派发")
		s.finish(id, StatusFailed, env, "timeout", usage)
	default:
		if req, isApproval := AsNeedsApproval(execErr); isApproval {
			s.suspendForApproval(id, t, *req, env)
			return
		}
		if execErr != nil {
			env = Failed("执行失败："+truncate(execErr.Error(), 400), "")
			s.finish(id, StatusFailed, env, "executor_error", usage)
			return
		}
		env = env.Normalize()
		env.TaskID = id
		if env.Status == EnvelopeNeedsApproval {
			s.suspendForApproval(id, t, ApprovalRequest{
				Level: preset.PermissionLevel, Subject: env.Summary}, env)
			return
		}
		if env.Status == EnvelopeOK {
			s.finish(id, StatusCompleted, env, "", usage)
		} else {
			s.finish(id, StatusFailed, env, "task_failed", usage)
		}
	}
}

func (s *Service) suspendForApproval(id string, t *storage.Task, req ApprovalRequest, env Envelope) {
	if req.Level <= s.opts.AutoMaxLevel && !t.Approved {
		// Below the auto-approve ceiling: record and requeue once
		// with Approved=true so the executor proceeds.
		s.event(id, "task_auto_approved", fmt.Sprintf("L%d %s", req.Level, req.Subject))
		if ok, err := s.store.TransitionTask(id, string(StatusRunning), string(StatusQueued),
			map[string]any{"approved": 1}); err == nil && ok {
			_, _ = s.queue.Enqueue(id)
			return
		}
	}
	approvalID := newID("approval-")
	_ = s.store.CreateApproval(&storage.Approval{
		ID: approvalID, TaskID: id, WorkflowID: t.WorkflowID,
		Level: req.Level, Subject: req.Subject, Detail: req.Detail,
	})
	if env.Status != EnvelopeNeedsApproval {
		env = NeedsApproval(req.Subject)
	}
	env.TaskID = id
	ok, err := s.store.TransitionTask(id, string(StatusRunning), string(StatusWaitingApproval),
		map[string]any{"result_json": mustJSON(env)})
	if err != nil || !ok {
		s.log.Error("task_suspend_failed", "task", id, "err", fmt.Sprint(err))
		return
	}
	s.event(id, "task_waiting_approval", fmt.Sprintf("L%d %s", req.Level, req.Subject))
	s.notify(id)
	// Lease released by executeOne's defer: approval never blocks
	// the queue or holds the model.
}

func (s *Service) finish(id string, status Status, env Envelope, errCode, usage string) {
	env.TaskID = id
	set := map[string]any{"result_json": mustJSON(env.Normalize()), "error_code": errCode}
	if usage != "" {
		set["usage_json"] = usage
	}
	ok, err := s.store.TransitionTask(id, string(StatusRunning), string(status), set)
	if err != nil || !ok {
		s.log.Error("task_finish_failed", "task", id, "status", string(status), "err", fmt.Sprint(err))
		return
	}
	s.event(id, "task_"+string(status), truncate(env.Summary, 160))
	s.notify(id)
}

func (s *Service) event(taskID, kind, detail string) {
	_ = s.store.AppendEvent(taskID, "", kind, detail)
	if s.bus != nil {
		s.bus.Publish(obs.Event{Type: kind, NodeID: taskID,
			Data: map[string]any{"task_id": taskID, "detail": detail}})
	}
	s.log.Info(kind, "task", taskID, "detail", detail)
}

func (s *Service) notify(id string) {
	s.mu.Lock()
	waiters := s.waiters[id]
	delete(s.waiters, id)
	s.mu.Unlock()
	for _, ch := range waiters {
		close(ch)
	}
}

func mustJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return `{"status":"failed","summary":"result encode failed","artifacts":[]}`
	}
	return string(raw)
}

func truncate(s string, max int) string {
	if r := []rune(s); len(r) > max {
		return string(r[:max])
	}
	return s
}
