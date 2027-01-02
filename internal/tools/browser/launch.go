// Process launch/lifecycle: ensureProcess, candidate launching,
// profile handling, idle touch, Stop/kill. Split from manager.go;
// same package, no behaviour change.
package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"lever/internal/infrastructure/errcode"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ensureProcess returns a live CDP client, launching/relaunching
// the browser process when needed. It does not create targets:
// non-navigate tools must not conjure a visible blank window, so
// target creation belongs to session resolution.
func (m *Manager) ensureProcess(ctx context.Context) (*cdpClient, error) {
	m.errors.noteTrace(ctx)
	if c := m.cdp(); c != nil && !c.isClosed() && m.processAlive() {
		m.touch()
		return c, nil
	}
	release, err := m.acquireProc(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	// Double-check under the lifecycle lock: a concurrent caller
	// may have launched while we waited.
	if c := m.cdp(); c != nil && !c.isClosed() && m.processAliveLocked() {
		m.touchLocked()
		return c, nil
	}
	if m.cdp() != nil || m.cmd != nil {
		m.killProcessLocked()
	}
	cfg := m.cfgSnapshot()
	if err := m.checkKernelAvailable(cfg); err != nil {
		return nil, err
	}
	// Validate the proxy before launching/connecting anything:
	// an unsupported scheme must fail here with its real reason,
	// not as ERR_NO_SUPPORTED_PROXIES on first navigation.
	proxy, perr := parseProxyURL(cfg.ProxyURL)
	if perr != nil {
		return nil, perr
	}
	if proxy != nil && proxy.hasCreds {
		m.proxyAuth.Store(proxy)
	} else {
		m.proxyAuth.Store(nil)
	}
	startCtx, cancel := context.WithTimeout(ctx, cfg.StartupTimeout)
	defer cancel()
	if cfg.Runtime == RuntimePlaywright && cfg.CDPEndpoint == "" {
		// Lifecycle Manager runtime: the Playwright worker
		// owns process/context/page lifecycle; Go keeps
		// session/state/policy ownership (worker.go).
		cdp, err := m.startWorkerLocked(startCtx, cfg)
		if err != nil {
			return nil, err
		}
		m.cdpPtr.Store(cdp)
		m.startedAt = time.Now()
		m.touchLocked()
		m.updateStatusCacheLocked()
		m.appendLog(ActionLogEntry{Action: "browser_start", OK: true,
			Detail: fmt.Sprintf("runtime=playwright headless=%v channel=%s", m.effectiveHeadless(cfg), cdp.worker.launch.channel)})
		return cdp, nil
	}
	endpoint := cfg.CDPEndpoint
	if endpoint == "" {
		if err := m.launchLocked(startCtx, cfg); err != nil {
			return nil, err
		}
		endpoint = m.cdpEndpoint
	}
	ws, err := dialWS(startCtx, endpoint)
	if err != nil {
		m.killProcessLocked()
		return nil, err
	}
	cdp := newCDPClient(ws, m.handleCDPEvent)
	m.cdpPtr.Store(cdp)
	// Track target creation/destruction for crash fast-fail.
	_, _ = cdp.call(startCtx, "", "Target.setDiscoverTargets", map[string]any{"discover": true})
	// Default (main) context download pin. Isolated contexts
	// get their own in createSessionTarget — CDP download
	// behaviour does not inherit across contexts. A failure
	// here is logged, never silent: downloads would otherwise
	// cancel (headless) or land uncontrolled (headed).
	if err := applyDownloadBehavior(startCtx, cdp, m.downloadDirLocked(cfg), ""); err != nil {
		m.appendLog(ActionLogEntry{Action: "download_behavior_failed", OK: false,
			Code: errCode(err), Detail: redactDetail(err.Error(), 240)})
	}
	if raw, err := cdp.call(startCtx, "", "Browser.getVersion", nil); err == nil {
		var v struct {
			UserAgent string `json:"userAgent"`
		}
		if json.Unmarshal(raw, &v) == nil {
			m.userAgent = v.UserAgent
		}
	}
	m.startedAt = time.Now()
	m.touchLocked()
	m.updateStatusCacheLocked()
	m.appendLog(ActionLogEntry{Action: "browser_start", OK: true,
		Detail: fmt.Sprintf("headless=%v", m.effectiveHeadless(cfg))})
	return cdp, nil
}

// effectiveHeadless: cfg decides, except a confirmed handoff
// forces a visible window for the relaunched process.
func (m *Manager) effectiveHeadless(cfg Config) bool {
	return cfg.Headless && !m.forceHeaded
}

func (m *Manager) gracePeriod() time.Duration {
	if m.launchGrace > 0 {
		return m.launchGrace
	}
	return 10 * time.Second
}

func (m *Manager) cooldownPeriod() time.Duration {
	if m.launchCooldown > 0 {
		return m.launchCooldown
	}
	return 15 * time.Second
}

// profileForKernel: profiles are per browser family
// (<root>/edge|chrome|chromium). Edge and Chrome writing the
// same user-data-dir pollutes it (crashpad "Settings version
// is not 1") and makes later launches unreliable. Unknown
// executables get their own bucket too. The legacy flat
// profile (pre-split) is left untouched on disk.
func profileForKernel(root, exe string) (string, error) {
	kernel := ClassifyKernel(exe)
	if kernel == "" {
		kernel = "other"
	}
	return resolveProfileDir(filepath.Join(root, kernel))
}

// launchLocked starts ONE candidate per round. The old loop
// tried every candidate x {persistent,temp} profile in a
// single navigate; on Windows each headed attempt really opens
// a window, so one failed navigate sprayed up to four blank
// windows and agent retries multiplied them. Now: one launch,
// then a cooldown during which further attempts fail fast
// without opening anything; the next round rotates to the
// next candidate (a broken Edge install still reaches Chrome,
// just not in the same round). Caller holds procSem.
func (m *Manager) launchLocked(ctx context.Context, cfg Config) error {
	if until := m.launchCooldownTil; time.Now().Before(until) {
		return &Error{Code: errcode.BrowserLaunchFailed, Retryable: false,
			Message: fmt.Sprintf("The browser just failed to start and is in cooldown (about %d seconds left); no new window was opened this time, to avoid blank-window spam. Do not retry immediately: close leftover mini-browser blank windows first, then wait for the cooldown or press stop on the browser page and retry. Last failure: %s",
				int(time.Until(until).Seconds())+1, m.lastLaunchFailure)}
	}
	root, err := resolveProfileDir(cfg.ProfileDir)
	if err != nil {
		return err
	}
	m.ownProfile = cfg.ProfileDir == ""
	m.profileFallback = false
	m.profileRoot = root
	if dir := m.downloadDirLocked(cfg); dir != "" {
		_ = os.MkdirAll(dir, 0o700)
	}
	candidates := cfg.Candidates
	var searched []string
	if len(candidates) == 0 {
		var err error
		candidates, searched, err = FindBrowserCandidatesForKernel(cfg.Executable, cfg.Kernel)
		if err != nil {
			return err
		}
	}
	if len(candidates) == 0 {
		return &Error{Code: errcode.BrowserNotFound, Message: "No usable browser kernel found"}
	}
	idx := m.nextCandidate % len(candidates)
	exe := candidates[idx]
	profile, err := profileForKernel(root, exe)
	if err != nil {
		return err
	}
	m.profileDir = profile
	// Profile occupancy self-heal (orphan instance holding the
	// persistent profile): if a previous round was handed off
	// to a residual instance, or the profile is occupied now,
	// this round goes straight to a temp profile — zero wasted
	// windows. Login state is not carried over; surfaced.
	useTemp := m.pendingTempProfile && cfg.ProfileDir != ""
	if cfg.ProfileDir != "" && !useTemp {
		occupied := false
		if _, verdict := inspectProfileOrphan(profile); verdict != orphanNone {
			occupied = !m.cleanOwnOrphan(ctx, profile)
		}
		// Legacy flat profile (pre per-kernel split): a residual
		// instance may still hold the root itself.
		if !occupied {
			if _, verdict := inspectProfileOrphan(root); verdict != orphanNone {
				occupied = !m.cleanOwnOrphan(ctx, root)
			}
		}
		if occupied {
			useTemp = true
		} else {
			clearStaleProfileMarkers(profile)
		}
	}
	if useTemp {
		tmpRoot, terr := resolveProfileDir("")
		if terr != nil {
			return terr
		}
		tmp, terr := profileForKernel(tmpRoot, exe)
		if terr != nil {
			return terr
		}
		m.appendLog(ActionLogEntry{Action: "browser_profile_fallback", OK: true,
			Detail: "persistent profile occupied by a residual instance; using a temporary profile for this run (login state not carried over)"})
		m.ownProfile = true
		m.profileFallback = true
		m.profileRoot = tmpRoot
		m.profileDir = tmp
		profile = tmp
	}
	endpoint, attemptErr := m.launchOneLocked(ctx, cfg, exe, profile)
	if attemptErr == nil {
		m.exePath = exe
		m.cdpEndpoint = endpoint
		m.nextCandidate = idx // stick with the candidate that works
		m.pendingTempProfile = false
		m.launchCooldownTil = time.Time{}
		m.lastLaunchFailure = ""
		if !m.adopted && m.cmd != nil && m.cmd.Process != nil {
			writeLaunchRecord(profile, launchRecord{
				PID: m.cmd.Process.Pid, Exe: exe, Profile: profile,
				Port: m.port, LeverPID: os.Getpid(), StartedAt: time.Now(),
			})
		}
		if err := m.verifyIsolatedProfileLocked(profile); err != nil {
			m.killProcessLocked()
			m.armLaunchCooldown(err.Error())
			return err
		}
		return nil
	}
	// Failure: exactly one window may have opened. Rotate to
	// the next candidate for the next round, remember a
	// singleton handoff so that round uses a temp profile, and
	// cool down so agent retries cannot spray windows.
	var la *launchAttemptError
	handoff := errors.As(attemptErr, &la) && la.handoff
	own, fb, proot := m.ownProfile, m.profileFallback, m.profileRoot
	m.killProcessLocked()
	m.profileDir = profile
	m.profileRoot = proot
	m.ownProfile = own
	m.profileFallback = fb
	m.nextCandidate = idx + 1
	if handoff && cfg.ProfileDir != "" && !useTemp {
		m.pendingTempProfile = true
	}
	msg := "Browser launch failed (only one candidate was tried this round, to avoid blank-window spam): " + attemptErr.Error()
	if useTemp {
		msg += "; the persistent profile is held by a leftover instance, so this round already retried with a temporary profile (login state not carried over) and still failed"
	}
	if len(searched) > 0 {
		msg += "; searched paths: " + strings.Join(searched, ", ")
	}
	msg += ". Do not retry immediately: close leftover mini-browser blank windows first (or end the matching msedge/chrome process in Task Manager) and wait for the cooldown" +
		" (next time it automatically tries the next candidate/temporary profile; it never takes over the daily browser). You can also verify the kernel with the trial-launch check on the settings page, or point browser.executable at msedge.exe/chrome.exe"
	m.armLaunchCooldown(msg)
	return &Error{Code: errcode.BrowserLaunchFailed, Message: msg, Retryable: false}
}

func (m *Manager) armLaunchCooldown(failure string) {
	m.launchCooldownTil = time.Now().Add(m.cooldownPeriod())
	m.lastLaunchFailure = failure
}

// ClearLaunchCooldown resets the launch circuit breaker (user
// pressed stop / changed settings: an explicit human action
// may retry immediately).
func (m *Manager) ClearLaunchCooldown() {
	release, err := m.acquireProc(context.Background())
	if err != nil {
		return
	}
	defer release()
	m.launchCooldownTil = time.Time{}
	m.lastLaunchFailure = ""
}

var (
	errProfileOccupied = errors.New("browser profile occupied")
	errLaunchExhausted = errors.New("all browser candidates failed")
)

type launchAttemptError struct {
	msg     string
	handoff bool
}

func (e *launchAttemptError) Error() string { return e.msg }

func profileOccupied(profile string) bool {
	raw, err := os.ReadFile(filepath.Join(profile, "DevToolsActivePort"))
	if err != nil {
		return false
	}
	port := strings.TrimSpace(strings.SplitN(string(raw), "\n", 2)[0])
	if port == "" || !validPort(port) {
		return false
	}
	client := &http.Client{Timeout: 800 * time.Millisecond}
	resp, err := client.Get("http://127.0.0.1:" + port + "/json/version")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func clearStaleProfileMarkers(profile string) {
	_ = os.Remove(filepath.Join(profile, "DevToolsActivePort"))
}

// cdpVersionAt probes one loopback CDP port; returns the
// websocket URL when the endpoint answers /json/version.
func cdpVersionAt(client *http.Client, port int) string {
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/json/version", port))
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var v struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerURL"`
	}
	if json.Unmarshal(body, &v) == nil {
		return v.WebSocketDebuggerURL
	}
	return ""
}

// fatalLaunchClass: stderr classes where waiting cannot help
// (policy/permission/missing dependency/...). Everything else
// — clean exit, profile lock, unknown crashpad noise — gets
// the Windows grace window below.
func fatalLaunchClass(code string) bool {
	switch code {
	case "policy_blocked", "remote_debugging_blocked", "permission_denied",
		"missing_dependency", "sandbox_failed", "bad_executable",
		"no_display", "disk_full":
		return true
	}
	return false
}

func (m *Manager) launchOneLocked(ctx context.Context, cfg Config, exe, profile string) (string, error) {
	port, err := freeLoopbackPort()
	if err != nil {
		return "", fmt.Errorf("%s: cannot allocate a loopback CDP port", exe)
	}
	m.port = port
	m.adopted = false
	launchCfg := cfg
	launchCfg.Headless = m.effectiveHeadless(cfg)
	args, err := buildLaunchArgs(profile, port, launchCfg)
	if err != nil {
		return "", err // proxy config error
	}
	proxy, _ := parseProxyURL(cfg.ProxyURL) // validated above
	cmd := exec.Command(exe, args...)
	setProcessGroup(cmd)
	cmd.Stdout = io.Discard
	stderr := &tailBuffer{max: 4096}
	cmd.Stderr = stderr
	m.launchStderr = stderr
	m.launching.Store(true)
	defer m.launching.Store(false)
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("%s: start failed (%s): %v", exe,
			classifyLaunchFailure(err.Error(), launchCfg.Headless), err)
	}
	m.cmd = cmd
	done := make(chan struct{})
	m.cmdDone = done
	m.procDead.Store(false)
	m.stopping.Store(false)
	pid := cmd.Process.Pid
	go func() {
		waitErr := cmd.Wait()
		m.cmdWaitErr = waitErr
		close(done)
		// Crash/close detection is deferred to onProcessExit,
		// which ignores the Windows launcher-exit case while a
		// launch grace window is still open (launching flag).
		m.onProcessExit(pid, waitErr)
	}()
	client := &http.Client{Timeout: 2 * time.Second}
	exited := false
	var exitErr error
	var graceDeadline time.Time
	for {
		if ws := cdpVersionAt(client, port); ws != "" {
			if exited {
				// Windows launcher forwarded/self-restarted and
				// the real browser bound our CDP port after the
				// launcher exited: adopt it. Liveness follows
				// the CDP socket from here.
				m.adopted = true
				m.procDead.Store(false)
				m.appendLog(ActionLogEntry{Action: "browser_launcher_adopted", OK: true,
					Detail: fmt.Sprintf("launcher pid=%d exited during startup but CDP came up on the allocated port within the grace window; adopted the relaunched browser process", pid)})
			}
			return ws, nil
		}
		if exited {
			// Singleton forwarding evidence: the profile's
			// DevToolsActivePort answers on a DIFFERENT port —
			// a residual instance owns this profile and our
			// window request was forwarded to it. Stop now;
			// do not try more candidates/profiles this round.
			if dport, _ := readDevToolsActivePort(profile); dport != 0 && dport != port &&
				cdpVersionAt(client, dport) != "" {
				return "", &launchAttemptError{handoff: true,
					msg: fmt.Sprintf("%s: the launcher exited and the profile DevToolsActivePort points at leftover-instance port %d (singleton forwarding — the window opened inside the leftover instance; no independent browser really started)%s",
						exe, dport, stderrSuffix(stderr, proxy))}
			}
			if time.Now().After(graceDeadline) {
				detail := "exit ok (code 0)"
				if exitErr != nil {
					detail = exitErr.Error()
				}
				hint := ""
				if exitErr == nil {
					hint = "; the window was likely handed to an already-running instance with the same profile (a leftover mini-browser process holds the profile), CDP never became ready within the grace period, and no independent window really started"
				}
				locked := classifyLaunchFailureDetail(stderr.String(), launchCfg.Headless).Code == "profile_locked"
				return "", &launchAttemptError{handoff: exitErr == nil || locked,
					msg: fmt.Sprintf("%s: exited during startup (%s; classification: %s)%s%s", exe, detail,
						classifyLaunchFailure(stderr.String()+" "+detail, launchCfg.Headless), hint, stderrSuffix(stderr, proxy))}
			}
		}
		select {
		case <-ctx.Done():
			if exited {
				locked := classifyLaunchFailureDetail(stderr.String(), launchCfg.Headless).Code == "profile_locked"
				return "", &launchAttemptError{handoff: exitErr == nil || locked,
					msg: fmt.Sprintf("%s: the launcher exited and CDP never became ready within the grace/startup limit (classification: %s)%s", exe,
						classifyLaunchFailure(stderr.String(), launchCfg.Headless), stderrSuffix(stderr, proxy))}
			}
			return "", fmt.Errorf("%s: CDP did not become ready within the limit (%s)%s", exe,
				classifyLaunchFailure(stderr.String(), launchCfg.Headless), stderrSuffix(stderr, proxy))
		case <-done:
			if !exited {
				exited = true
				exitErr = m.cmdWaitErr
				// Fatal classes fail fast; everything else gets
				// ~10s for the relaunched process to bind CDP.
				// Linux Chrome never forwards/self-restarts, so
				// this path is Windows-shaped and was invisible
				// to VM tests that equated exit with failure.
				cls := classifyLaunchFailureDetail(stderr.String(), launchCfg.Headless).Code
				switch {
				case fatalLaunchClass(cls):
					graceDeadline = time.Now()
				case exitErr == nil || cls == "profile_locked":
					// Clean launcher exit = Windows forwarding /
					// self-restart shape: full grace.
					graceDeadline = time.Now().Add(m.gracePeriod())
				default:
					// Nonzero crash: brief grace only, so real
					// failures surface fast.
					g := m.gracePeriod()
					if g > 2*time.Second {
						g = 2 * time.Second
					}
					graceDeadline = time.Now().Add(g)
				}
				done = nil // closed channel would spin the select
			}
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func stderrSuffix(stderr *tailBuffer, proxy *proxyConfig) string {
	tail := strings.TrimSpace(proxy.scrub(stderr.String()))
	if tail == "" {
		return "; stderr is empty"
	}
	return "; stderr tail: " + truncateStr(strings.ReplaceAll(tail, "\n", " / "), 300)
}

func (m *Manager) verifyIsolatedProfileLocked(profile string) error {
	deadline := time.Now().Add(2 * time.Second)
	mismatch := ""
	for {
		raw, err := os.ReadFile(filepath.Join(profile, "DevToolsActivePort"))
		if err == nil {
			first := strings.TrimSpace(strings.SplitN(string(raw), "\n", 2)[0])
			if first == fmt.Sprintf("%d", m.port) {
				return nil
			}
			mismatch = first
		}
		if time.Now().After(deadline) {
			if mismatch != "" && profileOccupied(profile) {
				return &Error{Code: errcode.BrowserProfileReused,
					Message:   fmt.Sprintf("Detected the browser reusing another instance/profile (DevToolsActivePort=%s in isolated directory %q does not match this CDP port %d); refusing to take it over. Close leftover mini-browser windows and retry; the daily Edge/Chrome is unaffected", profile, mismatch, m.port),
					Retryable: true}
			}
			// Mismatch pointing at a dead port is a stale
			// marker from a previous run, not a takeover:
			// our allocated CDP port answered, that is proof.
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func freeLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func (m *Manager) downloadDirLocked(cfg Config) string {
	if cfg.DownloadDir != "" {
		return cfg.DownloadDir
	}
	if m.profileRoot != "" {
		return filepath.Join(m.profileRoot, "downloads")
	}
	if m.profileDir != "" {
		return filepath.Join(m.profileDir, "downloads")
	}
	if cfg.ProfileDir != "" {
		return filepath.Join(cfg.ProfileDir, "downloads")
	}
	return ""
}

func (m *Manager) downloadDir() string {
	cfg := m.cfgSnapshot()
	if cfg.DownloadDir != "" {
		return cfg.DownloadDir
	}
	if ps, ok := m.statusCache.Load().(procStatus); ok && ps.profileDir != "" {
		return filepath.Join(ps.profileDir, "downloads")
	}
	if cfg.ProfileDir != "" {
		return filepath.Join(cfg.ProfileDir, "downloads")
	}
	return ""
}

// RecycleBlockReason reports why an automatic recycle (watchdog
// heal or idle close) must not stop the browser right now, or ""
// when stopping is safe. Explicit user/settings stops do not go
// through this guard — only automatic reclamation does.
//
// Blocked while: a page operation is in flight; a session is in
// a transitional lifecycle state (initializing/navigating/
// waiting_user/recovering/closing); a session is under handoff
// control (handoff_pending/user_controlled/paused — the user may
// be typing a login or solving a captcha with no agent activity
// for minutes); or a browser approval is pending/approved
// awaiting the human decision or the agent's bound retry. A
// A ready, agent-controlled, navigated session touched within
// the idle window is NOT idle: it is the tool-call gap of an
// active task (local model thinking between screenshot and
// click). Recycling then kills the page mid-task — the
// 2027-01-02 Gemini run lost its session exactly there.
// Only a session untouched for the full idle window (or never
// navigated) is reclaimable.
func (m *Manager) RecycleBlockReason() string {
	if n := m.activeOps.Load(); n > 0 {
		return fmt.Sprintf("%d browser operation(s) in flight", n)
	}
	m.sessionsMu.Lock()
	sessions := make([]*browserSession, 0, len(m.sessions))
	for _, s := range m.sessions {
		sessions = append(sessions, s)
	}
	m.sessionsMu.Unlock()
	for _, s := range sessions {
		if c := s.controlState(); c != ControlAgent {
			return fmt.Sprintf("session %q is %s (handoff in progress)", s.id, c)
		}
		switch st := s.getState(); st {
		case StateInitializing, StateNavigating, StateWaitingUser, StateRecovering, StateClosing:
			return fmt.Sprintf("session %q is %s (active)", s.id, st)
		}
		info := s.info()
		if info.Navigated && info.State == StateReady {
			window := m.cfgSnapshot().IdleTimeout
			if window <= 0 {
				window = 5 * time.Minute
			}
			if age := time.Since(info.LastUsedAt); age < window {
				return fmt.Sprintf("session %q is in an active task tool-call gap (last used %s ago, idle window %s)", s.id, age.Round(time.Second), window)
			}
		}
	}
	if m.approvals != nil {
		if n := m.approvals.liveCount(); n > 0 {
			return fmt.Sprintf("%d browser approval(s) pending/approved awaiting decision or retry", n)
		}
	}
	return ""
}

// StopIfIdle is Stop for automatic reclamation (watchdog heal,
// idle close): it re-checks RecycleBlockReason and, when blocked,
// leaves the browser running and returns the reason instead of
// stopping. The guard is checked again after the lifecycle lock
// is taken inside Stop's path via the pre-check here plus
// activeOps, so an operation that started after the first check
// still blocks the stop.
func (m *Manager) StopIfIdle(ctx context.Context) (stopped bool, reason string, err error) {
	return m.stopIfIdleCause(ctx, "watchdog_recycle")
}

// stopIfIdleCause is StopIfIdle with the close cause recorded
// on every session it closes (watchdog_recycle|idle_timeout),
// plus a success log naming the closed sessions and their
// last URLs — a heal that actually stopped something must be
// as visible as one that was skipped.
func (m *Manager) stopIfIdleCause(ctx context.Context, cause string) (stopped bool, reason string, err error) {
	if reason := m.RecycleBlockReason(); reason != "" {
		m.appendLog(ActionLogEntry{Action: "browser_recycle_skipped", OK: true,
			Detail: "automatic recycle skipped: " + reason})
		return false, reason, nil
	}
	var closed []string
	for _, info := range m.ListSessions(OwnerFrontend) {
		if info.State != StateClosed {
			closed = append(closed, fmt.Sprintf("%s(last_url=%s)", info.ID, info.URL))
		}
	}
	if err := m.stopWithCause(ctx, cause); err != nil {
		return false, "", err
	}
	m.appendLog(ActionLogEntry{Action: "browser_recycle", OK: true,
		Detail: fmt.Sprintf("cause=%s closed sessions: %s", cause, strings.Join(closed, ", "))})
	return true, "", nil
}

// touch records activity and re-arms the idle-close timer. The
// idle callback never stops the browser under an active
// operation, handoff or pending approval; it re-arms instead
// and records why the close was skipped.
func (m *Manager) touch() {
	m.lastUsed.Store(time.Now().UnixNano())
	cfg := m.cfgSnapshot()
	m.idleMu.Lock()
	defer m.idleMu.Unlock()
	if m.idleTimer != nil {
		m.idleTimer.Stop()
		m.idleTimer = nil
	}
	if cfg.IdleTimeout > 0 && m.cdp() != nil {
		m.idleTimer = time.AfterFunc(cfg.IdleTimeout, func() {
			if reason := m.RecycleBlockReason(); reason != "" {
				m.appendLog(ActionLogEntry{Action: "browser_idle_close_skipped", OK: true,
					Detail: "idle close skipped: " + reason + "; re-checking after another idle period"})
				m.touch() // re-arm; never close under handoff/approval/activity
				return
			}
			_, _, _ = m.stopIfIdleCause(context.Background(), "idle_timeout")
		})
	}
}

func (m *Manager) touchLocked() { m.touch() }

func (m *Manager) processAlive() bool {
	if m.adopted {
		c := m.cdp()
		return c != nil && !c.isClosed()
	}
	return !m.procDead.Load()
}

func (m *Manager) processAliveLocked() bool {
	if m.adopted {
		c := m.cdp()
		return c == nil || !c.isClosed() // pre-dial: grace already proved CDP
	}
	if m.cmd == nil || m.cmdDone == nil {
		return true // attach mode: CDP liveness decides
	}
	select {
	case <-m.cmdDone:
		return false
	default:
		return true
	}
}

func (m *Manager) updateStatusCacheLocked() {
	ps := procStatus{
		running:         m.cdp() != nil && !m.cdp().isClosed() && m.processAliveLocked(),
		headless:        m.effectiveHeadless(m.cfgSnapshot()),
		exePath:         m.exePath,
		userAgent:       m.userAgent,
		profileDir:      m.profileDir,
		profileFallback: m.profileFallback,
		port:            m.port,
		startedAt:       m.startedAt,
	}
	if m.cmd != nil && m.cmd.Process != nil {
		ps.pid = m.cmd.Process.Pid
	}
	m.statusCache.Store(ps)
}

// Stop closes the browser process and every session (idle close,
// shutdown, user request, module switch off). With CDPEndpoint
// attach mode it only disconnects. The persistent profile on disk
// is never deleted.
func (m *Manager) Stop(ctx context.Context) error {
	return m.stopWithCause(ctx, "user_closed")
}

func (m *Manager) stopWithCause(ctx context.Context, cause string) error {
	release, err := m.acquireProc(ctx)
	if err != nil {
		return err
	}
	defer release()
	if m.cdp() == nil && m.cmd == nil {
		m.markAllSessionsClosed(cause)
		return nil
	}
	cfg := m.cfgSnapshot()
	if c := m.cdp(); c != nil && cfg.CDPEndpoint == "" {
		closeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, _ = c.call(closeCtx, "", "Browser.close", nil)
		cancel()
	}
	m.killProcessLocked()
	m.launchCooldownTil = time.Time{}
	m.lastLaunchFailure = ""
	m.markAllSessionsClosed(cause)
	m.appendLog(ActionLogEntry{Action: "browser_stop", OK: true})
	return nil
}

func (m *Manager) markAllSessionsClosed(cause string) {
	m.sessionsMu.Lock()
	defer m.sessionsMu.Unlock()
	for _, s := range m.sessions {
		s.markCloseCause(cause)
		if s.id == MainSessionID {
			if _, last := s.closeInfo(); last != "" && last != "about:blank" {
				m.lastMainURL = last
				m.lastMainOwner = s.getOwner().key()
				m.lastMainCause = cause
			}
		}
		s.dead.Store(true)
		// closing/failed/ready all funnel to closed on stop;
		// force past the transition table for terminal states
		// the table routes via closing.
		s.infoMu.Lock()
		s.state = StateClosed
		s.navigated = false
		s.infoMu.Unlock()
	}
	m.mainTargetID = ""
}

// killProcessLocked tears down CDP + process. Caller holds
// procSem. Sessions are marked dead/failed (not closed) so a
// later navigate can recover them on the relaunched process.
func (m *Manager) killProcessLocked() {
	m.stopping.Store(true)
	defer m.stopping.Store(false)
	m.idleMu.Lock()
	if m.idleTimer != nil {
		m.idleTimer.Stop()
		m.idleTimer = nil
	}
	m.idleMu.Unlock()
	if m.adopted {
		// Not our child: ask it to close over CDP (existing
		// client, or dial the endpoint when teardown happens
		// before ensureProcess connected). Never kill by name.
		closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if c := m.cdp(); c != nil {
			_, _ = c.call(closeCtx, "", "Browser.close", nil)
		} else if m.cdpEndpoint != "" {
			if ws, err := dialWS(closeCtx, m.cdpEndpoint); err == nil {
				c := newCDPClient(ws, nil)
				_, _ = c.call(closeCtx, "", "Browser.close", nil)
				c.close()
			}
		}
		cancel()
		m.adopted = false
	}
	m.forceHeaded = false
	if c := m.cdp(); c != nil && c.worker != nil {
		// Ordered teardown, never kill first: worker closes
		// contexts, then browser, then exits; the process
		// wait below is the supervisor timeout fallback.
		shutCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		_, _ = c.worker.call(shutCtx, "shutdown", map[string]any{})
		cancel()
	}
	if c := m.cdp(); c != nil {
		c.close()
		m.cdpPtr.Store(nil)
	}
	hadCmd := m.cmd != nil && m.cmd.Process != nil
	ownPid := 0
	if hadCmd {
		ownPid = m.cmd.Process.Pid
	}
	if m.cmd != nil && m.cmd.Process != nil {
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
	if hadCmd && m.profileDir != "" {
		// Only our own record: an orphan's record is the proof
		// that lets a later launch clean it up.
		removeLaunchRecord(m.profileDir, ownPid)
	}
	m.port = 0
	m.procDead.Store(false)
	if m.ownProfile && m.profileRoot != "" {
		os.RemoveAll(m.profileRoot)
		m.profileDir = ""
		m.profileRoot = ""
		m.ownProfile = false
	}
	m.profileFallback = false
	m.sessionsMu.Lock()
	for _, s := range m.sessions {
		if s.getState() != StateClosed {
			s.dead.Store(true)
			s.transition(StateFailed)
		}
	}
	m.mainTargetID = ""
	m.sessionsMu.Unlock()
	m.updateStatusCacheLocked()
}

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
