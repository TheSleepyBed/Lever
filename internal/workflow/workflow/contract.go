package workflow

// Unified node execution contract (P1-1, ADR-0006).
//
// One lifecycle for all 29 node types (28 builtin + custom),
// whichever executor drives them: the outer scheduler path
// (compose.nodeExecutor, policy gate + approval cards) and the
// inner subgraph executor (Executor.Run for loop/custom-package
// rounds) both call RunHandler for the attempt loop. Executors
// own timeout, retry, cancellation, state transitions and error
// classification; a handler only does pure execution
// (inputs -> envelope) for a single attempt and must not retry,
// time itself out at node level, or manage scheduling/approval/
// recovery. Resource bounds inside a handler (code subprocess
// timeout, http request timeout, search client retries) stay
// handler-local: they bound a resource, not the node.
//
// Ownership split that predates this contract and is preserved:
// Task/outer node state belongs to the Task Engine scheduler
// (which also applies the outer node timeout and unknown/grace
// semantics), inner node state to Executor, approval state to
// Policy & Approval. RunHandler never writes state; it returns
// the attempt outcome and the driving executor transitions.

import (
	"context"
	"errors"
	"fmt"
	"lever/internal/infrastructure/errcode"
	"strings"
	"time"
)

// EnvelopeVersion is the current node-output envelope version.
// Version 0 means a legacy envelope persisted before versioning;
// readers accept 0 and EnvelopeVersion, reject anything newer
// (ValidateEnvelope). Executors stamp the current version on
// every envelope they return.
const EnvelopeVersion = 1

// Stable machine error codes stamped by the executors into
// envelope data.error_code (handler-produced codes keep their
// own vocabulary; these cover failures the executor itself
// creates or classifies). data.retryable mirrors RetryableCode.
// Values are defined once in infrastructure/errcode (P2-3);
// these names are the workflow-facing aliases.
const (
	ErrCodeNodeFailed          = errcode.NodeFailed        // handler failed, no own code
	ErrCodeNodeTimeout         = errcode.NodeTimeout       // attempt deadline exceeded
	ErrCodeCustomNodeTimeout   = errcode.CustomNodeTimeout // custom definition deadline
	ErrCodeNoHandler           = errcode.NoHandler
	ErrCodeBindingUnresolved   = errcode.BindingUnresolved
	ErrCodeInvalidEnvelope     = errcode.InvalidEnvelope
	ErrCodeHandlerPanic        = errcode.HandlerPanic
	ErrCodeLeaseUnavailable    = errcode.ModelLeaseUnavailable
	ErrCodeApprovalRejected    = errcode.ApprovalRejected
	ErrCodeApprovalWaitFailed  = errcode.ApprovalWaitFailed
	ErrCodeSideEffectUncertain = errcode.SideEffectUncertain
	ErrCodeStoreError          = errcode.SideEffectStoreError
	ErrCodePolicyDenied        = errcode.PolicyDenied
)

// nonRetryableCodes are deterministic refusals: re-running the
// same attempt cannot change them, so the attempt loop stops.
// Approval waits (needs_approval status) never retry either.
// This set is the single home of what used to be compose's
// customNonRetryable, plus the custom resolve failures that
// previously returned before the handler's retry loop.
var nonRetryableCodes = map[string]bool{
	ErrCodePolicyDenied:             true,
	ErrCodeNoHandler:                true,
	ErrCodeBindingUnresolved:        true,
	ErrCodeInvalidEnvelope:          true,
	ErrCodeApprovalRejected:         true,
	errcode.CustomNodePendingReview: true,
	errcode.CustomNodeHashMismatch:  true,
	errcode.CustomNodeHashMissing:   true,
	errcode.CustomNodeBadSnapshot:   true,
	errcode.CustomNodeBadKind:       true,
	errcode.CustomNodeMissingInput:  true,
	errcode.CustomNodeMissingParam:  true,
	errcode.CustomNodeBadInput:      true,
	errcode.CustomNodeBadParam:      true,
	errcode.CustomNodeIDMismatch:    true,
	errcode.CustomNodeMissingID:     true,
	errcode.CustomNodeNotFound:      true,
	errcode.BadSubgraph:             true,
	errcode.SubgraphTooDeep:         true,
	errcode.LoopTooDeep:             true,
	errcode.ExecutorUnavailable:     true,
	errcode.DispatchUnavailable:     true,
	errcode.BadRole:                 true,
	errcode.MissingObjective:        true,
}

// RetryableCode reports whether a failed attempt carrying this
// error code may be retried by the executor. Unknown codes are
// retryable (the definition author opted into retries); the
// deterministic refusals above are not.
func RetryableCode(code string) bool { return !nonRetryableCodes[code] }

// MaxNodeRetries caps executor retries for any node (matches the
// custom definition cap).
const MaxNodeRetries = 5

// ExecutionPolicy is the executor-owned lifecycle policy of one
// node execution, resolved before the first attempt.
type ExecutionPolicy struct {
	// Retries is the number of extra attempts after a failed
	// attempt (0 = single attempt, the default for every node
	// that does not declare retries).
	Retries int
	// AttemptTimeoutMs bounds one attempt; expiry converts the
	// attempt into a failed envelope carrying TimeoutCode
	// (retryable). 0 = no per-attempt bound. This is the custom
	// definition timeout; the node-level timeout is NOT here:
	// outer it belongs to the scheduler ctx, inner to Executor's
	// overall ctx, and in both cases expiry must surface as a
	// ctx error so unknown/grace semantics stay with the owner.
	AttemptTimeoutMs int
	TimeoutCode      string // default ErrCodeNodeTimeout
	TimeoutSummary   string // default: generic timeout message
	TimeoutHint      string
	// AttemptsKey, when set and Retries > 0, stamps the used
	// attempt count into envelope data under this key (custom
	// nodes: "custom_attempts", preserving the old shape).
	AttemptsKey string
	// TimeoutData is merged into the timeout envelope (custom
	// nodes stamp their definition identity there, as the old
	// handler-side mapping did).
	TimeoutData map[string]any
}

// PolicyForNode resolves the default policy from the node itself:
// config.retries for any type (executor policy, not a canvas
// parameter; absent = 0, behaviour unchanged), and for custom
// nodes the definition snapshot's timeout_ms/retries. A custom
// node without a snapshot (id-only) needs the composition root
// to resolve the library definition: Executor.PolicyFor /
// compose override this default.
func PolicyForNode(n Node) ExecutionPolicy {
	p := ExecutionPolicy{Retries: clampRetries(configInt(n.Config, "retries"))}
	if n.Type == NodeCustom {
		if def, ok := n.Config["custom_definition"].(map[string]any); ok {
			p.Retries = clampRetries(configInt(def, "retries"))
			if ms := configInt(def, "timeout_ms"); ms > 0 {
				p.AttemptTimeoutMs = ms
				p.TimeoutCode = ErrCodeCustomNodeTimeout
				name, _ := def["name"].(string)
				p.TimeoutSummary = fmt.Sprintf(
					"custom node %q ran past timeout_ms=%d", name, ms)
				p.TimeoutHint = "raise timeout_ms in the definition, or make the inner execution faster"
			}
			if p.Retries > 0 {
				p.AttemptsKey = "custom_attempts"
			}
			p.TimeoutData = map[string]any{}
			if id, _ := def["id"].(string); id != "" {
				p.TimeoutData["custom_node_id"] = id
			}
			if name, _ := def["name"].(string); name != "" {
				p.TimeoutData["custom_node_name"] = name
			}
			if hash, _ := n.Config["custom_hash"].(string); hash != "" {
				p.TimeoutData["custom_hash"] = hash
			}
		}
	}
	return p
}

func clampRetries(v int) int {
	if v < 0 {
		return 0
	}
	if v > MaxNodeRetries {
		return MaxNodeRetries
	}
	return v
}

func configInt(m map[string]any, key string) int {
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	}
	return 0
}

// AttemptInfo is passed to handlers via inputs["_attempt"]
// (0-based) when retries are configured, so a delegate that
// must not reuse a failed attempt's identity (custom agent
// dispatch) can tell attempts apart. Handlers must not manage
// retries themselves.
const AttemptInputKey = "_attempt"

// RunHandler executes handler under the unified lifecycle:
// per-attempt timeout, retry of failed attempts (never
// needs_approval, never deterministic refusals, never after
// parent cancellation), panic recovery, envelope version
// stamping and error classification stamping.
//
// Parent cancellation is reported honestly: the handler's
// envelope/error returns as-is so the driving executor applies
// its own cancel/unknown semantics. A failed envelope without
// an error code is stamped node_failed + retryable; a handler
// error is returned as an error (the executor classifies it
// into state), except a recovered panic, which is returned as
// an error wrapping ErrHandlerPanic.
func RunHandler(ctx context.Context, handler NodeHandler, node Node,
	inputs map[string]any, policy ExecutionPolicy) (*Envelope, error) {
	attempts := 1 + clampRetries(policy.Retries)
	var env *Envelope
	var err error
	used := 0
	for attempt := 0; attempt < attempts; attempt++ {
		used = attempt + 1
		attemptInputs := inputs
		if policy.Retries > 0 {
			// Fresh shallow copy per attempt: a handler must
			// not leak mutations into the next attempt.
			attemptInputs = make(map[string]any, len(inputs)+1)
			for k, v := range inputs {
				attemptInputs[k] = v
			}
			attemptInputs[AttemptInputKey] = attempt
		}
		attemptCtx := ctx
		var cancel context.CancelFunc
		if policy.AttemptTimeoutMs > 0 {
			attemptCtx, cancel = context.WithTimeout(ctx,
				time.Duration(policy.AttemptTimeoutMs)*time.Millisecond)
		}
		env, err = callHandler(attemptCtx, handler, node, attemptInputs)
		timedOut := policy.AttemptTimeoutMs > 0 &&
			attemptCtx.Err() != nil && ctx.Err() == nil
		if cancel != nil {
			cancel()
		}
		if ctx.Err() != nil {
			// Parent cancelled: report honestly, never retry.
			return stampEnvelope(env), err
		}
		if timedOut && (err != nil || env == nil || env.Status != StatusOK) {
			code := policy.TimeoutCode
			if code == "" {
				code = ErrCodeNodeTimeout
			}
			summary := policy.TimeoutSummary
			if summary == "" {
				summary = fmt.Sprintf("node execution exceeded timeout_ms=%d", policy.AttemptTimeoutMs)
			}
			env = failedWithCode(code, summary, policy.TimeoutHint)
			for k, v := range policy.TimeoutData {
				env.Data[k] = v
			}
			err = nil
		}
		if err == nil && env != nil && env.Status != StatusFailed {
			break // ok or needs_approval: never retry
		}
		if env != nil && !RetryableCode(envelopeCode(env)) {
			break
		}
		// Failed attempt: loop while retries remain.
	}
	env = stampEnvelope(env)
	if err == nil && env != nil && policy.AttemptsKey != "" && policy.Retries > 0 {
		if env.Data == nil {
			env.Data = map[string]any{}
		}
		env.Data[policy.AttemptsKey] = used
	}
	return env, err
}

// ErrHandlerPanic wraps a recovered handler panic.
var ErrHandlerPanic = errors.New("workflow: node handler panic recovered")

func callHandler(ctx context.Context, handler NodeHandler, node Node,
	inputs map[string]any) (env *Envelope, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			env, err = nil, fmt.Errorf("%w: %v", ErrHandlerPanic, rec)
		}
	}()
	return handler(ctx, node, inputs)
}

// stampEnvelope versions an envelope and classifies a failure
// that carries no machine code yet. Nil-safe.
func stampEnvelope(env *Envelope) *Envelope {
	if env == nil {
		return nil
	}
	if env.Version == 0 {
		env.Version = EnvelopeVersion
	}
	if env.Status == StatusFailed {
		if env.Data == nil {
			env.Data = map[string]any{}
		}
		code := envelopeCode(env)
		if code == "" {
			code = ErrCodeNodeFailed
			env.Data["error_code"] = code
			if _, ok := env.Data["error"]; !ok {
				env.Data["error"] = env.Summary
			}
		}
		if _, ok := env.Data["retryable"]; !ok {
			env.Data["retryable"] = RetryableCode(code)
		}
	}
	return env
}

// StampEnvelope is stampEnvelope for executors building their
// own envelopes (approval, binding, lease failures).
func StampEnvelope(env *Envelope) *Envelope { return stampEnvelope(env) }

func envelopeCode(env *Envelope) string {
	if env == nil || env.Data == nil {
		return ""
	}
	code, _ := env.Data["error_code"].(string)
	return strings.TrimSpace(code)
}

// failedWithCode builds a classified failed envelope.
func failedWithCode(code, summary, hint string) *Envelope {
	env := FailedEnvelope(summary, hint)
	env.Data = map[string]any{"error_code": code, "error": summary}
	return stampEnvelope(env)
}

// FailedWithCode is failedWithCode for the composition root.
func FailedWithCode(code, summary, hint string) *Envelope {
	return failedWithCode(code, summary, hint)
}

// ClassifyError maps a handler error to a stable code +
// retryable flag for executors that must turn it into state.
func ClassifyError(err error) (code string, retryable bool) {
	switch {
	case err == nil:
		return "", false
	case errors.Is(err, ErrHandlerPanic):
		return ErrCodeHandlerPanic, false
	case errors.Is(err, context.DeadlineExceeded):
		return ErrCodeNodeTimeout, true
	case errors.Is(err, context.Canceled):
		return errcode.Cancelled, false
	default:
		return ErrCodeNodeFailed, true
	}
}

// Node state transitions (inner Executor). Terminal states have
// no outgoing edges; waiting_approval is terminal within one
// Run call (resume is a new Run with prior results). The outer
// scheduler has its own table (state.nodeTransitions) for the
// states it owns.
var nodeTransitions = map[NodeState]map[NodeState]bool{
	StatePending: {
		StateRunning: true, StateSkipped: true, StateCancelled: true,
		StateSucceeded: true, // prior result adopted on resume
	},
	StateRunning: {
		StateSucceeded: true, StateFailed: true, StateCancelled: true,
		StateWaitingApproval: true, StateUnknown: true,
	},
}

// ValidNodeTransition reports whether the inner executor may
// move a node from one state to another.
func ValidNodeTransition(from, to NodeState) bool {
	if from == to {
		return true
	}
	return nodeTransitions[from][to]
}
