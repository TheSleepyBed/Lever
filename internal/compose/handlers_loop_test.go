package compose

import (
	"context"
	"strings"
	"testing"

	"lever/internal/workflow"
)

func loopTestApp(counter *int, seen *[]any) *App {
	app := &App{}
	app.executor = &workflow.Executor{MaxParallel: 1, Handlers: map[workflow.NodeType]workflow.NodeHandler{
		workflow.NodeTimer: func(ctx context.Context, n workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
			*counter++
			if seen != nil {
				*seen = append(*seen, inputs["_item"])
			}
			summary := "round done"
			if *counter >= 2 {
				summary = "任务完成"
			}
			return workflow.OKEnvelope(summary, nil, nil), nil
		},
	}}
	return app
}

func subgraphCfg() map[string]any {
	return map[string]any{"subgraph": map[string]any{
		"nodes": []any{map[string]any{"id": "inner1", "type": "timer", "preset": "delay",
			"objective": "0", "config": map[string]any{"delay_ms": float64(1)}}},
		"edges": []any{},
	}}
}

func TestLoopCountAndEach(t *testing.T) {
	count := 0
	h := &handlers{app: loopTestApp(&count, nil)}
	cfg := subgraphCfg()
	cfg["count"] = float64(3)
	env, err := h.loop(context.Background(), workflow.Node{
		ID: "loop1", Type: workflow.NodeLoop, Preset: "count", Config: cfg}, nil)
	if err != nil || env.Status != "ok" || count != 3 {
		t.Fatalf("loop count: env=%+v count=%d err=%v", env, count, err)
	}
	if env.Data["iterations"] != 3 {
		t.Fatalf("iterations wrong: %+v", env.Data)
	}

	count = 0
	var seen []any
	h = &handlers{app: loopTestApp(&count, &seen)}
	cfg = subgraphCfg()
	cfg["items"] = []any{"苹果", "香蕉"}
	env, err = h.loop(context.Background(), workflow.Node{
		ID: "loop2", Type: workflow.NodeLoop, Preset: "each", Config: cfg}, nil)
	if err != nil || env.Status != "ok" || count != 2 {
		t.Fatalf("loop each: env=%+v count=%d err=%v", env, count, err)
	}
	if len(seen) != 2 || seen[0] != "苹果" || seen[1] != "香蕉" {
		t.Fatalf("items not injected in order: %v", seen)
	}
	// Bad count / empty subgraph refused.
	env, _ = h.loop(context.Background(), workflow.Node{
		ID: "loop3", Type: workflow.NodeLoop, Preset: "count",
		Config: map[string]any{"count": float64(101)}}, nil)
	if env.Status != "failed" {
		t.Fatalf("count>100 must fail: %+v", env)
	}
	env, _ = h.loop(context.Background(), workflow.Node{
		ID: "loop4", Type: workflow.NodeLoop, Preset: "count",
		Config: map[string]any{"count": float64(1)}}, nil)
	if env.Status != "failed" || !strings.Contains(env.Summary, "子图") {
		t.Fatalf("missing subgraph must fail: %+v", env)
	}
}

func TestLoopEachBatchSize(t *testing.T) {
	count := 0
	var seen []any
	h := &handlers{app: loopTestApp(&count, &seen)}
	cfg := subgraphCfg()
	cfg["items"] = []any{"a.mp4", "b.mp4", "c.mp4", "d.mp4", "e.mp4"}
	cfg["batch_size"] = float64(4)
	env, err := h.loop(context.Background(), workflow.Node{
		ID: "loopb", Type: workflow.NodeLoop, Preset: "each", Config: cfg}, nil)
	if err != nil || env.Status != "ok" || count != 2 {
		t.Fatalf("batch loop: env=%+v count=%d err=%v", env, count, err)
	}
	first, _ := seen[0].([]any)
	second, _ := seen[1].([]any)
	if len(first) != 4 || len(second) != 1 || second[0] != "e.mp4" {
		t.Fatalf("batch chunks wrong: %v", seen)
	}
}

func TestConditionLoopUntilAndMax(t *testing.T) {
	count := 0
	h := &handlers{app: loopTestApp(&count, nil)}
	cfg := subgraphCfg()
	cfg["condition"] = "contains:完成"
	cfg["max_iterations"] = float64(10)
	env, err := h.conditionLoop(context.Background(), workflow.Node{
		ID: "cl1", Type: workflow.NodeCondLoop, Preset: "until", Config: cfg}, nil)
	if err != nil || env.Status != "ok" || count != 2 {
		t.Fatalf("until loop should stop at round 2: env=%+v count=%d err=%v", env, count, err)
	}
	if env.Data["stopped_reason"] != "condition_met" {
		t.Fatalf("stopped_reason wrong: %+v", env.Data)
	}
	// Never-met condition stops at max_iterations (no infinite loop).
	count = 0
	cfg["condition"] = "contains:不存在的词"
	cfg["max_iterations"] = float64(3)
	env, err = h.conditionLoop(context.Background(), workflow.Node{
		ID: "cl2", Type: workflow.NodeCondLoop, Preset: "until", Config: cfg}, nil)
	if err != nil || count != 3 || env.Data["stopped_reason"] != "max_iterations" {
		t.Fatalf("max rounds: env=%+v count=%d err=%v", env, count, err)
	}
}

func TestLoopSubgraphPolicyGate(t *testing.T) {
	count := 0
	h := &handlers{app: loopTestApp(&count, nil)}
	// Inner file_write needs approval; unapproved container must
	// return needs_approval without running anything.
	cfg := map[string]any{"count": float64(1), "subgraph": map[string]any{
		"nodes": []any{map[string]any{"id": "w1", "type": "file", "preset": "file_write",
			"objective": "x", "side_effect": "write"}},
		"edges": []any{},
	}}
	env, err := h.loop(context.Background(), workflow.Node{
		ID: "loop9", Type: workflow.NodeLoop, Preset: "count", Config: cfg}, nil)
	if err != nil || env.Status != "needs_approval" {
		t.Fatalf("inner write must gate: %+v err=%v", env, err)
	}
}

// Regression (2026-12-27 loop trial): template nodes inside a loop
// could not read {{_iteration}} (difyPublicInputs drops _ keys) and
// loop summaries/conditions only saw env.Summary, so template
// data.output was invisible to each summaries and contains:.
func loopTemplateHandlers() *handlers {
	h := &handlers{}
	h.app = &App{executor: &workflow.Executor{MaxParallel: 1,
		Handlers: map[workflow.NodeType]workflow.NodeHandler{
			workflow.NodeTemplate: h.template,
		}}}
	return h
}

func templateSubgraph(tpl string) map[string]any {
	return map[string]any{"subgraph": map[string]any{
		"nodes": []any{map[string]any{"id": "tpl", "type": "template",
			"preset": "render", "config": map[string]any{"template": tpl}}},
		"edges": []any{},
	}}
}

func TestLoopTemplateIterationVarsAndEachSummary(t *testing.T) {
	h := loopTemplateHandlers()
	cfg := templateSubgraph("处理水果：{{item}}（第{{_iteration}}项/{{iteration}}，_item={{_item}}）")
	cfg["items"] = []any{"苹果", "香蕉", "橙子"}
	env, err := h.loop(context.Background(), workflow.Node{
		ID: "each1", Type: workflow.NodeLoop, Preset: "each", Config: cfg}, nil)
	if err != nil || env.Status != "ok" {
		t.Fatalf("each loop: env=%+v err=%v", env, err)
	}
	summaries, _ := env.Data["summaries"].([]string)
	if len(summaries) != 3 {
		t.Fatalf("want 3 round summaries, got %+v", env.Data)
	}
	for i, want := range []string{"处理水果：苹果（第1项/1，_item=苹果）",
		"处理水果：香蕉（第2项/2，_item=香蕉）",
		"处理水果：橙子（第3项/3，_item=橙子）"} {
		if !strings.Contains(summaries[i], want) {
			t.Fatalf("round %d summary %q missing %q", i+1, summaries[i], want)
		}
		if strings.Contains(summaries[i], "缺失变量") {
			t.Fatalf("round %d still missing vars: %q", i+1, summaries[i])
		}
	}
}

func TestConditionLoopMatchesTemplateOutput(t *testing.T) {
	h := loopTemplateHandlers()
	cfg := templateSubgraph("第{{iteration}}轮：还没完成")
	cfg["condition"] = "contains:还没完成"
	cfg["max_iterations"] = float64(5)
	env, err := h.conditionLoop(context.Background(), workflow.Node{
		ID: "cl9", Type: workflow.NodeCondLoop, Preset: "until", Config: cfg}, nil)
	if err != nil || env.Status != "ok" {
		t.Fatalf("condition loop: env=%+v err=%v", env, err)
	}
	if env.Data["iterations"] != 1 || env.Data["stopped_reason"] != "condition_met" {
		t.Fatalf("template output must satisfy contains: on round 1: %+v", env.Data)
	}
}

// Regression (dispatch trial): a failed subgraph round stopped the
// loop but the container still returned ok, so the workflow read
// "completed" while its only round had failed.
func TestLoopSubgraphFailurePropagates(t *testing.T) {
	app := &App{executor: &workflow.Executor{MaxParallel: 1,
		Handlers: map[workflow.NodeType]workflow.NodeHandler{
			workflow.NodeTimer: func(ctx context.Context, n workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
				return workflow.FailedEnvelope("boom", ""), nil
			},
		}}}
	h := &handlers{app: app}
	cfg := subgraphCfg()
	cfg["count"] = float64(3)
	env, err := h.loop(context.Background(), workflow.Node{
		ID: "loopfail", Type: workflow.NodeLoop, Preset: "count", Config: cfg}, nil)
	if err != nil || env.Status != "failed" {
		t.Fatalf("failed round must fail container: env=%+v err=%v", env, err)
	}
	if env.Data["iterations"] != 1 || env.Data["stopped_reason"] != "subgraph_failed" {
		t.Fatalf("data wrong: %+v", env.Data)
	}
	if summaries, _ := env.Data["summaries"].([]string); len(summaries) != 1 ||
		!strings.Contains(summaries[0], "boom") {
		t.Fatalf("summaries must keep failure detail: %+v", env.Data)
	}
}

// Folder-video template plumbing: file_walk entries
// ([]map[string]any via {{walk.data.entries}}) feed loop/each
// with config.extensions; only matching files run, one round
// each, _item = workspace-relative path. Zero matches is a
// visible empty_items failure, not a goal-text round.
func TestLoopEachFileWalkEntriesExtensionFilter(t *testing.T) {
	count := 0
	var seen []any
	h := &handlers{app: loopTestApp(&count, &seen)}
	cfg := subgraphCfg()
	cfg["extensions"] = []any{".mp4", "mkv", ".MOV"}
	entries := []map[string]any{
		{"path": "videos/a.mp4", "is_dir": false, "size": int64(10)},
		{"path": "videos/b.txt", "is_dir": false, "size": int64(3)},
		{"path": "videos/sub", "is_dir": true},
		{"path": "videos/sub/c.MKV", "is_dir": false, "size": int64(9)},
		{"path": "videos/d.mov", "is_dir": false, "size": int64(8)},
		{"path": "videos/e.mp4.bak", "is_dir": false, "size": int64(1)},
	}
	env, err := h.loop(context.Background(), workflow.Node{
		ID: "each_video", Type: workflow.NodeLoop, Preset: "each",
		Goal: "逐个视频派子 agent", Config: cfg,
	}, map[string]any{"items": entries})
	if err != nil || env.Status != "ok" || count != 3 {
		t.Fatalf("filtered each: env=%+v count=%d err=%v", env, count, err)
	}
	want := []any{"videos/a.mp4", "videos/sub/c.MKV", "videos/d.mov"}
	if len(seen) != len(want) {
		t.Fatalf("seen = %v, want %v", seen, want)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("seen[%d] = %v, want %v (all: %v)", i, seen[i], want[i], seen)
		}
	}

	count = 0
	env, err = h.loop(context.Background(), workflow.Node{
		ID: "each_none", Type: workflow.NodeLoop, Preset: "each",
		Goal: "逐个视频派子 agent", Config: cfg,
	}, map[string]any{"items": []map[string]any{{"path": "x/readme.md", "is_dir": false}}})
	if err != nil || env.Status != "failed" || count != 0 ||
		!strings.Contains(env.Summary, "扩展名") {
		t.Fatalf("zero matches must fail visibly without rounds: env=%+v count=%d err=%v", env, count, err)
	}
}
