// Package state defines the P0 workflow/node model, the node and workflow
// state machines (including the "unknown" node state from scheme section
// 16.3), SQLite persistence, the execution event log, and the single
// instance lock.
package state

import "time"

// NodeType is the closed enum of node kinds (BUILD-CONTRACT): all
// types are executable; policy.ValidateNode enforces the preset set.
type NodeType string

const (
	NodeLLM        NodeType = "llm"
	NodeTool       NodeType = "tool"
	NodeSkill      NodeType = "skill"
	NodeMCP        NodeType = "mcp"
	NodeSearch     NodeType = "search"
	NodeFetch      NodeType = "fetch"
	NodeBrowser    NodeType = "browser"
	NodeApproval   NodeType = "approval"
	NodeMemory     NodeType = "memory"
	NodeFile       NodeType = "file"
	NodeTimer      NodeType = "timer"
	NodeSchedule   NodeType = "schedule"
	NodePrompt     NodeType = "prompt"
	NodeLoop       NodeType = "loop"
	NodeCondLoop   NodeType = "condition_loop"
	NodeKnowledge  NodeType = "knowledge"
	NodeCondition  NodeType = "condition"
	NodeClassifier NodeType = "classifier"
	NodeCode       NodeType = "code"
	NodeTemplate   NodeType = "template"
	NodeAggregator NodeType = "aggregator"
	NodeAssigner   NodeType = "assigner"
	NodeExtractor  NodeType = "extractor"
	NodeDocExtract NodeType = "doc_extract"
	NodeHTTP       NodeType = "http"
	NodeStart      NodeType = "start"
	NodeEnd        NodeType = "end"
	NodeDispatch   NodeType = "dispatch"
	// NodeCustom is a user/agent-defined node (internal/customnode):
	// preset = definition id, config carries the hash-pinned snapshot.
	NodeCustom NodeType = "custom"
)

// NodeStatus is the lifecycle state of one node execution.
//
//	pending -> ready -> running -> succeeded / failed / cancelled
//	                     |  ^
//	                     v  | (approval granted: back to ready/running)
//	               awaiting_approval
//	running -> unknown (crash after a side effect, before the receipt was
//	persisted; scheme 16.3) -> failed / cancelled / ready (only after a
//	human has verified what actually happened; never auto-rerun)
type NodeStatus string

const (
	NodeStatusPending          NodeStatus = "pending"
	NodeStatusReady            NodeStatus = "ready"
	NodeStatusRunning          NodeStatus = "running"
	NodeStatusAwaitingApproval NodeStatus = "awaiting_approval"
	NodeStatusSucceeded        NodeStatus = "succeeded"
	NodeStatusFailed           NodeStatus = "failed"
	NodeStatusSkipped          NodeStatus = "skipped"
	NodeStatusCancelled        NodeStatus = "cancelled"
	NodeStatusUnknown          NodeStatus = "unknown"
)

// WorkflowStatus is the lifecycle state of a whole workflow.
type WorkflowStatus string

const (
	WorkflowStatusDraft            WorkflowStatus = "draft"
	WorkflowStatusAwaitingApproval WorkflowStatus = "awaiting_approval"
	WorkflowStatusReady            WorkflowStatus = "ready"
	WorkflowStatusRunning          WorkflowStatus = "running"
	WorkflowStatusPaused           WorkflowStatus = "paused"
	WorkflowStatusFailed           WorkflowStatus = "failed"
	WorkflowStatusCompleted        WorkflowStatus = "completed"
	WorkflowStatusCancelled        WorkflowStatus = "cancelled"
)

// SideEffect classifies what a node may do to the world; policy maps it to
// an approval level (L0-L4).
type SideEffect string

const (
	SideEffectReadOnly    SideEffect = "read_only"
	SideEffectWrite       SideEffect = "write"
	SideEffectExternal    SideEffect = "external"
	SideEffectDestructive SideEffect = "destructive"
)

// Node is one unit of work in a workflow. Type, Preset and SideEffect are
// closed enums validated program-side (policy.ValidateNode); a model may
// only pick registered presets, never invent tool names.
type Node struct {
	ID              string         `json:"id"`
	Type            NodeType       `json:"type"`
	Preset          string         `json:"preset,omitempty"`
	Role            string         `json:"role,omitempty"`
	Goal            string         `json:"goal,omitempty"`
	Inputs          map[string]any `json:"inputs,omitempty"`
	Outputs         []string       `json:"outputs,omitempty"`
	IdempotencyKey  string         `json:"idempotency_key,omitempty"`
	Config          map[string]any `json:"config,omitempty"`
	Permissions     []string       `json:"permissions,omitempty"`
	SuccessCriteria []string       `json:"success_criteria,omitempty"`
	TimeoutMs       int            `json:"timeout_ms,omitempty"`
	SideEffect      SideEffect     `json:"side_effect,omitempty"`
	DependsOn       []string       `json:"depends_on,omitempty"`
}

// Envelope statuses (BUILD-CONTRACT, canonical): ok | failed |
// needs_approval. Legacy spellings error/awaiting_approval are accepted
// on read (NormalizeEnvelopeStatus) and never emitted.
const (
	EnvelopeOK            = "ok"
	EnvelopeFailed        = "failed"
	EnvelopeNeedsApproval = "needs_approval"
)

// NormalizeEnvelopeStatus maps legacy/near-miss spellings to canonical.
func NormalizeEnvelopeStatus(s string) string {
	switch s {
	case "awaiting_approval", "need_approval", "pending_approval", "approval_required":
		return EnvelopeNeedsApproval
	case "error", "fail", "failure", "err":
		return EnvelopeFailed
	case "success", "succeeded", "done", "completed", "complete", "pass", "passed":
		return EnvelopeOK
	default:
		return s
	}
}

// Normalize rewrites the envelope status to canonical form in place.
func (e *Envelope) Normalize() *Envelope {
	if e != nil {
		e.Status = NormalizeEnvelopeStatus(e.Status)
		if e.Artifacts == nil {
			e.Artifacts = []string{}
		}
		if e.Data == nil {
			e.Data = map[string]any{}
		}
	}
	return e
}

// Envelope is the structured output every node returns.
type Envelope struct {
	Status    string         `json:"status"`
	Summary   string         `json:"summary"`
	Artifacts []string       `json:"artifacts"`
	Data      map[string]any `json:"data"`
	Error     *ErrInfo       `json:"error"`
	NextHint  string         `json:"next_hint,omitempty"`
}

// ErrInfo is the machine-readable error inside an Envelope.
type ErrInfo struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Workflow is a persisted DAG of nodes.
type Workflow struct {
	ID        string         `json:"id"`
	Title     string         `json:"title"`
	Template  string         `json:"template,omitempty"`
	Status    WorkflowStatus `json:"status"`
	Nodes     []Node         `json:"nodes"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
}

// NodeRun is one execution attempt of one node. InputHash plus the
// (WorkflowID, NodeID, Attempt) triple make replays idempotent;
// SideEffectState records what is known about the node's side effect:
// "none", "started", "committed", "failed" or "unknown".
type NodeRun struct {
	RunID           string     `json:"run_id"`
	WorkflowID      string     `json:"workflow_id"`
	NodeID          string     `json:"node_id"`
	Attempt         int        `json:"attempt"`
	Status          NodeStatus `json:"status"`
	StartedAt       *time.Time `json:"started_at,omitempty"`
	FinishedAt      *time.Time `json:"finished_at,omitempty"`
	InputHash       string     `json:"input_hash,omitempty"`
	Output          *Envelope  `json:"output,omitempty"`
	ErrorCode       string     `json:"error_code,omitempty"`
	SideEffectState string     `json:"side_effect_state,omitempty"`
}

// nodeTransitions is the node state machine. Terminal states
// (succeeded/failed/skipped/cancelled) have no outgoing edges. unknown may
// only be resolved by a human into failed/cancelled, or back to ready for
// a deliberate re-run after verification (scheme 16.3: no auto-rerun, and
// no unknown->succeeded shortcut that would fabricate a receipt).
var nodeTransitions = map[NodeStatus]map[NodeStatus]bool{
	NodeStatusPending: {
		NodeStatusReady: true, NodeStatusSkipped: true, NodeStatusCancelled: true,
	},
	NodeStatusReady: {
		NodeStatusRunning: true, NodeStatusAwaitingApproval: true,
		NodeStatusPending: true, NodeStatusSkipped: true, NodeStatusCancelled: true,
	},
	NodeStatusRunning: {
		NodeStatusAwaitingApproval: true, NodeStatusSucceeded: true,
		NodeStatusFailed: true, NodeStatusCancelled: true, NodeStatusUnknown: true,
	},
	NodeStatusAwaitingApproval: {
		NodeStatusReady: true, NodeStatusRunning: true, NodeStatusSucceeded: true,
		NodeStatusFailed: true, NodeStatusCancelled: true,
	},
	NodeStatusUnknown: {
		NodeStatusFailed: true, NodeStatusCancelled: true, NodeStatusReady: true,
	},
	NodeStatusSucceeded: {},
	NodeStatusFailed:    {},
	NodeStatusSkipped:   {},
	NodeStatusCancelled: {},
}

// workflowTransitions is the workflow state machine. completed/cancelled
// are terminal; failed may return to ready for an explicit retry.
var workflowTransitions = map[WorkflowStatus]map[WorkflowStatus]bool{
	WorkflowStatusDraft: {
		WorkflowStatusAwaitingApproval: true, WorkflowStatusReady: true,
		WorkflowStatusCancelled: true,
	},
	WorkflowStatusAwaitingApproval: {
		WorkflowStatusReady: true, WorkflowStatusRunning: true,
		WorkflowStatusDraft: true, WorkflowStatusCancelled: true,
		WorkflowStatusFailed: true,
	},
	WorkflowStatusReady: {
		WorkflowStatusRunning: true, WorkflowStatusPaused: true,
		WorkflowStatusAwaitingApproval: true, WorkflowStatusCancelled: true,
	},
	WorkflowStatusRunning: {
		WorkflowStatusPaused: true, WorkflowStatusAwaitingApproval: true,
		WorkflowStatusFailed: true, WorkflowStatusCompleted: true,
		WorkflowStatusCancelled: true,
	},
	WorkflowStatusPaused: {
		WorkflowStatusReady: true, WorkflowStatusRunning: true,
		WorkflowStatusFailed: true, WorkflowStatusCancelled: true,
	},
	WorkflowStatusFailed: {
		WorkflowStatusReady: true, WorkflowStatusCancelled: true,
	},
	WorkflowStatusCompleted: {},
	WorkflowStatusCancelled: {},
}

// ValidNodeTransition reports whether a node may move from -> to. An
// identity transition on a known state is valid (idempotent re-assert);
// unknown state names are never valid.
func ValidNodeTransition(from, to NodeStatus) bool {
	next, ok := nodeTransitions[from]
	if !ok {
		return false
	}
	if _, ok := nodeTransitions[to]; !ok {
		return false
	}
	if from == to {
		return true
	}
	return next[to]
}

// ValidWorkflowTransition reports whether a workflow may move from -> to.
// Identity on a known state is valid; unknown names never are.
func ValidWorkflowTransition(from, to WorkflowStatus) bool {
	next, ok := workflowTransitions[from]
	if !ok {
		return false
	}
	if _, ok := workflowTransitions[to]; !ok {
		return false
	}
	if from == to {
		return true
	}
	return next[to]
}

// IsTerminalNodeStatus reports whether s is a terminal node state.
func IsTerminalNodeStatus(s NodeStatus) bool {
	switch s {
	case NodeStatusSucceeded, NodeStatusFailed, NodeStatusSkipped, NodeStatusCancelled:
		return true
	}
	return false
}
