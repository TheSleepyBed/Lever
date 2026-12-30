package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lever/internal/infrastructure/config"
	"lever/internal/task/task"
)

// Regression (unknown model option): saving model settings only
// rewrote cordis.patch.yml; the resident dsh kept the old
// catalog and ACP rejected the new model. A real change with
// dsh running must relaunch it; an unchanged save must not.
func TestUpdateModelRelaunchesRunningDSHOnlyOnChange(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	cfg := config.Default()
	cfg.DSH.Path = "/nonexistent/dsh-binary-xyz"
	cfg.Model.BaseURL = "http://127.0.0.1:8080/v1"
	cfg.Model.Name = ""
	dir := t.TempDir()
	core, err := OpenCore(cfg, filepath.Join(dir, "data"), filepath.Join(dir, "ws"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	proc := &fakeProc{}
	core.DSH = testSupervisor(t, proc, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	core.DSH.Start(ctx)
	waitState(t, core.DSH, DSHRunning)
	if proc.startCount() != 1 {
		t.Fatalf("starts = %d, want 1", proc.startCount())
	}

	// Unchanged save (temperature/test-connection path): no restart.
	if err := core.UpdateModel(cfg.Model.BaseURL, cfg.Model.Name, ""); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if proc.startCount() != 1 {
		t.Fatalf("unchanged save restarted dsh: starts = %d", proc.startCount())
	}

	// First real model configuration: relaunch so dsh loads it.
	if err := core.UpdateModel("https://ai.example.xyz/v1", "qwen-x", ""); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for proc.startCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if proc.startCount() != 2 {
		t.Fatalf("model change did not relaunch dsh: starts = %d", proc.startCount())
	}
	waitState(t, core.DSH, DSHRunning)
	raw, err := os.ReadFile(core.DSHPatch)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "qwen-x") {
		t.Errorf("patch missing new model:\n%s", raw)
	}
}

// Regression (patch clobber): a process with an empty config
// seed (collab-mcp child) regenerating the patch must not erase
// the configured model, and OpenCore adopts it instead.
func TestEmptyModelDoesNotClobberPatchAndIsAdopted(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")

	cfg := config.Default()
	cfg.Model.BaseURL = "https://ai.example.xyz/v1"
	cfg.Model.Name = "qwen-x"
	if _, err := WriteDSHProfile(cfg, dataDir, CollabMount{}); err != nil {
		t.Fatal(err)
	}
	empty := config.Default()
	empty.Model.Name = ""
	patch, err := WriteDSHProfile(empty, dataDir, CollabMount{})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(patch)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "qwen-x") ||
		!strings.Contains(string(raw), "https://ai.example.xyz/v1") {
		t.Fatalf("empty-model rewrite clobbered patch:\n%s", raw)
	}

	seed := config.Default()
	seed.DSH.Path = "/nonexistent/dsh-binary-xyz"
	seed.Model.Name = ""
	core, err := OpenCore(seed, dataDir, filepath.Join(dir, "ws"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	if core.Cfg.Model.Name != "qwen-x" ||
		core.Cfg.Model.BaseURL != "https://ai.example.xyz/v1" {
		t.Errorf("adopted model = %q %q, want qwen-x at example endpoint",
			core.Cfg.Model.Name, core.Cfg.Model.BaseURL)
	}
}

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
