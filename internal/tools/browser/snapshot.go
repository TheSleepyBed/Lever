package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	"lever/internal/infrastructure/errcode"
	"lever/internal/kernel"
)

// Numbered-element snapshot: interactive elements get small
// integer refs; the model replies with a ref + snapshot_id only,
// never a selector. Every action re-snapshots afterwards, and a
// stale snapshot_id is refused. Snapshot state is per session:
// one owner's snapshot never invalidates another's.

const (
	maxSnapshotElements = 200
	defaultPageSize     = 60
	maxTypeRunes        = 10000
)

// Element is one numbered interactive element. Field values are
// never included (HasValue only); hrefs have query/fragment stripped.
type Element struct {
	Ref          int    `json:"ref"`
	Tag          string `json:"tag"`
	Role         string `json:"role,omitempty"`
	Type         string `json:"type,omitempty"`
	Text         string `json:"text,omitempty"`
	Label        string `json:"label,omitempty"`
	Placeholder  string `json:"placeholder,omitempty"`
	Autocomplete string `json:"-"`
	Href         string `json:"href,omitempty"`
	Disabled     bool   `json:"disabled,omitempty"`
	Checked      *bool  `json:"checked,omitempty"`
	HasValue     bool   `json:"has_value,omitempty"`
	IsPassword   bool   `json:"is_password,omitempty"`
}

// Snapshot is one numbered view of a session's page. Page text is
// untrusted external content.
type Snapshot struct {
	ID        string    `json:"snapshot_id"`
	URL       string    `json:"url"`
	Title     string    `json:"title"`
	Elements  []Element `json:"elements"`
	Total     int       `json:"total_elements"`
	Offset    int       `json:"offset"`
	Truncated bool      `json:"truncated,omitempty"`
	Captured  time.Time `json:"captured_at"`
	Untrusted bool      `json:"untrusted"`
	Warning   string    `json:"warning"`
	// ContentSource: structured origin label for page-derived
	// content ("web_page_untrusted"); system/user content never
	// carries it. Control mirrors the session handoff state.
	ContentSource string           `json:"content_source,omitempty"`
	Control       ControlState     `json:"control,omitempty"`
	Downloads     []DownloadRecord `json:"downloads,omitempty"`
	// Observation distinguishes the layers explicitly:
	// "dom" (numbered DOM elements) vs "a11y" (compressed
	// accessibility tree in A11y). Refs are only valid with
	// the snapshot_id of the same observation.
	Observation string    `json:"observation,omitempty"`
	A11y        *A11yView `json:"a11y,omitempty"`
	// Session identity/state for this snapshot.
	SessionID    string `json:"session_id,omitempty"`
	SessionKind  string `json:"session_kind,omitempty"`
	SessionState string `json:"session_state,omitempty"`
	// Attached results for source/mouse/screenshot tool calls.
	Source     *SourceResult   `json:"source,omitempty"`
	Mouse      *MouseResult    `json:"mouse,omitempty"`
	Grid       *ScreenshotMeta `json:"grid,omitempty"`
	Screenshot *ScreenshotMeta `json:"screenshot,omitempty"`
	Session    *SessionInfo    `json:"session,omitempty"`
	Sessions   []SessionInfo   `json:"sessions,omitempty"`
	// ImageBase64 carries the fitted PNG for screenshot/grid tool
	// calls so a vision model actually receives the frame (MCP
	// layer turns it into an image content block and strips it
	// from the text channel). Empty + Screenshot.Truncated means
	// the frame was explicitly omitted, with the reason attached.
	ImageBase64 string `json:"image_base64,omitempty"`
	ImageMIME   string `json:"image_mime,omitempty"`
	// Screenshot outcome mirrors (also inside Screenshot meta)
	// so the agent sees the page state without digging:
	// CaptureStatus ok|error_page|failed, FinalURL where the
	// page actually is, NetError the structured network error
	// on the chrome-error page. SnapshotError is set when the
	// DOM snapshot failed but the screenshot still succeeded
	// (the two are decoupled; neither blocks the other).
	CaptureStatus string `json:"capture_status,omitempty"`
	FinalURL      string `json:"final_url,omitempty"`
	NetError      string `json:"net_error,omitempty"`
	SnapshotError string `json:"snapshot_error,omitempty"`

	all []Element // full list for action validation
}

// collectJS gathers visible interactive elements, stores them in
// window.__paRefs[ref] for later actions, and returns JSON. It reads
// labels/text only — never input values, never cookies.
const collectJS = `(() => {
  const sel = 'a[href],button,input,textarea,select,summary,[role="button"],[role="link"],[role="textbox"],[role="checkbox"],[role="radio"],[role="tab"],[role="menuitem"],[onclick],[contenteditable="true"]';
  const els = Array.from(document.querySelectorAll(sel));
  const out = [];
  window.__paRefs = {};
  const labelFor = (el) => {
    let t = el.getAttribute('aria-label') || '';
    if (!t && el.id) {
      const lab = document.querySelector('label[for="' + CSS.escape(el.id) + '"]');
      if (lab) t = lab.innerText || '';
    }
    if (!t && el.closest('label')) t = el.closest('label').innerText || '';
    return (t || el.title || '').trim().replace(/\s+/g, ' ').slice(0, 120);
  };
  for (const el of els) {
    if (out.length >= ` + "200" + `) break;
    const r = el.getBoundingClientRect();
    const style = getComputedStyle(el);
    if (r.width === 0 || r.height === 0 || style.visibility === 'hidden' || style.display === 'none') continue;
    if (el.type === 'hidden') continue;
    const ref = out.length + 1;
    window.__paRefs[ref] = el;
    const isPw = el.type === 'password';
    out.push({
      ref: ref,
      tag: el.tagName.toLowerCase(),
      role: el.getAttribute('role') || '',
      type: (el.type || '').toLowerCase(),
      text: (el.innerText || el.value && el.tagName === 'INPUT' && ['submit','button'].includes(el.type) ? (el.innerText || el.value) : '').trim().replace(/\s+/g, ' ').slice(0, 120),
      label: labelFor(el),
      placeholder: (el.placeholder || '').slice(0, 80),
      autocomplete: el.autocomplete || '',
      href: el.href || '',
      disabled: !!el.disabled,
      checked: (el.type === 'checkbox' || el.type === 'radio') ? !!el.checked : null,
      has_value: !!(el.value && el.value.length),
      is_password: isPw
    });
  }
  return JSON.stringify({url: location.href, title: document.title || '', elements: out});
})()`

// Snapshot captures the main session's page (frontend wrapper).
func (m *Manager) Snapshot(ctx context.Context, offset, limit int) (*Snapshot, error) {
	return m.SnapshotAs(ctx, OwnerFrontend, "", offset, limit)
}

// SnapshotAs captures owner's session page as numbered elements.
func (m *Manager) SnapshotAs(ctx context.Context, owner Owner, sessionID string, offset, limit int) (*Snapshot, error) {
	return m.withSession(ctx, owner, sessionID, "browser_snapshot",
		func(ctx context.Context, cdp *cdpClient, sess *browserSession) (*Snapshot, error) {
			return m.snapshotSession(ctx, cdp, sess, offset, limit)
		})
}

// enforceCurrentURL re-validates the page the session is actually
// on. On a policy violation it blanks the page, drops the stored
// snapshot, and returns the policy error — no private page
// content is ever returned. Caller holds sess sem.
func (m *Manager) enforceCurrentURL(ctx context.Context, cdp *cdpClient, sess *browserSession, action string) error {
	cdpSessionID, _, _ := sess.cdpIDs()
	var current string
	if err := cdp.evaluate(ctx, cdpSessionID,
		`JSON.stringify(location.href)`, &current); err != nil {
		return err
	}
	err := m.Policy().ValidateCurrentURL(ctx, current)
	if err == nil {
		return nil
	}
	var be *Error
	if errors.As(err, &be) && be.Code == errcode.BrowserNavigationFailed {
		// chrome-error: the load failed, this is not a policy
		// violation and the page holds no target content.
		// Refuse the read/action, but never blank the page —
		// destroying the error page would also destroy the
		// screenshot evidence the agent is told to capture.
		return err
	}
	if errors.As(err, &be) && be.Code != "browser_dns_failed" {
		_, _ = cdp.call(ctx, cdpSessionID, "Page.navigate",
			map[string]any{"url": "about:blank"})
		sess.snapshot = nil
		sess.infoMu.Lock()
		sess.navigated = false
		sess.url = "about:blank"
		sess.infoMu.Unlock()
		m.appendLog(ActionLogEntry{Action: "policy_block", SessionID: sess.id, OK: false,
			Code: be.Code, URL: current,
			Detail: "current URL blocked after " + action + "; navigated to about:blank"})
		return &Error{Code: be.Code, Retryable: be.Retryable,
			Message: "current page URL blocked after " + action +
				" (redirect/click into a forbidden target); navigated to about:blank: " + be.Message}
	}
	return err
}

func (m *Manager) snapshotSession(ctx context.Context, cdp *cdpClient, sess *browserSession, offset, limit int) (*Snapshot, error) {
	if err := m.enforceCurrentURL(ctx, cdp, sess, "snapshot"); err != nil {
		return nil, err
	}
	cdpSessionID, _, _ := sess.cdpIDs()
	var payload struct {
		URL      string    `json:"url"`
		Title    string    `json:"title"`
		Elements []Element `json:"elements"`
	}
	if err := cdp.evaluate(ctx, cdpSessionID, collectJS, &payload); err != nil {
		return nil, err
	}
	for i := range payload.Elements {
		payload.Elements[i].Href = sanitizeHref(payload.Elements[i].Href)
		payload.Elements[i].Text = cleanPageText(payload.Elements[i].Text, 120)
		payload.Elements[i].Label = cleanPageText(payload.Elements[i].Label, 120)
		payload.Elements[i].Placeholder = cleanPageText(payload.Elements[i].Placeholder, 80)
		payload.Elements[i].Role = cleanPageText(payload.Elements[i].Role, 40)
		payload.Elements[i].Type = cleanPageText(payload.Elements[i].Type, 40)
	}
	sess.snapSeq++
	h := fnv.New32a()
	fmt.Fprintf(h, "%s|%s|%s|%d|%d", sess.id, payload.URL, payload.Title, len(payload.Elements), sess.snapSeq)
	snap := &Snapshot{
		ID:            fmt.Sprintf("snap-%s-%d-%08x", sess.id, sess.snapSeq, h.Sum32()),
		URL:           sanitizeHref(payload.URL),
		Title:         cleanPageText(payload.Title, 200),
		Total:         len(payload.Elements),
		Captured:      time.Now(),
		Untrusted:     true,
		Warning:       untrustedWarning,
		ContentSource: ContentSourceWebPage,
		Observation:   ObservationDOM,
		all:           payload.Elements,
	}
	sess.snapshot = snap
	sess.setNetError("")  // a real page snapshot: no pending nav failure
	sess.invalidateA11y() // newer observation: a11y refs die
	sess.infoMu.Lock()
	sess.url, sess.title = payload.URL, snap.Title
	sess.lastSnapshotID = snap.ID
	sess.infoMu.Unlock()
	return pageSnapshot(snap, offset, limit), nil
}

func pageSnapshot(snap *Snapshot, offset, limit int) *Snapshot {
	if limit <= 0 {
		limit = defaultPageSize
	}
	if offset < 0 {
		offset = 0
	}
	if offset > len(snap.all) {
		offset = len(snap.all)
	}
	end := offset + limit
	if end > len(snap.all) {
		end = len(snap.all)
	}
	out := *snap
	out.Offset = offset
	out.Elements = append([]Element{}, snap.all[offset:end]...)
	out.Truncated = end < len(snap.all)
	return &out
}

func truncateStr(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}

func resolveRef(sess *browserSession, snapshotID string, ref int) (Element, error) {
	if sess.snapshot == nil {
		return Element{}, &Error{Code: errcode.BrowserNoSnapshot, Message: "no snapshot yet; take a snapshot first"}
	}
	if snapshotID == "" || snapshotID != sess.snapshot.ID {
		return Element{}, &Error{Code: errcode.BrowserStaleSnapshot,
			Message:   fmt.Sprintf("snapshot_id %q is stale (current %q); re-snapshot before acting", snapshotID, sess.snapshot.ID),
			Retryable: true}
	}
	for _, el := range sess.snapshot.all {
		if el.Ref == ref {
			if el.Disabled {
				return Element{}, &Error{Code: errcode.BrowserElementDisabled, Message: fmt.Sprintf("element %d is disabled", ref)}
			}
			return el, nil
		}
	}
	return Element{}, &Error{Code: errcode.BrowserBadRef, Message: fmt.Sprintf("ref %d not in current snapshot (1..%d)", ref, len(sess.snapshot.all))}
}

// liveElement re-probes the live DOM node behind a snapshot ref
// immediately before dispatch (Phase 5 TOCTOU): classification
// and approval binding must describe the element that will
// actually receive the action, not the one snapshot saw. It
// returns the live descriptor and centre point; a disconnected
// node is browser_element_gone, a probe failure is an error —
// never a silent pass.
func (m *Manager) liveElement(ctx context.Context, cdp *cdpClient, sess *browserSession, ref int) (Element, struct{ X, Y float64 }, error) {
	var point struct{ X, Y float64 }
	cdpSessionID, _, _ := sess.cdpIDs()
	js := fmt.Sprintf(`(() => { /*lever-live-probe*/
		const el = window.__paRefs && window.__paRefs[%d];
		if (!el || !el.isConnected) return JSON.stringify(null);
		el.scrollIntoView({block:'center'});
		const r = el.getBoundingClientRect();
		const labelFor = (e) => {
			let t = e.getAttribute('aria-label') || '';
			if (!t && e.id) { const lab = document.querySelector('label[for="' + CSS.escape(e.id) + '"]'); if (lab) t = lab.innerText || ''; }
			if (!t && e.closest('label')) t = e.closest('label').innerText || '';
			return (t || e.title || '').trim().replace(/\s+/g, ' ').slice(0, 120);
		};
		return JSON.stringify({
			tag: el.tagName.toLowerCase(), role: el.getAttribute('role') || '',
			type: (el.type || '').toLowerCase(),
			text: (el.innerText || (el.tagName === 'INPUT' && ['submit','button'].includes(el.type) ? el.value : '') || '').trim().replace(/\s+/g, ' ').slice(0, 120),
			label: labelFor(el), placeholder: (el.placeholder || '').slice(0, 80),
			autocomplete: el.autocomplete || '', href: el.href || '',
			disabled: !!el.disabled, is_password: el.type === 'password',
			x: r.left + r.width/2, y: r.top + r.height/2,
			w: r.width, h: r.height
		}); })()`, ref)
	var probe struct {
		Element
		X float64 `json:"x"`
		Y float64 `json:"y"`
		W float64 `json:"w"`
		H float64 `json:"h"`
	}
	if err := cdp.evaluate(ctx, cdpSessionID, js, &probe); err != nil {
		return Element{}, point, err
	}
	if probe.Tag == "" {
		return Element{}, point, &Error{Code: errcode.BrowserElementGone, Retryable: true,
			Message: fmt.Sprintf("element %d is no longer on the page; re-snapshot", ref)}
	}
	el := probe.Element
	el.Ref = ref
	el.Href = sanitizeHref(el.Href)
	el.Text = cleanPageText(el.Text, 120)
	el.Label = cleanPageText(el.Label, 120)
	el.Placeholder = cleanPageText(el.Placeholder, 80)
	if el.Disabled {
		return el, point, &Error{Code: errcode.BrowserElementDisabled,
			Message: fmt.Sprintf("element %d is now disabled; re-snapshot", ref)}
	}
	point.X, point.Y = probe.X, probe.Y
	return el, point, nil
}

// checkLiveIdentity refuses when the live node materially
// differs from the snapshot element (tag/type/password/href):
// the ref no longer means what the model/human approved.
func checkLiveIdentity(snapEl, live Element) error {
	if snapEl.Tag != "" && live.Tag != "" && snapEl.Tag != live.Tag ||
		snapEl.Type != live.Type ||
		snapEl.IsPassword != live.IsPassword ||
		(snapEl.Href != "" && live.Href != "" && snapEl.Href != live.Href) {
		return &Error{Code: errcode.BrowserStaleSnapshot, Retryable: true,
			Message: fmt.Sprintf("element %d changed since snapshot (%s/%s -> %s/%s); re-snapshot before acting",
				snapEl.Ref, snapEl.Tag, snapEl.Type, live.Tag, live.Type)}
	}
	return nil
}

// focusedElement describes document.activeElement for press
// classification (Enter submits forms; Space activates buttons).
func (m *Manager) focusedElement(ctx context.Context, cdp *cdpClient, sess *browserSession) (Element, bool) {
	cdpSessionID, _, _ := sess.cdpIDs()
	js := `(() => { /*lever-focused-probe*/
		const el = document.activeElement;
		if (!el || el === document.body) return JSON.stringify(null);
		const form = el.closest ? el.closest('form') : null;
		return JSON.stringify({
			tag: el.tagName.toLowerCase(), role: el.getAttribute('role') || '',
			type: (el.type || '').toLowerCase(),
			text: (el.innerText || '').trim().replace(/\s+/g, ' ').slice(0, 120),
			label: (el.getAttribute('aria-label') || el.title || '').slice(0, 120),
			placeholder: (el.placeholder || '').slice(0, 80),
			autocomplete: el.autocomplete || '', href: el.href || '',
			is_password: el.type === 'password',
			form_action: form ? (form.action || '') : '',
			form_method: form ? (form.method || '') : ''
		}); })()`
	var probe struct {
		Element
		FormAction string `json:"form_action"`
		FormMethod string `json:"form_method"`
	}
	if err := cdp.evaluate(ctx, cdpSessionID, js, &probe); err != nil || probe.Tag == "" {
		return Element{}, false
	}
	el := probe.Element
	el.Href = sanitizeHref(el.Href)
	el.Text = cleanPageText(el.Text, 120)
	el.Label = cleanPageText(el.Label, 120)
	if probe.FormAction != "" {
		// Fold the form target into Href so classifyClick's
		// high-risk word scan sees pay/delete endpoints too.
		if el.Href == "" {
			el.Href = sanitizeHref(probe.FormAction)
		}
		el.Label = cleanPageText(el.Label+" form:"+probe.FormMethod+" "+sanitizeHref(probe.FormAction), 160)
	}
	return el, true
}

// waitReady polls document.readyState until interactive/complete.
// Polling the real condition, never a fixed sleep.
func (m *Manager) waitReady(ctx context.Context, cdp *cdpClient, sess *browserSession, timeout time.Duration) {
	cdpSessionID, _, _ := sess.cdpIDs()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		var state string
		err := cdp.evaluate(ctx, cdpSessionID,
			`JSON.stringify(document.readyState)`, &state)
		if err == nil && state == "complete" {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (m *Manager) afterAction(ctx context.Context, cdp *cdpClient, sess *browserSession, action string) (*Snapshot, error) {
	m.waitReady(ctx, cdp, sess, 10*time.Second)
	if err := m.enforceCurrentURL(ctx, cdp, sess, action); err != nil {
		return nil, err
	}
	if q := checkDownloads(m.downloadDir(), m.cfgSnapshot().MaxDownloadBytes); len(q) > 0 {
		m.appendLog(ActionLogEntry{Action: "download_quarantine", SessionID: sess.id, OK: true,
			Detail: "oversize downloads quarantined: " + strings.Join(q, ", ")})
	}
	return m.snapshotSession(ctx, cdp, sess, 0, 0)
}

// verifyNavigated polls the target's real location after a
// navigate. Page.navigate succeeding on paper while the tab
// stays on about:blank (Windows headed: navigate sent to a
// target that was replaced, or a window the agent cannot see)
// must surface as an explicit error carrying the actual URL —
// otherwise the agent believes it is on the page, cannot find
// anything, and loops opening new blank windows.
func (m *Manager) verifyNavigated(ctx context.Context, cdp *cdpClient, sess *browserSession, want string) error {
	cdpSessionID, _, _ := sess.cdpIDs()
	deadline := time.Now().Add(3 * time.Second)
	actual := ""
	for {
		var href string
		if err := cdp.evaluate(ctx, cdpSessionID, `JSON.stringify(location.href)`, &href); err == nil {
			actual = href
			if href != "" && href != "about:blank" &&
				!strings.HasPrefix(href, "chrome://newtab") &&
				!strings.HasPrefix(href, "edge://newtab") &&
				!strings.HasPrefix(href, "chrome://new-tab-page") {
				return nil
			}
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(100 * time.Millisecond):
		}
	}
	sess.infoMu.Lock()
	sess.navigated = true // a page exists; agent may screenshot it
	sess.url = actual
	sess.infoMu.Unlock()
	m.appendLog(ActionLogEntry{Action: "navigate_verify_failed", SessionID: sess.id, OK: false,
		Code: errcode.BrowserNavigationFailed, URL: want,
		Detail: "actual location after navigate: " + actual})
	return &Error{Code: errcode.BrowserNavigationFailed, Retryable: true,
		Message: fmt.Sprintf("Navigation did not actually land: target %s, but the page is actually at %q (session_id=%s). Do not keep opening new sessions/windows; look at the current page with browser_snapshot or browser_screenshot first, then retry browser_navigate with the same session_id", want, actual, sess.id)}
}

// isTransientNavError reports network errors worth one
// internal navigate retry (network switch, reset, aborted
// load) vs real failures (DNS, refused, TLS) the model
// should see immediately.
func isTransientNavError(errorText string) bool {
	for _, code := range []string{
		"ERR_NETWORK_CHANGED", "ERR_CONNECTION_RESET",
		"ERR_CONNECTION_ABORTED", "ERR_NETWORK_IO_SUSPENDED",
	} {
		if strings.Contains(errorText, code) {
			return true
		}
	}
	return false
}

// Navigate opens a policy-checked URL in the main session.
func (m *Manager) Navigate(ctx context.Context, rawURL string) (*Snapshot, error) {
	return m.NavigateAs(ctx, OwnerFrontend, "", rawURL)
}

// NavigateAs opens a policy-checked URL in owner's session.
func (m *Manager) NavigateAs(ctx context.Context, owner Owner, sessionID, rawURL string) (*Snapshot, error) {
	return m.NavigateWaitAs(ctx, owner, sessionID, rawURL, "")
}

// NavigateWaitAs is NavigateAs with a wait_until condition
// (domcontentloaded|load|networkidle; "" = load, the previous
// behaviour). The wait polls the real condition, never a
// fixed sleep.
func (m *Manager) NavigateWaitAs(ctx context.Context, owner Owner, sessionID, rawURL, waitUntil string) (*Snapshot, error) {
	// wait_until is validated before anything navigates: an
	// illegal value must not be discovered after the page has
	// already moved (or silently treated as load).
	waitKind, werr := normaliseWaitUntil(waitUntil)
	if werr != nil {
		return nil, werr
	}
	u, err := m.Policy().ValidateNavigationURL(ctx, rawURL)
	if err != nil {
		m.appendLog(ActionLogEntry{Action: "navigate", OK: false, Code: errCode(err), URL: rawURL})
		return nil, err
	}
	if err := m.checkEnabled(); err != nil {
		return nil, err
	}
	// Resolve first and hand the URL to target creation: if this
	// navigate has to create the target (first window/tab, crash
	// recovery), createTarget loads the destination directly
	// instead of an about:blank the agent must then discover.
	sess, err := m.resolveForOp(owner, sessionID, true)
	if err != nil {
		return nil, err
	}
	sess.infoMu.Lock()
	sess.pendingURL = u.String()
	sess.infoMu.Unlock()
	return m.withResolvedSession(ctx, owner, sess, "browser_navigate", true,
		func(ctx context.Context, cdp *cdpClient, sess *browserSession) (*Snapshot, error) {
			cdpSessionID, _, _ := sess.cdpIDs()
			sess.infoMu.Lock()
			createdWith := sess.createdWithURL
			sess.createdWithURL = ""
			sess.pendingURL = ""
			sess.infoMu.Unlock()
			if createdWith == u.String() {
				// Target was created already loading this URL;
				// verify where it actually landed and snapshot.
				sess.setNetError("")
				if err := m.verifyNavigated(ctx, cdp, sess, u.String()); err != nil {
					return nil, err
				}
				sess.infoMu.Lock()
				sess.navigated = true
				sess.url = u.String()
				sess.infoMu.Unlock()
				sess.invalidateA11y()
				m.appendLog(ActionLogEntry{Action: "navigate", SessionID: sess.id, OK: true, URL: u.String(),
					Detail: "target created with URL"})
				return m.afterAction(ctx, cdp, sess, "navigate")
			}
			sess.setNetError("")
			// Transient network errors (ERR_NETWORK_CHANGED when
			// the machine switches network/proxy, connection
			// reset) get exactly one internal retry: surfacing
			// them made the model screenshot the error page and
			// re-navigate itself (2027-01-02 Gemini run).
			var nav struct {
				ErrorText string `json:"errorText"`
			}
			for attempt := 0; ; attempt++ {
				raw, err := cdp.call(ctx, cdpSessionID, "Page.navigate", map[string]any{"url": u.String()})
				if err != nil {
					m.appendLog(ActionLogEntry{Action: "navigate", SessionID: sess.id, OK: false, Code: errCode(err), URL: u.String()})
					return nil, err
				}
				nav.ErrorText = ""
				_ = json.Unmarshal(raw, &nav)
				if nav.ErrorText == "" || attempt > 0 || !isTransientNavError(nav.ErrorText) {
					break
				}
				m.appendLog(ActionLogEntry{Action: "navigate_transient_retry", SessionID: sess.id, OK: true, URL: u.String(),
					Detail: nav.ErrorText + "; retrying once internally"})
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(400 * time.Millisecond):
				}
			}
			if nav.ErrorText != "" {
				ne := &Error{Code: errcode.BrowserNavigationFailed, Retryable: true,
					Message: fmt.Sprintf("navigation to %s failed: %s (check network, proxy and DNS)",
						u.Host, nav.ErrorText)}
				// The target now shows Chromium's error page:
				// a page exists, so mark navigated (with the
				// attempted URL) instead of leaving the session
				// "no page" — otherwise the agent cannot even
				// screenshot the error it is supposed to report.
				sess.infoMu.Lock()
				sess.navigated = true
				sess.url = u.String()
				sess.infoMu.Unlock()
				sess.setNetError(nav.ErrorText)
				sess.snapshot = nil
				sess.invalidateA11y()
				m.appendLog(ActionLogEntry{Action: "navigate", SessionID: sess.id, OK: false, Code: ne.Code, URL: u.String(), Detail: nav.ErrorText})
				m.errors.recordNavigation(ctx, u.String(), nav.ErrorText)
				return nil, ne
			}
			if err := m.verifyNavigated(ctx, cdp, sess, u.String()); err != nil {
				return nil, err
			}
			sess.infoMu.Lock()
			sess.navigated = true
			sess.url = u.String()
			sess.infoMu.Unlock()
			sess.invalidateA11y() // navigation kills a11y refs
			m.appendLog(ActionLogEntry{Action: "navigate", SessionID: sess.id, OK: true, URL: u.String()})
			if waitKind != "" {
				cond, cerr := normaliseWaitCondition(WaitCondition{Kind: waitKind, Timeout: 30 * time.Second})
				if cerr != nil {
					return nil, cerr
				}
				{
					// Best-effort readiness: a slow page still
					// returns its snapshot rather than failing
					// the navigation the user asked for.
					_, _ = m.waitForCondition(ctx, cdp, sess, cond)
				}
			}
			return m.afterAction(ctx, cdp, sess, "navigate")
		})
}

// Click clicks a numbered element in the main session.
func (m *Manager) Click(ctx context.Context, snapshotID string, ref int, approved bool) (*Snapshot, error) {
	return m.ClickAs(ctx, OwnerFrontend, "", snapshotID, ref, approved)
}

func (m *Manager) ClickAs(ctx context.Context, owner Owner, sessionID, snapshotID string, ref int, approved bool) (*Snapshot, error) {
	return m.withSession(ctx, owner, sessionID, "browser_click",
		func(ctx context.Context, cdp *cdpClient, sess *browserSession) (*Snapshot, error) {
			if err := m.enforceCurrentURL(ctx, cdp, sess, "click"); err != nil {
				return nil, err
			}
			if isA11ySnapshotID(snapshotID) {
				return m.clickA11yRef(ctx, owner, cdp, sess, snapshotID, ref, approved)
			}
			el, err := resolveRef(sess, snapshotID, ref)
			if err != nil {
				m.appendLog(ActionLogEntry{Action: "click", SessionID: sess.id, Ref: ref, OK: false, Code: errCode(err)})
				return nil, err
			}
			// Phase 5 TOCTOU: re-probe the live node and
			// classify THAT; approval binds to its identity.
			live, point, err := m.liveElement(ctx, cdp, sess, ref)
			if err != nil {
				m.appendLog(ActionLogEntry{Action: "click", SessionID: sess.id, Ref: ref, OK: false, Code: errCode(err)})
				return nil, err
			}
			if err := checkLiveIdentity(el, live); err != nil {
				return nil, err
			}
			el = live
			if needs, reason := classifyClick(live); needs {
				pageURL := sess.info().URL
				if err := m.approvalGate(approvalBinding{
					owner: owner, sessionID: sess.id, tool: "browser_click",
					argsHash:   hashArgs(fmt.Sprint(ref)),
					snapshotID: snapshotID, ref: ref,
					identity: elementIdentity(live, pageURL),
					reason:   reason, target: live.Tag + " " + live.Text + " " + live.Label,
					pageURL: pageURL,
					replay: func() error {
						_, err := m.ClickAs(context.Background(), owner, sessionID, snapshotID, ref, true)
						return err
					},
				}, approved); err != nil {
					return nil, err
				}
			}
			// Receives-events check: never silently click an
			// overlay covering the element (login prompts etc.).
			if pt, herr := m.clickPointForRef(ctx, cdp, sess, ref, point); herr != nil {
				m.appendLog(ActionLogEntry{Action: "click", SessionID: sess.id, Ref: ref, OK: false, Code: errCode(herr)})
				return nil, herr
			} else {
				point = pt
			}
			cdpSessionID, _, _ := sess.cdpIDs()
			for _, ev := range []string{"mouseMoved", "mousePressed", "mouseReleased"} {
				params := map[string]any{"type": ev, "x": point.X, "y": point.Y}
				if ev != "mouseMoved" {
					params["button"] = "left"
					params["clickCount"] = 1
				}
				if _, err := cdp.call(ctx, cdpSessionID, "Input.dispatchMouseEvent", params); err != nil {
					m.appendLog(ActionLogEntry{Action: "click", SessionID: sess.id, Ref: ref, OK: false, Code: errCode(err)})
					return nil, err
				}
			}
			m.appendLog(ActionLogEntry{Action: "click", SessionID: sess.id, Ref: ref, OK: true,
				Detail: truncateStr(el.Text+" "+el.Label, 80)})
			return m.afterAction(ctx, cdp, sess, "click")
		})
}

// Type types text into a numbered field in the main session.
// Password/OTP/payment fields need approved=true. Text never logged.
func (m *Manager) Type(ctx context.Context, snapshotID string, ref int, text string, clear, approved bool) (*Snapshot, error) {
	return m.TypeAs(ctx, OwnerFrontend, "", snapshotID, ref, text, clear, approved)
}

func (m *Manager) TypeAs(ctx context.Context, owner Owner, sessionID, snapshotID string, ref int, text string, clear, approved bool) (*Snapshot, error) {
	if r := []rune(text); len(r) > maxTypeRunes {
		text = string(r[:maxTypeRunes])
	}
	return m.withSession(ctx, owner, sessionID, "browser_type",
		func(ctx context.Context, cdp *cdpClient, sess *browserSession) (*Snapshot, error) {
			if err := m.enforceCurrentURL(ctx, cdp, sess, "type"); err != nil {
				return nil, err
			}
			if isA11ySnapshotID(snapshotID) {
				return m.typeA11yRef(ctx, owner, cdp, sess, snapshotID, ref, text, clear, approved)
			}
			el, err := resolveRef(sess, snapshotID, ref)
			if err != nil {
				m.appendLog(ActionLogEntry{Action: "type", SessionID: sess.id, Ref: ref, OK: false, Code: errCode(err)})
				return nil, err
			}
			live, _, err := m.liveElement(ctx, cdp, sess, ref)
			if err != nil {
				m.appendLog(ActionLogEntry{Action: "type", SessionID: sess.id, Ref: ref, OK: false, Code: errCode(err)})
				return nil, err
			}
			if err := checkLiveIdentity(el, live); err != nil {
				return nil, err
			}
			el = live
			if live.Type == "file" {
				return nil, &Error{Code: errcode.BrowserUploadForbidden,
					Message: "ref is a file input; use browser_upload (workspace file, human approval) instead of typing a path"}
			}
			if needs, reason := classifyType(live); needs {
				pageURL := sess.info().URL
				// Typed text binds by hash+length only.
				if err := m.approvalGate(approvalBinding{
					owner: owner, sessionID: sess.id, tool: "browser_type",
					argsHash: hashArgs(fmt.Sprint(ref), fmt.Sprint(clear),
						fmt.Sprint(len([]rune(text))), hashArgs(text)),
					snapshotID: snapshotID, ref: ref,
					identity: elementIdentity(live, pageURL),
					reason:   reason, target: live.Tag + " " + live.Label,
					pageURL: pageURL,
					replay: func() error {
						_, err := m.TypeAs(context.Background(), owner, sessionID, snapshotID, ref, text, clear, true)
						return err
					},
				}, approved); err != nil {
					return nil, err
				}
			}
			cdpSessionID, _, _ := sess.cdpIDs()
			focusJS := fmt.Sprintf(`(() => { const el = window.__paRefs && window.__paRefs[%d];
				if (!el || !el.isConnected) return JSON.stringify(false);
				el.scrollIntoView({block:'center'}); el.focus();
				if (%v && el.select) el.select();
				return JSON.stringify(true); })()`, ref, clear)
			var focused bool
			if err := cdp.evaluate(ctx, cdpSessionID, focusJS, &focused); err != nil {
				return nil, err
			}
			if !focused {
				return nil, &Error{Code: errcode.BrowserElementGone, Message: fmt.Sprintf("element %d is no longer on the page; re-snapshot", ref), Retryable: true}
			}
			if clear {
				for _, ev := range []map[string]any{
					{"type": "keyDown", "key": "a", "code": "KeyA", "modifiers": 2},
					{"type": "keyUp", "key": "a", "code": "KeyA", "modifiers": 2},
					{"type": "keyDown", "key": "Backspace", "code": "Backspace"},
					{"type": "keyUp", "key": "Backspace", "code": "Backspace"},
				} {
					_, _ = cdp.call(ctx, cdpSessionID, "Input.dispatchKeyEvent", ev)
				}
			}
			if _, err := cdp.call(ctx, cdpSessionID, "Input.insertText", map[string]any{"text": text}); err != nil {
				m.appendLog(ActionLogEntry{Action: "type", SessionID: sess.id, Ref: ref, OK: false, Code: errCode(err)})
				return nil, err
			}
			m.appendLog(ActionLogEntry{Action: "type", SessionID: sess.id, Ref: ref, OK: true,
				Detail: fmt.Sprintf("typed %d chars into %s (content not logged)", len([]rune(text)), el.Tag)})
			return m.afterAction(ctx, cdp, sess, "type")
		})
}

var allowedKeys = map[string]string{
	"Enter": "Enter", "Tab": "Tab", "Escape": "Escape", "Backspace": "Backspace",
	"Delete": "Delete", "ArrowDown": "ArrowDown", "ArrowUp": "ArrowUp",
	"ArrowLeft": "ArrowLeft", "ArrowRight": "ArrowRight",
	"PageDown": "PageDown", "PageUp": "PageUp", "Home": "Home", "End": "End",
	"Space": "Space",
}

// Press sends one whitelisted key in the main session.
func (m *Manager) Press(ctx context.Context, key string) (*Snapshot, error) {
	return m.PressAs(ctx, OwnerFrontend, "", key, false)
}

func (m *Manager) PressAs(ctx context.Context, owner Owner, sessionID, key string, approved bool) (*Snapshot, error) {
	code, ok := allowedKeys[key]
	if !ok {
		return nil, &Error{Code: errcode.BrowserBadKey, Message: fmt.Sprintf("key %q not allowed", key)}
	}
	return m.withSession(ctx, owner, sessionID, "browser_press",
		func(ctx context.Context, cdp *cdpClient, sess *browserSession) (*Snapshot, error) {
			if err := m.enforceCurrentURL(ctx, cdp, sess, "press"); err != nil {
				return nil, err
			}
			// Enter submits forms and Space activates buttons:
			// classify the live focused element like a click
			// (Phase 5: press must not bypass approval).
			if key == "Enter" || key == "Space" {
				if focused, ok := m.focusedElement(ctx, cdp, sess); ok {
					needs, reason := classifyClick(focused)
					// Enter in an ordinary form (chat send, search)
					// is everyday browsing and passes; only
					// sensitive fields and high-risk focused
					// elements (classifyClick above) are gated.
					if !needs && key == "Enter" {
						if n2, r2 := classifyType(focused); n2 {
							needs, reason = true, "pressing Enter in a sensitive field ("+r2+")"
						}
					}
					if needs {
						pageURL := sess.info().URL
						if err := m.approvalGate(approvalBinding{
							owner: owner, sessionID: sess.id, tool: "browser_press",
							argsHash: hashArgs(key),
							identity: elementIdentity(focused, pageURL),
							reason:   reason, target: focused.Tag + " " + focused.Text + " " + focused.Label,
							pageURL: pageURL,
							replay: func() error {
								_, err := m.PressAs(context.Background(), owner, sessionID, key, true)
								return err
							},
						}, approved); err != nil {
							return nil, err
						}
					}
				}
			}
			cdpSessionID, _, _ := sess.cdpIDs()
			for _, ev := range []string{"keyDown", "keyUp"} {
				if _, err := cdp.call(ctx, cdpSessionID, "Input.dispatchKeyEvent", map[string]any{
					"type": ev, "key": key, "code": code,
				}); err != nil {
					m.appendLog(ActionLogEntry{Action: "press", SessionID: sess.id, OK: false, Code: errCode(err), Detail: key})
					return nil, err
				}
			}
			m.appendLog(ActionLogEntry{Action: "press", SessionID: sess.id, OK: true, Detail: key})
			return m.afterAction(ctx, cdp, sess, "press")
		})
}

// Scroll scrolls the main session page by dy pixels (capped).
func (m *Manager) Scroll(ctx context.Context, dy int) (*Snapshot, error) {
	return m.ScrollAs(ctx, OwnerFrontend, "", dy)
}

func (m *Manager) ScrollAs(ctx context.Context, owner Owner, sessionID string, dy int) (*Snapshot, error) {
	return m.ScrollAtAs(ctx, owner, sessionID, 0, dy, -1, -1)
}

// ScrollAtAs scrolls the pane that actually owns scrolling
// (inner overflow container under x,y — default viewport centre —
// else the largest visible scrollable pane), not just the window:
// chat UIs keep the document fixed, so window.scrollBy is a no-op
// there. dx/dy capped; dy=0 with dx=0 defaults to one page down.
func (m *Manager) ScrollAtAs(ctx context.Context, owner Owner, sessionID string, dx, dy int, px, py float64) (*Snapshot, error) {
	clamp := func(v int) int {
		if v > 5000 {
			return 5000
		}
		if v < -5000 {
			return -5000
		}
		return v
	}
	dx, dy = clamp(dx), clamp(dy)
	if dx == 0 && dy == 0 {
		dy = 600
	}
	return m.withSession(ctx, owner, sessionID, "browser_scroll",
		func(ctx context.Context, cdp *cdpClient, sess *browserSession) (*Snapshot, error) {
			if err := m.enforceCurrentURL(ctx, cdp, sess, "scroll"); err != nil {
				return nil, err
			}
			detail, err := m.scrollInSession(ctx, cdp, sess, dx, dy, px, py)
			if err != nil {
				m.appendLog(ActionLogEntry{Action: "scroll", SessionID: sess.id, OK: false, Code: errCode(err)})
				return nil, err
			}
			m.appendLog(ActionLogEntry{Action: "scroll", SessionID: sess.id, OK: true, Detail: detail})
			snap, err := m.afterAction(ctx, cdp, sess, "scroll")
			if err == nil && snap != nil {
				snap.Warning += " | scroll: " + detail
			}
			return snap, err
		})
}

// Wait waits until text appears in the main session page.
func (m *Manager) Wait(ctx context.Context, text string, timeout time.Duration) (*Snapshot, error) {
	return m.WaitAs(ctx, OwnerFrontend, "", text, timeout)
}

// WaitAs waits for text (legacy form; see WaitConditionAs for
// selector/url/domcontentloaded/load/networkidle). An empty
// text waits for page load — never a fixed sleep.
func (m *Manager) WaitAs(ctx context.Context, owner Owner, sessionID, text string, timeout time.Duration) (*Snapshot, error) {
	kind := "text"
	if text == "" {
		kind = "load"
	}
	return m.WaitConditionAs(ctx, owner, sessionID,
		WaitCondition{Kind: kind, Text: text, Timeout: timeout})
}

// ToolSpec describes one model-facing browser tool.
type ToolSpec struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Args        []string `json:"args"`
}

// Tools lists the 18 browser tools a model may call when the
// module is enabled: 15 page tools (each accepts an optional
// session_id; omitted = your default session) plus 3 session
// tools. Status/stop/approval-decisions stay user/API operations.
func Tools() []ToolSpec {
	return []ToolSpec{
		{"browser_navigate", "Open an http/https URL (policy-checked), returns numbered DOM snapshot; wait_until=domcontentloaded|load|networkidle", []string{"url", "wait_until", "session_id"}},
		{"browser_snapshot", "Re-read current page as numbered DOM elements (observation=dom)", []string{"offset", "limit", "session_id"}},
		{"browser_a11y_snapshot", "Compressed accessibility tree (observation=a11y, distinct from DOM snapshot): role/name/state lines, refs for click/type; filter with roles/query/interactive_only, page with offset/limit, subtree with root_snapshot_id+root_ref", []string{"offset", "limit", "roles", "query", "interactive_only", "root_snapshot_id", "root_ref", "max_depth", "session_id"}},
		{"browser_click", "Click element ref from snapshot_id (high-risk needs approval)", []string{"snapshot_id", "ref", "session_id"}},
		{"browser_type", "Type text into element ref (password/OTP/payment needs approval)", []string{"snapshot_id", "ref", "text", "clear", "session_id"}},
		{"browser_press", "Press one key: Enter/Tab/Escape/arrows/PageDown/...", []string{"key", "session_id"}},
		{"browser_scroll", "Scroll by dy (and optional dx) pixels: auto-finds the inner scrollable pane (chat/answer areas), optional x,y point over the pane; result warning says what moved", []string{"dy", "dx", "x", "y", "session_id"}},
		{"browser_wait", "Wait for a condition (max 30s): condition=text|selector|url|domcontentloaded|load|networkidle with text/selector/url_contains; never a fixed sleep", []string{"condition", "text", "selector", "selector_visible", "url_contains", "timeout_ms", "session_id"}},
		{"browser_screenshot", "Capture one PNG frame; vision models receive the image, text models use the snapshot", []string{"session_id"}},
		{"browser_source", "Find DOM elements by CSS selector or visible text; returns tag/text/attrs + centre coords (untrusted)", []string{"selector", "text", "limit", "session_id"}},
		{"browser_mouse", "Mouse move/click/double_click/drag/swipe at absolute viewport coords x,y (drag/swipe also to_x,to_y; swipe = touch gesture for touch-scroll panes/carousels; high-risk click needs approval)", []string{"action", "x", "y", "to_x", "to_y", "session_id"}},
		{"browser_screenshot_grid", "Screenshot with 100px coordinate grid labels; read x,y then browser_mouse", []string{"session_id"}},
		{"browser_upload", "Upload a workspace file to an input[type=file] ref; always needs human approval bound to file hash (path is workspace-relative)", []string{"snapshot_id", "ref", "path", "session_id"}},
		{"browser_downloads", "List structured download records (filename/state/bytes; files land in the controlled download dir, never opened)", []string{"session_id"}},
		{"browser_handoff_request", "Request human takeover of your session (login/captcha): creates handoff_pending; the user must confirm in the Lever browser page, then agent page ops are refused until handback", []string{"session_id"}},
		{"browser_session_open", "Open a browser session: kind=isolated (private, no login state) or persistent (main login session lease)", []string{"kind"}},
		{"browser_session_close", "Close one of your browser sessions", []string{"session_id"}},
		{"browser_session_list", "List your browser sessions", []string{}},
	}
}

// ExecuteTool dispatches one model tool call as the frontend
// owner (legacy wrapper). approved must only be true after a
// human approval card for this exact action.
func (m *Manager) ExecuteTool(ctx context.Context, name string, args map[string]any, approved bool) (*Snapshot, error) {
	return m.ExecuteToolAs(ctx, OwnerFrontend, name, args, approved)
}

// ExecuteToolAs dispatches one tool call for owner. Ownership is
// enforced here/server-side: args may name a session_id, but it
// must belong to owner; owner identity itself never comes from
// args. Screenshot tools return the real frame (fitted, or
// explicitly truncated) alongside the snapshot.
func (m *Manager) ExecuteToolAs(ctx context.Context, owner Owner, name string, args map[string]any, approved bool) (*Snapshot, error) {
	if err := m.checkEnabled(); err != nil {
		return nil, err
	}
	// Defence in depth at the server boundary: identity and
	// approval never come from model arguments, whatever the
	// calling layer did. Only the human frontend and an
	// approved workflow node may carry approved=true; agent
	// owners go through the pending-approval record instead.
	if args != nil {
		delete(args, "approved")
		delete(args, "owner_task_id")
		delete(args, "owner_agent_id")
		delete(args, "owner_kind")
	}
	if owner.Kind != "frontend" && owner.Kind != "workflow" && owner.Kind != "system" {
		approved = false
	}
	if !strings.HasPrefix(name, "browser_") {
		name = "browser_" + name
	}
	// Strict parameter validation before any session/process
	// work: wrong types, unknown keys, missing required params
	// and illegal wait_until fail as browser_invalid_params
	// instead of being silently coerced (params.go).
	if err := validateToolParams(name, args); err != nil {
		return nil, err
	}
	str := func(k string) string { s, _ := args[k].(string); return s }
	num := func(k string) int {
		switch v := args[k].(type) {
		case float64:
			return int(v)
		case int:
			return v
		case json.Number:
			n, _ := v.Int64()
			return int(n)
		}
		return 0
	}
	boolean := func(k string) bool { b, _ := args[k].(bool); return b }
	sessionID := str("session_id")

	switch name {
	case "browser_session_open":
		info, err := m.OpenSession(ctx, owner, SessionKind(str("kind")))
		if err != nil {
			return nil, err
		}
		openURL := info.URL
		if openURL == "" {
			openURL = "about:blank"
		}
		// Report the real current page: a reopened persistent
		// session may already sit on its restored URL, and
		// telling the agent "about:blank, navigate again" made
		// it re-open the same site (2027-01-02 report).
		warning := "session opened on about:blank (no page loaded yet); call browser_navigate with session_id=" + info.ID + " and the target url — do not open another session"
		if info.Navigated && openURL != "about:blank" {
			warning = "session is already on " + openURL + "; do not re-navigate unless you need a different page — browser_snapshot/browser_screenshot to observe it"
		}
		return &Snapshot{
			URL: openURL, Title: info.Title, Elements: []Element{},
			Captured: time.Now(), Untrusted: true,
			Warning:      warning,
			SessionID:    info.ID,
			SessionKind:  string(info.Kind),
			SessionState: string(info.State),
			Session:      &info,
		}, nil
	case "browser_session_close":
		if sessionID == "" {
			return nil, invalidParams(name, "session_id", "is required (browser_session_list shows your sessions)")
		}
		info, err := m.CloseSession(ctx, owner, sessionID)
		if err != nil {
			return nil, err
		}
		return &Snapshot{
			Elements: []Element{}, Captured: time.Now(), Untrusted: true,
			Warning:      "session closed",
			SessionID:    info.ID,
			SessionKind:  string(info.Kind),
			SessionState: string(info.State),
			Session:      &info,
		}, nil
	case "browser_session_list":
		sessions := m.ListSessions(owner)
		return &Snapshot{
			Elements: []Element{}, Total: len(sessions),
			Captured: time.Now(), Untrusted: true,
			Warning:  "your browser sessions (persistent=main login session, isolated=private no-login)",
			Sessions: sessions,
		}, nil
	case "browser_navigate":
		return m.NavigateWaitAs(ctx, owner, sessionID, str("url"), str("wait_until"))
	case "browser_snapshot":
		return m.SnapshotAs(ctx, owner, sessionID, num("offset"), num("limit"))
	case "browser_a11y_snapshot":
		var roles []string
		if r := str("roles"); r != "" {
			roles = strings.Split(r, ",")
		}
		if arr, ok := args["roles"].([]any); ok {
			roles = nil
			for _, v := range arr {
				if s, ok := v.(string); ok {
					roles = append(roles, s)
				}
			}
		}
		return m.A11ySnapshotAs(ctx, owner, sessionID, A11yOptions{
			Offset: num("offset"), Limit: num("limit"), Roles: roles,
			Query: str("query"), InteractiveOnly: boolean("interactive_only"),
			RootSnapshotID: str("root_snapshot_id"), RootRef: num("root_ref"),
			MaxDepth: num("max_depth"),
		})
	case "browser_click":
		return m.ClickAs(ctx, owner, sessionID, str("snapshot_id"), num("ref"), approved)
	case "browser_type":
		return m.TypeAs(ctx, owner, sessionID, str("snapshot_id"), num("ref"), str("text"), boolean("clear"), approved)
	case "browser_press":
		return m.PressAs(ctx, owner, sessionID, str("key"), approved)
	case "browser_scroll":
		px, py := -1.0, -1.0
		if _, ok := args["x"]; ok {
			px = float64(num("x"))
		}
		if _, ok := args["y"]; ok {
			py = float64(num("y"))
		}
		return m.ScrollAtAs(ctx, owner, sessionID, num("dx"), num("dy"), px, py)
	case "browser_wait":
		return m.WaitConditionAs(ctx, owner, sessionID, WaitCondition{
			Kind: str("condition"), Text: str("text"),
			Selector: str("selector"), SelectorVisible: boolean("selector_visible"),
			URLContains: str("url_contains"),
			Timeout:     time.Duration(num("timeout_ms")) * time.Millisecond,
		})
	case "browser_screenshot", "browser_screenshot_grid":
		grid := name == "browser_screenshot_grid"
		return m.withSession(ctx, owner, sessionID, name,
			func(ctx context.Context, cdp *cdpClient, sess *browserSession) (*Snapshot, error) {
				// Screenshot and DOM snapshot are decoupled:
				// capture first (it judges final_url/net_error
				// itself and viewport-captures the chrome-error
				// page), then snapshot as a best-effort extra.
				// Previously snapshot ran first, its URL
				// enforcement blanked the error page, and the
				// capture never happened.
				var res *ScreenshotResult
				var err error
				if grid {
					res, err = m.captureGrid(ctx, cdp, sess)
				} else {
					res, err = m.captureScreenshot(ctx, cdp, sess, false)
				}
				if err != nil {
					// Policy refusals (private/scheme/credentials
					// target) surface as errors: falling back to
					// a snapshot of the blanked page would hide
					// the block behind an empty ok result.
					switch errCode(err) {
					case errcode.BrowserBlockedPrivate, errcode.BrowserBlockedScheme,
						errcode.BrowserBlockedCredentials, errcode.BrowserBadURL:
						return nil, err
					}
					// Other capture failures are explicit; the
					// snapshot still returns so a text model can
					// proceed, with the failure reason attached.
					snap, serr := m.snapshotSession(ctx, cdp, sess, 0, 0)
					if serr != nil {
						return nil, err
					}
					meta := ScreenshotMeta{Format: "png", MIME: "image/png",
						Captured: time.Now(), Grid: grid, SessionID: sess.id,
						CaptureStatus: CaptureFailed, FinalURL: finalURLFor(snap.URL),
						Truncated: true, TruncateReason: "screenshot failed: " + err.Error()}
					snap.Screenshot = &meta
					if grid {
						snap.Grid = &meta
					}
					snap.CaptureStatus = CaptureFailed
					snap.FinalURL = meta.FinalURL
					return snap, nil
				}
				var snap *Snapshot
				if res.Meta.CaptureStatus == CaptureErrorPage {
					// No DOM snapshot of the error page: it
					// would only fail navigation_failed. The
					// frame + structured state is the result;
					// no snapshot_id/refs are issued.
					snap = &Snapshot{
						URL: res.Meta.URL, Title: res.Meta.Title,
						Elements: []Element{}, Captured: time.Now(),
						Untrusted: true, ContentSource: ContentSourceWebPage,
						Warning: untrustedWarning + " page failed to load (chrome-error); screenshot shows the browser error page, no DOM elements/refs — report net_error/final_url, fix network/proxy/DNS or retry navigate",
					}
				} else if s, serr := m.snapshotSession(ctx, cdp, sess, 0, 0); serr != nil {
					// Snapshot failure never blocks a captured
					// screenshot; the reason rides along.
					snap = &Snapshot{
						URL: res.Meta.URL, Title: res.Meta.Title,
						Elements: []Element{}, Captured: time.Now(),
						Untrusted: true, ContentSource: ContentSourceWebPage,
						Warning:       untrustedWarning + " DOM snapshot failed; screenshot only, no elements/refs — re-snapshot before click/type",
						SnapshotError: redactSensitive(serr.Error()),
					}
					m.appendLog(ActionLogEntry{Action: name + "_snapshot_failed", SessionID: sess.id,
						OK: false, Code: errCode(serr), URL: res.Meta.URL,
						Detail: "screenshot captured; DOM snapshot failed: " + redactSensitive(serr.Error())})
				} else {
					snap = s
				}
				attachModelImage(snap, res)
				snap.CaptureStatus = res.Meta.CaptureStatus
				snap.FinalURL = res.Meta.FinalURL
				snap.NetError = res.Meta.NetError
				m.appendLog(ActionLogEntry{Action: name, SessionID: sess.id, OK: true,
					URL: res.Meta.URL,
					Detail: fmt.Sprintf("%d bytes png %dx%d grid=%v truncated=%v capture_status=%s net_error=%s",
						res.Meta.Bytes, res.Meta.Width, res.Meta.Height, grid, snap.Screenshot.Truncated,
						res.Meta.CaptureStatus, res.Meta.NetError)})
				return snap, nil
			})
	case "browser_source":
		return m.withSession(ctx, owner, sessionID, name,
			func(ctx context.Context, cdp *cdpClient, sess *browserSession) (*Snapshot, error) {
				res, err := m.sourceSession(ctx, cdp, sess, str("selector"), str("text"), num("limit"))
				if err != nil {
					return nil, err
				}
				snap, err := m.snapshotSession(ctx, cdp, sess, 0, 0)
				if err != nil {
					return nil, err
				}
				snap.Source = res
				return snap, nil
			})
	case "browser_mouse":
		fnum := func(k string) float64 {
			switch v := args[k].(type) {
			case float64:
				return v
			case int:
				return float64(v)
			case json.Number:
				f, _ := v.Float64()
				return f
			}
			return 0
		}
		action := str("action") // required; validated above
		return m.MouseAs(ctx, owner, sessionID, action, fnum("x"), fnum("y"), fnum("to_x"), fnum("to_y"), approved)
	case "browser_upload":
		return m.UploadAs(ctx, owner, sessionID, str("snapshot_id"), num("ref"), str("path"), approved)
	case "browser_downloads":
		return &Snapshot{
			Elements: []Element{}, Captured: time.Now(), Untrusted: true,
			ContentSource: ContentSourceWebPage,
			Warning:       "download filenames/URLs are untrusted external data; files are in the controlled download directory and were not opened",
			Downloads:     m.Downloads(),
		}, nil
	case "browser_handoff_request":
		info, err := m.RequestHandoff(owner, sessionID)
		if err != nil {
			return nil, err
		}
		return &Snapshot{
			Elements: []Element{}, Captured: time.Now(), Untrusted: true,
			Warning:      "handoff requested: stop page operations and wait for the user to confirm/reject in the Lever browser page",
			SessionID:    info.ID,
			SessionKind:  string(info.Kind),
			SessionState: string(info.State),
			Control:      info.Control,
			Session:      &info,
		}, nil
	default:
		return nil, &Error{Code: errcode.BrowserUnknownTool, Message: fmt.Sprintf("unknown browser tool %q (only the 18 listed tools exist)", name)}
	}
}

// Envelope converts a snapshot into a node envelope.
func (s *Snapshot) Envelope() *kernel.Envelope {
	els := make([]any, 0, len(s.Elements))
	for _, el := range s.Elements {
		els = append(els, map[string]any{
			"ref": el.Ref, "tag": el.Tag, "role": el.Role, "type": el.Type,
			"text": el.Text, "label": el.Label, "placeholder": el.Placeholder,
			"href": el.Href, "disabled": el.Disabled, "has_value": el.HasValue,
			"is_password": el.IsPassword,
		})
	}
	data := map[string]any{
		"snapshot_id": s.ID, "url": sanitizeHref(s.URL), "title": s.Title,
		"elements": els, "total_elements": s.Total, "offset": s.Offset,
		"truncated": s.Truncated, "untrusted": true, "warning": s.Warning,
		"observation": s.Observation,
		"session_id":  s.SessionID, "session_kind": s.SessionKind,
		"session_state":  s.SessionState,
		"content_source": ContentSourceWebPage,
		"control":        s.Control,
	}
	if s.Downloads != nil {
		data["downloads"] = s.Downloads
	}
	if s.A11y != nil {
		data["a11y"] = s.A11y
	}
	if s.Source != nil {
		data["source"] = s.Source
	}
	if s.Mouse != nil {
		data["mouse"] = s.Mouse
	}
	if s.Grid != nil {
		data["grid"] = s.Grid
	}
	if s.Screenshot != nil {
		data["screenshot"] = s.Screenshot
	}
	if s.CaptureStatus != "" {
		data["capture_status"] = s.CaptureStatus
		data["final_url"] = s.FinalURL
		data["net_error"] = s.NetError
	}
	if s.SnapshotError != "" {
		data["snapshot_error"] = s.SnapshotError
	}
	if s.Session != nil {
		data["session"] = s.Session
	}
	if s.Sessions != nil {
		data["sessions"] = s.Sessions
	}
	if s.ImageBase64 != "" {
		data["image_base64"] = s.ImageBase64
		data["image_mime"] = s.ImageMIME
	}
	return &kernel.Envelope{
		Status:    "ok",
		Summary:   truncateStr(fmt.Sprintf("browser at %s (%d elements, untrusted)", sanitizeHref(s.URL), s.Total), 200),
		Artifacts: []string{},
		Data:      data,
		NextHint:  "reply with snapshot_id + ref for click/type; re-snapshot after navigation",
	}
}

// ErrorEnvelope converts a browser error into an envelope;
// needs_approval pauses the workflow for a human.
func ErrorEnvelope(err error) *kernel.Envelope {
	code, msg := "browser_failed", err.Error()
	status := "failed"
	retryable, needsApproval, needsKernel := false, false, false
	cause, lastURL := "", ""
	var be *Error
	if errors.As(err, &be) {
		code, msg = be.Code, be.Message
		cause, lastURL = be.Cause, be.LastURL
		retryable, needsApproval, needsKernel = be.Retryable, be.NeedsApproval, be.NeedsKernel
		if be.NeedsApproval {
			status = "needs_approval"
		}
	}
	// Page/CDP-derived text is untrusted and may carry query
	// tokens or credentials: summary and error message leave
	// redacted; the structured flags stay exact for the model.
	msg = redactSensitive(msg)
	return &kernel.Envelope{
		Status:    status,
		Summary:   truncateStr(msg, 200),
		Artifacts: []string{},
		Data: map[string]any{"untrusted": true,
			"retryable": retryable, "needs_approval": needsApproval, "needs_kernel": needsKernel,
			"cause": cause, "last_url": lastURL},
		Error: &kernel.ErrInfo{Code: code, Message: msg,
			Retryable: retryable, NeedsApproval: needsApproval},
		NextHint: "if needs_approval: show an approval card; if needs_kernel: stop and ask the user to install Chromium from the mini-browser page, do not retry; if stale snapshot: re-snapshot; if browser_disabled: module is off in settings",
	}
}
