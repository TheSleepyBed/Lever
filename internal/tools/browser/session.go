package browser

// Browser 2.0 Phase 3: multi-session table, ownership leases and
// the session lifecycle state machine.
//
// One browser process hosts many sessions. The persistent "main"
// session uses the default browser context on the isolated
// persistent profile (login state survives); every other session
// gets its own Target.createBrowserContext (incognito-style:
// cookie/localStorage/HTTP jar isolated, never written to the
// persistent profile, disposed on close). Sessions coexist; page
// operations on different sessions are independent CDP sessions,
// but agent execution stays serial under the single-model lease —
// nothing here pretends model inference runs in parallel.
//
// Ownership is enforced server-side (this package), never by
// prompt: every operation carries an Owner (task/agent identity
// injected by the calling layer, stripped from model arguments
// exactly like `approved`), and a session may only be operated by
// its owner. The main session is a lease: one owner holds it at a
// time, the human frontend may preempt, and a contending agent
// gets an explicit browser_session_busy error with the isolated
// session escape hatch — never a silent switch to another page.

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"sync"
	"sync/atomic"
	"time"

	"lever/internal/infrastructure/errcode"
)

// SessionKind distinguishes login-state semantics.
type SessionKind string

const (
	// SessionPersistent is the main session: default context on
	// the persistent isolated profile.
	SessionPersistent SessionKind = "persistent"
	// SessionIsolated is a private browser context: no login
	// state in, nothing persisted out.
	SessionIsolated SessionKind = "isolated"
)

// SessionState is the lifecycle state of one session.
type SessionState string

const (
	StateInitializing SessionState = "initializing"
	StateReady        SessionState = "ready"
	StateNavigating   SessionState = "navigating"
	StateWaitingUser  SessionState = "waiting_user"
	StateRecovering   SessionState = "recovering"
	StateClosing      SessionState = "closing"
	StateClosed       SessionState = "closed"
	StateFailed       SessionState = "failed"
)

// legalTransitions is the session lifecycle state machine. Any
// transition not listed is a programming error: transition()
// refuses it and leaves the state unchanged.
var legalTransitions = map[SessionState][]SessionState{
	StateInitializing: {StateReady, StateFailed, StateClosing},
	StateReady:        {StateNavigating, StateWaitingUser, StateRecovering, StateClosing, StateFailed},
	StateNavigating:   {StateReady, StateWaitingUser, StateClosing, StateFailed},
	StateWaitingUser:  {StateReady, StateNavigating, StateClosing, StateFailed},
	StateRecovering:   {StateReady, StateNavigating, StateClosing, StateFailed},
	StateClosing:      {StateClosed, StateFailed},
	StateClosed:       {},
	// A failed session may be recovered by an explicit navigate
	// (target/context recreated) or closed for good.
	StateFailed: {StateRecovering, StateClosing, StateClosed},
}

func canTransition(from, to SessionState) bool {
	if from == to {
		return true
	}
	for _, s := range legalTransitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

// Owner identifies who holds a session. It is injected by the
// calling layer (MCP client identity / frontend / workflow),
// never taken from model-supplied arguments.
type Owner struct {
	TaskID  string `json:"owner_task_id,omitempty"`
	AgentID string `json:"owner_agent_id,omitempty"`
	// Kind: frontend | main-agent | sub-agent | workflow | system.
	// Only the human frontend may preempt the main-session lease.
	Kind string `json:"owner_kind,omitempty"`
}

func (o Owner) key() string {
	if o.TaskID != "" {
		return o.Kind + "/" + o.AgentID + "/" + o.TaskID
	}
	return o.Kind + "/" + o.AgentID
}

func (o Owner) same(other Owner) bool { return o.key() == other.key() }

// Owner constructors for the known calling layers.
var (
	OwnerFrontend  = Owner{AgentID: "frontend", Kind: "frontend"}
	OwnerWorkflow  = Owner{AgentID: "workflow", Kind: "workflow"}
	OwnerSystem    = Owner{AgentID: "system", Kind: "system"}
	OwnerMainAgent = Owner{AgentID: "main-agent", Kind: "main-agent"}
	OwnerSubAgent  = Owner{AgentID: "sub-agent", Kind: "sub-agent"}
)

// SessionInfo is the externally visible session record. It carries
// no CDP ids, no cookies and no page content beyond URL/title.
type SessionInfo struct {
	ID           string       `json:"session_id"`
	Kind         SessionKind  `json:"kind"`
	State        SessionState `json:"state"`
	OwnerTaskID  string       `json:"owner_task_id,omitempty"`
	OwnerAgentID string       `json:"owner_agent_id,omitempty"`
	OwnerKind    string       `json:"owner_kind,omitempty"`
	// Profile: "persistent-profile" for main, "isolated-context"
	// for private sessions (explicit so nobody mistakes an
	// anonymous session for a logged-out browser).
	Profile string `json:"profile"`
	// Control: agent_controlled | handoff_pending |
	// user_controlled | paused (Phase 5 handoff model).
	Control      ControlState `json:"control"`
	NeedsObserve bool         `json:"needs_observe,omitempty"`
	URL          string       `json:"url,omitempty"`
	Title        string       `json:"title,omitempty"`
	Navigated    bool         `json:"navigated"`
	// CloseCause/LastURL: why the session last closed/failed
	// (idle_timeout|watchdog_recycle|owner_released|crash|
	// user_closed|module_disabled) and the page it was on, so
	// the agent (and diagnostics) never guess who closed it.
	CloseCause string    `json:"close_cause,omitempty"`
	LastURL    string    `json:"last_url,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	LastUsedAt time.Time `json:"last_used_at"`
}

// MainSessionID is the well-known id of the persistent session.
const MainSessionID = "main"

// mainLeaseTTL: a main-session lease with no activity for this
// long may be claimed by another owner (page cleared on transfer).
const mainLeaseTTL = 10 * time.Minute

// browserSession is one session's runtime state. sem serialises
// operations on this session only (ctx-cancellable); infoMu guards
// the info fields so Status never waits on a page operation.
type browserSession struct {
	sem chan struct{}

	infoMu    sync.RWMutex
	id        string
	kind      SessionKind
	state     SessionState
	owner     Owner
	url       string
	title     string
	navigated bool
	// netError is the last navigation failure's network error
	// text (Page.navigate errorText, e.g. net::ERR_NAME_NOT_RESOLVED)
	// for the page the session is stuck on (chrome-error). It is
	// cleared by the next successful navigation/capture of a real
	// page, so a screenshot of the error page can report it
	// structurally instead of the model OCR-ing the frame.
	netError   string
	createdAt  time.Time
	lastUsedAt time.Time
	// closeCause/closedURL survive close/failure (url itself is
	// cleared on lease transfer for privacy; closedURL is only
	// reported back to the same owner via errors/info).
	closeCause string
	closedURL  string
	leaseUntil time.Time
	// control/needsObserve: Phase 5 handoff state (handoff.go).
	control      ControlState
	needsObserve bool
	// controlPrevOwner: agent owner to restore on handback
	// (the frontend may have preempted the main lease while
	// operating during user control).
	controlPrevOwner Owner

	// pendingURL is the URL the next target creation must load
	// directly (navigate on a session with no target yet), so
	// the first window/tab never sits on about:blank waiting
	// for a second command that may not land (Windows headed
	// report). createdWithURL records that the live target was
	// created already loading it. Guarded by infoMu.
	pendingURL     string
	createdWithURL string

	// CDP wiring ids are guarded by infoMu (the CDP event
	// handler and process teardown read them without sem).
	cdpSessionID     string
	targetID         string
	browserContextID string
	lastSnapshotID   string
	// snapshot/snapSeq/a11y are only touched while sem is held
	// (crash events only set dead; withSession clears a11y).
	snapshot *Snapshot
	snapSeq  int
	a11y     *a11ySnapshotState
	// dead is set by crash/destroy events and process teardown;
	// the next operation under sem clears stale wiring and
	// either recovers (navigate) or fails fast — a call is never
	// sent to a dead CDP session to hang until timeout.
	dead atomic.Bool
}

func (s *browserSession) cdpIDs() (cdpSessionID, targetID, browserContextID string) {
	s.infoMu.RLock()
	defer s.infoMu.RUnlock()
	return s.cdpSessionID, s.targetID, s.browserContextID
}

func (s *browserSession) setCDPIDs(cdpSessionID, targetID, browserContextID string) {
	s.infoMu.Lock()
	s.cdpSessionID, s.targetID, s.browserContextID = cdpSessionID, targetID, browserContextID
	s.infoMu.Unlock()
}

func newBrowserSession(id string, kind SessionKind, owner Owner) *browserSession {
	now := time.Now()
	return &browserSession{
		sem: make(chan struct{}, 1), id: id, kind: kind,
		state: StateInitializing, owner: owner,
		createdAt: now, lastUsedAt: now,
	}
}

// lock acquires the session operation lock, honouring ctx cancel
// while waiting (a queued action whose caller went away must not
// execute later against a page that has moved on).
func (s *browserSession) lock(ctx context.Context) error {
	select {
	case s.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return &Error{Code: errcode.BrowserTimeout, Retryable: true,
			Message: "waiting for browser session " + s.id + " was cancelled"}
	}
}

func (s *browserSession) unlock() { <-s.sem }

func (s *browserSession) transition(to SessionState) bool {
	s.infoMu.Lock()
	defer s.infoMu.Unlock()
	if !canTransition(s.state, to) {
		return false
	}
	s.state = to
	s.lastUsedAt = time.Now()
	return true
}

func (s *browserSession) getState() SessionState {
	s.infoMu.RLock()
	defer s.infoMu.RUnlock()
	return s.state
}

func (s *browserSession) getOwner() Owner {
	s.infoMu.RLock()
	defer s.infoMu.RUnlock()
	return s.owner
}

func (s *browserSession) info() SessionInfo {
	s.infoMu.RLock()
	defer s.infoMu.RUnlock()
	profile := "isolated-context"
	if s.kind == SessionPersistent {
		profile = "persistent-profile"
	}
	return SessionInfo{
		ID: s.id, Kind: s.kind, State: s.state,
		OwnerTaskID: s.owner.TaskID, OwnerAgentID: s.owner.AgentID,
		OwnerKind: s.owner.Kind, Profile: profile,
		Control: s.controlOrDefaultLocked(), NeedsObserve: s.needsObserve,
		URL: sanitizeHref(s.url), Title: cleanPageText(s.title, 200),
		Navigated: s.navigated, CloseCause: s.closeCause,
		LastURL: sanitizeHref(s.closedURL), CreatedAt: s.createdAt,
		LastUsedAt: s.lastUsedAt,
	}
}

// controlOrDefaultLocked: caller holds infoMu.
func (s *browserSession) controlOrDefaultLocked() ControlState {
	if s.control == "" {
		return ControlAgent
	}
	return s.control
}

// setNetError records (or clears, with "") the navigation
// network error for the session's current page.
func (s *browserSession) setNetError(netErr string) {
	s.infoMu.Lock()
	s.netError = truncateStr(netErr, 200)
	s.infoMu.Unlock()
}

func (s *browserSession) netErrorValue() string {
	s.infoMu.RLock()
	defer s.infoMu.RUnlock()
	return s.netError
}

func (s *browserSession) touch() {
	s.infoMu.Lock()
	s.lastUsedAt = time.Now()
	if s.kind == SessionPersistent {
		s.leaseUntil = s.lastUsedAt.Add(mainLeaseTTL)
	}
	s.infoMu.Unlock()
}

// markCloseCause records why the session is closing/failing and
// the page it was on. First cause wins for a given close: a
// watchdog recycle that then surfaces as target-destroyed must
// stay watchdog_recycle, not become crash.
func (s *browserSession) markCloseCause(cause string) {
	s.infoMu.Lock()
	defer s.infoMu.Unlock()
	if s.url != "" && s.url != "about:blank" {
		s.closedURL = s.url
	}
	if s.closeCause == "" {
		s.closeCause = cause
	}
}

func (s *browserSession) closeInfo() (cause, lastURL string) {
	s.infoMu.RLock()
	defer s.infoMu.RUnlock()
	cause, lastURL = s.closeCause, s.closedURL
	if lastURL == "" {
		lastURL = s.url
	}
	return cause, lastURL
}

// closedError is the structured browser_session_closed every
// path returns: cause + last_url attached, never a bare guess.
func (s *browserSession) closedError() *Error {
	cause, lastURL := s.closeInfo()
	if cause == "" {
		cause = "unknown"
	}
	msg := fmt.Sprintf("browser session %q is closed (cause=%s", s.id, cause)
	if lastURL != "" && lastURL != "about:blank" {
		msg += ", page at close: " + sanitizeHref(lastURL)
	}
	msg += "); create a new one with browser_session_open (the persistent main session restores its last page)"
	return &Error{Code: errcode.BrowserSessionClosed, Retryable: true,
		Message: msg, Cause: cause, LastURL: sanitizeHref(lastURL)}
}

// ---- screenshot result (Phase 2) ----

// MaxModelImageBytes caps one screenshot delivered to the model.
// 3MiB PNG base64-encodes to ~4MiB, inside the MCP read limit
// with room for the snapshot text; larger frames are downscaled
// first and only dropped (explicitly) if still over the cap.
const MaxModelImageBytes = 3 << 20

// maxCaptureBytes caps a raw CDP frame (frontend serving path).
const maxCaptureBytes = 10 << 20

// ScreenshotResult is the typed screenshot outcome carried from
// capture through the DTO to the MCP image content block. PNG is
// the real frame bytes; when Truncated is set PNG is empty and
// TruncateReason says why — an image is never silently dropped.
type ScreenshotResult struct {
	PNG            []byte
	MIME           string // image/png
	Width          int    // actual pixels of PNG
	Height         int
	Meta           ScreenshotMeta
	Truncated      bool
	TruncateReason string
}

// fitModelImage validates PNG bytes and downscales until the
// frame fits MaxModelImageBytes. Returns the (possibly scaled)
// bytes and dimensions; truncated=true when even the smallest
// useful scale stays over the cap.
func fitModelImage(pngBytes []byte) (out []byte, w, h int, truncated bool, reason string) {
	cfg, err := png.DecodeConfig(bytes.NewReader(pngBytes))
	if err != nil {
		return nil, 0, 0, true, "captured frame is not a valid PNG: " + err.Error()
	}
	w, h = cfg.Width, cfg.Height
	if len(pngBytes) <= MaxModelImageBytes {
		return pngBytes, w, h, false, ""
	}
	img, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		return nil, w, h, true, "captured PNG could not be decoded for downscaling"
	}
	// Halve until it fits or the frame would become unreadable.
	for scale := 0.5; scale >= 0.125; scale /= 2 {
		nw := int(float64(w) * scale)
		nh := int(float64(h) * scale)
		if nw < 320 || nh < 200 {
			break
		}
		scaled := scaleImage(img, nw, nh)
		var buf bytes.Buffer
		if err := png.Encode(&buf, scaled); err != nil {
			continue
		}
		if buf.Len() <= MaxModelImageBytes {
			return buf.Bytes(), nw, nh, false, ""
		}
	}
	return nil, w, h, true, fmt.Sprintf(
		"screenshot is %d bytes even after downscaling (limit %d); image omitted, use browser_snapshot for page content",
		len(pngBytes), MaxModelImageBytes)
}

// scaleImage is a nearest-neighbour downscale (stdlib only; good
// enough for a model-facing frame, grid labels are drawn after).
func scaleImage(src image.Image, nw, nh int) image.Image {
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	for y := 0; y < nh; y++ {
		sy := b.Min.Y + y*b.Dy()/nh
		for x := 0; x < nw; x++ {
			sx := b.Min.X + x*b.Dx()/nw
			dst.Set(x, y, src.At(sx, sy))
		}
	}
	return dst
}
