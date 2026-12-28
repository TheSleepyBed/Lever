package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// NodeHandler executes one node with scheduler-resolved inputs and
// returns the fixed envelope. Handlers are registered per node type by
// the composition root (llm via dsh/ACP, tool/file via tools package,
// search/fetch/browser in P2, skill/mcp via their managers).
type NodeHandler func(ctx context.Context, node Node, inputs map[string]any) (*Envelope, error)

// Lease is the single model lease (P0-07 semantics). The executor
// acquires it only around model nodes and always releases it before a
// node waits for approval, so approval never blocks the model queue.
type Lease interface {
	Acquire(ctx context.Context) (release func(), err error)
}

// ApprovalGate suspends a node for a human decision (P1-11 engine
// side; internal/approval implements it). Wait must be called with no
// lease held. It returns approved=false on rejection/timeout
// (fail-closed).
type ApprovalGate interface {
	Wait(ctx context.Context, workflowID string, node Node, env *Envelope) (approved bool, err error)
}

// NodeState is the executor's view of one node in a run.
type NodeState string

const (
	StatePending         NodeState = "pending"
	StateRunning         NodeState = "running"
	StateSucceeded       NodeState = "succeeded"
	StateFailed          NodeState = "failed"
	StateSkipped         NodeState = "skipped"
	StateWaitingApproval NodeState = "waiting_approval"
	StateUnknown         NodeState = "unknown" // side effect uncertain; human check
	StateCancelled       NodeState = "cancelled"
)

// RunStatus aligns with BUILD-CONTRACT task states.
type RunStatus string

const (
	RunRunning         RunStatus = "running"
	RunWaitingApproval RunStatus = "waiting_approval"
	RunCompleted       RunStatus = "completed"
	RunFailed          RunStatus = "failed"
	RunCancelled       RunStatus = "cancelled"
	RunUnknown         RunStatus = "unknown"
)

// RunResult is the outcome of one Executor.Run call. Results holds
// completed envelopes and can be passed back as prior results to
// resume after approval or restart (breakpoint resume, P1-09).
type RunResult struct {
	WorkflowID string               `json:"workflow_id"`
	Status     RunStatus            `json:"status"`
	States     map[string]NodeState `json:"states"`
	Results    map[string]*Envelope `json:"results"`
	// WaitingNode is set when Status == waiting_approval.
	WaitingNode string `json:"waiting_node,omitempty"`
	// UnknownNodes lists nodes whose side effect is uncertain.
	UnknownNodes []string `json:"unknown_nodes,omitempty"`
}

// Event is emitted on node state changes for UI/audit (human-readable
// Message; machine fields for filtering).
type Event struct {
	WorkflowID string
	NodeID     string
	State      NodeState
	Message    string
	At         time.Time
}

// Executor runs workflow DAGs.
//
// Scheduling rules (P1-02):
//   - dependencies (declared + binding references) complete first;
//   - model (llm) nodes run strictly serially, under the Lease if set;
//   - non-model nodes run in parallel up to MaxParallel (default 2);
//   - no fan-out: one node execution, one handler call, no spawning;
//   - a failed node skips its dependents; independent branches finish;
//   - branch gating (Dify condition/classifier): a node whose
//     config.branch / config.branches names required branch(es) is
//     skipped when any succeeded dependency's data.branch exists and
//     does not match; aggregator/end nodes tolerate skipped
//     dependencies (they run once every dependency is succeeded or
//     skipped and at least one succeeded, or they have no
//     dependencies) but a failed dependency still skips them;
//   - an approval node (or needs_approval envelope) suspends the run
//     with Status=waiting_approval and no lease held; resume by
//     calling Run again with prior Results and ApprovedNodes set;
//   - side-effecting nodes are recorded before/after execution and
//     deduplicated / routed to humans per DecideRetry (P1-09).
type Executor struct {
	Handlers    map[NodeType]NodeHandler
	Lease       Lease           // optional; nil = local serial mutex only
	Approval    ApprovalGate    // optional; nil = suspend and return
	Effects     SideEffectStore // optional; nil = memory store
	Artifacts   ArtifactIndex   // optional; envelope artifacts are indexed by path
	MaxParallel int             // non-model parallelism cap; <=0 means 2
	OnEvent     func(Event)     // optional observer; must not block

	// modelSem serializes model nodes within this executor; a
	// channel (not a Mutex) so waiting for it honours ctx.
	modelSem  chan struct{}
	modelOnce sync.Once
	// defaultEffects is the shared in-process store used when
	// Effects is nil: created once per Executor so records
	// survive across Run calls (approval resume / loop rounds)
	// instead of resetting every run.
	defaultEffects     SideEffectStore
	defaultEffectsOnce sync.Once
}

func (e *Executor) effects() SideEffectStore {
	if e.Effects != nil {
		return e.Effects
	}
	e.defaultEffectsOnce.Do(func() {
		e.defaultEffects = NewMemorySideEffectStore()
	})
	return e.defaultEffects
}

func (e *Executor) modelGate() chan struct{} {
	e.modelOnce.Do(func() { e.modelSem = make(chan struct{}, 1) })
	return e.modelSem
}

func (e *Executor) emit(wfID, nodeID string, st NodeState, msg string) {
	if e.OnEvent != nil {
		e.OnEvent(Event{WorkflowID: wfID, NodeID: nodeID, State: st, Message: msg, At: time.Now()})
	}
}

// RunOptions carries resume state.
type RunOptions struct {
	// PriorResults are envelopes of nodes already completed in an
	// earlier (suspended/crashed) run; those nodes are not re-run.
	PriorResults map[string]*Envelope
	// ApprovedNodes names approval nodes a human has approved; they
	// complete immediately instead of suspending again.
	ApprovedNodes map[string]bool
	// RejectedNodes names approval nodes a human rejected; the run
	// fails at that node (fail-closed).
	RejectedNodes map[string]bool
}

// Run executes the workflow until completion, failure, cancellation or
// an approval suspension. It never holds the model lease while
// waiting for approval.
func (e *Executor) Run(ctx context.Context, wf *Workflow, opts RunOptions) (*RunResult, error) {
	if err := wf.Validate(); err != nil {
		return nil, err
	}
	maxPar := e.MaxParallel
	if maxPar <= 0 {
		maxPar = 2
	}
	res := &RunResult{
		WorkflowID: wf.ID,
		Status:     RunRunning,
		States:     map[string]NodeState{},
		Results:    map[string]*Envelope{},
	}
	for _, n := range wf.Nodes {
		res.States[n.ID] = StatePending
	}
	for id, env := range opts.PriorResults {
		if _, ok := res.States[id]; ok && env != nil && env.Status == StatusOK {
			res.States[id] = StateSucceeded
			res.Results[id] = env
		}
	}

	effects := e.effects()
	sem := make(chan struct{}, maxPar)
	var mu sync.Mutex
	cond := sync.NewCond(&mu)
	running := 0
	suspended := ""

	nodeDone := func(n Node, st NodeState, env *Envelope) {
		mu.Lock()
		res.States[n.ID] = st
		if env != nil {
			res.Results[n.ID] = env
		}
		if st == StateWaitingApproval {
			suspended = n.ID
		}
		running--
		cond.Broadcast()
		mu.Unlock()
		e.emit(wf.ID, n.ID, st, "")
	}

	for {
		if err := ctx.Err(); err != nil {
			// Wait for in-flight handlers to actually exit
			// before returning: returning early let nodeDone
			// goroutines keep mutating res (data race with the
			// caller, up to concurrent-map-write fatal) and
			// finish side effects after "cancelled" was
			// reported. A handler that ignores ctx forever
			// blocks here — that is the honest state; the
			// scheduler's zombie grace marks the node unknown
			// and holds the model gate meanwhile.
			mu.Lock()
			for running > 0 {
				cond.Wait()
			}
			for id, st := range res.States {
				if st == StatePending || st == StateRunning {
					res.States[id] = StateCancelled
				}
			}
			for _, n := range wf.Nodes {
				if res.States[n.ID] == StateUnknown {
					res.UnknownNodes = append(res.UnknownNodes, n.ID)
				}
			}
			res.Status = RunCancelled
			mu.Unlock()
			return res, nil
		}

		mu.Lock()
		// Propagate skips and find ready nodes. A node is skipped
		// when a dependency failed/was cancelled/is unknown, when a
		// dependency was skipped and this node does not tolerate
		// skipped dependencies, when a succeeded dependency's
		// data.branch does not match config.branch(es), or when an
		// aggregator/end node's dependencies all ended skipped
		// (nothing to aggregate).
		progress := true
		for progress {
			progress = false
			for _, n := range wf.Nodes {
				if res.States[n.ID] != StatePending {
					continue
				}
				deps := Dependencies(n)
				skip := false
				succeeded, terminal := 0, 0
				for _, dep := range deps {
					switch res.States[dep] {
					case StateFailed, StateCancelled, StateUnknown:
						skip = true
						terminal++
					case StateSkipped:
						terminal++
						if !toleratesSkippedDeps(n) {
							skip = true
						}
					case StateSucceeded:
						succeeded++
						terminal++
					}
				}
				if !skip {
					if req := requiredBranches(n); len(req) > 0 {
						for _, dep := range deps {
							if res.States[dep] != StateSucceeded {
								continue
							}
							env := res.Results[dep]
							if env == nil || env.Data == nil {
								continue
							}
							raw, ok := env.Data["branch"]
							if !ok {
								continue // upstream carries no branch: no gate
							}
							if !req[branchString(raw)] {
								skip = true
								break
							}
						}
					}
				}
				if !skip && toleratesSkippedDeps(n) && len(deps) > 0 &&
					terminal == len(deps) && succeeded == 0 {
					skip = true // every branch skipped: nothing to collect
				}
				if skip {
					res.States[n.ID] = StateSkipped
					progress = true
				}
			}
		}
		var ready []Node
		pending := 0
		for _, n := range wf.Nodes {
			if res.States[n.ID] != StatePending {
				continue
			}
			pending++
			deps := Dependencies(n)
			ok := true
			if toleratesSkippedDeps(n) {
				succeeded := 0
				for _, dep := range deps {
					switch res.States[dep] {
					case StateSucceeded:
						succeeded++
					case StateSkipped:
						// tolerated: the other branch was taken
					default:
						ok = false
					}
				}
				if ok && len(deps) > 0 && succeeded == 0 {
					ok = false
				}
			} else {
				for _, dep := range deps {
					if res.States[dep] != StateSucceeded {
						ok = false
						break
					}
				}
			}
			if ok {
				ready = append(ready, n)
			}
		}
		if suspended != "" && running == 0 && len(ready) == 0 {
			// Suspend only once independent branches have drained:
			// approval must not block unrelated work (P1-11).
			res.Status = RunWaitingApproval
			res.WaitingNode = suspended
			mu.Unlock()
			return res, nil
		}
		if pending == 0 && running == 0 {
			mu.Unlock()
			break
		}
		if len(ready) == 0 {
			if running == 0 {
				// Pending nodes remain but none can run and nothing
				// is in flight: only possible while suspended
				// (handled above) — treat as failed, never spin.
				mu.Unlock()
				res.Status = RunFailed
				return res, fmt.Errorf("workflow: scheduler deadlock in %s", wf.ID)
			}
			cond.Wait()
			mu.Unlock()
			continue
		}
		// Launch ready nodes. Model nodes also pass through the
		// serial gate inside executeNode; the semaphore only caps
		// non-model parallelism.
		for _, n := range ready {
			res.States[n.ID] = StateRunning
			running++
			go func(n Node) {
				if !n.IsModelNode() {
					select {
					case sem <- struct{}{}:
						defer func() { <-sem }()
					case <-ctx.Done():
						nodeDone(n, StateCancelled, nil)
						return
					}
				}
				st, env := e.executeNode(ctx, wf, n, res.snapshotResults(&mu),
					res.snapshotSkipped(&mu), effects, opts)
				nodeDone(n, st, env)
			}(n)
		}
		mu.Unlock()
		// Yield until at least one node finishes to avoid busy loop.
		mu.Lock()
		if running > 0 {
			cond.Wait()
		}
		mu.Unlock()
	}

	// Final status.
	res.Status = RunCompleted
	for _, n := range wf.Nodes {
		switch res.States[n.ID] {
		case StateUnknown:
			res.UnknownNodes = append(res.UnknownNodes, n.ID)
			res.Status = RunUnknown
		case StateFailed:
			if res.Status != RunUnknown {
				res.Status = RunFailed
			}
		}
	}
	return res, nil
}

func (r *RunResult) snapshotResults(mu *sync.Mutex) map[string]*Envelope {
	mu.Lock()
	defer mu.Unlock()
	out := make(map[string]*Envelope, len(r.Results))
	for k, v := range r.Results {
		out[k] = v
	}
	return out
}

func (r *RunResult) snapshotSkipped(mu *sync.Mutex) map[string]bool {
	mu.Lock()
	defer mu.Unlock()
	out := map[string]bool{}
	for id, st := range r.States {
		if st == StateSkipped {
			out[id] = true
		}
	}
	return out
}

// toleratesSkippedDeps reports whether a node collects branch
// outputs (aggregator/end) and may therefore run when some of its
// dependencies were branch-skipped.
func toleratesSkippedDeps(n Node) bool {
	return n.Type == NodeAggregator || n.Type == NodeEnd
}

// requiredBranches reads config.branch (string) / config.branches
// (array or comma-separated string): the branch value(s) an upstream
// condition/classifier must have produced for this node to run.
func requiredBranches(n Node) map[string]bool {
	if len(n.Config) == 0 {
		return nil
	}
	out := map[string]bool{}
	var add func(v any)
	add = func(v any) {
		switch t := v.(type) {
		case string:
			for _, part := range splitBranchList(t) {
				out[part] = true
			}
		case []any:
			for _, e := range t {
				add(e)
			}
		case []string:
			for _, e := range t {
				add(e)
			}
		case bool, float64, int, int64:
			out[branchString(t)] = true
		}
	}
	add(n.Config["branch"])
	add(n.Config["branches"])
	if len(out) == 0 {
		return nil
	}
	return out
}

func splitBranchList(s string) []string {
	parts := strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ';' || r == '，' || r == '、'
	})
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// branchString normalizes a data.branch / config.branch value so a
// boolean true, the string "true" and a category name compare equal
// across the canvas, JSON and handler representations.
func branchString(v any) string {
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case bool:
		if t {
			return "true"
		}
		return "false"
	case float64:
		return strings.TrimSpace(fmt.Sprintf("%v", t))
	case int:
		return fmt.Sprintf("%d", t)
	case int64:
		return fmt.Sprintf("%d", t)
	case nil:
		return ""
	default:
		return strings.TrimSpace(fmt.Sprint(t))
	}
}

// pruneSkippedBindings removes input bindings that reference skipped
// nodes so an aggregator/end node can collect the branch that ran
// instead of failing binding resolution on the branch that did not.
// Whole-string bindings drop their key/element; embedded bindings are
// replaced with empty text.
func pruneSkippedBindings(inputs map[string]any, skipped map[string]bool) map[string]any {
	if inputs == nil {
		return nil
	}
	v, _ := pruneSkippedValue(inputs, skipped)
	out, _ := v.(map[string]any)
	return out
}

func pruneSkippedValue(v any, skipped map[string]bool) (any, bool) {
	switch t := v.(type) {
	case string:
		matches := bindingPattern.FindAllStringSubmatchIndex(t, -1)
		if len(matches) == 0 {
			return t, true
		}
		if len(matches) == 1 && matches[0][0] == 0 && matches[0][1] == len(t) &&
			skipped[t[matches[0][2]:matches[0][3]]] {
			return nil, false
		}
		out := t
		// Replace from the end so earlier indices stay valid.
		for i := len(matches) - 1; i >= 0; i-- {
			m := matches[i]
			if skipped[t[m[2]:m[3]]] {
				out = out[:m[0]] + out[m[1]:]
			}
		}
		return out, true
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, vv := range t {
			if pv, keep := pruneSkippedValue(vv, skipped); keep {
				out[k] = pv
			}
		}
		return out, true
	case []any:
		out := make([]any, 0, len(t))
		for _, vv := range t {
			if pv, keep := pruneSkippedValue(vv, skipped); keep {
				out = append(out, pv)
			}
		}
		return out, true
	default:
		return v, true
	}
}

// executeNode runs one node: approval short-circuit, binding
// resolution, idempotency gate, lease for model nodes, handler call,
// envelope validation, side-effect receipt.
func (e *Executor) executeNode(ctx context.Context, wf *Workflow, n Node,
	prior map[string]*Envelope, skipped map[string]bool,
	effects SideEffectStore, opts RunOptions) (NodeState, *Envelope) {

	// Approval node: suspend unless a human already decided.
	if n.Type == NodeApproval {
		if opts.RejectedNodes[n.ID] {
			return StateFailed, FailedEnvelope("approval rejected by human", "revise the plan or stop")
		}
		if opts.ApprovedNodes[n.ID] {
			return StateSucceeded, OKEnvelope("approved by human", nil, nil)
		}
		if e.Approval != nil {
			// No lease is held here: approval nodes are non-model
			// and this wait must not block the model queue (P1-11).
			approved, err := e.Approval.Wait(ctx, wf.ID, n, nil)
			if err != nil {
				if ctx.Err() != nil {
					return StateCancelled, nil
				}
				return StateFailed, FailedEnvelope("approval wait failed: "+err.Error(), "")
			}
			if !approved {
				return StateFailed, FailedEnvelope("approval rejected or timed out (fail-closed)", "")
			}
			return StateSucceeded, OKEnvelope("approved by human", nil, nil)
		}
		return StateWaitingApproval, ApprovalEnvelope("waiting for human approval", "approve or reject in the approval center")
	}

	rawInputs := n.Inputs
	if toleratesSkippedDeps(n) && len(skipped) > 0 {
		// Aggregator/end: bindings to branch-skipped nodes are
		// dropped, not a resolution failure — collecting the
		// branch that ran is the whole point of these nodes.
		rawInputs = pruneSkippedBindings(n.Inputs, skipped)
	}
	inputs, err := resolveBindings(rawInputs, prior)
	if err == nil && inputs["_prompt_stack"] == nil {
		// Prompt-node stacking: merge upstream stacks in workflow
		// node order so chain order is explicit and deterministic.
		var stack []string
		seen := map[string]bool{}
		for _, wn := range wf.Nodes {
			env := prior[wn.ID]
			if env == nil || env.Data == nil {
				continue
			}
			switch v := env.Data["prompt_stack"].(type) {
			case []string:
				for _, p := range v {
					if !seen[p] {
						seen[p] = true
						stack = append(stack, p)
					}
				}
			case []any:
				for _, item := range v {
					if p, ok := item.(string); ok && p != "" && !seen[p] {
						seen[p] = true
						stack = append(stack, p)
					}
				}
			}
		}
		if len(stack) > 0 {
			inputs["_prompt_stack"] = stack
		}
	}
	if err != nil {
		return StateFailed, FailedEnvelope("input binding failed: "+err.Error(), "check upstream node outputs")
	}
	if toleratesSkippedDeps(n) {
		// Canvas graphs may connect an aggregator/end node by edge
		// only, with no variable bindings. When no public inputs
		// were bound, collect each succeeded dependency's output
		// under its node id so the handler has something to merge.
		hasPublic := false
		for k := range inputs {
			if !strings.HasPrefix(k, "_") {
				hasPublic = true
				break
			}
		}
		if !hasPublic {
			for _, dep := range Dependencies(n) {
				env := prior[dep]
				if env == nil {
					continue
				}
				if env.Data != nil {
					if v, ok := env.Data["output"]; ok {
						inputs[dep] = v
						continue
					}
					if v, ok := env.Data["text"]; ok {
						inputs[dep] = v
						continue
					}
				}
				inputs[dep] = env.Summary
			}
		}
	}
	inputHash := InputHash(inputs)
	if opts.ApprovedNodes[n.ID] {
		// Tell the handler a human approved this node so it can
		// proceed past its own approval gate on resume. Excluded
		// from the input hash so dedup keys stay stable.
		inputs["_approved"] = true
	}
	key := IdempotencyKeyFor(wf.ID, n, inputHash)
	sideEffecting := n.EffectiveSideEffect() != SideEffectReadOnly

	if sideEffecting {
		rec, found, err := effects.Get(key)
		if err == nil && !found && n.IdempotencyKey != "" {
			// Migration: records written before declared keys
			// were namespaced live under the raw key. Honour
			// them (a started legacy record must still block
			// re-execution); new records use the namespaced key.
			rec, found, err = effects.Get(n.IdempotencyKey)
		}
		if err != nil {
			return StateFailed, FailedEnvelope("side-effect store error: "+err.Error(), "")
		}
		var recPtr *SideEffectRecord
		if found {
			recPtr = rec
		}
		switch DecideRetry(n, recPtr, inputHash) {
		case RetryDedup:
			return StateSucceeded, rec.Result
		case RetryNeedsHuman:
			return StateUnknown, FailedEnvelope(
				"side effect of a previous attempt is uncertain; human verification required",
				"check whether the effect happened, then resolve manually")
		case RetryForbidden:
			return StateFailed, FailedEnvelope(
				"destructive node is never auto-executed", "requires explicit human execution path")
		}
		// Record "started" BEFORE the effect so a crash leaves a
		// trace that RecoverUnknown demotes to unknown. If the
		// record cannot be written the node must NOT run: an
		// unrecorded side effect is exactly what unknown exists
		// to avoid, and silently proceeding voids idempotency.
		if err := effects.Put(&SideEffectRecord{
			Key: key, WorkflowID: wf.ID, NodeID: n.ID,
			InputHash: inputHash, State: EffectStarted,
		}); err != nil {
			return StateFailed, FailedEnvelope(
				"side-effect record could not be written; node not executed: "+err.Error(), "")
		}
	}

	handler, ok := e.Handlers[n.Type]
	if !ok || handler == nil {
		if sideEffecting {
			_ = effects.Put(&SideEffectRecord{Key: key, WorkflowID: wf.ID, NodeID: n.ID,
				InputHash: inputHash, State: EffectFailed})
		}
		return StateFailed, FailedEnvelope(
			fmt.Sprintf("no handler registered for node type %q", n.Type),
			"register a handler or remove the node")
	}

	nodeCtx := ctx
	if n.TimeoutMs > 0 {
		var cancel context.CancelFunc
		nodeCtx, cancel = context.WithTimeout(ctx, time.Duration(n.TimeoutMs)*time.Millisecond)
		defer cancel()
	}

	// Model nodes: strict serial + global lease. The lease is
	// released as soon as the handler returns — in particular before
	// any needs_approval suspension is reported (P1-11).
	if n.IsModelNode() {
		gate := e.modelGate()
		select {
		case gate <- struct{}{}:
			defer func() { <-gate }()
		case <-nodeCtx.Done():
			// Never started: no side effect, honest cancel.
			if sideEffecting {
				_ = effects.Put(&SideEffectRecord{Key: key, WorkflowID: wf.ID, NodeID: n.ID,
					InputHash: inputHash, State: EffectFailed})
			}
			return StateCancelled, nil
		}
		if e.Lease != nil {
			release, err := e.Lease.Acquire(nodeCtx)
			if err != nil {
				return StateFailed, FailedEnvelope("model lease unavailable: "+err.Error(), "")
			}
			defer release()
		}
	}

	env, herr := func() (env *Envelope, herr error) {
		defer func() {
			if rec := recover(); rec != nil {
				env, herr = nil, fmt.Errorf("node handler panic recovered: %v", rec)
			}
		}()
		return handler(nodeCtx, n, inputs)
	}()
	if herr != nil {
		if ctx.Err() != nil {
			// Cancelled mid-effect: outcome uncertain for
			// side-effecting nodes.
			if sideEffecting {
				_ = effects.Put(&SideEffectRecord{Key: key, WorkflowID: wf.ID, NodeID: n.ID,
					InputHash: inputHash, State: EffectUnknown})
				return StateUnknown, FailedEnvelope("cancelled during side effect; outcome unknown", "")
			}
			return StateCancelled, nil
		}
		if sideEffecting && !errors.Is(herr, ErrNoSideEffect) {
			_ = effects.Put(&SideEffectRecord{Key: key, WorkflowID: wf.ID, NodeID: n.ID,
				InputHash: inputHash, State: EffectUnknown})
			return StateUnknown, FailedEnvelope("node error after possible side effect: "+herr.Error(),
				"human verification required before retry")
		}
		if sideEffecting {
			_ = effects.Put(&SideEffectRecord{Key: key, WorkflowID: wf.ID, NodeID: n.ID,
				InputHash: inputHash, State: EffectFailed})
		}
		return StateFailed, FailedEnvelope(herr.Error(), "")
	}
	if err := ValidateEnvelope(env); err != nil {
		if sideEffecting {
			_ = effects.Put(&SideEffectRecord{Key: key, WorkflowID: wf.ID, NodeID: n.ID,
				InputHash: inputHash, State: EffectUnknown})
			return StateUnknown, FailedEnvelope("invalid envelope after possible side effect: "+err.Error(), "")
		}
		return StateFailed, FailedEnvelope("invalid envelope: "+err.Error(), "")
	}

	switch env.Status {
	case StatusOK:
		if sideEffecting {
			if err := effects.Put(&SideEffectRecord{Key: key, WorkflowID: wf.ID, NodeID: n.ID,
				InputHash: inputHash, State: EffectCommitted, Result: env}); err != nil {
				// Effect happened but its receipt did not
				// persist: a retry could repeat it. Unknown,
				// not success.
				return StateUnknown, FailedEnvelope(
					"side effect committed but receipt could not be recorded: "+err.Error(),
					"human verification required before retry")
			}
		}
		if e.Artifacts != nil {
			for _, p := range env.Artifacts {
				_ = e.Artifacts.Register(&Artifact{WorkflowID: wf.ID, NodeID: n.ID, Path: p})
			}
		}
		return StateSucceeded, env
	case StatusNeedsApproval:
		// The handler asked for approval before acting; no receipt
		// is committed and no lease is held past this point. The
		// started record must be cleared to failed, or the
		// approved resume would hit DecideRetry=needs_human; if
		// that write fails, surface unknown instead of a clean
		// approval suspension that cannot resume.
		if sideEffecting {
			if err := effects.Put(&SideEffectRecord{Key: key, WorkflowID: wf.ID, NodeID: n.ID,
				InputHash: inputHash, State: EffectFailed}); err != nil {
				return StateUnknown, FailedEnvelope(
					"approval suspension could not be recorded: "+err.Error(),
					"human verification required")
			}
		}
		if opts.ApprovedNodes[n.ID] {
			return StateFailed, FailedEnvelope(
				"node still requests approval after human approval; refusing to loop", "")
		}
		return StateWaitingApproval, env
	default: // failed
		if sideEffecting {
			// A failed envelope is the handler's own receipt that it
			// did not commit; safe to retry — but only if that
			// receipt persists. Otherwise the started record
			// stands and the outcome is unknown.
			if err := effects.Put(&SideEffectRecord{Key: key, WorkflowID: wf.ID, NodeID: n.ID,
				InputHash: inputHash, State: EffectFailed, Result: env}); err != nil {
				return StateUnknown, FailedEnvelope(
					"failure receipt could not be recorded: "+err.Error(),
					"human verification required before retry")
			}
		}
		return StateFailed, env
	}
}

// ErrNoSideEffect may be wrapped by handlers that failed before any
// side effect, making an automatic retry safe.
var ErrNoSideEffect = errors.New("workflow: failed before any side effect")
