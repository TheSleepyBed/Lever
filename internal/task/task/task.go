// Package task is the dispatchable unit of work in the final
// architecture (P0-08): a persisted state machine driven through
// the global FIFO queue under the unique model lease.
//
//	queued -> planning -> running -> completed
//	                          |  -> waiting_approval -> queued (approved)
//	                          |                     -> failed (rejected)
//	                          -> failed / cancelled / unknown
//
// unknown = interrupted after a possible side effect; never
// auto-rerun, a human resolves it. Approval waits release the
// lease so unrelated tasks keep flowing.
package task

import (
	"errors"
	"fmt"
	"lever/internal/kernel"
	"lever/prompt"
	"strings"
)

type Status string

const (
	StatusQueued          Status = "queued"
	StatusPlanning        Status = "planning"
	StatusRunning         Status = "running"
	StatusWaitingApproval Status = "waiting_approval"
	StatusCompleted       Status = "completed"
	StatusFailed          Status = "failed"
	StatusCancelled       Status = "cancelled"
	StatusUnknown         Status = "unknown"
)

var transitions = map[Status]map[Status]bool{
	StatusQueued:   {StatusPlanning: true, StatusCancelled: true, StatusFailed: true},
	StatusPlanning: {StatusRunning: true, StatusCancelled: true, StatusFailed: true, StatusUnknown: true, StatusQueued: true, StatusCompleted: true},
	// running->queued: auto-approve requeue (approved flag set,
	// executor re-runs). planning/waiting/unknown->completed:
	// finish fallback resolves a task from any non-terminal
	// state so it never hangs ownerless.
	StatusRunning: {
		StatusWaitingApproval: true, StatusCompleted: true, StatusFailed: true,
		StatusCancelled: true, StatusUnknown: true, StatusQueued: true,
	},
	StatusWaitingApproval: {StatusQueued: true, StatusCancelled: true, StatusFailed: true, StatusCompleted: true},
	StatusUnknown:         {StatusQueued: true, StatusFailed: true, StatusCancelled: true, StatusCompleted: true},
	StatusCompleted:       {},
	StatusFailed:          {StatusQueued: true}, // explicit retry only
	StatusCancelled:       {},
}

// ValidTransition reports whether from->to is legal. Identity on a
// known state is valid (idempotent re-assert); unknown names never.
func ValidTransition(from, to Status) bool {
	next, ok := transitions[from]
	if !ok {
		return false
	}
	if _, ok := transitions[to]; !ok {
		return false
	}
	return from == to || next[to]
}

func (s Status) Terminal() bool {
	return s == StatusCompleted || s == StatusFailed || s == StatusCancelled
}

// Envelope is the structured result every task returns (build
// contract). Status is ok | partial | failed |
// needs_approval. Phase 4 adds the report body and the
// structured result fields (findings / changed files / tests
// / unresolved / errors) with the same JSON names as the
// kernel/workflow envelopes; all optional, so legacy
// result_json rows read unchanged.
type Envelope struct {
	Status    string         `json:"status"`
	Summary   string         `json:"summary"`
	Artifacts []string       `json:"artifacts"`
	NextHint  string         `json:"next_hint,omitempty"`
	TaskID    string         `json:"task_id,omitempty"`
	Data      map[string]any `json:"data,omitempty"`
	// Body is the sub-agent's natural-language report (正文).
	Body         string   `json:"body,omitempty"`
	Findings     []string `json:"findings,omitempty"`
	ChangedFiles []string `json:"changed_files,omitempty"`
	Tests        []string `json:"tests,omitempty"`
	Unresolved   []string `json:"unresolved,omitempty"`
	Errors       []string `json:"errors,omitempty"`
}

// Envelope status constants alias the kernel definitions (M12
// step 3): one spelling site for the workflow/task/kernel
// envelopes; the values are the historical wire strings.
const (
	EnvelopeOK            = kernel.EnvelopeOK
	EnvelopePartial       = kernel.EnvelopePartial
	EnvelopeFailed        = kernel.EnvelopeFailed
	EnvelopeNeedsApproval = kernel.EnvelopeNeedsApproval
)

// Structured projects the envelope onto the shared result
// protocol view the main agent reviews.
func (e Envelope) Structured() kernel.StructuredResult {
	// Legacy producers parked structured fields in Data; the
	// kernel projection lifts them.
	ke := &kernel.Envelope{Status: e.Status, Summary: e.Summary, Body: e.Body,
		Findings: e.Findings, ChangedFiles: e.ChangedFiles, Tests: e.Tests,
		Unresolved: e.Unresolved, Errors: e.Errors, Artifacts: e.Artifacts,
		NextHint: e.NextHint, Data: e.Data}
	return ke.Structured()
}

func OK(summary string) Envelope {
	return Envelope{Status: EnvelopeOK, Summary: summary, Artifacts: []string{}}
}

func Failed(summary, hint string) Envelope {
	return Envelope{Status: EnvelopeFailed, Summary: summary, Artifacts: []string{}, NextHint: hint}
}

func NeedsApproval(summary string) Envelope {
	return Envelope{Status: EnvelopeNeedsApproval, Summary: summary, Artifacts: []string{},
		NextHint: "Approve or reject in the approval centre and the task continues"}
}

// Normalize repairs an envelope coming back from a model/executor:
// unknown status becomes failed (fail-closed), nil artifacts
// become [], summary/body/lists are capped, and every
// user-visible text field (including Data) is secret-redacted
// before persistence or display (Phase 4).
func (e Envelope) Normalize() Envelope {
	e.Status = kernel.NormalizeEnvelopeStatus(e.Status)
	switch e.Status {
	case EnvelopeOK, EnvelopePartial, EnvelopeFailed, EnvelopeNeedsApproval:
	default:
		e.Status = EnvelopeFailed
		if e.Summary == "" {
			e.Summary = "The executor returned an unrecognised result status"
		}
	}
	r := e.Structured()
	e.Summary, e.Body, e.NextHint = r.Summary, r.Body, r.NextHint
	e.Findings, e.ChangedFiles, e.Tests = r.Findings, r.ChangedFiles, r.Tests
	e.Unresolved, e.Errors, e.Artifacts = r.Unresolved, r.Errors, r.Artifacts
	if e.Artifacts == nil {
		e.Artifacts = []string{}
	}
	e.Data = kernel.RedactData(e.Data)
	return e
}

// ErrNeedsApproval is returned by an Executor to suspend the task
// for human approval. The lease is released while waiting.
type ApprovalRequest struct {
	Level   int
	Subject string
	Detail  string
}

type NeedsApprovalError struct{ Request ApprovalRequest }

func (e *NeedsApprovalError) Error() string {
	return fmt.Sprintf("needs approval (L%d): %s", e.Request.Level, e.Request.Subject)
}

func AsNeedsApproval(err error) (*ApprovalRequest, bool) {
	var na *NeedsApprovalError
	if errors.As(err, &na) {
		return &na.Request, true
	}
	return nil, false
}

// Roles is the closed preset enum. A model may pick one; it may
// never invent one.
var Roles = []string{"researcher", "analyst", "coder", "reviewer", "planner", "operator", "writer"}

func ValidRole(role string) bool {
	for _, r := range Roles {
		if r == role {
			return true
		}
	}
	return false
}

// RolePreset is one preset definition (configs/roles.yaml).
type RolePreset struct {
	Name            string   `json:"name"`
	Description     string   `json:"description"`
	SystemPrompt    string   `json:"system_prompt"`
	Tools           []string `json:"tools"`
	PermissionLevel int      `json:"permission_level"` // approval ceiling L0-L3
	TimeoutMs       int      `json:"timeout_ms,omitempty"`
}

// DefaultRoles: role system prompts live in prompt/subagent-<role>.md
// (editable, embedded fallback); configs/roles.yaml carries tools/
// permission levels and may override a prompt explicitly.
func DefaultRoles() map[string]RolePreset {
	mk := func(name, desc, sysPrompt string, tools []string, level int) RolePreset {
		return RolePreset{Name: name, Description: desc, SystemPrompt: sysPrompt,
			Tools: tools, PermissionLevel: level}
	}
	roles := []RolePreset{
		mk("researcher", "资料搜集与核实", prompt.Get("subagent-researcher.md"),
			[]string{"search", "fetch", "file_read", "browser"}, 1),
		mk("analyst", "数据分析", prompt.Get("subagent-analyst.md"),
			[]string{"file_read", "file_list"}, 1),
		mk("coder", "代码编写与修改", prompt.Get("subagent-coder.md"),
			[]string{"file_read", "file_write", "shell"}, 2),
		mk("reviewer", "审查与挑错", prompt.Get("subagent-reviewer.md"),
			[]string{"file_read", "file_list"}, 1),
		mk("planner", "任务拆解与计划", prompt.Get("subagent-planner.md"),
			[]string{"file_read"}, 0),
		mk("operator", "受控本机操作", prompt.Get("subagent-operator.md"),
			[]string{"file_read", "file_write", "shell", "browser"}, 3),
		mk("writer", "写作与整理成文", prompt.Get("subagent-writer.md"),
			[]string{"file_read", "file_write"}, 1),
	}
	out := make(map[string]RolePreset, len(roles))
	for _, r := range roles {
		out[r.Name] = r
	}
	return out
}

// ValidateRoles checks a preset set fail-closed: exactly the known
// roles may appear, permission ceilings stay within L0-L3.
func ValidateRoles(roles map[string]RolePreset) error {
	for name, r := range roles {
		if !ValidRole(name) {
			return fmt.Errorf("task: unknown role preset %q", name)
		}
		if r.PermissionLevel < 0 || r.PermissionLevel > 3 {
			return fmt.Errorf("task: role %s permission_level %d out of range [0,3]", name, r.PermissionLevel)
		}
		if strings.TrimSpace(r.SystemPrompt) == "" {
			return fmt.Errorf("task: role %s has empty system_prompt", name)
		}
	}
	return nil
}

// ErrIllegalTransition is returned by Transition for a move the
// state machine forbids. Never silently ignored by callers that
// asked for the move.
var ErrIllegalTransition = errors.New("task: illegal state transition")

// CheckTransition validates from->to against the table.
func CheckTransition(from, to Status) error {
	if !ValidTransition(from, to) {
		return fmt.Errorf("%w: %s -> %s", ErrIllegalTransition, from, to)
	}
	return nil
}
