package browser

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"lever/internal/infrastructure/errcode"
	"lever/internal/tools/fetch"
)

// Browser safety policy (P2-07), enforced in Go before any CDP
// command is sent — the model only ever proposes a URL or a numbered
// element, and this layer decides:
//
//   - file://, data:, javascript:, chrome:, view-source: etc. are
//     always refused; only http/https (and internal about:blank).
//   - localhost / private / link-local targets are refused unless
//     the exact host[:port] is on the user-configured allowlist.
//     Hostnames are resolved and refused if any answer is private
//     (best-effort against rebinding; Chromium resolves again, so
//     this is defence-in-depth, not a proof — see README notes).
//   - Cookies are never read out of the browser: there is no code
//     path that calls Network.getCookies or reads document.cookie,
//     and snapshot values exclude password/secret field contents.
//   - Downloads land in an isolated directory with a size cap;
//     oversize files are quarantined, never opened/executed.
//   - High-risk actions (pay/delete/send/transfer/password entry…)
//     return needs_approval and do not execute until approved.

// Error is the structured browser error.
type Error struct {
	Code          string `json:"code"`
	Message       string `json:"message"`
	Retryable     bool   `json:"retryable,omitempty"`
	NeedsApproval bool   `json:"needs_approval,omitempty"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Policy configures navigation/action safety.
type Policy struct {
	// AllowPrivateHosts: exact "host" or "host:port" entries allowed
	// to be localhost/private (e.g. the user's LAN router UI).
	// Wired to config browser.allow_private_hosts and to the
	// settings-page toggle (persisted, hot-applied).
	AllowPrivateHosts []string
	// AllowFakeIP permits DNS answers in the Clash/Surge fake-IP
	// benchmark range 198.18.0.0/15. Those addresses are not LAN
	// hosts: the local proxy core intercepts them and dials the
	// real destination, so blocking them breaks every public site
	// behind fake-IP DNS (e.g. 2766666.xyz -> 198.18.0.114) while
	// buying no SSRF protection. nil = allowed (the default);
	// set false to restore strict blocking. Real private ranges
	// (RFC1918, loopback, link-local, CGNAT) stay blocked either
	// way, including when mixed into the same DNS answer.
	AllowFakeIP *bool
	// DisableDNSCheck skips resolve-and-check (tests / offline).
	// Literal private IPs and localhost names stay blocked.
	DisableDNSCheck bool
	// Resolver injectable for tests.
	Resolver func(ctx context.Context, host string) ([]net.IP, error)
}

// FakeIPAllowed reports the effective fake-IP policy (default on).
func (p Policy) FakeIPAllowed() bool {
	return p.AllowFakeIP == nil || *p.AllowFakeIP
}

// IsFakeIP reports whether ip is in 198.18.0.0/15, the range
// Clash/Surge fake-IP DNS hands out for public hostnames.
func IsFakeIP(ip net.IP) bool {
	v4 := ip.To4()
	return v4 != nil && v4[0] == 198 && v4[1]&0xFE == 18
}

// ParseAllowPrivateHosts parses the comma/semicolon/space separated
// allowlist form used by config.toml and the settings page into
// normalised exact host[:port] entries. Entries with a scheme, path
// or credentials are rejected so a pasted URL fails loudly instead
// of silently never matching.
func ParseAllowPrivateHosts(raw string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n'
	}) {
		h := strings.ToLower(strings.TrimSpace(part))
		if h == "" {
			continue
		}
		if strings.Contains(h, "://") || strings.ContainsAny(h, "/@?#") {
			return nil, &Error{Code: errcode.BrowserBadAllowlist,
				Message: fmt.Sprintf("allow_private_hosts entry %q must be a bare host or host:port (no scheme/path), e.g. 192.168.1.1 or router.local:8080", part)}
		}
		host := h
		if strings.HasPrefix(h, "[") { // [::1] or [::1]:8080
			end := strings.Index(h, "]")
			if end < 0 {
				return nil, &Error{Code: errcode.BrowserBadAllowlist, Message: fmt.Sprintf("allow_private_hosts entry %q is malformed", part)}
			}
			host = h[1:end]
			if rest := h[end+1:]; rest != "" {
				if !strings.HasPrefix(rest, ":") || !validPort(rest[1:]) {
					return nil, &Error{Code: errcode.BrowserBadAllowlist, Message: fmt.Sprintf("allow_private_hosts entry %q has a bad port", part)}
				}
			}
		} else if i := strings.LastIndex(h, ":"); i >= 0 {
			if !validPort(h[i+1:]) {
				return nil, &Error{Code: errcode.BrowserBadAllowlist, Message: fmt.Sprintf("allow_private_hosts entry %q has a bad port (want host or host:port)", part)}
			}
			host = h[:i]
		}
		if host == "" || strings.Contains(host, "..") {
			return nil, &Error{Code: errcode.BrowserBadAllowlist, Message: fmt.Sprintf("allow_private_hosts entry %q is not a host", part)}
		}
		if !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	return out, nil
}

func validPort(s string) bool {
	n, err := strconv.Atoi(s)
	return err == nil && n >= 1 && n <= 65535
}

func (p Policy) allowed(host, hostPort string) bool {
	for _, h := range p.AllowPrivateHosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == strings.ToLower(host) || h == strings.ToLower(hostPort) {
			return true
		}
	}
	return false
}

var schemeLikeRE = regexp.MustCompile(`^([a-zA-Z][a-zA-Z0-9+.-]*):`)

// NormalizeNavigationURL turns what a human (or a small model)
// actually types into a full http/https URL:
//
//	""                  -> browser_bad_url with an actionable hint
//	"example.com/x"     -> "https://example.com/x"
//	"//example.com"     -> "https://example.com"
//	"localhost:8787"    -> "http://localhost:8787"  (local = http)
//	"192.168.1.1:8080"  -> "http://192.168.1.1:8080" (still policy-checked)
//	"file:///etc/passwd"-> browser_blocked_scheme (never "fixed up")
//
// It only normalises shape; ValidateNavigationURL still applies the
// private-host policy to the result.
func NormalizeNavigationURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	raw = strings.Trim(raw, "\"'<>`")
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", &Error{Code: errcode.BrowserBadURL,
			Message: "URL 为空：请输入域名或完整地址，例如 example.com 或 https://example.com（无协议会自动补 https://）"}
	}
	if raw == "about:blank" {
		return raw, nil
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return "", &Error{Code: errcode.BrowserBadURL,
			Message: fmt.Sprintf("URL %q 含空格，不是有效地址：请输入域名或完整地址，例如 example.com 或 https://example.com", raw)}
	}
	if strings.HasPrefix(raw, "//") {
		raw = "https:" + raw
	} else if m := schemeLikeRE.FindStringSubmatch(raw); m != nil {
		scheme := strings.ToLower(m[1])
		rest := raw[len(m[0]):]
		switch {
		case scheme == "http" || scheme == "https":
			// already a full URL
		case strings.Contains(scheme, ".") || validPort(portPart(rest)):
			// "example.com:8080/x" or "localhost:8787": the part
			// before ':' is a host, not a scheme.
			raw = defaultSchemeFor(scheme) + "://" + raw
		default:
			return "", &Error{Code: errcode.BrowserBlockedScheme,
				Message: fmt.Sprintf("scheme %q is forbidden in the agent browser (http/https only, no file://); 输入域名即可，例如 example.com", scheme)}
		}
	} else {
		raw = defaultSchemeFor(hostPart(raw)) + "://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return "", &Error{Code: errcode.BrowserBadURL,
			Message: fmt.Sprintf("无法解析 URL %q：请输入域名或完整地址，例如 example.com 或 https://example.com", raw)}
	}
	host := strings.ToLower(u.Hostname())
	if net.ParseIP(host) == nil && host != "localhost" && !strings.Contains(host, ".") {
		return "", &Error{Code: errcode.BrowserBadURL,
			Message: fmt.Sprintf("URL %q 缺少完整域名：请输入例如 example.com 或 https://example.com（本机服务可用 localhost:端口）", raw)}
	}
	if u.Port() != "" && !validPort(u.Port()) {
		return "", &Error{Code: errcode.BrowserBadURL,
			Message: fmt.Sprintf("URL %q 端口无效：端口需在 1-65535 之间", raw)}
	}
	return u.String(), nil
}

// portPart returns the leading digits of s (the port in host:port/…).
func portPart(s string) string {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return s[:i]
}

// hostPart extracts the host from a scheme-less "host[:port][/path]".
func hostPart(raw string) string {
	h := raw
	if i := strings.IndexAny(h, "/?#"); i >= 0 {
		h = h[:i]
	}
	if strings.HasPrefix(h, "[") {
		if end := strings.Index(h, "]"); end >= 0 {
			return strings.ToLower(h[1:end])
		}
	}
	if i := strings.LastIndex(h, ":"); i >= 0 {
		h = h[:i]
	}
	return strings.ToLower(h)
}

// defaultSchemeFor: public hosts get https; loopback/private/local
// names get http (they almost never serve TLS, and the private-host
// policy still decides whether navigation is allowed at all).
func defaultSchemeFor(host string) string {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return "http"
	}
	if ip := net.ParseIP(host); ip != nil && !fetch.IsPublicIP(ip) && !IsFakeIP(ip) {
		return "http"
	}
	return "https"
}

const privateHint = "如确需访问本机/局域网地址，请在「设置 → 极简浏览器」的 allow_private_hosts 中加入该 host（精确匹配）；Clash fake-IP（198.18.0.0/15）默认已放行，可在同一处关闭"

// ValidateNavigationURL checks a model-proposed URL.
func (p Policy) ValidateNavigationURL(ctx context.Context, raw string) (*url.URL, error) {
	normalised, err := NormalizeNavigationURL(raw)
	if err != nil {
		return nil, err
	}
	if normalised == "about:blank" {
		return &url.URL{Scheme: "about", Opaque: "blank"}, nil
	}
	u, err := url.Parse(normalised)
	if err != nil || u.Host == "" {
		return nil, &Error{Code: errcode.BrowserBadURL, Message: "unparseable URL: 请输入域名或完整地址，例如 example.com 或 https://example.com"}
	}
	if u.User != nil {
		return nil, &Error{Code: errcode.BrowserBlockedCredentials, Message: "URLs with embedded credentials are forbidden"}
	}
	host := strings.ToLower(u.Hostname())
	if p.allowed(host, u.Host) {
		return u, nil
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return nil, &Error{Code: errcode.BrowserBlockedPrivate, Message: fmt.Sprintf("host %q is local/private and not on the allowlist; %s", host, privateHint)}
	}
	if ip := net.ParseIP(host); ip != nil {
		if IsFakeIP(ip) && p.FakeIPAllowed() {
			return u, nil
		}
		if !fetch.IsPublicIP(ip) {
			return nil, &Error{Code: errcode.BrowserBlockedPrivate, Message: fmt.Sprintf("IP %s is not public and not on the allowlist; %s", host, privateHint)}
		}
		return u, nil
	}
	if !p.DisableDNSCheck {
		resolve := p.Resolver
		if resolve == nil {
			resolve = func(ctx context.Context, host string) ([]net.IP, error) {
				addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
				if err != nil {
					return nil, err
				}
				ips := make([]net.IP, len(addrs))
				for i, a := range addrs {
					ips[i] = a.IP
				}
				return ips, nil
			}
		}
		ips, err := resolve(ctx, host)
		if err != nil {
			return nil, &Error{Code: errcode.BrowserDNSFailed, Message: fmt.Sprintf("cannot resolve %s（检查域名拼写或网络/DNS）", host), Retryable: true}
		}
		for _, ip := range ips {
			if IsFakeIP(ip) && p.FakeIPAllowed() {
				continue // Clash/Surge fake-IP: proxy core dials the real host
			}
			if !fetch.IsPublicIP(ip) {
				return nil, &Error{Code: errcode.BrowserBlockedPrivate, Message: fmt.Sprintf("host %s resolves to non-public address %s; %s", host, ip, privateHint)}
			}
		}
	}
	return u, nil
}

// ValidateCurrentURL re-checks the URL the browser is actually on
// after an action/redirect (R04-02). Initial navigation validation
// is not enough: a public page can redirect, meta-refresh, or
// induce a click into a private target, and the snapshot would
// then hand private page content to the model. Only about:blank
// and policy-passing http/https URLs are acceptable current pages.
func (p Policy) ValidateCurrentURL(ctx context.Context, raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "about:blank" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return &Error{Code: errcode.BrowserBadURL,
			Message: fmt.Sprintf("current page URL %q is not parseable; refusing to read it", raw)}
	}
	if u.Scheme == "chrome-error" {
		// Chrome's own error page: the navigation itself failed
		// (network/proxy/DNS), it is not a policy block. Say so,
		// or users chase a scheme rule that never fired.
		return &Error{Code: errcode.BrowserNavigationFailed, Retryable: true,
			Message: "page failed to load (browser landed on chrome-error): " +
				"check network, proxy and DNS for the target host"}
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return &Error{Code: errcode.BrowserBlockedScheme,
			Message: fmt.Sprintf("current page scheme %q is forbidden in the agent browser (http/https only)", u.Scheme)}
	}
	_, err = p.ValidateNavigationURL(ctx, raw)
	return err
}

// sanitizeHref strips query/fragment (tokens live there) from links
// shown to the model; navigation still uses the element itself.
func sanitizeHref(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return ""
	}
	u.RawQuery = ""
	u.Fragment = ""
	u.User = nil
	return u.String()
}

var highRiskClickWords = []string{
	"delete", "remove account", "pay now", "pay", "purchase", "buy now",
	"checkout", "place order", "submit order", "send", "transfer",
	"withdraw", "confirm payment", "unsubscribe", "deactivate",
	"删除", "支付", "付款", "购买", "下单", "提交订单", "确认订单",
	"发送", "转账", "提现", "注销", "解绑", "确认支付", "立即支付",
}

// classifyClick decides whether clicking this element needs human
// approval first. Conservative: false positives cost one approval
// card; false negatives cost money/data.
func classifyClick(el Element) (needsApproval bool, reason string) {
	hay := strings.ToLower(el.Text + " " + el.Label + " " + el.Href)
	for _, w := range highRiskClickWords {
		if strings.Contains(hay, w) {
			return true, fmt.Sprintf("click target looks high-risk (%q)", w)
		}
	}
	if el.Type == "submit" {
		// Plain form submits (search/login) are normal browsing;
		// submits whose label is empty are unknowable -> approve.
		if strings.TrimSpace(el.Text+el.Label) == "" {
			return true, "unlabelled submit button"
		}
	}
	return false, ""
}

// classifyType decides whether typing into this field needs approval
// (passwords, one-time codes, payment data). The typed value itself
// is never logged either way.
func classifyType(el Element) (needsApproval bool, reason string) {
	if el.IsPassword || el.Type == "password" {
		return true, "typing into a password field"
	}
	hay := strings.ToLower(el.Label + " " + el.Placeholder + " " + el.Autocomplete)
	for _, w := range []string{
		"password", "one-time", "otp", "verification code", "cvv", "cvc",
		"card number", "credit card", "cc-number", "cc-csc",
		"密码", "验证码", "银行卡", "信用卡", "支付密码",
	} {
		if strings.Contains(hay, w) {
			return true, fmt.Sprintf("typing into a sensitive field (%q)", w)
		}
	}
	return false, ""
}

// checkDownloads enforces the download size cap: files in dir larger
// than maxBytes (or still-growing .crdownload past the cap) are moved
// to dir/quarantine and reported. Downloads are never opened.
func checkDownloads(dir string, maxBytes int64) []string {
	if dir == "" || maxBytes <= 0 {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var quarantined []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil || info.Size() <= maxBytes {
			continue
		}
		qdir := filepath.Join(dir, "quarantine")
		if err := os.MkdirAll(qdir, 0o700); err != nil {
			continue
		}
		dst := filepath.Join(qdir, e.Name()+".oversize")
		if err := os.Rename(filepath.Join(dir, e.Name()), dst); err == nil {
			quarantined = append(quarantined, e.Name())
		}
	}
	return quarantined
}
