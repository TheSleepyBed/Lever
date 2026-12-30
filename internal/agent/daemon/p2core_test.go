package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lever/internal/infrastructure/config"
)

func p2Cfg() *config.Config {
	cfg := config.Default()
	cfg.Model.BaseURL = "https://ai.example.xyz/v1"
	cfg.Model.Name = "qwen-x"
	return cfg
}

var userMount = MCPMount{Name: "user1", Command: "/opt/user-mcp", Args: []string{"--serve"}}

// Regression R04-11: a caller that does not own the user MCP
// set (collab-mcp child via OpenCore, fresh daemon) regenerating
// cordis.patch.yml must not erase user mounts; only an explicit
// set (SyncMCPMounts, including empty) replaces them.
func TestWriteDSHProfilePreservesUserMountsOnNilExtra(t *testing.T) {
	dataDir := t.TempDir()
	cfg := p2Cfg()
	patch, err := WriteDSHProfile(cfg, dataDir,
		CollabMount{Command: "/opt/agent", Args: []string{"collab-mcp"}}, userMount)
	if err != nil {
		t.Fatal(err)
	}
	// Collab-child style rewrite: no extra mounts passed.
	if _, err := WriteDSHProfile(cfg, dataDir,
		CollabMount{Command: "/opt/agent", Args: []string{"collab-mcp"}}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(patch)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "id: mcp-user1") ||
		!strings.Contains(string(raw), "/opt/user-mcp") {
		t.Fatalf("nil-extra rewrite erased user mount (R04-11):\n%s", raw)
	}
	if n := strings.Count(string(raw), "id: mcp-collaboration"); n != 1 {
		t.Fatalf("collaboration inserts = %d, want exactly 1:\n%s", n, raw)
	}
	// Explicit empty set clears user mounts, keeps collaboration.
	if _, err := WriteDSHProfile(cfg, dataDir,
		CollabMount{Command: "/opt/agent"}, []MCPMount{}...); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(patch)
	if strings.Contains(string(raw), "mcp-user1") {
		t.Fatalf("explicit empty set did not clear user mount:\n%s", raw)
	}
	if !strings.Contains(string(raw), "id: mcp-collaboration") {
		t.Fatalf("collaboration mount lost:\n%s", raw)
	}
}

// Regression R04-11 through the real entry: OpenCore (daemon and
// collab-mcp child alike) must preserve mounts synced earlier,
// and SyncMCPMounts(nil) must clear them.
func TestOpenCorePreservesAndSyncClearsUserMounts(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	cfg := p2Cfg()
	cfg.DSH.Path = "/nonexistent/dsh-binary-xyz"
	if _, err := WriteDSHProfile(cfg, dataDir, CollabMount{Command: "/opt/agent"}, userMount); err != nil {
		t.Fatal(err)
	}
	core, err := OpenCore(cfg, dataDir, filepath.Join(dir, "ws"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	raw, err := os.ReadFile(core.DSHPatch)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "id: mcp-user1") {
		t.Fatalf("OpenCore erased user mount (R04-11):\n%s", raw)
	}
	if _, err := core.SyncMCPMounts(nil); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(core.DSHPatch)
	if strings.Contains(string(raw), "mcp-user1") {
		t.Fatalf("SyncMCPMounts(nil) did not clear user mount:\n%s", raw)
	}
}

// Regression R04-13: concurrent profile writes are serialized
// and atomic — a reader always sees a complete old or new
// patch, and no temp files are left behind.
func TestWriteDSHProfileAtomicConcurrent(t *testing.T) {
	dataDir := t.TempDir()
	patch, err := WriteDSHProfile(p2Cfg(), dataDir, CollabMount{Command: "/opt/agent"}, userMount)
	if err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 64)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				cfg := p2Cfg()
				if (g+i)%2 == 0 {
					cfg.Model.Name = "qwen-y"
				}
				if _, err := WriteDSHProfile(cfg, dataDir,
					CollabMount{Command: "/opt/agent"}, userMount); err != nil {
					errs <- err
					return
				}
				raw, err := os.ReadFile(patch)
				if err != nil {
					errs <- err
					return
				}
				s := string(raw)
				if !strings.Contains(s, "agent-default-model") ||
					!strings.Contains(s, "id: mcp-user1") ||
					!strings.HasSuffix(s, "\n") {
					errs <- &os.PathError{Op: "torn patch read", Path: patch}
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Dir(patch))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("temp file left behind: %s", e.Name())
		}
	}
}

// Regression R04-13: hot-refresh entry points race-free under
// concurrent use (meaningful with -race; also exercises the
// lock ordering core.mu -> supervisor/acp).
func TestCoreConcurrentHotRefresh(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	dir := t.TempDir()
	cfg := p2Cfg()
	cfg.DSH.Path = "/nonexistent/dsh-binary-xyz"
	core, err := OpenCore(cfg, filepath.Join(dir, "data"), filepath.Join(dir, "ws"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	baseURL, model := cfg.Model.BaseURL, cfg.Model.Name
	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				switch g % 3 {
				case 0:
					_, _ = core.SyncMCPMounts([]MCPMount{userMount})
				case 1:
					_ = core.UpdateModel(baseURL, model, "")
				case 2:
					_ = core.ExtraMCPMounts()
					_ = core.Status()
				}
			}
		}(g)
	}
	wg.Wait()
}

// Regression R04-10: Relaunch must wait for the old loop to
// truly exit (here: stuck in the version check past ctx
// cancellation) instead of running two loops in parallel.
func TestSupervisorRelaunchWaitsOldLoopExit(t *testing.T) {
	proc := &fakeProc{}
	s := testSupervisor(t, proc, true)
	var calls, inVersion, maxInVersion atomic.Int32
	entered := make(chan struct{})
	s.version = func(ctx context.Context, path string) (string, error) {
		n := inVersion.Add(1)
		for {
			m := maxInVersion.Load()
			if n <= m || maxInVersion.CompareAndSwap(m, n) {
				break
			}
		}
		defer inVersion.Add(-1)
		if calls.Add(1) == 1 {
			close(entered)
			<-ctx.Done() // old loop: version check outlives Stop's old 8s cap shape
			time.Sleep(300 * time.Millisecond)
			return "", ctx.Err()
		}
		return config.PinnedDSHVersion, nil
	}
	s.Start(context.Background())
	<-entered
	relaunched := make(chan struct{})
	go func() {
		s.Relaunch(context.Background())
		close(relaunched)
	}()
	select {
	case <-relaunched:
		t.Fatal("Relaunch returned while old loop still in version check (R04-10)")
	case <-time.After(120 * time.Millisecond):
	}
	if calls.Load() != 1 {
		t.Fatalf("second loop started before old exited: version calls = %d", calls.Load())
	}
	select {
	case <-relaunched:
	case <-time.After(5 * time.Second):
		t.Fatal("Relaunch never completed after old loop exited")
	}
	waitState(t, s, DSHRunning)
	if maxInVersion.Load() != 1 {
		t.Fatalf("loops overlapped: max concurrent version checks = %d", maxInVersion.Load())
	}
	s.Stop()
}

// crashAfterProc crashes after a per-start delay (negative =
// stays up).
type crashAfterProc struct {
	mu      sync.Mutex
	starts  int
	delays  []time.Duration
	done    chan struct{}
	once    *sync.Once
	running bool
}

func (p *crashAfterProc) Start(ctx context.Context) error {
	p.mu.Lock()
	p.starts++
	n := p.starts
	p.done = make(chan struct{})
	p.once = &sync.Once{}
	p.running = true
	done, once := p.done, p.once
	delay := time.Duration(-1)
	if n-1 < len(p.delays) {
		delay = p.delays[n-1]
	}
	p.mu.Unlock()
	if delay >= 0 {
		go func() {
			time.Sleep(delay)
			once.Do(func() { close(done) })
		}()
	}
	return nil
}
func (p *crashAfterProc) Running() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.running }
func (p *crashAfterProc) PID() int {
	if p.Running() {
		return 4242
	}
	return 0
}
func (p *crashAfterProc) Done() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.done
}
func (p *crashAfterProc) Close() error {
	p.mu.Lock()
	done, once := p.done, p.once
	p.running = false
	p.mu.Unlock()
	if done != nil {
		once.Do(func() { close(done) })
	}
	return nil
}
func (p *crashAfterProc) startCount() int { p.mu.Lock(); defer p.mu.Unlock(); return p.starts }

// Regression R04-10: restarts accumulated over a healthy run
// must reset, or a crash after hours of health finds the
// budget already spent and dsh is never relaunched.
func TestSupervisorRestartsResetAfterHealthyRun(t *testing.T) {
	old := healthyRestartReset
	healthyRestartReset = 150 * time.Millisecond
	defer func() { healthyRestartReset = old }()

	proc := &crashAfterProc{delays: []time.Duration{
		10 * time.Millisecond,  // rapid crash: restarts=1
		300 * time.Millisecond, // healthy run, then crash: reset -> restarts=1
		-1,                     // stays up
	}}
	cfg := config.Default()
	cfg.DSH.MaxRestarts = 1
	s := NewDSHSupervisor(cfg, t.TempDir(), proc, "dsh.log", nil)
	s.backoff = func(int) time.Duration { return 10 * time.Millisecond }
	s.discover = func(string) string { return "/fake/dsh" }
	s.version = func(context.Context, string) (string, error) {
		return config.PinnedDSHVersion, nil
	}
	s.Start(context.Background())
	deadline := time.Now().Add(5 * time.Second)
	for proc.startCount() < 3 && time.Now().Before(deadline) {
		if s.Status()["state"] == DSHFailed {
			t.Fatalf("gave up despite healthy run (R04-10): %+v", s.Status())
		}
		time.Sleep(10 * time.Millisecond)
	}
	waitState(t, s, DSHRunning)
	if proc.startCount() != 3 {
		t.Fatalf("starts = %d, want 3", proc.startCount())
	}
	if got := s.Status()["restarts"]; got != 1 {
		t.Fatalf("restarts = %v, want 1 after healthy reset", got)
	}
	s.Stop()
}

// Regression R04-10: Status discovery runs outside mu and is
// cached, so a slow package-manager query cannot freeze every
// other supervisor operation.
func TestSupervisorStatusDiscoveryOutsideLockAndCached(t *testing.T) {
	proc := &fakeProc{}
	s := testSupervisor(t, proc, false)
	var calls atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	s.discover = func(string) string {
		calls.Add(1)
		once.Do(func() { close(entered) })
		<-release
		return ""
	}
	done := make(chan map[string]any, 1)
	go func() { done <- s.Status() }()
	<-entered
	if !s.mu.TryLock() {
		t.Fatal("Status holds mu across discovery (R04-10)")
	}
	s.mu.Unlock()
	close(release)
	<-done
	_ = s.Status()
	if calls.Load() != 1 {
		t.Fatalf("discovery calls = %d, want 1 (cached)", calls.Load())
	}
}

// Regression R04-21 (supervisor): a profile error blocks
// launching and reports degraded; clearing it re-enables Start.
func TestSupervisorDegradedBlocksLaunch(t *testing.T) {
	proc := &fakeProc{}
	s := testSupervisor(t, proc, true)
	s.SetProfileError("write cordis.patch.yml: read-only")
	s.Start(context.Background())
	st := s.Status()
	if st["state"] != DSHDegraded || st["degraded"] != true ||
		!strings.Contains(st["profile_error"].(string), "read-only") {
		t.Fatalf("degraded status = %+v", st)
	}
	if proc.startCount() != 0 {
		t.Fatalf("dsh launched despite profile error: starts = %d", proc.startCount())
	}
	s.SetProfileError("")
	s.Start(context.Background())
	waitState(t, s, DSHRunning)
	s.Stop()
}

// Regression R04-21 (core): OpenCore with an unwritable dsh
// home must surface degraded in Status and StartDSH must not
// launch; a later successful profile write clears it.
func TestOpenCoreProfileFailureDegraded(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	dir := t.TempDir()
	homeFile := filepath.Join(dir, "dsh-home-is-a-file")
	if err := os.WriteFile(homeFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := p2Cfg()
	cfg.DSH.Path = "/nonexistent/dsh-binary-xyz"
	cfg.DSH.Home = homeFile
	core, err := OpenCore(cfg, filepath.Join(dir, "data"), filepath.Join(dir, "ws"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	st := core.Status()
	if st["degraded"] != true || st["dsh_profile_error"] == "" {
		t.Fatalf("core status not degraded: %+v", st)
	}
	core.StartDSH(context.Background())
	if got := core.DSH.Status()["state"]; got != DSHDegraded {
		t.Fatalf("dsh state = %v, want degraded (not launched)", got)
	}
	if core.ACP.Running() {
		t.Fatal("ACP running despite profile failure")
	}
	// Fix the home; a settings save rewrites the profile and
	// clears degraded.
	if err := os.Remove(homeFile); err != nil {
		t.Fatal(err)
	}
	if err := core.UpdateModel(cfg.Model.BaseURL, cfg.Model.Name, ""); err != nil {
		t.Fatal(err)
	}
	if st := core.Status(); st["degraded"] != false || st["dsh_profile_error"] != "" {
		t.Fatalf("degraded not cleared after successful write: %+v", st)
	}
}
