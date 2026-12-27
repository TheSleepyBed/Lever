package collaboration

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"private-agent/internal/lease"
	"private-agent/internal/storage"
	"private-agent/internal/task"
)

type echoExec struct {
	mu     sync.Mutex
	active int
	max    int
}

func (e *echoExec) Execute(ctx context.Context, t *storage.Task, preset task.RolePreset) (task.Envelope, error) {
	e.mu.Lock()
	e.active++
	if e.active > e.max {
		e.max = e.active
	}
	e.mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	e.mu.Lock()
	e.active--
	e.mu.Unlock()
	env := task.OK("did: " + t.Objective + " as " + preset.Name)
	env.Artifacts = []string{"out.md"}
	return env, nil
}

func newServer(t *testing.T) (*Server, *echoExec) {
	t.Helper()
	db, err := storage.Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	exec := &echoExec{}
	svc := task.NewService(db, lease.New(db, 5*time.Second), exec, nil, nil, nil,
		task.Options{HeartbeatInterval: 100 * time.Millisecond, AutoMaxLevel: 1})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go svc.Run(ctx)
	return New(svc), exec
}

func rpc(t *testing.T, s *Server, lines ...string) []map[string]any {
	t.Helper()
	var out strings.Builder
	in := strings.NewReader(strings.Join(lines, "\n") + "\n")
	if err := s.Serve(context.Background(), in, &out); err != nil {
		t.Fatal(err)
	}
	var msgs []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("bad rpc line %q: %v", line, err)
		}
		msgs = append(msgs, m)
	}
	return msgs
}

func envelopeOf(t *testing.T, msg map[string]any) task.Envelope {
	t.Helper()
	result, ok := msg["result"].(map[string]any)
	if !ok {
		t.Fatalf("no result in %v", msg)
	}
	raw, _ := json.Marshal(result["structuredContent"])
	var env task.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	return env
}

func TestMCPDispatchBlockingEnvelope(t *testing.T) {
	s, _ := newServer(t)
	msgs := rpc(t, s,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"dispatch","arguments":{"preset":"researcher","objective":"find x"}}}`,
	)
	if len(msgs) != 3 {
		t.Fatalf("responses = %d, want 3 (notification unanswered)", len(msgs))
	}
	tools := msgs[1]["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 6 {
		t.Fatalf("tools = %d, want 6", len(tools))
	}
	env := envelopeOf(t, msgs[2])
	if env.Status != task.EnvelopeOK || !strings.Contains(env.Summary, "find x") || env.TaskID == "" {
		t.Fatalf("dispatch envelope = %+v", env)
	}
	// status / get_result / cancel round-trip on the finished task.
	msgs = rpc(t, s,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"status","arguments":{"task_id":"`+env.TaskID+`"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"get_result","arguments":{"task_id":"`+env.TaskID+`"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"wait","arguments":{"task_id":"`+env.TaskID+`"}}}`,
	)
	for _, m := range msgs {
		if e := envelopeOf(t, m); e.Status != task.EnvelopeOK {
			t.Fatalf("round-trip envelope = %+v", e)
		}
	}
	if !strings.Contains(envelopeOf(t, msgs[0]).NextHint, "task_status=completed") {
		t.Errorf("status next_hint = %q", envelopeOf(t, msgs[0]).NextHint)
	}
}

func TestRunCollaborationSerialAndStopsOnFailure(t *testing.T) {
	s, exec := newServer(t)
	env := s.RunCollaboration(context.Background(), []dispatchArgs{
		{Preset: "researcher", Objective: "one"},
		{Preset: "writer", Objective: "two"},
	})
	if env.Status != task.EnvelopeOK || !strings.Contains(env.Summary, "[2/2 ok]") {
		t.Fatalf("run_collaboration = %+v", env)
	}
	exec.mu.Lock()
	max := exec.max
	exec.mu.Unlock()
	if max != 1 {
		t.Fatalf("max concurrent sub-agents = %d, want 1", max)
	}
	// Unknown preset fails closed without running anything.
	env = s.Dispatch(context.Background(), dispatchArgs{Preset: "invented", Objective: "x"})
	if env.Status != task.EnvelopeFailed {
		t.Fatalf("invented preset = %+v", env)
	}
	// Nested dispatch refused.
	nested := &Server{Svc: s.Svc, Depth: 1}
	env = nested.Dispatch(context.Background(), dispatchArgs{Preset: "coder", Objective: "x"})
	if env.Status != task.EnvelopeFailed || !strings.Contains(env.Summary, "嵌套") {
		t.Fatalf("nested dispatch = %+v", env)
	}
}
