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
	StatusPlanning: {StatusRunning: true, StatusCancelled: true, StatusFailed: true, StatusUnknown: true, StatusQueued: true},
	StatusRunning: {
		StatusWaitingApproval: true, StatusCompleted: true, StatusFailed: true,
		StatusCancelled: true, StatusUnknown: true,
	},
	StatusWaitingApproval: {StatusQueued: true, StatusCancelled: true, StatusFailed: true},
	StatusUnknown:         {StatusQueued: true, StatusFailed: true, StatusCancelled: true},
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
// contract). Status is ok | failed | needs_approval.
type Envelope struct {
	Status    string         `json:"status"`
	Summary   string         `json:"summary"`
	Artifacts []string       `json:"artifacts"`
	NextHint  string         `json:"next_hint,omitempty"`
	TaskID    string         `json:"task_id,omitempty"`
	Data      map[string]any `json:"data,omitempty"`
}

const (
	EnvelopeOK            = "ok"
	EnvelopeFailed        = "failed"
	EnvelopeNeedsApproval = "needs_approval"
)

func OK(summary string) Envelope {
	return Envelope{Status: EnvelopeOK, Summary: summary, Artifacts: []string{}}
}

func Failed(summary, hint string) Envelope {
	return Envelope{Status: EnvelopeFailed, Summary: summary, Artifacts: []string{}, NextHint: hint}
}

func NeedsApproval(summary string) Envelope {
	return Envelope{Status: EnvelopeNeedsApproval, Summary: summary, Artifacts: []string{},
		NextHint: "在审批中心批准或拒绝后任务继续"}
}

// Normalize repairs an envelope coming back from a model/executor:
// unknown status becomes failed (fail-closed), nil artifacts
// become [], summary is truncated.
func (e Envelope) Normalize() Envelope {
	switch e.Status {
	case EnvelopeOK, EnvelopeFailed, EnvelopeNeedsApproval:
	default:
		e.Status = EnvelopeFailed
		if e.Summary == "" {
			e.Summary = "执行器返回了无法识别的结果状态"
		}
	}
	if e.Artifacts == nil {
		e.Artifacts = []string{}
	}
	if r := []rune(e.Summary); len(r) > 2000 {
		e.Summary = string(r[:2000])
	}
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

// DefaultRoles mirrors configs/roles.yaml; the file, when present,
// overrides these after validation.
func DefaultRoles() map[string]RolePreset {
	mk := func(name, desc, prompt string, tools []string, level int) RolePreset {
		return RolePreset{Name: name, Description: desc, SystemPrompt: prompt,
			Tools: tools, PermissionLevel: level}
	}
	roles := []RolePreset{
		mk("researcher", "资料搜集与核实", "你是研究子 Agent：搜集并核实资料，结论必须给出处；不确定的明确标注未核实。只做被派发的子任务，不再派发子任务。",
			[]string{"search", "fetch", "file_read"}, 1),
		mk("analyst", "数据分析", "你是分析子 Agent：对给定数据做计算与对比，给出数值依据和口径；不编造数据。只做被派发的子任务。",
			[]string{"file_read", "file_list"}, 1),
		mk("coder", "代码编写与修改", "你是编码子 Agent：在指定范围内改代码，先读后写，改完自测并报告改动文件。只做被派发的子任务，不再派发子任务。",
			[]string{"file_read", "file_write", "shell"}, 2),
		mk("reviewer", "审查与挑错", "你是审查子 Agent：只读审查，逐条列出问题、严重程度和证据；不直接修改。只做被派发的子任务。",
			[]string{"file_read", "file_list"}, 1),
		mk("planner", "任务拆解与计划", "你是规划子 Agent：把目标拆成可串行执行的子任务清单，标明依赖与验收标准；不执行。只做被派发的子任务。",
			[]string{"file_read"}, 0),
		mk("operator", "受控本机操作", "你是操作子 Agent：只执行被明确授权的本机操作，危险动作先停下等审批。只做被派发的子任务，不再派发子任务。",
			[]string{"file_read", "file_write", "shell"}, 3),
		mk("writer", "写作与整理成文", "你是写作子 Agent：基于给定材料成文，不引入材料外事实；结构清晰。只做被派发的子任务。",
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
