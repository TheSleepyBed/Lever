// Package adapter is the Tool Integration layer (ADR-0007): one
// uniform interface in front of every executable tool — file,
// controlled command, shell, search, fetch, browser, MCP, Skill
// load-check and the contained process runner behind code nodes.
//
// Workflow node handlers depend only on this package: they build a
// Request and consume a standardized Result, never a tool's internal
// types (browser.Snapshot, search.Response, mcp.CallResult, ...).
// Parameter validation, tool-level permission checks (enabled /
// approved / hash-locked / confined roots / fail-closed when
// unconfigured), timeout interpretation, result standardization and
// error classification all live here, in the adapter layer. The
// tools themselves (internal/tools/{browser,fetch,search,skill,mcp,
// tools}) are unchanged.
//
// Ownership that does NOT move here: node-level policy decisions and
// approval cards stay with Policy & Approval (compose.nodeExecutor
// outer gate, inner subgraph scan); model calls stay with the Model
// Gateway (a Skill's instruction pack is resolved here, then run as
// a sub-agent task by the handler). Registry.Gate is the injection
// point if Policy ever needs a second, tool-level check — it is not
// wired today, so approval semantics are exactly as before.
package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"lever/internal/infrastructure/errcode"
	"lever/internal/kernel"
	"lever/internal/observability/obs"
)

// Kind identifies one tool family behind the uniform interface.
type Kind string

const (
	KindFile    Kind = "file"    // file_* presets (Operation = preset)
	KindCommand Kind = "command" // controlled run_command
	KindShell   Kind = "shell"   // configured shell script
	KindSearch  Kind = "search"
	KindFetch   Kind = "fetch"
	KindBrowser Kind = "browser" // Operation = open_page|snapshot|act
	KindMCP     Kind = "mcp"     // Operation = server name
	KindSkill   Kind = "skill"   // Operation = skill id (load-check only)
	KindProcess Kind = "process" // contained subprocess (code nodes)
)

// Request is the single input shape for every tool. Inputs/Config
// are the node's resolved inputs/config maps, passed through
// unmodified: adapters read the same keys the handlers used to read,
// so node recipes and approval hashes are unaffected.
type Request struct {
	Kind      Kind
	Operation string // preset / server name / skill id, per Kind
	Inputs    map[string]any
	Config    map[string]any
	Goal      string // node goal fallback (search query, skill objective)
	Approved  bool   // this attempt is the human-approved re-run
	// Timeout is the resource bound for this call. Self-bounded
	// tools (command/shell/process) pass it to their executor,
	// which owns tree-kill semantics; for the other kinds the
	// Registry applies it as a cooperative ctx deadline. Zero =
	// the tool's own default, exactly as before.
	Timeout time.Duration
	// RejectCode overrides the failure code for a rejected file
	// operation (tool node: tool_rejected, file node:
	// file_rejected — the historical vocabulary is preserved).
	RejectCode string
	// Process carries the typed subprocess spec for KindProcess;
	// nil for every other kind.
	Process *ProcessSpec
}

// ProcessSpec is the contained-subprocess request behind code
// nodes (formerly a direct tools.RunLimitedOpts call in the
// handler).
type ProcessSpec struct {
	Name      string
	Args      []string
	Dir       string
	Env       []string // nil inherits, non-nil replaces
	MaxOutput int
}

// Result is the standardized output of every tool call: the node
// envelope shape (status/summary/artifacts/data/next_hint) plus a
// stable error code/message and retryable flag. A failed Result
// with an empty ErrorCode is possible and historical (command /
// shell / MCP non-zero outcome): the executor stamps node_failed,
// as it did before this layer existed.
type Result struct {
	Version      int
	Status       string // ok | failed | needs_approval (canonical)
	Summary      string
	Artifacts    []string
	Data         map[string]any
	NextHint     string
	ErrorCode    string
	ErrorMessage string
	Retryable    bool
	// NeedsApproval mirrors the structured error flag so the
	// model/workflow side stops and waits instead of parsing
	// the message text.
	NeedsApproval bool
	// Err is the tool's original error, when one exists. It is not
	// serialized; it exists for callers that must preserve error
	// identity (chat search surfaces it, the code node branches on
	// context.DeadlineExceeded).
	Err error
}

// OK reports whether the call succeeded.
func (r Result) OK() bool { return r.Status == kernel.EnvelopeOK }

// Tool is one tool family behind the uniform interface. Invoke
// never returns a Go error: every outcome, including validation
// and permission refusals, is a standardized Result.
type Tool interface {
	Kind() Kind
	Invoke(ctx context.Context, req Request) Result
}

// selfBounded is implemented by tools whose executor owns the
// timeout (process-tree kill): the Registry must not race a ctx
// deadline against it, or the error shape at expiry would change.
type selfBounded interface{ SelfBounded() bool }

// Gate is an optional tool-level permission check run by the
// Registry before dispatch. Returning a non-nil Result refuses the
// call with that result. Nil gate = allow (node-level policy has
// already run upstream; see package doc).
type Gate func(ctx context.Context, req Request) *Result

// Registry dispatches Requests to registered tools and applies the
// uniform cross-cutting rules: unknown-kind refusal, gate check,
// timeout interpretation, panic recovery and result normalization.
type Registry struct {
	tools map[Kind]Tool
	Gate  Gate
	// Observer, when set, receives one obs.Record per Invoke
	// (ADR-0010): kind/operation, status, error code, duration,
	// correlated by ctx's trace (workflow/node/task ids from the
	// caller chain). Nil = no recording, as before. It must not
	// block (obs.Recorder.Add). Inputs/outputs are never recorded.
	Observer func(obs.Record)
}

// NewRegistry builds a Registry from tools; later registrations of
// the same Kind replace earlier ones.
func NewRegistry(tools ...Tool) *Registry {
	r := &Registry{tools: map[Kind]Tool{}}
	for _, t := range tools {
		if t != nil {
			r.tools[t.Kind()] = t
		}
	}
	return r
}

// Kinds lists the registered tool kinds (for contract tests and
// diagnostics).
func (r *Registry) Kinds() []Kind {
	out := make([]Kind, 0, len(r.tools))
	for k := range r.tools {
		out = append(out, k)
	}
	return out
}

// Invoke runs one tool call under the uniform rules.
func (r *Registry) Invoke(ctx context.Context, req Request) (res Result) {
	start := time.Now()
	defer func() { r.observe(ctx, req, res, time.Since(start)) }()
	if r == nil {
		return failed(errcode.ToolUnavailable, "Tool layer is not ready", "")
	}
	tool, ok := r.tools[req.Kind]
	if !ok {
		return failed(errcode.UnknownTool, "Unknown tool kind: "+string(req.Kind), "")
	}
	if req.Timeout < 0 {
		req.Timeout = 0 // executor default, as a negative node timeout behaved before
	}
	if r.Gate != nil {
		if denied := r.Gate(ctx, req); denied != nil {
			return normalize(*denied)
		}
	}
	if req.Timeout > 0 {
		if sb, ok := tool.(selfBounded); !ok || !sb.SelfBounded() {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, req.Timeout)
			defer cancel()
		}
	}
	defer func() {
		if rec := recover(); rec != nil {
			res = failed(errcode.ToolPanic,
				fmt.Sprintf("Tool %s/%s internal error: %v", req.Kind, req.Operation, rec), "")
		}
	}()
	return normalize(tool.Invoke(ctx, req))
}

// observe emits the tool-call record. Deferred in Invoke so every
// outcome is recorded exactly once — unknown kind, gate refusal and
// panic included (the panic recover defer runs before this one:
// LIFO, so res already carries tool_panic).
func (r *Registry) observe(ctx context.Context, req Request, res Result, dur time.Duration) {
	if r == nil || r.Observer == nil {
		return
	}
	tr, _ := obs.TraceFrom(ctx)
	name := string(req.Kind)
	if req.Operation != "" {
		name += "/" + req.Operation
	}
	r.Observer(obs.Record{
		Kind: obs.KindTool, Name: name, Status: res.Status,
		ErrorCode: res.ErrorCode, DurationMs: dur.Milliseconds(),
		Trace: tr,
	})
}

// normalize canonicalizes a Result the way the old
// kernel.Envelope -> workflow.Envelope conversion did: canonical
// status, summary falling back to status, non-nil artifacts/data.
func normalize(r Result) Result {
	r.Status = kernel.NormalizeEnvelopeStatus(r.Status)
	if r.Summary == "" {
		r.Summary = r.Status
	}
	if r.Artifacts == nil {
		r.Artifacts = []string{}
	}
	if r.Data == nil {
		r.Data = map[string]any{}
	}
	// Error normalization boundary: whatever a tool put in its
	// summary/error/hint/data (upstream bodies, page text, URLs
	// with query tokens), the user/model-visible fields leave
	// this layer secret-redacted. Structured flags
	// (Retryable/NeedsApproval/ErrorCode) are untouched.
	r.Summary = kernel.RedactSecrets(r.Summary)
	r.ErrorMessage = kernel.RedactSecrets(r.ErrorMessage)
	r.NextHint = kernel.RedactSecrets(r.NextHint)
	for i := range r.Artifacts {
		r.Artifacts[i] = kernel.RedactSecrets(r.Artifacts[i])
	}
	r.Data = kernel.RedactData(r.Data)
	if r.Status == kernel.EnvelopeNeedsApproval {
		r.NeedsApproval = true
	}
	return r
}

// failed builds a standardized failure Result (the adapter-layer
// equivalent of the handlers' old failedWF).
func failed(code, msg, hint string) Result {
	return Result{Status: kernel.EnvelopeFailed, Summary: msg,
		Artifacts: []string{}, Data: map[string]any{},
		NextHint: hint, ErrorCode: code, ErrorMessage: msg}
}

// fromStateEnvelope standardizes a tool-produced state envelope
// without changing its contents: version, status, summary,
// artifacts, data, next hint and error code/message all carry
// over verbatim.
func fromStateEnvelope(e *kernel.Envelope) Result {
	if e == nil {
		return failed(errcode.EmptyEnvelope, "empty envelope", "")
	}
	e.Normalize()
	r := Result{Version: e.Version, Status: e.Status, Summary: e.Summary,
		Artifacts: e.Artifacts, Data: e.Data, NextHint: e.NextHint}
	if e.Error != nil {
		r.ErrorCode = e.Error.Code
		r.ErrorMessage = e.Error.Message
		r.Retryable = e.Error.Retryable
		r.NeedsApproval = e.Error.NeedsApproval
	}
	return r
}

// ---- input helpers (same reading rules the handlers used) ----

func strIn(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func boolIn(m map[string]any, key string) bool {
	v, _ := m[key].(bool)
	return v
}

func intIn(m map[string]any, key string) int {
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	case json.Number:
		n, _ := v.Int64()
		return int(n)
	}
	return 0
}

// truncateRunes caps s at max runes, dropping invalid UTF-8 first
// (the handlers' truncateStr, moved with the tool logic).
func truncateRunes(s string, max int) string {
	if max < 0 {
		max = 0
	}
	s = strings.ToValidUTF8(s, "")
	if r := []rune(s); len(r) > max {
		return string(r[:max])
	}
	return s
}
