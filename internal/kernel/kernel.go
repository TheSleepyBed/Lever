// Package kernel is the shared-kernel leaf package (M12 step 3,
// docs/architecture/M12_STATE_OWNERSHIP_MAP.md §3.1): the value
// types every module speaks — node type / side-effect / status
// enums and the result Envelope — with no business dependency of
// its own (only the errcode leaf). Policy, tools, handlers and
// the scheduler all consume these types; none of them owns them,
// so they live here instead of inside infrastructure/state (the
// repository) or any one domain module. Registered as a formal
// leaf allowance in the architecture test, like the ADR-0011
// infrastructure leaves: anyone may import kernel, kernel
// imports no business package.
//
// Aggregates (Workflow definition, WorkflowRun, Node, NodeRun)
// are NOT here: they belong to the workflow domain
// (internal/workflow/workflow). The workflow contract Envelope
// and the task Envelope also stay in their domains (different
// shapes: no Error field / a TaskID field); only their status
// constants converge on the definitions below.
package kernel

import "lever/internal/infrastructure/errcode"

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

// NodeTypes lists every legal node type, sorted.
func NodeTypes() []NodeType {
	return []NodeType{NodeApproval, NodeBrowser, NodeFetch, NodeFile, NodeLLM,
		NodeCondLoop, NodeLoop, NodeMCP, NodeMemory, NodePrompt, NodeSchedule,
		NodeSearch, NodeSkill, NodeTimer, NodeTool,
		NodeKnowledge, NodeCondition, NodeClassifier, NodeCode, NodeTemplate, NodeAggregator, NodeAssigner, NodeExtractor, NodeDocExtract, NodeHTTP, NodeStart, NodeEnd, NodeDispatch, NodeCustom}
}

func (t NodeType) Valid() bool {
	switch t {
	case NodeLLM, NodeTool, NodeSkill, NodeMCP, NodeSearch, NodeFetch,
		NodeBrowser, NodeApproval, NodeMemory, NodeFile,
		NodeTimer, NodeSchedule, NodePrompt, NodeLoop, NodeCondLoop,
		NodeKnowledge, NodeCondition, NodeClassifier, NodeCode, NodeTemplate, NodeAggregator, NodeAssigner, NodeExtractor, NodeDocExtract, NodeHTTP, NodeStart, NodeEnd, NodeDispatch, NodeCustom:
		return true
	}
	return false
}

// IsModel reports whether the node consumes the single model lease.
// Model nodes always run strictly serially (P1-02).
func (t NodeType) IsModel() bool {
	return t == NodeLLM || t == NodeClassifier || t == NodeExtractor || t == NodeDispatch
}

// SideEffect classifies what a node may do to the world; policy maps it to
// an approval level (L0-L4).
type SideEffect string

const (
	SideEffectReadOnly    SideEffect = "read_only"
	SideEffectWrite       SideEffect = "write"
	SideEffectExternal    SideEffect = "external"
	SideEffectDestructive SideEffect = "destructive"
)

func (s SideEffect) Valid() bool {
	switch s {
	case "", SideEffectReadOnly, SideEffectWrite, SideEffectExternal, SideEffectDestructive:
		return true
	}
	return false
}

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

// Envelope statuses (BUILD-CONTRACT, canonical): ok | failed |
// needs_approval. Legacy spellings error/awaiting_approval are accepted
// on read (NormalizeEnvelopeStatus) and never emitted. This is the
// single definition site: workflow.StatusOK/StatusFailed/
// StatusNeedsApproval and task.EnvelopeOK/EnvelopeFailed/
// EnvelopeNeedsApproval are aliases of these constants.
const (
	EnvelopeOK            = "ok"
	EnvelopeFailed        = "failed"
	EnvelopeNeedsApproval = errcode.NeedsApproval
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

// Envelope is the structured output every node returns (the
// runtime/persisted form: it carries the machine-readable Error;
// the workflow contract Envelope omits Error and the task
// Envelope adds TaskID — see the package comment).
type Envelope struct {
	// Version is the node-output envelope contract version
	// (workflow.EnvelopeVersion); 0 = legacy persisted envelope.
	Version   int            `json:"version,omitempty"`
	Status    string         `json:"status"`
	Summary   string         `json:"summary"`
	Artifacts []string       `json:"artifacts"`
	Data      map[string]any `json:"data"`
	Error     *ErrInfo       `json:"error"`
	NextHint  string         `json:"next_hint,omitempty"`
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

// ErrInfo is the machine-readable error inside an Envelope.
type ErrInfo struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}
