package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"lever/internal/agent/runtime"
	"lever/internal/infrastructure/errcode"
	"lever/internal/infrastructure/storage"
	"lever/internal/kernel"
	"lever/internal/observability/obs"
	"lever/internal/task/task"
	"lever/prompt"
)

// ACPExecutor runs dispatched tasks as disposable dsh ACP
// sub-agent sessions (P0-09): role preset system prompt +
// objective + context in, structured envelope out. The session is
// discarded after the task, so context never leaks between tasks.
//
// Approval: if the preset's permission ceiling exceeds the
// auto-approve level and the task is not yet approved, execution
// suspends for human approval before any model call.
type ACPExecutor struct {
	Client       runtime.Runtime
	WorkspaceDir string
	AutoMaxLevel int

	// DirectChat is the provider-direct fallback used when dsh
	// is unavailable (not installed / not found): the main chat
	// must not be blocked by a missing dsh. It receives the
	// system prompt + user prompt and returns model text. Tool
	// use is unavailable in this mode and the envelope says so.
	DirectChat func(ctx context.Context, system, user string) (string, error)
	// DirectChatStream is DirectChat with a live stream sink
	// (kind message|thought|tool). Preferred when set.
	DirectChatStream func(ctx context.Context, system, user string, sink func(kind, text string)) (string, error)
	// DirectChatResponse is the layered direct fallback
	// (Phase 4): content/reasoning/tool calls/metadata stay
	// separate. Preferred over DirectChatStream when set;
	// the stream sink still receives kind-tagged deltas.
	DirectChatResponse func(ctx context.Context, system, user string, sink func(kind, text string)) (kernel.ModelResponse, error)
	// StreamSink receives coalesced sub-agent stream output for
	// the task centre (kind message|thought|tool). Wired by the
	// daemon to durable task events; nil disables recording.
	StreamSink func(taskID, kind, text string)
	// DSHAvailable reports whether a dsh executable is
	// currently discoverable; checked per task so installing /
	// fixing the path switches back automatically.
	DSHAvailable func() bool
	// OnExternalModelUse records dsh/ACP model occupancy with
	// the Model Gateway (NoteExternal): the gateway cannot
	// intercept dsh's own HTTP calls, so the executor reports
	// holder+duration after a dsh run. Nil disables.
	OnExternalModelUse func(holder string, dur time.Duration)
	// TaskIdentity, when set, is called with the task id just
	// before the sub-agent session runs and returns a cleanup
	// func invoked when the task finishes. The daemon uses it
	// to inject the per-task owner identity (LEVER_TASK_ID env
	// + identity file) so consecutive sub-agents never share a
	// browser session/page/cookie owner. Nil disables.
	TaskIdentity func(taskID string) func()
	// Observe, when set, receives one obs.Record per agent
	// session attempt (ADR-0010): session id, usage tokens,
	// duration, error code, correlated by ctx's task trace.
	// The provider-direct fallback emits no agent record — the
	// gateway's model record covers it. Nil disables.
	Observe func(obs.Record)

	// runTask overrides Client.RunTask (tests inject a fake so
	// retry classification is exercised without a model endpoint
	// or a real dsh). Nil uses the ACP client.
	runTask func(ctx context.Context, cwd, prompt string) (*runtime.Result, error)
	// retryDelay is the pause before the one transient retry;
	// zero means the default (~2s). Tests shrink it.
	retryDelay time.Duration

	mu        sync.Mutex
	lastUsage string
}

// defaultRetryDelay pauses between a transient failure and its
// single retry: long enough for a restarting dsh / a Cloudflare
// tunnel blip (524/530) to clear, short against task timeouts.
const defaultRetryDelay = 2 * time.Second

func (e *ACPExecutor) LastUsageJSON() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lastUsage
}

// attachSubAgentData records what the sub-agent produced on
// the envelope, layered (Phase 4): the readable body/summary
// are the content, reasoning is its own field, tool activity
// is names only, and the raw model text is a capped,
// redacted diagnostic record — never the content. (The
// pre-Phase-4 version wrote the raw JSON envelope into
// data.content/output, which is how internal JSON reached
// the chat window.) Existing Data keys from the model
// envelope win, except content/output which are always
// rewritten to readable text.
func attachSubAgentData(env task.Envelope, resp kernel.ModelResponse) task.Envelope {
	if env.Data == nil {
		env.Data = map[string]any{}
	}
	readable := env.Body
	if readable == "" {
		readable = env.Summary
	}
	env.Data["content"] = truncate(kernel.RedactSecrets(readable), 60000)
	env.Data["output"] = truncate(kernel.RedactSecrets(readable), 60000)
	set := func(k, v string) {
		if v == "" {
			return
		}
		if _, ok := env.Data[k]; !ok {
			env.Data[k] = truncate(kernel.RedactSecrets(v), 60000)
		}
	}
	set("raw", resp.Raw)
	if resp.Raw == "" {
		set("raw", resp.Content)
	}
	set("reasoning", resp.Reasoning)
	if len(resp.ToolCalls) > 0 {
		names := make([]string, 0, len(resp.ToolCalls))
		for _, tc := range resp.ToolCalls {
			if tc.Name != "" {
				names = append(names, tc.Name)
			}
		}
		if len(names) > 0 {
			if _, ok := env.Data["tool_calls"]; !ok {
				env.Data["tool_calls"] = names
			}
		}
	}
	if resp.Metadata.Degraded {
		env.Data["degraded"] = true
		set("degrade_note", resp.Metadata.DegradeNote)
	}
	if env.Status == task.EnvelopeFailed {
		if _, ok := env.Data["error_code"]; !ok {
			env.Data["error_code"] = errcode.SubagentFailed
		}
		set("error", env.Summary)
	}
	return env.Normalize()
}

func failedWithCode(code, summary, hint string) task.Envelope {
	env := task.Failed(summary, hint)
	env.Data = map[string]any{"error_code": code, "error": summary}
	return env
}

// streamCoalescer batches token-level deltas into durable-event
// sized chunks (flush at 2KiB, on kind switch, after 500ms, or
// on close) so the task centre can show live output without a
// database row per token.
type streamCoalescer struct {
	mu     sync.Mutex
	sink   func(kind, text string)
	kind   string
	buf    strings.Builder
	last   time.Time
	closed bool
}

func (c *streamCoalescer) add(kind, text string) {
	if c == nil || c.sink == nil || text == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	if c.kind != "" && c.kind != kind {
		c.flushLocked()
	}
	c.kind = kind
	c.buf.WriteString(text)
	if c.buf.Len() >= 2048 || time.Since(c.last) > 500*time.Millisecond {
		c.flushLocked()
	}
}

func (c *streamCoalescer) flushLocked() {
	if c.buf.Len() == 0 {
		return
	}
	// Redact at the durable-event boundary: streamed text
	// lands in task events the task centre renders.
	c.sink(c.kind, kernel.RedactSecrets(c.buf.String()))
	c.buf.Reset()
	c.last = time.Now()
}

func (c *streamCoalescer) close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.flushLocked()
	c.closed = true
}

func (e *ACPExecutor) coalescerFor(taskID string) *streamCoalescer {
	if e.StreamSink == nil {
		return nil
	}
	return &streamCoalescer{
		sink: func(kind, text string) { e.StreamSink(taskID, kind, text) },
		last: time.Now(),
	}
}

func (e *ACPExecutor) Execute(ctx context.Context, t *storage.Task, preset task.RolePreset) (task.Envelope, error) {
	if preset.PermissionLevel > e.AutoMaxLevel && !t.Approved {
		return task.Envelope{}, &task.NeedsApprovalError{Request: task.ApprovalRequest{
			Level:   preset.PermissionLevel,
			Subject: fmt.Sprintf("%s 子任务需要 L%d 权限：%s", preset.Name, preset.PermissionLevel, truncate(t.Objective, 120)),
			Detail:  t.Objective,
		}}
	}
	if e.runTask == nil && (e.Client == nil || (e.DSHAvailable != nil && !e.DSHAvailable())) {
		return e.executeDirect(ctx, t, preset)
	}
	if e.OnExternalModelUse != nil {
		start := time.Now()
		defer func() { e.OnExternalModelUse(t.ID, time.Since(start)) }()
	}
	// Per-task owner identity for the whole dispatch (including
	// the one read-only retry: same task, same owner). Cleared
	// on return so the next task — and the main agent between
	// tasks — never inherit this task's browser owner.
	if e.TaskIdentity != nil {
		done := e.TaskIdentity(t.ID)
		if done != nil {
			defer done()
		}
	}
	prompt := buildSubAgentPrompt(t, preset, e.WorkspaceDir)
	stream := e.coalescerFor(t.ID)
	defer stream.close()
	run := e.runTask
	if run == nil {
		if stream != nil {
			run = func(ctx context.Context, cwd, prompt string) (*runtime.Result, error) {
				return e.Client.Dispatch(ctx, runtime.Request{Cwd: cwd, Prompt: prompt,
					Observe: func(ev runtime.Event) { stream.add(ev.Kind, ev.Text) }})
			}
		} else {
			run = func(ctx context.Context, cwd, prompt string) (*runtime.Result, error) {
				return e.Client.Dispatch(ctx, runtime.Request{Cwd: cwd, Prompt: prompt})
			}
		}
	}
	// One retry on a transient failure, in a fresh session
	// (RunTask always creates one) — but ONLY for read-only
	// roles. For write-capable roles (writer/coder/operator) a
	// transient error or empty reply cannot prove the first
	// attempt did not already write files / run commands before
	// the tunnel dropped; auto-retrying would repeat those side
	// effects in a fresh context. Those fail visibly for a human
	// to check and re-dispatch. Non-transient errors (bad cwd,
	// unknown model option, approval — handled above) fail
	// immediately, ctx cancellation never retries, and
	// dsh_not_found still degrades to provider-direct (no tools,
	// provably nothing executed).
	for attempt := 0; ; attempt++ {
		attemptStart := time.Now()
		res, err := run(ctx, e.WorkspaceDir, prompt)
		e.observeSession(ctx, t, res, err, time.Since(attemptStart))
		if err == nil && res != nil {
			if raw, merr := json.Marshal(res.Usage); merr == nil {
				e.mu.Lock()
				e.lastUsage = string(raw)
				e.mu.Unlock()
			}
			if strings.TrimSpace(res.Text) != "" {
				return attachSubAgentData(ParseSubAgentResponse(res.Response()), res.Response()), nil
			}
		}
		if ctx.Err() != nil {
			return task.Envelope{}, ctx.Err()
		}
		if err != nil {
			// dsh vanished between check and launch: degrade to
			// provider-direct instead of failing the chat.
			var ae *runtime.Error
			if errors.As(err, &ae) && ae.NotFound() {
				return e.executeDirect(ctx, t, preset)
			}
		}
		empty := err == nil // ran, but produced no text at all
		if attempt == 0 && readOnlyRole(preset) && (empty || isTransientACPError(err)) {
			stream.add("tool", "（瞬时失败，换新会话重试一次）\n")
			stream.close()
			stream = e.coalescerFor(t.ID)
			defer stream.close()
			if !e.waitRetry(ctx) {
				return task.Envelope{}, ctx.Err()
			}
			continue
		}
		if empty {
			reasoning := ""
			if res != nil {
				reasoning = res.Reasoning
			}
			note := "empty reply, not auto-retried (write-role side effects are uncertain)"
			if readOnlyRole(preset) {
				note = "empty reply, already retried once"
			}
			env := failedWithCode(errcode.SubagentNoOutput,
				"The sub-agent started but produced no output ("+note+")",
				"Check side effects manually, then re-dispatch a smaller task; check whether the model spent its budget on thinking")
			return attachSubAgentData(env, kernel.ModelResponse{Reasoning: reasoning}), nil
		}
		// Structured ACP errors become failed envelopes with an
		// actionable hint, not crashes.
		hint := ""
		var ae *runtime.Error
		if errors.As(err, &ae) {
			switch ae.Code {
			case errcode.RuntimeNotFound:
				hint = "Install @deepseek-ai/dsh@0.3.0-rc.5 or set dsh.path in the config"
			case errcode.RuntimeExit:
				hint = "Check the dsh stderr in the diagnostics log"
			case errcode.InvalidCwd:
				hint = "Check that workspace_dir in config.toml exists and is writable (a relative path is resolved against the launch directory)"
			}
		}
		code := errcode.SubagentError
		if ae != nil && ae.Code != "" {
			code = ae.Code
		}
		env := failedWithCode(code, "Sub-agent execution failed: "+truncate(err.Error(), 4000), hint)
		return env, nil
	}
}

// readOnlyRole reports whether the preset cannot mutate anything
// (no file_write / shell), making a fresh-session retry safe.
func readOnlyRole(p task.RolePreset) bool {
	for _, t := range p.Tools {
		if t == "file_write" || t == "shell" || t == "run_command" {
			return false
		}
	}
	return true
}

// waitRetry sleeps the retry delay, returning false if ctx ended
// first (cancellation during the pause must not start the retry).
func (e *ACPExecutor) waitRetry(ctx context.Context) bool {
	delay := e.retryDelay
	if delay <= 0 {
		delay = defaultRetryDelay
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(delay):
		return true
	}
}

// isTransientACPError reports whether err is worth one retry in a
// fresh session: the dsh process died (a restart may succeed), or
// the model endpoint / tunnel answered a transient status
// (429/5xx, Cloudflare 524/530) or the connection itself failed
// (timeout / connection reset / refused), surfaced as rpc_error
// text from inside dsh. Configuration errors
// (model_not_configured, model_option_unknown, invalid_cwd,
// bad_response) and cancellation are not transient: retrying
// them only burns the lease.
func isTransientACPError(err error) bool {
	var ae *runtime.Error
	return errors.As(err, &ae) && ae.Transient
}

// executeDirect runs the task through the model provider
// directly (no dsh): same role prompt + envelope contract, but
// no tools/sub-agents. The result is labelled so the user knows
// why tool actions did not happen. Without a configured model
// it fails with an actionable hint, never a bare dsh error.
func (e *ACPExecutor) executeDirect(ctx context.Context, t *storage.Task, preset task.RolePreset) (task.Envelope, error) {
	stream := e.coalescerFor(t.ID)
	defer stream.close()
	if e.DirectChat == nil && e.DirectChatStream == nil && e.DirectChatResponse == nil {
		return failedWithCode(errcode.SubagentNotStarted,
			"Sub-agent did not start: dsh not found and direct model access is not configured",
			"Fill in the model API on the settings page (base_url/model_name), or set the dsh path / download dsh on the environment page"), nil
	}
	system := preset.SystemPrompt + "\n\n" + prompt.Get("subagent-direct.md")
	user := subAgentUserText(t, e.WorkspaceDir)
	var resp kernel.ModelResponse
	var err error
	var sink func(kind, text string)
	if stream != nil {
		sink = stream.add
	}
	switch {
	case e.DirectChatResponse != nil:
		resp, err = e.DirectChatResponse(ctx, system, user, sink)
	case e.DirectChatStream != nil:
		var raw string
		raw, err = e.DirectChatStream(ctx, system, user, sink)
		resp = kernel.ModelResponse{Content: raw, Raw: raw}
	default:
		var raw string
		raw, err = e.DirectChat(ctx, system, user)
		resp = kernel.ModelResponse{Content: raw, Raw: raw}
	}
	if err != nil {
		if ctx.Err() != nil {
			return task.Envelope{}, ctx.Err()
		}
		return failedWithCode(errcode.ProviderError,
			"Direct model call failed: "+truncate(err.Error(), 4000),
			"Check the model API on the settings page and whether the local model/tunnel is up"), nil
	}
	env := attachSubAgentData(ParseSubAgentResponse(resp), resp)
	if env.Status == task.EnvelopeOK || env.Status == task.EnvelopePartial {
		env.NextHint = strings.TrimSpace("Degraded direct mode (dsh not ready, no tools); once dsh is installed/configured it switches back to sub-agents automatically. " + env.NextHint)
	}
	return env, nil
}

func buildSubAgentPrompt(t *storage.Task, preset task.RolePreset, workspace string) string {
	return prompt.Render("subagent-task.md", map[string]string{
		"role_prompt":   preset.SystemPrompt,
		"tools":         strings.Join(preset.Tools, ", "),
		"workspace":     workspace,
		"objective":     t.Objective,
		"context_block": contextBlock(t),
	})
}

func contextBlock(t *storage.Task) string {
	if strings.TrimSpace(t.Context) == "" {
		return ""
	}
	return "\nContext:\n" + t.Context + "\n"
}

// subAgentUserText is the direct-mode user turn: objective +
// context + envelope contract (the role/direct prompts ride in
// the system turn there).
func subAgentUserText(t *storage.Task, workspace string) string {
	user := "Workspace absolute path: " + workspace + "\nAlways use absolute paths for files; do not guess the root of a relative path.\n\nTask objective:\n" + t.Objective + contextBlock(t)
	user += "\n" + resultProtocolPrompt
	return user
}

// resultProtocolPrompt is the sub-agent result contract
// (Phase 4), shared by the ACP template (prompt/
// subagent-task.md carries the same text) and the direct
// fallback. English instructions; the report itself follows
// the objective's language.
const resultProtocolPrompt = "Finally, output only one JSON object as the final reply and no other text: " +
	`{"status":"ok|partial|failed|needs_approval","summary":"one-sentence summary","body":"natural-language report","findings":[],"changed_files":[],"tests":[],"unresolved":[],"errors":[],"artifacts":[],"next_hint":""}` + "\n" +
	"- status: ok only when the objective is fully done; partial when part landed and part did not; failed when it did not land; needs_approval when blocked on the user. Never round partial up to ok.\n" +
	"- summary/body: concise natural language in the objective's language, conclusion first. Do not paste internal JSON, tool records, or your reasoning into them, and never include secrets, tokens, or passwords.\n" +
	"- findings: evidence-backed observations with file paths, numbers, or sources. changed_files: exact paths you touched. artifacts: deliverable paths.\n" +
	"- tests: only tests you actually ran, as \"command — outcome\". If you did not run a test, say so in unresolved; never claim a test passed that you did not run.\n" +
	"- unresolved: what is left open or unverified. errors: what went wrong, plainly."

// ParseSubAgentEnvelope extracts the structured result from
// sub-agent output text. Kept for compatibility; new callers
// pass the layered ModelResponse to ParseSubAgentResponse.
func ParseSubAgentEnvelope(text string) task.Envelope {
	return ParseSubAgentResponse(kernel.ModelResponse{Content: text, Raw: text})
}

// ParseSubAgentResponse turns one layered model response
// into the task envelope. Degradation is explicit, never
// silent: a valid envelope parses into structured fields
// (surrounding prose becomes the body); plain text becomes
// the body with a degraded marker for the main-agent
// review; an invented status fails closed; empty content
// with only tool calls is a failure with the tool record
// kept; malformed JSON with a readable summary/body
// recovers those fields and marks the result degraded.
func ParseSubAgentResponse(resp kernel.ModelResponse) task.Envelope {
	resp = *resp.Normalize()
	text := strings.TrimSpace(resp.Content)
	if text == "" {
		env := failedWithCode(errcode.SubagentNoOutput, "Sub-agent produced no output", "Shrink the task and retry")
		if len(resp.ToolCalls) > 0 {
			env.Summary = "The sub-agent only made tool calls and gave no conclusion"
			env.Unresolved = []string{"No conclusion in the body, only a tool-call record"}
		}
		return env
	}
	if r, _, found := kernel.ParseStructuredResult(text); found {
		env := task.Envelope{
			Status: r.Status, Summary: r.Summary, Body: r.Body,
			Findings: r.Findings, ChangedFiles: r.ChangedFiles,
			Tests: r.Tests, Unresolved: r.Unresolved, Errors: r.Errors,
			Artifacts: r.Artifacts, NextHint: r.NextHint,
		}
		if env.Status == task.EnvelopeFailed && len(r.Errors) > 0 &&
			strings.Contains(r.Errors[0], "unrecognised result status") {
			env.Data = map[string]any{"error_code": errcode.SubagentBadEnvelope}
			env.NextHint = "Re-dispatch and require the strict envelope format"
		}
		return env.Normalize()
	}
	// No envelope object. If the text looks like a broken
	// envelope, recover readable fields and mark degraded;
	// otherwise it is a plain-text report: body as-is,
	// summary from its first line, degraded marker so the
	// review does not mistake it for a structured result.
	if strings.HasPrefix(text, "{") || strings.HasPrefix(text, "```") {
		if readable, ok := kernel.ExtractReadableText(text); ok {
			env := task.OK(truncate(readable, 500))
			env.Body = truncate(readable, 20000)
			env.Data = map[string]any{"degraded": true,
				"degrade_note": "Sub-agent result envelope was damaged; readable body text was extracted"}
			env.NextHint = "The sub-agent did not return an intact structured envelope; the body is recovered text"
			env.Unresolved = []string{"structured result fields missing (recovered from a damaged envelope)"}
			return env.Normalize()
		}
		env := failedWithCode(errcode.SubagentBadEnvelope,
			"The sub-agent returned an unparseable result envelope", "Re-dispatch and require the strict envelope format")
		env.Errors = []string{"Result envelope unparseable and no readable body; see the raw record in the task centre"}
		return env
	}
	env := task.OK(truncate(text, 500))
	env.Body = truncate(text, 20000)
	env.Data = map[string]any{"degraded": true,
		"degrade_note": "Sub-agent returned no structured envelope; the body is the raw text"}
	env.NextHint = "The sub-agent returned no structured envelope; summary/body are raw-text excerpts"
	env.Unresolved = []string{"structured result fields missing (plain-text reply)"}
	return env.Normalize()
}

func truncate(s string, max int) string {
	if r := []rune(s); len(r) > max {
		return string(r[:max])
	}
	return s
}

// observeSession records one Dispatch attempt. SessionID/usage
// come from the kernel result (existing ids/counts); a failed
// attempt may have no session id, the task trace still correlates.
func (e *ACPExecutor) observeSession(ctx context.Context, t *storage.Task, res *runtime.Result, err error, dur time.Duration) {
	if e.Observe == nil {
		return
	}
	tr, _ := obs.TraceFrom(ctx)
	tr = tr.Merge(obs.Trace{TaskID: t.ID, ParentTaskID: t.ParentID, WorkflowID: t.WorkflowID})
	rec := obs.Record{
		Kind: obs.KindAgent, Name: "session", Status: "ok",
		DurationMs: dur.Milliseconds(), Trace: tr,
	}
	if res != nil {
		rec.Trace.SessionID = res.SessionID
		rec.PromptTokens = res.Usage.InputTokens
		rec.CompletionTokens = res.Usage.OutputTokens
		if strings.TrimSpace(res.Text) == "" && err == nil {
			rec.Status = "failed"
			rec.ErrorCode = errcode.SubagentNoOutput
		}
	}
	if err != nil {
		rec.Status = "failed"
		rec.ErrorCode = errcode.SubagentError
		var ae *runtime.Error
		if errors.As(err, &ae) && ae.Code != "" {
			rec.ErrorCode = ae.Code
		}
	}
	e.Observe(rec)
}
