package compose

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"lever/internal/watchdog"
	"lever/internal/workflow"
)

// Timer / schedule / prompt nodes.
//
//   - timer (preset delay): wait delay_ms or delay_seconds
//     (config > inputs > objective-as-seconds), then release
//     downstream. Capped at 24h; ctx cancellation aborts the wait.
//     Holds no model lease (non-model node).
//   - schedule (preset cron | at_time): wait until the next cron
//     minute (watchdog cron, same engine as scheduled tasks) or a
//     specified time (config.at RFC3339 or "15:04" local, today or
//     tomorrow), then release downstream. As a workflow entry node
//     this is the scheduled trigger; the wait is capped at 7 days
//     and holds no lease.
//
// Top-level timer/schedule nodes execute asynchronously in the
// scheduler (outside the serial step), so a long wait never blocks
// other workflows; only their own downstream waits. Restart
// semantics: a waiting node found "running" after restart returns
// to pending and waits again — cron recomputes the next fire time
// (a fire missed during downtime is skipped, not replayed), an
// RFC3339 at_time already past fires immediately, and HH:MM rolls
// to tomorrow. Inside a loop subgraph the wait is part of that
// round and blocks the container (documented limitation).
//   - prompt (preset prompt): no model call. Its text
//     (config.prompt > inputs.prompt/objective > goal) is appended
//     to the upstream prompt stack; downstream llm nodes receive
//     the whole stack in chain order via inputs["_prompt_stack"].

const (
	maxTimerDelay   = 24 * time.Hour
	maxScheduleWait = 7 * 24 * time.Hour
	maxPromptRunes  = 8000
)

func numIn(m map[string]any, keys ...string) (float64, bool) {
	for _, k := range keys {
		switch v := m[k].(type) {
		case float64:
			return v, true
		case int:
			return float64(v), true
		case string:
			if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
				return f, true
			}
		}
	}
	return 0, false
}

func waitCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (h *handlers) timer(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	var delay time.Duration
	if ms, ok := numIn(node.Config, "delay_ms"); ok {
		delay = time.Duration(ms) * time.Millisecond
	} else if ms, ok := numIn(inputs, "delay_ms"); ok {
		delay = time.Duration(ms) * time.Millisecond
	} else if sec, ok := numIn(node.Config, "delay_seconds", "delay_sec"); ok {
		delay = time.Duration(sec * float64(time.Second))
	} else if sec, ok := numIn(inputs, "delay_seconds", "delay_sec"); ok {
		delay = time.Duration(sec * float64(time.Second))
	} else if sec, err := strconv.ParseFloat(strings.TrimSpace(firstNonEmpty(strIn(inputs, "objective"), node.Goal)), 64); err == nil {
		delay = time.Duration(sec * float64(time.Second))
	}
	if delay < 0 || delay > maxTimerDelay {
		return failedWF("bad_delay", fmt.Sprintf("定时器延时 %s 超出范围 [0,%s]", delay, maxTimerDelay), "在节点参数里填 delay_seconds（秒）或 delay_ms"), nil
	}
	start := time.Now()
	if err := waitCtx(ctx, delay); err != nil {
		return nil, err
	}
	return workflow.OKEnvelope(fmt.Sprintf("定时器等待 %s 完成，放行下游", delay.Round(time.Millisecond)),
		map[string]any{"delay_ms": delay.Milliseconds(), "waited_ms": time.Since(start).Milliseconds()}, nil), nil
}

func (h *handlers) schedule(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	now := time.Now()
	var target time.Time
	var desc string
	cronExpr := firstNonEmpty(strIn(node.Config, "cron", "expr"), strIn(inputs, "cron", "expr"))
	at := firstNonEmpty(strIn(node.Config, "at", "at_time", "time"), strIn(inputs, "at", "at_time", "time"))
	if cronExpr == "" && at == "" {
		// Canvas objective may carry either form.
		obj := strings.TrimSpace(firstNonEmpty(strIn(inputs, "objective"), node.Goal))
		if len(strings.Fields(obj)) == 5 {
			cronExpr = obj
		} else {
			at = obj
		}
	}
	switch {
	case cronExpr != "":
		parsed, err := watchdog.ParseCron(cronExpr)
		if err != nil {
			return failedWF("bad_cron", "cron 表达式无效："+err.Error(), "5 段格式，如 0 9 * * *"), nil
		}
		target = parsed.Next(now)
		if target.IsZero() {
			return failedWF("bad_cron", "cron 表达式未来 5 年内无触发时间", ""), nil
		}
		desc = "cron " + cronExpr
	case at != "":
		t, err := parseAtTime(at, now)
		if err != nil {
			return failedWF("bad_at_time", "指定时间无效："+err.Error(), "填 RFC3339 或 HH:MM"), nil
		}
		target = t
		desc = "at " + at
	default:
		return failedWF("missing_schedule", "定时任务节点缺 cron 或指定时间", "在节点参数里填 cron（如 0 9 * * *）或时间 HH:MM"), nil
	}
	wait := time.Until(target)
	if wait > maxScheduleWait {
		return failedWF("schedule_too_far", fmt.Sprintf("下次触发 %s 距今 %s，超过上限 %s", target.Format(time.RFC3339), wait.Round(time.Minute), maxScheduleWait), ""), nil
	}
	if err := waitCtx(ctx, wait); err != nil {
		return nil, err
	}
	return workflow.OKEnvelope(fmt.Sprintf("定时触发（%s）已到 %s，放行下游", desc, target.Format("2006-01-02 15:04:05")),
		map[string]any{"schedule": desc, "scheduled_for": target.Format(time.RFC3339),
			"waited_ms": max64(0, wait.Milliseconds())}, nil), nil
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// parseAtTime accepts RFC3339, "2006-01-02 15:04[:05]" local, or
// "15:04[:05]" local (today, or tomorrow if already past).
func parseAtTime(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02 15:04"} {
		if t, err := time.ParseInLocation(layout, s, now.Location()); err == nil {
			return t, nil
		}
	}
	for _, layout := range []string{"15:04:05", "15:04"} {
		if t, err := time.ParseInLocation(layout, s, now.Location()); err == nil {
			target := time.Date(now.Year(), now.Month(), now.Day(),
				t.Hour(), t.Minute(), t.Second(), 0, now.Location())
			if !target.After(now) {
				target = target.AddDate(0, 0, 1)
			}
			return target, nil
		}
	}
	return time.Time{}, fmt.Errorf("无法解析 %q", s)
}

// promptStackIn extracts the upstream stack from inputs.
func promptStackIn(inputs map[string]any) []string {
	var out []string
	switch v := inputs["_prompt_stack"].(type) {
	case []string:
		out = append(out, v...)
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

func (h *handlers) prompt(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	text := strings.TrimSpace(firstNonEmpty(
		strIn(node.Config, "prompt"),
		strIn(inputs, "prompt"),
		strIn(inputs, "objective"),
		node.Goal))
	if text == "" {
		return failedWF("empty_prompt", "prompt 节点是空的", "在节点框里写 prompt"), nil
	}
	if r := []rune(text); len(r) > maxPromptRunes {
		return failedWF("prompt_too_long", fmt.Sprintf("prompt %d 字超过上限 %d", len(r), maxPromptRunes), ""), nil
	}
	stack := append(promptStackIn(inputs), text)
	return workflow.OKEnvelope(
		fmt.Sprintf("prompt 已叠加（栈深 %d）：%s", len(stack), truncateStr(text, 80)),
		map[string]any{"prompt": text, "prompt_stack": stack}, nil), nil
}

// collectPromptStack merges prompt stacks from upstream envelopes in
// workflow node order (explicit, deterministic), de-duplicated by
// position: a chain A->B yields [A,B] once, branches concatenate.
func collectPromptStack(order []string, stacks map[string][]string) []string {
	var out []string
	seen := map[string]bool{}
	for _, id := range order {
		for _, p := range stacks[id] {
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	return out
}

// renderPromptStack formats the stack for downstream model input.
func renderPromptStack(stack []string) string {
	if len(stack) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("叠加提示词（prompt 节点按顺序叠加，越靠后优先级越高）：\n")
	for i, p := range stack {
		fmt.Fprintf(&b, "[%d] %s\n", i+1, p)
	}
	return strings.TrimSpace(b.String())
}
