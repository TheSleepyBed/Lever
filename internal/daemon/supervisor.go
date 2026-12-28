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
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"lever/internal/acp"
	"lever/internal/config"
	"lever/internal/obs"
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

// DSHSettings persists the user's auto-start choice and the
// download-decline decision across restarts (data/dsh-settings.json).
type DSHSettings struct {
	AutoStart *bool  `json:"auto_start,omitempty"`
	Declined  bool   `json:"declined_download,omitempty"`
	Path      string `json:"path,omitempty"` // manually entered dsh path; wins over auto-detection
}

func loadDSHSettings(dataDir string) DSHSettings {
	var s DSHSettings
	raw, err := os.ReadFile(filepath.Join(dataDir, "dsh-settings.json"))
	if err == nil {
		_ = json.Unmarshal(raw, &s)
	}
	return s
}

func saveDSHSettings(dataDir string, s DSHSettings) error {
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dataDir, "dsh-settings.json.tmp")
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dataDir, "dsh-settings.json"))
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
)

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

	mu         sync.Mutex
	settings   DSHSettings
	manualPath atomic.Value // string; read lock-free by discover (Status holds mu)
	state      string
	path       string
	ver        string
	restarts   int
	lastErr    string
	startedAt  time.Time
	cancel     context.CancelFunc
	done       chan struct{}
}

func NewDSHSupervisor(cfg *config.Config, dataDir string, proc dshProcess, logPath string, log obs.Logger) *DSHSupervisor {
	s := &DSHSupervisor{}
	*s = DSHSupervisor{
		cfg: cfg, dataDir: dataDir, proc: proc, logPath: logPath,
		log: obs.OrNop(log), state: DSHStopped,
		settings: loadDSHSettings(dataDir),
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
	if s.settings.AutoStart != nil {
		return *s.settings.AutoStart
	}
	return s.cfg.DSH.AutoStart
}

func (s *DSHSupervisor) Declined() bool { return s.settings.Declined }

// Start begins supervision (idempotent). Called once by the
// daemon entrypoint — deliberately NOT from OpenCore, so the
// collab-mcp child process never recursively launches dsh.
func (s *DSHSupervisor) Start(ctx context.Context) {
	s.mu.Lock()
	if s.cancel != nil {
		s.mu.Unlock()
		return
	}
	if !s.AutoStart() {
		s.state = DSHDisabled
		s.mu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.done = make(chan struct{})
	done := s.done
	s.mu.Unlock()
	go func() {
		defer close(done)
		s.loop(runCtx)
		// Allow a later Start (e.g. after wizard install) even
		// when this loop ended on its own (not_found/failed).
		s.mu.Lock()
		if s.done == done {
			s.cancel, s.done = nil, nil
		}
		s.mu.Unlock()
	}()
}

// Stop ends supervision and gracefully closes dsh.
func (s *DSHSupervisor) Stop() {
	s.mu.Lock()
	cancel, done := s.cancel, s.done
	s.cancel, s.done = nil, nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
		if done != nil {
			select {
			case <-done:
			case <-time.After(8 * time.Second):
			}
		}
	}
	_ = s.proc.Close()
	s.mu.Lock()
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
	if err := saveDSHSettings(s.dataDir, settings); err != nil {
		return err
	}
	if on {
		s.mu.Lock()
		s.restarts, s.lastErr = 0, ""
		s.mu.Unlock()
		s.Start(ctx)
	} else {
		s.Stop()
		s.mu.Lock()
		s.state = DSHDisabled
		s.mu.Unlock()
	}
	return nil
}

// DeclineDownload records "no" to the download prompt: direct
// mode, labelled, no repeated nagging in the wizard.
func (s *DSHSupervisor) DeclineDownload() error {
	s.mu.Lock()
	s.settings.Declined = true
	settings := s.settings
	if s.discover(s.cfg.DSH.Path) == "" {
		s.state = DSHDirect
	}
	s.mu.Unlock()
	return saveDSHSettings(s.dataDir, settings)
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
	s.mu.Unlock()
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
		case DSHFailed, DSHNotFound, DSHDirect, DSHDisabled:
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

// Relaunch after a successful wizard install.
func (s *DSHSupervisor) Relaunch(ctx context.Context) {
	s.mu.Lock()
	s.settings.Declined = false
	s.restarts, s.lastErr = 0, ""
	settings := s.settings
	running := s.cancel != nil
	s.mu.Unlock()
	_ = saveDSHSettings(s.dataDir, settings)
	if running {
		s.Stop()
	}
	s.Start(ctx)
}

func (s *DSHSupervisor) setState(state, lastErr string) {
	s.mu.Lock()
	s.state = state
	if lastErr != "" {
		s.lastErr = lastErr
	}
	s.mu.Unlock()
}

func (s *DSHSupervisor) loop(ctx context.Context) {
	path := s.discover(s.cfg.DSH.Path)
	s.mu.Lock()
	s.path = path
	s.mu.Unlock()
	if path == "" {
		if s.settings.Declined {
			s.setState(DSHDirect, "")
		} else {
			s.setState(DSHNotFound, acp.InstallHint())
		}
		s.log.Warn("dsh_not_found", "hint", acp.InstallHint())
		return
	}
	// Health/version check before launch (bounded).
	vctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	ver, err := s.version(vctx, path)
	cancel()
	s.mu.Lock()
	s.ver = ver
	s.mu.Unlock()
	if err != nil {
		s.setState(DSHFailed, fmt.Sprintf("dsh --version 失败：%v", err))
		s.log.Warn("dsh_version_failed", "err", err.Error())
		return
	}
	if ver != "" && ver != config.PinnedDSHVersion {
		s.log.Warn("dsh_version_mismatch", "found", ver, "pinned", config.PinnedDSHVersion)
		s.mu.Lock()
		s.lastErr = fmt.Sprintf("dsh 版本 %s 与固定验证版 %s 不一致，可能不兼容", ver, config.PinnedDSHVersion)
		s.mu.Unlock()
	}
	for {
		s.setState(DSHStarting, "")
		startCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		err := s.proc.Start(startCtx)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				s.setState(DSHStopped, "")
				return
			}
			s.mu.Lock()
			s.restarts++
			n := s.restarts
			s.mu.Unlock()
			s.log.Warn("dsh_start_failed", "err", err.Error(), "restart", n)
			if n > s.cfg.DSH.MaxRestarts {
				s.setState(DSHFailed, fmt.Sprintf("dsh 启动失败（已重试 %d 次）：%v；日志 %s", n-1, err, s.logPath))
				return
			}
			s.setState(DSHRestarting, err.Error())
			if !sleepCtx(ctx, s.backoff(n)) {
				s.setState(DSHStopped, "")
				return
			}
			continue
		}
		s.mu.Lock()
		s.state = DSHRunning
		s.startedAt = time.Now()
		s.mu.Unlock()
		s.log.Info("dsh_running", "path", path, "version", ver, "pid", s.proc.PID())
		select {
		case <-ctx.Done():
			_ = s.proc.Close()
			s.setState(DSHStopped, "")
			return
		case <-s.proc.Done():
		}
		if ctx.Err() != nil {
			s.setState(DSHStopped, "")
			return
		}
		s.mu.Lock()
		s.restarts++
		n := s.restarts
		s.mu.Unlock()
		s.log.Warn("dsh_crashed", "restart", n, "log", s.logPath)
		if n > s.cfg.DSH.MaxRestarts {
			s.setState(DSHFailed, fmt.Sprintf("dsh 反复崩溃（已重启 %d 次），停止自动拉起；日志 %s", n-1, s.logPath))
			return
		}
		s.setState(DSHRestarting, "dsh 进程退出，自动重启中")
		if !sleepCtx(ctx, s.backoff(n)) {
			s.setState(DSHStopped, "")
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
	settings := s.settings
	s.mu.Unlock()
	s.manualPath.Store(raw)
	if err := saveDSHSettings(s.dataDir, settings); err != nil {
		return "", "", err
	}
	if sp, ok := s.proc.(interface{ SetPath(string) }); ok {
		sp.SetPath(raw)
	}
	s.Relaunch(context.Background())
	return resolved, ver, nil
}

// Status is the UI/system-page view. No secrets.
func (s *DSHSupervisor) Status() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	path := s.path
	if path == "" {
		path = s.discover(s.cfg.DSH.Path)
	}
	mode := "subagent"
	if s.state == DSHDirect || (path == "" && s.settings.Declined) {
		mode = "direct"
	}
	out := map[string]any{
		"state":          s.state,
		"mode":           mode, // subagent | direct（降级直连）
		"auto_start":     s.AutoStart(),
		"found":          path != "",
		"path":           path,
		"version":        s.ver,
		"version_pin":    config.PinnedDSHVersion,
		"pid":            s.proc.PID(),
		"running":        s.proc.Running(),
		"restarts":       s.restarts,
		"max_restarts":   s.cfg.DSH.MaxRestarts,
		"last_error":     s.lastErr,
		"log_path":       s.logPath,
		"declined":       s.settings.Declined,
		"manual_path":    s.settings.Path,
		"searched":       acp.SearchedLocations(),
		"install_hint":   installHint(path),
		"install_target": filepath.Join(s.dataDir, "tools", "dsh"),
	}
	if !s.startedAt.IsZero() && s.state == DSHRunning {
		out["started_at"] = s.startedAt.Format(time.RFC3339)
		out["uptime_s"] = int64(time.Since(s.startedAt).Seconds())
	}
	if mode == "direct" {
		out["mode_label"] = "降级直连模式：llm 节点直连模型，子 agent / dispatch 不可用"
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
