package tools

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func testExecutor(t *testing.T) (*ControlledExecutor, string) {
	t.Helper()
	ws := t.TempDir()
	programs := map[string]string{}
	if runtime.GOOS == "windows" {
		programs["cmd.exe"] = ""
	} else {
		programs["sh"] = ""
		programs["echo"] = ""
		programs["env"] = ""
		programs["sleep"] = ""
	}
	ex, err := NewControlledExecutor(ws, ControlledExecutor{
		AllowedPrograms: programs,
		EnvAllowlist:    []string{"PATH", "PA_TEST_VAR"},
		OutputDir:       filepath.Join(ws, ".out"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return ex, ws
}

func TestControlledExecutorRejects(t *testing.T) {
	ex, ws := testExecutor(t)
	ctx := context.Background()
	bad := []Command{
		{Program: "rm", Args: []string{"-rf", "/"}},                  // not allowlisted
		{Program: "echo; rm -rf /"},                                  // shell string shape
		{Program: "../echo"},                                         // path traversal name
		{Program: "/bin/echo"},                                       // absolute not allowlisted
		{Program: "kill", Args: []string{"1"}},                       // denylist
		{Program: "taskkill", Args: []string{"/PID", "1"}},           // denylist
		{Program: "echo", Args: []string{strconv.Itoa(os.Getpid())}}, // self-protection
		{Program: "echo", Dir: "../outside"},                         // dir escape
		{Program: "echo", Dir: "/etc"},                               // dir outside roots
		{Program: "echo", Env: map[string]string{"HOME": "/root"}},   // env not allowlisted
		{Program: "echo", Env: map[string]string{"PA_TEST_VAR": "x\x00y"}},
	}
	if runtime.GOOS == "windows" {
		// echo/env are not in the windows allowlist; adjust programs
		for i := range bad {
			if bad[i].Program == "echo" {
				bad[i].Program = "cmd.exe"
			}
		}
	}
	for i, cmd := range bad {
		if _, err := ex.Run(ctx, cmd); err == nil {
			t.Errorf("case %d: expected rejection: %+v", i, cmd)
		}
	}
	_ = ws
	// Secret env names refused even when allowlisted.
	ex2, err := NewControlledExecutor(ws, ControlledExecutor{
		AllowedPrograms: map[string]string{"echo": ""},
		EnvAllowlist:    []string{"MY_API_KEY"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ex2.Run(ctx, Command{Program: "echo", Args: []string{"hi"}}); err == nil {
		t.Fatal("secret env allowlist must be refused")
	}
}

func TestControlledExecutorRunsAndClearsEnv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX env check")
	}
	ex, _ := testExecutor(t)
	t.Setenv("PA_SECRET_SHOULD_NOT_LEAK", "leaked")
	t.Setenv("PA_TEST_VAR", "visible")
	res, err := ex.Run(context.Background(), Command{Program: "env"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Output, "PA_SECRET_SHOULD_NOT_LEAK") {
		t.Fatalf("environment not cleared:\n%s", res.Output)
	}
	if !strings.Contains(res.Output, "PA_TEST_VAR=visible") {
		t.Fatalf("allowlisted env missing:\n%s", res.Output)
	}
	// Shell metacharacters in args are inert data.
	res, err = ex.Run(context.Background(), Command{
		Program: "echo", Args: []string{"hello; rm -rf / $(whoami)"},
	})
	if err != nil || !strings.Contains(res.Output, "hello; rm -rf / $(whoami)") {
		t.Fatalf("argv not literal: %q %v", res.Output, err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("exit=%d", res.ExitCode)
	}
}

func TestControlledExecutorTimeoutAndSpill(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sleep")
	}
	ex, ws := testExecutor(t)
	start := time.Now()
	_, err := ex.Run(context.Background(), Command{
		Program: "sleep", Args: []string{"30"}, Timeout: 300 * time.Millisecond,
	})
	if err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("timeout not enforced: err=%v elapsed=%s", err, time.Since(start))
	}
	// Output truncation spills full output to disk.
	ex.MaxOutput = 1024
	res, err := ex.Run(context.Background(), Command{
		Program: "sh", Args: []string{"-c", "yes abcdefghij | head -c 100000"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated || res.TotalBytes < 100000 {
		t.Fatalf("truncation accounting: %+v", res)
	}
	if res.SpillPath == "" || !strings.HasPrefix(res.SpillPath, ws) {
		t.Fatalf("spill path: %q", res.SpillPath)
	}
	st, err := os.Stat(res.SpillPath)
	if err != nil || st.Size() < 100000 {
		t.Fatalf("spill file: %v size=%v", err, st)
	}
	if len(res.Output) > 1024 {
		t.Fatalf("in-memory output %d exceeds cap", len(res.Output))
	}
}

func TestShellExecutorConfig(t *testing.T) {
	// Disabled by default.
	cfg := ShellConfig{Kind: ShellBash}
	if _, _, err := cfg.Argv("echo hi"); err == nil {
		t.Fatal("disabled shell must refuse")
	}
	// Unknown kind.
	if err := (ShellConfig{Kind: "fish", Enabled: true}).Validate(); err == nil {
		t.Fatal("unknown shell kind accepted")
	}
	// none kind refuses scripts.
	if _, _, err := (ShellConfig{Kind: ShellNone, Enabled: true}).Argv("echo hi"); err == nil {
		t.Fatal("kind=none must refuse scripts")
	}
	// PowerShell argv shape (explicit program path bypasses OS check).
	cfg = ShellConfig{Kind: ShellPowerShell, Enabled: true, Program: "powershell.exe"}
	prog, args, err := cfg.Argv("Get-Date")
	if err != nil || prog != "powershell.exe" || args[len(args)-1] != "Get-Date" {
		t.Fatalf("powershell argv: %s %v %v", prog, args, err)
	}
	// WSL argv shape with distro.
	cfg = ShellConfig{Kind: ShellWSL, Enabled: true, Program: "wsl.exe", WSLDistro: "Ubuntu"}
	_, args, err = cfg.Argv("uname -a")
	if err != nil || strings.Join(args, " ") != "-d Ubuntu -- bash -lc uname -a" {
		t.Fatalf("wsl argv: %v %v", args, err)
	}
	// Git Bash argv shape.
	cfg = ShellConfig{Kind: ShellGitBash, Enabled: true, Program: `C:\Program Files\Git\bin\bash.exe`}
	prog, args, err = cfg.Argv("pwd")
	if err != nil || !strings.HasSuffix(prog, "bash.exe") || args[0] != "-lc" {
		t.Fatalf("gitbash argv: %s %v %v", prog, args, err)
	}
	// Windows-only kind without program path is a config error off Windows.
	if runtime.GOOS != "windows" {
		if err := (ShellConfig{Kind: ShellPowerShell, Enabled: true}).Validate(); err == nil {
			t.Fatal("powershell on non-Windows without path must be a config error")
		}
	}
	// Enabled bash actually runs under containment.
	if runtime.GOOS != "windows" {
		ex, _ := testExecutor(t)
		ex.AllowedPrograms["bash"] = ""
		se := &ShellExecutor{Config: ShellConfig{Kind: ShellBash, Enabled: true}, Exec: ex}
		res, err := se.Run(context.Background(), "echo shell-ok", "", 10*time.Second)
		if err != nil || !strings.Contains(res.Output, "shell-ok") {
			t.Fatalf("bash run: %+v %v", res, err)
		}
	}
}

func TestFileOps(t *testing.T) {
	ws := t.TempDir()
	r := NewRunner(ws, nil, nil)
	fo := NewFileOps(r)
	ctx := context.Background()

	env, err := fo.Run(ctx, "file_write", map[string]any{"path": "notes/a.md", "content": "hello"})
	if err != nil || env.Status != "ok" || len(env.Artifacts) != 1 {
		t.Fatalf("write: %+v %v", env, err)
	}
	// Overwrite without flag refused.
	env, _ = fo.Run(ctx, "file_write", map[string]any{"path": "notes/a.md", "content": "v2"})
	if env.Status != "failed" {
		t.Fatalf("overwrite without flag: %+v", env)
	}
	env, _ = fo.Run(ctx, "file_write", map[string]any{"path": "notes/a.md", "content": "v2", "overwrite": true})
	if env.Status != "ok" {
		t.Fatalf("overwrite with flag: %+v", env)
	}
	// Escapes refused.
	for _, p := range []string{"../escape.txt", "/etc/passwd", `C:\windows\evil.txt`} {
		env, _ = fo.Run(ctx, "file_write", map[string]any{"path": p, "content": "x"})
		if env.Status != "failed" {
			t.Errorf("escape %q accepted", p)
		}
	}
	// Symlink escape refused.
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(ws, "link")); err == nil {
		env, _ = fo.Run(ctx, "file_write", map[string]any{"path": "link/evil.txt", "content": "x"})
		if env.Status != "failed" {
			t.Fatal("symlink escape accepted")
		}
	}
	// Copy, move, walk, trash.
	env, _ = fo.Run(ctx, "file_copy", map[string]any{"from": "notes/a.md", "to": "notes/b.md"})
	if env.Status != "ok" {
		t.Fatalf("copy: %+v", env)
	}
	env, _ = fo.Run(ctx, "file_move", map[string]any{"plan": []any{
		map[string]any{"from": "notes/b.md", "to": "archive/b.md"},
	}})
	if env.Status != "ok" {
		t.Fatalf("batch move: %+v", env)
	}
	// Batch with one bad path moves nothing.
	env, _ = fo.Run(ctx, "file_move", map[string]any{"plan": []any{
		map[string]any{"from": "notes/a.md", "to": "archive/a.md"},
		map[string]any{"from": "../outside", "to": "archive/x.md"},
	}})
	if env.Status != "failed" {
		t.Fatalf("bad batch accepted: %+v", env)
	}
	if _, err := os.Stat(filepath.Join(ws, "notes", "a.md")); err != nil {
		t.Fatal("bad batch partially moved files")
	}
	env, _ = fo.Run(ctx, "file_walk", map[string]any{"path": "."})
	if env.Status != "ok" {
		t.Fatalf("walk: %+v", env)
	}
	entries, _ := env.Data["entries"].([]map[string]any)
	found := false
	for _, e := range entries {
		if e["path"] == "archive/b.md" {
			found = true
		}
	}
	if !found {
		t.Fatalf("walk missing archive/b.md: %v", entries)
	}
	env, _ = fo.Run(ctx, "file_trash", map[string]any{"path": "notes/a.md"})
	if env.Status != "ok" {
		t.Fatalf("trash: %+v", env)
	}
	if _, err := os.Stat(filepath.Join(ws, "notes", "a.md")); !os.IsNotExist(err) {
		t.Fatal("trashed file still in place")
	}
	trashed, _ := env.Data["trashed_to"].(string)
	if _, err := os.Stat(filepath.Join(ws, filepath.FromSlash(trashed))); err != nil {
		t.Fatalf("trashed file not recoverable: %v", err)
	}
	// Unknown preset is an error, not a failed envelope.
	if _, err := fo.Run(ctx, "file_delete_permanent", map[string]any{}); err == nil {
		t.Fatal("permanent delete preset must not exist")
	}
}
