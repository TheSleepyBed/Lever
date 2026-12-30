// Package browser is the headed agent browser (P2-05..P2-08): it
// launches the user's Edge/Chromium on demand with an isolated
// profile, drives it over CDP bound to 127.0.0.1 only, exposes
// numbered-element snapshots so a small model replies with a number
// instead of a selector, and closes the browser when idle so it
// holds no resident resources. Screenshots are single on-demand
// frames for the user; there is deliberately no streaming/screencast.
//
// Playwright MCP was the original plan (P2-04); this Go-direct CDP
// implementation is the P2-10 fallback built as the primary path —
// see deploy/playwright-mcp/README.md for the mount snippet and the
// reasoning. The 11 model-facing tools are listed by Tools().
package browser

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"lever/internal/infrastructure/errcode"
	"lever/internal/observability/obs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Config configures a Manager.
type Config struct {
	// Executable: explicit Edge/Chromium path. Empty = auto-detect
	// (LEVER_BROWSER env (legacy PRIVATE_AGENT_BROWSER accepted), then PATH, then OS install dirs).
	Executable string
	// ProfileDir: isolated user-data-dir (created 0700). Required in
	// production so agent browsing never touches the user's profile
	// or cookies. Empty = a temp dir removed on Stop.
	ProfileDir string
	// DownloadDir: isolated download directory. Empty =
	// ProfileDir/downloads.
	DownloadDir string
	// Headless defaults to false: the user asked for a headed
	// browser they can see and take over. Tests/CI set true.
	Headless bool
	// NoSandbox adds --no-sandbox (required when running as root in
	// a container/VM; leave off on a normal desktop for safety).
	NoSandbox bool
	// ProxyURL, when set, is passed as --proxy-server (e.g. a local
	// egress proxy). Empty = direct / system settings.
	ProxyURL string
	// IdleTimeout closes the browser after inactivity. Default 5m.
	// Negative disables idle close (not recommended).
	IdleTimeout time.Duration
	// StartupTimeout bounds launch + CDP connect. Default 20s.
	StartupTimeout time.Duration
	// MaxDownloadBytes caps download size. Default 50MiB.
	MaxDownloadBytes int64
	// Policy is the navigation/action safety policy.
	Policy Policy
	// CDPEndpoint attaches to an already-running browser's CDP
	// websocket (ws://127.0.0.1:port/...) instead of launching one.
	// Idle close then only disconnects. Mainly for tests.
	CDPEndpoint string
	// ExtraArgs are appended to the browser command line. Flags that
	// would override the isolated profile / CDP bind are stripped.
	ExtraArgs []string
	// ErrorSink, when set, receives one obs.Record
	// (Kind=browser_error) per page console/log/network/
	// navigation error (error_collect.go); compose wires it to
	// the observability Recorder. Nil = collection off (the
	// Log/Network CDP domains stay disabled). The sink must not
	// block: it is called from the CDP readLoop.
	ErrorSink func(obs.Record)
	// Candidates, when non-empty, is the exact executable list to
	// try in order (tests / advanced pinning). Empty = auto-detect.
	Candidates []string
}

// Status is the structured browser state for /api/browser/status.
// It contains no cookies, no page content beyond URL/title, and no
// filesystem paths beyond the browser binary name.
type Status struct {
	Running        bool   `json:"running"`
	Headless       bool   `json:"headless"`
	Executable     string `json:"executable,omitempty"`
	ExecutablePath string `json:"executable_path,omitempty"` // full path actually launched
	// AllowPrivateHosts / AllowFakeIP mirror the live navigation
	// policy so the settings page shows what is really in effect.
	AllowPrivateHosts []string  `json:"allow_private_hosts,omitempty"`
	AllowFakeIP       bool      `json:"allow_fake_ip"`
	PID               int       `json:"pid,omitempty"`
	CDPAddress        string    `json:"cdp_address,omitempty"` // always 127.0.0.1:port
	StartedAt         time.Time `json:"started_at,omitempty"`
	LastUsedAt        time.Time `json:"last_used_at,omitempty"`
	IdleTimeoutSec    int       `json:"idle_timeout_sec"`
	ProfileDir        string    `json:"profile_dir,omitempty"` // persistent: cookies/login survive restart
	UserAgent         string    `json:"user_agent,omitempty"`  // browser's real default UA (no spoofing)
	CurrentURL        string    `json:"current_url,omitempty"`
	CurrentTitle      string    `json:"current_title,omitempty"`
	SnapshotID        string    `json:"snapshot_id,omitempty"`
	Note              string    `json:"note"`
}

// ActionLogEntry records one browser action. Typed text, passwords
// and cookies are never recorded — only lengths and outcomes.
type ActionLogEntry struct {
	At            time.Time `json:"at"`
	Action        string    `json:"action"`
	Ref           int       `json:"ref,omitempty"`
	URL           string    `json:"url,omitempty"` // query/fragment stripped
	OK            bool      `json:"ok"`
	Code          string    `json:"code,omitempty"`
	NeedsApproval bool      `json:"needs_approval,omitempty"`
	Detail        string    `json:"detail,omitempty"`
}

const maxActionLog = 200

// Manager owns at most one browser process (the resource budget
// allows exactly one). Safe for concurrent use; actions serialise.
type Manager struct {
	cfg Config

	mu           sync.Mutex
	policyMu     sync.RWMutex // guards cfg.Policy hot updates
	cmd          *exec.Cmd
	cmdDone      chan struct{} // closed when cmd.Wait returns
	cmdWaitErr   error
	cdp          *cdpClient
	sessionID    string
	cdpEndpoint  string
	launchStderr *tailBuffer
	targetID     string
	port         int
	exePath      string
	userAgent    string
	profileDir   string
	ownProfile   bool
	startedAt    time.Time
	lastUsedAt   time.Time
	idleTimer    *time.Timer

	snapshot *Snapshot
	snapSeq  int
	// logMu guards log separately from mu: the CDP download-event
	// callback runs on the readLoop goroutine and must append
	// without taking mu (mu is held across CDP calls whose replies
	// that same readLoop delivers — taking mu there would stall
	// every in-flight call until its timeout, R04-15).
	logMu sync.Mutex
	log   []ActionLogEntry
	// errors collects page errors into observability records
	// (error_collect.go); own mutex, never Manager.mu.
	errors *errorCollector
}

// New applies defaults. It does not launch anything.
func New(cfg Config) *Manager {
	if cfg.IdleTimeout == 0 {
		cfg.IdleTimeout = 5 * time.Minute
	}
	if cfg.StartupTimeout <= 0 {
		// Generous: first headed launch creates the profile, and a
		// failed candidate falls through to the next browser.
		cfg.StartupTimeout = 40 * time.Second
	}
	if cfg.MaxDownloadBytes <= 0 {
		cfg.MaxDownloadBytes = 50 << 20
	}
	return &Manager{cfg: cfg, errors: newErrorCollector(cfg.ErrorSink)}
}

// Policy returns a copy of the live navigation policy.
func (m *Manager) Policy() Policy {
	m.policyMu.RLock()
	defer m.policyMu.RUnlock()
	p := m.cfg.Policy
	p.AllowPrivateHosts = append([]string(nil), p.AllowPrivateHosts...)
	return p
}

// BrowserSettings returns the settings-page view of the policy.
func (m *Manager) BrowserSettings() Settings {
	p := m.Policy()
	m.policyMu.RLock()
	exe := m.cfg.Executable
	m.policyMu.RUnlock()
	return Settings{AllowPrivateHosts: p.AllowPrivateHosts, AllowFakeIP: p.FakeIPAllowed(), ExecutablePath: exe}
}

// SetBrowserSettings hot-applies settings-page values; the next
// navigation uses them without a restart.
func (m *Manager) SetBrowserSettings(s Settings) {
	m.policyMu.Lock()
	defer m.policyMu.Unlock()
	m.cfg.Policy.AllowPrivateHosts = append([]string(nil), s.AllowPrivateHosts...)
	allow := s.AllowFakeIP
	m.cfg.Policy.AllowFakeIP = &allow
	m.cfg.Executable = strings.TrimSpace(s.ExecutablePath)
}

// EnsureStarted launches the browser if needed (on-demand start).
func (m *Manager) EnsureStarted(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ensureStartedLocked(ctx)
}

func (m *Manager) ensureStartedLocked(ctx context.Context) error {
	// Stamp this action's trace for async page-error events
	// (error_collect.go); every action funnels through here.
	m.errors.noteTrace(ctx)
	if m.cdp != nil {
		// Self-heal: user closed the window / browser exited /
		// CDP dropped. Never hand back a dead session that then
		// fails every call with browser_cdp_closed.
		dead := m.cdp.isClosed() || !m.processAliveLocked()
		if dead {
			m.killLocked()
		} else {
			// Window closed but process alive: target gone.
			probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			raw, err := m.cdp.call(probeCtx, "", "Target.getTargets", nil)
			cancel()
			if err != nil {
				m.killLocked()
			} else {
				var list struct {
					TargetInfos []struct {
						TargetID string `json:"targetId"`
					} `json:"targetInfos"`
				}
				// found starts false (R04-15): an empty target list
				// (user closed every window) or an unparseable reply
				// means our target is gone and must be reopened —
				// never judged healthy.
				found := false
				if json.Unmarshal(raw, &list) == nil {
					for _, t := range list.TargetInfos {
						if t.TargetID == m.targetID {
							found = true
						}
					}
				}
				if !found {
					m.sessionID = ""
					m.targetID = ""
					m.snapshot = nil
					if err := m.openTargetLocked(ctx); err != nil {
						m.killLocked()
					} else {
						m.touchLocked()
						return nil
					}
				} else {
					m.touchLocked()
					return nil
				}
			}
		}
	}
	startCtx, cancel := context.WithTimeout(ctx, m.cfg.StartupTimeout)
	defer cancel()

	endpoint := m.cfg.CDPEndpoint
	if endpoint == "" {
		if err := m.launchLocked(startCtx); err != nil {
			return err
		}
		endpoint = m.cdpEndpoint
	}
	ws, err := dialWS(startCtx, endpoint)
	if err != nil {
		m.killLocked()
		return err
	}
	m.cdp = newCDPClient(ws)
	m.cdp.onEvent = func(method string, params json.RawMessage) {
		if strings.HasPrefix(method, "Browser.download") {
			m.appendLog(ActionLogEntry{Action: "download_event", OK: true, Detail: method})
		}
		m.errors.handleEvent(method, params)
	}
	if err := m.openTargetLocked(startCtx); err != nil {
		m.killLocked()
		return err
	}
	// Downloads: isolated dir, events on so the log sees them.
	if dir := m.downloadDirLocked(); dir != "" {
		_, _ = m.cdp.call(startCtx, "", "Browser.setDownloadBehavior", map[string]any{
			"behavior": "allow", "downloadPath": dir, "eventsEnabled": true,
		})
	}
	// Record the browser's real default UA for status display.
	// We never override it (no fingerprint spoofing); headed mode
	// therefore carries no HeadlessChrome marker.
	if raw, err := m.cdp.call(startCtx, "", "Browser.getVersion", nil); err == nil {
		var v struct {
			UserAgent string `json:"userAgent"`
		}
		if json.Unmarshal(raw, &v) == nil {
			m.userAgent = v.UserAgent
		}
	}
	m.startedAt = time.Now()
	m.touchLocked()
	m.appendLog(ActionLogEntry{Action: "browser_start", OK: true,
		Detail: fmt.Sprintf("headless=%v", m.cfg.Headless)})
	return nil
}

// cdpEndpoint is set by launchLocked.
//
// launchLocked tries every detected browser candidate in order
// (registry App Paths, known install dirs, PATH). A candidate that
// exits during startup — broken install, missing desktop session,
// singleton handoff to an already-running instance — no longer
// kills the feature if another browser works; when all fail, the
// error names every path tried with its exit status and stderr
// tail so the failure is diagnosable from the UI alone.
func (m *Manager) launchLocked(ctx context.Context) error {
	profile, err := resolveProfileDir(m.cfg.ProfileDir)
	if err != nil {
		return err
	}
	m.ownProfile = m.cfg.ProfileDir == ""
	m.profileDir = profile
	if dir := m.downloadDirLocked(); dir != "" {
		_ = os.MkdirAll(dir, 0o700)
	}
	candidates := m.cfg.Candidates
	var searched []string
	if len(candidates) == 0 {
		var err error
		candidates, searched, err = FindBrowserCandidates(m.cfg.Executable)
		if err != nil {
			return err
		}
	}
	var attempts []string
	for _, exe := range candidates {
		if ctx.Err() != nil {
			break
		}
		endpoint, attemptErr := m.launchOneLocked(ctx, exe, profile)
		if attemptErr == nil {
			m.exePath = exe
			m.cdpEndpoint = endpoint
			if err := m.verifyIsolatedProfileLocked(profile); err != nil {
				m.killLocked()
				return err
			}
			return nil
		}
		attempts = append(attempts, attemptErr.Error())
		m.killLocked()
	}
	msg := "浏览器启动失败（headed 有头模式需要桌面会话）：已尝试 " +
		strings.Join(attempts, " | ")
	if len(searched) > 0 {
		msg += "；搜索过的路径: " + strings.Join(searched, ", ")
	}
	msg += "。提示：确认 Edge/Chrome 能手动打开；或在 config.toml 设置 browser.executable 指向 msedge.exe/chrome.exe；" +
		"若提示 profile 被占用，先关闭极简浏览器窗口再重试（不会接管日常浏览器）"
	return &Error{Code: errcode.BrowserLaunchFailed, Message: msg, Retryable: true}
}

// launchOneLocked starts one candidate and waits for its CDP
// endpoint. On failure the returned error is a one-line diagnostic
// (path, exit status, stderr tail); the caller kills any remains.
func (m *Manager) launchOneLocked(ctx context.Context, exe, profile string) (string, error) {
	port, err := freeLoopbackPort()
	if err != nil {
		return "", fmt.Errorf("%s: cannot allocate a loopback CDP port", exe)
	}
	m.port = port
	args := buildLaunchArgs(profile, port, m.cfg)
	cmd := exec.Command(exe, args...)
	setProcessGroup(cmd)
	cmd.Stdout = io.Discard
	stderr := &tailBuffer{max: 4096}
	cmd.Stderr = stderr
	m.launchStderr = stderr
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("%s: start failed: %v", exe, err)
	}
	m.cmd = cmd
	done := make(chan struct{})
	m.cmdDone = done
	go func() {
		m.cmdWaitErr = cmd.Wait()
		close(done)
	}()
	versionURL := fmt.Sprintf("http://127.0.0.1:%d/json/version", port)
	client := &http.Client{Timeout: 2 * time.Second}
	for {
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("%s: CDP 未在时限内就绪（进程仍在运行，已终止）%s", exe, stderrSuffix(stderr))
		case <-done:
			waitErr := m.cmdWaitErr
			detail := "exit ok (code 0)"
			if waitErr != nil {
				detail = waitErr.Error()
			}
			hint := ""
			if waitErr == nil {
				// Clean instant exit with no CDP is the Chromium
				// singleton handoff: the request was passed to an
				// already-running instance for this profile.
				hint = "；疑似把窗口交给了已运行的同 profile 实例（日常浏览器或残留的极简浏览器进程），未真正启动独立窗口"
			}
			return "", fmt.Errorf("%s: exited during startup (%s)%s%s", exe, detail, hint, stderrSuffix(stderr))
		default:
		}
		resp, err := client.Get(versionURL)
		if err == nil {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
			var v struct {
				WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
			}
			if json.Unmarshal(body, &v) == nil && v.WebSocketDebuggerURL != "" {
				return v.WebSocketDebuggerURL, nil
			}
		}
		select {
		case <-ctx.Done():
		case <-done:
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func stderrSuffix(stderr *tailBuffer) string {
	tail := strings.TrimSpace(stderr.String())
	if tail == "" {
		return "；stderr 为空"
	}
	return "；stderr 尾部: " + truncateStr(strings.ReplaceAll(tail, "\n", " / "), 300)
}

// verifyIsolatedProfileLocked confirms the browser that answered
// CDP is really running on our isolated profile: Chromium writes
// DevToolsActivePort (first line = CDP port) into its user-data-dir.
// A mismatch means some other instance/profile is in play and we
// refuse rather than drive the user's daily browser. A missing
// file is not fatal (some builds write it late); the CDP port was
// freshly allocated by us, so an answer there is our process.
func (m *Manager) verifyIsolatedProfileLocked(profile string) error {
	deadline := time.Now().Add(2 * time.Second)
	for {
		raw, err := os.ReadFile(filepath.Join(profile, "DevToolsActivePort"))
		if err == nil {
			first := strings.TrimSpace(strings.SplitN(string(raw), "\n", 2)[0])
			if first == fmt.Sprintf("%d", m.port) {
				return nil
			}
			if first != "" {
				return &Error{Code: errcode.BrowserProfileReused,
					Message:   fmt.Sprintf("检测到浏览器复用了其他实例/profile（独立目录 %q 里的 DevToolsActivePort=%s，与本次 CDP 端口 %d 不符），已拒绝接管。请关闭残留的极简浏览器窗口后重试；日常 Edge/Chrome 不受影响", profile, first, m.port),
					Retryable: true}
			}
		}
		if time.Now().After(deadline) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (m *Manager) openTargetLocked(ctx context.Context) error {
	// Reuse the launch window (--new-window about:blank) instead
	// of createTarget stacking a second window every start.
	targetID := ""
	if raw, err := m.cdp.call(ctx, "", "Target.getTargets", nil); err == nil {
		var list struct {
			TargetInfos []struct {
				TargetID string `json:"targetId"`
				Type     string `json:"type"`
			} `json:"targetInfos"`
		}
		if json.Unmarshal(raw, &list) == nil {
			for _, t := range list.TargetInfos {
				if t.Type == "page" {
					targetID = t.TargetID
					break
				}
			}
		}
	}
	if targetID == "" {
		raw, err := m.cdp.call(ctx, "", "Target.createTarget", map[string]any{"url": "about:blank"})
		if err != nil {
			return err
		}
		var created struct {
			TargetID string `json:"targetId"`
		}
		if json.Unmarshal(raw, &created) != nil || created.TargetID == "" {
			return &Error{Code: errcode.BrowserCDPError, Message: "Target.createTarget returned no targetId"}
		}
		targetID = created.TargetID
	}
	m.targetID = targetID
	raw, err := m.cdp.call(ctx, "", "Target.attachToTarget", map[string]any{
		"targetId": targetID, "flatten": true,
	})
	if err != nil {
		return err
	}
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &attached); err != nil || attached.SessionID == "" {
		return &Error{Code: errcode.BrowserCDPError, Message: "Target.attachToTarget returned no sessionId"}
	}
	m.sessionID = attached.SessionID
	for _, domain := range []string{"Page.enable", "Runtime.enable"} {
		if _, err := m.cdp.call(ctx, m.sessionID, domain, nil); err != nil {
			return err
		}
	}
	if m.errors.enabled() {
		// Page-error collection (error_collect.go): Log +
		// Network feed console/network errors. Best-effort —
		// a browser without a domain must not fail startup —
		// and Network buffers are capped small since response
		// bodies are never read.
		_, _ = m.cdp.call(ctx, m.sessionID, "Log.enable", nil)
		_, _ = m.cdp.call(ctx, m.sessionID, "Network.enable", map[string]any{
			"maxTotalBufferSize": 1 << 20, "maxResourceBufferSize": 256 << 10,
		})
	}
	return nil
}

func freeLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func (m *Manager) downloadDirLocked() string {
	if m.cfg.DownloadDir != "" {
		return m.cfg.DownloadDir
	}
	if m.profileDir != "" {
		return filepath.Join(m.profileDir, "downloads")
	}
	if m.cfg.ProfileDir != "" {
		return filepath.Join(m.cfg.ProfileDir, "downloads")
	}
	return ""
}

// touchLocked records activity and re-arms the idle-close timer.
func (m *Manager) touchLocked() {
	m.lastUsedAt = time.Now()
	if m.idleTimer != nil {
		m.idleTimer.Stop()
		m.idleTimer = nil
	}
	if m.cfg.IdleTimeout > 0 && m.cdp != nil {
		m.idleTimer = time.AfterFunc(m.cfg.IdleTimeout, func() {
			_ = m.Stop(context.Background())
		})
	}
}

// Status returns the structured state without touching CDP.
func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := Status{
		// Running requires a live CDP connection AND (when we
		// launched the process) a live process: cdp != nil alone
		// reported a dead browser as running until the next
		// EnsureStarted self-heal (R04-15).
		Running:        m.cdp != nil && !m.cdp.isClosed() && m.processAliveLocked(),
		Headless:       m.cfg.Headless,
		IdleTimeoutSec: int(m.cfg.IdleTimeout / time.Second),
		Note:           "headed Edge/Chromium, persistent isolated profile (cookies/login survive restart), real default UA, CDP on 127.0.0.1 only, on-demand start + idle close, screenshot on demand (no streaming)",
	}
	if m.exePath != "" {
		st.Executable = filepath.Base(m.exePath)
		st.ExecutablePath = m.exePath
	}
	bs := m.BrowserSettings()
	st.AllowPrivateHosts = bs.AllowPrivateHosts
	st.AllowFakeIP = bs.AllowFakeIP
	if m.cmd != nil && m.cmd.Process != nil {
		st.PID = m.cmd.Process.Pid
	}
	st.ProfileDir = m.profileDir
	if st.ProfileDir == "" && m.cfg.ProfileDir != "" {
		if abs, err := filepath.Abs(m.cfg.ProfileDir); err == nil {
			st.ProfileDir = abs
		} else {
			st.ProfileDir = m.cfg.ProfileDir
		}
	}
	st.UserAgent = m.userAgent
	if m.port != 0 && st.Running {
		st.CDPAddress = fmt.Sprintf("127.0.0.1:%d", m.port)
	}
	if st.Running {
		st.StartedAt = m.startedAt
		st.LastUsedAt = m.lastUsedAt
	}
	if m.snapshot != nil {
		st.CurrentURL = sanitizeHref(m.snapshot.URL)
		st.CurrentTitle = m.snapshot.Title
		st.SnapshotID = m.snapshot.ID
	}
	return st
}

// processAliveLocked reports whether the launched browser process
// is still running. Attach mode (no cmd) counts as alive; CDP
// liveness is checked separately. Caller holds mu.
func (m *Manager) processAliveLocked() bool {
	if m.cmd == nil || m.cmdDone == nil {
		return true
	}
	select {
	case <-m.cmdDone:
		return false
	default:
		return true
	}
}

// ActionLog returns a copy of the recent action log.
func (m *Manager) ActionLog() []ActionLogEntry {
	m.logMu.Lock()
	defer m.logMu.Unlock()
	out := make([]ActionLogEntry, len(m.log))
	copy(out, m.log)
	return out
}

// appendLog records one action. Safe from any goroutine (including
// the CDP readLoop download callback): it takes only logMu, never
// mu, so it cannot stall in-flight CDP calls (R04-15).
func (m *Manager) appendLog(e ActionLogEntry) {
	if e.At.IsZero() {
		e.At = time.Now()
	}
	e.URL = sanitizeHref(e.URL)
	m.logMu.Lock()
	defer m.logMu.Unlock()
	m.log = append(m.log, e)
	if len(m.log) > maxActionLog {
		m.log = append([]ActionLogEntry(nil), m.log[len(m.log)-maxActionLog:]...)
	}
}

// Stop closes the browser (idle close, shutdown, user request).
// With CDPEndpoint attach mode it only disconnects.
func (m *Manager) Stop(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cdp == nil && m.cmd == nil {
		return nil
	}
	if m.cdp != nil && m.cfg.CDPEndpoint == "" {
		closeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, _ = m.cdp.call(closeCtx, "", "Browser.close", nil)
		cancel()
	}
	m.killLocked()
	m.appendLog(ActionLogEntry{Action: "browser_stop", OK: true})
	return nil
}

// killLocked tears down CDP + process. Caller holds mu.
func (m *Manager) killLocked() {
	if m.idleTimer != nil {
		m.idleTimer.Stop()
		m.idleTimer = nil
	}
	if m.cdp != nil {
		m.cdp.close()
		m.cdp = nil
	}
	if m.cmd != nil && m.cmd.Process != nil {
		// Give Browser.close a moment, then kill the tree.
		done := m.cmdDone
		if done == nil {
			done = make(chan struct{})
			close(done)
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			killProcessTree(m.cmd)
			<-done
		}
		m.cmd = nil
		m.cmdDone = nil
	}
	m.sessionID = ""
	m.targetID = ""
	m.port = 0
	m.snapshot = nil
	if m.ownProfile && m.profileDir != "" {
		os.RemoveAll(m.profileDir)
		m.profileDir = ""
		m.ownProfile = false
	}
}

// ScreenshotMeta describes one on-demand screenshot.
type ScreenshotMeta struct {
	URL       string    `json:"url"`
	Title     string    `json:"title"`
	Bytes     int       `json:"bytes"`
	Format    string    `json:"format"`
	Captured  time.Time `json:"captured_at"`
	Streaming bool      `json:"streaming"` // always false
	Grid      bool      `json:"grid,omitempty"`
	GridStep  int       `json:"grid_step,omitempty"`
	ViewportW int       `json:"viewport_width,omitempty"`
	ViewportH int       `json:"viewport_height,omitempty"`
}

// Screenshot captures exactly one PNG frame on explicit request.
// There is no screencast/streaming path in this package.
func (m *Manager) Screenshot(ctx context.Context) ([]byte, ScreenshotMeta, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.ensureStartedLocked(ctx); err != nil {
		return nil, ScreenshotMeta{}, err
	}
	png, meta, err := m.screenshotLocked(ctx)
	if err != nil {
		return nil, meta, err
	}
	m.touchLocked()
	m.appendLog(ActionLogEntry{Action: "screenshot", OK: true, URL: meta.URL,
		Detail: fmt.Sprintf("%d bytes png, single frame", len(png))})
	return png, meta, nil
}

// screenshotLocked captures one frame; caller holds mu and has
// ensured the browser is started. No logging/touch here.
func (m *Manager) screenshotLocked(ctx context.Context) ([]byte, ScreenshotMeta, error) {
	// A frame of a private page is private content too (R04-02).
	if err := m.enforceCurrentURLLocked(ctx, "screenshot"); err != nil {
		return nil, ScreenshotMeta{}, err
	}
	raw, err := m.cdp.call(ctx, m.sessionID, "Page.captureScreenshot", map[string]any{
		"format": "png", "captureBeyondViewport": false,
	})
	if err != nil {
		m.appendLog(ActionLogEntry{Action: "screenshot", OK: false, Code: errCode(err)})
		return nil, ScreenshotMeta{}, err
	}
	var res struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || res.Data == "" {
		return nil, ScreenshotMeta{}, &Error{Code: errcode.BrowserCDPError, Message: "screenshot returned no data"}
	}
	png, err := base64.StdEncoding.DecodeString(res.Data)
	if err != nil {
		return nil, ScreenshotMeta{}, &Error{Code: errcode.BrowserCDPError, Message: "screenshot data is not base64"}
	}
	const maxScreenshot = 10 << 20
	if len(png) > maxScreenshot {
		return nil, ScreenshotMeta{}, &Error{Code: errcode.BrowserScreenshotTooLarge, Message: fmt.Sprintf("screenshot exceeds %d bytes", maxScreenshot)}
	}
	meta := ScreenshotMeta{Bytes: len(png), Format: "png", Captured: time.Now(), Streaming: false}
	if m.snapshot != nil {
		meta.URL = sanitizeHref(m.snapshot.URL)
		meta.Title = m.snapshot.Title
	}
	return png, meta, nil
}

// SaveScreenshot writes one screenshot under dir (0600) and returns
// the path, for the API layer to serve as a single image response.
func (m *Manager) SaveScreenshot(ctx context.Context, dir string) (string, ScreenshotMeta, error) {
	png, meta, err := m.Screenshot(ctx)
	if err != nil {
		return "", meta, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", meta, err
	}
	name := "browser-" + meta.Captured.Format("20060102-150405") + ".png"
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, png, 0o600); err != nil {
		return "", meta, err
	}
	return path, meta, nil
}

func errCode(err error) string {
	var be *Error
	if errors.As(err, &be) {
		return be.Code
	}
	return "browser_failed"
}

// tailBuffer keeps the last max bytes of browser stderr for launch
// diagnostics (paths/flags only; page content never goes to stderr).
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}
