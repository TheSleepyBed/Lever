// Package browser is the built-in agent browser (Browser 2.0,
// A0 hand-written CDP evolution): it launches the user's
// Edge/Chromium on demand with an isolated persistent profile,
// drives it over CDP bound to 127.0.0.1 only, and exposes
// numbered-element snapshots so a small model replies with a
// number instead of a selector.
//
// Browser 2.0 Phase 2+3 shape:
//   - Screenshot chain: capture -> ScreenshotResult (real PNG
//     bytes + MIME + actual dimensions, size-capped with explicit
//     truncation) -> DTO -> MCP image content block. Text models
//     keep using the DOM snapshot; no streaming/screencast.
//   - Multi-session: one process, a persistent main session
//     (login state) plus isolated browser-context sessions per
//     owner, server-side ownership leases, lifecycle state
//     machine (session.go). Sessions coexist; execution remains
//     serial under the single-model lease.
//   - The whole module can be switched off (config browser.enabled,
//     default on): tools unregister and entry points answer with a
//     structured browser_disabled error, never a stack trace.
package browser

import (
	"context"
	"errors"
	"lever/internal/infrastructure/errcode"
	"lever/internal/observability/obs"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Config configures a Manager.
type Config struct {
	// Enabled: the independent MCP-module switch. Nil = enabled
	// (built-in default); false = browser_* tools unregistered
	// and every entry point refuses with browser_disabled.
	Enabled *bool
	// Executable: explicit Edge/Chromium path. Empty = auto-detect
	// (LEVER_BROWSER env (legacy PRIVATE_AGENT_BROWSER accepted), then PATH, then OS install dirs).
	Executable string
	// Kernel: auto|edge|chrome|chromium family filter for
	// auto-detection (explicit Executable wins). "" = auto.
	Kernel string
	// ProfileDir: isolated user-data-dir (created 0700). Required in
	// production so agent browsing never touches the user's profile
	// or cookies. Empty = a temp dir removed on Stop.
	ProfileDir string
	// DownloadDir: isolated download directory. Empty =
	// ProfileDir/downloads.
	DownloadDir string
	// UploadRoot bounds browser_upload: only regular files
	// inside this directory (symlinks resolved) may be sent to
	// a page, and only after human approval. Empty disables
	// uploads entirely (fail closed).
	UploadRoot string
	// Headless: agent browsing defaults to headless in the
	// shipped config (browser.headless=true) so autonomous work
	// never spams windows; a headed window appears only when
	// the user explicitly configured headless=false or confirms
	// a handoff (ControlAction restarts headed). The zero value
	// here stays headed for direct/test construction.
	Headless bool
	// NoSandbox adds --no-sandbox (required when running as root in
	// a container/VM; leave off on a normal desktop for safety).
	NoSandbox bool
	// ProxyURL, when set, is the egress proxy (e.g.
	// http://user:pass@host:port). Only scheme://host:port reaches
	// --proxy-server; credentials are answered over CDP Fetch auth
	// and never enter argv/logs (proxy.go). Empty = direct.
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
	// Runtime: "playwright" (Lifecycle Manager worker) or "cdp"
	// (legacy hand-written CDP). Empty = cdp for direct/test
	// construction; shipped config defaults to playwright.
	Runtime string
	// WorkerDir: where the embedded Playwright worker is
	// extracted. Empty = sibling of the profile root.
	WorkerDir string
	// NodePath: explicit Node.js binary for the worker.
	NodePath string
	// Candidates, when non-empty, is the exact executable list to
	// try in order (tests / advanced pinning). Empty = auto-detect.
	Candidates []string
}

// Status is the structured browser state for /api/browser/status.
// It contains no cookies, no page content beyond URL/title, and no
// filesystem paths beyond the browser binary name.
type Status struct {
	Enabled  bool `json:"enabled"`
	Running  bool `json:"running"`
	Headless bool `json:"headless"`
	// Sessions is the live session table (main + isolated).
	Sessions       []SessionInfo `json:"sessions,omitempty"`
	Executable     string        `json:"executable,omitempty"`
	ExecutablePath string        `json:"executable_path,omitempty"`
	// Kernel is the configured choice; ActualKernel/Name/Path
	// report what detection resolves to right now.
	Kernel       string `json:"kernel,omitempty"`
	ActualKernel string `json:"actual_kernel,omitempty"`
	KernelName   string `json:"kernel_name,omitempty"`
	KernelPath   string `json:"kernel_path,omitempty"`
	KernelError  string `json:"kernel_error,omitempty"`
	// KernelAvailability: launchability + install state for
	// the mini-browser page install card (kernel_install.go).
	KernelAvailability *KernelAvailability `json:"kernel_availability,omitempty"`
	AllowPrivateHosts  []string            `json:"allow_private_hosts,omitempty"`
	AllowFakeIP        bool                `json:"allow_fake_ip"`
	PID                int                 `json:"pid,omitempty"`
	CDPAddress         string              `json:"cdp_address,omitempty"`
	StartedAt          time.Time           `json:"started_at,omitempty"`
	LastUsedAt         time.Time           `json:"last_used_at,omitempty"`
	IdleTimeoutSec     int                 `json:"idle_timeout_sec"`
	ProfileDir         string              `json:"profile_dir,omitempty"`
	// ProfileFallback: the persistent profile was occupied by an
	// orphan instance, so this run uses a throwaway temp profile
	// (login state not carried over). Surfaced, never silent.
	ProfileFallback bool   `json:"profile_fallback,omitempty"`
	UserAgent       string `json:"user_agent,omitempty"`
	CurrentURL      string `json:"current_url,omitempty"`
	CurrentTitle    string `json:"current_title,omitempty"`
	SnapshotID      string `json:"snapshot_id,omitempty"`
	// Approvals/Downloads: Phase 5 structured records. The app
	// layer withholds Approvals from agent-token callers.
	Approvals []PendingApproval `json:"approvals,omitempty"`
	Downloads []DownloadRecord  `json:"downloads,omitempty"`
	Note      string            `json:"note"`
}

// ActionLogEntry records one browser action. Typed text, passwords
// and cookies are never recorded — only lengths and outcomes.
type ActionLogEntry struct {
	At            time.Time `json:"at"`
	Action        string    `json:"action"`
	SessionID     string    `json:"session_id,omitempty"`
	Ref           int       `json:"ref,omitempty"`
	URL           string    `json:"url,omitempty"` // query/fragment stripped
	OK            bool      `json:"ok"`
	Code          string    `json:"code,omitempty"`
	NeedsApproval bool      `json:"needs_approval,omitempty"`
	Detail        string    `json:"detail,omitempty"`
}

const maxActionLog = 200

// procStatus is the lock-free Status cache: updated whenever the
// process lifecycle changes so Status never waits behind a long
// page operation (navigate/wait) or a launch.
type procStatus struct {
	running         bool
	headless        bool
	exePath         string
	userAgent       string
	profileDir      string
	profileFallback bool
	port            int
	pid             int
	startedAt       time.Time
}

// Manager owns at most one browser process hosting many sessions.
// Safe for concurrent use. Locking discipline (never reversed):
// sessionsMu (table, brief) -> session sem (one page operation)
// -> procSem (process launch/stop). Status takes none of them.
type Manager struct {
	cfg     Config
	enabled atomic.Bool

	policyMu sync.RWMutex // guards cfg hot-updated fields + Policy

	procSem chan struct{} // process lifecycle serialisation
	cdpPtr  atomic.Pointer[cdpClient]
	// stopping distinguishes intentional Stop/kill from a real
	// process crash in onProcessExit.
	stopping atomic.Bool
	// network tracks in-flight requests per CDP session for
	// networkidle waits (wait.go).
	network   *networkTracker
	activeOps atomic.Int32
	procDead  atomic.Bool
	// launching: a launch grace window is open; launcher exit
	// must not mark sessions dead until grace resolves.
	launching atomic.Bool
	lastUsed  atomic.Int64 // unix nano
	idleMu    sync.Mutex
	idleTimer *time.Timer

	// Process fields: only touched while procSem is held.
	cmd             *exec.Cmd
	cmdDone         chan struct{}
	cmdWaitErr      error
	cdpEndpoint     string
	launchStderr    *tailBuffer
	port            int
	exePath         string
	userAgent       string
	profileDir      string
	profileRoot     string // parent of profileDir/<kernel>; temp cleanup removes this
	ownProfile      bool
	profileFallback bool
	startedAt       time.Time
	statusCache     atomic.Value // procStatus
	// adopted: the Windows launcher process exited (singleton
	// forwarding / integrity-level self-restart) but the CDP
	// endpoint came up inside the grace window, so the real
	// browser process is not our child. Liveness then follows
	// the CDP socket, and teardown goes through Browser.close.
	adopted bool
	// forceHeaded: handoff confirmed while running headless;
	// the relaunched process is headed until it stops, whatever
	// cfg.Headless says. Cleared on kill.
	forceHeaded bool
	// Launch budget/cooldown: one candidate per launch round;
	// after a failure the next round (after cooldown) rotates
	// to the next candidate instead of opening one window per
	// candidate per navigate (Windows window-spam report).
	nextCandidate      int
	launchCooldownTil  time.Time
	lastLaunchFailure  string
	pendingTempProfile bool
	// Test hooks (zero = production defaults).
	launchGrace    time.Duration
	launchCooldown time.Duration

	sessionsMu   sync.Mutex
	sessions     map[string]*browserSession
	sessSeq      int
	mainTargetID string // last target we created/claimed for main
	// lastMainURL/Owner/Cause: remembered across Stop so a
	// same-owner reopen restores the page instead of landing
	// on about:blank and re-navigating (2027-01-02 report).
	// Guarded by sessionsMu; a different owner never sees it.
	lastMainURL   string
	lastMainOwner string
	lastMainCause string

	logMu  sync.Mutex
	log    []ActionLogEntry
	errors *errorCollector

	// approvals: Phase 5 pending-approval records (approval.go).
	// kernelInstall: on-demand Chromium install progress
	// (kernel_install.go), polled by the mini-browser page.
	kernelInstallMu sync.Mutex
	kernelInstall   KernelInstallState

	approvals *approvalStore
	// downloads: structured download records (transfer.go).
	downloads *downloadStore
	// netGuard caches per-host request-policy decisions for the
	// Fetch interception layer (netguard.go).
	netGuard *netGuard

	// proxyAuth is the running browser's proxy credentials (nil =
	// none configured); set at launch/connect, read on the CDP
	// readLoop for Fetch.authRequired. authAttempts caps answers
	// per requestId (proxy.go).
	proxyAuth    atomic.Pointer[proxyConfig]
	authMu       sync.Mutex
	authAttempts map[string]int
}

// New applies defaults. It does not launch anything.
func New(cfg Config) *Manager {
	if cfg.IdleTimeout == 0 {
		cfg.IdleTimeout = 5 * time.Minute
	}
	if cfg.StartupTimeout <= 0 {
		cfg.StartupTimeout = 40 * time.Second
	}
	if cfg.MaxDownloadBytes <= 0 {
		cfg.MaxDownloadBytes = 50 << 20
	}
	m := &Manager{
		cfg: cfg, procSem: make(chan struct{}, 1),
		sessions:  map[string]*browserSession{},
		errors:    newErrorCollector(cfg.ErrorSink),
		network:   newNetworkTracker(),
		approvals: newApprovalStore(),
		downloads: newDownloadStore(),
		netGuard:  newNetGuard(),
	}
	m.enabled.Store(cfg.Enabled == nil || *cfg.Enabled)
	m.statusCache.Store(procStatus{})
	return m
}

// NoSandbox reports the launch sandbox setting (probe reuse).
func (m *Manager) NoSandbox() bool { return m.cfgSnapshot().NoSandbox }

// Enabled reports the module switch.
func (m *Manager) Enabled() bool { return m.enabled.Load() }

// SetEnabled flips the module switch. Disabling stops the browser
// and closes every session immediately; enabling only re-arms the
// entry points (the browser still starts on demand). Already
// running dsh sessions refresh their tool list on next session;
// calls in between get the structured disabled error.
func (m *Manager) SetEnabled(ctx context.Context, on bool) error {
	was := m.enabled.Swap(on)
	if was && !on {
		m.appendLog(ActionLogEntry{Action: "browser_module_disabled", OK: true,
			Detail: "agent browser module switched off in settings; browser_* tools unregistered"})
		return m.stopWithCause(ctx, "module_disabled")
	}
	if !was && on {
		m.appendLog(ActionLogEntry{Action: "browser_module_enabled", OK: true,
			Detail: "agent browser module switched on in settings"})
	}
	return nil
}

func disabledError() *Error {
	return &Error{Code: errcode.BrowserDisabled,
		Message: "The agent browser module is off (Settings -> Mini browser -> enable agent browser); browser_* tools register again once enabled"}
}

func (m *Manager) checkEnabled() error {
	if !m.enabled.Load() {
		return disabledError()
	}
	return nil
}

// cfgSnapshot copies cfg under policyMu so launch/status readers
// never race SetBrowserSettings/ApplyNextLaunch writers.
func (m *Manager) cfgSnapshot() Config {
	m.policyMu.RLock()
	defer m.policyMu.RUnlock()
	c := m.cfg
	c.ExtraArgs = append([]string(nil), c.ExtraArgs...)
	c.Candidates = append([]string(nil), c.Candidates...)
	c.Policy.AllowPrivateHosts = append([]string(nil), c.Policy.AllowPrivateHosts...)
	return c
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
	exe, kernel := m.cfg.Executable, m.cfg.Kernel
	m.policyMu.RUnlock()
	return Settings{AllowPrivateHosts: p.AllowPrivateHosts, AllowFakeIP: p.FakeIPAllowed(), ExecutablePath: exe, Kernel: kernel}
}

// SetBrowserSettings hot-applies settings-page values.
func (m *Manager) SetBrowserSettings(s Settings) {
	m.policyMu.Lock()
	defer m.policyMu.Unlock()
	m.cfg.Policy.AllowPrivateHosts = append([]string(nil), s.AllowPrivateHosts...)
	allow := s.AllowFakeIP
	m.cfg.Policy.AllowFakeIP = &allow
	m.cfg.Executable = strings.TrimSpace(s.ExecutablePath)
	if s.Kernel != "" {
		m.cfg.Kernel = s.Kernel
	}
}

// ApplyNextLaunch hot-applies launch-time config; a running
// browser keeps its launch parameters, the next launch uses
// these. ProfileDir stays restart-only.
func (m *Manager) ApplyNextLaunch(headless, noSandbox bool, proxyURL string, extraArgs []string, idleTimeout time.Duration, downloadDir string, runtimeKind string, nodePath string) {
	m.policyMu.Lock()
	defer m.policyMu.Unlock()
	m.cfg.Headless = headless
	m.cfg.NoSandbox = noSandbox
	m.cfg.ProxyURL = proxyURL
	m.cfg.ExtraArgs = append([]string(nil), extraArgs...)
	if idleTimeout > 0 {
		m.cfg.IdleTimeout = idleTimeout
	}
	if downloadDir != "" {
		m.cfg.DownloadDir = downloadDir
	}
	if runtimeKind != "" {
		m.cfg.Runtime = runtimeKind
	}
	m.cfg.NodePath = nodePath
}

// ---- process lifecycle ----

func (m *Manager) acquireProc(ctx context.Context) (func(), error) {
	select {
	case m.procSem <- struct{}{}:
		return func() { <-m.procSem }, nil
	case <-ctx.Done():
		return nil, &Error{Code: errcode.BrowserTimeout, Retryable: true,
			Message: "waiting for browser process lifecycle was cancelled"}
	}
}

func (m *Manager) cdp() *cdpClient { return m.cdpPtr.Load() }

// EnsureStarted launches the browser process if needed and makes
// sure the main session has a target. Concurrent callers share
// one launch (procSem + double-check), never two processes.
func (m *Manager) EnsureStarted(ctx context.Context) error {
	if err := m.checkEnabled(); err != nil {
		return err
	}
	cdp, err := m.ensureProcess(ctx)
	if err != nil {
		return err
	}
	sess, err := m.mainSessionRecord(OwnerSystem)
	if err != nil {
		return err
	}
	if err := sess.lock(ctx); err != nil {
		return err
	}
	defer sess.unlock()
	return m.ensureSessionTarget(ctx, cdp, sess)
}

// ---- status / log ----

// Status returns structured state without taking any operation
// lock: a long navigate/wait never blocks the status endpoint.
func (m *Manager) Status() Status {
	cfg := m.cfgSnapshot()
	ps, _ := m.statusCache.Load().(procStatus)
	running := ps.running && m.cdp() != nil && !m.cdp().isClosed() && !m.procDead.Load()
	headless := cfg.Headless
	if running {
		headless = ps.headless // actual launch mode (handoff may force headed)
	}
	st := Status{
		Enabled:        m.enabled.Load(),
		Running:        running,
		Headless:       headless,
		IdleTimeoutSec: int(cfg.IdleTimeout / time.Second),
		Note:           "agent 浏览器（独立 MCP 模块，默认开）：持久主 session（登录态）+ 按 owner 隔离的 session；编号 snapshot + 单帧截图回图，不推流；按需启动、空闲关闭",
	}
	if !st.Enabled {
		st.Note = "agent 浏览器模块已关闭：browser_* 工具未注册；在「设置 → 极简浏览器」开启后恢复"
	}
	st.Sessions = m.ListSessions(OwnerFrontend)
	bs := m.BrowserSettings()
	st.AllowPrivateHosts = bs.AllowPrivateHosts
	st.AllowFakeIP = bs.AllowFakeIP
	st.Kernel = bs.Kernel
	if st.Kernel == "" {
		st.Kernel = KernelAuto
	}
	if ps.exePath != "" {
		st.Executable = filepath.Base(ps.exePath)
		st.ExecutablePath = ps.exePath
		st.ActualKernel = ClassifyKernel(ps.exePath)
		st.KernelPath = ps.exePath
	} else {
		det := DetectKernel(st.Kernel, bs.ExecutablePath)
		st.ActualKernel, st.KernelPath, st.KernelError = det.Actual, det.Path, det.Error
	}
	st.KernelName = KernelDisplayName(st.ActualKernel)
	ka := m.KernelAvailability()
	st.KernelAvailability = &ka
	st.PID = ps.pid
	st.ProfileDir = ps.profileDir
	st.ProfileFallback = ps.profileFallback && running
	if st.ProfileFallback {
		st.Note += "；注意：持久 profile 被残留实例占用，本次使用临时 profile（登录态未带入，下次启动会重试持久 profile；关闭残留窗口可恢复）"
	}
	if st.ProfileDir == "" && cfg.ProfileDir != "" {
		if abs, err := filepath.Abs(cfg.ProfileDir); err == nil {
			st.ProfileDir = abs
		} else {
			st.ProfileDir = cfg.ProfileDir
		}
	}
	st.UserAgent = ps.userAgent
	if running {
		// The CDP endpoint is a capability (full browser
		// control for any local process that learns it): report
		// only that it is loopback-bound, never the port/path.
		st.CDPAddress = "127.0.0.1 (loopback only, port withheld)"
	}
	st.Approvals = m.PendingApprovals()
	st.Downloads = m.Downloads()
	if running {
		st.StartedAt = ps.startedAt
		if lu := m.lastUsed.Load(); lu > 0 {
			st.LastUsedAt = time.Unix(0, lu)
		}
	}
	for _, s := range st.Sessions {
		if s.ID == MainSessionID {
			st.CurrentURL = s.URL
			st.CurrentTitle = s.Title
		}
	}
	m.sessionsMu.Lock()
	if main, ok := m.sessions[MainSessionID]; ok {
		main.infoMu.RLock()
		st.SnapshotID = main.lastSnapshotID
		main.infoMu.RUnlock()
	}
	m.sessionsMu.Unlock()
	return st
}

// ActionLog returns a copy of the recent action log.
func (m *Manager) ActionLog() []ActionLogEntry {
	m.logMu.Lock()
	defer m.logMu.Unlock()
	out := make([]ActionLogEntry, len(m.log))
	copy(out, m.log)
	return out
}

func (m *Manager) appendLog(e ActionLogEntry) {
	if e.At.IsZero() {
		e.At = time.Now()
	}
	e.URL = sanitizeHref(e.URL)
	e.Detail = redactDetail(e.Detail, 300)
	m.logMu.Lock()
	defer m.logMu.Unlock()
	m.log = append(m.log, e)
	if len(m.log) > maxActionLog {
		m.log = append([]ActionLogEntry(nil), m.log[len(m.log)-maxActionLog:]...)
	}
}

func errCode(err error) string {
	var be *Error
	if errors.As(err, &be) {
		return be.Code
	}
	return "browser_failed"
}
