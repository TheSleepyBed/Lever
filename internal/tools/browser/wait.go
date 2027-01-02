package browser

// Browser 2.0 Phase 4: condition waits. Every wait polls a real
// page/network condition — never a fixed sleep that guesses the
// page is ready. Supported conditions (browser_wait):
//
//	text             visible text appears in document.body
//	selector         CSS selector matches (optionally visible)
//	url              location.href contains a substring
//	domcontentloaded document.readyState >= interactive
//	load             document.readyState == complete
//	networkidle      readyState complete AND zero in-flight
//	                 network requests for a 500ms quiet window
//	                 (tracked from CDP Network events, not
//	                 performance-entry heuristics)
//
// browser_navigate accepts wait_until=domcontentloaded|load|
// networkidle (default load, the previous behaviour).

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"lever/internal/infrastructure/errcode"
)

// WaitCondition is one condition wait.
type WaitCondition struct {
	// Kind: text|selector|url|domcontentloaded|load|networkidle.
	// Empty = text when Text set, else load.
	Kind string
	Text string
	// Selector for Kind=selector; SelectorVisible additionally
	// requires a non-empty visible box.
	Selector        string
	SelectorVisible bool
	// URLContains for Kind=url.
	URLContains string
	Timeout     time.Duration
}

func (c WaitCondition) describe() string {
	switch c.Kind {
	case "text":
		return fmt.Sprintf("text %q to appear", truncateStr(c.Text, 60))
	case "selector":
		return fmt.Sprintf("selector %q to match", truncateStr(c.Selector, 60))
	case "url":
		return fmt.Sprintf("URL to contain %q", truncateStr(c.URLContains, 60))
	case "domcontentloaded":
		return "DOMContentLoaded (readyState interactive)"
	case "networkidle":
		return "network idle (no in-flight requests for 500ms)"
	default:
		return "page load (readyState complete)"
	}
}

func normaliseWaitCondition(c WaitCondition) (WaitCondition, error) {
	c.Kind = strings.ToLower(strings.TrimSpace(c.Kind))
	switch c.Kind {
	case "":
		if c.Text != "" {
			c.Kind = "text"
		} else if c.Selector != "" {
			c.Kind = "selector"
		} else if c.URLContains != "" {
			c.Kind = "url"
		} else {
			c.Kind = "load"
		}
	case "domcontentloaded", "dom_content_loaded", "interactive":
		c.Kind = "domcontentloaded"
	case "networkidle", "network_idle", "network-idle":
		c.Kind = "networkidle"
	case "text", "selector", "url", "load":
	default:
		return c, invalidParams("browser_wait", "condition",
			fmt.Sprintf("must be text|selector|url|domcontentloaded|load|networkidle, got %q", c.Kind))
	}
	switch c.Kind {
	case "text":
		if c.Text == "" {
			return c, invalidParams("browser_wait", "text", "is required when condition=text")
		}
	case "selector":
		if strings.TrimSpace(c.Selector) == "" {
			return c, invalidParams("browser_wait", "selector", "is required when condition=selector")
		}
	case "url":
		if c.URLContains == "" {
			return c, invalidParams("browser_wait", "url_contains", "is required when condition=url")
		}
	}
	if c.Timeout <= 0 || c.Timeout > 30*time.Second {
		c.Timeout = 10 * time.Second
	}
	return c, nil
}

// networkTracker counts in-flight requests per CDP session from
// Network events. Fed from handleCDPEvent (readLoop goroutine):
// must stay cheap and never block.
type networkTracker struct {
	mu       sync.Mutex
	inflight map[string]map[string]bool // cdpSessionID -> requestIDs
	lastBusy map[string]time.Time
}

func newNetworkTracker() *networkTracker {
	return &networkTracker{
		inflight: map[string]map[string]bool{},
		lastBusy: map[string]time.Time{},
	}
}

func (t *networkTracker) handle(cdpSessionID, method string, params json.RawMessage) {
	if cdpSessionID == "" || !strings.HasPrefix(method, "Network.") {
		return
	}
	var p struct {
		RequestID string `json:"requestId"`
	}
	_ = json.Unmarshal(params, &p)
	if p.RequestID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	switch method {
	case "Network.requestWillBeSent":
		if t.inflight[cdpSessionID] == nil {
			t.inflight[cdpSessionID] = map[string]bool{}
		}
		t.inflight[cdpSessionID][p.RequestID] = true
		t.lastBusy[cdpSessionID] = time.Now()
	case "Network.loadingFinished", "Network.loadingFailed":
		if set := t.inflight[cdpSessionID]; set != nil {
			delete(set, p.RequestID)
		}
		t.lastBusy[cdpSessionID] = time.Now()
	}
}

// idleFor reports how long the session has had zero in-flight
// requests (0 while busy). A session with no tracked activity
// counts as idle since `since`.
func (t *networkTracker) idle(cdpSessionID string, quiet time.Duration, since time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.inflight[cdpSessionID]) > 0 {
		return false
	}
	last := t.lastBusy[cdpSessionID]
	if last.Before(since) {
		last = since
	}
	return time.Since(last) >= quiet
}

func (t *networkTracker) forget(cdpSessionID string) {
	t.mu.Lock()
	delete(t.inflight, cdpSessionID)
	delete(t.lastBusy, cdpSessionID)
	t.mu.Unlock()
}

// waitForCondition polls cond until it holds or timeout. It
// returns (met, error): error only for cancellation/connection
// loss/policy blocks, not for a plain timeout. The poll
// interval is the condition-check cadence, not a readiness
// guess: the condition itself decides.
func (m *Manager) waitForCondition(ctx context.Context, cdp *cdpClient, sess *browserSession, cond WaitCondition) (bool, error) {
	cond, err := normaliseWaitCondition(cond)
	if err != nil {
		return false, err
	}
	cdpSessionID, _, _ := sess.cdpIDs()
	start := time.Now()
	deadline := start.Add(cond.Timeout)
	for {
		met, err := m.checkWaitCondition(ctx, cdp, sess, cdpSessionID, cond, start)
		if err != nil {
			return false, err
		}
		if met {
			return true, nil
		}
		if time.Now().After(deadline) {
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, &Error{Code: errcode.BrowserTimeout, Retryable: true,
				Message: "wait for " + cond.describe() + " was cancelled"}
		case <-time.After(120 * time.Millisecond):
		}
	}
}

func (m *Manager) checkWaitCondition(ctx context.Context, cdp *cdpClient, sess *browserSession, cdpSessionID string, cond WaitCondition, start time.Time) (bool, error) {
	// A redirect into a forbidden target during the wait is a
	// policy block, not a timeout.
	if err := m.enforceCurrentURL(ctx, cdp, sess, "wait"); err != nil {
		if isConnectionLost(err) {
			return false, err
		}
		return false, err
	}
	evalBool := func(js string) (bool, error) {
		var ok bool
		if err := cdp.evaluate(ctx, cdpSessionID, js, &ok); err != nil {
			// Page mid-navigation: evaluate can fail transiently;
			// only connection loss is fatal to the wait.
			if isConnectionLost(err) {
				return false, err
			}
			return false, nil
		}
		return ok, nil
	}
	switch cond.Kind {
	case "text":
		arg, _ := json.Marshal(cond.Text)
		return evalBool(fmt.Sprintf(
			`JSON.stringify(!!(document.body && document.body.innerText.includes(%s)))`, arg))
	case "selector":
		arg, _ := json.Marshal(cond.Selector)
		if cond.SelectorVisible {
			return evalBool(fmt.Sprintf(`JSON.stringify((() => {
				const el = document.querySelector(%s);
				if (!el) return false;
				const r = el.getBoundingClientRect();
				const s = getComputedStyle(el);
				return r.width > 0 && r.height > 0 && s.visibility !== 'hidden' && s.display !== 'none';
			})())`, arg))
		}
		return evalBool(fmt.Sprintf(
			`JSON.stringify(!!document.querySelector(%s))`, arg))
	case "url":
		arg, _ := json.Marshal(cond.URLContains)
		return evalBool(fmt.Sprintf(
			`JSON.stringify(location.href.includes(%s))`, arg))
	case "domcontentloaded":
		return evalBool(
			`JSON.stringify(document.readyState === 'interactive' || document.readyState === 'complete')`)
	case "load":
		return evalBool(`JSON.stringify(document.readyState === 'complete')`)
	case "networkidle":
		loaded, err := evalBool(`JSON.stringify(document.readyState === 'complete')`)
		if err != nil || !loaded {
			return false, err
		}
		return m.network.idle(cdpSessionID, 500*time.Millisecond, start), nil
	}
	return false, nil
}

// WaitConditionAs waits for a condition in owner's session and
// returns the fresh DOM snapshot afterwards.
func (m *Manager) WaitConditionAs(ctx context.Context, owner Owner, sessionID string, cond WaitCondition) (*Snapshot, error) {
	cond, err := normaliseWaitCondition(cond)
	if err != nil {
		return nil, err
	}
	return m.withSession(ctx, owner, sessionID, "browser_wait",
		func(ctx context.Context, cdp *cdpClient, sess *browserSession) (*Snapshot, error) {
			met, err := m.waitForCondition(ctx, cdp, sess, cond)
			if err != nil {
				return nil, err
			}
			m.appendLog(ActionLogEntry{Action: "wait", SessionID: sess.id, OK: met,
				Detail: fmt.Sprintf("waited for %s (met=%v)", cond.describe(), met)})
			if !met {
				snap, _ := m.snapshotSession(ctx, cdp, sess, 0, 0)
				return snap, &Error{Code: errcode.BrowserWaitTimeout, Retryable: true,
					Message: fmt.Sprintf("wait condition not met within %s: %s", cond.Timeout, cond.describe())}
			}
			return m.afterAction(ctx, cdp, sess, "wait")
		})
}
