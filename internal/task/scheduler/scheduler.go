// Package scheduler is the P0 serial execution kernel.
//
// One goroutine (Run) dispatches nodes one at a time across all queued
// workflows, round-robin, respecting DependsOn order. Serial dispatch is
// deliberate (scheme 3.1: single local model, disposable per-node
// context; time is traded for memory). A workflow suspended on an
// approval node never blocks the queue: the scheduler skips it and runs
// other workflows until Approve is called (scheme 16.3).
//
// The scheduler depends only on kernel/workflow types, obs and
// its own Executor/Store interfaces
// interface. It deliberately does not import policy/tools/provider:
// preset/permission validation and actual node execution live behind
// Executor (assembled in cmd/agent), so this package stays a pure
// state-machine driver. Submit therefore performs structural validation
// only (unique ids, known dependencies, acyclicity); enum/preset/policy
// validation is the caller's job before Submit.
//
// Persistence discipline (scheme 3.2): a node run row is written
// (StartNodeRun) before the Executor is invoked, and finished after.
// If the run row cannot be written the node is failed without executing,
// because an unrecorded side effect is exactly what the "unknown" state
// exists to avoid. A node whose executor ignores cancellation past the
// grace period and may have side effects is marked unknown and its
// workflow paused for human review (scheme 16.3: never auto-rerun);
// Approve resolves an unknown node (ok = verified, re-run deliberately;
// not ok = mark failed).
package scheduler

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"lever/internal/infrastructure/errcode"
	"lever/internal/kernel"
	"lever/internal/observability/obs"
	"lever/internal/workflow/workflow"
)

// Executor runs one node. upstream holds the envelopes of the node's
// already-succeeded transitive ancestors only (DependsOn plus binding
// references, closed transitively), keyed by node id — never unrelated
// branches, whose prompt/summary must not leak into this node (P2-2).
// Implementations must honour ctx: on timeout/cancel the
// scheduler cancels ctx and waits a grace period for Execute to return
// as abort confirmation (scheme 16.2: do not dispatch the next job
// until the previous one confirms it stopped).
//
// Returning an envelope with Status "needs_approval" (legacy
// "awaiting_approval" also accepted) suspends the
// node (and only its workflow) until Approve; on approval the node is
// re-executed with Config["approved"]=true so the executor can tell the
// second attempt apart. Approval-type nodes are handled by the
// scheduler itself and never reach the Executor.
type Executor interface {
	Execute(ctx context.Context, wf *workflow.WorkflowRun, n workflow.Node, upstream map[string]*kernel.Envelope) (*kernel.Envelope, error)
}

// Store is the consumer-side repository interface the scheduler
// drives (M12 step 4): exactly the methods it calls, declared
// here so the scheduler never imports the concrete
// infrastructure/state repository. Compose injects the real
// store; tests inject an in-memory fake. A nil Store means
// unwired (Submit reports "no store configured") — callers must
// pass a true nil interface, not a typed nil pointer.
type Store interface {
	CreateWorkflow(w *workflow.WorkflowRun) error
	ListWorkflowsByStatus(statuses ...kernel.WorkflowStatus) ([]*workflow.WorkflowRun, error)
	SetWorkflowStatus(id string, s kernel.WorkflowStatus) error
	StartNodeRun(r *workflow.NodeRun) error
	FinishNodeRun(runID string, s kernel.NodeStatus, out *kernel.Envelope, errCode string) error
	NodeRuns(workflowID string) ([]*workflow.NodeRun, error)
	AppendEvent(workflowID, nodeID, kind, detail string) error
}

type nodeRT struct {
	node     workflow.Node
	status   kernel.NodeStatus
	output   *kernel.Envelope
	attempts int
	runID    string // current/last run row
	approved bool
	// approvedHash binds the approval to the exact content
	// approved (node definition + upstream outputs at approval
	// time). Consumed on dispatch; a mismatch re-suspends.
	approvedHash  string
	awaitingSince time.Time
}

type wfRT struct {
	wf          *workflow.WorkflowRun
	nodes       map[string]*nodeRT
	order       []string
	status      kernel.WorkflowStatus
	terminal    bool
	runningNode string
	cancelNode  context.CancelFunc
	// asyncCancels tracks timer/schedule nodes executing outside
	// the serial step loop (they only wait; they must not block
	// other workflows for up to 7 days).
	asyncCancels    map[string]context.CancelFunc
	cancelRequested bool
}

// Scheduler is safe for concurrent use; Run must be called once.
type Scheduler struct {
	store Store
	exec  Executor
	log   obs.Logger
	m     *obs.Metrics
	bus   *obs.Bus

	mu        sync.Mutex
	wfs       map[string]*wfRT
	queue     []string // workflow ids, round-robin order
	wake      chan struct{}
	running   bool
	memLimit  int64 // admission-control hard limit, bytes; 0 = disabled
	heartbeat time.Duration
	grace     time.Duration
	admitLog  bool                               // admission-blocked already logged for this episode
	gate      func() (allow bool, reason string) // resource gate; nil = always allow
	gateLog   bool
	// zombieDone is closed when a zombie executor goroutine
	// (ignored cancellation past grace) finally returns. While
	// non-nil, no new model node is dispatched anywhere: the
	// zombie may still be calling the single local model.
	zombieDone chan struct{}
}

// WithAdmissionGate installs a resource gate consulted before every
// node dispatch: allow=false pauses dispatch (never fails workflows)
// until the gate opens again (resource danger tier, P5-07).
func WithAdmissionGate(gate func() (bool, string)) Option {
	return func(s *Scheduler) { s.gate = gate }
}

// SetAdmissionGate replaces the resource gate at runtime.
func (s *Scheduler) SetAdmissionGate(gate func() (bool, string)) {
	s.mu.Lock()
	s.gate = gate
	s.mu.Unlock()
	s.signal()
}

// Option configures a Scheduler at construction.
type Option func(*Scheduler)

// WithMemoryLimitBytes sets the admission-control hard limit: before
// dispatching a node to the Executor, process RSS (obs metrics
// process_rss_bytes) is checked; above the limit dispatch pauses (the
// workflow is not failed) until memory falls or the limit is raised.
// cmd/agent should pass config Limits.DaemonRSSHardMB << 20. The
// contract's New signature carries no threshold, hence the option; the
// default (no option) is disabled so library use never surprises.
func WithMemoryLimitBytes(n int64) Option {
	return func(s *Scheduler) { s.memLimit = n }
}

// WithHeartbeatInterval sets how often a node_heartbeat event is
// published while a node executes (default 5s).
func WithHeartbeatInterval(d time.Duration) Option {
	return func(s *Scheduler) {
		if d > 0 {
			s.heartbeat = d
		}
	}
}

// WithCancelGrace sets how long the scheduler waits, after cancelling a
// node's ctx (timeout or workflow cancel), for the Executor to confirm
// it stopped before declaring the node failed/unknown (default 5s).
func WithCancelGrace(d time.Duration) Option {
	return func(s *Scheduler) {
		if d > 0 {
			s.grace = d
		}
	}
}

// New builds a Scheduler per the P0 contract. store, log, m and
// bus may be nil.
func New(store Store, exec Executor, log obs.Logger, m *obs.Metrics, bus *obs.Bus, opts ...Option) *Scheduler {
	s := &Scheduler{
		store:     store,
		exec:      exec,
		log:       log,
		m:         m,
		bus:       bus,
		wfs:       make(map[string]*wfRT),
		wake:      make(chan struct{}, 1),
		heartbeat: 5 * time.Second,
		grace:     5 * time.Second,
	}
	for _, o := range opts {
		o(s)
	}
	return s
}

// SetMemoryLimitBytes adjusts the admission-control limit at runtime
// (0 disables) and wakes the dispatch loop.
func (s *Scheduler) SetMemoryLimitBytes(n int64) {
	s.mu.Lock()
	s.memLimit = n
	s.admitLog = false
	s.mu.Unlock()
	s.signal()
}

func (s *Scheduler) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Submit validates the workflow structure, persists it as ready, and
// enqueues it. An empty workflow ID is generated. Submitting is the
// enqueue point: the stored status is forced to ready regardless of the
// incoming draft/awaiting_approval value, and terminal workflows are
// rejected. Enum/preset/policy validation must happen before Submit
// (policy.ValidateNode); the scheduler checks only graph structure.
func (s *Scheduler) Submit(wf *workflow.WorkflowRun) error {
	if wf == nil {
		return errors.New("scheduler: nil workflow")
	}
	if s.store == nil {
		return errors.New("scheduler: no store configured")
	}
	if s.exec == nil {
		return errors.New("scheduler: no executor configured")
	}
	cp := copyWorkflow(wf)
	if cp.ID == "" {
		cp.ID = "wf-" + randHex(8)
	}
	switch cp.Status {
	case kernel.WorkflowStatusCompleted, kernel.WorkflowStatusCancelled, kernel.WorkflowStatusFailed:
		return fmt.Errorf("scheduler: workflow %s is %s, cannot submit", cp.ID, cp.Status)
	}
	mergeBindingDeps(cp)
	stripForgedApproval(cp)
	if err := validateGraph(cp); err != nil {
		return err
	}
	now := time.Now()
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = now
	}
	cp.UpdatedAt = now
	cp.Status = kernel.WorkflowStatusReady

	// Dup check, persist and register in one critical section:
	// unlocking between check and register let two concurrent
	// Submits of the same ID both pass, and the second register
	// overwrote the first runtime and queued the ID twice, so
	// nodes (and their side effects) replayed (P2-8). Holding mu
	// across one store insert matches the dispatch path, which
	// already writes run rows under mu.
	s.mu.Lock()
	if _, dup := s.wfs[cp.ID]; dup {
		s.mu.Unlock()
		return fmt.Errorf("scheduler: workflow %s already queued", cp.ID)
	}
	if err := s.store.CreateWorkflow(cp); err != nil {
		s.mu.Unlock()
		return fmt.Errorf("scheduler: persist workflow: %w", err)
	}
	// Reflect the assigned id/status back to the caller.
	wf.ID = cp.ID
	wf.Status = cp.Status
	s.registerLocked(cp)
	s.mu.Unlock()
	s.publish("workflow_submitted", cp.ID, "", map[string]any{"title": cp.Title, "nodes": len(cp.Nodes)})
	s.appendEvent(cp.ID, "", "workflow_submitted", cp.Title)
	s.signal()
	return nil
}

// bindingRefPattern mirrors workflow.bindingPattern:
// {{node.output|summary|artifacts|data.key}} references.
var bindingRefPattern = regexp.MustCompile(`\{\{\s*([A-Za-z][A-Za-z0-9_-]*)\.(output|summary|artifacts|data(?:\.[A-Za-z][A-Za-z0-9_]*)?)\s*\}\}`)

// mergeBindingDeps folds {{node.output}}-style binding references
// from inputs/config into DependsOn, so a node that only binds
// (no edge, no depends_on — the shape the agent API teaches) is
// still scheduled after its producer and skipped if it fails.
// The config.subgraph subtree is excluded: inner bindings there
// reference inner nodes, not top-level ones. Unknown references
// become unknown dependencies and validateGraph rejects them at
// Submit instead of the literal placeholder leaking downstream.
func mergeBindingDeps(wf *workflow.WorkflowRun) {
	for i := range wf.Nodes {
		seen := map[string]bool{}
		for _, d := range wf.Nodes[i].DependsOn {
			seen[d] = true
		}
		var walk func(v any)
		walk = func(v any) {
			switch t := v.(type) {
			case string:
				for _, m := range bindingRefPattern.FindAllStringSubmatch(t, -1) {
					if !seen[m[1]] {
						seen[m[1]] = true
						wf.Nodes[i].DependsOn = append(wf.Nodes[i].DependsOn, m[1])
					}
				}
			case map[string]any:
				for k, vv := range t {
					if k == "subgraph" {
						continue
					}
					walk(vv)
				}
			case []any:
				for _, vv := range t {
					walk(vv)
				}
			}
		}
		walk(wf.Nodes[i].Inputs)
		walk(wf.Nodes[i].Config)
	}
}

// stripForgedApproval removes approval markers from submitted
// node definitions: approval is scheduler state granted by a
// human via Approve, never a config/input field the submitter
// (model/agent/API) can set on itself.
func stripForgedApproval(wf *workflow.WorkflowRun) {
	for i := range wf.Nodes {
		delete(wf.Nodes[i].Config, "approved")
		delete(wf.Nodes[i].Inputs, "_approved")
		delete(wf.Nodes[i].Inputs, "_outside_approved")
	}
}

// ancestorIDsLocked returns the transitive ancestors of nodeID
// (DependsOn closed transitively; binding references were folded
// into DependsOn by mergeBindingDeps at Submit/register) in
// topological order, dependencies first. This is the only set of
// nodes whose outputs a node may consume (P2-2): independent
// branches are excluded even if they already succeeded.
func ancestorIDsLocked(rt *wfRT, nodeID string) []string {
	var order []string
	visited := map[string]bool{nodeID: true}
	var visit func(id string)
	visit = func(id string) {
		nrt := rt.nodes[id]
		if nrt == nil {
			return
		}
		for _, dep := range nrt.node.DependsOn {
			if visited[dep] {
				continue
			}
			visited[dep] = true
			visit(dep)
			order = append(order, dep)
		}
	}
	visit(nodeID)
	return order
}

// nodeContentHash hashes everything an approval is approving:
// the node definition plus the current upstream outputs it will
// consume (its transitive ancestors — exactly what dispatch will
// hand the executor). Computed identically at Approve and at dispatch.
func (s *Scheduler) nodeContentHashLocked(rt *wfRT, nrt *nodeRT) string {
	upstream := map[string]*kernel.Envelope{}
	for _, dep := range ancestorIDsLocked(rt, nrt.node.ID) {
		if d := rt.nodes[dep]; d != nil && d.output != nil {
			upstream[dep] = d.output
		}
	}
	raw, err := json.Marshal(struct {
		Node     workflow.Node               `json:"node"`
		Upstream map[string]*kernel.Envelope `json:"upstream"`
	}{nrt.node, upstream})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// isModelNodeType reports whether dispatching this node consumes
// the single model (resource gate + zombie gate apply). Loop
// containers count: their inner model nodes run inside them.
// Custom nodes count only for prompt-kind snapshots.
func isModelNodeType(n workflow.Node) bool {
	switch n.Type {
	case kernel.NodeLLM, kernel.NodeDispatch, kernel.NodeClassifier,
		kernel.NodeExtractor, kernel.NodeLoop, kernel.NodeCondLoop:
		return true
	case kernel.NodeCustom:
		if def, ok := n.Config["custom_definition"].(map[string]any); ok {
			if ex, ok := def["execution"].(map[string]any); ok {
				kind, _ := ex["kind"].(string)
				return strings.EqualFold(strings.TrimSpace(kind), "prompt")
			}
		}
	}
	return false
}

func validateGraph(wf *workflow.WorkflowRun) error {
	if len(wf.Nodes) == 0 {
		return errors.New("scheduler: workflow has no nodes")
	}
	ids := make(map[string]bool, len(wf.Nodes))
	for _, n := range wf.Nodes {
		if n.ID == "" {
			return errors.New("scheduler: node with empty id")
		}
		if ids[n.ID] {
			return fmt.Errorf("scheduler: duplicate node id %q", n.ID)
		}
		ids[n.ID] = true
		if n.Type == "" {
			return fmt.Errorf("scheduler: node %q has empty type", n.ID)
		}
		if n.TimeoutMs < 0 {
			return fmt.Errorf("scheduler: node %q has negative timeout_ms", n.ID)
		}
	}
	for _, n := range wf.Nodes {
		for _, dep := range n.DependsOn {
			if !ids[dep] {
				return fmt.Errorf("scheduler: node %q depends on unknown node %q", n.ID, dep)
			}
			if dep == n.ID {
				return fmt.Errorf("scheduler: node %q depends on itself", n.ID)
			}
		}
	}
	// Kahn's algorithm: anything left over is in a cycle.
	indeg := make(map[string]int, len(wf.Nodes))
	children := make(map[string][]string)
	for _, n := range wf.Nodes {
		indeg[n.ID] = len(n.DependsOn)
		for _, dep := range n.DependsOn {
			children[dep] = append(children[dep], n.ID)
		}
	}
	var ready []string
	for id, d := range indeg {
		if d == 0 {
			ready = append(ready, id)
		}
	}
	seen := 0
	for len(ready) > 0 {
		id := ready[len(ready)-1]
		ready = ready[:len(ready)-1]
		seen++
		for _, c := range children[id] {
			indeg[c]--
			if indeg[c] == 0 {
				ready = append(ready, c)
			}
		}
	}
	if seen != len(wf.Nodes) {
		return errors.New("scheduler: workflow graph has a dependency cycle")
	}
	return nil
}

func (s *Scheduler) registerLocked(wf *workflow.WorkflowRun) *wfRT {
	if rt, exists := s.wfs[wf.ID]; exists {
		// Never overwrite a live runtime or queue the ID twice:
		// a duplicate registration would replay nodes (P2-8).
		return rt
	}
	mergeBindingDeps(wf)
	stripForgedApproval(wf)
	rt := &wfRT{
		wf:     wf,
		nodes:  make(map[string]*nodeRT, len(wf.Nodes)),
		status: wf.Status,
	}
	for _, n := range wf.Nodes {
		if n.SideEffect == "" {
			n.SideEffect = kernel.SideEffectReadOnly
		}
		rt.nodes[n.ID] = &nodeRT{node: n, status: kernel.NodeStatusPending}
		rt.order = append(rt.order, n.ID)
	}
	s.wfs[wf.ID] = rt
	s.queue = append(s.queue, wf.ID)
	return rt
}

// Run is the serial dispatch loop. It first recovers non-terminal
// workflows from the store (ready/running/awaiting_approval/paused;
// node states rebuilt from the latest run rows, running nodes become
// unknown and pause their workflow — scheme 16.3), then dispatches one
// node at a time until ctx is cancelled. Cancelling ctx cancels the
// in-flight node and waits for its abort confirmation before returning.
func (s *Scheduler) Run(ctx context.Context) {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		if s.log != nil {
			s.log.Warn("scheduler_run_twice", "detail", "second Run call ignored")
		}
		return
	}
	s.running = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.running = false
		s.mu.Unlock()
	}()

	s.recoverFromStore()
	if s.log != nil {
		s.log.Info("scheduler_started", "queue_depth", s.QueueDepth())
	}
	for {
		if ctx.Err() != nil {
			return
		}
		if s.step(ctx) {
			continue
		}
		// Nothing dispatchable: wait for Submit/Approve, but poll
		// periodically so admission control re-checks memory and any
		// missed wakeup self-heals.
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (s *Scheduler) recoverFromStore() {
	if s.store == nil {
		return
	}
	// By status, uncapped: scanning only the newest 200 workflows
	// left older awaiting/paused workflows unrecovered once history
	// grew past 200 — Approve/Cancel then reported them unknown
	// while the DB row stayed non-terminal (P2-4). Drafts are not
	// submitted and terminal rows stay history, so neither is listed.
	wfs, err := s.store.ListWorkflowsByStatus(
		kernel.WorkflowStatusReady, kernel.WorkflowStatusRunning,
		kernel.WorkflowStatusAwaitingApproval, kernel.WorkflowStatusPaused)
	if err != nil {
		if s.log != nil {
			s.log.Warn("scheduler_recover_failed", "error", err.Error())
		}
		return
	}
	sort.Slice(wfs, func(i, j int) bool { return wfs[i].CreatedAt.Before(wfs[j].CreatedAt) })
	for _, wf := range wfs {
		s.mu.Lock()
		if _, exists := s.wfs[wf.ID]; exists {
			s.mu.Unlock()
			continue
		}
		rt := s.registerLocked(copyWorkflow(wf))
		s.mu.Unlock()
		s.restoreRuns(rt)
	}
}

// restoreRuns rebuilds node states from the latest run row per node.
func (s *Scheduler) restoreRuns(rt *wfRT) {
	runs, err := s.store.NodeRuns(rt.wf.ID)
	if err != nil {
		if s.log != nil {
			s.log.Warn("scheduler_restore_runs_failed", "workflow_id", rt.wf.ID, "error", err.Error())
		}
		return
	}
	latest := make(map[string]*workflow.NodeRun)
	for _, r := range runs {
		if cur, ok := latest[r.NodeID]; !ok || r.Attempt >= cur.Attempt {
			latest[r.NodeID] = r
		}
	}
	// priorSucceeded: best succeeded attempt older than the latest
	// attempt, per node. Used to reconcile a read-only node whose
	// latest attempt was left running/unknown by a kill even though
	// an earlier attempt already succeeded and a downstream node has
	// consumed that output (it is awaiting approval or succeeded):
	// surfacing unknown_review next to the downstream approval would
	// double-ask the human for one chain, and re-running a read-only
	// node cannot change the already-consumed result. Write/external
	// nodes are never reconciled — their latest side effect is
	// genuinely uncertain and stays unknown for human review.
	priorSucceeded := make(map[string]*workflow.NodeRun)
	for _, r := range runs {
		if r.Status != kernel.NodeStatusSucceeded || r.Output == nil {
			continue
		}
		if last, ok := latest[r.NodeID]; !ok || r.Attempt >= last.Attempt {
			continue
		}
		if cur, ok := priorSucceeded[r.NodeID]; !ok || r.Attempt > cur.Attempt {
			priorSucceeded[r.NodeID] = r
		}
	}
	explicitReadOnly := make(map[string]bool, len(rt.wf.Nodes))
	for _, n := range rt.wf.Nodes {
		explicitReadOnly[n.ID] = n.SideEffect == kernel.SideEffectReadOnly
	}
	downstreamConsumed := func(nodeID string) bool {
		for _, n := range rt.wf.Nodes {
			for _, dep := range n.DependsOn {
				if dep != nodeID {
					continue
				}
				if last, ok := latest[n.ID]; ok &&
					(last.Status == kernel.NodeStatusAwaitingApproval ||
						last.Status == kernel.NodeStatusSucceeded) {
					return true
				}
			}
		}
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	hasUnknown := false
	for nodeID, r := range latest {
		nrt, ok := rt.nodes[nodeID]
		if !ok {
			continue
		}
		nrt.attempts = r.Attempt
		nrt.runID = r.RunID
		switch r.Status {
		case kernel.NodeStatusSucceeded:
			nrt.status = kernel.NodeStatusSucceeded
			nrt.output = r.Output
		case kernel.NodeStatusFailed, kernel.NodeStatusCancelled, kernel.NodeStatusSkipped:
			nrt.status = r.Status
			nrt.output = r.Output
		case kernel.NodeStatusAwaitingApproval:
			nrt.status = kernel.NodeStatusAwaitingApproval
			nrt.output = r.Output
			nrt.awaitingSince = time.Now()
		case kernel.NodeStatusReady:
			// Approved in the decision transaction but the
			// process died before dispatch (M12 step 5): the
			// card decision and this run transition committed
			// together, so restore as approved-pending and
			// re-execute exactly once — never re-ask, never
			// drop the approval. approvedHash is recomputed
			// below once every upstream output is restored;
			// node definition and succeeded upstream outputs
			// are immutable, so it equals the hash pinned at
			// approval time, and the dispatch check still
			// re-suspends if they ever differ.
			nrt.status = kernel.NodeStatusPending
			nrt.approved = true
			nrt.output = nil
		case kernel.NodeStatusRunning:
			if nrt.node.Type == kernel.NodeTimer || nrt.node.Type == kernel.NodeSchedule {
				// Waiting nodes have no side effect to be
				// uncertain about: after a restart they simply
				// wait again (cron recomputes its next fire;
				// an at_time already past fires immediately).
				// Marking them unknown would pause the workflow
				// for a human over a pure wait.
				nrt.status = kernel.NodeStatusPending
				continue
			}
			fallthrough
		case kernel.NodeStatusUnknown:
			if prior, ok := priorSucceeded[nodeID]; ok &&
				explicitReadOnly[nodeID] && downstreamConsumed(nodeID) {
				// Reconcile to the succeeded attempt (see
				// priorSucceeded above). Persist a reconciliation
				// run row so node_runs — which the canvas reads —
				// agrees with the scheduler instead of keeping the
				// stale unknown as the latest attempt.
				nrt.status = kernel.NodeStatusSucceeded
				nrt.output = prior.Output
				nrt.attempts++
				nrt.runID = fmt.Sprintf("%s-%s-%d-%s", rt.wf.ID, nodeID, nrt.attempts, randHex(4))
				now := time.Now()
				run := &workflow.NodeRun{
					RunID: nrt.runID, WorkflowID: rt.wf.ID, NodeID: nodeID,
					Attempt: nrt.attempts, Status: kernel.NodeStatusSucceeded,
					StartedAt: &now, FinishedAt: &now,
					InputHash: inputHash(nrt.node), Output: prior.Output,
					ErrorCode: errcode.ReconciledPriorSuccess, SideEffectState: "none",
				}
				if err := s.store.StartNodeRun(run); err != nil && s.log != nil {
					s.log.Warn("scheduler_reconcile_run_failed", "workflow_id", rt.wf.ID,
						"node_id", nodeID, "error", err.Error())
				}
				s.publish("node_unknown_reconciled", rt.wf.ID, nodeID,
					map[string]any{"prior_attempt": prior.Attempt})
				s.appendEvent(rt.wf.ID, nodeID, "node_unknown_reconciled",
					fmt.Sprintf("latest attempt %d unknown after restart; read-only node already succeeded at attempt %d and downstream consumed its output", r.Attempt, prior.Attempt))
				continue
			}
			// Crash between side effect and receipt: never auto-rerun.
			nrt.status = kernel.NodeStatusUnknown
			hasUnknown = true
		}
	}
	for _, nrt := range rt.nodes {
		if nrt.approved && nrt.status == kernel.NodeStatusPending {
			nrt.approvedHash = s.nodeContentHashLocked(rt, nrt)
		}
	}
	if hasUnknown && rt.status != kernel.WorkflowStatusPaused {
		s.setWFStatusLocked(rt, kernel.WorkflowStatusPaused)
		s.publish("workflow_paused_unknown", rt.wf.ID, "", nil)
		s.appendEvent(rt.wf.ID, "", "workflow_paused_unknown", "node state unknown after restart; human review required")
	}
}

// step performs at most one unit of work (one node dispatch or one
// workflow-level transition) and reports whether it progressed.
type dispatchPlan struct {
	rt       *wfRT
	nrt      *nodeRT
	wfCopy   *workflow.WorkflowRun
	node     workflow.Node
	upstream map[string]*kernel.Envelope
	nodeCtx  context.Context
	cancel   context.CancelFunc
	async    bool // timer/schedule: execute outside the serial loop
}

func (s *Scheduler) step(ctx context.Context) bool {
	var d *dispatchPlan

	s.mu.Lock()
	// Round-robin scan: first workflow with actionable work wins, then
	// rotates to the back so no workflow starves the others.
	for i := 0; i < len(s.queue); i++ {
		id := s.queue[i]
		rt := s.wfs[id]
		if rt == nil || rt.terminal || rt.status == kernel.WorkflowStatusPaused {
			continue
		}
		if rt.cancelRequested {
			continue // finalised when the running node returns
		}
		acted, disp := s.scanWorkflowLocked(ctx, rt)
		if disp != nil {
			d = disp
			s.rotateLocked(id)
			break
		}
		if acted {
			s.rotateLocked(id)
			s.mu.Unlock()
			return true
		}
	}
	s.mu.Unlock()

	if d == nil {
		return false
	}
	if d.async {
		// Timer/schedule nodes only wait. Running them in the
		// serial step would freeze every other workflow for the
		// whole wait (schedule: up to 7 days). They execute in
		// their own goroutine; downstream still waits on the
		// dependency, and CancelWorkflow cancels via asyncCancels.
		go func(d *dispatchPlan) {
			env, err, outcome, zombieDone := s.executeNode(ctx, d.nodeCtx, d.wfCopy, d.node, d.upstream)
			d.cancel()
			s.mu.Lock()
			s.noteZombieLocked(zombieDone)
			s.applyResultLocked(d.rt, d.nrt, env, err, outcome)
			s.mu.Unlock()
			s.signal()
		}(d)
		return true
	}
	env, err, outcome, zombieDone := s.executeNode(ctx, d.nodeCtx, d.wfCopy, d.node, d.upstream)
	d.cancel()
	s.mu.Lock()
	s.noteZombieLocked(zombieDone)
	s.applyResultLocked(d.rt, d.nrt, env, err, outcome)
	s.mu.Unlock()
	return true
}

// noteZombieLocked records a zombie executor's return channel and
// clears the global model gate when it finally returns.
func (s *Scheduler) noteZombieLocked(done chan struct{}) {
	if done == nil {
		return
	}
	s.zombieDone = done
	go func() {
		<-done
		s.mu.Lock()
		if s.zombieDone == done {
			s.zombieDone = nil
		}
		s.mu.Unlock()
		s.signal()
	}()
}

func (s *Scheduler) rotateLocked(id string) {
	for i, q := range s.queue {
		if q == id {
			s.queue = append(append(s.queue[:i:i], s.queue[i+1:]...), id)
			return
		}
	}
}

// scanWorkflowLocked looks for one unit of work in rt. It returns
// acted=true for inline transitions (complete/fail/approval-suspend),
// or a prepared dispatch for executor nodes. Caller holds s.mu.
func (s *Scheduler) scanWorkflowLocked(ctx context.Context, rt *wfRT) (bool, *dispatchPlan) {
	s.propagateBranchSkipsLocked(rt)
	// All succeeded -> completed (via running: ready->completed is not
	// a legal transition).
	if s.allSucceededLocked(rt) {
		if rt.status == kernel.WorkflowStatusReady || rt.status == kernel.WorkflowStatusAwaitingApproval {
			s.setWFStatusLocked(rt, kernel.WorkflowStatusRunning)
		}
		s.finishWorkflowLocked(rt, kernel.WorkflowStatusCompleted, "workflow_completed")
		return true, nil
	}
	next := s.nextDispatchableLocked(rt)
	if next == nil {
		if s.hasAwaitingLocked(rt) {
			if rt.status != kernel.WorkflowStatusAwaitingApproval {
				s.setWFStatusLocked(rt, kernel.WorkflowStatusAwaitingApproval)
				return true, nil
			}
			return false, nil // suspended; other workflows proceed
		}
		if s.hasFailedLocked(rt) {
			s.skipPendingLocked(rt, "upstream_failed")
			if rt.status == kernel.WorkflowStatusReady || rt.status == kernel.WorkflowStatusAwaitingApproval {
				s.setWFStatusLocked(rt, kernel.WorkflowStatusRunning)
			}
			s.finishWorkflowLocked(rt, kernel.WorkflowStatusFailed, "workflow_failed")
			return true, nil
		}
		return false, nil
	}

	// Approval nodes are the scheduler's own: suspend, don't execute.
	if next.node.Type == kernel.NodeApproval {
		s.suspendForApprovalLocked(rt, next, &kernel.Envelope{
			Status:  "needs_approval",
			Summary: approvalSummary(next.node),
		}, true)
		return true, nil
	}

	// Resource gate: only model-consuming nodes pause. File/tool/
	// control nodes must keep flowing even when the local model
	// occupies ~30/31.8GB (v0.23 queue-stall bug: lease idle but
	// workflow queued forever).
	modelNode := isModelNodeType(next.node)
	if modelNode && s.zombieDone != nil {
		// A zombie executor may still be calling the single
		// model; dispatching another model node would break
		// seriality. Non-model nodes in other workflows proceed.
		return false, nil
	}
	if modelNode && s.gate != nil {
		if allow, reason := s.gate(); !allow {
			if !s.gateLog {
				s.gateLog = true
				if s.log != nil {
					s.log.Warn("scheduler_gate_paused", "reason", reason, "workflow_id", rt.wf.ID)
				}
				s.publish("resource_gate_paused", rt.wf.ID, next.node.ID, map[string]any{"reason": reason})
				s.appendEvent(rt.wf.ID, next.node.ID, "resource_gate_paused", reason)
			}
			return false, nil
		}
		s.gateLog = false
	}

	// Admission control (scheme 16.2): pause dispatch, never fail the
	// workflow, while process memory is over the hard limit.
	if blocked, rss := s.admissionBlocked(); modelNode && blocked {
		if !s.admitLog {
			s.admitLog = true
			if s.log != nil {
				s.log.Warn("scheduler_admission_blocked", "rss_bytes", rss, "limit_bytes", s.memLimit, "workflow_id", rt.wf.ID)
			}
			s.publish("admission_blocked", rt.wf.ID, next.node.ID, map[string]any{"rss_bytes": rss, "limit_bytes": s.memLimit})
			s.appendEvent(rt.wf.ID, next.node.ID, "admission_blocked", fmt.Sprintf("rss=%d limit=%d", rss, s.memLimit))
			if s.m != nil {
				s.m.Inc("scheduler_admission_blocked_total", nil)
			}
		}
		return false, nil
	}
	s.admitLog = false

	// Approval binding: an approved node whose content (definition
	// or upstream outputs) changed since approval is re-suspended
	// for a fresh card instead of executing unapproved content.
	// The approval is consumed by this dispatch either way —
	// failure/retry needs a new approval.
	wasApproved := next.approved
	if wasApproved {
		if next.approvedHash == "" ||
			next.approvedHash != s.nodeContentHashLocked(rt, next) {
			next.approved = false
			next.approvedHash = ""
			s.suspendForApprovalLocked(rt, next, &kernel.Envelope{
				Status:  "needs_approval",
				Summary: "批准后内容已变化，需重新审批（节点 " + next.node.ID + "）",
			}, true)
			return true, nil
		}
		next.approved = false
		next.approvedHash = ""
	}

	// Persist the run row before any side effect (scheme 3.2).
	next.attempts++
	next.runID = fmt.Sprintf("%s-%s-%d-%s", rt.wf.ID, next.node.ID, next.attempts, randHex(4))
	now := time.Now()
	sideEffectState := "none"
	if next.node.SideEffect != kernel.SideEffectReadOnly {
		sideEffectState = "started"
	}
	run := &workflow.NodeRun{
		RunID:           next.runID,
		WorkflowID:      rt.wf.ID,
		NodeID:          next.node.ID,
		Attempt:         next.attempts,
		Status:          kernel.NodeStatusRunning,
		StartedAt:       &now,
		InputHash:       inputHash(next.node),
		SideEffectState: sideEffectState,
	}
	if err := s.store.StartNodeRun(run); err != nil {
		next.status = kernel.NodeStatusFailed
		env := &kernel.Envelope{Status: "failed", Summary: "could not persist node run; node not executed",
			Error: &kernel.ErrInfo{Code: errcode.StoreError, Message: err.Error()}}
		next.output = env
		if s.log != nil {
			s.log.Error("scheduler_start_run_failed", "workflow_id", rt.wf.ID, "node_id", next.node.ID, "error", err.Error())
		}
		s.publish("node_failed", rt.wf.ID, next.node.ID, map[string]any{"error_code": errcode.StoreError})
		return true, nil
	}
	if rt.status != kernel.WorkflowStatusRunning {
		s.setWFStatusLocked(rt, kernel.WorkflowStatusRunning)
	}
	next.status = kernel.NodeStatusRunning
	rt.runningNode = next.node.ID

	nodeCtx := ctx
	var cancel context.CancelFunc
	if next.node.TimeoutMs > 0 {
		nodeCtx, cancel = context.WithTimeout(ctx, time.Duration(next.node.TimeoutMs)*time.Millisecond)
	} else {
		nodeCtx, cancel = context.WithCancel(ctx)
	}
	rt.cancelNode = cancel

	// Ancestors only (P2-2): every succeeded node used to be handed
	// over, so an independent branch's prompt_stack/summary leaked
	// into a later llm on another branch.
	upstream := make(map[string]*kernel.Envelope)
	for _, id := range ancestorIDsLocked(rt, next.node.ID) {
		if n := rt.nodes[id]; n != nil && n.status == kernel.NodeStatusSucceeded && n.output != nil {
			upstream[id] = n.output
		}
	}
	nodeCopy := next.node
	if wasApproved {
		if nodeCopy.Config == nil {
			nodeCopy.Config = map[string]any{}
		} else {
			cfg := make(map[string]any, len(nodeCopy.Config)+1)
			for k, v := range nodeCopy.Config {
				cfg[k] = v
			}
			nodeCopy.Config = cfg
		}
		nodeCopy.Config["approved"] = true
	}
	s.publish("node_started", rt.wf.ID, next.node.ID, map[string]any{"attempt": next.attempts, "type": string(next.node.Type), "preset": next.node.Preset})
	s.appendEvent(rt.wf.ID, next.node.ID, "node_started", fmt.Sprintf("attempt %d", next.attempts))
	async := next.node.Type == kernel.NodeTimer || next.node.Type == kernel.NodeSchedule
	if async {
		if rt.asyncCancels == nil {
			rt.asyncCancels = map[string]context.CancelFunc{}
		}
		rt.asyncCancels[next.node.ID] = cancel
		rt.runningNode = "" // not the serial slot
		rt.cancelNode = nil
	}
	return false, &dispatchPlan{rt: rt, nrt: next, wfCopy: copyWorkflow(rt.wf),
		node: nodeCopy, upstream: upstream, nodeCtx: nodeCtx, cancel: cancel, async: async}
}

type execOutcome int

const (
	outcomeReturned  execOutcome = iota // executor returned (success or error)
	outcomeTimeout                      // deadline hit, abort confirmed within grace
	outcomeCancelled                    // parent/cancel, abort confirmed within grace
	outcomeZombie                       // ignored cancellation past grace
)

// executeNode runs the Executor with heartbeat publication and the
// cancel-confirmation discipline. s.mu is not held.
// executeNode returns a non-nil zombieDone channel (closed when
// the executor goroutine finally returns) only on outcomeZombie.
func (s *Scheduler) executeNode(parent, nodeCtx context.Context, wf *workflow.WorkflowRun, node workflow.Node, upstream map[string]*kernel.Envelope) (*kernel.Envelope, error, execOutcome, chan struct{}) {
	type result struct {
		env *kernel.Envelope
		err error
	}
	ch := make(chan result, 1)
	start := time.Now()
	go func() {
		defer func() {
			if r := recover(); r != nil {
				ch <- result{nil, fmt.Errorf("executor panic: %v", r)}
			}
		}()
		env, err := s.exec.Execute(nodeCtx, wf, node, upstream)
		ch <- result{env, err}
	}()

	ticker := time.NewTicker(s.heartbeat)
	defer ticker.Stop()
	for {
		select {
		case r := <-ch:
			s.observeNodeDuration(node, time.Since(start))
			if nodeCtx.Err() != nil && r.err != nil && parent.Err() == nil &&
				errors.Is(nodeCtx.Err(), context.DeadlineExceeded) {
				return r.env, r.err, outcomeTimeout, nil
			}
			return r.env, r.err, outcomeReturned, nil
		case <-ticker.C:
			if s.m != nil {
				s.m.Inc("scheduler_node_heartbeats_total", map[string]string{"node_type": string(node.Type)})
			}
			s.publish("node_heartbeat", wf.ID, node.ID, map[string]any{
				"elapsed_ms": time.Since(start).Milliseconds(),
				"timeout_ms": node.TimeoutMs,
			})
		case <-nodeCtx.Done():
			// Timeout or cancellation: wait for abort confirmation.
			outcome := outcomeCancelled
			if errors.Is(nodeCtx.Err(), context.DeadlineExceeded) && parent.Err() == nil {
				outcome = outcomeTimeout
			}
			grace := time.NewTimer(s.grace)
			select {
			case r := <-ch:
				grace.Stop()
				s.observeNodeDuration(node, time.Since(start))
				return r.env, r.err, outcome, nil
			case <-grace.C:
				s.observeNodeDuration(node, time.Since(start))
				if s.log != nil {
					s.log.Error("scheduler_executor_zombie", "workflow_id", wf.ID, "node_id", node.ID,
						"detail", "executor ignored cancellation past grace period")
				}
				if s.m != nil {
					s.m.Inc("scheduler_executor_zombie_total", map[string]string{"node_type": string(node.Type)})
				}
				done := make(chan struct{})
				go func() {
					<-ch // executor finally returned
					close(done)
				}()
				return nil, nodeCtx.Err(), outcomeZombie, done
			}
		}
	}
}

func (s *Scheduler) observeNodeDuration(node workflow.Node, d time.Duration) {
	if s.m != nil {
		s.m.Observe("scheduler_node_duration_ms", float64(d.Milliseconds()),
			map[string]string{"node_type": string(node.Type), "preset": node.Preset})
	}
}

// applyResultLocked folds an executor outcome into node/workflow state
// and persists it. Caller holds s.mu.
func (s *Scheduler) applyResultLocked(rt *wfRT, nrt *nodeRT, env *kernel.Envelope, err error, outcome execOutcome) {
	if rt.runningNode == nrt.node.ID {
		rt.runningNode = ""
		rt.cancelNode = nil
	}
	delete(rt.asyncCancels, nrt.node.ID)
	// Approval was consumed at dispatch; never carry it past an
	// outcome (failure, suspension, success alike).
	nrt.approved = false
	nrt.approvedHash = ""
	node := nrt.node

	fail := func(status kernel.NodeStatus, code, msg string) {
		if env == nil {
			env = &kernel.Envelope{Status: "failed", Summary: msg, Error: &kernel.ErrInfo{Code: code, Message: msg}}
		} else if env.Error == nil {
			env.Error = &kernel.ErrInfo{Code: code, Message: msg}
		}
		nrt.status = status
		nrt.output = env
		s.finishRunLocked(rt, nrt, status, env, code)
		s.publish("node_"+string(status), rt.wf.ID, node.ID, map[string]any{"error_code": code})
		s.appendEvent(rt.wf.ID, node.ID, "node_"+string(status), code+": "+msg)
		if s.m != nil {
			s.m.Inc("scheduler_nodes_total", map[string]string{"result": string(status), "node_type": string(node.Type)})
		}
	}

	switch {
	case outcome == outcomeZombie:
		// Executor unconfirmed-stopped: it may still act (model
		// call, writes). Unknown + paused for human review
		// regardless of declared side effect — a read_only label
		// is a declaration, not proof — and the global model
		// gate (zombieDone) holds until it truly returns.
		fail(kernel.NodeStatusUnknown, "unknown_outcome",
			"executor ignored cancellation; outcome unknown, human review required")
		s.setWFStatusLocked(rt, kernel.WorkflowStatusPaused)
		s.publish("workflow_paused_unknown", rt.wf.ID, node.ID, nil)
		return
	case outcome == outcomeTimeout:
		fail(kernel.NodeStatusFailed, "timeout", fmt.Sprintf("node exceeded timeout_ms=%d; abort confirmed", node.TimeoutMs))
	case outcome == outcomeCancelled || rt.cancelRequested || errors.Is(err, context.Canceled):
		fail(kernel.NodeStatusCancelled, "cancelled", "cancelled; abort confirmed")
	case err != nil:
		code := errcode.ExecutorError
		if env != nil && env.Error != nil && env.Error.Code != "" {
			code = env.Error.Code
		}
		fail(kernel.NodeStatusFailed, code, err.Error())
	case env == nil:
		fail(kernel.NodeStatusFailed, "empty_envelope", "executor returned no envelope and no error")
	case env.Status == "needs_approval" || env.Status == "awaiting_approval": // legacy read-compat
		s.suspendForApprovalLocked(rt, nrt, env, false)
		return
	case env.Status == "ok" || env.Status == "partial" || env.Status == "succeeded" || env.Status == "":
		if err := s.finishRunLocked(rt, nrt, kernel.NodeStatusSucceeded, env, ""); err != nil {
			s.parkUnknownLocked(rt, nrt, env,
				"succeeded receipt could not be persisted; human review required before downstream advances")
			return
		}
		nrt.status = kernel.NodeStatusSucceeded
		nrt.output = env
		s.publish("node_succeeded", rt.wf.ID, node.ID, map[string]any{"summary": env.Summary})
		s.appendEvent(rt.wf.ID, node.ID, "node_succeeded", env.Summary)
		if s.m != nil {
			s.m.Inc("scheduler_nodes_total", map[string]string{"result": "succeeded", "node_type": string(node.Type)})
		}
	default: // "error" and anything unrecognised
		code := errcode.ExecutorError
		msg := env.Summary
		if env.Error != nil {
			if env.Error.Code != "" {
				code = env.Error.Code
			}
			if env.Error.Message != "" {
				msg = env.Error.Message
			}
		}
		if env.Status != "failed" {
			code = errcode.InvalidEnvelopeStatus
			msg = fmt.Sprintf("unrecognised envelope status %q", env.Status)
		}
		fail(kernel.NodeStatusFailed, code, msg)
	}

	if rt.cancelRequested && !rt.terminal {
		s.finaliseCancelLocked(rt)
	}
}

// suspendForApprovalLocked parks a node in awaiting_approval. For
// approval-type nodes (freshRun=true) a run row is created directly in
// awaiting_approval; for executor-suspended nodes the running run row
// is finished as awaiting_approval and left as history on re-execution.
func (s *Scheduler) suspendForApprovalLocked(rt *wfRT, nrt *nodeRT, env *kernel.Envelope, freshRun bool) {
	nrt.status = kernel.NodeStatusAwaitingApproval
	nrt.output = env
	nrt.awaitingSince = time.Now()
	if freshRun {
		nrt.attempts++
		nrt.runID = fmt.Sprintf("%s-%s-%d-%s", rt.wf.ID, nrt.node.ID, nrt.attempts, randHex(4))
		now := time.Now()
		run := &workflow.NodeRun{
			RunID: nrt.runID, WorkflowID: rt.wf.ID, NodeID: nrt.node.ID,
			Attempt: nrt.attempts, Status: kernel.NodeStatusAwaitingApproval,
			StartedAt: &now, InputHash: inputHash(nrt.node), SideEffectState: "none",
		}
		if err := s.store.StartNodeRun(run); err != nil && s.log != nil {
			s.log.Warn("scheduler_approval_run_failed", "workflow_id", rt.wf.ID, "node_id", nrt.node.ID, "error", err.Error())
		}
	} else if err := s.finishRunLocked(rt, nrt, kernel.NodeStatusAwaitingApproval, env, ""); err != nil {
		// The suspension was not recorded; after a restart this node
		// would be unknown while its approval card still exists.
		// Park it as unknown now so there is exactly one human
		// decision (unknown_review) for this node.
		s.parkUnknownLocked(rt, nrt, env,
			"awaiting_approval receipt could not be persisted; human review required")
		return
	}
	if !s.hasDispatchableLocked(rt) {
		s.setWFStatusLocked(rt, kernel.WorkflowStatusAwaitingApproval)
	}
	s.publish("node_awaiting_approval", rt.wf.ID, nrt.node.ID, map[string]any{"summary": env.Summary})
	s.appendEvent(rt.wf.ID, nrt.node.ID, "node_awaiting_approval", env.Summary)
	if s.m != nil {
		s.m.Inc("scheduler_approvals_requested_total", map[string]string{"node_type": string(nrt.node.Type)})
	}
}

// DecisionPlan is the persisted transition an approval
// decision must commit together with the card decision
// (M12 step 5): the approval centre executes it in the same
// BEGIN IMMEDIATE transaction as the card CAS, then calls
// Approve to apply the in-memory half. Approve's own store
// writes are idempotent against the committed plan (same
// run/workflow status = no-op), so the two halves compose
// without double-applying; if the process dies between
// commit and Approve, recovery reads the plan's run status
// (ready = approved-pending) and continues from there.
type DecisionPlan struct {
	WorkflowID string
	NodeID     string
	// From is the node's current suspended status
	// (awaiting_approval or unknown).
	From kernel.NodeStatus
	// RunTo is the latest run row's status after the
	// decision: succeeded (approval-type node approved),
	// ready (approved for re-execution), cancelled
	// (rejected) or failed (unknown rejected).
	RunTo kernel.NodeStatus
	// RunOutput replaces the run's output envelope when
	// non-nil; nil keeps the suspension envelope.
	RunOutput    *kernel.Envelope
	RunErrorCode string
	// WorkflowTo moves the workflow row when non-empty;
	// empty leaves it (already running, or cancellation
	// deferred until the running node confirms stopping).
	WorkflowTo kernel.WorkflowStatus
	// CancelOtherRuns finalises the workflow on rejection:
	// other nodes' suspended runs cancel in the same
	// transaction.
	CancelOtherRuns bool
}

// PlanApprove validates a decision against the suspended
// node and describes its persisted transition, without
// mutating anything. The error cases mirror Approve's.
func (s *Scheduler) PlanApprove(workflowID, nodeID string, ok bool) (*DecisionPlan, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rt, exists := s.wfs[workflowID]
	if !exists {
		return nil, fmt.Errorf("scheduler: unknown workflow %q", workflowID)
	}
	nrt, exists := rt.nodes[nodeID]
	if !exists {
		return nil, fmt.Errorf("scheduler: workflow %q has no node %q", workflowID, nodeID)
	}
	plan := &DecisionPlan{WorkflowID: workflowID, NodeID: nodeID, From: nrt.status}
	switch nrt.status {
	case kernel.NodeStatusAwaitingApproval:
		if ok {
			if nrt.node.Type == kernel.NodeApproval {
				plan.RunTo = kernel.NodeStatusSucceeded
				plan.RunOutput = &kernel.Envelope{Status: "ok", Summary: "approved by user",
					Data: map[string]any{"approved": true, "node_id": nodeID}}
			} else {
				plan.RunTo = kernel.NodeStatusReady
			}
			if rt.status == kernel.WorkflowStatusAwaitingApproval {
				plan.WorkflowTo = kernel.WorkflowStatusRunning
			}
		} else {
			plan.RunTo = kernel.NodeStatusCancelled
			plan.RunOutput = &kernel.Envelope{Status: "failed", Summary: "rejected by user",
				Error: &kernel.ErrInfo{Code: errcode.ApprovalRejected, Message: "rejected by user"}}
			plan.RunErrorCode = "approval_rejected"
			if rt.runningNode == "" {
				// Approve finalises the cancellation now;
				// with a running node it defers to that
				// node's abort confirmation.
				plan.WorkflowTo = kernel.WorkflowStatusCancelled
				plan.CancelOtherRuns = true
			}
		}
	case kernel.NodeStatusUnknown:
		if ok {
			plan.RunTo = kernel.NodeStatusReady
		} else {
			plan.RunTo = kernel.NodeStatusFailed
			plan.RunOutput = &kernel.Envelope{Status: "failed", Summary: "marked failed after human review of unknown outcome",
				Error: &kernel.ErrInfo{Code: errcode.UnknownOutcome, Message: "human review: treat as failed"}}
			plan.RunErrorCode = "unknown_outcome"
		}
		if rt.status == kernel.WorkflowStatusPaused {
			plan.WorkflowTo = kernel.WorkflowStatusRunning
		}
	default:
		return nil, fmt.Errorf("scheduler: node %q is %s, not awaiting approval", nodeID, nrt.status)
	}
	return plan, nil
}

// Approve resolves a suspended node.
//
//   - awaiting_approval, approval-type node: ok completes the node,
//     not-ok cancels the workflow.
//   - awaiting_approval, executor node: ok re-queues the node for
//     re-execution with Config["approved"]=true; not-ok cancels the
//     workflow.
//   - unknown node (human review): ok marks it verified and re-queues
//     it for a deliberate re-run (there is no unknown->succeeded
//     shortcut); not-ok marks it failed and the workflow then fails.
func (s *Scheduler) Approve(workflowID, nodeID string, ok bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rt, exists := s.wfs[workflowID]
	if !exists {
		return fmt.Errorf("scheduler: unknown workflow %q", workflowID)
	}
	nrt, exists := rt.nodes[nodeID]
	if !exists {
		return fmt.Errorf("scheduler: workflow %q has no node %q", workflowID, nodeID)
	}
	switch nrt.status {
	case kernel.NodeStatusAwaitingApproval:
		if ok {
			nrt.approved = true
			nrt.approvedHash = s.nodeContentHashLocked(rt, nrt)
			if nrt.node.Type == kernel.NodeApproval {
				env := &kernel.Envelope{Status: "ok", Summary: "approved by user",
					Data: map[string]any{"approved": true, "node_id": nodeID}}
				nrt.status = kernel.NodeStatusSucceeded
				nrt.output = env
				s.finishRunLocked(rt, nrt, kernel.NodeStatusSucceeded, env, "")
				s.publish("node_succeeded", workflowID, nodeID, map[string]any{"summary": env.Summary})
			} else {
				// Re-execute; the awaiting run row stays as history.
				// If we crash before re-execution, recovery shows the
				// approval as pending again — safe to re-approve.
				nrt.status = kernel.NodeStatusPending
				nrt.output = nil
			}
			if rt.status == kernel.WorkflowStatusAwaitingApproval {
				s.setWFStatusLocked(rt, kernel.WorkflowStatusRunning)
			}
			s.publish("approval_granted", workflowID, nodeID, nil)
			s.appendEvent(workflowID, nodeID, "approval_granted", "")
		} else {
			nrt.approved = false
			nrt.approvedHash = ""
			env := &kernel.Envelope{Status: "failed", Summary: "rejected by user",
				Error: &kernel.ErrInfo{Code: errcode.ApprovalRejected, Message: "rejected by user"}}
			nrt.status = kernel.NodeStatusCancelled
			nrt.output = env
			s.finishRunLocked(rt, nrt, kernel.NodeStatusCancelled, env, "approval_rejected")
			s.publish("approval_rejected", workflowID, nodeID, nil)
			s.appendEvent(workflowID, nodeID, "approval_rejected", "")
			if rt.runningNode != "" {
				rt.cancelRequested = true
				if rt.cancelNode != nil {
					rt.cancelNode()
				}
			} else {
				s.finaliseCancelLocked(rt)
			}
		}
	case kernel.NodeStatusUnknown:
		if ok {
			nrt.approved = true
			nrt.approvedHash = s.nodeContentHashLocked(rt, nrt)
			nrt.status = kernel.NodeStatusPending
			nrt.output = nil
			if rt.status == kernel.WorkflowStatusPaused {
				s.setWFStatusLocked(rt, kernel.WorkflowStatusRunning)
			}
			s.publish("unknown_verified_rerun", workflowID, nodeID, nil)
			s.appendEvent(workflowID, nodeID, "unknown_verified_rerun", "human verified; deliberate re-run")
		} else {
			env := &kernel.Envelope{Status: "failed", Summary: "marked failed after human review of unknown outcome",
				Error: &kernel.ErrInfo{Code: errcode.UnknownOutcome, Message: "human review: treat as failed"}}
			nrt.status = kernel.NodeStatusFailed
			nrt.output = env
			s.finishRunLocked(rt, nrt, kernel.NodeStatusFailed, env, "unknown_outcome")
			if rt.status == kernel.WorkflowStatusPaused {
				s.setWFStatusLocked(rt, kernel.WorkflowStatusRunning)
			}
			s.publish("unknown_marked_failed", workflowID, nodeID, nil)
			s.appendEvent(workflowID, nodeID, "unknown_marked_failed", "")
		}
	default:
		return fmt.Errorf("scheduler: node %q is %s, not awaiting approval", nodeID, nrt.status)
	}
	s.signal()
	return nil
}

// PendingApprovals lists every node waiting on a human: approval
// suspensions (kind "approval") and unknown-outcome reviews (kind
// "unknown_review"). The impact summary comes from the node's envelope
// (program-generated upstream; the scheduler only relays it).
func (s *Scheduler) PendingApprovals() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []map[string]any{}
	for _, id := range s.queue {
		rt := s.wfs[id]
		if rt == nil || rt.terminal {
			continue
		}
		for _, nodeID := range rt.order {
			nrt := rt.nodes[nodeID]
			var kind string
			switch nrt.status {
			case kernel.NodeStatusAwaitingApproval:
				kind = "approval"
			case kernel.NodeStatusUnknown:
				kind = "unknown_review"
			default:
				continue
			}
			summary := ""
			if nrt.output != nil {
				summary = nrt.output.Summary
			}
			// Approval card must not be a blind yes: list the
			// concrete upstream move plan when there is one.
			var files []string
			for _, depID := range rt.order {
				dep := rt.nodes[depID]
				if dep == nil || dep.output == nil || dep.output.Data == nil {
					continue
				}
				if moves, ok := dep.output.Data["moves"].([]any); ok {
					for _, item := range moves {
						if m, ok := item.(map[string]any); ok {
							from, _ := m["from"].(string)
							to, _ := m["to"].(string)
							if from != "" && to != "" {
								files = append(files, from+" → "+to)
							}
						}
					}
					if len(files) > 0 && dep.output.Summary != "" {
						summary = dep.output.Summary
					}
				}
			}
			// The approval node's declared title/detail (canvas
			// form writes them to config) must reach the card;
			// without this the card is a blind generic prompt.
			declaredTitle, _ := nrt.node.Config["title"].(string)
			if declaredTitle == "" {
				declaredTitle = nrt.node.Goal
			}
			declaredDetail, _ := nrt.node.Config["detail"].(string)
			out = append(out, map[string]any{
				"title":          declaredTitle,
				"detail":         declaredDetail,
				"files":          files,
				"workflow_id":    id,
				"workflow_title": rt.wf.Title,
				"node_id":        nodeID,
				"node_type":      string(nrt.node.Type),
				"preset":         nrt.node.Preset,
				"side_effect":    string(nrt.node.SideEffect),
				"kind":           kind,
				"summary":        summary,
				"since":          nrt.awaitingSince,
			})
		}
	}
	return out
}

// CancelWorkflow cancels a workflow: the running node (if any) gets its
// ctx cancelled and the workflow finalises as cancelled once the abort
// is confirmed (or the node turns unknown, which pauses instead).
func (s *Scheduler) CancelWorkflow(workflowID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rt, exists := s.wfs[workflowID]
	if !exists {
		return fmt.Errorf("scheduler: unknown workflow %q", workflowID)
	}
	if rt.terminal {
		return fmt.Errorf("scheduler: workflow %q already %s", workflowID, rt.status)
	}
	rt.cancelRequested = true
	running := rt.runningNode != "" || len(rt.asyncCancels) > 0
	if rt.cancelNode != nil {
		rt.cancelNode()
	}
	for _, cancel := range rt.asyncCancels {
		cancel()
	}
	if !running {
		s.finaliseCancelLocked(rt)
	}
	s.signal()
	return nil
}

func (s *Scheduler) finaliseCancelLocked(rt *wfRT) {
	for _, id := range rt.order {
		nrt := rt.nodes[id]
		nrt.approved = false
		nrt.approvedHash = ""
		if nrt.status == kernel.NodeStatusPending || nrt.status == kernel.NodeStatusAwaitingApproval {
			nrt.status = kernel.NodeStatusCancelled
			if nrt.runID != "" {
				s.finishRunLocked(rt, nrt, kernel.NodeStatusCancelled, nrt.output, "cancelled")
			}
		}
	}
	if rt.status == kernel.WorkflowStatusReady || rt.status == kernel.WorkflowStatusAwaitingApproval {
		// ready/awaiting -> cancelled is legal directly; keep as is.
	}
	s.finishWorkflowLocked(rt, kernel.WorkflowStatusCancelled, "workflow_cancelled")
}

// ForgetWorkflow drops a terminal workflow from the in-memory
// runtime (task-centre delete). Returns false when the workflow
// is known and not terminal yet; unknown ids return true (the
// persisted row may still exist and be deletable).
func (s *Scheduler) ForgetWorkflow(workflowID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	rt, exists := s.wfs[workflowID]
	if !exists {
		return true
	}
	if !rt.terminal {
		return false
	}
	delete(s.wfs, workflowID)
	for i, id := range s.queue {
		if id == workflowID {
			s.queue = append(s.queue[:i], s.queue[i+1:]...)
			break
		}
	}
	return true
}

// QueueDepth is the number of non-terminal workflows known to the
// scheduler (queued, running, suspended on approval, or paused).
func (s *Scheduler) QueueDepth() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, rt := range s.wfs {
		if !rt.terminal {
			n++
		}
	}
	return n
}

// --- helpers (Locked = caller holds s.mu, except publish/appendEvent) ---

// branchGate: config.branch / config.branches on a node declares which
// upstream branch value (condition/classifier data.branch) lets it run.
func requiredBranches(n workflow.Node) []string {
	var out []string
	var add func(v any)
	add = func(v any) {
		switch t := v.(type) {
		case string:
			for _, p := range strings.Split(t, ",") {
				if p = strings.TrimSpace(p); p != "" {
					out = append(out, p)
				}
			}
		case bool:
			if t {
				out = append(out, "true")
			} else {
				out = append(out, "false")
			}
		case float64:
			out = append(out, fmt.Sprintf("%v", t))
		case []any:
			for _, e := range t {
				add(e)
			}
		}
	}
	if n.Config != nil {
		add(n.Config["branch"])
		add(n.Config["branches"])
	}
	return out
}

func branchString(v any) (string, bool) {
	switch t := v.(type) {
	case string:
		return t, t != ""
	case bool:
		if t {
			return "true", true
		}
		return "false", true
	case float64:
		return fmt.Sprintf("%v", t), true
	}
	return "", false
}

func toleratesSkipped(n workflow.Node) bool {
	return n.Type == kernel.NodeAggregator || n.Type == kernel.NodeEnd
}

// propagateBranchSkipsLocked marks pending nodes skipped when their
// branch gate excludes them or a dependency was skipped (aggregator/
// end tolerate skipped branches). Returns true if anything changed.
func (s *Scheduler) propagateBranchSkipsLocked(rt *wfRT) bool {
	changed := false
	for progress := true; progress; {
		progress = false
		for _, id := range rt.order {
			nrt := rt.nodes[id]
			if nrt.status != kernel.NodeStatusPending || len(nrt.node.DependsOn) == 0 {
				continue
			}
			allDone, anySkipped, anySucceeded := true, false, false
			for _, dep := range nrt.node.DependsOn {
				switch rt.nodes[dep].status {
				case kernel.NodeStatusSucceeded:
					anySucceeded = true
				case kernel.NodeStatusSkipped:
					anySkipped = true
				default:
					allDone = false
				}
			}
			if !allDone {
				continue
			}
			skip := false
			if req := requiredBranches(nrt.node); len(req) > 0 {
				for _, dep := range nrt.node.DependsOn {
					out := rt.nodes[dep].output
					if out == nil || out.Data == nil {
						continue
					}
					if bv, ok := branchString(out.Data["branch"]); ok {
						found := false
						for _, r := range req {
							if r == bv {
								found = true
							}
						}
						if !found {
							skip = true
						}
					}
				}
			}
			if anySkipped && (!toleratesSkipped(nrt.node) || !anySucceeded) {
				skip = true
			}
			if skip {
				s.markSkippedLocked(rt, nrt, "branch_not_taken")
				changed, progress = true, true
			}
		}
	}
	return changed
}

func (s *Scheduler) markSkippedLocked(rt *wfRT, nrt *nodeRT, reason string) {
	nrt.status = kernel.NodeStatusSkipped
	nrt.attempts++
	nrt.runID = fmt.Sprintf("%s-%s-%d-%s", rt.wf.ID, nrt.node.ID, nrt.attempts, randHex(4))
	now := time.Now()
	run := &workflow.NodeRun{
		RunID: nrt.runID, WorkflowID: rt.wf.ID, NodeID: nrt.node.ID,
		Attempt: nrt.attempts, Status: kernel.NodeStatusSkipped,
		StartedAt: &now, FinishedAt: &now, InputHash: inputHash(nrt.node),
		SideEffectState: "none", ErrorCode: reason,
	}
	if err := s.store.StartNodeRun(run); err != nil && s.log != nil {
		s.log.Warn("scheduler_skip_run_failed", "workflow_id", rt.wf.ID, "node_id", nrt.node.ID, "error", err.Error())
	}
	s.publish("node_skipped", rt.wf.ID, nrt.node.ID, map[string]any{"reason": reason})
	s.appendEvent(rt.wf.ID, nrt.node.ID, "node_skipped", reason)
}

func (s *Scheduler) nextDispatchableLocked(rt *wfRT) *nodeRT {
	for _, id := range rt.order {
		nrt := rt.nodes[id]
		if nrt.status != kernel.NodeStatusPending {
			continue
		}
		ready := true
		anySucceeded := len(nrt.node.DependsOn) == 0
		for _, dep := range nrt.node.DependsOn {
			st := rt.nodes[dep].status
			if st == kernel.NodeStatusSucceeded {
				anySucceeded = true
				continue
			}
			if st == kernel.NodeStatusSkipped && toleratesSkipped(nrt.node) {
				continue
			}
			ready = false
			break
		}
		if ready && !anySucceeded {
			ready = false
		}
		if ready {
			return nrt
		}
	}
	return nil
}

func (s *Scheduler) hasDispatchableLocked(rt *wfRT) bool {
	return s.nextDispatchableLocked(rt) != nil
}

func (s *Scheduler) allSucceededLocked(rt *wfRT) bool {
	anySucceeded := false
	for _, id := range rt.order {
		switch rt.nodes[id].status {
		case kernel.NodeStatusSucceeded:
			anySucceeded = true
		case kernel.NodeStatusSkipped:
			// branch not taken: terminal, not a failure
		default:
			return false
		}
	}
	return len(rt.order) > 0 && anySucceeded
}

func (s *Scheduler) hasAwaitingLocked(rt *wfRT) bool {
	for _, id := range rt.order {
		if rt.nodes[id].status == kernel.NodeStatusAwaitingApproval {
			return true
		}
	}
	return false
}

func (s *Scheduler) hasFailedLocked(rt *wfRT) bool {
	for _, id := range rt.order {
		switch rt.nodes[id].status {
		case kernel.NodeStatusFailed, kernel.NodeStatusCancelled:
			return true
		}
	}
	return false
}

func (s *Scheduler) skipPendingLocked(rt *wfRT, reason string) {
	for _, id := range rt.order {
		nrt := rt.nodes[id]
		if nrt.status != kernel.NodeStatusPending {
			continue
		}
		nrt.status = kernel.NodeStatusSkipped
		// Record a run row so the UI timeline shows the skip; best
		// effort — the event below is the fallback record.
		nrt.attempts++
		nrt.runID = fmt.Sprintf("%s-%s-%d-%s", rt.wf.ID, id, nrt.attempts, randHex(4))
		now := time.Now()
		run := &workflow.NodeRun{
			RunID: nrt.runID, WorkflowID: rt.wf.ID, NodeID: id,
			Attempt: nrt.attempts, Status: kernel.NodeStatusSkipped,
			StartedAt: &now, FinishedAt: &now, InputHash: inputHash(nrt.node),
			SideEffectState: "none", ErrorCode: reason,
		}
		if err := s.store.StartNodeRun(run); err != nil && s.log != nil {
			s.log.Warn("scheduler_skip_run_failed", "workflow_id", rt.wf.ID, "node_id", id, "error", err.Error())
		}
		s.publish("node_skipped", rt.wf.ID, id, map[string]any{"reason": reason})
		s.appendEvent(rt.wf.ID, id, "node_skipped", reason)
	}
}

func (s *Scheduler) finishWorkflowLocked(rt *wfRT, status kernel.WorkflowStatus, event string) {
	rt.terminal = true
	s.setWFStatusLocked(rt, status)
	s.publish(event, rt.wf.ID, "", map[string]any{"title": rt.wf.Title})
	s.appendEvent(rt.wf.ID, "", event, rt.wf.Title)
	if s.m != nil {
		s.m.Inc("scheduler_workflows_total", map[string]string{"result": string(status)})
	}
	if s.log != nil {
		s.log.Info(event, "workflow_id", rt.wf.ID, "title", rt.wf.Title)
	}
}

func (s *Scheduler) setWFStatusLocked(rt *wfRT, status kernel.WorkflowStatus) {
	if rt.status == status {
		return
	}
	rt.status = status
	rt.wf.Status = status
	if s.store == nil {
		return
	}
	if err := s.store.SetWorkflowStatus(rt.wf.ID, status); err != nil {
		// Try via ready (e.g. awaiting_approval -> ready -> running)
		// before giving up; in-memory state remains authoritative for
		// scheduling, the DB row is reconciled on next transition.
		if err2 := s.store.SetWorkflowStatus(rt.wf.ID, kernel.WorkflowStatusReady); err2 == nil {
			if err3 := s.store.SetWorkflowStatus(rt.wf.ID, status); err3 == nil {
				return
			}
		}
		if s.log != nil {
			s.log.Warn("scheduler_set_workflow_status_failed", "workflow_id", rt.wf.ID,
				"status", string(status), "error", err.Error())
		}
	}
}

// finishRunLocked persists a run receipt and reports failure to the
// caller. Callers that advance the workflow on the strength of the
// receipt (succeeded, awaiting_approval) must not proceed in memory
// when persistence failed: downstream would create its approval, and
// after a restart this node would resurrect as unknown next to it.
func (s *Scheduler) finishRunLocked(rt *wfRT, nrt *nodeRT, status kernel.NodeStatus, env *kernel.Envelope, errCode string) error {
	if s.store == nil || nrt.runID == "" {
		return nil
	}
	if err := s.store.FinishNodeRun(nrt.runID, status, env, errCode); err != nil {
		if s.log != nil {
			s.log.Warn("scheduler_finish_run_failed", "workflow_id", rt.wf.ID, "node_id", nrt.node.ID,
				"status", string(status), "error", err.Error())
		}
		return err
	}
	return nil
}

// parkUnknownLocked moves a node to unknown and pauses its workflow
// when its receipt could not be persisted: the outcome is uncertain
// from the store's point of view, so a human reviews it (the same
// unknown_review path as crash recovery) instead of downstream
// advancing on an unrecorded result.
func (s *Scheduler) parkUnknownLocked(rt *wfRT, nrt *nodeRT, env *kernel.Envelope, why string) {
	nrt.status = kernel.NodeStatusUnknown
	nrt.output = env
	s.setWFStatusLocked(rt, kernel.WorkflowStatusPaused)
	s.publish("workflow_paused_unknown", rt.wf.ID, nrt.node.ID, nil)
	s.appendEvent(rt.wf.ID, nrt.node.ID, "workflow_paused_unknown", why)
}

// admissionBlocked reports whether process memory is over the hard
// limit. RSS comes from obs metrics; if the snapshot lacks it, runtime
// Sys is a conservative fallback (never fail open on a missing gauge
// when a limit was explicitly configured).
func (s *Scheduler) admissionBlocked() (bool, int64) {
	if s.memLimit <= 0 {
		return false, 0
	}
	var rss int64
	if s.m != nil {
		if v, ok := s.m.Snapshot()["process_rss_bytes"]; ok {
			rss = toInt64(v)
		}
	}
	if rss <= 0 {
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		rss = int64(ms.Sys)
	}
	return rss > s.memLimit, rss
}

func toInt64(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case uint64:
		return int64(n)
	case uint:
		return int64(n)
	case float64:
		return int64(n)
	case float32:
		return int64(n)
	}
	return 0
}

func (s *Scheduler) publish(typ, workflowID, nodeID string, data map[string]any) {
	if s.bus == nil {
		return
	}
	s.bus.Publish(obs.Event{Type: typ, WorkflowID: workflowID, NodeID: nodeID, At: time.Now(), Data: data})
}

func (s *Scheduler) appendEvent(workflowID, nodeID, kind, detail string) {
	if s.store == nil {
		return
	}
	if err := s.store.AppendEvent(workflowID, nodeID, kind, detail); err != nil && s.log != nil {
		s.log.Warn("scheduler_append_event_failed", "workflow_id", workflowID, "kind", kind, "error", err.Error())
	}
}

func approvalSummary(n workflow.Node) string {
	if n.Preset != "" {
		return n.Preset
	}
	if s, ok := n.Inputs["summary"].(string); ok && s != "" {
		return s
	}
	return "approval required before continuing"
}

func inputHash(n workflow.Node) string {
	raw, err := json.Marshal(struct {
		Inputs  map[string]any `json:"inputs"`
		Config  map[string]any `json:"config"`
		Depends []string       `json:"depends_on"`
	}{n.Inputs, n.Config, n.DependsOn})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func copyWorkflow(wf *workflow.WorkflowRun) *workflow.WorkflowRun {
	cp := *wf
	cp.Nodes = make([]workflow.Node, len(wf.Nodes))
	for i, n := range wf.Nodes {
		cp.Nodes[i] = n
		if n.Inputs != nil {
			m := make(map[string]any, len(n.Inputs))
			for k, v := range n.Inputs {
				m[k] = v
			}
			cp.Nodes[i].Inputs = m
		}
		if n.Config != nil {
			m := make(map[string]any, len(n.Config))
			for k, v := range n.Config {
				m[k] = v
			}
			cp.Nodes[i].Config = m
		}
		cp.Nodes[i].DependsOn = append([]string(nil), n.DependsOn...)
		cp.Nodes[i].Permissions = append([]string(nil), n.Permissions...)
		cp.Nodes[i].SuccessCriteria = append([]string(nil), n.SuccessCriteria...)
	}
	return &cp
}

func randHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
