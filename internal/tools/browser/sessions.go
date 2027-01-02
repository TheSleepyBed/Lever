// Session table, ownership leases and target wiring, plus CDP
// event dispatch to sessions. Split from manager.go; same
// package, no behaviour change. (session.go holds the per-session
// state machine; this file holds the Manager-side table.)
package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"lever/internal/infrastructure/errcode"
	"strings"
	"time"
)

// handleCDPEvent runs on the CDP readLoop: it must never block.
// Crash/destroy events mark the owning session dead so the next
// operation fails fast locally instead of hanging on a dead CDP
// session until timeout (Phase 1 prototype finding).
func (m *Manager) handleCDPEvent(cdpSessionID, method string, params json.RawMessage) {
	if method == "Fetch.requestPaused" {
		// Pre-request private-network guard (netguard.go):
		// every hop/subresource is validated before sending.
		m.handleFetchPaused(cdpSessionID, params)
		return
	}
	if strings.HasPrefix(method, "Fetch.") {
		m.handleFetchEvent(cdpSessionID, method, params)
		return
	}
	if method == "Network.webSocketCreated" {
		m.handleWebSocketCreated(cdpSessionID, params)
	}
	if strings.HasPrefix(method, "Browser.download") {
		m.handleDownloadEvent(method, params)
	}
	m.network.handle(cdpSessionID, method, params)
	m.errors.handleEvent(method, params)
	switch method {
	case "Inspector.targetCrashed":
		if sess := m.sessionByCDP(cdpSessionID); sess != nil {
			sess.markCloseCause("crash")
			sess.dead.Store(true)
			sess.transition(StateFailed)
			m.appendLog(ActionLogEntry{Action: "session_crashed", SessionID: sess.id,
				OK: false, Code: errcode.BrowserCDPClosed,
				Detail: "page crashed; session marked failed, next navigate recovers it"})
		}
	case "Target.targetDestroyed", "Target.detachedFromTarget":
		var p struct {
			TargetID  string `json:"targetId"`
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(params, &p)
		sess := m.sessionByCDP(cdpSessionID)
		if sess == nil && p.SessionID != "" {
			sess = m.sessionByCDP(p.SessionID)
		}
		if sess == nil && p.TargetID != "" {
			sess = m.sessionByTarget(p.TargetID)
		}
		if sess != nil && sess.getState() != StateClosing && sess.getState() != StateClosed {
			sess.markCloseCause("crash")
			sess.dead.Store(true)
			sess.transition(StateFailed)
		}
	}
}

func (m *Manager) sessionByCDP(cdpSessionID string) *browserSession {
	if cdpSessionID == "" {
		return nil
	}
	m.sessionsMu.Lock()
	defer m.sessionsMu.Unlock()
	for _, s := range m.sessions {
		if id, _, _ := s.cdpIDs(); id == cdpSessionID {
			return s
		}
	}
	return nil
}

func (m *Manager) sessionByTarget(targetID string) *browserSession {
	m.sessionsMu.Lock()
	defer m.sessionsMu.Unlock()
	for _, s := range m.sessions {
		if _, tid, _ := s.cdpIDs(); tid == targetID {
			return s
		}
	}
	return nil
}

// ---- session table, ownership, target wiring ----

// mainSessionRecord returns the main session record, creating or
// resurrecting it (after Stop) as needed. It does not claim the
// lease; claimMain does.
func (m *Manager) mainSessionRecord(owner Owner) (*browserSession, error) {
	m.sessionsMu.Lock()
	defer m.sessionsMu.Unlock()
	if s, ok := m.sessions[MainSessionID]; ok && s.getState() != StateClosed {
		return s, nil
	}
	s := newBrowserSession(MainSessionID, SessionPersistent, owner)
	m.sessions[MainSessionID] = s
	return s, nil
}

// claimMainLocked resolves the main-session lease for owner.
// Caller holds sessionsMu. The human frontend preempts; another
// agent holding a live lease yields browser_session_busy.
func (m *Manager) claimMainLocked(owner Owner) (*browserSession, error) {
	s, ok := m.sessions[MainSessionID]
	if !ok || s.getState() == StateClosed {
		s = newBrowserSession(MainSessionID, SessionPersistent, owner)
		m.sessions[MainSessionID] = s
		s.infoMu.Lock()
		s.leaseUntil = time.Now().Add(mainLeaseTTL)
		// Same-owner reopen after Stop/recycle: remember the
		// last page so OpenSession restores it instead of
		// landing on about:blank (a different owner, or the
		// frontend preempting, never inherits the URL).
		if m.lastMainURL != "" && m.lastMainOwner == owner.key() {
			s.url = m.lastMainURL
			s.closedURL = m.lastMainURL
			s.closeCause = m.lastMainCause
		}
		s.infoMu.Unlock()
		return s, nil
	}
	holder := s.getOwner()
	if holder.same(owner) || holder.Kind == "system" {
		s.infoMu.Lock()
		s.owner = owner
		s.leaseUntil = time.Now().Add(mainLeaseTTL)
		s.infoMu.Unlock()
		return s, nil
	}
	s.infoMu.RLock()
	leaseLive := time.Now().Before(s.leaseUntil) && s.getState() != StateFailed
	s.infoMu.RUnlock()
	if owner.Kind == "frontend" || !leaseLive {
		// Human takeover or expired lease: transfer. The page is
		// cleared on next target ensure (navigated=false forces a
		// fresh navigate before any read), so the previous
		// holder's page content never leaks to the new owner.
		s.infoMu.Lock()
		s.owner = owner
		s.leaseUntil = time.Now().Add(mainLeaseTTL)
		s.navigated = false
		s.url, s.title = "", ""
		s.infoMu.Unlock()
		s.dead.Store(true) // force target re-ensure + blanking
		m.appendLog(ActionLogEntry{Action: "session_lease_transfer", SessionID: MainSessionID, OK: true,
			Detail: fmt.Sprintf("main session lease %s -> %s", holder.key(), owner.key())})
		return s, nil
	}
	return nil, &Error{Code: errcode.BrowserSessionBusy, Retryable: true,
		Message: fmt.Sprintf("The main browser session is in use by %s (logged-in page); open an isolated session with browser_session_open, or wait for it to be released/idle and retry", holder.key())}
}

// OpenSession creates a session for owner. Isolated sessions are
// private browser contexts; persistent claims the main lease.
func (m *Manager) OpenSession(ctx context.Context, owner Owner, kind SessionKind) (SessionInfo, error) {
	if err := m.checkEnabled(); err != nil {
		return SessionInfo{}, err
	}
	if kind == "" {
		kind = SessionIsolated
	}
	if kind != SessionIsolated && kind != SessionPersistent {
		return SessionInfo{}, invalidParams("browser_session_open", "kind",
			fmt.Sprintf("must be isolated|persistent, got %q", kind))
	}
	cdp, err := m.ensureProcess(ctx)
	if err != nil {
		return SessionInfo{}, err
	}
	var sess *browserSession
	if kind == SessionPersistent {
		m.sessionsMu.Lock()
		sess, err = m.claimMainLocked(owner)
		m.sessionsMu.Unlock()
		if err != nil {
			return SessionInfo{}, err
		}
	} else {
		m.sessionsMu.Lock()
		// Circuit breaker (Windows headed report: an agent that
		// could not see its page looped browser_session_open and
		// spawned dozens of about:blank windows). Opening is
		// idempotent for a still-blank session of the same owner,
		// and live sessions are capped per owner and globally;
		// past the cap the error tells the agent to reuse/close
		// instead of opening more windows.
		live, ownLive := 0, 0
		var blank *browserSession
		for _, s := range m.sessions {
			if s.getState() == StateClosed || s.getState() == StateClosing {
				continue
			}
			live++
			if s.kind == SessionIsolated && s.getOwner().same(owner) {
				ownLive++
				if !s.info().Navigated && s.getState() == StateReady {
					blank = s
				}
			}
		}
		if blank != nil {
			sess = blank
			m.sessionsMu.Unlock()
			m.appendLog(ActionLogEntry{Action: "session_open_reused", SessionID: sess.id, OK: true,
				Detail: "owner already has a blank isolated session; reusing it instead of opening another window"})
		} else if ownLive >= maxIsolatedPerOwner || live >= maxLiveSessions {
			m.sessionsMu.Unlock()
			return SessionInfo{}, &Error{Code: errcode.BrowserSessionLimit,
				Message: fmt.Sprintf("Browser session limit reached (your isolated sessions %d/%d, total %d/%d); no new window will be opened. Reuse an existing session (browser_session_list to view, browser_navigate with session_id) or close unused ones with browser_session_close", ownLive, maxIsolatedPerOwner, live, maxLiveSessions)}
		} else {
			m.sessSeq++
			sess = newBrowserSession(fmt.Sprintf("sess-%d", m.sessSeq), SessionIsolated, owner)
			m.sessions[sess.id] = sess
			m.pruneClosedLocked()
			m.sessionsMu.Unlock()
		}
	}
	if err := sess.lock(ctx); err != nil {
		return SessionInfo{}, err
	}
	defer sess.unlock()
	if err := m.ensureSessionTarget(ctx, cdp, sess); err != nil {
		sess.transition(StateFailed)
		return sess.info(), err
	}
	// Persistent reopen on a blank target with a remembered
	// last URL (same owner; seeded in claimMainLocked): restore
	// the page now so session_open returns the real URL and the
	// agent does not re-navigate from about:blank.
	if sess.kind == SessionPersistent && !sess.info().Navigated {
		sess.infoMu.RLock()
		last := sess.url
		sess.infoMu.RUnlock()
		if last != "" && last != "about:blank" {
			if err := m.restoreMainURL(ctx, cdp, sess, last); err != nil {
				m.appendLog(ActionLogEntry{Action: "session_open_restore_failed", SessionID: sess.id, OK: false,
					Code: errCode(err), URL: last, Detail: err.Error()})
			} else {
				sess.infoMu.Lock()
				sess.closeCause = ""
				sess.infoMu.Unlock()
				m.appendLog(ActionLogEntry{Action: "session_open_restored", SessionID: sess.id, OK: true, URL: last})
			}
		}
	}
	m.appendLog(ActionLogEntry{Action: "session_open", SessionID: sess.id, OK: true,
		Detail: fmt.Sprintf("kind=%s owner=%s", kind, owner.key())})
	return sess.info(), nil
}

// Live-session circuit breaker caps (see OpenSession).
const (
	maxIsolatedPerOwner = 8
	maxLiveSessions     = 16
)

func (m *Manager) pruneClosedLocked() {
	closed := 0
	for _, s := range m.sessions {
		if s.getState() == StateClosed {
			closed++
		}
	}
	for id, s := range m.sessions {
		if closed <= 20 {
			return
		}
		if s.getState() == StateClosed && id != MainSessionID {
			delete(m.sessions, id)
			closed--
		}
	}
}

// CloseSession closes one session owned by owner: its target and
// isolated context are disposed; other sessions are untouched.
// Closing main releases the lease and blanks the page.
func (m *Manager) CloseSession(ctx context.Context, owner Owner, sessionID string) (SessionInfo, error) {
	if err := m.checkEnabled(); err != nil {
		return SessionInfo{}, err
	}
	sess, err := m.lookupOwned(owner, sessionID)
	if err != nil {
		return SessionInfo{}, err
	}
	if sess.getState() == StateClosed {
		return sess.info(), nil
	}
	sess.transition(StateClosing)
	if err := sess.lock(ctx); err != nil {
		return sess.info(), err
	}
	defer sess.unlock()
	cdp := m.cdp()
	_, targetID, ctxID := sess.cdpIDs()
	if cdp != nil && !cdp.isClosed() {
		closeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if sess.kind == SessionPersistent {
			// Main target stays (headed window is the user's to
			// see); blank it so the next lease holder starts clean.
			if sid, _, _ := sess.cdpIDs(); sid != "" {
				_, _ = cdp.call(closeCtx, sid, "Page.navigate", map[string]any{"url": "about:blank"})
			}
		} else {
			if targetID != "" {
				_, _ = cdp.call(closeCtx, "", "Target.closeTarget", map[string]any{"targetId": targetID})
			}
			if ctxID != "" {
				_, _ = cdp.call(closeCtx, "", "Target.disposeBrowserContext", map[string]any{"browserContextId": ctxID})
			}
		}
		cancel()
	}
	sess.markCloseCause("owner_released")
	sess.snapshot = nil
	sess.setCDPIDs("", "", "")
	sess.dead.Store(true)
	sess.infoMu.Lock()
	sess.navigated = false
	sess.url, sess.title = "", ""
	sess.netError = ""
	sess.leaseUntil = time.Time{}
	sess.infoMu.Unlock()
	sess.transition(StateClosed)
	m.appendLog(ActionLogEntry{Action: "session_close", SessionID: sess.id, OK: true,
		Detail: "owner=" + owner.key()})
	return sess.info(), nil
}

// ListSessions returns sessions visible to owner (own sessions,
// plus main when owner holds it). Owner nil-kind "frontend" sees
// all for the browser page.
func (m *Manager) ListSessions(owner Owner) []SessionInfo {
	m.sessionsMu.Lock()
	defer m.sessionsMu.Unlock()
	out := []SessionInfo{}
	// main first, then creation order by id.
	if s, ok := m.sessions[MainSessionID]; ok {
		if owner.Kind == "frontend" || s.getOwner().same(owner) {
			out = append(out, s.info())
		}
	}
	for _, s := range m.sessions {
		if s.id == MainSessionID {
			continue
		}
		if owner.Kind == "frontend" || s.getOwner().same(owner) {
			out = append(out, s.info())
		}
	}
	return out
}

// lookupOwned enforces ownership server-side: a session that
// exists but belongs to someone else is forbidden, explicitly.
func (m *Manager) lookupOwned(owner Owner, sessionID string) (*browserSession, error) {
	m.sessionsMu.Lock()
	sess, ok := m.sessions[sessionID]
	m.sessionsMu.Unlock()
	if !ok {
		return nil, &Error{Code: errcode.BrowserSessionNotFound, Retryable: true,
			Message: fmt.Sprintf("browser session %q does not exist; create one with browser_session_open or list your sessions with browser_session_list", sessionID)}
	}
	holder := sess.getOwner()
	if holder.same(owner) || holder.Kind == "system" && sess.id == MainSessionID {
		return sess, nil
	}
	if sess.id == MainSessionID && owner.Kind == "frontend" {
		return sess, nil // human may always inspect/close main
	}
	return nil, &Error{Code: errcode.BrowserSessionForbidden,
		Message: fmt.Sprintf("browser session %q belongs to %s; you cannot operate another owner's session/page — use your own session (browser_session_open)", sessionID, holder.key())}
}

// resolveForOp picks the session for one tool operation.
//   - explicit sessionID: ownership-checked.
//   - empty: owner's existing isolated default, else main lease
//     claim (busy -> explicit error). For non-navigate tools with
//     no existing navigated session it refuses WITHOUT launching
//     the browser or opening a blank window.
func (m *Manager) resolveForOp(owner Owner, sessionID string, navigate bool) (*browserSession, error) {
	if sessionID != "" {
		sess, err := m.lookupOwned(owner, sessionID)
		if err != nil {
			return nil, err
		}
		if sess.id == MainSessionID && !sess.getOwner().same(owner) {
			// frontend inspecting main is fine; operating it
			// claims the lease (preempt).
			m.sessionsMu.Lock()
			claimed, err := m.claimMainLocked(owner)
			m.sessionsMu.Unlock()
			if err != nil {
				return nil, err
			}
			sess = claimed
		}
		return sess, nil
	}
	// Owner's own isolated session wins if it exists and is live.
	m.sessionsMu.Lock()
	var own *browserSession
	for _, s := range m.sessions {
		if s.kind == SessionIsolated && s.getOwner().same(owner) &&
			s.getState() != StateClosed && s.getState() != StateClosing {
			if own == nil || s.info().LastUsedAt.After(own.info().LastUsedAt) {
				own = s
			}
		}
	}
	if own != nil {
		m.sessionsMu.Unlock()
		return own, nil
	}
	if !navigate {
		// No page yet: refuse before launching anything, unless
		// main already exists navigated (under this owner, or the
		// human frontend preempting the lease).
		if s, ok := m.sessions[MainSessionID]; ok &&
			s.info().Navigated && s.getState() != StateClosed &&
			(s.getOwner().same(owner) || owner.Kind == "frontend") {
			if !s.getOwner().same(owner) {
				claimed, err := m.claimMainLocked(owner)
				m.sessionsMu.Unlock()
				if err != nil {
					return nil, err
				}
				// Lease transfer blanks the page on next ensure;
				// the frontend asked to see it, so keep it live:
				// undo the blanking marks from claimMainLocked.
				claimed.dead.Store(false)
				claimed.infoMu.Lock()
				claimed.navigated = true
				claimed.infoMu.Unlock()
				return claimed, nil
			}
			m.sessionsMu.Unlock()
			return s, nil
		}
		m.sessionsMu.Unlock()
		return nil, &Error{Code: errcode.BrowserNoPage, Retryable: true,
			Message: "No page is open yet: open a URL with browser_navigate first (non-navigate tools never open a blank window on their own)"}
	}
	sess, err := m.claimMainLocked(owner)
	m.sessionsMu.Unlock()
	return sess, err
}

// ensureSessionTarget makes sure sess has a live CDP target,
// creating/recovering it when needed. Caller holds sess sem.
func (m *Manager) ensureSessionTarget(ctx context.Context, cdp *cdpClient, sess *browserSession) error {
	state := sess.getState()
	if state == StateClosed || state == StateClosing {
		return sess.closedError()
	}
	_, targetID, _ := sess.cdpIDs()
	if targetID != "" && !sess.dead.Load() {
		// Verify the target still exists (user may have closed
		// the window); a missing target marks the session dead
		// instead of sending calls into the void.
		if m.targetExists(ctx, cdp, targetID) {
			if state == StateInitializing || state == StateFailed {
				sess.transition(StateRecovering)
				sess.transition(StateReady)
			}
			return nil
		}
		sess.dead.Store(true)
	}
	if sess.dead.Load() && targetID != "" {
		// Recovering: dispose the remains best-effort.
		sess.transition(StateRecovering)
		_, _, ctxID := sess.cdpIDs()
		disposeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		if sess.kind == SessionIsolated {
			_, _ = cdp.call(disposeCtx, "", "Target.closeTarget", map[string]any{"targetId": targetID})
			if ctxID != "" {
				_, _ = cdp.call(disposeCtx, "", "Target.disposeBrowserContext", map[string]any{"browserContextId": ctxID})
			}
		}
		cancel()
		sess.setCDPIDs("", "", "")
		sess.snapshot = nil
		sess.infoMu.Lock()
		sess.navigated = false
		sess.infoMu.Unlock()
	}
	if err := m.createSessionTarget(ctx, cdp, sess); err != nil {
		sess.transition(StateFailed)
		return err
	}
	sess.dead.Store(false)
	sess.transition(StateReady)
	return nil
}

func (m *Manager) targetExists(ctx context.Context, cdp *cdpClient, targetID string) bool {
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	raw, err := cdp.call(probeCtx, "", "Target.getTargets", nil)
	if err != nil {
		return false
	}
	var list struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
		} `json:"targetInfos"`
	}
	if json.Unmarshal(raw, &list) != nil {
		return false
	}
	for _, t := range list.TargetInfos {
		if t.TargetID == targetID {
			return true
		}
	}
	return false
}

// createSessionTarget wires a fresh target+CDP session for sess.
// Main reuses only the target we recorded (or a lone default-
// context page right after launch, polled — never a random tab);
// isolated sessions always get a fresh browser context.
func (m *Manager) createSessionTarget(ctx context.Context, cdp *cdpClient, sess *browserSession) error {
	var targetID, browserContextID string
	createdTarget := false
	// A navigate that had to create the target loads its URL in
	// the createTarget call itself: the first tab/window is the
	// destination page, never an about:blank the agent then has
	// to discover and re-navigate (Windows headed report).
	sess.infoMu.Lock()
	initialURL := sess.pendingURL
	sess.pendingURL = ""
	sess.createdWithURL = ""
	sess.infoMu.Unlock()
	if initialURL == "" {
		initialURL = "about:blank"
	}
	if sess.kind == SessionIsolated {
		raw, err := cdp.call(ctx, "", "Target.createBrowserContext", map[string]any{})
		if err != nil {
			return err
		}
		var created struct {
			BrowserContextID string `json:"browserContextId"`
		}
		if json.Unmarshal(raw, &created) != nil || created.BrowserContextID == "" {
			return &Error{Code: errcode.BrowserCDPError, Message: "Target.createBrowserContext returned no browserContextId"}
		}
		browserContextID = created.BrowserContextID
		// Download behaviour is per browser context: the
		// process-start pin covers only the default context,
		// so without this an isolated session's downloads are
		// cancelled by headless Chromium right after
		// downloadWillBegin (server hit, record stuck at
		// canceled, no file). Fail closed like the request
		// guard: no pin, no session.
		if err := applyDownloadBehavior(ctx, cdp, m.downloadDir(), browserContextID); err != nil {
			_, _ = cdp.call(ctx, "", "Target.disposeBrowserContext", map[string]any{"browserContextId": browserContextID})
			return err
		}
		raw, err = cdp.call(ctx, "", "Target.createTarget", map[string]any{
			"url": initialURL, "browserContextId": browserContextID,
		})
		if err != nil {
			_, _ = cdp.call(ctx, "", "Target.disposeBrowserContext", map[string]any{"browserContextId": browserContextID})
			return err
		}
		var t struct {
			TargetID string `json:"targetId"`
		}
		if json.Unmarshal(raw, &t) != nil || t.TargetID == "" {
			_, _ = cdp.call(ctx, "", "Target.disposeBrowserContext", map[string]any{"browserContextId": browserContextID})
			return &Error{Code: errcode.BrowserCDPError, Message: "Target.createTarget returned no targetId"}
		}
		targetID = t.TargetID
		createdTarget = true
	} else {
		targetID = m.claimMainTarget(ctx, cdp)
		if targetID == "" {
			raw, err := cdp.call(ctx, "", "Target.createTarget", map[string]any{"url": initialURL})
			if err != nil {
				return err
			}
			var t struct {
				TargetID string `json:"targetId"`
			}
			if json.Unmarshal(raw, &t) != nil || t.TargetID == "" {
				return &Error{Code: errcode.BrowserCDPError, Message: "Target.createTarget returned no targetId"}
			}
			targetID = t.TargetID
			createdTarget = true
		}
		m.sessionsMu.Lock()
		m.mainTargetID = targetID
		m.sessionsMu.Unlock()
	}
	raw, err := cdp.call(ctx, "", "Target.attachToTarget", map[string]any{
		"targetId": targetID, "flatten": true,
	})
	if err != nil {
		return err
	}
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if json.Unmarshal(raw, &attached) != nil || attached.SessionID == "" {
		return &Error{Code: errcode.BrowserCDPError, Message: "Target.attachToTarget returned no sessionId"}
	}
	sess.setCDPIDs(attached.SessionID, targetID, browserContextID)
	if createdTarget && initialURL != "about:blank" {
		sess.infoMu.Lock()
		sess.createdWithURL = initialURL
		sess.infoMu.Unlock()
	}
	for _, domain := range []string{"Page.enable", "Runtime.enable"} {
		if _, err := cdp.call(ctx, attached.SessionID, domain, nil); err != nil {
			return err
		}
	}
	// Request guard + proxy auth share one Fetch interception
	// per session target (main and every isolated session
	// alike): private-network requests are blocked before
	// sending, proxy credentials answered on auth challenges.
	if err := m.enableRequestGuard(ctx, cdp, attached.SessionID); err != nil {
		return err
	}
	// Network domain always on: networkidle waits count
	// in-flight requests from its events (wait.go). Buffers are
	// small; bodies are never read.
	_, _ = cdp.call(ctx, attached.SessionID, "Network.enable", map[string]any{
		"maxTotalBufferSize": 1 << 20, "maxResourceBufferSize": 256 << 10,
	})
	if m.errors.enabled() {
		_, _ = cdp.call(ctx, attached.SessionID, "Log.enable", nil)
	}
	// Learn where the target actually is (session restore may
	// have reopened a page in the persistent profile).
	var loc struct {
		URL   string `json:"url"`
		Title string `json:"title"`
	}
	if err := cdp.evaluate(ctx, attached.SessionID,
		`JSON.stringify({url: location.href, title: document.title || ''})`, &loc); err == nil {
		sess.infoMu.Lock()
		// A fresh target lands on about:blank/chrome://newtab;
		// that must not erase the remembered last URL the
		// recovery path restores from.
		if strings.HasPrefix(loc.URL, "chrome-error://") {
			// Error page: a page exists (screenshot-able) but
			// keep the remembered attempted URL, never store
			// chrome-error:// as the session URL.
			sess.navigated = true
		} else if loc.URL != "" && loc.URL != "about:blank" &&
			!strings.HasPrefix(loc.URL, "chrome://newtab") &&
			!strings.HasPrefix(loc.URL, "chrome://new-tab-page") {
			sess.url, sess.title = loc.URL, truncateStr(loc.Title, 200)
			sess.navigated = true
		}
		sess.infoMu.Unlock()
	}
	return nil
}

// claimMainTarget polls briefly for the launch window target in
// the default context. Launch passes no URL/window flag (that
// left a stray about:blank tab next to the navigated one), so
// the browser's own initial window is claimed here and then
// navigated. It only adopts: our recorded target, or a single
// default-context page (the launch window — including after a
// relaunch, when the recorded id is stale). Multiple unknown
// pages (restored/user tabs) are never adopted at random.
// Returning "" makes the caller create a target, which in
// headed mode also creates the window when none exists.
func (m *Manager) claimMainTarget(ctx context.Context, cdp *cdpClient) string {
	m.sessionsMu.Lock()
	recorded := m.mainTargetID
	// Real Chrome gives the default context a browserContextId
	// too, so "empty context id" does not identify the launch
	// window (that filter claimed nothing and left the initial
	// New Tab beside our created tab). Exclude only the isolated
	// contexts we created ourselves.
	isolatedCtx := map[string]bool{}
	for _, sess := range m.sessions {
		if sess.kind == SessionIsolated {
			if _, _, ctxID := sess.cdpIDs(); ctxID != "" {
				isolatedCtx[ctxID] = true
			}
		}
	}
	m.sessionsMu.Unlock()
	// Zero pages: give a just-launched headed window time to
	// appear before creating our own (creating too early is how
	// the double tab happened, and on Windows headed Edge/Chrome
	// the first window target can take seconds — the old 1.5s
	// grace expired, we created an about:blank tab, then the
	// real launch window appeared beside it and every later
	// claim saw multiple unknown pages and created yet another).
	// A recorded target means we had a window and it was closed,
	// so recreate promptly.
	grace := 1500 * time.Millisecond
	if !m.cfgSnapshot().Headless {
		grace = 6 * time.Second
	}
	if recorded != "" {
		grace = 300 * time.Millisecond
	}
	deadline := time.Now().Add(grace)
	for {
		raw, err := cdp.call(ctx, "", "Target.getTargets", nil)
		if err == nil {
			var list struct {
				TargetInfos []struct {
					TargetID         string `json:"targetId"`
					Type             string `json:"type"`
					URL              string `json:"url"`
					BrowserContextID string `json:"browserContextId"`
				} `json:"targetInfos"`
			}
			if json.Unmarshal(raw, &list) == nil {
				var pages, blanks []string
				for _, t := range list.TargetInfos {
					if t.Type != "page" || isolatedCtx[t.BrowserContextID] {
						continue
					}
					if recorded != "" && t.TargetID == recorded {
						return recorded
					}
					pages = append(pages, t.TargetID)
					if t.URL == "" || t.URL == "about:blank" ||
						strings.HasPrefix(t.URL, "chrome://newtab") ||
						strings.HasPrefix(t.URL, "edge://newtab") ||
						strings.HasPrefix(t.URL, "chrome://new-tab-page") {
						blanks = append(blanks, t.TargetID)
					}
				}
				if len(pages) == 1 {
					return pages[0] // the launch window
				}
				if len(blanks) > 0 {
					// Restored/leftover tabs beside a blank one
					// (Windows session restore, or our own earlier
					// stray): adopt the blank tab and navigate it
					// instead of creating another about:blank.
					// Non-blank unknown tabs are never adopted.
					return blanks[0]
				}
				if len(pages) > 1 {
					return "" // unknown tabs only: never adopt at random
				}
			}
		}
		if time.Now().After(deadline) {
			return "" // no window: caller creates target (+window)
		}
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// withSession runs one page operation under the session lock with
// ownership, enabled, no-page and state gates applied. fn does
// the CDP work; state transitions for navigating/waiting_user/
// failed are applied here so every tool behaves the same.
//
// Recovery governance (Phase 4): a connection loss mid-operation
// marks the session dead and invalidates its refs. Idempotent
// reads (and navigate) retry exactly once after the process/
// target is rebuilt — the main session restores its last URL,
// an isolated session whose context died cannot be read back
// and says so. Non-idempotent actions are never blindly
// retried: their outcome is reported unknown.
func (m *Manager) withSession(ctx context.Context, owner Owner, sessionID, tool string,
	fn func(ctx context.Context, cdp *cdpClient, sess *browserSession) (*Snapshot, error)) (*Snapshot, error) {
	if err := m.checkEnabled(); err != nil {
		return nil, err
	}
	navigate := tool == "browser_navigate"
	sess, err := m.resolveForOp(owner, sessionID, navigate)
	if err != nil {
		return nil, err
	}
	return m.withResolvedSession(ctx, owner, sess, tool, true, fn)
}

// withResolvedSession is withSession after session resolution.
// clearObserve=false is for the human's read-only page view
// (Phase 7): the user looking at a session must not satisfy the
// agent's post-handback re-observe gate.
func (m *Manager) withResolvedSession(ctx context.Context, owner Owner, sess *browserSession, tool string, clearObserve bool,
	fn func(ctx context.Context, cdp *cdpClient, sess *browserSession) (*Snapshot, error)) (*Snapshot, error) {
	navigate := tool == "browser_navigate"
	if err := sess.lock(ctx); err != nil {
		return nil, err
	}
	defer sess.unlock()
	// Phase 5 handoff: user-controlled/paused sessions refuse
	// agent page operations server-side.
	if err := m.checkControl(owner, sess, tool); err != nil {
		m.appendLog(ActionLogEntry{Action: tool, SessionID: sess.id, OK: false,
			Code: errCode(err), Detail: "control=" + string(sess.controlState())})
		return nil, err
	}
	m.activeOps.Add(1)
	defer m.activeOps.Add(-1)
	m.errors.noteTrace(ctx)

	state := sess.getState()
	if state == StateClosed || state == StateClosing {
		return nil, sess.closedError()
	}
	if !navigate && !sess.info().Navigated {
		return nil, &Error{Code: errcode.BrowserNoPage, Retryable: true,
			Message: "This session has no page open yet: open a URL with browser_navigate first"}
	}
	if state == StateFailed && !navigate {
		// Main-session reads recover in place (restart + restore
		// last URL, login state from the persistent profile).
		// Everything else fails fast with the honest reason.
		recoverable := sess.kind == SessionPersistent && idempotentTool(tool)
		if !recoverable {
			if sess.kind == SessionIsolated {
				return nil, &Error{Code: errcode.BrowserConnectionLost, Retryable: true,
					Message: fmt.Sprintf("browser session %q is invalid (page crash/browser process exit); the isolated context is lost and the page cannot be recovered. Create a new one with browser_session_open and navigate again (main-session login state is unaffected)", sess.id)}
			}
			sess.markCloseCause("crash")
			return nil, sess.closedError()
		}
	}
	for attempt := 0; ; attempt++ {
		wasDead := sess.dead.Load() || sess.getState() == StateFailed
		_, prevTargetID, _ := sess.cdpIDs()
		sess.infoMu.RLock()
		lastURL := sess.url
		sess.infoMu.RUnlock()
		cdp, err := m.ensureProcess(ctx)
		if err != nil {
			return nil, err
		}
		if err := m.ensureSessionTarget(ctx, cdp, sess); err != nil {
			if isConnectionLost(err) && idempotentTool(tool) && attempt == 0 && ctx.Err() == nil {
				sess.dead.Store(true)
				sess.transition(StateFailed)
				continue
			}
			return nil, err
		}
		// A target rebuilt inside ensureSessionTarget (process
		// died but the watcher had not marked the session yet)
		// is a crash recovery too: restore must not be skipped
		// just because wasDead was sampled too early.
		if _, nowTargetID, _ := sess.cdpIDs(); prevTargetID != "" && nowTargetID != prevTargetID {
			wasDead = true
		}
		if wasDead {
			// Rebuilt target: every ref from before the crash is
			// stale, whatever layer issued it.
			sess.snapshot = nil
			sess.invalidateA11y()
			if !navigate && sess.kind == SessionPersistent {
				if err := m.restoreMainURL(ctx, cdp, sess, lastURL); err != nil {
					return nil, err
				}
			}
		}
		if navigate {
			sess.transition(StateNavigating)
		} else if sess.getState() == StateWaitingUser {
			sess.transition(StateReady)
		}
		snap, err := fn(ctx, cdp, sess)
		sess.touch()
		m.touch()
		if err == nil {
			if navigate || sess.getState() == StateNavigating {
				sess.transition(StateReady)
			}
			if clearObserve && isObservationTool(tool) {
				sess.clearObserveGate()
			}
			if snap != nil {
				snap.SessionID = sess.id
				snap.SessionKind = string(sess.kind)
				snap.SessionState = string(sess.getState())
				snap.Control = sess.controlState()
			}
			return snap, nil
		}
		var be *Error
		if errors.As(err, &be) && be.NeedsApproval {
			sess.transition(StateWaitingUser)
			return snap, err
		}
		if isConnectionLost(err) {
			sess.dead.Store(true)
			sess.snapshot = nil
			sess.invalidateA11y()
			sess.transition(StateFailed)
			if nonIdempotentTool(tool) {
				m.appendLog(ActionLogEntry{Action: "action_outcome_unknown", SessionID: sess.id,
					OK: false, Code: errcode.BrowserOutcomeUnknown,
					Detail: tool + " interrupted by connection loss; not retried"})
				return nil, outcomeUnknownError(tool, err)
			}
			if idempotentTool(tool) && attempt == 0 && ctx.Err() == nil {
				if sess.kind == SessionIsolated && !navigate {
					return nil, &Error{Code: errcode.BrowserConnectionLost, Retryable: true,
						Message: fmt.Sprintf("Browser connection dropped during %s; isolated session %q lost its context and the page cannot be recovered. Create a new one with browser_session_open and navigate again. Original error: %v", tool, sess.id, err)}
				}
				m.appendLog(ActionLogEntry{Action: "recovery_retry", SessionID: sess.id, OK: true,
					Detail: tool + " interrupted by connection loss; rebuilding process/target and retrying once (idempotent)"})
				continue
			}
			return nil, connectionLostError(tool, err)
		}
		if navigate {
			sess.transition(StateReady)
		}
		return snap, err
	}
}
