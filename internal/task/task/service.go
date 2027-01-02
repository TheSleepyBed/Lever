package task

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"lever/internal/infrastructure/errcode"
	"lever/internal/infrastructure/storage"
	"lever/internal/model/lease"
	"lever/internal/observability/obs"
	"lever/internal/task/queue"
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
	Role       string
	Title      string
	Objective  string
	Context    string
	ParentID   string
	WorkflowID string
	// ConversationID binds the dispatch to its main-agent
	// conversation (Phase 1); empty = unbound/legacy.
	ConversationID string
	IdempotencyKey string
	TimeoutMs      int
}

type Options struct {
	HeartbeatInterval time.Duration
	DefaultTimeoutMs  int
	MaxQueueDepth     int
	AutoMaxLevel      int // approvals at/below this level auto-pass
	// CancelGrace bounds how long executeOne waits, after the
	// execution ctx ends (timeout/cancel/lease loss/shutdown),
	// for the executor to confirm it stopped. Past it the task is
	// marked unknown (executor_unresponsive): the executor may
	// still be acting, so the model lease is NOT released to new
	// work until it actually returns. Zero means 30s.
	CancelGrace time.Duration
	// PermissionMode, when set, reports the current permission
	// mode ("readonly" | "approval" | "full") at call time. It
	// gates the task path: readonly rejects write-capable roles,
	// approval suspends them for a card, full pre-approves.
	// Nil preserves the legacy level-only behaviour (tests and
	// embedders that gate elsewhere); production wiring in
	// compose always sets it.
	PermissionMode func() string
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
	permMode func() string
	// approvedHash binds a human approval to the exact task
	// content approved (role+objective+context). In-memory only:
	// after a restart an approved-but-not-yet-run task has no
	// recorded hash and is re-suspended for a fresh card rather
	// than executed on an unverifiable approval (fail-closed),
	// unless the mode is full or it was pre-approved internally
	// in this process.
	approvedHash map[string]string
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

// SetPermissionModeProvider installs/replaces the permission-mode
// source (compose wires policy.LoadPermissions(dataDir).Mode here).
func (s *Service) SetPermissionModeProvider(fn func() string) {
	s.mu.Lock()
	s.permMode = fn
	s.mu.Unlock()
}

// permissionMode returns the current mode and whether a provider
// is wired at all. Unknown values fail closed to "approval".
func (s *Service) permissionMode() (string, bool) {
	s.mu.Lock()
	fn := s.permMode
	s.mu.Unlock()
	if fn == nil {
		return "", false
	}
	switch mode := fn(); mode {
	case "readonly", "full":
		return mode, true
	default:
		return "approval", true
	}
}

// roleWrites reports whether the preset's tool set can mutate the
// workspace or run commands (file_write / shell). Such roles are
// the ones permission modes must gate; read-only roles
// (researcher/analyst/reviewer/planner) never write.
func roleWrites(p RolePreset) bool {
	for _, t := range p.Tools {
		if t == "file_write" || t == "shell" || t == "run_command" {
			return true
		}
	}
	return false
}

// taskContentHash binds an approval to what was approved.
func taskContentHash(t *storage.Task) string {
	sum := sha256.Sum256([]byte(t.Role + "\x00" + t.Objective + "\x00" + t.Context))
	return hex.EncodeToString(sum[:])
}

func (s *Service) recordApprovedHash(t *storage.Task) {
	s.mu.Lock()
	s.approvedHash[t.ID] = taskContentHash(t)
	s.mu.Unlock()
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
		permMode: opts.PermissionMode, approvedHash: map[string]string{},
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
	return s.submit(req, false)
}

// SubmitInternal is Submit for workflow-internal dispatch whose
// node already passed the workflow policy gate. preApproved=true
// records that gate's approval on the task so it is not carded a
// second time. It is a separate method (not a SubmitRequest field)
// so API/model callers of Submit cannot forge the internal origin.
// Readonly mode still rejects write-capable roles even here: a
// container/node approval must never override readonly.
func (s *Service) SubmitInternal(req SubmitRequest, preApproved bool) (*storage.Task, error) {
	return s.submit(req, preApproved)
}

func (s *Service) submit(req SubmitRequest, preApproved bool) (*storage.Task, error) {
	if strings.TrimSpace(req.Objective) == "" {
		return nil, errors.New("task: objective is required")
	}
	if req.Role == "" {
		req.Role = "researcher"
	}
	preset, ok := s.roles[req.Role]
	if !ok || !ValidRole(req.Role) {
		return nil, fmt.Errorf("task: unknown role preset %q (want one of %s)",
			req.Role, strings.Join(Roles, ", "))
	}
	mode, gated := s.permissionMode()
	if gated && mode == "readonly" && roleWrites(preset) {
		return nil, fmt.Errorf("task: readonly permission mode rejects write-capable role %q", req.Role)
	}
	if s.queue.Len() >= s.opts.MaxQueueDepth && s.opts.MaxQueueDepth > 0 {
		return nil, queue.ErrFull
	}
	approved := preApproved || (gated && mode == "full")
	t := &storage.Task{
		ID: newID("task-"), Role: req.Role, Title: req.Title,
		Objective: req.Objective, Context: req.Context,
		ParentID: req.ParentID, WorkflowID: req.WorkflowID,
		ConversationID: req.ConversationID,
		Status:         string(StatusQueued), IdempotencyKey: req.IdempotencyKey,
		TimeoutMs: req.TimeoutMs, Approved: approved,
	}
	created, err := s.store.CreateTask(t)
	if err != nil {
		return nil, err
	}
	if approved {
		s.recordApprovedHash(t)
		if !created && !t.Approved && t.Status == string(StatusQueued) {
			// Idempotent reuse of a not-yet-approved queued task:
			// record the approval on the existing row.
			_, _ = s.transition(t.ID, Status(t.Status), Status(t.Status),
				map[string]any{"approved": 1})
			t.Approved = true
		}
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

// UpdateTitleContext applies a queued task's title/context edit
// (migration M2: the API handler used to run this as bare SQL
// against the tasks table). A nil field is left unchanged;
// title is written before context and a title failure stops the
// edit, exactly as the former handler did. The queued-only rule
// stays with the caller for now (application-layer tasks domain
// is migration M7).
func (s *Service) UpdateTitleContext(id string, title, context *string) error {
	if title != nil {
		if err := s.store.UpdateTaskTitle(id, *title); err != nil {
			return err
		}
	}
	if context != nil {
		if err := s.store.UpdateTaskContext(id, *context); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) List(status string, limit int) ([]*storage.Task, error) {
	return s.store.ListTasks(status, limit)
}

func (s *Service) QueueSnapshot() []string { return s.queue.Snapshot() }
func (s *Service) Lease() lease.Snapshot {
	if s.lease == nil {
		return lease.Snapshot{}
	}
	return s.lease.Current()
}

// ReleaseLeaseIfHolder frees the model lease when holder still
// names id (stale holder of an ended/cancelled task). It never
// steals another holder's lease.
func (s *Service) ReleaseLeaseIfHolder(id string) {
	if s.lease != nil && s.lease.Current().Holder == id {
		_ = s.lease.Release(id)
	}
}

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
		env.Summary = "Task is waiting for human approval"
	case StatusCompleted:
		env.Status = EnvelopeOK
		env.Summary = "Task completed"
	case StatusFailed, StatusCancelled, StatusUnknown:
		env.Status = EnvelopeFailed
		code := t.ErrorCode
		if code == "" {
			code = map[string]string{
				string(StatusFailed):    "task_failed",
				string(StatusCancelled): "cancelled",
				string(StatusUnknown):   "interrupted",
			}[t.Status]
		}
		env.Summary = "Task " + map[string]string{
			string(StatusFailed): "failed", string(StatusCancelled): "cancelled",
			string(StatusUnknown): "outcome unconfirmed (execution interrupted, not auto-rerun)",
		}[t.Status] + " (" + code + ")"
		env.Data = map[string]any{"error_code": code, "error": env.Summary}
	default:
		env.Status = EnvelopeFailed
		env.Summary = "Task not finished yet, current status: " + t.Status
		env.NextHint = "Use wait to block or status to query"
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
//
// The persisted half is one transaction (M12 step 6): pending
// approval rows, the cancel flag / cancelled transition and
// the event commit together, decided from the task's status
// re-read under the write lock — so Cancel racing Approve in
// another process produces exactly one consistent outcome.
func (s *Service) Cancel(id string) error {
	t, err := s.store.GetTask(id)
	if err != nil {
		return err
	}
	if Status(t.Status).Terminal() {
		return fmt.Errorf("task: %s already %s", id, Status(t.Status))
	}
	env := Failed("Task cancelled", "")
	env.Data = map[string]any{"error_code": errcode.Cancelled, "error": "Task cancelled"}
	env.TaskID = id
	transitioned := false
	err = s.store.InTx(func(tx *storage.Tx) error {
		cur, err := tx.GetTask(id)
		if err != nil {
			return err
		}
		st := Status(cur.Status)
		// Cancelling the task cancels its pending approval
		// card too: the approval centre must not keep an
		// actionable card for a task that will never run.
		if _, err := tx.DecideApprovalsByTask(id, "cancelled", "task-cancelled"); err != nil {
			return err
		}
		if err := tx.SetCancelRequested(id); err != nil {
			return err
		}
		switch st {
		case StatusQueued, StatusWaitingApproval, StatusPlanning:
			// Planning = claimed, waiting for the lease,
			// executor not started. The status was re-read
			// under the write lock, so this CAS is the
			// decision point against executeOne's claim
			// and a concurrent Approve.
			if err := CheckTransition(st, StatusCancelled); err != nil {
				return err
			}
			ok, err := tx.TransitionTask(id, string(st), string(StatusCancelled),
				map[string]any{"result_json": mustJSON(env), "error_code": errcode.Cancelled})
			if err != nil {
				return err
			}
			transitioned = ok
			if ok {
				return tx.AppendEvent(id, "", "task_cancelled", "")
			}
		}
		// running/unknown/terminal-by-race: the flag + row
		// cancellation above are the persisted half; the
		// execution loop observes ctx/flag and writes the
		// cancelled transition itself.
		return nil
	})
	if err != nil {
		return err
	}
	s.queue.Remove(id)
	s.mu.Lock()
	cancel := s.running[id]
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if transitioned {
		s.ReleaseLeaseIfHolder(id)
		s.publishEvent(id, "task_cancelled", "")
		s.notify(id)
	}
	return nil
}

// Delete removes a terminal (or unknown) task card and its
// events/steps. Non-terminal tasks must be cancelled first;
// unknown is deletable because the human owns the record and may
// have verified side effects manually. Pending approval rows
// are cancelled in the same transaction as the delete, so no
// actionable orphan card survives the task.
func (s *Service) Delete(id string) error {
	t, err := s.store.GetTask(id)
	if err != nil {
		return err
	}
	st := Status(t.Status)
	if !st.Terminal() && st != StatusUnknown {
		return fmt.Errorf("task: %s is %s, cancel it before deleting", id, st)
	}
	s.queue.Remove(id)
	deleted := false
	err = s.store.InTx(func(tx *storage.Tx) error {
		if _, err := tx.DecideApprovalsByTask(id, "cancelled", "task-cancelled"); err != nil {
			return err
		}
		var err error
		deleted, err = tx.DeleteTaskRows(id)
		return err
	})
	if err != nil {
		return err
	}
	if !deleted {
		return fmt.Errorf("task: %s not found", id)
	}
	s.mu.Lock()
	delete(s.approvedHash, id)
	s.mu.Unlock()
	s.notify(id)
	return nil
}

// Approve resolves a waiting_approval task: approved re-queues it
// (executor sees Approved=true), rejected fails it. The lease is
// not held while waiting, so this never blocks other tasks.
//
// One transaction (M12 step 6): pending approval rows decided
// (count validated — zero decided while the task is waiting
// is an inconsistency and rolls back instead of silently
// approving card-less), task transition and event commit
// together. Concurrent Approve/Cancel in another process
// serializes on BEGIN IMMEDIATE; the loser re-reads the
// resolved status and errors.
func (s *Service) Approve(id string, approved bool, by string) error {
	status := "rejected"
	if approved {
		status = "approved"
	}
	var task *storage.Task
	err := s.store.InTx(func(tx *storage.Tx) error {
		cur, err := tx.GetTask(id)
		if err != nil {
			return err
		}
		if Status(cur.Status) != StatusWaitingApproval {
			return fmt.Errorf("task: %s is %s, not waiting_approval", id, cur.Status)
		}
		task = cur
		decided, err := tx.DecideApprovalsByTask(id, status, by)
		if err != nil {
			return err
		}
		if decided == 0 {
			return fmt.Errorf("task: %s is waiting_approval but has no pending approval row; refusing to decide card-less", id)
		}
		if approved {
			if err := CheckTransition(StatusWaitingApproval, StatusQueued); err != nil {
				return err
			}
			ok, err := tx.TransitionTask(id, string(StatusWaitingApproval),
				string(StatusQueued),
				map[string]any{"approved": 1, "cancel_requested": 0})
			if err != nil || !ok {
				return fmt.Errorf("task: requeue approved %s: ok=%v err=%w", id, ok, err)
			}
			return tx.AppendEvent(id, "", "task_approved", by)
		}
		env := Failed("Approval rejected, task terminated", "Re-dispatch with an explanation if this should continue")
		env.TaskID = id
		if err := CheckTransition(StatusWaitingApproval, StatusFailed); err != nil {
			return err
		}
		ok, err := tx.TransitionTask(id, string(StatusWaitingApproval),
			string(StatusFailed),
			map[string]any{"result_json": mustJSON(env), "error_code": errcode.ApprovalRejected})
		if err != nil || !ok {
			return fmt.Errorf("task: reject %s: ok=%v err=%w", id, ok, err)
		}
		return tx.AppendEvent(id, "", "task_approval_rejected", by)
	})
	if err != nil {
		return err
	}
	if approved {
		// Bind the approval to the exact content approved; a
		// later content change re-suspends instead of executing
		// something the human never saw.
		s.recordApprovedHash(task)
		s.publishEvent(id, "task_approved", by)
		_, _ = s.queue.Enqueue(id)
		return nil
	}
	s.mu.Lock()
	delete(s.approvedHash, id)
	s.mu.Unlock()
	s.publishEvent(id, "task_approval_rejected", by)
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
	// Planning claims from a dead process never started an
	// executor: back to queued, not unknown.
	if n, rerr := s.store.RequeueStalePlanning(time.Now().Add(-s.lease.TTL())); rerr == nil && n > 0 {
		s.log.Warn("tasks_planning_requeued", "count", n)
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
		// Resource gate: hold dispatch (task stays queued in the
		// store) until resources recover. A task cancelled while
		// it waits at the gate must not head-of-line block the
		// queue: re-check its state each pass and skip it.
		skip := false
		for {
			if t, gerr := s.store.GetTask(id); gerr != nil ||
				Status(t.Status) != StatusQueued || t.CancelRequested {
				skip = true
				break
			}
			allow, reason := s.dispatchAllowed()
			if allow {
				break
			}
			s.log.Warn("task_dispatch_paused_resource", "task", id, "reason", reason)
			select {
			case <-ctx.Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
		}
		if skip {
			continue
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
			if n, err := s.store.RequeueStalePlanning(time.Now().Add(-s.lease.TTL())); err == nil && n > 0 {
				s.log.Warn("tasks_planning_requeued", "count", n)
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

// transition is the ONLY task-state mutation entry in the Task
// Engine: it validates against the state machine (task.go)
// before the storage CAS. Illegal moves return an error, never
// silently write. External modules must go through Service
// methods, never store.TransitionTask directly.
func (s *Service) transition(id string, from, to Status, set map[string]any) (bool, error) {
	if err := CheckTransition(from, to); err != nil {
		s.log.Error("task_illegal_transition", "task", id, "from", string(from), "to", string(to))
		return false, err
	}
	return s.store.TransitionTask(id, string(from), string(to), set)
}

// heartbeatInterval bounds TouchTask/lease heartbeat cadence so a
// waiting or running task is never reaped as stale: at most TTL/3.
func (s *Service) heartbeatInterval() time.Duration {
	interval := s.opts.HeartbeatInterval
	if interval <= 0 {
		interval = 10 * time.Second
	}
	if s.lease != nil {
		if ttl := s.lease.TTL(); ttl > 0 && interval > ttl/3 {
			interval = ttl / 3
		}
	}
	if interval <= 0 {
		interval = time.Millisecond
	}
	return interval
}

func (s *Service) executeOne(ctx context.Context, id string) {
	t, err := s.store.GetTask(id)
	if err != nil || Status(t.Status) != StatusQueued || t.CancelRequested {
		return // claimed/cancelled elsewhere
	}
	// Claim before lease: FIFO head holds its place; approval
	// waits are not in this queue, so they cannot block it.
	ok, err := s.transition(id, StatusQueued, StatusPlanning, nil)
	if err != nil || !ok {
		return
	}
	s.event(id, "task_planning", t.Role)
	// While waiting for the lease the claim must heartbeat, or the
	// stale-recovery sweep would mistake a normally-queued task
	// (chat holding the lease > TTL is routine) for a dead one.
	// A cancel in this window must also take effect before the
	// executor ever starts, so poll the cancel flag and abort
	// the lease wait.
	acquireCtx, acquireCancel := context.WithCancel(ctx)
	planDone := make(chan struct{})
	go func() {
		tick := time.NewTicker(s.heartbeatInterval())
		defer tick.Stop()
		poll := time.NewTicker(50 * time.Millisecond)
		defer poll.Stop()
		for {
			select {
			case <-planDone:
				return
			case <-tick.C:
				_ = s.store.TouchTask(id)
			case <-poll.C:
				if fresh, gerr := s.store.GetTask(id); gerr == nil &&
					(fresh.CancelRequested || Status(fresh.Status) == StatusCancelled) {
					acquireCancel()
					return
				}
			}
		}
	}()
	acquireErr := s.lease.Acquire(acquireCtx, id)
	close(planDone)
	acquireCancel()
	if acquireErr != nil {
		if fresh, gerr := s.store.GetTask(id); gerr == nil &&
			(fresh.CancelRequested || Status(fresh.Status) == StatusCancelled) {
			// Cancelled while waiting: never execute. Cancel()
			// may already have CAS'd planning->cancelled.
			if Status(fresh.Status) == StatusPlanning {
				env := Failed("Task cancelled", "")
				env.Data = map[string]any{"error_code": errcode.Cancelled, "error": "Task cancelled"}
				s.finish(id, StatusCancelled, env, "cancelled", "")
			}
			return
		}
		// Shutting down while waiting for the lease: put it back
		// for the next start.
		_, _ = s.transition(id, StatusPlanning, StatusQueued, nil)
		return
	}
	// Lease held from here. It is released on every path EXCEPT a
	// zombie executor, where release is deferred until the
	// executor goroutine actually returns (see below).
	leaseHeld := true
	defer func() {
		if leaseHeld {
			_ = s.lease.Release(id)
		}
	}()
	s.event(id, "lease_acquired", id)

	// Cancel may have landed between claim and lease grant.
	if fresh, gerr := s.store.GetTask(id); gerr == nil && fresh != nil {
		t = fresh
		if fresh.CancelRequested || Status(fresh.Status) == StatusCancelled {
			if Status(fresh.Status) == StatusPlanning {
				env := Failed("Task cancelled", "")
				env.Data = map[string]any{"error_code": errcode.Cancelled, "error": "Task cancelled"}
				s.finish(id, StatusCancelled, env, "cancelled", "")
			}
			return
		}
		if Status(fresh.Status) != StatusPlanning {
			return // resolved elsewhere; lease released by defer
		}
	}

	if ok, err := s.transition(id, StatusPlanning, StatusRunning, nil); err != nil || !ok {
		// Never leave the task stuck in planning with the lease
		// about to be released: fail it visibly with the cause.
		// (If Cancel won the CAS race the row is already
		// cancelled and this transition simply does not apply.)
		if fresh, gerr := s.store.GetTask(id); gerr == nil &&
			Status(fresh.Status) == StatusCancelled {
			return
		}
		msg := fmt.Sprintf("Sub-agent did not start: state transition planning->running failed ok=%v err=%v", ok, err)
		s.log.Error("task_running_transition_failed", "task", id, "err", msg)
		env := Failed(msg, "Check the store is writable, then re-dispatch")
		env.TaskID = id
		env.Data = map[string]any{"error_code": errcode.StateTransitionFailed, "error": msg}
		_, _ = s.transition(id, StatusPlanning, StatusFailed,
			map[string]any{"result_json": mustJSON(env), "error_code": errcode.StateTransitionFailed, "approved": 0})
		s.event(id, "task_failed", "state_transition_failed: "+msg)
		s.notify(id)
		return
	}
	s.event(id, "task_running", t.Role)
	if fresh, ferr := s.store.GetTask(id); ferr == nil && fresh != nil {
		t = fresh
	}
	preset := s.roles[t.Role]

	// Permission-mode gate (re-checked at execution: the mode may
	// have changed while queued, and recovered tasks bypass
	// Submit). Readonly never runs a write-capable role, approval
	// never does, whatever a stale approved flag says.
	if mode, gated := s.permissionMode(); gated {
		switch {
		case mode == "readonly" && roleWrites(preset):
			msg := fmt.Sprintf("Read-only permission mode rejects write-role %q tasks (not executed)", t.Role)
			env := Failed(msg, "Switch the permission mode, then re-dispatch")
			env.Data = map[string]any{"error_code": errcode.PolicyDenied, "error": msg}
			s.finish(id, StatusFailed, env, "policy_denied", "")
			return
		case mode == "full":
			t.Approved = true // full access: no task card
			s.recordApprovedHash(t)
		case mode == "approval" && roleWrites(preset) && !t.Approved:
			level := preset.PermissionLevel
			if level < 2 {
				level = 2
			}
			s.suspendForApproval(id, t, ApprovalRequest{
				Level: level,
				Subject: fmt.Sprintf("%s 子任务需要审批（工具 %s）：%s",
					t.Role, strings.Join(preset.Tools, ","), truncate(t.Objective, 120)),
				Detail: t.Objective,
			}, Envelope{})
			return
		case mode == "approval" && t.Approved:
			// Approval must bind to the approved content. No
			// recorded hash (restart) or a changed objective
			// means re-card, never execute on trust.
			s.mu.Lock()
			want, recorded := s.approvedHash[id]
			s.mu.Unlock()
			if roleWrites(preset) && (!recorded || want != taskContentHash(t)) {
				_, _ = s.transition(id, StatusRunning, StatusRunning,
					map[string]any{"approved": 0})
				t.Approved = false
				s.suspendForApproval(id, t, ApprovalRequest{
					Level: 2,
					Subject: fmt.Sprintf("%s 子任务审批内容已变化或无法核对，需重新审批：%s",
						t.Role, truncate(t.Objective, 120)),
					Detail: t.Objective,
				}, Envelope{})
				return
			}
		}
	}

	timeout := t.TimeoutMs
	if timeout <= 0 {
		timeout = s.opts.DefaultTimeoutMs
	}
	if preset.TimeoutMs > 0 && (timeout <= 0 || preset.TimeoutMs < timeout) {
		timeout = preset.TimeoutMs
	}
	// Correlation identity for everything this task spawns
	// (agent session, gateway calls, tool calls): existing ids
	// only — task id, its workflow and dispatching parent
	// (ADR-0010). Merged over any caller trace.
	execCtx := obs.WithTrace(ctx, obs.Trace{
		TaskID: id, ParentTaskID: t.ParentID, WorkflowID: t.WorkflowID,
	})
	var cancel context.CancelFunc
	if timeout > 0 {
		execCtx, cancel = context.WithTimeout(execCtx, time.Duration(timeout)*time.Millisecond)
	} else {
		execCtx, cancel = context.WithCancel(execCtx)
	}
	s.mu.Lock()
	s.running[id] = cancel
	s.mu.Unlock()
	// Heartbeat keeps the lease ours; losing it cancels execution.
	hbDone := make(chan struct{})
	go func() {
		tick := time.NewTicker(s.heartbeatInterval())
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

	type execResult struct {
		env Envelope
		err error
	}
	resCh := make(chan execResult, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				resCh <- execResult{Envelope{}, fmt.Errorf("executor panic: %v", r)}
			}
		}()
		env, err := s.exec.Execute(execCtx, t, preset)
		resCh <- execResult{env, err}
	}()
	var env Envelope
	var execErr error
	zombie := false
	select {
	case r := <-resCh:
		env, execErr = r.env, r.err
	case <-execCtx.Done():
		grace := s.opts.CancelGrace
		if grace <= 0 {
			grace = 30 * time.Second
		}
		select {
		case r := <-resCh:
			env, execErr = r.env, r.err
		case <-time.After(grace):
			zombie = true
		}
	}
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
	if !zombie {
		close(hbDone)
		if ur, ok := s.exec.(UsageReporter); ok {
			usage = ur.LastUsageJSON()
		}
	}

	switch {
	case zombie:
		// The executor did not confirm stopping: it may still be
		// calling the model or writing files. Mark unknown (not
		// failed — retry is NOT known-safe) and keep the model
		// lease until the goroutine truly returns; the heartbeat
		// goroutine stays alive for exactly that. Only then is
		// the lease released to the next task/chat.
		cause := "cancellation"
		if ctx.Err() != nil {
			cause = "service stop"
		} else if timedOut {
			cause = fmt.Sprintf("timeout (timeout_ms=%d)", timeout)
		}
		msg := fmt.Sprintf("Sub-agent did not confirm stopping within the grace period after %s; outcome unconfirmed (executor_unresponsive); the model lease is held until it really exits and nothing is auto-rerun", cause)
		env = Failed(msg, "Check side effects manually before deciding whether to re-dispatch; check whether dsh/the model is stuck")
		env.Data = map[string]any{"error_code": errcode.ExecutorUnresponsive, "error": msg}
		leaseHeld = false // release deferred to zombie waiter below
		s.finishKeepLease(id, StatusUnknown, env, "executor_unresponsive", usage)
		go func() {
			<-resCh
			close(hbDone)
			_ = s.lease.Release(id)
			s.log.Warn("zombie_executor_returned_lease_released", "task", id)
			s.event(id, "zombie_executor_returned", "executor finally returned; model lease released")
		}()
	case cancelled && ctx.Err() == nil:
		env = Failed("Task cancelled", "")
		env.Data = map[string]any{"error_code": errcode.Cancelled, "error": "Task cancelled"}
		s.finish(id, StatusCancelled, env, "cancelled", usage)
	case timedOut:
		msg := fmt.Sprintf("Task timed out (timeout_ms=%d); execution terminated", timeout)
		env = Failed(msg, "Shrink the task scope and re-dispatch")
		env.Data = map[string]any{"error_code": errcode.Timeout, "error": msg}
		s.finish(id, StatusFailed, env, "timeout", usage)
	default:
		if req, isApproval := AsNeedsApproval(execErr); isApproval {
			s.suspendForApproval(id, t, *req, env)
			return
		}
		if execErr != nil {
			code := errcode.ExecutorError
			if strings.Contains(execErr.Error(), "executor panic:") {
				code = errcode.ExecutorPanic
			}
			msg := "Execution failed: " + truncate(execErr.Error(), 4000)
			env = Failed(msg, "")
			env.Data = map[string]any{"error_code": code, "error": msg}
			s.finish(id, StatusFailed, env, code, usage)
			return
		}
		env = env.Normalize()
		env.TaskID = id
		if env.Status == EnvelopeNeedsApproval {
			s.suspendForApproval(id, t, ApprovalRequest{
				Level: preset.PermissionLevel, Subject: env.Summary}, env)
			return
		}
		if env.Status == EnvelopeOK || env.Status == EnvelopePartial {
			// Partial success is a terminal return, not a
			// failure: the task completes and the envelope
			// keeps status=partial so the main-agent review
			// and the task centre report it as partial
			// (Phase 4), never rounded up to ok.
			s.finish(id, StatusCompleted, env, "", usage)
		} else {
			// Preserve the executor's specific error_code
			// (subagent_no_output, dsh_exit, provider_error...)
			// instead of flattening every failure to task_failed.
			code := errcode.TaskFailed
			if env.Data != nil {
				if c, ok := env.Data["error_code"].(string); ok && c != "" {
					code = c
				}
			}
			s.finish(id, StatusFailed, env, code, usage)
		}
	}
}

func (s *Service) suspendForApproval(id string, t *storage.Task, req ApprovalRequest, env Envelope) {
	// Auto-approve ceiling applies only outside permission-mode
	// gating, or to read-only roles within it: in approval mode a
	// write-capable role always gets a human card, even if
	// AutoMaxLevel was configured above its level.
	mode, gated := s.permissionMode()
	autoOK := req.Level <= s.opts.AutoMaxLevel &&
		(!gated || mode == "full" || !roleWrites(s.roles[t.Role]))
	if autoOK && !t.Approved {
		// Below the auto-approve ceiling: record and requeue once
		// with Approved=true so the executor proceeds.
		s.event(id, "task_auto_approved", fmt.Sprintf("L%d %s", req.Level, req.Subject))
		s.recordApprovedHash(t)
		if ok, err := s.transition(id, StatusRunning, StatusQueued,
			map[string]any{"approved": 1}); err == nil && ok {
			_, _ = s.queue.Enqueue(id)
			return
		}
	}
	if env.Status != EnvelopeNeedsApproval {
		env = NeedsApproval(req.Subject)
	}
	env.TaskID = id
	// One transaction (M12 step 6): approval row + task
	// running->waiting_approval + event. Any failure rolls
	// all of it back — no waiting task without a card, no
	// pending orphan row — and the task is failed visibly
	// instead of hanging in running.
	detail := fmt.Sprintf("L%d %s", req.Level, req.Subject)
	err := s.store.InTx(func(tx *storage.Tx) error {
		if err := tx.CreateApproval(&storage.Approval{
			ID: newID("approval-"), TaskID: id, WorkflowID: t.WorkflowID,
			Level: req.Level, Subject: req.Subject, Detail: req.Detail,
		}); err != nil {
			return err
		}
		if err := CheckTransition(StatusRunning, StatusWaitingApproval); err != nil {
			return err
		}
		ok, err := tx.TransitionTask(id, string(StatusRunning),
			string(StatusWaitingApproval),
			map[string]any{"result_json": mustJSON(env)})
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("task %s no longer running", id)
		}
		return tx.AppendEvent(id, "", "task_waiting_approval", detail)
	})
	if err != nil {
		msg := fmt.Sprintf("Suspending for approval failed (err=%v); the task is marked failed instead of stuck in running", err)
		s.log.Error("task_suspend_failed", "task", id, "err", msg)
		fenv := Failed(msg, "Check the store, then re-dispatch")
		fenv.Data = map[string]any{"error_code": errcode.StateTransitionFailed, "error": msg}
		s.finish(id, StatusFailed, fenv, "state_transition_failed", "")
		return
	}
	s.publishEvent(id, "task_waiting_approval", detail)
	s.notify(id)
	// Lease released by executeOne's defer: approval never blocks
	// the queue or holds the model.
}

func (s *Service) finish(id string, status Status, env Envelope, errCode, usage string) {
	s.finishRelease(id, status, env, errCode, usage, true)
}

// finishKeepLease is finish for the zombie path: the task is
// resolved as unknown but the model lease stays held until the
// executor goroutine actually returns.
func (s *Service) finishKeepLease(id string, status Status, env Envelope, errCode, usage string) {
	s.finishRelease(id, status, env, errCode, usage, false)
}

func (s *Service) finishRelease(id string, status Status, env Envelope, errCode, usage string, release bool) {
	env.TaskID = id
	// Approval is one-time: consumed by this execution attempt,
	// success or failure. A retry must be approved again.
	s.mu.Lock()
	delete(s.approvedHash, id)
	s.mu.Unlock()
	set := map[string]any{"result_json": mustJSON(env.Normalize()), "error_code": errCode, "approved": 0}
	if usage != "" {
		set["usage_json"] = usage
	}
	ok, err := s.transition(id, StatusRunning, status, set)
	if err != nil || !ok {
		// The row may sit in another non-terminal state (planning /
		// waiting_approval / unknown): finish from there so the
		// task never hangs non-terminal with no owner. Terminal
		// rows are left alone (already resolved elsewhere).
		if fresh, gerr := s.store.GetTask(id); gerr == nil && fresh != nil &&
			!Status(fresh.Status).Terminal() && fresh.Status != string(status) {
			if ok2, err2 := s.transition(id, Status(fresh.Status), status, set); err2 == nil && ok2 {
				ok = true
			} else {
				s.log.Error("task_finish_failed", "task", id, "status", string(status),
					"from", fresh.Status, "err", fmt.Sprint(err2))
			}
		} else {
			s.log.Error("task_finish_failed", "task", id, "status", string(status), "err", fmt.Sprint(err))
		}
		if !ok {
			return
		}
	}
	if release && (status.Terminal() || status == StatusUnknown) {
		s.ReleaseLeaseIfHolder(id)
	}
	s.event(id, "task_"+string(status), truncate(env.Summary, 160))
	s.notify(id)
}

func (s *Service) event(taskID, kind, detail string) {
	_ = s.store.AppendEvent(taskID, "", kind, detail)
	s.publishEvent(taskID, kind, detail)
}

// publishEvent is the in-process half of event (bus + log).
// Transactional paths insert the durable event row inside
// their transaction and publish only after commit, so a
// rolled-back change never announces itself.
func (s *Service) publishEvent(taskID, kind, detail string) {
	level, code, source := obs.Classify(kind, detail)
	if s.bus != nil {
		s.bus.Publish(obs.Event{Type: kind, NodeID: taskID, TaskID: taskID,
			Level: level, Code: code, Source: source,
			Data: map[string]any{"task_id": taskID, "detail": detail}})
	}
	if level == "error" {
		s.log.Error(kind, "task", taskID, "detail", detail, "code", code)
	} else {
		s.log.Info(kind, "task", taskID, "detail", detail)
	}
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
