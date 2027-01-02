package browser

// Browser 2.0 Phase 4: recovery governance.
//
// Rules enforced here and in withSession:
//   - Crash/connection loss is detected fast (Inspector.
//     targetCrashed, Target.targetDestroyed, CDP socket close,
//     browser process exit) and marks sessions dead locally —
//     calls are never sent into a dead session to hang.
//   - Idempotent reads (snapshot/a11y/screenshot/source/wait)
//     may be retried exactly once after the process/target is
//     rebuilt. Non-idempotent actions (click/type/press/mouse)
//     are NEVER blindly retried: if the connection died while
//     one was in flight its outcome is unknown (it may have
//     executed), and the error says so explicitly with
//     browser_action_outcome_unknown so the caller re-observes
//     before deciding. Navigate (an explicit GET we initiated)
//     retries once.
//   - Restart recovery: the persistent main session keeps its
//     profile/login state across a process restart and restores
//     its last URL on the next read; isolated sessions cannot
//     survive a process death (their context is gone) and say
//     so instead of silently reopening an anonymous page.
//   - Orphan cleanup only ever touches a process Lever itself
//     launched: ownership must be proven by the launch record
//     in our profile AND a live command line naming our exact
//     profile dir. Anything unverifiable is left alone and the
//     temp-profile fallback is used (existing behaviour).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"lever/internal/infrastructure/errcode"
)

// isConnectionLost reports whether err means the browser/CDP
// connection died (process crash, socket close, session gone),
// as opposed to a page/policy/approval error.
func isConnectionLost(err error) bool {
	var be *Error
	if !errors.As(err, &be) {
		return false
	}
	return be.Code == errcode.BrowserCDPClosed || be.CDPCode == -32001
}

// idempotentTool: safe to re-run once after rebuilding the
// process/target because it only observes (or, for navigate,
// loads an explicit URL we chose).
func idempotentTool(tool string) bool {
	switch tool {
	case "browser_snapshot", "browser_a11y_snapshot",
		"browser_screenshot", "browser_screenshot_grid",
		"browser_source", "browser_wait", "browser_navigate":
		return true
	}
	return false
}

// nonIdempotentTool: executing twice could double-submit, so a
// mid-flight connection loss is reported as outcome-unknown.
func nonIdempotentTool(tool string) bool {
	switch tool {
	case "browser_click", "browser_type", "browser_press", "browser_mouse":
		return true
	}
	return false
}

func outcomeUnknownError(tool string, cause error) *Error {
	return &Error{Code: errcode.BrowserOutcomeUnknown, Retryable: false,
		Message: fmt.Sprintf("Browser connection dropped during %s (page crash/process exit): the action may or may not have executed, and Lever did not auto-retry to avoid a duplicate submit. Confirm the page state with browser_snapshot/browser_a11y_snapshot before deciding whether to redo it. Original error: %v", tool, cause)}
}

func connectionLostError(tool string, cause error) *Error {
	return &Error{Code: errcode.BrowserConnectionLost, Retryable: true,
		Message: fmt.Sprintf("Browser connection dropped during %s (page crash/process exit); the session is marked invalid. The next browser_navigate restarts the browser and recovers (main-session login state kept; isolated sessions must be reopened). Original error: %v", tool, cause)}
}

// onProcessExit runs when the launched browser process exits.
// Intentional stops set stopping first and are ignored here.
// A real crash/close marks every session dead immediately so
// the next operation recovers instead of hanging on CDP.
func (m *Manager) onProcessExit(cmdPid int, waitErr error) {
	if m.stopping.Load() {
		return
	}
	if m.launching.Load() {
		// Windows launcher exit during startup: the real
		// browser may still bind CDP inside the grace window
		// (launchOneLocked decides). Marking sessions dead /
		// closing CDP here would kill the adopted process.
		m.appendLog(ActionLogEntry{Action: "browser_launcher_exited", OK: true,
			Detail: fmt.Sprintf("launcher pid=%d exited during startup; waiting out the CDP grace window before judging", cmdPid)})
		return
	}
	m.procDead.Store(true)
	if c := m.cdp(); c != nil {
		c.close() // unblock pending CDP calls fast
	}
	m.sessionsMu.Lock()
	for _, s := range m.sessions {
		if s.getState() != StateClosed {
			s.markCloseCause("crash")
			s.dead.Store(true)
			s.transition(StateFailed)
		}
	}
	m.sessionsMu.Unlock()
	detail := "exit ok (code 0)"
	if waitErr != nil {
		detail = waitErr.Error()
	}
	m.appendLog(ActionLogEntry{Action: "browser_process_exited", OK: false,
		Code:   errcode.BrowserConnectionLost,
		Detail: fmt.Sprintf("pid=%d %s; sessions marked failed, next navigate restarts (main profile/login kept, isolated contexts lost)", cmdPid, detail)})
	if ps, ok := m.statusCache.Load().(procStatus); ok {
		ps.running = false
		m.statusCache.Store(ps)
	}
}

// restoreMainURL reloads the main session's last URL after its
// target/process was rebuilt, so a read after a crash observes
// the page the user was on (login state comes from the
// persistent profile). Only policy-valid http(s) URLs restore.
func (m *Manager) restoreMainURL(ctx context.Context, cdp *cdpClient, sess *browserSession, last string) error {
	if sess.kind != SessionPersistent {
		return nil
	}
	if last == "" {
		sess.infoMu.RLock()
		last = sess.url
		sess.infoMu.RUnlock()
	}
	if last == "" || last == "about:blank" {
		return nil
	}
	u, err := m.Policy().ValidateNavigationURL(ctx, last)
	if err != nil {
		return nil // never restore into a now-forbidden target
	}
	cdpSessionID, _, _ := sess.cdpIDs()
	raw, err := cdp.call(ctx, cdpSessionID, "Page.navigate", map[string]any{"url": u.String()})
	if err != nil {
		return err
	}
	var nav struct {
		ErrorText string `json:"errorText"`
	}
	if json.Unmarshal(raw, &nav) == nil && nav.ErrorText != "" {
		sess.infoMu.Lock()
		sess.navigated = true
		sess.url = u.String()
		sess.infoMu.Unlock()
		sess.setNetError(nav.ErrorText)
		return &Error{Code: errcode.BrowserNavigationFailed, Retryable: true,
			Message: fmt.Sprintf("Reopening %s during restart recovery failed: %s", u.Host, nav.ErrorText)}
	}
	sess.setNetError("")
	sess.infoMu.Lock()
	sess.navigated = true
	sess.url = u.String()
	sess.infoMu.Unlock()
	// Wait for the navigation to actually commit: the fresh
	// target's new-tab page already reports readyState
	// complete, so readyState alone races the restore.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var href string
		if err := cdp.evaluate(ctx, cdpSessionID,
			`JSON.stringify(location.href)`, &href); err == nil &&
			(href == u.String() || strings.HasPrefix(href, u.Scheme+"://"+u.Host)) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	m.waitReady(ctx, cdp, sess, 10*time.Second)
	m.appendLog(ActionLogEntry{Action: "session_restored", SessionID: sess.id, OK: true,
		URL: u.String(), Detail: "main session restored last URL after browser restart (persistent profile)"})
	return nil
}

// ---- Lever-owned orphan governance ----

// launchRecord proves a profile-occupying process is ours: it
// is written into the isolated profile at launch (0600) and
// removed on clean stop. It contains no secrets.
type launchRecord struct {
	PID       int       `json:"pid"`
	Exe       string    `json:"exe"`
	Profile   string    `json:"profile"`
	Port      int       `json:"port"`
	LeverPID  int       `json:"lever_pid"`
	StartedAt time.Time `json:"started_at"`
}

const launchRecordName = ".lever-launch.json"

func writeLaunchRecord(profile string, rec launchRecord) {
	raw, err := json.Marshal(rec)
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(profile, launchRecordName), raw, 0o600)
}

func readLaunchRecord(profile string) (launchRecord, bool) {
	raw, err := os.ReadFile(filepath.Join(profile, launchRecordName))
	if err != nil {
		return launchRecord{}, false
	}
	var rec launchRecord
	if json.Unmarshal(raw, &rec) != nil || rec.PID <= 0 {
		return launchRecord{}, false
	}
	return rec, true
}

func removeLaunchRecord(profile string, pid int) {
	rec, ok := readLaunchRecord(profile)
	if ok && (pid == 0 || rec.PID == pid) {
		_ = os.Remove(filepath.Join(profile, launchRecordName))
	}
}

// orphanVerdict is the outcome of inspecting a profile occupant.
type orphanVerdict int

const (
	orphanNone       orphanVerdict = iota // profile not occupied
	orphanOurs                            // proven Lever-launched: may clean
	orphanUnverified                      // occupied, ownership unproven: hands off
)

// inspectProfileOrphan decides whether the process holding our
// profile is provably a Lever-launched orphan. Occupancy is
// proven by our launch record + the recorded PID alive + its
// live command line naming this exact profile dir (current
// Chrome does not reliably write DevToolsActivePort, so that
// file alone cannot be the occupancy signal; it is still
// honoured when present). If the Lever process that launched
// it is a different, still-live Lever, the browser is not an
// orphan: hands off. Any proof gap = unverified = never killed.
func inspectProfileOrphan(profile string) (launchRecord, orphanVerdict) {
	rec, ok := readLaunchRecord(profile)
	if !ok {
		if profileOccupied(profile) {
			return launchRecord{}, orphanUnverified
		}
		return launchRecord{}, orphanNone
	}
	abs, err := filepath.Abs(profile)
	if err != nil {
		return rec, orphanUnverified
	}
	recAbs, err := filepath.Abs(rec.Profile)
	if err != nil || !samePath(recAbs, abs) {
		return rec, orphanUnverified
	}
	cmdline, err := processCmdline(rec.PID)
	if err != nil || cmdline == "" {
		return rec, orphanNone // recorded browser is gone
	}
	if !cmdlineUsesProfile(cmdline, abs) {
		return rec, orphanUnverified
	}
	if rec.LeverPID > 0 && rec.LeverPID != os.Getpid() {
		if _, err := processCmdline(rec.LeverPID); err == nil {
			return rec, orphanUnverified // another live Lever owns it
		}
	}
	return rec, orphanOurs
}

func samePath(a, b string) bool {
	a = strings.TrimRight(strings.ReplaceAll(a, "\\", "/"), "/")
	b = strings.TrimRight(strings.ReplaceAll(b, "\\", "/"), "/")
	return strings.EqualFold(a, b)
}

// cmdlineUsesProfile checks --user-data-dir=<profile> (or the
// space-separated form) in a process command line. The profile
// path must match as a whole argument value, not a prefix of a
// longer path.
func cmdlineUsesProfile(cmdline, profile string) bool {
	profile = strings.TrimRight(profile, `/\`)
	for _, flag := range []string{"--user-data-dir=", "--user-data-dir "} {
		idx := 0
		for {
			i := strings.Index(cmdline[idx:], flag)
			if i < 0 {
				break
			}
			rest := cmdline[idx+i+len(flag):]
			rest = strings.TrimLeft(rest, `"'`)
			// Argument ends at whitespace or a closing quote.
			end := len(rest)
			for j, r := range rest {
				if r == ' ' || r == '\t' || r == '"' || r == '\'' || r == '\x00' {
					end = j
					break
				}
			}
			if samePath(rest[:end], profile) {
				return true
			}
			idx += i + len(flag)
		}
	}
	return false
}

// cleanOwnOrphan gracefully closes a proven Lever orphan via
// its loopback CDP endpoint (Browser.close), then waits for
// the profile to free up. It never kills by name/image, never
// touches an unverified process, and gives up (temp-profile
// fallback) if the orphan does not exit promptly.
func (m *Manager) cleanOwnOrphan(ctx context.Context, profile string) bool {
	rec, verdict := inspectProfileOrphan(profile)
	if verdict != orphanOurs {
		if verdict == orphanUnverified {
			m.appendLog(ActionLogEntry{Action: "browser_orphan_unverified", OK: true,
				Detail: "persistent profile occupied but ownership unproven (no matching Lever launch record/cmdline); leaving that process alone, temp-profile fallback applies"})
		}
		return false
	}
	endpoint := orphanCDPEndpoint(profile, rec)
	if endpoint == "" {
		return false
	}
	closeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ws, err := dialWS(closeCtx, endpoint)
	if err != nil {
		return false
	}
	cdp := newCDPClient(ws, nil)
	_, _ = cdp.call(closeCtx, "", "Browser.close", nil)
	cdp.close()
	// Wait (condition poll) for the profile to free and the
	// recorded pid to exit; bounded, then fall back.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !profileOccupied(profile) {
			if _, err := processCmdline(rec.PID); err != nil {
				removeLaunchRecord(profile, rec.PID)
				clearStaleProfileMarkers(profile)
				m.appendLog(ActionLogEntry{Action: "browser_orphan_cleaned", OK: true,
					Detail: fmt.Sprintf("closed Lever-owned orphan browser pid=%d holding the persistent profile; login profile reused", rec.PID)})
				return true
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(150 * time.Millisecond):
		}
	}
	m.appendLog(ActionLogEntry{Action: "browser_orphan_clean_timeout", OK: false,
		Detail: fmt.Sprintf("Lever-owned orphan pid=%d did not exit after Browser.close; temp-profile fallback applies (not force-killed by name)", rec.PID)})
	return false
}

// orphanCDPEndpoint finds the orphan's loopback CDP websocket:
// DevToolsActivePort when present, else the recorded port's
// /json/version (current Chrome may not write the file).
func orphanCDPEndpoint(profile string, rec launchRecord) string {
	if port, wsPath := readDevToolsActivePort(profile); port != 0 {
		return fmt.Sprintf("ws://127.0.0.1:%d%s", port, wsPath)
	}
	if rec.Port <= 0 {
		return ""
	}
	resp, err := profileVersionClient.Get(
		fmt.Sprintf("http://127.0.0.1:%d/json/version", rec.Port))
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var v struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if json.NewDecoder(resp.Body).Decode(&v) != nil {
		return ""
	}
	return v.WebSocketDebuggerURL
}

func readDevToolsActivePort(profile string) (int, string) {
	raw, err := os.ReadFile(filepath.Join(profile, "DevToolsActivePort"))
	if err != nil {
		return 0, ""
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) == 0 || !validPort(strings.TrimSpace(lines[0])) {
		return 0, ""
	}
	port := 0
	fmt.Sscanf(strings.TrimSpace(lines[0]), "%d", &port)
	wsPath := "/devtools/browser"
	if len(lines) > 1 && strings.HasPrefix(strings.TrimSpace(lines[1]), "/") {
		wsPath = strings.TrimSpace(lines[1])
	}
	return port, wsPath
}

// profileOccupiedHTTP is split out for tests that stub the
// version endpoint via a real loopback server.
var profileVersionClient = &http.Client{Timeout: 800 * time.Millisecond}
