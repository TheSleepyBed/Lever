package compose

// v0.27 regression tests (review 01 P1-2/P1-4, review 02 P0-3
// loop side).

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lever/internal/lease"
	"lever/internal/storage"
	"lever/internal/task"
	"lever/internal/workflow"
)

// P1-2: dispatch approval re-run reuses the same waiting task
// (stable idempotency key) instead of orphaning it.
func TestDispatchApprovalReusesSameTask(t *testing.T) {
	db, err := storage.Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	var mu sync.Mutex
	var taskIDs []string
	exec := &dispatchFakeExec{fn: func(t *storage.Task) (task.Envelope, error) {
		mu.Lock()
		taskIDs = append(taskIDs, t.ID)
		mu.Unlock()
		if !t.Approved {
			return task.Envelope{}, &task.NeedsApprovalError{
				Request: task.ApprovalRequest{Level: 2, Subject: "coder work"}}
		}
		return task.OK("done"), nil
	}}
	svc := task.NewService(db, lease.New(db, 5*time.Second), exec, nil, nil, nil,
		task.Options{HeartbeatInterval: 50 * time.Millisecond, AutoMaxLevel: 1})
	if _, err := svc.Recover(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go svc.Run(ctx)
	h := &handlers{tasks: svc, app: &App{}}
	node := workflow.Node{ID: "d1", Type: workflow.NodeDispatch, Preset: "dispatch",
		Config: map[string]any{"objective": "fix bug", "role": "coder"}}
	inputs := map[string]any{"_workflow_id": "wf-1"}

	env, err := h.dispatch(context.Background(), node, inputs)
	if err != nil || env.Status != "needs_approval" {
		t.Fatalf("first dispatch env=%+v err=%v, want needs_approval", env, err)
	}
	firstTaskID, _ := env.Data["task_id"].(string)
	// Scheduler approves the node and re-executes it.
	node.Config["approved"] = true
	env, err = h.dispatch(context.Background(), node, inputs)
	if err != nil || env.Status != "ok" {
		t.Fatalf("approved re-run env=%+v err=%v, want ok", env, err)
	}
	if env.Data["task_id"] != firstTaskID {
		t.Fatalf("re-run task %v, want same task %s (no orphan)", env.Data["task_id"], firstTaskID)
	}
	tasks, _ := svc.List("", 10)
	if len(tasks) != 1 {
		t.Fatalf("tasks = %d, want exactly 1", len(tasks))
	}
}

type dispatchFakeExec struct {
	fn func(t *storage.Task) (task.Envelope, error)
}

func (f *dispatchFakeExec) Execute(ctx context.Context, t *storage.Task, preset task.RolePreset) (task.Envelope, error) {
	return f.fn(t)
}

// P1-4: loop re-run after a mid-loop failure skips completed
// rounds instead of replaying their side effects.
func TestLoopProgressSkipsCompletedRounds(t *testing.T) {
	var mu sync.Mutex
	counts := map[string]int{}
	failB := atomic.Bool{}
	failB.Store(true)
	app := &App{executor: &workflow.Executor{MaxParallel: 1,
		Handlers: map[workflow.NodeType]workflow.NodeHandler{
			workflow.NodeTimer: func(ctx context.Context, n workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
				item, _ := inputs["_item"].(string)
				mu.Lock()
				counts[item]++
				mu.Unlock()
				if item == "b" && failB.Load() {
					return workflow.FailedEnvelope("boom b", ""), nil
				}
				return workflow.OKEnvelope("did "+item, nil, nil), nil
			},
		}}}
	h := &handlers{app: app}
	cfg := subgraphCfg()
	cfg["items"] = []any{"a", "b", "c"}
	node := workflow.Node{ID: "loop-progress", Type: workflow.NodeLoop, Preset: "each", Config: cfg}
	env, err := h.loop(context.Background(), node, map[string]any{"_workflow_id": "wf-loop"})
	if err != nil || env.Status != "failed" {
		t.Fatalf("first run env=%+v err=%v, want failed at b", env, err)
	}
	failB.Store(false)
	env, err = h.loop(context.Background(), node, map[string]any{"_workflow_id": "wf-loop"})
	if err != nil || env.Status != "ok" {
		t.Fatalf("re-run env=%+v err=%v, want ok", env, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if counts["a"] != 1 || counts["b"] != 2 || counts["c"] != 1 {
		t.Fatalf("round counts = %v, want a=1 (skipped) b=2 c=1", counts)
	}
	if env.Data["iterations"] != 3 {
		t.Fatalf("iterations = %v, want 3 total", env.Data["iterations"])
	}
}

// 02 P0-3 loop side: readonly mode denies inner writes even with
// container approval; approval batch is bound to the items hash.
func TestLoopReadonlyDeniesInnerWriteAndBatchHashBindsItems(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "permissions.json"),
		[]byte(`{"mode":"readonly"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	app := &App{dataDir: dir, workspace: dir, executor: &workflow.Executor{MaxParallel: 1,
		Handlers: map[workflow.NodeType]workflow.NodeHandler{
			workflow.NodeFile: func(ctx context.Context, n workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
				calls.Add(1)
				return workflow.OKEnvelope("wrote", nil, nil), nil
			},
		}}}
	h := &handlers{app: app}
	cfg := map[string]any{"count": float64(2), "approved": true, "subgraph": map[string]any{
		"nodes": []any{map[string]any{"id": "w1", "type": "file", "preset": "file_write",
			"objective": "x", "side_effect": "write",
			"config": map[string]any{"path": "out.txt"}}},
		"edges": []any{},
	}}
	env, err := h.loop(context.Background(), workflow.Node{
		ID: "loop-ro", Type: workflow.NodeLoop, Preset: "count", Config: cfg}, nil)
	if err != nil || env.Status != "failed" || calls.Load() != 0 {
		t.Fatalf("readonly inner write: env=%+v calls=%d err=%v", env, calls.Load(), err)
	}
	if !strings.Contains(env.Summary, "只读") && env.Data["error_code"] != "policy_denied" {
		t.Fatalf("denial must say readonly/policy: %+v", env)
	}

	// Batch hash changes when items change (approval re-cards).
	if err := os.WriteFile(filepath.Join(dir, "permissions.json"),
		[]byte(`{"mode":"approval"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mkCfg := func(items []any) map[string]any {
		return map[string]any{"items": items, "subgraph": map[string]any{
			"nodes": []any{map[string]any{"id": "w1", "type": "file", "preset": "file_write",
				"objective": "x", "side_effect": "write",
				"config": map[string]any{"path": "out.txt"}}},
			"edges": []any{},
		}}
	}
	env1, _ := h.loop(context.Background(), workflow.Node{
		ID: "loop-batch", Type: workflow.NodeLoop, Preset: "each", Config: mkCfg([]any{"a", "b"})},
		map[string]any{"_workflow_id": "wf-batch"})
	env2, _ := h.loop(context.Background(), workflow.Node{
		ID: "loop-batch", Type: workflow.NodeLoop, Preset: "each", Config: mkCfg([]any{"a", "CHANGED"})},
		map[string]any{"_workflow_id": "wf-batch"})
	if env1.Status != "needs_approval" || env2.Status != "needs_approval" {
		t.Fatalf("batch approval envelopes: %+v / %+v", env1, env2)
	}
	if env1.Data["batch_hash"] == env2.Data["batch_hash"] || env1.Data["batch_hash"] == nil {
		t.Fatalf("batch hash must bind items: %v vs %v",
			env1.Data["batch_hash"], env2.Data["batch_hash"])
	}
	if calls.Load() != 0 {
		t.Fatalf("inner write ran before batch approval: %d calls", calls.Load())
	}
}
