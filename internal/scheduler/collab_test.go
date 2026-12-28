package scheduler

import (
	"context"
	"strings"
	"testing"
	"time"

	"lever/internal/acp"
	"lever/internal/storage"
	"lever/internal/task"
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

// Transient failures retry exactly once in a fresh session;
// non-transient errors, cancellation, and dsh_not_found do not
// retry (the last still degrades to direct). runTask is the fake
// seam: no model endpoint, no real dsh.
func TestACPExecutorTransientRetryOnce(t *testing.T) {
	preset := task.DefaultRoles()["researcher"]
	okText := `{"status":"ok","summary":"done","artifacts":[],"next_hint":""}`
	cases := []struct {
		name      string
		first     func() (*acp.Result, error)
		wantCalls int
		wantOK    bool
	}{
		{"dsh_exit", func() (*acp.Result, error) {
			return nil, &acp.Error{Code: "dsh_exit", Message: "dsh process exited"}
		}, 2, true},
		{"rpc 503", func() (*acp.Result, error) {
			return nil, &acp.Error{Code: "rpc_error", Message: "session/prompt: endpoint 503"}
		}, 2, true},
		{"rpc 524 tunnel", func() (*acp.Result, error) {
			return nil, &acp.Error{Code: "rpc_error", Message: "HTTP 524 timeout"}
		}, 2, true},
		{"rpc connection reset", func() (*acp.Result, error) {
			return nil, &acp.Error{Code: "rpc_error", Message: "connection reset by peer"}
		}, 2, true},
		{"empty output", func() (*acp.Result, error) {
			return &acp.Result{Text: "  \n"}, nil
		}, 2, true},
		{"model not configured", func() (*acp.Result, error) {
			return nil, &acp.Error{Code: "model_not_configured", Message: "no model"}
		}, 1, false},
		{"invalid cwd", func() (*acp.Result, error) {
			return nil, &acp.Error{Code: "invalid_cwd", Message: "bad cwd"}
		}, 1, false},
		{"rpc other", func() (*acp.Result, error) {
			return nil, &acp.Error{Code: "rpc_error", Message: "Invalid params: nope"}
		}, 1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			exec := &ACPExecutor{AutoMaxLevel: 1, retryDelay: time.Millisecond}
			exec.runTask = func(ctx context.Context, cwd, prompt string) (*acp.Result, error) {
				calls++
				if calls == 1 {
					return tc.first()
				}
				return &acp.Result{Text: okText}, nil
			}
			env, err := exec.Execute(context.Background(),
				&storage.Task{ID: "t", Role: "researcher", Objective: "x"}, preset)
			if err != nil {
				t.Fatalf("Execute err = %v", err)
			}
			if calls != tc.wantCalls {
				t.Fatalf("calls = %d, want %d", calls, tc.wantCalls)
			}
			if (env.Status == task.EnvelopeOK) != tc.wantOK {
				t.Fatalf("env = %+v, wantOK=%v", env, tc.wantOK)
			}
		})
	}
}

// Transient twice: exactly two attempts, then the failed envelope
// (no retry loop burning the lease).
func TestACPExecutorTransientTwiceFailsAfterOneRetry(t *testing.T) {
	calls := 0
	exec := &ACPExecutor{AutoMaxLevel: 1, retryDelay: time.Millisecond}
	exec.runTask = func(ctx context.Context, cwd, prompt string) (*acp.Result, error) {
		calls++
		return nil, &acp.Error{Code: "rpc_error", Message: "endpoint 502"}
	}
	env, err := exec.Execute(context.Background(),
		&storage.Task{ID: "t", Role: "researcher", Objective: "x"},
		task.DefaultRoles()["researcher"])
	if err != nil || calls != 2 || env.Status != task.EnvelopeFailed ||
		!strings.Contains(env.Summary, "502") {
		t.Fatalf("calls=%d env=%+v err=%v", calls, env, err)
	}
	// Empty twice likewise ends in the empty-output failure.
	calls = 0
	exec.runTask = func(ctx context.Context, cwd, prompt string) (*acp.Result, error) {
		calls++
		return &acp.Result{Text: ""}, nil
	}
	env, err = exec.Execute(context.Background(),
		&storage.Task{ID: "t", Role: "researcher", Objective: "x"},
		task.DefaultRoles()["researcher"])
	if err != nil || calls != 2 || env.Status != task.EnvelopeFailed {
		t.Fatalf("empty: calls=%d env=%+v err=%v", calls, env, err)
	}
}

// ctx cancellation never retries, whether it lands during the
// first attempt or during the retry pause.
func TestACPExecutorNoRetryOnCancel(t *testing.T) {
	preset := task.DefaultRoles()["researcher"]
	// Cancelled during first attempt.
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	exec := &ACPExecutor{AutoMaxLevel: 1, retryDelay: time.Millisecond}
	exec.runTask = func(ctx context.Context, cwd, prompt string) (*acp.Result, error) {
		calls++
		cancel()
		return nil, &acp.Error{Code: "dsh_exit", Message: "exited"}
	}
	if _, err := exec.Execute(ctx,
		&storage.Task{ID: "t", Role: "researcher", Objective: "x"}, preset); err == nil {
		t.Fatal("cancelled Execute must return ctx error")
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1 (no retry after cancel)", calls)
	}
	// Cancelled during the retry pause.
	ctx2, cancel2 := context.WithCancel(context.Background())
	calls = 0
	exec.retryDelay = 5 * time.Second
	exec.runTask = func(ctx context.Context, cwd, prompt string) (*acp.Result, error) {
		calls++
		go func() {
			time.Sleep(20 * time.Millisecond)
			cancel2()
		}()
		return nil, &acp.Error{Code: "rpc_error", Message: "503"}
	}
	start := time.Now()
	if _, err := exec.Execute(ctx2,
		&storage.Task{ID: "t", Role: "researcher", Objective: "x"}, preset); err == nil {
		t.Fatal("cancel during retry pause must return ctx error")
	}
	if calls != 1 || time.Since(start) > 2*time.Second {
		t.Fatalf("calls=%d elapsed=%v, want prompt abort without retry", calls, time.Since(start))
	}
}

// dsh_not_found still degrades to provider-direct immediately —
// no ACP retry first.
func TestACPExecutorDSHNotFoundDegradesWithoutRetry(t *testing.T) {
	calls, direct := 0, 0
	exec := &ACPExecutor{AutoMaxLevel: 1, retryDelay: time.Millisecond}
	exec.runTask = func(ctx context.Context, cwd, prompt string) (*acp.Result, error) {
		calls++
		return nil, &acp.Error{Code: "dsh_not_found", Message: "not found"}
	}
	exec.DirectChat = func(ctx context.Context, system, user string) (string, error) {
		direct++
		return `{"status":"ok","summary":"直连","artifacts":[],"next_hint":""}`, nil
	}
	env, err := exec.Execute(context.Background(),
		&storage.Task{ID: "t", Role: "researcher", Objective: "x"},
		task.DefaultRoles()["researcher"])
	if err != nil || calls != 1 || direct != 1 || env.Status != task.EnvelopeOK {
		t.Fatalf("calls=%d direct=%d env=%+v err=%v", calls, direct, env, err)
	}
}
