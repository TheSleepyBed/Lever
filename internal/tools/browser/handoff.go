package browser

// Phase 5: human handoff / control ownership.
//
// Each session has a control state separate from its lifecycle
// state:
//
//	agent_controlled --request--> handoff_pending --user confirm--> user_controlled
//	handoff_pending  --user reject--> agent_controlled
//	agent_controlled|user_controlled --user pause--> paused
//	paused|user_controlled --user resume/handback--> agent_controlled
//
// While user_controlled, handoff_pending or paused, agent page
// operations are refused server-side (the user may be typing a
// password or solving a captcha; the agent must not observe or
// interfere). Read-only status/session-list queries stay
// available so the agent can report the state. Completing a
// handoff always needs an explicit user confirmation — an agent
// can only request. When control returns to the agent, every
// snapshot/ref is invalidated and the agent must re-observe the
// page (snapshot/a11y/screenshot/source or navigate) before any
// mutating action, because the page may have changed completely
// under the user's hands.

import (
	"context"
	"fmt"
	"time"

	"lever/internal/infrastructure/errcode"
)

// ControlState is who may operate a session's page.
type ControlState string

const (
	ControlAgent   ControlState = "agent_controlled"
	ControlPending ControlState = "handoff_pending"
	ControlUser    ControlState = "user_controlled"
	ControlPaused  ControlState = "paused"
)

var legalControlTransitions = map[ControlState][]ControlState{
	ControlAgent:   {ControlPending, ControlPaused},
	ControlPending: {ControlUser, ControlAgent, ControlPaused},
	ControlUser:    {ControlPaused, ControlAgent},
	ControlPaused:  {ControlAgent, ControlPending},
}

func canControlTransition(from, to ControlState) bool {
	if from == to {
		return true
	}
	for _, s := range legalControlTransitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

func (s *browserSession) controlState() ControlState {
	s.infoMu.RLock()
	defer s.infoMu.RUnlock()
	if s.control == "" {
		return ControlAgent
	}
	return s.control
}

// setControl applies one legal control transition. Returning
// control to the agent invalidates observations and arms the
// re-observe gate.
func (s *browserSession) setControl(to ControlState) error {
	s.infoMu.Lock()
	from := s.control
	if from == "" {
		from = ControlAgent
	}
	if !canControlTransition(from, to) {
		s.infoMu.Unlock()
		return &Error{Code: errcode.BrowserControlHeld,
			Message: fmt.Sprintf("browser session %q control cannot move directly from %s to %s", s.id, from, to)}
	}
	if from == ControlAgent && to != ControlAgent &&
		s.owner.Kind != "frontend" && s.owner.Kind != "system" {
		s.controlPrevOwner = s.owner
	}
	s.control = to
	if to == ControlAgent && from != ControlAgent {
		s.needsObserve = true
		s.lastSnapshotID = ""
		if s.controlPrevOwner.Kind != "" {
			s.owner = s.controlPrevOwner
			s.leaseUntil = time.Now().Add(mainLeaseTTL)
			s.navigated = true
		}
	}
	s.infoMu.Unlock()
	if to == ControlAgent && from != ControlAgent {
		// Refs issued before/during user control are dead.
		s.snapshot = nil
		s.invalidateA11y()
	}
	return nil
}

func (s *browserSession) observeGate() bool {
	s.infoMu.RLock()
	defer s.infoMu.RUnlock()
	return s.needsObserve
}

func (s *browserSession) clearObserveGate() {
	s.infoMu.Lock()
	s.needsObserve = false
	s.infoMu.Unlock()
}

// isObservationTool reports whether a tool only reads the page
// (allowed as the mandatory re-observation after handback).
func isObservationTool(tool string) bool {
	switch tool {
	case "browser_snapshot", "browser_a11y_snapshot",
		"browser_screenshot", "browser_screenshot_grid",
		"browser_source", "browser_wait", "browser_navigate",
		"browser_downloads", "browser_session_list":
		return true
	}
	return false
}

// checkControl enforces control ownership for one page
// operation. The human frontend owner is the user: it may
// operate in any state (that is the point of handoff). Agent
// owners (main/sub/workflow) are refused unless agent_controlled,
// and after a handback must re-observe before mutating.
func (m *Manager) checkControl(owner Owner, sess *browserSession, tool string) error {
	if owner.Kind == "frontend" || owner.Kind == "system" {
		return nil
	}
	switch sess.controlState() {
	case ControlAgent:
		if sess.observeGate() && !isObservationTool(tool) {
			return &Error{Code: errcode.BrowserControlHeld, Retryable: true,
				Message: fmt.Sprintf("browser session %q was just handed back by the user and the page may have changed: re-observe with browser_snapshot/browser_a11y_snapshot before acting", sess.id)}
		}
		return nil
	case ControlPending:
		return &Error{Code: errcode.BrowserControlHeld, Retryable: true,
			Message: fmt.Sprintf("browser session %q is waiting for the user to confirm takeover (handoff_pending); stop page operations and wait for the user to confirm or reject on the browser page", sess.id)}
	case ControlUser:
		return &Error{Code: errcode.BrowserControlHeld, Retryable: true,
			Message: fmt.Sprintf("browser session %q is user-controlled (user_controlled, manual login/captcha in progress); agent page operations are refused by the server — wait for handback", sess.id)}
	case ControlPaused:
		return &Error{Code: errcode.BrowserControlHeld, Retryable: true,
			Message: fmt.Sprintf("browser session %q is paused by the user (paused); agent page operations are refused by the server — wait for the user to resume", sess.id)}
	}
	return nil
}

// RequestHandoff is the agent-side request: agent_controlled ->
// handoff_pending. It never completes the handoff itself.
func (m *Manager) RequestHandoff(owner Owner, sessionID string) (SessionInfo, error) {
	if err := m.checkEnabled(); err != nil {
		return SessionInfo{}, err
	}
	sess, err := m.resolveForOp(owner, sessionID, false)
	if err != nil {
		// No page yet: still allow requesting on the main
		// session record so the user sees the request.
		if sessionID == "" {
			sess, err = m.mainSessionRecord(owner)
			if err != nil {
				return SessionInfo{}, err
			}
		} else {
			return SessionInfo{}, err
		}
	}
	if err := sess.setControl(ControlPending); err != nil {
		return sess.info(), err
	}
	m.appendLog(ActionLogEntry{Action: "handoff_requested", SessionID: sess.id, OK: true,
		Detail: "owner=" + owner.key() + " awaiting user confirmation"})
	return sess.info(), nil
}

// ControlAction applies one user decision from the browser
// page. action: confirm|reject|pause|resume|handback|request.
// Only the owner session reaches this (API layer); the agent
// token allowlist excludes the endpoint.
func (m *Manager) ControlAction(sessionID, action string) (SessionInfo, error) {
	if err := m.checkEnabled(); err != nil {
		return SessionInfo{}, err
	}
	if sessionID == "" {
		sessionID = MainSessionID
	}
	m.sessionsMu.Lock()
	sess, ok := m.sessions[sessionID]
	m.sessionsMu.Unlock()
	if !ok {
		return SessionInfo{}, &Error{Code: errcode.BrowserSessionNotFound, Retryable: true,
			Message: fmt.Sprintf("browser session %q does not exist", sessionID)}
	}
	var to ControlState
	switch action {
	case "request":
		to = ControlPending
	case "confirm":
		to = ControlUser
	case "reject":
		to = ControlAgent
	case "pause":
		to = ControlPaused
	case "resume", "handback":
		to = ControlAgent
	default:
		return sess.info(), &Error{Code: errcode.BrowserControlHeld,
			Message: fmt.Sprintf("handoff action %q is not allowed (confirm|reject|pause|resume|handback|request)", action)}
	}
	// Agent browsing is headless by default; a confirmed
	// handoff is the moment a visible window must exist.
	// Restart headed (same per-kernel profile, main URL
	// restored) BEFORE flipping control, so a failed restart
	// leaves the handoff pending for the user to retry.
	if action == "confirm" && sess.controlState() == ControlPending &&
		m.cdp() != nil && m.effectiveHeadless(m.cfgSnapshot()) {
		if err := m.restartHeadedForHandoff(sess); err != nil {
			return sess.info(), err
		}
	}
	if err := sess.setControl(to); err != nil {
		return sess.info(), err
	}
	m.appendLog(ActionLogEntry{Action: "handoff_" + action, SessionID: sess.id, OK: true,
		Detail: "control=" + string(to)})
	return sess.info(), nil
}

// restartHeadedForHandoff relaunches the browser headed so the
// user can actually see/take over the page. The persistent
// main session keeps profile+login and restores its URL;
// isolated contexts cannot survive a process restart (their
// cookies are gone) and are reopened at their last URL —
// logged, never silent.
func (m *Manager) restartHeadedForHandoff(sess *browserSession) error {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := sess.lock(ctx); err != nil {
		return err
	}
	defer sess.unlock()
	sess.infoMu.RLock()
	lastURL := sess.url
	sess.infoMu.RUnlock()
	release, err := m.acquireProc(ctx)
	if err != nil {
		return err
	}
	m.killProcessLocked()
	m.forceHeaded = true
	m.launchCooldownTil = time.Time{} // explicit user action
	release()
	cdp, err := m.ensureProcess(ctx)
	if err != nil {
		m.forceHeaded = false
		return err
	}
	if sess.kind == SessionIsolated && lastURL != "" && lastURL != "about:blank" {
		// createTarget carries the URL; no nested NavigateAs
		// (this goroutine already holds the session lock).
		sess.infoMu.Lock()
		sess.pendingURL = lastURL
		sess.infoMu.Unlock()
		m.appendLog(ActionLogEntry{Action: "handoff_headed_restart", OK: true, SessionID: sess.id,
			Detail: "isolated session reopened headed at its last URL; isolated cookies/context did not survive the restart"})
	}
	if err := m.ensureSessionTarget(ctx, cdp, sess); err != nil {
		return err
	}
	if sess.kind == SessionPersistent {
		if err := m.restoreMainURL(ctx, cdp, sess, lastURL); err != nil {
			return err
		}
	}
	m.appendLog(ActionLogEntry{Action: "handoff_headed_restart", OK: true, SessionID: sess.id,
		Detail: "browser relaunched headed for user handoff (agent default is headless)"})
	return nil
}
