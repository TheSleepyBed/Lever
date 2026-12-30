package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"lever/internal/infrastructure/config"
)

// fakeProc is a scriptable dshProcess.
type fakeProc struct {
	mu       sync.Mutex
	starts   int
	failNext int  // Start fails this many times
	crash    bool // exit immediately after successful start
	running  bool
	done     chan struct{}
	closed   int
}

func (f *fakeProc) Start(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts++
	if f.failNext > 0 {
		f.failNext--
		return errors.New("boom")
	}
	f.running = true
	f.done = make(chan struct{})
	if f.crash {
		f.running = false
		close(f.done)
	}
	return nil
}
func (f *fakeProc) Running() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.running }
func (f *fakeProc) PID() int {
	if f.Running() {
		return 4242
	}
	return 0
}
func (f *fakeProc) Done() <-chan struct{} { f.mu.Lock(); defer f.mu.Unlock(); return f.done }
func (f *fakeProc) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed++
	if f.running {
		f.running = false
		close(f.done)
	}
	return nil
}
func (f *fakeProc) startCount() int { f.mu.Lock(); defer f.mu.Unlock(); return f.starts }

func testSupervisor(t *testing.T, proc *fakeProc, found bool) *DSHSupervisor {
	t.Helper()
	cfg := config.Default()
	cfg.DSH.MaxRestarts = 2
	s := NewDSHSupervisor(cfg, t.TempDir(), proc, "dsh.log", nil)
	s.backoff = func(int) time.Duration { return 10 * time.Millisecond }
	if found {
		s.discover = func(string) string { return "/fake/dsh" }
		s.version = func(context.Context, string) (string, error) {
			return config.PinnedDSHVersion, nil
		}
	} else {
		s.discover = func(string) string { return "" }
	}
	return s
}

func waitState(t *testing.T, s *DSHSupervisor, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s.Status()["state"] == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("state = %v, want %s (status %+v)", s.Status()["state"], want, s.Status())
}

func TestSupervisorAutoLaunchAndStop(t *testing.T) {
	proc := &fakeProc{}
	s := testSupervisor(t, proc, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.Start(ctx)
	waitState(t, s, DSHRunning)
	if proc.startCount() != 1 {
		t.Fatalf("starts = %d", proc.startCount())
	}
	if s.Status()["pid"] != 4242 || s.Status()["mode"] != "subagent" {
		t.Fatalf("status %+v", s.Status())
	}
	s.Stop()
	if s.Status()["state"] != DSHStopped {
		t.Fatalf("after stop state = %v", s.Status()["state"])
	}
}

func TestSupervisorNotFoundHintAndDeclineDirect(t *testing.T) {
	proc := &fakeProc{}
	s := testSupervisor(t, proc, false)
	s.Start(context.Background())
	waitState(t, s, DSHNotFound)
	st := s.Status()
	if st["found"] != false || !strings.Contains(st["install_hint"].(string), "data/tools/dsh") {
		t.Fatalf("status %+v", st)
	}
	if err := s.DeclineDownload(); err != nil {
		t.Fatal(err)
	}
	st = s.Status()
	if st["state"] != DSHDirect || st["mode"] != "direct" || st["mode_label"] == nil {
		t.Fatalf("declined status %+v", st)
	}
	// Persisted across supervisor instances.
	s2 := NewDSHSupervisor(s.cfg, s.dataDir, proc, "dsh.log", nil)
	if !s2.Declined() {
		t.Fatal("decline not persisted")
	}
}

func TestSupervisorBoundedCrashRestart(t *testing.T) {
	proc := &fakeProc{crash: true}
	s := testSupervisor(t, proc, true) // maxRestarts=2
	s.Start(context.Background())
	waitState(t, s, DSHFailed)
	// initial + 2 restarts = 3 starts, then gives up.
	if proc.startCount() != 3 {
		t.Fatalf("starts = %d, want 3", proc.startCount())
	}
	if !strings.Contains(s.Status()["last_error"].(string), "反复崩溃") {
		t.Fatalf("last_error %v", s.Status()["last_error"])
	}
}

func TestSupervisorStartFailureRetries(t *testing.T) {
	proc := &fakeProc{failNext: 1}
	s := testSupervisor(t, proc, true)
	s.Start(context.Background())
	waitState(t, s, DSHRunning)
	if proc.startCount() != 2 {
		t.Fatalf("starts = %d, want 2", proc.startCount())
	}
	s.Stop()
}

func TestSupervisorAutoStartTogglePersists(t *testing.T) {
	proc := &fakeProc{}
	s := testSupervisor(t, proc, true)
	if err := s.SetAutoStart(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if s.Status()["state"] != DSHDisabled || proc.startCount() != 0 {
		t.Fatalf("disabled status %+v starts %d", s.Status(), proc.startCount())
	}
	s2 := NewDSHSupervisor(s.cfg, s.dataDir, proc, "dsh.log", nil)
	if s2.AutoStart() {
		t.Fatal("auto_start=false not persisted")
	}
	if err := s.SetAutoStart(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	waitState(t, s, DSHRunning)
	s.Stop()
}

func TestVerifyIntegrity(t *testing.T) {
	// sha512 of empty input, base64 — known vector.
	empty := "sha512-z4PhNX7vuL3xVChQ1m2AB9Yg5AULVxXcg/SpIdNs6c5H0NE8XYXysP+DGNKHfuwvY7kxvUdBeoGlODJ6+SfaPg=="
	if err := verifyIntegrity([]byte{}, empty); err != nil {
		t.Fatal(err)
	}
	if err := verifyIntegrity([]byte("tampered"), empty); err == nil {
		t.Fatal("tampered tarball must be rejected")
	}
	if err := verifyIntegrity([]byte{}, "sha1-abc"); err == nil {
		t.Fatal("non-sha512 integrity must be rejected")
	}
}

func TestNodeVersionOK(t *testing.T) {
	for v, want := range map[string]bool{
		"v24.22.3": true, "v24.22.1": false, "v24.23.0": true,
		"v25.0.0": false, "v26.13.1": true, "v26.0.0": false,
		"v27.0.0": true, "v20.11.0": false, "": false,
	} {
		if got := nodeVersionOK(v); got != want {
			t.Errorf("nodeVersionOK(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestEnvReportAndFix(t *testing.T) {
	// Isolate discovery: no dsh on PATH or under HOME, so the
	// report must say missing (auto-detection now searches
	// package-manager locations and would find a real install).
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DSH.Path = "/nonexistent/dsh-xyz"
	core, err := OpenCore(cfg, filepath.Join(dir, "data"), filepath.Join(dir, "ws"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	items := core.EnvReport(context.Background())
	ids := map[string]EnvItem{}
	for _, it := range items {
		ids[it.ID] = it
	}
	for _, id := range []string{"dsh", "node", "browser", "dirs", "dsh_profile"} {
		if _, ok := ids[id]; !ok {
			t.Fatalf("missing env item %s in %+v", id, items)
		}
	}
	if ids["dsh"].Status != "missing" || !ids["dsh"].Fixable {
		t.Fatalf("dsh item %+v", ids["dsh"])
	}
	if ids["dirs"].Status != "ok" || ids["dsh_profile"].Status != "ok" {
		t.Fatalf("dirs/profile %+v %+v", ids["dirs"], ids["dsh_profile"])
	}
	if _, err := core.EnvFix(context.Background(), "dirs"); err != nil {
		t.Fatal(err)
	}
	if _, err := core.EnvFix(context.Background(), "dsh"); err == nil {
		t.Fatal("dsh fix without confirm must fail")
	}
	// Log file created under data/logs.
	if _, err := os.Stat(filepath.Join(dir, "data", "logs", "dsh.log")); err != nil {
		t.Fatalf("dsh.log missing: %v", err)
	}
}

func TestManualPathValidatePersistPriority(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "dsh")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho x\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	dataDir := t.TempDir()
	proc := &fakeProc{}
	s := NewDSHSupervisor(cfg, dataDir, proc, "dsh.log", nil)
	s.version = func(context.Context, string) (string, error) {
		return config.PinnedDSHVersion, nil
	}
	// Invalid path rejected, nothing persisted.
	if _, _, err := s.SetManualPath(context.Background(), filepath.Join(dir, "nope")); err == nil {
		t.Fatal("invalid manual path accepted")
	}
	// Directory form resolves to the binary inside.
	resolved, ver, err := s.SetManualPath(context.Background(), dir)
	if err != nil || resolved != bin || ver != config.PinnedDSHVersion {
		t.Fatalf("resolved=%q ver=%q err=%v", resolved, ver, err)
	}
	if s.DiscoveredPath() != bin {
		t.Fatalf("manual path not prioritised: %q", s.DiscoveredPath())
	}
	// Persisted across supervisor recreation.
	s2 := NewDSHSupervisor(cfg, dataDir, &fakeProc{}, "dsh.log", nil)
	if s2.ManualPath() != dir || s2.DiscoveredPath() != bin {
		t.Fatalf("not persisted: manual=%q discovered=%q", s2.ManualPath(), s2.DiscoveredPath())
	}
	if st := s2.Status(); st["manual_path"] != dir || st["found"] != true {
		t.Fatalf("status %+v", st)
	}
	// Clearing restores auto-detection.
	if _, _, err := s2.SetManualPath(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if s2.ManualPath() != "" {
		t.Fatalf("manual path not cleared: %q", s2.ManualPath())
	}
	s.Stop()
	s2.Stop()
}
