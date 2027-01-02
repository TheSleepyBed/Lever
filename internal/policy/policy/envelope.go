package policy

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"lever/internal/infrastructure/errcode"
	"lever/internal/kernel"
)

// MaxSummaryRunes caps Envelope.Summary (contract: truncate to 200 runes).
const MaxSummaryRunes = 200

// statusAliases maps near-miss status spellings from small models to the
// canonical envelope statuses: ok / failed / needs_approval (partial is
// kept as a legacy success-with-caveats marker the scheduler accepts).
// Legacy awaiting_approval/error are read-compatible, never emitted.
var statusAliases = map[string]string{
	"ok": "ok", "success": "ok", "succeeded": "ok", "done": "ok",
	"completed": "ok", "complete": "ok", "pass": "ok", "passed": "ok",
	"error": "failed", "fail": "failed", "failed": "failed",
	"failure": "failed", "err": "failed",
	"partial": "partial", "partially_done": "partial", "incomplete": "partial",
	"partial_success": "partial", "partially_completed": "partial",
	"awaiting_approval": "needs_approval", "need_approval": "needs_approval",
	"needs_approval": "needs_approval", "pending_approval": "needs_approval",
	"approval_required": "needs_approval",
}

var trailingComma = regexp.MustCompile(`,(\s*[}\]])`)

// ParseEnvelope extracts and normalizes a node output envelope from raw
// model text, program-side first (scheme 16.6):
//
//   - the first JSON object is extracted from surrounding prose / code
//     fences; a truncated object is closed and retried once;
//   - trailing commas are removed;
//   - keys are matched case-insensitively;
//   - status spellings are alias-matched (success->ok, failed->error...);
//     a missing status is inferred from the presence of an error;
//   - missing optional fields are filled (artifacts=[], data={});
//     a bare-string artifacts/error and a non-object data are wrapped;
//   - summary is truncated to 200 runes.
//
// It returns an error only when no JSON object can be recovered or the
// status is unrecognizable — the caller may then spend its single model
// repair round, or hand the node to a human.
func ParseEnvelope(raw string) (*kernel.Envelope, error) {
	obj, err := extractJSONObject(raw)
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(obj), &fields); err != nil {
		// One program-side repair: trailing commas.
		repaired := trailingComma.ReplaceAllString(obj, "$1")
		if err2 := json.Unmarshal([]byte(repaired), &fields); err2 != nil {
			return nil, fmt.Errorf("policy: envelope is not valid JSON: %w", err)
		}
	}
	// Case-insensitive keys.
	lower := make(map[string]json.RawMessage, len(fields))
	for k, v := range fields {
		lower[strings.ToLower(k)] = v
	}

	env := &kernel.Envelope{
		Artifacts: []string{},
		Data:      map[string]any{},
	}
	env.Summary = truncateRunes(asString(lower["summary"]), MaxSummaryRunes)
	// Phase 4 structured result fields (aliases included).
	env.Body = asString(lower["body"])
	if env.Body == "" {
		env.Body = asString(lower["report"])
	}
	env.Findings = asStringSlice(lower["findings"])
	env.ChangedFiles = asStringSlice(lower["changed_files"])
	if len(env.ChangedFiles) == 0 {
		env.ChangedFiles = asStringSlice(lower["files_changed"])
	}
	env.Tests = asStringSlice(lower["tests"])
	if len(env.Tests) == 0 {
		env.Tests = asStringSlice(lower["test_results"])
	}
	env.Unresolved = asStringSlice(lower["unresolved"])
	env.Errors = asStringSlice(lower["errors"])
	env.NextHint = asString(lower["next_hint"])
	if env.NextHint == "" {
		env.NextHint = asString(lower["nexthint"])
	}
	env.Artifacts = asStringSlice(lower["artifacts"])
	if rawData, ok := lower["data"]; ok && string(rawData) != "null" {
		var data map[string]any
		if err := json.Unmarshal(rawData, &data); err == nil && data != nil {
			env.Data = data
		} else {
			var v any
			if err := json.Unmarshal(rawData, &v); err == nil {
				env.Data = map[string]any{"value": v}
			}
		}
	}
	// Small models often put payload fields (moves, items, ...)
	// at envelope top level instead of inside data. Fold unknown
	// fields into Data so bindings like {{node.data.moves}} work.
	for k, raw := range lower {
		switch k {
		case "status", "summary", "data", "artifacts", "next_hint", "nexthint", "error",
			"body", "report", "findings", "changed_files", "files_changed",
			"tests", "test_results", "unresolved", "errors":
			continue
		}
		if _, exists := env.Data[k]; exists {
			continue
		}
		var v any
		if err := json.Unmarshal(raw, &v); err == nil {
			env.Data[k] = v
		}
	}
	// Deterministic repair: small models sometimes embed the
	// moves array inside summary prose (data.moves=[{...}])
	// instead of data.moves. Extract a balanced [...] after a
	// moves marker so downstream bindings still work.
	if _, ok := env.Data["moves"]; !ok {
		if moves := extractMovesArray(raw); moves != nil {
			env.Data["moves"] = moves
		}
	}
	env.Error = asErrInfo(lower["error"])

	rawStatus := strings.ToLower(strings.TrimSpace(asString(lower["status"])))
	switch {
	case rawStatus == "":
		if env.Error != nil {
			env.Status = "failed"
		} else {
			env.Status = "ok"
		}
	default:
		canonical, ok := statusAliases[rawStatus]
		if !ok {
			return nil, fmt.Errorf("policy: unrecognized envelope status %q", rawStatus)
		}
		env.Status = canonical
	}
	if env.Status == "failed" && env.Error == nil {
		msg := env.Summary
		if msg == "" {
			msg = "unknown error"
		}
		env.Error = &kernel.ErrInfo{Code: errcode.UnknownError, Message: msg}
	}
	if env.Status == "ok" {
		env.Error = nil // an ok envelope carrying a stale error is normalized
	}
	// Redact + cap structured fields before anyone persists
	// or renders them (Phase 4).
	env.Normalize()
	if len([]rune(env.Summary)) > MaxSummaryRunes {
		env.Summary = truncateRunes(env.Summary, MaxSummaryRunes)
	}
	return env, nil
}

// extractJSONObject returns the first balanced {...} block in raw,
// respecting JSON strings and escapes. If the text ends mid-object
// (model truncated), the open string/brackets are closed so the caller
// can still try to parse what arrived.
func extractJSONObject(raw string) (string, error) {
	start := strings.IndexByte(raw, '{')
	if start < 0 {
		return "", fmt.Errorf("policy: no JSON object in model output")
	}
	var stack []byte
	inString := false
	escaped := false
	for i := start; i < len(raw); i++ {
		c := raw[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{', '[':
			stack = append(stack, c)
		case '}', ']':
			if len(stack) == 0 {
				return "", fmt.Errorf("policy: unbalanced JSON in model output")
			}
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				return raw[start : i+1], nil
			}
		}
	}
	// Truncated: close the string (if any) and every open bracket.
	var b strings.Builder
	b.WriteString(raw[start:])
	if inString {
		b.WriteByte('"')
	}
	for i := len(stack) - 1; i >= 0; i-- {
		if stack[i] == '{' {
			b.WriteByte('}')
		} else {
			b.WriteByte(']')
		}
	}
	return b.String(), nil
}

func asString(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var v any
	if err := json.Unmarshal(raw, &v); err == nil && v != nil {
		return fmt.Sprint(v)
	}
	return ""
}

func asStringSlice(raw json.RawMessage) []string {
	out := []string{}
	if len(raw) == 0 || string(raw) == "null" {
		return out
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		if single != "" {
			out = append(out, single)
		}
		return out
	}
	var items []any
	if err := json.Unmarshal(raw, &items); err != nil {
		return out
	}
	for _, item := range items {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func asErrInfo(raw json.RawMessage) *kernel.ErrInfo {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if strings.TrimSpace(s) == "" {
			return nil
		}
		return &kernel.ErrInfo{Code: errcode.Error, Message: s}
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	lower := make(map[string]json.RawMessage, len(m))
	for k, v := range m {
		lower[strings.ToLower(k)] = v
	}
	code := asString(lower["code"])
	msg := asString(lower["message"])
	if msg == "" {
		msg = asString(lower["msg"])
	}
	if code == "" && msg == "" {
		return nil
	}
	if code == "" {
		code = errcode.Error
	}
	return &kernel.ErrInfo{Code: code, Message: msg}
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

func extractMovesArray(raw string) []any {
	raw = strings.ReplaceAll(raw, `\"`, `"`)
	for _, marker := range []string{`"moves"`, "moves=", "moves:"} {
		idx := strings.Index(raw, marker)
		for idx >= 0 {
			rest := raw[idx+len(marker):]
			start := strings.IndexByte(rest, '[')
			if start < 0 {
				break
			}
			arr := balancedSlice(rest[start:], '[', ']')
			if arr != "" {
				var moves []any
				// Embedded in a JSON string, quotes arrive escaped.
				unescaped := strings.ReplaceAll(arr, `\"`, `"`)
				if err := json.Unmarshal([]byte(unescaped), &moves); err == nil && len(moves) > 0 {
					if _, ok := moves[0].(map[string]any); ok {
						return moves
					}
				}
			}
			next := strings.Index(raw[idx+len(marker):], marker)
			if next < 0 {
				break
			}
			idx = idx + len(marker) + next
		}
	}
	return nil
}

func balancedSlice(s string, open, close byte) string {
	depth := 0
	inString := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inString {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case open:
			depth++
		case close:
			depth--
			if depth == 0 {
				return s[:i+1]
			}
		}
	}
	return ""
}
