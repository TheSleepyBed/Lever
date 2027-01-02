package browser

// Phase 5: pre-request network policy (private-network guard).
//
// Navigation validation alone was post-hoc for everything the
// page itself does: redirects, subresources, fetch/XHR and form
// posts to private targets were only caught after the request
// had been sent, by re-checking the landed URL. Now every
// session target arms CDP Fetch interception and each
// http/https/ws/wss request — main frame, every redirect hop,
// subresource, fetch/XHR — is paused BEFORE it is sent and
// validated against the same policy as navigation (allowlist,
// literal-IP, localhost names, DNS answers with fake-IP
// allowance and hosts-pinned-loopback refusal). Blocked
// requests are failed with Fetch.failRequest; the private
// target never receives a byte.
//
// Known residual (documented, not hidden): CDP Fetch does not
// pause WebSocket handshakes in current Chromium, and service
// worker fetches may bypass the page session. WebSocket
// creation is therefore also monitored via
// Network.webSocketCreated and a private target kills the
// session immediately (fail-closed after connect attempt, the
// strongest available hook); the landed-URL re-check remains as
// defence in depth. DNS is re-resolved by Chromium after our
// check, so rebinding TOCTOU is narrowed (per-request, cached
// briefly) but not mathematically eliminated.

import (
	"context"
	"encoding/json"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"lever/internal/infrastructure/errcode"
)

type netGuard struct {
	mu    sync.Mutex
	cache map[string]netGuardEntry
	sem   chan struct{} // bounds concurrent validations
}

type netGuardEntry struct {
	allow  bool
	reason string
	at     time.Time
}

const netGuardCacheTTL = 30 * time.Second

func newNetGuard() *netGuard {
	return &netGuard{cache: map[string]netGuardEntry{}, sem: make(chan struct{}, 64)}
}

// enableRequestGuard arms Fetch interception on one session
// target. It replaces the proxy-auth-only arming: one Fetch
// enable serves both (handleAuthRequests only when proxy
// credentials exist, so site basic-auth prompts stay native).
func (m *Manager) enableRequestGuard(ctx context.Context, cdp *cdpClient, cdpSessionID string) error {
	params := map[string]any{
		"patterns": []map[string]any{
			{"urlPattern": "http://*"},
			{"urlPattern": "https://*"},
			{"urlPattern": "ws://*"},
			{"urlPattern": "wss://*"},
		},
	}
	if m.proxyAuth.Load() != nil {
		params["handleAuthRequests"] = true
	}
	if _, err := cdp.call(ctx, cdpSessionID, "Fetch.enable", params); err != nil {
		return &Error{Code: errcode.BrowserCDPError, Retryable: true,
			Message: "Enabling request interception (private-network pre-block) failed; refusing to open pages without it: " + redactDetail(err.Error(), 200)}
	}
	return nil
}

// validateRequestURL applies navigation policy to one paused
// request URL. ws/wss are judged as their http/https twins.
func (m *Manager) validateRequestURL(ctx context.Context, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return &Error{Code: errcode.BrowserBadURL, Message: "unparseable request URL blocked"}
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	case "ws":
		u.Scheme = "http"
	case "wss":
		u.Scheme = "https"
	default:
		return &Error{Code: errcode.BrowserBlockedScheme,
			Message: "request scheme " + u.Scheme + " blocked"}
	}
	if u.User != nil {
		return &Error{Code: errcode.BrowserBlockedCredentials,
			Message: "request URL with embedded credentials blocked"}
	}
	host := strings.ToLower(u.Hostname())
	policy := m.Policy()
	// Cache key includes the policy-relevant inputs so a
	// settings change cannot be masked by a stale verdict for
	// long; TTL is short regardless.
	key := u.Scheme + "://" + strings.ToLower(u.Host) + "|" +
		strings.Join(policy.AllowPrivateHosts, ",") + "|" +
		map[bool]string{true: "fakeip", false: "nofakeip"}[policy.FakeIPAllowed()]
	m.netGuard.mu.Lock()
	if e, ok := m.netGuard.cache[key]; ok && time.Since(e.at) < netGuardCacheTTL {
		m.netGuard.mu.Unlock()
		if e.allow {
			return nil
		}
		return &Error{Code: errcode.BrowserBlockedPrivate, Message: e.reason}
	}
	m.netGuard.mu.Unlock()

	_, verr := policy.ValidateNavigationURL(ctx, u.String())
	allow := verr == nil
	reason := ""
	if verr != nil {
		reason = verr.Error()
		// DNS failure for a subresource is not proof of a
		// private target; but fail-closed is the Phase 5 rule
		// for main-frame and the consistent choice here: a
		// name we cannot verify does not get fetched. The
		// browser would fail it anyway.
		_ = host
	}
	m.netGuard.mu.Lock()
	if len(m.netGuard.cache) > 512 {
		m.netGuard.cache = map[string]netGuardEntry{}
	}
	m.netGuard.cache[key] = netGuardEntry{allow: allow, reason: reason, at: time.Now()}
	m.netGuard.mu.Unlock()
	return verr
}

// handleFetchPaused validates one paused request off the CDP
// readLoop and continues or fails it. Validation is bounded;
// overflow fails closed rather than queueing unboundedly.
func (m *Manager) handleFetchPaused(cdpSessionID string, params json.RawMessage) {
	var p struct {
		RequestID string `json:"requestId"`
		Request   struct {
			URL    string `json:"url"`
			Method string `json:"method"`
		} `json:"request"`
		ResourceType string `json:"resourceType"`
	}
	if json.Unmarshal(params, &p) != nil || p.RequestID == "" {
		return
	}
	cdp := m.cdp()
	if cdp == nil || cdp.isClosed() {
		return
	}
	answer := func(method string, params map[string]any) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = cdp.call(ctx, cdpSessionID, method, params)
	}
	select {
	case m.netGuard.sem <- struct{}{}:
	default:
		// Saturated: fail closed, never wave through.
		m.appendLog(ActionLogEntry{Action: "request_blocked", OK: false,
			Code: errcode.BrowserBlockedPrivate, URL: p.Request.URL,
			Detail: "request guard saturated; blocked fail-closed " + p.ResourceType})
		go answer("Fetch.failRequest", map[string]any{
			"requestId": p.RequestID, "errorReason": "BlockedByClient"})
		return
	}
	go func() {
		defer func() { <-m.netGuard.sem }()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := m.validateRequestURL(ctx, p.Request.URL); err != nil {
			m.appendLog(ActionLogEntry{Action: "request_blocked", OK: false,
				Code: errCode(err), URL: p.Request.URL,
				Detail: redactDetail(p.ResourceType+" "+p.Request.Method+" blocked before send: "+err.Error(), 240)})
			answer("Fetch.failRequest", map[string]any{
				"requestId": p.RequestID, "errorReason": "BlockedByClient"})
			return
		}
		answer("Fetch.continueRequest", map[string]any{"requestId": p.RequestID})
	}()
}

// handleWebSocketCreated is the residual-risk hook: Fetch does
// not pause WS handshakes, so a private WS target is caught at
// creation and the owning session is killed (target closed)
// rather than letting the socket live. Public/fake-IP/allowlist
// verdicts are identical to HTTP.
func (m *Manager) handleWebSocketCreated(cdpSessionID string, params json.RawMessage) {
	var p struct {
		URL string `json:"url"`
	}
	if json.Unmarshal(params, &p) != nil || p.URL == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := m.validateRequestURL(ctx, p.URL); err == nil {
			return
		} else {
			m.appendLog(ActionLogEntry{Action: "websocket_blocked", OK: false,
				Code: errCode(err), URL: p.URL,
				Detail: "websocket to forbidden target; session killed fail-closed"})
		}
		sess := m.sessionByCDP(cdpSessionID)
		if sess == nil {
			return
		}
		sess.dead.Store(true)
		sess.transition(StateFailed)
		if cdp := m.cdp(); cdp != nil && !cdp.isClosed() {
			_, targetID, _ := sess.cdpIDs()
			if targetID != "" {
				kctx, kcancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer kcancel()
				_, _ = cdp.call(kctx, "", "Target.closeTarget",
					map[string]any{"targetId": targetID})
			}
		}
	}()
}

// isPrivateLiteral is a small helper for tests/diagnostics.
func isPrivateLiteral(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast())
}
