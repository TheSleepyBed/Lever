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
		return nodekit.FailedWF(errcode.BadDelay, fmt.Sprintf("Timer delay %s is out of range [0,%s]", delay, maxTimerDelay), "Fill in delay_seconds (seconds) or delay_ms in the node parameters"), nil
	}
	start := time.Now()
	if err := waitCtx(ctx, delay); err != nil {
		return nil, err
	}
	return workflow.OKEnvelope(fmt.Sprintf("Timer waited %s; downstream released", delay.Round(time.Millisecond)),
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
			return nodekit.FailedWF(errcode.BadCron, "Invalid cron expression: "+err.Error(), "5-field format, e.g. 0 9 * * *"), nil
		}
		target = parsed.Next(now)
		if target.IsZero() {
			return nodekit.FailedWF(errcode.BadCron, "Cron expression has no trigger time in the next 5 years", ""), nil
		}
		desc = "cron " + cronExpr
	case at != "":
		t, err := parseAtTime(at, now)
		if err != nil {
			return nodekit.FailedWF(errcode.BadAtTime, "Invalid specified time: "+err.Error(), "Use RFC3339 or HH:MM"), nil
		}
		target = t
		desc = "at " + at
	default:
		return nodekit.FailedWF(errcode.MissingSchedule, "Schedule node is missing cron or a specified time", "Fill in cron (e.g. 0 9 * * *) or a HH:MM time in the node parameters"), nil
	}
	wait := time.Until(target)
	if wait > maxScheduleWait {
		return nodekit.FailedWF(errcode.ScheduleTooFar, fmt.Sprintf("Next trigger %s is %s away, over the %s limit", target.Format(time.RFC3339), wait.Round(time.Minute), maxScheduleWait), ""), nil
	}
	if err := waitCtx(ctx, wait); err != nil {
		return nil, err
	}
	return workflow.OKEnvelope(fmt.Sprintf("Scheduled trigger (%s) reached %s; downstream released", desc, target.Format("2006-01-02 15:04:05")),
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
	return time.Time{}, fmt.Errorf("cannot parse %q", s)
}

func (h *Handlers) Prompt(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	text := strings.TrimSpace(nodekit.FirstNonEmpty(
		nodekit.StrIn(node.Config, "prompt"),
		nodekit.StrIn(inputs, "prompt"),
		nodekit.StrIn(inputs, "objective"),
		node.Goal))
	if text == "" {
		return nodekit.FailedWF(errcode.EmptyPrompt, "Prompt node is empty", "Write the prompt in the node box"), nil
	}
	if r := []rune(text); len(r) > maxPromptRunes {
		return nodekit.FailedWF(errcode.PromptTooLong, fmt.Sprintf("Prompt is %d characters, over the %d limit", len(r), maxPromptRunes), ""), nil
	}
	stack := append(nodekit.PromptStackIn(inputs), text)
	return workflow.OKEnvelope(
		fmt.Sprintf("Prompt stacked (stack depth %d): %s", len(stack), nodekit.TruncateStr(text, 80)),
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
