package compose

// Regression tests for the 2026-12-29 P2 recheck subset B:
// P2-3 (resource gate sampling), P2-6 (edge-only aggregator/end).
// P2-5 (approval truncation + corrupt JSON) moved to
// infrastructure/registrystore tests; R04-23 (builtin seeding)
// moved to tools/capabilities tests; P2-1 lives in
// internal/workflow/handlers/handlers_loop_test.go.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lever/internal/infrastructure/resource"
	"lever/internal/infrastructure/state"
	"lever/internal/kernel"
	"lever/internal/observability/obs"
	"lever/internal/workflow/workflow"
)

type countingLogger struct{ warns int }

func (l *countingLogger) Info(string, ...any)  {}
func (l *countingLogger) Warn(string, ...any)  { l.warns++ }
func (l *countingLogger) Error(string, ...any) {}

func gateMetrics(availPct float64, at time.Time) resource.Metrics {
	total := int64(16) << 30
	return resource.Metrics{
		At: at, TotalBytes: total,
		AvailableBytes:   int64(float64(total) * availPct / 100),
		CommitLimitBytes: -1, CommitUsedBytes: -1,
		PrivateBytes: -1, CompressedBytes: -1,
		DiskFreeBytes: -1, DiskTotalBytes: -1,
	}
}

// P2-3: sampling failure with no prior decision fails open (not a
// zero-value Decision blocking everything with a blank reason),
// logs throttled; after a danger decision it stays closed on the
// last known state and says sampling failed.
func TestDispatchGateSampleFailure(t *testing.T) {
	mode := "error"
	gate, err := resource.NewGate(resource.DefaultThresholds(),
		func() (resource.Metrics, error) {
			switch mode {
			case "error":
				return resource.Metrics{}, errors.New("collector broken")
			case "danger":
				return gateMetrics(1, time.Now().Add(-time.Minute)), nil
			default:
				return gateMetrics(50, time.Now()), nil
			}
		})
	if err != nil {
		t.Fatal(err)
	}
	log := &countingLogger{}
	app := &App{gate: gate, log: log}
	for i := 0; i < 3; i++ {
		if ok, reason := app.dispatchGate(); !ok || reason != "" {
			t.Fatalf("no-decision sample failure must fail open: ok=%v reason=%q", ok, reason)
		}
	}
	if log.warns != 1 {
		t.Fatalf("sample failure log must be throttled to 1, got %d", log.warns)
	}
	// Danger decision (stale timestamp forces a re-sample next
	// call), then the collector breaks: stay closed with reasons.
	mode = "danger"
	if ok, reason := app.dispatchGate(); ok || !strings.Contains(reason, "resource danger") {
		t.Fatalf("danger must close gate: ok=%v reason=%q", ok, reason)
	}
	mode = "error"
	ok, reason := app.dispatchGate()
	if ok || !strings.Contains(reason, "resource danger") ||
		!strings.Contains(reason, "latest sample failed") {
		t.Fatalf("danger + broken collector must stay closed with reason: ok=%v reason=%q", ok, reason)
	}
}

// P2-3: a loop with model nodes re-checks the gate every round; a
// mid-loop turn to danger stops before the next round.
func TestLoopGateRecheckPerRound(t *testing.T) {
	danger := false
	gate, err := resource.NewGate(resource.DefaultThresholds(),
		func() (resource.Metrics, error) {
			// Stale timestamps force dispatchGate to re-sample
			// on every round instead of trusting the sampler.
			if danger {
				return gateMetrics(1, time.Now().Add(-time.Minute)), nil
			}
			return gateMetrics(50, time.Now().Add(-time.Minute)), nil
		})
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	app := &App{gate: gate, log: obs.NopLogger{}}
	app.executor = &workflow.Executor{MaxParallel: 1,
		Handlers: map[workflow.NodeType]workflow.NodeHandler{
			workflow.NodeLLM: func(ctx context.Context, n workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
				count++
				danger = true // resources collapse after round 1
				return workflow.OKEnvelope("round done", nil, nil), nil
			},
		}}
	loop := app.registerHandlers()[workflow.NodeLoop]
	cfg := map[string]any{"count": float64(3), "subgraph": map[string]any{
		"nodes": []any{map[string]any{"id": "inner1", "type": "llm",
			"preset": "accurate", "role": "researcher"}},
		"edges": []any{},
	}}
	env, err := loop(context.Background(), workflow.Node{
		ID: "loopgate", Type: workflow.NodeLoop, Preset: "count", Config: cfg}, nil)
	if err != nil || env.Status != "failed" || count != 1 ||
		env.Data["error_code"] != "resource_danger" {
		t.Fatalf("mid-loop danger must stop round 2: env=%+v count=%d err=%v", env, count, err)
	}
}

// P2-6: edge-only aggregator/end (DependsOn, no bindings) collect
// dependency outputs instead of merging nothing and reporting ok.
func TestAggregatorEndEdgeOnlyCollectDependencies(t *testing.T) {
	dir := t.TempDir()
	store, err := state.Open(filepath.Join(dir, "state.db"), obs.NopLogger{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.CreateWorkflow(&workflow.WorkflowRun{ID: "wf-edge", Title: "edge",
		Nodes: []workflow.Node{{ID: "a"}, {ID: "b"}, {ID: "agg"}, {ID: "fin"}}}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for _, run := range []*workflow.NodeRun{
		{RunID: "run-a", WorkflowID: "wf-edge", NodeID: "a", Attempt: 1,
			Status: kernel.NodeStatusSucceeded, StartedAt: &now, FinishedAt: &now,
			Output: &kernel.Envelope{Status: "ok", Summary: "summary-a",
				Data: map[string]any{"output": "A-result"}}},
		{RunID: "run-b", WorkflowID: "wf-edge", NodeID: "b", Attempt: 1,
			Status: kernel.NodeStatusSucceeded, StartedAt: &now, FinishedAt: &now,
			Output: &kernel.Envelope{Status: "ok", Summary: "summary-b",
				Data: map[string]any{"text": "B-result"}}},
	} {
		if err := store.StartNodeRun(run); err != nil {
			t.Fatal(err)
		}
	}
	table := (&App{store: store}).registerHandlers()
	inputs := map[string]any{"_workflow_id": "wf-edge",
		"_upstream": "上游节点结果：\n- a [ok] summary-a\n- other [ok] leak\n"}
	env, err := table[workflow.NodeAggregator](context.Background(),
		difyNode("agg", workflow.NodeAggregator, "aggregate", nil, nil, "a", "b"), inputs)
	if err != nil || env.Status != "ok" {
		t.Fatalf("aggregator: env=%+v err=%v", env, err)
	}
	merged, _ := env.Data["merged"].(map[string]any)
	if merged["a"] != "A-result" || merged["b"] != "B-result" || len(merged) != 2 {
		t.Fatalf("edge-only aggregator must collect dependency outputs: %v", merged)
	}
	env, err = table[workflow.NodeEnd](context.Background(),
		difyNode("fin", workflow.NodeEnd, "end", nil, nil, "a", "b"), inputs)
	if err != nil || env.Status != "ok" ||
		!strings.Contains(fmt.Sprint(env.Data["output"]), "A-result") {
		t.Fatalf("edge-only end must collect dependency outputs: env=%+v err=%v", env, err)
	}
	// No store wired: _upstream summaries of declared deps only.
	table2 := (&App{}).registerHandlers()
	env, err = table2[workflow.NodeAggregator](context.Background(),
		difyNode("agg", workflow.NodeAggregator, "aggregate", nil, nil, "a"),
		map[string]any{"_upstream": "上游节点结果：\n- a [ok] summary-a\n- other [ok] leak\n"})
	if err != nil || env.Status != "ok" {
		t.Fatalf("fallback aggregator: env=%+v err=%v", env, err)
	}
	merged, _ = env.Data["merged"].(map[string]any)
	if merged["a"] != "summary-a" || len(merged) != 1 {
		t.Fatalf("fallback must collect only declared deps: %v", merged)
	}
}

// difyNode builds a workflow node for handler-table calls (the
// handlers package keeps its own copy in its tests).
func difyNode(id string, typ workflow.NodeType, preset string,
	config, inputs map[string]any, deps ...string) workflow.Node {
	return workflow.Node{ID: id, Type: typ, Preset: preset,
		Config: config, Inputs: inputs, DependsOn: deps}
}
