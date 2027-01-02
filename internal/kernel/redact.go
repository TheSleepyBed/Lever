package kernel

// Secret redaction for result surfaces (Phase 4 result
// protocol, docs/architecture/AGENT_RESULT_PROTOCOL.md).
//
// Sub-agent summaries, bodies, error text and raw records are
// shown in the chat centre / task centre and persisted in
// result_json. A model that echoes a credential it read from
// a config file must not turn those surfaces into a secret
// store, so every result text passes RedactSecrets before it
// is persisted or rendered. This is a deterministic pattern
// net, not a proof: it covers labelled credentials
// (api_key=..., "token": "..."), bearer headers, URL
// userinfo, PEM private keys, JWTs and the common provider
// token shapes. Unlabelled random strings are left alone so
// hashes, ids and paths stay readable.

import (
	"regexp"
	"strings"
)

// RedactedMarker replaces every credential-shaped substring.
const RedactedMarker = "[redacted]"

var (
	// PEM private key blocks (whole block, multiline).
	redactPEM = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----`)
	// Labelled credentials: key=value, key: value, "key": "value",
	// key = 'value'. The label is kept, the value is not. The
	// marker alternatives come first so an already-redacted value
	// is recognised whole (idempotency: the bare-value class
	// excludes ']', so without them a second pass would match
	// "[redacted" and leave one more ']' behind each layer). The
	// own-session shape is its own alternative so trailing CJK
	// punctuation ("（session_id=sess-3）。…") is not swallowed
	// into the value; the trailing word-char run keeps
	// "sess-3secret" / "mainly" from matching the shape in part
	// (the func below then redacts the whole captured value).
	redactLabelled = regexp.MustCompile(`(?i)(api[_-]?key|access[_-]?token|refresh[_-]?token|auth[_-]?token|id[_-]?token|client[_-]?secret|private[_-]?key|admin[_-]?token|authorization|password|passwd|secret|token|cookie|session[_-]?id)(\s*"?\s*(?:[:=]|\bis\b)\s*)("\[redacted\]"|'\[redacted\]'|\[redacted\][^\s"',;}\]]*|(?:main|sess-[0-9]+)[A-Za-z0-9_-]*|"[^"]*"|'[^']*'|[^\s"',;}\]]+)`)
	// Lever's own browser session ids: the persistent "main"
	// session and sequential isolated "sess-<n>" ids
	// (internal/tools/browser sessions.go). They are identifiers
	// the agent must reuse, not credentials: ownership is
	// enforced server-side by lease, so knowing the id alone
	// grants nothing. Any other session_id shape is treated as
	// an external credential and redacted.
	ownBrowserSessionID = regexp.MustCompile(`^(?:main|sess-[0-9]+)$`)
	// URL query/fragment: keep scheme://host/path only. Query
	// strings carry tokens, signatures and session ids often
	// enough that the whole query is treated as sensitive.
	redactURLQuery = regexp.MustCompile(`(?i)\b(https?|wss?)://([^\s/"'?#]+)(/[^\s"'?#]*)?[?#][^\s"']*`)
	// Authorization: Bearer/Basic <token> (also bare forms).
	redactBearer = regexp.MustCompile(`(?i)\b(?:Bearer|Basic)\s+[A-Za-z0-9._~+/=-]{2,}`)
	// URL userinfo: scheme://user:password@host
	redactURLUserinfo = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^\s/@:]+:[^\s/@]+@`)
	// JWT shape.
	redactJWT = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`)
	// Provider token shapes: OpenAI-style sk-, GitHub tokens,
	// AWS access key ids, Slack tokens, Telegram bot tokens.
	redactProviderToken = regexp.MustCompile(`\b(?:sk-(?:proj-)?[A-Za-z0-9_-]{16,}|gh[pousr]_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{16,}|AKIA[A-Z0-9]{16}|xox[baprs]-[A-Za-z0-9-]{10,}|\d{6,}:[A-Za-z0-9_-]{30,})\b`)
)

// unquoteValue strips one layer of matching quotes, if present.
func unquoteValue(v string) string {
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		return v[1 : len(v)-1]
	}
	return v
}

// isSessionIDLabel reports whether a labelled-credential label or
// a structured map key names a session id (session_id, sessionId,
// browser_session_id, ...), so both channels apply one rule.
func isSessionIDLabel(label string) bool {
	k := strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(label))
	return strings.HasSuffix(k, "sessionid")
}

// RedactSecrets returns s with credential-shaped substrings
// replaced by RedactedMarker. Safe on empty/plain text.
//
// Idempotent: RedactSecrets(RedactSecrets(s)) == RedactSecrets(s).
// Result text passes several redaction layers (adapter, envelope,
// collab, DTO, result stream), so the marker itself must never
// re-match as a fresh secret.
func RedactSecrets(s string) string {
	if s == "" {
		return s
	}
	s = redactPEM.ReplaceAllString(s, RedactedMarker)
	s = redactURLQuery.ReplaceAllString(s, "$1://$2$3")
	s = redactURLUserinfo.ReplaceAllString(s, "${1}"+RedactedMarker+"@")
	s = redactBearer.ReplaceAllStringFunc(s, func(m string) string {
		scheme := strings.Fields(m)[0]
		return scheme + " " + RedactedMarker
	})
	s = redactJWT.ReplaceAllString(s, RedactedMarker)
	s = redactProviderToken.ReplaceAllString(s, RedactedMarker)
	s = redactLabelled.ReplaceAllStringFunc(s, func(m string) string {
		sub := redactLabelled.FindStringSubmatch(m)
		label, sep, value := sub[1], sub[2], sub[3]
		plain := unquoteValue(value)
		if plain == RedactedMarker {
			return m // already redacted; leave exactly as-is
		}
		if isSessionIDLabel(label) && ownBrowserSessionID.MatchString(plain) {
			return m // own browser identifier, agent must reuse it
		}
		return label + sep + RedactedMarker
	})
	return s
}

// secretKeyName reports whether a map key names a credential;
// its whole value is redacted regardless of shape. session_id is
// deliberately absent here and handled by the same shape rule as
// free text in RedactValue: Lever's own browser ids (main,
// sess-<n>) survive, any other session id is a credential.
func secretKeyName(key string) bool {
	k := strings.ToLower(key)
	for _, frag := range []string{
		"api_key", "apikey", "api-key", "access_token", "refresh_token",
		"auth_token", "id_token", "client_secret", "private_key",
		"admin_token", "password", "passwd", "secret", "token",
		"authorization", "cookie", "credential",
	} {
		if strings.Contains(k, frag) {
			return true
		}
	}
	return false
}

// RedactValue deep-redacts a JSON-shaped value (envelope Data
// maps): credential-named keys lose their whole value, every
// string passes RedactSecrets. The input is not mutated.
func RedactValue(v any) any {
	switch t := v.(type) {
	case string:
		return RedactSecrets(t)
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			switch {
			case isSessionIDLabel(k):
				// Same rule as free text: own browser ids and
				// the marker survive, anything else (external
				// credential-shaped session id, non-string) goes.
				if v, ok := e.(string); ok &&
					(v == RedactedMarker || ownBrowserSessionID.MatchString(v)) {
					out[k] = v
				} else {
					out[k] = RedactedMarker
				}
			case secretKeyName(k):
				out[k] = RedactedMarker
			default:
				out[k] = RedactValue(e)
			}
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = RedactValue(e)
		}
		return out
	case []string:
		out := make([]string, len(t))
		for i, e := range t {
			out[i] = RedactSecrets(e)
		}
		return out
	default:
		return v
	}
}

// RedactData is RedactValue specialised for envelope Data.
func RedactData(data map[string]any) map[string]any {
	if data == nil {
		return nil
	}
	out, _ := RedactValue(data).(map[string]any)
	return out
}
