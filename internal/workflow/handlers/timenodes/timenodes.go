// Package timenodes holds the timer/schedule/prompt node handlers.
package timenodes

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"lever/internal/infrastructure/errcode"
	"lever/internal/workflow/handlers/nodekit"
	"lever/internal/workflow/workflow"
)

// Handlers is this category's node-handler set over the shared
// nodekit.Deps.
type Handlers struct {
	deps *nodekit.Deps
}

// New builds the category handler set over deps.
func New(deps *nodekit.Deps) *Handlers { return &Handlers{deps: deps} }

const (
	maxTimerDelay   = 24 * time.Hour
	maxScheduleWait = 7 * 24 * time.Hour
	maxPromptRunes  = 8000
)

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

func (h *Handlers) Timer(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	var delay time.Duration
	if ms, ok := nodekit.NumIn(node.Config, "delay_ms"); ok {
		delay = time.Duration(ms) * time.Millisecond
	} else if ms, ok := nodekit.NumIn(inputs, "delay_ms"); ok {
		delay = time.Duration(ms) * time.Millisecond
	} else if sec, ok := nodekit.NumIn(node.Config, "delay_seconds", "delay_sec"); ok {
		delay = time.Duration(sec * float64(time.Second))
	} else if sec, ok := nodekit.NumIn(inputs, "delay_seconds", "delay_sec"); ok {
		delay = time.Duration(sec * float64(time.Second))
	} else if sec, err := strconv.ParseFloat(strings.TrimSpace(nodekit.FirstNonEmpty(nodekit.StrIn(inputs, "objective"), node.Goal)), 64); err == nil {
		delay = time.Duration(sec * float64(time.Second))
	}
	if delay < 0 || delay > maxTimerDelay {
		return nodekit.FailedWF(errcode.BadDelay, fmt.Sprintf("定时器延时 %s 超出范围 [0,%s]", delay, maxTimerDelay), "在节点参数里填 delay_seconds（秒）或 delay_ms"), nil
	}
	start := time.Now()
	if err := waitCtx(ctx, delay); err != nil {
		return nil, err
	}
	return workflow.OKEnvelope(fmt.Sprintf("定时器等待 %s 完成，放行下游", delay.Round(time.Millisecond)),
		map[string]any{"delay_ms": delay.Milliseconds(), "waited_ms": time.Since(start).Milliseconds()}, nil), nil
}

func (h *Handlers) Schedule(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	now := time.Now()
	var target time.Time
	var desc string
	cronExpr := nodekit.FirstNonEmpty(nodekit.StrIn(node.Config, "cron", "expr"), nodekit.StrIn(inputs, "cron", "expr"))
	at := nodekit.FirstNonEmpty(nodekit.StrIn(node.Config, "at", "at_time", "time"), nodekit.StrIn(inputs, "at", "at_time", "time"))
	if cronExpr == "" && at == "" {
		// Canvas objective may carry either form.
		obj := strings.TrimSpace(nodekit.FirstNonEmpty(nodekit.StrIn(inputs, "objective"), node.Goal))
		if len(strings.Fields(obj)) == 5 {
			cronExpr = obj
		} else {
			at = obj
		}
	}
	switch {
	case cronExpr != "":
		parsed, err := nodekit.ParseCron(cronExpr)
		if err != nil {
			return nodekit.FailedWF(errcode.BadCron, "cron 表达式无效："+err.Error(), "5 段格式，如 0 9 * * *"), nil
		}
		target = parsed.Next(now)
		if target.IsZero() {
			return nodekit.FailedWF(errcode.BadCron, "cron 表达式未来 5 年内无触发时间", ""), nil
		}
		desc = "cron " + cronExpr
	case at != "":
		t, err := parseAtTime(at, now)
		if err != nil {
			return nodekit.FailedWF(errcode.BadAtTime, "指定时间无效："+err.Error(), "填 RFC3339 或 HH:MM"), nil
		}
		target = t
		desc = "at " + at
	default:
		return nodekit.FailedWF(errcode.MissingSchedule, "定时任务节点缺 cron 或指定时间", "在节点参数里填 cron（如 0 9 * * *）或时间 HH:MM"), nil
	}
	wait := time.Until(target)
	if wait > maxScheduleWait {
		return nodekit.FailedWF(errcode.ScheduleTooFar, fmt.Sprintf("下次触发 %s 距今 %s，超过上限 %s", target.Format(time.RFC3339), wait.Round(time.Minute), maxScheduleWait), ""), nil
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

func (h *Handlers) Prompt(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	text := strings.TrimSpace(nodekit.FirstNonEmpty(
		nodekit.StrIn(node.Config, "prompt"),
		nodekit.StrIn(inputs, "prompt"),
		nodekit.StrIn(inputs, "objective"),
		node.Goal))
	if text == "" {
		return nodekit.FailedWF(errcode.EmptyPrompt, "prompt 节点是空的", "在节点框里写 prompt"), nil
	}
	if r := []rune(text); len(r) > maxPromptRunes {
		return nodekit.FailedWF(errcode.PromptTooLong, fmt.Sprintf("prompt %d 字超过上限 %d", len(r), maxPromptRunes), ""), nil
	}
	stack := append(nodekit.PromptStackIn(inputs), text)
	return workflow.OKEnvelope(
		fmt.Sprintf("prompt 已叠加（栈深 %d）：%s", len(stack), nodekit.TruncateStr(text, 80)),
		map[string]any{"prompt": text, "prompt_stack": stack}, nil), nil
}

// Register returns this category's handler table entries.
func (h *Handlers) Register() map[workflow.NodeType]workflow.NodeHandler {
	return map[workflow.NodeType]workflow.NodeHandler{
		workflow.NodeTimer:    h.Timer,
		workflow.NodeSchedule: h.Schedule,
		workflow.NodePrompt:   h.Prompt,
	}
}
