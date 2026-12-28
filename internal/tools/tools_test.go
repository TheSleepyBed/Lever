package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lever/internal/obs"
)

// setupWorkspace builds:
//
//	<tmp>/outside.txt        (secret, outside workspace)
//	<tmp>/ws/hello.txt
//	<tmp>/ws/sub/nested.txt
//	<tmp>/ws/escape -> ../outside.txt   (symlink escape)
//	<tmp>/ws/inside-link -> sub/nested.txt (symlink staying inside)
//	<tmp>/ws/dir-escape -> ..           (directory symlink escape)
func setupWorkspace(t *testing.T) (ws string, r *Runner) {
	t.Helper()
	tmp := t.TempDir()
	ws = filepath.Join(tmp, "ws")
	if err := os.MkdirAll(filepath.Join(ws, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "outside.txt"), []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "hello.txt"), []byte("hello world"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "sub", "nested.txt"), []byte("nested"), 0o644); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{
		"escape":      filepath.Join("..", "outside.txt"),
		"inside-link": filepath.Join("sub", "nested.txt"),
		"dir-escape":  "..",
	} {
		if err := os.Symlink(target, filepath.Join(ws, link)); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}
	return ws, NewRunner(ws, obs.NopLogger{}, obs.NewMetrics())
}

func TestFileReadAndList(t *testing.T) {
	_, r := setupWorkspace(t)
	ctx := context.Background()

	env, err := r.Run(ctx, "file_read", map[string]any{"path": "hello.txt"})
	if err != nil || env.Status != "ok" || env.Data["content"] != "hello world" {
		t.Fatalf("file_read hello: env=%+v err=%v", env, err)
	}
	env, err = r.Run(ctx, "file_read", map[string]any{"path": "inside-link"})
	if err != nil || env.Status != "ok" || env.Data["content"] != "nested" {
		t.Fatalf("file_read inside symlink: env=%+v err=%v", env, err)
	}
	env, err = r.Run(ctx, "file_list", map[string]any{"path": "."})
	if err != nil || env.Status != "ok" {
		t.Fatalf("file_list: env=%+v err=%v", env, err)
	}
	entries := env.Data["entries"].([]map[string]any)
	names := map[string]bool{}
	for _, e := range entries {
		names[e["name"].(string)] = true
	}
	for _, want := range []string{"hello.txt", "sub", "escape"} {
		if !names[want] {
			t.Errorf("file_list missing %q (got %v)", want, names)
		}
	}
}

func TestAbsolutePathInsideWorkspaceAllowed(t *testing.T) {
	ws, r := setupWorkspace(t)
	env, err := r.Run(context.Background(), "file_read",
		map[string]any{"path": filepath.Join(ws, "hello.txt")})
	if err != nil || env.Status != "ok" {
		t.Fatalf("absolute in-workspace read: env=%+v err=%v", env, err)
	}
}

func TestPathTraversalRejected(t *testing.T) {
	_, r := setupWorkspace(t)
	ctx := context.Background()
	attacks := []string{
		"../outside.txt",
		"sub/../../outside.txt",
		"..",
		"../",
		"/etc/passwd",
		`C:\Windows\win.ini`,
		`\\server\share\file`,
		"escape",                 // symlink to outside file
		"dir-escape/outside.txt", // through symlinked dir
		"dir-escape",
		"",
		"hello.txt\x00.png",
	}
	for _, p := range attacks {
		for _, preset := range []string{"file_read", "file_list"} {
			env, err := r.Run(ctx, preset, map[string]any{"path": p})
			if err != nil {
				t.Errorf("%s %q: unexpected Go error %v", preset, p, err)
				continue
			}
			if env.Status != "failed" {
				t.Errorf("%s %q: status=%q, want failed (env=%+v)", preset, p, env.Status, env)
			}
			if content, _ := env.Data["content"].(string); strings.Contains(content, "SECRET") {
				t.Errorf("%s %q: leaked outside content!", preset, p)
			}
		}
	}
}

func TestFileReadTruncationAndBinary(t *testing.T) {
	ws, r := setupWorkspace(t)
	big := strings.Repeat("a", 300<<10)
	if err := os.WriteFile(filepath.Join(ws, "big.txt"), []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "bin.dat"), []byte{0xff, 0xfe, 0x00, 0x01}, 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	env, _ := r.Run(ctx, "file_read", map[string]any{"path": "big.txt", "max_bytes": float64(10)})
	if env.Data["content"] != strings.Repeat("a", 10) || env.Data["truncated"] != true {
		t.Errorf("max_bytes=10: content len/truncated wrong: %v", env.Data["truncated"])
	}
	// max_bytes above the hard cap is clamped to MaxReadBytes.
	env, _ = r.Run(ctx, "file_read", map[string]any{"path": "big.txt", "max_bytes": float64(1 << 30)})
	if got := len(env.Data["content"].(string)); got != MaxReadBytes {
		t.Errorf("clamped read = %d bytes, want %d", got, MaxReadBytes)
	}
	env, _ = r.Run(ctx, "file_read", map[string]any{"path": "bin.dat"})
	if env.Data["encoding"] != "base64" {
		t.Errorf("binary file encoding = %v, want base64", env.Data["encoding"])
	}
	env, _ = r.Run(ctx, "file_read", map[string]any{"path": "sub"})
	if env.Status != "failed" {
		t.Errorf("reading a directory should fail, got %+v", env)
	}
	if _, err := r.Run(ctx, "shell_exec", map[string]any{}); err == nil {
		t.Error("unknown preset should return a Go error")
	}
}

// --- RunLimited, via a re-executed test binary as the child ---

func TestHelperProcess(t *testing.T) {
	mode := os.Getenv("RUNLIMITED_HELPER")
	if mode == "" {
		return
	}
	switch mode {
	case "echo":
		fmt.Println("hello from helper")
		fmt.Fprintln(os.Stderr, "stderr too")
	case "exit3":
		fmt.Println("about to fail")
		os.Exit(3)
	case "spew":
		chunk := strings.Repeat("x", 8192)
		for i := 0; i < 128; i++ { // 1 MiB
			fmt.Print(chunk)
		}
	case "sleep":
		time.Sleep(30 * time.Second)
	case "tree":
		// Spawn a grandchild that heartbeats into a file, then sleep.
		// If only the direct child is killed, the heartbeat continues.
		child := exec.Command(os.Args[0], "-test.run=TestHelperProcess")
		child.Env = append(os.Environ(), "RUNLIMITED_HELPER=heartbeat")
		if err := child.Start(); err != nil {
			fmt.Println("spawn failed:", err)
			os.Exit(2)
		}
		fmt.Println("tree up, grandchild pid", child.Process.Pid)
		time.Sleep(30 * time.Second)
	case "heartbeat":
		f, err := os.OpenFile(os.Getenv("RUNLIMITED_HEARTBEAT"),
			os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			os.Exit(2)
		}
		for {
			fmt.Fprintln(f, time.Now().UnixNano())
			f.Sync()
			time.Sleep(50 * time.Millisecond)
		}
	}
	os.Exit(0)
}

func helperCmd(mode string) (string, []string) {
	// Env is inherited; tests set RUNLIMITED_HELPER via t.Setenv, but
	// RunLimited children inherit our env, and the tree grandchild
	// overrides its own mode explicitly.
	return os.Args[0], []string{"-test.run=TestHelperProcess"}
}

func TestRunLimitedEchoAndExitCode(t *testing.T) {
	t.Setenv("RUNLIMITED_HELPER", "echo")
	name, args := helperCmd("echo")
	out, err := RunLimited(context.Background(), name, args, "", 10*time.Second)
	if err != nil || !strings.Contains(out, "hello from helper") || !strings.Contains(out, "stderr too") {
		t.Errorf("echo: out=%q err=%v", out, err)
	}

	t.Setenv("RUNLIMITED_HELPER", "exit3")
	out, err = RunLimited(context.Background(), name, args, "", 10*time.Second)
	if err == nil || !strings.Contains(out, "about to fail") {
		t.Errorf("exit3: out=%q err=%v, want output + error", out, err)
	}
}

func TestRunLimitedOutputCap(t *testing.T) {
	t.Setenv("RUNLIMITED_HELPER", "spew")
	name, args := helperCmd("spew")
	out, err := RunLimited(context.Background(), name, args, "", 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > MaxOutputBytes {
		t.Errorf("output %d bytes exceeds cap %d", len(out), MaxOutputBytes)
	}
	if !strings.HasSuffix(out, truncationMarker) {
		t.Errorf("truncated output should end with marker, tail=%q", out[len(out)-40:])
	}
}

func TestRunLimitedTimeoutKillsTree(t *testing.T) {
	heartbeat := filepath.Join(t.TempDir(), "heartbeat.log")
	t.Setenv("RUNLIMITED_HELPER", "tree")
	t.Setenv("RUNLIMITED_HEARTBEAT", heartbeat)
	name, args := helperCmd("tree")

	start := time.Now()
	out, err := RunLimited(context.Background(), name, args, "", 600*time.Millisecond)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want DeadlineExceeded (out=%q)", err, out)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("RunLimited took %v, timeout not enforced promptly", elapsed)
	}
	// Grandchild must be dead: heartbeat file stops growing.
	time.Sleep(300 * time.Millisecond)
	st1, err := os.Stat(heartbeat)
	if err != nil {
		t.Fatalf("grandchild never heartbeated (tree spawn broken?): %v; out=%q", err, out)
	}
	time.Sleep(500 * time.Millisecond)
	st2, err := os.Stat(heartbeat)
	if err != nil {
		t.Fatal(err)
	}
	if st2.Size() != st1.Size() {
		t.Errorf("heartbeat grew %d -> %d after timeout kill: grandchild survived", st1.Size(), st2.Size())
	}
}

func TestRunLimitedContextCancel(t *testing.T) {
	t.Setenv("RUNLIMITED_HELPER", "sleep")
	name, args := helperCmd("sleep")
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(200 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	_, err := RunLimited(ctx, name, args, "", 30*time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("cancellation not prompt")
	}
}
