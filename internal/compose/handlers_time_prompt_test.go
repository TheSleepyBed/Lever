package compose

import (
	"context"
	"strings"
	"testing"
	"time"

	"private-agent/internal/workflow"
)

func TestTimerNode(t *testing.T) {
	h := &handlers{}
	start := time.Now()
	env, err := h.timer(context.Background(),
		workflow.Node{ID: "t1", Type: workflow.NodeTimer, Preset: "delay",
			Config: map[string]any{"delay_ms": float64(60)}}, nil)
	if err != nil || env.Status != "ok" {
		t.Fatalf("timer: %+v err=%v", env, err)
	}
	if time.Since(start) < 50*time.Millisecond {
		t.Fatal("timer did not actually wait")
	}
	// Objective-as-seconds form.
	env, err = h.timer(context.Background(),
		workflow.Node{ID: "t2", Type: workflow.NodeTimer, Preset: "delay", Goal: "0"},
		map[string]any{"objective": "0"})
	if err != nil || env.Status != "ok" {
		t.Fatalf("timer objective form: %+v err=%v", env, err)
	}
	// Over cap refused.
	env, _ = h.timer(context.Background(),
		workflow.Node{ID: "t3", Type: workflow.NodeTimer, Preset: "delay",
			Config: map[string]any{"delay_seconds": float64(90000)}}, nil)
	if env.Status != "failed" {
		t.Fatalf("over-cap delay must fail: %+v", env)
	}
	// Cancellation aborts the wait.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.timer(ctx, workflow.Node{ID: "t4", Type: workflow.NodeTimer,
		Preset: "delay", Config: map[string]any{"delay_seconds": float64(60)}}, nil); err == nil {
		t.Fatal("cancelled timer must return ctx error")
	}
}

func TestScheduleNode(t *testing.T) {
	h := &handlers{}
	// at_time in the past (RFC3339) releases immediately.
	env, err := h.schedule(context.Background(),
		workflow.Node{ID: "s1", Type: workflow.NodeSchedule, Preset: "at_time",
			Config: map[string]any{"at": time.Now().Add(-time.Minute).Format(time.RFC3339)}}, nil)
	if err != nil || env.Status != "ok" {
		t.Fatalf("schedule at_time past: %+v err=%v", env, err)
	}
	// Bad cron refused, no wait.
	env, _ = h.schedule(context.Background(),
		workflow.Node{ID: "s2", Type: workflow.NodeSchedule, Preset: "cron",
			Config: map[string]any{"cron": "not a cron"}}, nil)
	if env.Status != "failed" {
		t.Fatalf("bad cron must fail: %+v", env)
	}
	// Cron next-minute wait is cancellable (don't actually wait).
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.schedule(ctx, workflow.Node{ID: "s3", Type: workflow.NodeSchedule,
		Preset: "cron", Config: map[string]any{"cron": "0 9 * * *"}}, nil); err == nil {
		t.Fatal("cancelled schedule must return ctx error")
	}
	// HH:MM parsing: past time rolls to tomorrow.
	now := time.Date(2026, 12, 27, 16, 0, 0, 0, time.Local)
	target, err := parseAtTime("09:30", now)
	if err != nil || target.Day() != 28 || target.Hour() != 9 {
		t.Fatalf("parseAtTime rollover: %v err=%v", target, err)
	}
	target, err = parseAtTime("17:00", now)
	if err != nil || target.Day() != 27 {
		t.Fatalf("parseAtTime today: %v err=%v", target, err)
	}
}

func TestPromptStacking(t *testing.T) {
	h := &handlers{}
	env1, err := h.prompt(context.Background(),
		workflow.Node{ID: "p1", Type: workflow.NodePrompt, Preset: "prompt",
			Config: map[string]any{"prompt": "用中文回答"}}, nil)
	if err != nil || env1.Status != "ok" {
		t.Fatalf("prompt1: %+v err=%v", env1, err)
	}
	stack1, _ := env1.Data["prompt_stack"].([]string)
	env2, err := h.prompt(context.Background(),
		workflow.Node{ID: "p2", Type: workflow.NodePrompt, Preset: "prompt", Goal: "不超过三句"},
		map[string]any{"_prompt_stack": stack1})
	if err != nil || env2.Status != "ok" {
		t.Fatalf("prompt2: %+v err=%v", env2, err)
	}
	stack2, _ := env2.Data["prompt_stack"].([]string)
	if len(stack2) != 2 || stack2[0] != "用中文回答" || stack2[1] != "不超过三句" {
		t.Fatalf("stack order wrong: %v", stack2)
	}
	rendered := renderPromptStack(stack2)
	if !strings.Contains(rendered, "[1] 用中文回答") || !strings.Contains(rendered, "[2] 不超过三句") {
		t.Fatalf("rendered stack wrong:\n%s", rendered)
	}
	// Empty prompt refused.
	env, _ := h.prompt(context.Background(),
		workflow.Node{ID: "p3", Type: workflow.NodePrompt, Preset: "prompt"}, nil)
	if env.Status != "failed" {
		t.Fatalf("empty prompt must fail: %+v", env)
	}
}

// TestPromptChainThroughExecutor proves prompt A -> prompt B -> llm
// delivers [A,B] in order to the llm handler via the DAG executor.
func TestPromptChainThroughExecutor(t *testing.T) {
	h := &handlers{}
	var gotStack []string
	ex := &workflow.Executor{Handlers: map[workflow.NodeType]workflow.NodeHandler{
		workflow.NodePrompt: h.prompt,
		workflow.NodeTimer:  h.timer,
		workflow.NodeLLM: func(ctx context.Context, n workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
			gotStack = promptStackIn(inputs)
			return workflow.OKEnvelope("done", nil, nil), nil
		},
	}}
	wf := &workflow.Workflow{ID: "wf_prompt", Title: "prompt chain", Nodes: []workflow.Node{
		{ID: "pa", Type: workflow.NodePrompt, Preset: "prompt",
			Config: map[string]any{"prompt": "第一条"}},
		{ID: "pb", Type: workflow.NodePrompt, Preset: "prompt",
			Config: map[string]any{"prompt": "第二条"}, DependsOn: []string{"pa"}},
		{ID: "t1", Type: workflow.NodeTimer, Preset: "delay",
			Config: map[string]any{"delay_ms": float64(10)}, DependsOn: []string{"pb"}},
		{ID: "llm1", Type: workflow.NodeLLM, Preset: "fast", Role: workflow.RoleWriter,
			Goal: "写一句话", DependsOn: []string{"t1"}},
	}}
	res, err := ex.Run(context.Background(), wf, workflow.RunOptions{})
	if err != nil || res.Status != workflow.RunCompleted {
		t.Fatalf("run: %+v err=%v", res, err)
	}
	if len(gotStack) != 2 || gotStack[0] != "第一条" || gotStack[1] != "第二条" {
		t.Fatalf("llm received stack %v, want [第一条 第二条]", gotStack)
	}
}

// TestTruncateStrChineseRunes is the regression for prompt summaries
// showing U+FFFD: truncateStr used to slice bytes, splitting the
// 3-byte UTF-8 of Chinese characters at the cap.
func TestTruncateStrChineseRunes(t *testing.T) {
	long := strings.Repeat("中文提示词测试", 40) // 280 runes
	got := truncateStr(long, 80)
	if n := len([]rune(got)); n != 80 {
		t.Fatalf("truncateStr kept %d runes, want 80: %q", n, got)
	}
	if strings.ContainsRune(got, '�') {
		t.Fatalf("truncateStr produced replacement char: %q", got)
	}
	if want := string([]rune(long)[:80]); got != want {
		t.Fatalf("truncateStr = %q, want %q", got, want)
	}
	// Short / exact / empty / negative caps.
	if truncateStr("中文", 80) != "中文" || truncateStr("中文", 2) != "中文" ||
		truncateStr("", 80) != "" || truncateStr("中文", -1) != "" {
		t.Fatal("truncateStr short/exact/empty/negative cap wrong")
	}
	// A partial rune left by a byte cap must be dropped, not shown.
	if got := truncateStr("中文中"[:7], 80); got != "中文" {
		t.Fatalf("partial rune not dropped: %q", got)
	}
	// End to end: a long Chinese prompt node's summary is clean.
	h := &handlers{}
	env, err := h.prompt(context.Background(),
		workflow.Node{ID: "p1", Type: workflow.NodePrompt, Preset: "prompt",
			Config: map[string]any{"prompt": long}}, nil)
	if err != nil || env.Status != "ok" {
		t.Fatalf("prompt: %+v err=%v", env, err)
	}
	if strings.ContainsRune(env.Summary, '�') {
		t.Fatalf("prompt summary has replacement char: %q", env.Summary)
	}
	if !strings.HasSuffix(env.Summary, string([]rune(long)[:80])) {
		t.Fatalf("prompt summary does not end with 80 clean runes: %q", env.Summary)
	}
}
