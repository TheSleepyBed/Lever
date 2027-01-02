package daemon

// DSH supervisor: auto-launch DeepSeek Harness at daemon startup
// (instead of lazy first-task start), health-check via ACP
// initialize, bounded crash restarts with backoff, graceful
// shutdown, stderr to data/logs/dsh.log, state visible in the
// system page. When dsh is missing the state is not_found with
// an install hint — never a pretend "running". When the user
// declines the download, mode is "direct" (llm nodes use the
// built-in provider; sub-agents unavailable) and labelled so.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"lever/internal/agent/acp"
	"lever/internal/infrastructure/config"
	"lever/internal/infrastructure/jsonstore"
	"lever/internal/observability/obs"
)

// dshProcess is the slice of acp.Client the supervisor drives;
// tests substitute a fake.
type dshProcess interface {
	Start(ctx context.Context) error
	Running() bool
	PID() int
	Done() <-chan struct{}
	Close() error
}

// DSHSettings is the user's auto-start choice, download-decline
// decision and manual path. Since the settings unification (A1)
// these persist to config.toml (dsh.auto_start /
// dsh.declined_download / dsh.path) when the config source path
// is known; data/dsh-settings.json remains only as the legacy
// fallback for partial assemblies/tests without a config file.
type DSHSettings struct {
	AutoStart *bool  `json:"auto_start,omitempty"`
	Declined  bool   `json:"declined_download,omitempty"`
	Path      string `json:"path,omitempty"` // manually entered dsh path; wins over auto-detection
}

func loadDSHSettings(dataDir string) DSHSettings {
	var s DSHSettings
	_ = jsonstore.Read(filepath.Join(dataDir, "dsh-settings.json"), &s)
	return s
}

// loadDSHSettingsFor prefers config.toml (single source of
// truth) when its path is known.
func loadDSHSettingsFor(cfg *config.Config, dataDir string) DSHSettings {
	if cfg != nil && cfg.SourcePath != "" {
		auto := cfg.DSH.AutoStart
		return DSHSettings{AutoStart: &auto, Declined: cfg.DSH.DeclinedDownload, Path: cfg.DSH.Path}
	}
	return loadDSHSettings(dataDir)
}

func (s *DSHSupervisor) saveSettings(settings DSHSettings) error {
	if s.cfg != nil && s.cfg.SourcePath != "" {
		auto := s.cfg.DSH.AutoStart
		if settings.AutoStart != nil {
			auto = *settings.AutoStart
		}
		if _, err := config.UpdateFile(s.cfg.SourcePath, map[string]any{
			"dsh.auto_start":        auto,
			"dsh.declined_download": settings.Declined,
			"dsh.path":              settings.Path,
		}); err != nil {
			return err
		}
		s.cfg.DSH.AutoStart = auto
		s.cfg.DSH.DeclinedDownload = settings.Declined
		s.cfg.DSH.Path = settings.Path
		return nil
	}
	return jsonstore.Write(filepath.Join(s.dataDir, "dsh-settings.json"), settings, jsonstore.Indented)
}

// Supervisor states.
const (
	DSHDisabled   = "disabled"   // auto-start off
	DSHNotFound   = "not_found"  // no dsh executable; see hint
	DSHStarting   = "starting"   // launching / initializing
	DSHRunning    = "running"    // ACP initialized (healthy)
	DSHRestarting = "restarting" // crashed, backoff before relaunch
	DSHFailed     = "failed"     // restarts exhausted / start error
	DSHStopped    = "stopped"    // not started yet / shut down
	DSHDirect     = "direct"     // user declined download: direct mode
	DSHDegraded   = "degraded"   // cordis.patch.yml write failed; not launched (R04-21)
)

// healthyRestartReset: a dsh that ran at least this long before
// crashing has proven healthy, so its crash-restart budget
// resets instead of accumulating over the daemon's lifetime
// until a late crash finds the budget already spent (R04-10).
// A var so tests can shrink it.
var healthyRestartReset = 60 * time.Second

// discoveryCacheTTL bounds how long Status reuses a discovery
// result instead of re-running it (R04-10). A var for tests.
var discoveryCacheTTL = 30 * time.Second

type DSHSupervisor struct {
	cfg     *config.Config
	dataDir string
	proc    dshProcess
	log     obs.Logger
	logPath string

	// Injectable for tests.
	discover func(explicit string) string
	version  func(ctx context.Context, path string) (string, error)
	backoff  func(restart int) time.Duration

	// lifecycleMu serializes Start/Stop/Relaunch transitions so
	// a relaunch can never overlap the previous loop (R04-10).
	// mu guards the fields below and is never held across
	// discovery, version checks or process start/stop.
	lifecycleMu sync.Mutex
	mu          sync.Mutex
	settings    DSHSettings
	manualPath  atomic.Value // string; read lock-free by discover
	state       string
	path        string
	ver         string
	restarts    int
	lastErr     string
	startedAt   time.Time
	cancel      context.CancelFunc
	done        chan struct{}
	// gen increments per Start; a loop whose gen is stale must
	// not write state (defence in depth behind Stop waiting
	// for the old loop to truly exit).
	gen int64
	// profileErr blocks launching while cordis.patch.yml could
	// not be written (R04-21); state reports degraded.
	profileErr string
	// Discovery cache for Status (discovery itself runs
	// outside mu; it shells out to package managers).
	discCache  string
	discAt     time.Time
	discCached bool
}

func NewDSHSupervisor(cfg *config.Config, dataDir string, proc dshProcess, logPath string, log obs.Logger) *DSHSupervisor {
	s := &DSHSupervisor{}
	*s = DSHSupervisor{
		cfg: cfg, dataDir: dataDir, proc: proc, logPath: logPath,
		log: obs.OrNop(log), state: DSHStopped,
		settings: loadDSHSettingsFor(cfg, dataDir),
		discover: func(explicit string) string {
			// Manually entered path wins over config + auto-detection.
			if mp, _ := s.manualPath.Load().(string); mp != "" {
				if p := acp.ResolveExplicit(mp); p != "" {
					return p
				}
			}
			if p := acp.DiscoverPath(explicit); p != "" {
				return p
			}
			// Wizard install location relative to the data dir
			// (data dir may not be ./data).
			for _, cand := range []string{
				filepath.Join(dataDir, "tools", "dsh", "node_modules", ".bin", "dsh"),
				filepath.Join(dataDir, "tools", "dsh", "node_modules", ".bin", "dsh.cmd"),
			} {
				if st, err := os.Stat(cand); err == nil && !st.IsDir() {
					if abs, err := filepath.Abs(cand); err == nil {
						return abs
					}
					return cand
				}
			}
			return ""
		},
		version: acp.Version,
		backoff: func(restart int) time.Duration {
			d := time.Second << min(restart, 4) // 2s,4s,8s,16s cap
			if d > 15*time.Second {
				d = 15 * time.Second
			}
			return d
		},
	}
	s.manualPath.Store(s.settings.Path)
	if sp, ok := proc.(interface{ SetPath(string) }); ok && s.settings.Path != "" {
		sp.SetPath(s.settings.Path)
	}
	if !s.AutoStart() {
		s.state = DSHDisabled
	} else if s.settings.Declined && s.discover(cfg.DSH.Path) == "" {
		s.state = DSHDirect
	}
	return s
}

// AutoStart resolves config default vs persisted user choice.
func (s *DSHSupervisor) AutoStart() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.autoStartLocked()
}

func (s *DSHSupervisor) autoStartLocked() bool {
	if s.settings.AutoStart != nil {
		return *s.settings.AutoStart
	}
	return s.cfg.DSH.AutoStart
}

func (s *DSHSupervisor) Declined() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings.Declined
}

// SetProfileError records (or clears, with "") a cordis.patch.yml
// write failure. While set, Start/Relaunch refuse to launch dsh
// and Status reports degraded with the error (R04-21) instead
// of a fake running/not_found.
func (s *DSHSupervisor) SetProfileError(msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.profileErr = msg
	if msg != "" {
		if s.state != DSHRunning {
			s.state = DSHDegraded
		}
		s.lastErr = msg
	} else if s.state == DSHDegraded {
		s.state = DSHStopped
		s.lastErr = ""
	}
}

// Start begins supervision (idempotent). Called once by the
// daemon entrypoint — deliberately NOT from OpenCore, so the
// collab-mcp child process never recursively launches dsh.
func (s *DSHSupervisor) Start(ctx context.Context) {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	s.startLocked(ctx)
}

// startLocked begins a new supervision loop. Caller holds
// lifecycleMu, which guarantees the previous loop has fully
// exited (Stop waits for it) before this one starts.
func (s *DSHSupervisor) startLocked(ctx context.Context) {
	s.mu.Lock()
	if s.cancel != nil {
		s.mu.Unlock()
		return
	}
	if !s.autoStartLocked() {
		s.state = DSHDisabled
		s.mu.Unlock()
		return
	}
	if s.profileErr != "" {
		s.state = DSHDegraded
		s.lastErr = s.profileErr
		s.mu.Unlock()
		return
	}
	s.gen++
	gen := s.gen
	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.done = make(chan struct{})
	done := s.done
	s.mu.Unlock()
	go func() {
		defer close(done)
		s.loop(runCtx, gen)
		// Allow a later Start (e.g. after wizard install) even
		// when this loop ended on its own (not_found/failed).
		s.mu.Lock()
		if s.done == done {
			s.cancel, s.done = nil, nil
		}
		s.mu.Unlock()
	}()
}

// Stop ends supervision and gracefully closes dsh. It waits
// for the loop to truly exit (R04-10): the old 8s cap returned
// while the loop could still be inside the 15s version check
// or 60s proc.Start, and an immediate Relaunch then ran two
// loops against one process. Cancelling the loop ctx aborts
// the version check and proc.Start, and closing the process
// unblocks a running wait, so the wait is bounded by those
// paths rather than by an arbitrary cap that breaks the
// no-overlap invariant.
func (s *DSHSupervisor) Stop() {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	s.stopLocked()
}

func (s *DSHSupervisor) stopLocked() {
	s.mu.Lock()
	cancel, done := s.cancel, s.done
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	_ = s.proc.Close()
	if done != nil {
		<-done
	}
	s.mu.Lock()
	if s.done == done {
		s.cancel, s.done = nil, nil
	}
	if s.state == DSHRunning || s.state == DSHStarting || s.state == DSHRestarting {
		s.state = DSHStopped
	}
	s.mu.Unlock()
}

// SetAutoStart persists the choice and applies it immediately:
// off stops dsh, on (re)starts supervision.
func (s *DSHSupervisor) SetAutoStart(ctx context.Context, on bool) error {
	s.mu.Lock()
	s.settings.AutoStart = &on
	if on {
		s.settings.Declined = false
	}
	settings := s.settings
	s.mu.Unlock()
	if err := s.saveSettings(settings); err != nil {
		return err
	}
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if on {
		s.mu.Lock()
		s.restarts, s.lastErr = 0, ""
		s.mu.Unlock()
		s.startLocked(ctx)
	} else {
		s.stopLocked()
		s.mu.Lock()
		s.state = DSHDisabled
		s.mu.Unlock()
	}
	return nil
}

// DeclineDownload records "no" to the download prompt: direct
// mode, labelled, no repeated nagging in the wizard.
func (s *DSHSupervisor) DeclineDownload() error {
	// Discovery shells out to package managers; never hold mu
	// across it (R04-10).
	found := s.cachedDiscovery() != ""
	s.mu.Lock()
	s.settings.Declined = true
	settings := s.settings
	if !found {
		s.state = DSHDirect
	}
	s.mu.Unlock()
	return s.saveSettings(settings)
}

// RestartAndWait restarts dsh so it reloads cordis.patch.yml
// (read only at dsh startup — a model/settings change that only
// rewrites the patch leaves the resident process advertising the
// old model catalog, and ACP then rejects the new model with
// "unknown model option") and waits until it is running again.
// Supervised mode goes through Relaunch so crash-restart
// accounting is untouched; an unsupervised but running process
// (auto-start off, lazily started by a task) is restarted in
// place without enabling supervision.
func (s *DSHSupervisor) RestartAndWait(ctx context.Context) error {
	s.mu.Lock()
	supervised := s.cancel != nil
	profileErr := s.profileErr
	s.mu.Unlock()
	if profileErr != "" {
		return fmt.Errorf("dsh profile 写入失败，处于 degraded 状态，未重启：%s", profileErr)
	}
	if !supervised {
		if !s.proc.Running() {
			return fmt.Errorf("dsh 未在运行，无需重启（下次启动会加载新配置）")
		}
		_ = s.proc.Close()
		return s.proc.Start(ctx)
	}
	s.Relaunch(context.Background())
	deadline := time.Now().Add(90 * time.Second)
	for {
		st := s.Status()
		switch st["state"] {
		case DSHRunning:
			return nil
		case DSHFailed, DSHNotFound, DSHDirect, DSHDisabled, DSHDegraded:
			return fmt.Errorf("dsh 重启后状态 %v：%v", st["state"], st["last_error"])
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("dsh 重启超时（状态 %v）", st["state"])
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Relaunch after a successful wizard install. Stop and Start
// run under one lifecycleMu hold, and Stop waits for the old
// loop to exit, so the new loop never overlaps it (R04-10).
func (s *DSHSupervisor) Relaunch(ctx context.Context) {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	s.mu.Lock()
	s.settings.Declined = false
	s.restarts, s.lastErr = 0, ""
	settings := s.settings
	running := s.cancel != nil
	s.discCached = false
	s.mu.Unlock()
	_ = s.saveSettings(settings)
	if running {
		s.stopLocked()
	}
	s.startLocked(ctx)
}

// setStateGen sets state for a supervision loop: a stale
// generation writes nothing and reports false so the loop
// exits instead of fighting its successor (R04-10).
func (s *DSHSupervisor) setStateGen(gen int64, state, lastErr string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gen != gen {
		return false
	}
	s.state = state
	if lastErr != "" {
		s.lastErr = lastErr
	}
	return true
}

func (s *DSHSupervisor) loop(ctx context.Context, gen int64) {
	path := s.discover(s.cfg.DSH.Path)
	s.mu.Lock()
	if s.gen != gen {
		s.mu.Unlock()
		return
	}
	s.path = path
	declined := s.settings.Declined
	s.mu.Unlock()
	if path == "" {
		if declined {
			s.setStateGen(gen, DSHDirect, "")
		} else {
			s.setStateGen(gen, DSHNotFound, acp.InstallHint())
		}
		s.log.Warn("dsh_not_found", "hint", acp.InstallHint())
		return
	}
	// Health/version check before launch (bounded).
	vctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	ver, err := s.version(vctx, path)
	cancel()
	s.mu.Lock()
	if s.gen != gen {
		s.mu.Unlock()
		return
	}
	s.ver = ver
	s.mu.Unlock()
	if err != nil {
		if ctx.Err() != nil {
			s.setStateGen(gen, DSHStopped, "")
			return
		}
		s.setStateGen(gen, DSHFailed, fmt.Sprintf("dsh --version 失败：%v", err))
		s.log.Warn("dsh_version_failed", "err", err.Error())
		return
	}
	if ver != "" && ver != config.PinnedDSHVersion {
		s.log.Warn("dsh_version_mismatch", "found", ver, "pinned", config.PinnedDSHVersion)
		s.mu.Lock()
		if s.gen == gen {
			s.lastErr = fmt.Sprintf("dsh 版本 %s 与固定验证版 %s 不一致，可能不兼容", ver, config.PinnedDSHVersion)
		}
		s.mu.Unlock()
	}
	for {
		if !s.setStateGen(gen, DSHStarting, "") {
			return
		}
		startCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		err := s.proc.Start(startCtx)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				s.setStateGen(gen, DSHStopped, "")
				return
			}
			s.mu.Lock()
			if s.gen != gen {
				s.mu.Unlock()
				return
			}
			s.restarts++
			n := s.restarts
			s.mu.Unlock()
			s.log.Warn("dsh_start_failed", "err", err.Error(), "restart", n)
			if n > s.cfg.DSH.MaxRestarts {
				s.setStateGen(gen, DSHFailed, fmt.Sprintf("dsh 启动失败（已重试 %d 次）：%v；日志 %s", n-1, err, s.logPath))
				return
			}
			s.setStateGen(gen, DSHRestarting, err.Error())
			if !sleepCtx(ctx, s.backoff(n)) {
				s.setStateGen(gen, DSHStopped, "")
				return
			}
			continue
		}
		runStart := time.Now()
		s.mu.Lock()
		if s.gen != gen {
			s.mu.Unlock()
			return
		}
		s.state = DSHRunning
		s.startedAt = runStart
		s.mu.Unlock()
		s.log.Info("dsh_running", "path", path, "version", ver, "pid", s.proc.PID())
		select {
		case <-ctx.Done():
			_ = s.proc.Close()
			s.setStateGen(gen, DSHStopped, "")
			return
		case <-s.proc.Done():
		}
		if ctx.Err() != nil {
			s.setStateGen(gen, DSHStopped, "")
			return
		}
		s.mu.Lock()
		if s.gen != gen {
			s.mu.Unlock()
			return
		}
		// A long healthy run earns the restart budget back
		// (R04-10); only rapid crash loops exhaust it.
		if time.Since(runStart) >= healthyRestartReset {
			s.restarts = 0
		}
		s.restarts++
		n := s.restarts
		s.mu.Unlock()
		s.log.Warn("dsh_crashed", "restart", n, "log", s.logPath)
		if n > s.cfg.DSH.MaxRestarts {
			s.setStateGen(gen, DSHFailed, fmt.Sprintf("dsh 反复崩溃（已重启 %d 次），停止自动拉起；日志 %s", n-1, s.logPath))
			return
		}
		s.setStateGen(gen, DSHRestarting, "dsh 进程退出，自动重启中")
		if !sleepCtx(ctx, s.backoff(n)) {
			s.setStateGen(gen, DSHStopped, "")
			return
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// DiscoveredPath is the effective dsh path (manual > config >
// auto-detection), "" when not found anywhere.
func (s *DSHSupervisor) DiscoveredPath() string {
	return s.discover(s.cfg.DSH.Path)
}

// ManualPath returns the persisted manually entered path.
func (s *DSHSupervisor) ManualPath() string {
	v, _ := s.manualPath.Load().(string)
	return v
}

// SetManualPath validates + persists a manually entered dsh
// path (empty clears it), applies it to the ACP client, and
// relaunches supervision so it takes effect immediately.
// Returns the resolved path and its --version output.
func (s *DSHSupervisor) SetManualPath(ctx context.Context, raw string) (string, string, error) {
	raw = strings.TrimSpace(raw)
	resolved, ver := "", ""
	if raw != "" {
		resolved = acp.ResolveExplicit(raw)
		if resolved == "" {
			return "", "", fmt.Errorf("路径不存在或不是 dsh 可执行文件：%s（可填 dsh.cmd/dsh.exe 完整路径、所在目录，或命令名）", raw)
		}
		vctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		v, err := s.version(vctx, resolved)
		cancel()
		if err != nil {
			return "", "", fmt.Errorf("该路径 --version 验证失败：%v", err)
		}
		ver = v
	}
	s.mu.Lock()
	s.settings.Path = raw
	if raw != "" {
		s.settings.Declined = false
	}
	s.path, s.ver, s.restarts, s.lastErr = resolved, ver, 0, ""
	s.discCached = false
	settings := s.settings
	s.mu.Unlock()
	s.manualPath.Store(raw)
	if err := s.saveSettings(settings); err != nil {
		return "", "", err
	}
	if sp, ok := s.proc.(interface{ SetPath(string) }); ok {
		sp.SetPath(raw)
	}
	s.Relaunch(context.Background())
	return resolved, ver, nil
}

// cachedDiscovery resolves the dsh path WITHOUT holding mu
// across discovery (it shells out to npm/pnpm/yarn, R04-10)
// and caches the result for discoveryCacheTTL so Status polls
// do not re-run it. Relaunch/SetManualPath invalidate.
func (s *DSHSupervisor) cachedDiscovery() string {
	s.mu.Lock()
	if s.discCached && time.Since(s.discAt) < discoveryCacheTTL {
		path := s.discCache
		s.mu.Unlock()
		return path
	}
	s.mu.Unlock()
	path := s.discover(s.cfg.DSH.Path)
	s.mu.Lock()
	s.discCache, s.discAt, s.discCached = path, time.Now(), true
	s.mu.Unlock()
	return path
}

// Status is the UI/system-page view. No secrets. Discovery
// runs outside mu (cached); the rest is a locked snapshot.
func (s *DSHSupervisor) Status() map[string]any {
	s.mu.Lock()
	state, path, ver := s.state, s.path, s.ver
	restarts, lastErr, startedAt := s.restarts, s.lastErr, s.startedAt
	declined, manualPath := s.settings.Declined, s.settings.Path
	autoStart, profileErr := s.autoStartLocked(), s.profileErr
	s.mu.Unlock()
	if path == "" {
		path = s.cachedDiscovery()
	}
	mode := "subagent"
	if state == DSHDirect || (path == "" && declined) {
		mode = "direct"
	}
	out := map[string]any{
		"state":          state,
		"mode":           mode, // subagent | direct（降级直连）
		"auto_start":     autoStart,
		"found":          path != "",
		"path":           path,
		"version":        ver,
		"version_pin":    config.PinnedDSHVersion,
		"pid":            s.proc.PID(),
		"running":        s.proc.Running(),
		"restarts":       restarts,
		"max_restarts":   s.cfg.DSH.MaxRestarts,
		"last_error":     lastErr,
		"log_path":       s.logPath,
		"declined":       declined,
		"manual_path":    manualPath,
		"degraded":       profileErr != "",
		"profile_error":  profileErr,
		"searched":       acp.SearchedLocations(),
		"install_hint":   installHint(path),
		"install_target": filepath.Join(s.dataDir, "tools", "dsh"),
	}
	if !startedAt.IsZero() && state == DSHRunning {
		out["started_at"] = startedAt.Format(time.RFC3339)
		out["uptime_s"] = int64(time.Since(startedAt).Seconds())
	}
	if mode == "direct" {
		out["mode_label"] = "降级直连模式：llm 节点直连模型，子 agent / dispatch 不可用"
	}
	if profileErr != "" {
		out["mode_label"] = "dsh profile 写入失败（degraded），未拉起 dsh：" + profileErr
	}
	return out
}

// installHint is only meaningful when dsh was not found; reporting
// "未找到 DeepSeek Harness" alongside found=true misleads API clients.
func installHint(path string) string {
	if path != "" {
		return ""
	}
	return acp.InstallHint()
}
