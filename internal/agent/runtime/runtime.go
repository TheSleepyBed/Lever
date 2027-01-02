// Package runtime is the Agent Runtime boundary (ADR-0005):
// Task/Workflow depend only on this interface; kernel-specific
// assumptions (dsh profile patch, ACP event shapes, tool names,
// discovery/download) live in an adapter such as internal/agent/dsh.
// Swapping the kernel (e.g. thincoder) means writing a new adapter,
// not touching Task/Workflow.
package runtime

import (
	"context"

	"lever/internal/infrastructure/errcode"
	"lever/internal/kernel"
)

// Capabilities declares what a kernel can do, so callers degrade
// explicitly instead of assuming dsh behaviour.
type Capabilities struct {
	Tools          bool // sub-agent can call tools
	Streaming      bool // Dispatch observes message/thought/tool events
	Cancel         bool // Cancel(sessionID) is honoured
	ModelSync      bool // UpdateModel reaches the kernel
	CapabilitySync bool // skills/MCP mounts can be synced into the kernel
}

// Event kinds are kernel-neutral: message | thought | tool.
type Event struct {
	Kind string
	Text string
}

type Request struct {
	Cwd     string
	Prompt  string
	Observe func(Event) // nil = no streaming
}

type Usage struct {
	InputTokens  int64 `json:"input_tokens,omitempty"`
	OutputTokens int64 `json:"output_tokens,omitempty"`
	TotalTokens  int64 `json:"total_tokens,omitempty"`
	ContextSize  int64 `json:"context_size,omitempty"`
}

type Result struct {
	SessionID  string
	Text       string
	Reasoning  string
	StopReason string
	Usage      Usage
	// ToolCalls is the structured tool-activity record
	// (names only; arguments stay inside the kernel session),
	// kept apart from Text/Reasoning (Phase 4).
	ToolCalls []kernel.ToolCall
}

// Response projects the kernel result onto the unified
// layered ModelResponse: content / reasoning / tool calls /
// metadata separate, raw never synthesised.
func (r *Result) Response() kernel.ModelResponse {
	if r == nil {
		return kernel.ModelResponse{Status: kernel.EnvelopeFailed}
	}
	resp := kernel.ModelResponse{
		Content: r.Text, Reasoning: r.Reasoning, ToolCalls: r.ToolCalls,
		Metadata: kernel.ResponseMetadata{
			FinishReason: r.StopReason, SessionID: r.SessionID,
			PromptTokens:     int(r.Usage.InputTokens),
			CompletionTokens: int(r.Usage.OutputTokens),
		},
	}
	return *resp.Normalize()
}

// Error is the kernel-neutral failure shape. Code is stable and
// machine-readable (runtime_not_found, runtime_exit, rpc_error,
// timeout, cancelled, invalid_cwd, model_not_configured, ...);
// adapters map kernel codes onto it. Transient marks failures
// worth one fresh-session retry for read-only roles.
type Error struct {
	Code      string
	Message   string
	Transient bool
}

func (e *Error) Error() string { return "runtime: " + e.Code + ": " + e.Message }

// NotFound reports the kernel executable is unavailable; callers
// degrade to provider-direct instead of failing.
func (e *Error) NotFound() bool { return e != nil && e.Code == errcode.RuntimeNotFound }

// Runtime is one agent kernel. Implementations own process
// lifecycle and session shape; callers own task/workflow state.
type Runtime interface {
	Name() string
	Capabilities() Capabilities
	Available() bool // kernel discoverable right now
	Start(ctx context.Context) error
	Close() error
	// Dispatch runs one disposable sub-agent session to completion.
	Dispatch(ctx context.Context, req Request) (*Result, error)
	Cancel(sessionID string)
	// SyncCapabilities reconciles the approved+enabled tool/skill
	// set into the kernel; exact set, removals included.
	SyncCapabilities(mounts []CapabilityMount, skills []SkillRef) error
	// ImportProfile reads model config from an existing kernel
	// installation, if any.
	ImportProfile() (ProfileImport, error)
	Status() RuntimeStatus
	// Restart relaunches the kernel to load synced capabilities.
	Restart(ctx context.Context)
}

// CapabilityMount is one approved+enabled tool server to expose to
// the kernel. EnvAllowlist names pass through by name only.
type CapabilityMount struct {
	Name         string
	Command      string
	Args         []string
	EnvAllowlist []string
	Cwd          string
}

// SkillRef is one approved+enabled skill to materialize into the
// kernel. Materialize writes the skill content into dir (adapter
// owns dir layout, pruning and index).
type SkillRef struct {
	ID, Name, Version, Hash string
	Permissions             []string
	Materialize             func(dir string) error
}

// ProfileImport is model config read from an existing kernel
// installation. APIKeyEnv is a variable name only, never a value.
type ProfileImport struct {
	Found         bool   `json:"found"`
	SourcePath    string `json:"source_path,omitempty"`
	Provider      string `json:"provider,omitempty"`
	BaseURL       string `json:"base_url,omitempty"`
	Model         string `json:"model,omitempty"`
	APIKeyEnv     string `json:"api_key_env,omitempty"`
	ContextWindow int    `json:"context_window,omitempty"`
	Vision        bool   `json:"vision"`
}

// RuntimeStatus is the kernel-neutral process state.
type RuntimeStatus struct {
	State   string // running | starting | stopped | ...
	Running bool
	Found   bool
}

// EnvItem is one environment-check row (kernel-neutral shape).
type EnvItem struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	NameEN        string `json:"name_en,omitempty"`
	Status        string `json:"status"` // ok | warn | missing | error
	Detail        string `json:"detail"`
	DetailEN      string `json:"detail_en,omitempty"`
	Path          string `json:"path,omitempty"`
	Version       string `json:"version,omitempty"`
	Fixable       bool   `json:"fixable"`
	FixLabel      string `json:"fix_label,omitempty"`
	FixLabelEN    string `json:"fix_label_en,omitempty"`
	Hint          string `json:"hint,omitempty"`
	HintEN        string `json:"hint_en,omitempty"`
	Action        string `json:"action,omitempty"`
	ActionLabel   string `json:"action_label,omitempty"`
	ActionLabelEN string `json:"action_label_en,omitempty"`
	ActionTarget  string `json:"action_target,omitempty"`
}
