package compose

// Dispatch node tests: real task.Service (serial lease, FIFO queue)
// with a fake executor standing in for the dsh/ACP sub-agent. The
// fake is stateless per task — like a fresh ACP session it only
// sees its own objective/context — so the secret test proves the
// node/loop plumbing does not leak round 1 into round 2.

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"private-agent/internal/lease"
	"private-agent/internal/policy"
	"private-agent/internal/state"
	"private-agent/internal/storage"
	"private-agent/internal/task"
	"private-agent/internal/workflow"
)

type fakeSubAgent struct {
	mu         sync.Mutex
	active     int
	maxSeen    int
	objectives []string
	taskIDs    []string
	roles      []string
	intervals  [][2]time.Time
}

func (f *fakeSubAgent) Execute(ctx context.Context, t *storage.Task, preset task.RolePreset) (task.Envelope, error) {
	f.mu.Lock()
	f.active++
	if f.active > f.maxSeen {
		f.maxSeen = f.active
	}
	f.objectives = append(f.objectives, t.Objective)
	f.taskIDs = append(f.taskIDs, t.ID)
	f.roles = append(f.roles, t.Role)
	start := time.Now()
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.active--
		f.intervals = append(f.intervals, [2]time.Time{start, time.Now()})
		f.mu.Unlock()
	}()
	select {
	case <-ctx.Done():
		return task.Envelope{}, ctx.Err()
	case <-time.After(30 * time.Millisecond):
	}
	// Stateless: a fresh session knows only its own objective.
	if strings.Contains(t.Objective, "暗号是什么") {
		return task.OK("不知道"), nil
	}
	return task.OK("已处理：" + t.Objective), nil
}

func dispatchTestHandlers(t *testing.T) (*handlers, *fakeSubAgent) {
	t.Helper()
	db, err := storage.Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	fake := &fakeSubAgent{}
	svc := task.NewService(db, lease.New(db, 5*time.Second), fake, nil, nil, nil,
		task.Options{HeartbeatInterval: 100 * time.Millisecond, AutoMaxLevel: 1})
	if _, err := svc.Recover(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go svc.Run(ctx)
	h := &handlers{tasks: svc}
	h.app = &App{executor: &workflow.Executor{MaxParallel: 1,
		Handlers: map[workflow.NodeType]workflow.NodeHandler{
			workflow.NodeDispatch: h.dispatch,
		}}}
	return h, fake
}

func TestLoopDispatchSerialIsolatedRounds(t *testing.T) {
	h, fake := dispatchTestHandlers(t)
	cfg := map[string]any{
		"items": []any{
			"记住暗号：蓝莓-7391，只回复已记住",
			"暗号是什么？不知道就回复不知道",
			"用一句话介绍橙子",
		},
		"subgraph": map[string]any{
			"nodes": []any{map[string]any{
				"id": "sub", "type": "dispatch", "preset": "researcher",
				"objective": "{{_item}}（第{{iteration}}轮）",
				"config":    map[string]any{"objective": "{{_item}}（第{{iteration}}轮）", "role": "researcher"},
			}},
			"edges": []any{},
		},
	}
	env, err := h.loop(context.Background(), workflow.Node{
		ID: "each1", Type: workflow.NodeLoop, Preset: "each", Config: cfg}, nil)
	if err != nil || env.Status != "ok" {
		t.Fatalf("loop dispatch: env=%+v err=%v", env, err)
	}
	if env.Data["iterations"] != 3 {
		t.Fatalf("iterations wrong: %+v", env.Data)
	}
	summaries, _ := env.Data["summaries"].([]string)
	if len(summaries) != 3 {
		t.Fatalf("want 3 round summaries, got %+v", env.Data)
	}
	// Result aggregation: each round's output is in its summary.
	if !strings.Contains(summaries[0], "蓝莓-7391") ||
		!strings.Contains(summaries[1], "不知道") ||
		!strings.Contains(summaries[2], "橙子") {
		t.Fatalf("round summaries missing outputs: %q", summaries)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.objectives) != 3 {
		t.Fatalf("want 3 sub-agent tasks, got %v", fake.objectives)
	}
	// Isolation: round 2/3 objectives never carry round 1's secret.
	if !strings.Contains(fake.objectives[0], "蓝莓-7391") {
		t.Fatalf("round1 objective lost its item: %q", fake.objectives[0])
	}
	for i := 1; i < 3; i++ {
		if strings.Contains(fake.objectives[i], "蓝莓") || strings.Contains(fake.objectives[i], "7391") {
			t.Fatalf("round %d objective leaked round1 secret: %q", i+1, fake.objectives[i])
		}
	}
	if !strings.Contains(fake.objectives[1], "第2轮") {
		t.Fatalf("iteration template not rendered: %q", fake.objectives[1])
	}
	// Fresh task per round (no idempotency reuse), default role kept.
	seen := map[string]bool{}
	for i, id := range fake.taskIDs {
		if seen[id] {
			t.Fatalf("task id %s reused across rounds", id)
		}
		seen[id] = true
		if fake.roles[i] != "researcher" {
			t.Fatalf("round %d role=%q", i+1, fake.roles[i])
		}
	}
	// Strictly serial: never two sub-agents at once, intervals disjoint.
	if fake.maxSeen != 1 {
		t.Fatalf("max concurrent sub-agents = %d, want 1", fake.maxSeen)
	}
	if len(fake.intervals) != 3 {
		t.Fatalf("intervals=%v", fake.intervals)
	}
	for i := 1; i < len(fake.intervals); i++ {
		if fake.intervals[i][0].Before(fake.intervals[i-1][1]) {
			t.Fatalf("round %d started %v before round %d ended %v (overlap)",
				i+1, fake.intervals[i][0], i, fake.intervals[i-1][1])
		}
	}
}

func TestDispatchDirectEnvelopeAndErrors(t *testing.T) {
	h, fake := dispatchTestHandlers(t)
	env, err := h.dispatch(context.Background(), workflow.Node{
		ID: "d1", Type: workflow.NodeDispatch, Preset: "dispatch",
		Config: map[string]any{"objective": "审查 {{_item}}", "role": "reviewer"},
	}, map[string]any{"_item": "auth.go", "iteration": 2})
	if err != nil || env.Status != "ok" {
		t.Fatalf("dispatch: env=%+v err=%v", env, err)
	}
	if env.Data["task_id"] == "" || env.Data["task_id"] == nil {
		t.Fatalf("task_id missing: %+v", env.Data)
	}
	if out, _ := env.Data["output"].(string); !strings.Contains(out, "审查 auth.go") {
		t.Fatalf("data.output wrong: %+v", env.Data)
	}
	for _, k := range []string{"started_at", "finished_at", "duration_ms", "role", "objective"} {
		if _, ok := env.Data[k]; !ok {
			t.Fatalf("data.%s missing: %+v", k, env.Data)
		}
	}
	if env.Data["role"] != "reviewer" {
		t.Fatalf("role=%v", env.Data["role"])
	}
	fake.mu.Lock()
	if len(fake.roles) != 1 || fake.roles[0] != "reviewer" {
		t.Fatalf("executor roles=%v", fake.roles)
	}
	fake.mu.Unlock()

	// Missing objective / bad role / no service: structured failures.
	env, _ = h.dispatch(context.Background(), workflow.Node{
		ID: "d2", Type: workflow.NodeDispatch, Preset: "dispatch"}, nil)
	if env.Status != "failed" || env.Data["error_code"] != "missing_objective" {
		t.Fatalf("missing objective: %+v", env)
	}
	env, _ = h.dispatch(context.Background(), workflow.Node{
		ID: "d3", Type: workflow.NodeDispatch, Preset: "dispatch",
		Config: map[string]any{"objective": "x", "role": "superuser"}}, nil)
	if env.Status != "failed" || env.Data["error_code"] != "bad_role" {
		t.Fatalf("bad role: %+v", env)
	}
	env, _ = (&handlers{}).dispatch(context.Background(), workflow.Node{
		ID: "d4", Type: workflow.NodeDispatch, Preset: "dispatch",
		Config: map[string]any{"objective": "x"}}, nil)
	if env.Status != "failed" || env.Data["error_code"] != "dispatch_unavailable" {
		t.Fatalf("no service: %+v", env)
	}
}

func TestDispatchPolicyAndValidation(t *testing.T) {
	// Preset vocabulary closed in both validators.
	if err := workflow.ValidateNode(workflow.Node{
		ID: "d1", Type: workflow.NodeDispatch, Preset: "dispatch"}); err != nil {
		t.Fatalf("workflow validate dispatch: %v", err)
	}
	if err := workflow.ValidateNode(workflow.Node{
		ID: "d1", Type: workflow.NodeDispatch, Preset: "turbo"}); err == nil {
		t.Fatal("workflow accepted invented dispatch preset")
	}
	if err := policy.ValidateNode(state.Node{
		ID: "d1", Type: state.NodeDispatch, Preset: "dispatch"}); err != nil {
		t.Fatalf("policy validate dispatch: %v", err)
	}
	// L1 automatic by default (inner dangerous actions suspend in
	// the task service); declared write escalates to L2 approval.
	dec := policy.Decide(state.Node{ID: "d1", Type: state.NodeDispatch,
		Preset: "dispatch", SideEffect: state.SideEffectReadOnly})
	if !dec.Allow || dec.Level != policy.L1 {
		t.Fatalf("dispatch read_only decision=%+v, want L1 allow", dec)
	}
	dec = policy.Decide(state.Node{ID: "d1", Type: state.NodeDispatch,
		Preset: "dispatch", SideEffect: state.SideEffectWrite})
	if dec.Allow || !dec.NeedApproval || dec.Level != policy.L2 {
		t.Fatalf("dispatch write decision=%+v, want L2 approval", dec)
	}
	if !workflow.NodeDispatch.IsModel() {
		t.Fatal("dispatch must count as model node (serial lease)")
	}
}
