package daemon

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"private-agent/internal/config"
	"private-agent/internal/task"
)

// Without dsh installed, a dispatched task must fail with a
// structured envelope (dsh_not_found), not hang or crash, and the
// queue must keep moving.
func TestCoreMissingDSHStructuredFailure(t *testing.T) {
	t.Setenv("STRATA_API_KEY", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	cfg := config.Default()
	cfg.DSH.Path = "/nonexistent/dsh-binary-xyz"
	cfg.Model.Name = "qwen-test"
	dir := t.TempDir()
	core, err := OpenCore(cfg, filepath.Join(dir, "data"), filepath.Join(dir, "ws"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	if core.DSHPatch == "" {
		t.Fatal("dsh patch not generated")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go core.Run(ctx)

	for _, obj := range []string{"first", "second"} {
		submitted, err := core.Tasks.Submit(task.SubmitRequest{
			Role: "researcher", Objective: obj})
		if err != nil {
			t.Fatal(err)
		}
		wctx, wcancel := context.WithTimeout(context.Background(), 15*time.Second)
		env, _, err := core.Tasks.Wait(wctx, submitted.ID)
		wcancel()
		if err != nil {
			t.Fatalf("wait %s: %v", obj, err)
		}
		if env.Status != task.EnvelopeFailed || !strings.Contains(env.Summary, "dsh 未找到") {
			t.Fatalf("env = %+v, want structured dsh-missing failure", env)
		}
		if env.NextHint == "" {
			t.Error("failed envelope should carry an actionable next_hint")
		}
	}
	st := core.Status()
	if st["dsh_found"] != false || st["api_key_set"] != false {
		t.Errorf("status = %v", st)
	}
}
