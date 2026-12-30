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

// attachSubAgentData records what the sub-agent actually produced
// on the envelope Data so task detail can show reasoning/content/
// output and the failure cause, instead of only a truncated
// summary. Existing Data keys from the model envelope win.
func attachSubAgentData(env task.Envelope, text, reasoning string) task.Envelope {
	if env.Data == nil {
		env.Data = map[string]any{}
	}
	set := func(k, v string) {
		if v == "" {
			return
		}
		if _, ok := env.Data[k]; !ok {
			env.Data[k] = truncate(v, 60000)
		}
	}
	set("content", text)
	set("output", text)
	set("raw", text)
	set("reasoning", reasoning)
	if env.Status == task.EnvelopeFailed {
		if _, ok := env.Data["error_code"]; !ok {
			env.Data["error_code"] = errcode.SubagentFailed
		}
		set("error", env.Summary)
	}
	return env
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
	c.sink(c.kind, c.buf.String())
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
				return attachSubAgentData(ParseSubAgentEnvelope(res.Text), res.Text, res.Reasoning), nil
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
			note := "空回复，未自动重试（写角色副作用不确定）"
			if readOnlyRole(preset) {
				note = "空回复，已重试一次"
			}
			env := failedWithCode(errcode.SubagentNoOutput,
				"子 Agent 已启动但无输出（"+note+"）",
				"人工核对副作用后可缩小任务重新派发；检查模型是否把预算耗在思考上")
			return attachSubAgentData(env, "", reasoning), nil
		}
		// Structured ACP errors become failed envelopes with an
		// actionable hint, not crashes.
		hint := ""
		var ae *runtime.Error
		if errors.As(err, &ae) {
			switch ae.Code {
			case errcode.RuntimeNotFound:
				hint = "安装 @deepseek-ai/dsh@0.3.0-rc.5 或在配置中设置 dsh.path"
			case errcode.RuntimeExit:
				hint = "查看诊断日志中的 dsh stderr"
			case errcode.InvalidCwd:
				hint = "检查 config.toml 的 workspace_dir 是否存在且可写（相对路径会按启动目录解析为绝对路径）"
			}
		}
		code := errcode.SubagentError
		if ae != nil && ae.Code != "" {
			code = ae.Code
		}
		env := failedWithCode(code, "子 Agent 执行失败："+truncate(err.Error(), 4000), hint)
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
	if e.DirectChat == nil && e.DirectChatStream == nil {
		return failedWithCode(errcode.SubagentNotStarted,
			"子 Agent 未启动：dsh 未找到且模型直连未配置",
			"在设置页填模型 API（base_url/model_name），或在环境检测页填 dsh 路径/下载 dsh"), nil
	}
	system := preset.SystemPrompt + "\n\n" + prompt.Get("subagent-direct.md")
	user := subAgentUserText(t, e.WorkspaceDir)
	var raw string
	var err error
	if e.DirectChatStream != nil {
		var sink func(kind, text string)
		if stream != nil {
			sink = stream.add
		}
		raw, err = e.DirectChatStream(ctx, system, user, sink)
	} else {
		raw, err = e.DirectChat(ctx, system, user)
	}
	if err != nil {
		if ctx.Err() != nil {
			return task.Envelope{}, ctx.Err()
		}
		return failedWithCode(errcode.ProviderError,
			"模型直连调用失败："+truncate(err.Error(), 4000),
			"检查设置页模型 API 与本地模型/隧道是否开启"), nil
	}
	env := attachSubAgentData(ParseSubAgentEnvelope(raw), raw, "")
	if env.Status == task.EnvelopeOK {
		env.NextHint = strings.TrimSpace("降级直连模式（dsh 未就绪，无工具）；装好/填好 dsh 路径后自动切回子 agent。" + env.NextHint)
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
	user += "\nWhen done, output only one JSON object as the final reply and no other text: " +
		`{"status":"ok|failed|needs_approval","summary":"one-sentence summary","artifacts":[],"next_hint":""}`
	return user
}

// ParseSubAgentEnvelope extracts the envelope JSON from sub-agent
// output (tolerant: fenced or embedded JSON). Unparseable output
// becomes a failed envelope carrying a truncated excerpt — never
// a fabricated success.
func ParseSubAgentEnvelope(text string) task.Envelope {
	trimmed := strings.TrimSpace(text)
	if start := strings.Index(trimmed, "{"); start >= 0 {
		if end := strings.LastIndex(trimmed, "}"); end > start {
			var env task.Envelope
			if err := json.Unmarshal([]byte(trimmed[start:end+1]), &env); err == nil {
				if env.Status == task.EnvelopeOK || env.Status == task.EnvelopeFailed ||
					env.Status == task.EnvelopeNeedsApproval {
					return env.Normalize()
				}
				// JSON envelope with an invented status: fail
				// closed, never reinterpret as a plain-text success.
				return failedWithCode(errcode.SubagentBadEnvelope,
					"子 Agent 返回了无法识别的结果状态："+truncate(env.Status, 40),
					"可重新派发并要求严格信封格式")
			}
		}
	}
	if trimmed == "" {
		return failedWithCode(errcode.SubagentNoOutput, "子 Agent 无输出", "可缩小任务后重试")
	}
	// Plain-text answer: treat as summary only if it looks like a
	// completed report (non-trivial length); short fragments fail.
	summary := truncate(trimmed, 500)
	env := task.OK(summary)
	env.Data = map[string]any{"raw": truncate(trimmed, 20000)}
	env.NextHint = "子 Agent 未返回结构化信封，summary 为原文摘录"
	return env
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
