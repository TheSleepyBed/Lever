package scheduler

import (
	"context"
	"strings"
	"testing"

	"private-agent/internal/storage"
	"private-agent/internal/task"
)

func TestParseSubAgentEnvelope(t *testing.T) {
	env := ParseSubAgentEnvelope("```json\n{\"status\":\"ok\",\"summary\":\"done\",\"artifacts\":[\"a.md\"],\"next_hint\":\"\"}\n```")
	if env.Status != task.EnvelopeOK || env.Summary != "done" || len(env.Artifacts) != 1 {
		t.Fatalf("fenced envelope = %+v", env)
	}
	env = ParseSubAgentEnvelope("")
	if env.Status != task.EnvelopeFailed {
		t.Fatalf("empty output = %+v, want failed", env)
	}
	env = ParseSubAgentEnvelope(`{"status":"invented","summary":"x"}`)
	if env.Status == task.EnvelopeOK {
		t.Fatalf("invented status must not become ok: %+v", env)
	}
}

func TestACPExecutorApprovalGateAndMissingClient(t *testing.T) {
	preset := task.DefaultRoles()["operator"] // L3
	exec := &ACPExecutor{AutoMaxLevel: 1}
	_, err := exec.Execute(context.Background(),
		&storage.Task{ID: "t1", Role: "operator", Objective: "do thing"}, preset)
	if _, ok := task.AsNeedsApproval(err); !ok {
		t.Fatalf("L3 unapproved should suspend, err = %v", err)
	}
	// Approved but no client: structured failed envelope.
	env, err := exec.Execute(context.Background(),
		&storage.Task{ID: "t1", Role: "operator", Objective: "x", Approved: true}, preset)
	if err != nil || env.Status != task.EnvelopeFailed || !strings.Contains(env.Summary, "dsh") {
		t.Fatalf("missing client env = %+v err=%v", env, err)
	}
	// Low-level preset passes the gate without approval.
	researcher := task.DefaultRoles()["researcher"]
	env, _ = exec.Execute(context.Background(),
		&storage.Task{ID: "t2", Role: "researcher", Objective: "x"}, researcher)
	if env.Status != task.EnvelopeFailed { // no client, but not approval
		t.Fatalf("researcher env = %+v", env)
	}
}

func TestExecutorDirectFallbackWithoutDSH(t *testing.T) {
	preset := task.DefaultRoles()["planner"]
	called := false
	exec := &ACPExecutor{
		AutoMaxLevel: 1,
		DSHAvailable: func() bool { return false },
		DirectChat: func(ctx context.Context, system, user string) (string, error) {
			called = true
			if !strings.Contains(system, "降级直连") || !strings.Contains(user, "你好") {
				t.Errorf("prompt missing fallback label/objective: %q %q", system, user)
			}
			return `{"status":"ok","summary":"直连回答","artifacts":[],"next_hint":""}`, nil
		},
	}
	env, err := exec.Execute(context.Background(),
		&storage.Task{ID: "t3", Role: "planner", Objective: "你好"}, preset)
	if err != nil || !called || env.Status != task.EnvelopeOK {
		t.Fatalf("env=%+v err=%v called=%v", env, err, called)
	}
	if !strings.Contains(env.NextHint, "降级直连") {
		t.Fatalf("envelope must label direct mode: %+v", env)
	}
	// No model configured either: actionable failure, not dsh error.
	exec.DirectChat = nil
	env, _ = exec.Execute(context.Background(),
		&storage.Task{ID: "t4", Role: "planner", Objective: "你好"}, preset)
	if env.Status != task.EnvelopeFailed || !strings.Contains(env.NextHint, "设置页") {
		t.Fatalf("env=%+v", env)
	}
}
