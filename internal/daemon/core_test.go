package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lever/internal/config"
	"lever/internal/task"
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

// Regression (ACP cwd bug): config defaults are the relative
// "data"/"workspace". OpenCore must absolutize both before they
// reach the ACP client / executor, or session/new fails with
// "Invalid params: cwd must be an absolute path".
func TestOpenCoreAbsolutizesRelativeDirs(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	base := t.TempDir()
	prevWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(base); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(prevWd) })

	cfg := config.Default()
	cfg.DSH.Path = "/nonexistent/dsh-binary-xyz"
	core, err := OpenCore(cfg, "data", "workspace", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	if core.Workspace != filepath.Join(base, "workspace") {
		t.Errorf("core.Workspace = %q, want absolute %q", core.Workspace, filepath.Join(base, "workspace"))
	}
	if core.DataDir != filepath.Join(base, "data") {
		t.Errorf("core.DataDir = %q, want absolute %q", core.DataDir, filepath.Join(base, "data"))
	}
	if core.Executor.WorkspaceDir != core.Workspace {
		t.Errorf("executor workspace = %q, want %q", core.Executor.WorkspaceDir, core.Workspace)
	}
	if !filepath.IsAbs(core.DSHPatch) {
		t.Errorf("dsh patch path not absolute: %q", core.DSHPatch)
	}
}
