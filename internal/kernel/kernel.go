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

import (
	"strings"

	"lever/internal/infrastructure/errcode"
)

func trimSpace(s string) string { return strings.TrimSpace(s) }

func truncateRunes(s string, max int) string {
	if r := []rune(s); len(r) > max {
		return string(r[:max])
	}
	return s
}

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

// Envelope statuses (BUILD-CONTRACT, canonical): ok | partial |
// failed | needs_approval. partial (Phase 4) is a first-class
// outcome — some of the work landed, some did not — not a
// success to round up or a failure to round down; it was
// already the legacy spelling the workflow scheduler accepted
// as success-with-caveats. Legacy spellings
// error/awaiting_approval are accepted on read
// (NormalizeEnvelopeStatus) and never emitted. This is the
// single definition site: workflow.StatusOK/StatusPartial/
// StatusFailed/StatusNeedsApproval and task.EnvelopeOK/
// EnvelopePartial/EnvelopeFailed/EnvelopeNeedsApproval are
// aliases of these constants.
const (
	EnvelopeOK            = "ok"
	EnvelopePartial       = "partial"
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
	case "partial_success", "partially_completed", "partially_done", "incomplete":
		return EnvelopePartial
	default:
		return s
	}
}

// Envelope is the structured output every node returns (the
// runtime/persisted form: it carries the machine-readable Error;
// the workflow contract Envelope omits Error and the task
// Envelope adds TaskID — see the package comment).
//
// Phase 4 structured result fields (Body/Findings/
// ChangedFiles/Tests/Unresolved/Errors) ride on all three
// envelope shapes with identical JSON names, so a sub-agent
// result, a workflow node result and a task result speak one
// vocabulary. All are optional: legacy envelopes without them
// read exactly as before.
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
	// Body is the natural-language report text (the 正文 the
	// pre-Phase-4 envelope had no field for, which is why raw
	// JSON used to be shown as the answer).
	Body string `json:"body,omitempty"`
	// Findings are evidence-backed observations; ChangedFiles
	// the exact paths touched; Tests the test evidence as
	// reported (command + outcome, only tests actually run);
	// Unresolved what is left open; Errors what went wrong.
	Findings     []string `json:"findings,omitempty"`
	ChangedFiles []string `json:"changed_files,omitempty"`
	Tests        []string `json:"tests,omitempty"`
	Unresolved   []string `json:"unresolved,omitempty"`
	Errors       []string `json:"errors,omitempty"`
}

// StructuredResult is the envelope's result-protocol view:
// the fields the main agent reviews and the task centre
// renders, without Data/raw/tool internals.
type StructuredResult struct {
	Status       string   `json:"status"`
	Summary      string   `json:"summary,omitempty"`
	Body         string   `json:"body,omitempty"`
	Findings     []string `json:"findings,omitempty"`
	ChangedFiles []string `json:"changed_files,omitempty"`
	Tests        []string `json:"tests,omitempty"`
	Unresolved   []string `json:"unresolved,omitempty"`
	Errors       []string `json:"errors,omitempty"`
	Artifacts    []string `json:"artifacts,omitempty"`
	NextHint     string   `json:"next_hint,omitempty"`
}

// Structured projects the envelope onto StructuredResult,
// lifting legacy Data copies of the structured fields when
// the typed fields are empty (pre-Phase-4 producers sometimes
// parked them in Data).
func (e *Envelope) Structured() StructuredResult {
	if e == nil {
		return StructuredResult{Status: EnvelopeFailed}
	}
	r := StructuredResult{
		Status: NormalizeEnvelopeStatus(e.Status), Summary: e.Summary,
		Body: e.Body, Findings: e.Findings, ChangedFiles: e.ChangedFiles,
		Tests: e.Tests, Unresolved: e.Unresolved, Errors: e.Errors,
		Artifacts: e.Artifacts, NextHint: e.NextHint,
	}
	r.liftFromData(e.Data)
	return r.Normalize()
}

func (r *StructuredResult) liftFromData(data map[string]any) {
	if data == nil {
		return
	}
	if r.Body == "" {
		if v, ok := data["body"].(string); ok {
			r.Body = v
		}
	}
	lift := func(dst *[]string, key string) {
		if len(*dst) > 0 {
			return
		}
		switch v := data[key].(type) {
		case []string:
			*dst = v
		case []any:
			for _, item := range v {
				if s, ok := item.(string); ok && s != "" {
					*dst = append(*dst, s)
				}
			}
		case string:
			if v != "" {
				*dst = []string{v}
			}
		}
	}
	lift(&r.Findings, "findings")
	lift(&r.ChangedFiles, "changed_files")
	lift(&r.Tests, "tests")
	lift(&r.Unresolved, "unresolved")
	lift(&r.Errors, "errors")
}

// Normalize cleans a structured result for persistence and
// display: canonical status (unknown fails closed), secrets
// redacted, lists trimmed/deduped/capped, body capped. It
// never invents content: an ok result with no body stays
// body-less so the main-agent review can flag the gap.
func (r StructuredResult) Normalize() StructuredResult {
	r.Status = NormalizeEnvelopeStatus(r.Status)
	switch r.Status {
	case EnvelopeOK, EnvelopePartial, EnvelopeFailed, EnvelopeNeedsApproval:
	default:
		r.Status = EnvelopeFailed
	}
	r.Summary = RedactSecrets(truncateRunes(r.Summary, 2000))
	r.Body = RedactSecrets(truncateRunes(r.Body, 20000))
	r.NextHint = RedactSecrets(truncateRunes(r.NextHint, 2000))
	r.Findings = cleanResultList(r.Findings)
	r.ChangedFiles = cleanResultList(r.ChangedFiles)
	r.Tests = cleanResultList(r.Tests)
	r.Unresolved = cleanResultList(r.Unresolved)
	r.Errors = cleanResultList(r.Errors)
	r.Artifacts = cleanResultList(r.Artifacts)
	return r
}

func cleanResultList(in []string) []string {
	if len(in) == 0 {
		return in
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = RedactSecrets(truncateRunes(trimSpace(s), 1000))
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
		if len(out) >= 50 {
			break
		}
	}
	return out
}

// Normalize rewrites the envelope status to canonical form in
// place and redacts every user-visible text field (Phase 4:
// a summary/body/data value must never carry a credential
// into persistence or the UI).
func (e *Envelope) Normalize() *Envelope {
	if e != nil {
		e.Status = NormalizeEnvelopeStatus(e.Status)
		if e.Artifacts == nil {
			e.Artifacts = []string{}
		}
		if e.Data == nil {
			e.Data = map[string]any{}
		}
		r := e.Structured()
		e.Summary, e.Body, e.NextHint = r.Summary, r.Body, r.NextHint
		e.Findings, e.ChangedFiles, e.Tests = r.Findings, r.ChangedFiles, r.Tests
		e.Unresolved, e.Errors, e.Artifacts = r.Unresolved, r.Errors, r.Artifacts
		if e.Artifacts == nil {
			e.Artifacts = []string{}
		}
		e.Data = RedactData(e.Data)
		if e.Error != nil {
			e.Error.Message = RedactSecrets(e.Error.Message)
		}
	}
	return e
}

// ErrInfo is the machine-readable error inside an Envelope.
// Retryable/NeedsApproval ride along so the model side can
// decide (retry vs stop-and-wait) from structured fields, not
// by parsing the message text.
type ErrInfo struct {
	Code          string `json:"code"`
	Message       string `json:"message"`
	Retryable     bool   `json:"retryable,omitempty"`
	NeedsApproval bool   `json:"needs_approval,omitempty"`
}
