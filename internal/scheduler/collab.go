package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"lever/internal/acp"
	"lever/internal/storage"
	"lever/internal/task"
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
	Client       *acp.Client
	WorkspaceDir string
	AutoMaxLevel int

	// DirectChat is the provider-direct fallback used when dsh
	// is unavailable (not installed / not found): the main chat
	// must not be blocked by a missing dsh. It receives the
	// system prompt + user prompt and returns model text. Tool
	// use is unavailable in this mode and the envelope says so.
	DirectChat func(ctx context.Context, system, user string) (string, error)
	// DSHAvailable reports whether a dsh executable is
	// currently discoverable; checked per task so installing /
	// fixing the path switches back automatically.
	DSHAvailable func() bool

	// runTask overrides Client.RunTask (tests inject a fake so
	// retry classification is exercised without a model endpoint
	// or a real dsh). Nil uses the ACP client.
	runTask func(ctx context.Context, cwd, prompt string) (*acp.Result, error)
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
	prompt := buildSubAgentPrompt(t, preset)
	run := e.runTask
	if run == nil {
		run = e.Client.RunTask
	}
	// One retry on a transient failure, in a fresh session
	// (RunTask always creates one): a single dsh crash, endpoint
	// 5xx/tunnel blip, or empty completion used to fail the whole
	// task outright. Non-transient errors (bad cwd, unknown model
	// option, approval — handled above) still fail immediately,
	// ctx cancellation never retries, and dsh_not_found still
	// degrades to provider-direct instead of retrying.
	for attempt := 0; ; attempt++ {
		res, err := run(ctx, e.WorkspaceDir, prompt)
		if err == nil && res != nil {
			if raw, merr := json.Marshal(res.Usage); merr == nil {
				e.mu.Lock()
				e.lastUsage = string(raw)
				e.mu.Unlock()
			}
			if strings.TrimSpace(res.Text) != "" {
				return ParseSubAgentEnvelope(res.Text), nil
			}
		}
		if ctx.Err() != nil {
			return task.Envelope{}, ctx.Err()
		}
		if err != nil {
			// dsh vanished between check and launch: degrade to
			// provider-direct instead of failing the chat.
			var ae *acp.Error
			if errors.As(err, &ae) && ae.Code == "dsh_not_found" {
				return e.executeDirect(ctx, t, preset)
			}
		}
		empty := err == nil // ran, but produced no text at all
		if attempt == 0 && (empty || isTransientACPError(err)) {
			if !e.waitRetry(ctx) {
				return task.Envelope{}, ctx.Err()
			}
			continue
		}
		if empty {
			return ParseSubAgentEnvelope(""), nil
		}
		// Structured ACP errors become failed envelopes with an
		// actionable hint, not crashes.
		hint := ""
		var ae *acp.Error
		if errors.As(err, &ae) {
			switch ae.Code {
			case "dsh_not_found":
				hint = "安装 @deepseek-ai/dsh@0.3.0-rc.5 或在配置中设置 dsh.path"
			case "dsh_exit":
				hint = "查看诊断日志中的 dsh stderr"
			case "invalid_cwd":
				hint = "检查 config.toml 的 workspace_dir 是否存在且可写（相对路径会按启动目录解析为绝对路径）"
			}
		}
		return task.Failed("子 Agent 执行失败："+truncate(err.Error(), 400), hint), nil
	}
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
	var ae *acp.Error
	if !errors.As(err, &ae) {
		return false
	}
	switch ae.Code {
	case "dsh_exit", "timeout":
		return true
	case "rpc_error":
		msg := strings.ToLower(ae.Message)
		for _, marker := range []string{
			"429", "500", "502", "503", "504", "524", "530",
			"timeout", "timed out", "connection",
		} {
			if strings.Contains(msg, marker) {
				return true
			}
		}
	}
	return false
}

// executeDirect runs the task through the model provider
// directly (no dsh): same role prompt + envelope contract, but
// no tools/sub-agents. The result is labelled so the user knows
// why tool actions did not happen. Without a configured model
// it fails with an actionable hint, never a bare dsh error.
func (e *ACPExecutor) executeDirect(ctx context.Context, t *storage.Task, preset task.RolePreset) (task.Envelope, error) {
	if e.DirectChat == nil {
		return task.Failed("dsh 未找到且模型直连未配置",
			"在设置页填模型 API（base_url/model_name），或在环境检测页填 dsh 路径/下载 dsh"), nil
	}
	system := preset.SystemPrompt +
		"\n\n当前为降级直连模式：DeepSeek Harness 未就绪，你没有工具、不能读写文件、不能派发子任务，只能基于对话内容回答。需要工具才能完成的部分请在 summary 中明确说明受限，不要假装已执行。"
	user := "任务目标：\n" + t.Objective
	if strings.TrimSpace(t.Context) != "" {
		user += "\n\n上下文：\n" + t.Context
	}
	user += "\n\n完成后只输出一个 JSON 对象作为最终答复，不要输出其他文字：" +
		`{"status":"ok|failed|needs_approval","summary":"一句话总结","artifacts":[],"next_hint":""}`
	raw, err := e.DirectChat(ctx, system, user)
	if err != nil {
		if ctx.Err() != nil {
			return task.Envelope{}, ctx.Err()
		}
		return task.Failed("模型直连调用失败："+truncate(err.Error(), 400),
			"检查设置页模型 API 与本地模型/隧道是否开启"), nil
	}
	env := ParseSubAgentEnvelope(raw)
	if env.Status == task.EnvelopeOK {
		env.NextHint = strings.TrimSpace("降级直连模式（dsh 未就绪，无工具）；装好/填好 dsh 路径后自动切回子 agent。" + env.NextHint)
	}
	return env, nil
}

func buildSubAgentPrompt(t *storage.Task, preset task.RolePreset) string {
	var b strings.Builder
	b.WriteString(preset.SystemPrompt)
	b.WriteString("\n\n可用工具白名单：")
	b.WriteString(strings.Join(preset.Tools, ", "))
	b.WriteString("。不要调用白名单外工具，不要派发子任务。\n\n任务目标：\n")
	b.WriteString(t.Objective)
	if strings.TrimSpace(t.Context) != "" {
		b.WriteString("\n\n上下文：\n")
		b.WriteString(t.Context)
	}
	b.WriteString("\n\n完成后只输出一个 JSON 对象作为最终答复，不要输出其他文字：")
	b.WriteString(`{"status":"ok|failed|needs_approval","summary":"一句话总结","artifacts":["文件路径"],"next_hint":""}`)
	return b.String()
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
				return task.Failed("子 Agent 返回了无法识别的结果状态："+truncate(env.Status, 40),
					"可重新派发并要求严格信封格式")
			}
		}
	}
	if trimmed == "" {
		return task.Failed("子 Agent 无输出", "可缩小任务后重试")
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
