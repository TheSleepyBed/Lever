package obs

import "context"

// Trace is the correlation identity carried through one chain of
// work: task -> workflow -> node -> agent session -> model request
// -> tool call (ADR-0010). Every field is an EXISTING id from the
// subsystem that owns it — observability mints no id of its own:
//
//   - TaskID / ParentTaskID: Task Engine task ids (dispatch nodes
//     create sub-tasks whose ParentID names the dispatching task).
//   - WorkflowID / NodeID: Workflow Engine ids (the workflow id is
//     the run instance the scheduler executes).
//   - SessionID: the agent kernel's session id (runtime.Result).
//   - ApprovalID: the Policy & Approval card id.
//   - Holder: the model-lease holder label the gateway already
//     records ("chat", "direct-chat", "workflow-<nodeID>", or a
//     task id for dsh/ACP external occupancy).
//
// Any subset may be set: a chat model call has only Holder, a node
// tool call has WorkflowID+NodeID, a sub-agent session has
// TaskID+WorkflowID+SessionID. Correlation is by matching any of
// these ids, not by a synthetic trace id.
type Trace struct {
	TaskID       string `json:"task_id,omitempty"`
	ParentTaskID string `json:"parent_task_id,omitempty"`
	WorkflowID   string `json:"workflow_id,omitempty"`
	NodeID       string `json:"node_id,omitempty"`
	SessionID    string `json:"session_id,omitempty"`
	ApprovalID   string `json:"approval_id,omitempty"`
	Holder       string `json:"holder,omitempty"`
}

// ID returns the trace's headline id: the most specific existing
// root id present (task before workflow before session before
// approval before holder). It is derived, never minted, and is a
// display/query convenience only — Query matching accepts any id
// field, so a chain is findable from whichever id the operator has.
func (t Trace) ID() string {
	for _, id := range []string{t.TaskID, t.WorkflowID, t.SessionID, t.ApprovalID, t.Holder} {
		if id != "" {
			return id
		}
	}
	return ""
}

// IsZero reports whether no id is set.
func (t Trace) IsZero() bool { return t == Trace{} }

// Merge overlays other's non-empty fields onto t. Child scopes use
// it to refine identity (a node inside a task's workflow adds
// WorkflowID+NodeID) without dropping the parent ids.
func (t Trace) Merge(other Trace) Trace {
	if other.TaskID != "" {
		t.TaskID = other.TaskID
	}
	if other.ParentTaskID != "" {
		t.ParentTaskID = other.ParentTaskID
	}
	if other.WorkflowID != "" {
		t.WorkflowID = other.WorkflowID
	}
	if other.NodeID != "" {
		t.NodeID = other.NodeID
	}
	if other.SessionID != "" {
		t.SessionID = other.SessionID
	}
	if other.ApprovalID != "" {
		t.ApprovalID = other.ApprovalID
	}
	if other.Holder != "" {
		t.Holder = other.Holder
	}
	return t
}

// KV renders the non-empty ids as logger key/value pairs with the
// stable field names used across log lines, bus events and records
// (task_id, workflow_id, node_id, session_id, approval_id,
// parent_task_id, holder, plus the derived trace_id).
func (t Trace) KV() []any {
	var kv []any
	add := func(k, v string) {
		if v != "" {
			kv = append(kv, k, v)
		}
	}
	add("trace_id", t.ID())
	add("task_id", t.TaskID)
	add("parent_task_id", t.ParentTaskID)
	add("workflow_id", t.WorkflowID)
	add("node_id", t.NodeID)
	add("session_id", t.SessionID)
	add("approval_id", t.ApprovalID)
	add("holder", t.Holder)
	return kv
}

type traceCtxKey struct{}

// WithTrace returns ctx carrying tr merged over any trace already
// present, so nested scopes refine rather than replace identity.
func WithTrace(ctx context.Context, tr Trace) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if prev, ok := TraceFrom(ctx); ok {
		tr = prev.Merge(tr)
	}
	return context.WithValue(ctx, traceCtxKey{}, tr)
}

// TraceFrom returns the trace carried by ctx, if any.
func TraceFrom(ctx context.Context) (Trace, bool) {
	if ctx == nil {
		return Trace{}, false
	}
	tr, ok := ctx.Value(traceCtxKey{}).(Trace)
	return tr, ok
}

// boundLogger prepends fixed kv pairs to every line. It implements
// Logger without widening the interface (existing implementations
// and test fakes keep working unchanged).
type boundLogger struct {
	base Logger
	kv   []any
}

func (l boundLogger) emit(level, event string, kv []any) {
	all := make([]any, 0, len(l.kv)+len(kv))
	all = append(all, l.kv...)
	all = append(all, kv...)
	switch level {
	case "warn":
		l.base.Warn(event, all...)
	case "error":
		l.base.Error(event, all...)
	default:
		l.base.Info(event, all...)
	}
}

func (l boundLogger) Info(event string, kv ...any)  { l.emit("info", event, kv) }
func (l boundLogger) Warn(event string, kv ...any)  { l.emit("warn", event, kv) }
func (l boundLogger) Error(event string, kv ...any) { l.emit("error", event, kv) }

// With returns a Logger that stamps kv on every line — the unified
// way to attach correlation fields instead of repeating them (or
// forgetting them) at each call site.
func With(log Logger, kv ...any) Logger {
	if len(kv) == 0 {
		return OrNop(log)
	}
	return boundLogger{base: OrNop(log), kv: append([]any(nil), kv...)}
}

// WithTraceLogger returns a Logger stamping tr's ids on every line.
func WithTraceLogger(log Logger, tr Trace) Logger {
	return With(log, tr.KV()...)
}

// LoggerFor returns log bound to ctx's trace (unbound when ctx
// carries none). This is the single logging entry point for code
// running inside a task/workflow/node chain.
func LoggerFor(ctx context.Context, log Logger) Logger {
	if tr, ok := TraceFrom(ctx); ok && !tr.IsZero() {
		return WithTraceLogger(log, tr)
	}
	return OrNop(log)
}
