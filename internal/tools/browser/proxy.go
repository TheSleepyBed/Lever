package browser

// Proxy handling. Chromium's --proxy-server accepts only
// scheme://host:port — embedding user:pass@ makes it reject the
// whole proxy (ERR_NO_SUPPORTED_PROXIES) and would also expose
// the password in the process list. So the configured proxy_url
// is parsed here: the launch flag carries scheme://host:port
// only, and credentials are answered over CDP Fetch auth
// challenges (Fetch.enable handleAuthRequests +
// Fetch.continueWithAuth), per session target. The
// credentials never reach argv, the action log, or error text.

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"lever/internal/infrastructure/errcode"
)

// proxyConfig is the parsed browser.proxy_url. server is the
// credential-free --proxy-server value; username/password are
// only ever sent to the proxy itself via CDP auth.
type proxyConfig struct {
	server   string // scheme://host:port
	scheme   string
	host     string // hostname (no port, no brackets)
	port     string
	username string
	password string
	hasCreds bool
}

// Chrome --proxy-server schemes. socks5h/socks4a etc. are curl
// spellings Chrome rejects; naming them beats ERR_NO_SUPPORTED_PROXIES
// at navigation time.
var proxySchemes = map[string]string{ // scheme -> default port
	"http":   "80",
	"https":  "443",
	"socks4": "1080",
	"socks5": "1080",
}

// parseProxyURL parses browser.proxy_url. Empty = no proxy
// (nil, nil). A bare host:port (optionally user:pass@host:port)
// is read as http. Anything Chrome cannot use is a clear
// structured error naming the problem — never the credentials.
func parseProxyURL(raw string) (*proxyConfig, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	candidate := raw
	if !strings.Contains(candidate, "://") {
		candidate = "http://" + candidate
	}
	u, err := url.Parse(candidate)
	if err != nil {
		return nil, &Error{Code: errcode.BadBrowserSettings,
			Message: "browser.proxy_url cannot be parsed (expected http://127.0.0.1:7890 or http://user:pass@host:port); check browser.proxy_url in config.toml"}
	}
	scheme := strings.ToLower(u.Scheme)
	defPort, ok := proxySchemes[scheme]
	if !ok {
		return nil, &Error{Code: errcode.BadBrowserSettings,
			Message: fmt.Sprintf("browser.proxy_url scheme %q is not supported by Chrome --proxy-server (http/https/socks4/socks5; rewrite socks5h as socks5); fix browser.proxy_url in config.toml", scheme)}
	}
	if u.Hostname() == "" {
		return nil, &Error{Code: errcode.BadBrowserSettings,
			Message: "browser.proxy_url is missing the host (expected http://127.0.0.1:7890 or http://user:pass@host:port)"}
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, &Error{Code: errcode.BadBrowserSettings,
			Message: "browser.proxy_url must not carry a path/query (only scheme://[user:pass@]host:port is accepted)"}
	}
	port := u.Port()
	if port == "" {
		port = defPort
	} else if n, perr := strconv.Atoi(port); perr != nil || n < 1 || n > 65535 {
		return nil, &Error{Code: errcode.BadBrowserSettings,
			Message: fmt.Sprintf("browser.proxy_url port %q is invalid (must be 1-65535)", port)}
	}
	p := &proxyConfig{
		scheme: scheme,
		host:   u.Hostname(),
		port:   port,
		server: scheme + "://" + net.JoinHostPort(u.Hostname(), port),
	}
	if u.User != nil {
		p.username = u.User.Username()
		p.password, _ = u.User.Password()
		p.hasCreds = p.username != "" || p.password != ""
	}
	return p, nil
}

// scrub replaces every spelling of the credentials in text
// (stderr tails, error strings) with ***. Defence in depth:
// argv no longer carries them, but a browser build echoing its
// command line must still not leak them into our errors/logs.
func (p *proxyConfig) scrub(text string) string {
	if p == nil || !p.hasCreds || text == "" {
		return text
	}
	for _, secret := range []string{
		p.username + ":" + p.password,
		url.QueryEscape(p.username) + ":" + url.QueryEscape(p.password),
		p.password,
	} {
		if secret != "" && secret != ":" {
			text = strings.ReplaceAll(text, secret, "***")
		}
	}
	return text
}

// handleFetchEvent answers Fetch.authRequired
// (Fetch.requestPaused is the netguard's, see netguard.go):
// credentials only for a Proxy challenge
// from the configured proxy origin; a website's own basic-auth
// challenge gets Default, i.e. the browser's normal prompt, so
// proxy credentials can never leak to a site). Runs on the CDP
// readLoop, so the answering call goes to a goroutine — calling
// CDP synchronously here would deadlock the read loop.
func (m *Manager) handleFetchEvent(cdpSessionID, method string, params json.RawMessage) {
	var p struct {
		RequestID     string `json:"requestId"`
		AuthChallenge struct {
			Source string `json:"source"` // Server | Proxy
			Origin string `json:"origin"`
		} `json:"authChallenge"`
	}
	if json.Unmarshal(params, &p) != nil || p.RequestID == "" {
		return
	}
	cdp := m.cdp()
	if cdp == nil || cdp.isClosed() {
		return
	}
	answer := func(method string, params map[string]any) {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := cdp.call(ctx, cdpSessionID, method, params); err != nil {
				m.appendLog(ActionLogEntry{Action: "proxy_auth", OK: false,
					Detail: method + " failed: " + err.Error()})
			}
		}()
	}
	switch method {
	case "Fetch.authRequired":
		m.appendLog(ActionLogEntry{Action: "proxy_auth", OK: true,
			Detail: "auth challenge source=" + p.AuthChallenge.Source + " origin=" + p.AuthChallenge.Origin})
		proxy := m.proxyAuth.Load()
		if proxy == nil || !proxy.hasCreds ||
			!strings.EqualFold(p.AuthChallenge.Source, "Proxy") ||
			!proxy.originMatches(p.AuthChallenge.Origin) {
			answer("Fetch.continueWithAuth", map[string]any{
				"requestId":             p.RequestID,
				"authChallengeResponse": map[string]any{"response": "Default"},
			})
			return
		}
		if !m.noteAuthAttempt(p.RequestID) {
			// Same request challenged again and again: the
			// credentials are being rejected. Cancel instead
			// of looping forever; the page error then says so.
			answer("Fetch.continueWithAuth", map[string]any{
				"requestId":             p.RequestID,
				"authChallengeResponse": map[string]any{"response": "CancelAuth"},
			})
			m.appendLog(ActionLogEntry{Action: "proxy_auth", OK: false,
				Detail: "proxy credentials rejected repeatedly; cancelled auth for " + proxy.server})
			return
		}
		answer("Fetch.continueWithAuth", map[string]any{
			"requestId": p.RequestID,
			"authChallengeResponse": map[string]any{
				"response": "ProvideCredentials",
				"username": proxy.username,
				"password": proxy.password,
			},
		})
	}
}

// originMatches reports whether an auth-challenge origin is the
// configured proxy. An empty origin is accepted (source=Proxy
// already established it is not a website); a named different
// host/port never receives the credentials.
func (p *proxyConfig) originMatches(origin string) bool {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" {
		return false
	}
	port := u.Port()
	if port == "" {
		port = proxySchemes[strings.ToLower(u.Scheme)]
	}
	return strings.EqualFold(u.Hostname(), p.host) && port == p.port
}

// noteAuthAttempt caps credential answers per requestId so a
// rejecting proxy cannot spin an auth loop. Returns false once
// the cap is hit.
func (m *Manager) noteAuthAttempt(requestID string) bool {
	m.authMu.Lock()
	defer m.authMu.Unlock()
	if m.authAttempts == nil {
		m.authAttempts = map[string]int{}
	}
	if len(m.authAttempts) > 512 { // stale ids from finished requests
		m.authAttempts = map[string]int{}
	}
	m.authAttempts[requestID]++
	return m.authAttempts[requestID] <= 3
}
