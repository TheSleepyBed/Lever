package nodekit

// facade.go is the single seam between the node-category handler
// packages and the rest of the system. Category packages
// (modelnodes, toolnodes, ...) import only nodekit + workflow +
// kernel/errcode; every foreign-module type or function they need
// is re-exported or wrapped here, so the handlers subtree keeps
// exactly one set of cross-module edges (nodekit's, registered in
// internal/architecture/exceptions_test.go) instead of one set per
// category. Aliases keep types identical — no conversion, no
// behaviour change.

import (
	"context"

	"lever/internal/infrastructure/storage"
	"lever/internal/kernel"
	"lever/internal/knowledge/memory"
	"lever/internal/knowledge/retrieval"
	"lever/internal/knowledge/wiki"
	"lever/internal/observability/watchdog"
	"lever/internal/policy/approval"
	"lever/internal/policy/policy"
	"lever/internal/task/task"
	"lever/internal/tools/adapter"
	"lever/internal/workflow/workflow"
)

// Tool adapter seam.
type (
	ToolRequest  = adapter.Request
	ToolResult   = adapter.Result
	ProcessSpec  = adapter.ProcessSpec
	ToolRegistry = adapter.Registry
)

const (
	KindFile    = adapter.KindFile
	KindCommand = adapter.KindCommand
	KindShell   = adapter.KindShell
	KindSearch  = adapter.KindSearch
	KindFetch   = adapter.KindFetch
	KindBrowser = adapter.KindBrowser
	KindMCP     = adapter.KindMCP
	KindProcess = adapter.KindProcess
	KindSkill   = adapter.KindSkill
)

// InvokeRegistry runs one tool request on the deps registry (or
// the default registry when deps carries none).
func (a *Deps) InvokeRegistry(ctx context.Context, req ToolRequest) ToolResult {
	return a.ToolRegistryOrDefault().Invoke(ctx, req)
}

// ExtractText extracts plain text from a document payload.
func ExtractText(name string, raw []byte) (string, string, error) {
	return retrieval.ExtractText(name, raw)
}

// CronExpr is a parsed 5-field cron expression.
type CronExpr = watchdog.CronExpr

// ParseCron parses a 5-field cron expression.
func ParseCron(expr string) (*CronExpr, error) { return watchdog.ParseCron(expr) }

// Approval seam.
type ApprovalRequest = approval.Request

// NodeApprovalID is the deterministic approval-card id of a node.
func NodeApprovalID(workflowID, nodeID string) string {
	return approval.NodeApprovalID(workflowID, nodeID)
}

// Knowledge seam.
type WikiCandidate = wiki.Candidate

// RenderMemoryInjection renders memory fragments for injection.
func RenderMemoryInjection(frags []memory.Fragment) string {
	return memory.RenderInjection(frags)
}

// Policy seam.
type (
	PolicyDecision = policy.Decision
	GateOptions    = policy.GateOptions
	Permissions    = policy.Permissions
	PolicyLevel    = policy.Level
)

const (
	VerdictDeny         = policy.VerdictDeny
	VerdictNeedApproval = policy.VerdictNeedApproval
	LevelL3             = policy.L3
)

// IsRolePreset reports whether preset names a dispatch role.
func IsRolePreset(preset string) bool { return policy.Roles[preset] }

// Gate applies the permission gate to one policy decision.
func Gate(dec PolicyDecision, opts GateOptions) (policy.Verdict, string) {
	return policy.Gate(dec, opts)
}

// GateModel is Gate with the English model-facing reason.
func GateModel(dec PolicyDecision, opts GateOptions) (policy.Verdict, string) {
	return policy.GateModel(dec, opts)
}

// ParseModelEnvelope extracts the result envelope from model text.
func ParseModelEnvelope(raw string) (*kernel.Envelope, error) {
	return policy.ParseEnvelope(raw)
}

// ValidateNodeSpec validates one node's policy-relevant fields.
func ValidateNodeSpec(n workflow.Node) error {
	return policy.ValidateNode(SpecOf(n))
}

// LoadPermissions reads the permission mode from dataDir.
func LoadPermissions(dataDir string) Permissions {
	return policy.LoadPermissions(dataDir)
}

// DecideWithOutsideExempt judges a node, exempting listed paths.
func DecideWithOutsideExempt(n workflow.Node, perms Permissions, workspace string, exempt []string) PolicyDecision {
	return policy.DecideWithOutsideExempt(SpecOf(n), perms, workspace, exempt)
}

// OutsidePaths lists node paths outside the workspace.
func OutsidePaths(n workflow.Node, workspace string) []string {
	return policy.OutsidePaths(SpecOf(n), workspace)
}

// ActionOf names the policy action of a node.
func ActionOf(n workflow.Node) string { return policy.ActionOf(SpecOf(n)) }

// NodePath returns the primary path a node touches, if any.
func NodePath(n workflow.Node) string { return policy.NodePath(SpecOf(n)) }

// Task seam.
type (
	SubmitRequest = task.SubmitRequest
	TaskRecord    = storage.Task
)

const (
	EnvelopeNeedsApproval = task.EnvelopeNeedsApproval
	StatusWaitingApproval = task.StatusWaitingApproval
)

// ValidRole reports whether role is a dispatchable role.
func ValidRole(role string) bool { return task.ValidRole(role) }

// InternalSubmitter is the optional internal-submit capability of
// the task service (approval re-runs reuse the waiting task).
type InternalSubmitter interface {
	SubmitInternal(SubmitRequest, bool) (*TaskRecord, error)
}
