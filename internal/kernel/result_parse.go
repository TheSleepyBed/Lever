package kernel

// Tolerant structured-result parsing (Phase 4): the one
// place that turns sub-agent / llm-node model text into a
// StructuredResult. The model is asked for exactly one JSON
// object, but small local models fence it, precede it with a
// natural-language report, use alias field names, give a
// string where a list belongs, or truncate it. Parsing is
// deterministic repair, never invention:
//   - the LAST balanced JSON object carrying a status (or a
//     summary/body plus structured fields) is the envelope;
//     surrounding prose is returned separately so it can
//     become the report body instead of being discarded;
//   - an invented status fails closed (failed + error note),
//     never reinterpreted as success;
//   - trailing commas are repaired once;
//   - no envelope object at all reports found=false and the
//     caller decides the degradation (plain-text body, or an
//     explicit parse failure with the raw record kept).

import (
	"encoding/json"
	"regexp"
	"strings"
)

var trailingCommaRe = regexp.MustCompile(`,(\s*[}\]])`)

// ParseStructuredResult extracts the structured result from
// model text. prose is the text outside the envelope object
// (fences stripped), for use as the natural-language body
// when the envelope itself carries none.
func ParseStructuredResult(text string) (result StructuredResult, prose string, found bool) {
	candidates := jsonObjectCandidates(text)
	for i := len(candidates) - 1; i >= 0; i-- {
		c := candidates[i]
		fields, ok := decodeObjectFields(c.text)
		if !ok {
			continue
		}
		r, isEnvelope := structuredFromFields(fields)
		if !isEnvelope {
			continue
		}
		prose = cleanProse(text[:c.start] + "\n" + text[c.end:])
		if r.Body == "" && prose != "" {
			// The report the model wrote around the envelope
			// is the body; the envelope is its index card.
			r.Body = prose
		}
		if r.Summary == "" {
			r.Summary = firstSentence(r.Body)
		}
		return r.Normalize(), prose, true
	}
	return StructuredResult{}, cleanProse(text), false
}

// LooksLikeResultEnvelope reports whether text is (or ends
// with) a structured-result envelope with a recognised
// status — the chat-body guard: such text must be rendered
// as its body/summary, never as raw JSON. Ordinary JSON the
// user asked for (no envelope status) is not flagged.
func LooksLikeResultEnvelope(text string) (StructuredResult, bool) {
	r, _, found := ParseStructuredResult(text)
	if !found {
		return StructuredResult{}, false
	}
	// ParseStructuredResult fails invented statuses closed to
	// failed+error; the guard only fires on a real envelope,
	// which the raw text proves by carrying a status field.
	if !regexp.MustCompile(`(?i)"status"\s*:`).MatchString(text) {
		return StructuredResult{}, false
	}
	return r, true
}

type jsonCandidate struct {
	start, end int
	text       string
}

// jsonObjectCandidates returns every top-level balanced
// {...} span, respecting JSON strings and escapes. A
// truncated final object (stream cut mid-envelope) is
// closed and included so its readable fields still parse.
func jsonObjectCandidates(s string) []jsonCandidate {
	var out []jsonCandidate
	for i := 0; i < len(s); i++ {
		if s[i] != '{' {
			continue
		}
		end, closed := balancedObjectEnd(s, i)
		if end > i {
			out = append(out, jsonCandidate{start: i, end: end, text: s[i:end]})
			i = end - 1
			continue
		}
		if !closed {
			// Truncated tail: close open string/brackets.
			repaired := closeTruncatedObject(s[i:])
			if repaired != "" {
				out = append(out, jsonCandidate{start: i, end: len(s), text: repaired})
			}
			break
		}
	}
	return out
}

func balancedObjectEnd(s string, start int) (end int, closed bool) {
	depth := 0
	inString, escaped := false, false
	for i := start; i < len(s); i++ {
		c := s[i]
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
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				return i + 1, true
			}
			if depth < 0 {
				return 0, true
			}
		}
	}
	return 0, false
}

func closeTruncatedObject(s string) string {
	var stack []byte
	inString, escaped := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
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
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}
	}
	if len(stack) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(s)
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
	return b.String()
}

func decodeObjectFields(obj string) (map[string]json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(obj), &fields); err != nil {
		repaired := trailingCommaRe.ReplaceAllString(obj, "$1")
		if err2 := json.Unmarshal([]byte(repaired), &fields); err2 != nil {
			return nil, false
		}
	}
	lower := make(map[string]json.RawMessage, len(fields))
	for k, v := range fields {
		lower[strings.ToLower(k)] = v
	}
	return lower, true
}

func fieldString(fields map[string]json.RawMessage, keys ...string) string {
	for _, k := range keys {
		raw, ok := fields[k]
		if !ok || string(raw) == "null" {
			continue
		}
		var s string
		if err := json.Unmarshal(raw, &s); err == nil && strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

func fieldList(fields map[string]json.RawMessage, keys ...string) []string {
	for _, k := range keys {
		raw, ok := fields[k]
		if !ok || string(raw) == "null" {
			continue
		}
		var single string
		if err := json.Unmarshal(raw, &single); err == nil {
			if strings.TrimSpace(single) != "" {
				return []string{single}
			}
			continue
		}
		var items []any
		if err := json.Unmarshal(raw, &items); err != nil {
			continue
		}
		var out []string
		for _, item := range items {
			switch v := item.(type) {
			case string:
				if strings.TrimSpace(v) != "" {
					out = append(out, v)
				}
			case map[string]any:
				// e.g. tests: [{"command":"go test","result":"ok"}]
				parts := []string{}
				for _, key := range []string{"command", "name", "test", "result", "outcome", "detail", "path", "file"} {
					if s, ok := v[key].(string); ok && s != "" {
						parts = append(parts, s)
					}
				}
				if len(parts) > 0 {
					out = append(out, strings.Join(parts, " — "))
				}
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return nil
}

// structuredFromFields maps one decoded object onto a
// StructuredResult. isEnvelope=false means the object is
// ordinary JSON data, not a result envelope.
func structuredFromFields(fields map[string]json.RawMessage) (StructuredResult, bool) {
	rawStatus := strings.ToLower(strings.TrimSpace(fieldString(fields, "status")))
	r := StructuredResult{
		Summary:      fieldString(fields, "summary"),
		Body:         fieldString(fields, "body", "report", "content", "text", "answer"),
		Findings:     fieldList(fields, "findings", "finding", "observations"),
		ChangedFiles: fieldList(fields, "changed_files", "changedfiles", "files_changed", "modified_files"),
		Tests:        fieldList(fields, "tests", "test_results", "test_evidence", "verification"),
		Unresolved:   fieldList(fields, "unresolved", "open_issues", "open_questions", "todo", "remaining"),
		Errors:       fieldList(fields, "errors", "error_list"),
		Artifacts:    fieldList(fields, "artifacts", "artifact", "outputs"),
		NextHint:     fieldString(fields, "next_hint", "nexthint", "next_step"),
	}
	// A bare "error" string/object joins Errors (and is not
	// the body).
	if errText := fieldString(fields, "error"); errText != "" && len(r.Errors) == 0 {
		r.Errors = []string{errText}
	}
	structured := len(r.Findings)+len(r.ChangedFiles)+len(r.Tests)+
		len(r.Unresolved)+len(r.Errors)+len(r.Artifacts) > 0
	if rawStatus == "" {
		// No status: only an envelope if it carries a summary/
		// body AND structured fields (ordinary JSON answers
		// stay ordinary). Status is then inferred from errors.
		if (r.Summary == "" && r.Body == "") || !structured {
			return StructuredResult{}, false
		}
		if len(r.Errors) > 0 {
			r.Status = EnvelopeFailed
		} else {
			r.Status = EnvelopeOK
		}
		return r, true
	}
	canonical := NormalizeEnvelopeStatus(rawStatus)
	switch canonical {
	case EnvelopeOK, EnvelopePartial, EnvelopeFailed, EnvelopeNeedsApproval:
		r.Status = canonical
	default:
		// Invented status: fail closed, say so, keep whatever
		// readable fields arrived.
		r.Status = EnvelopeFailed
		r.Errors = append([]string{"unrecognised result status: " + truncateRunes(rawStatus, 40)}, r.Errors...)
		if r.Summary == "" {
			r.Summary = "The sub-agent returned an unrecognised result status: " + truncateRunes(rawStatus, 40)
		}
	}
	return r, true
}

func cleanProse(s string) string {
	s = strings.ReplaceAll(s, "```json", "")
	s = strings.ReplaceAll(s, "```", "")
	return strings.TrimSpace(s)
}

// firstSentence derives a summary from a body: first line,
// capped. Used only when the envelope omitted its summary.
func firstSentence(body string) string {
	body = strings.TrimSpace(body)
	if body == "" {
		return ""
	}
	if idx := strings.IndexAny(body, "\n。"); idx > 0 {
		body = body[:idx]
	}
	return truncateRunes(strings.TrimSpace(body), 200)
}

// ExtractReadableText is the malformed-response degradation
// path: given a raw provider payload that did not decode
// into the expected shape, recover any human-readable text
// it carries (chat-completion content, content parts, or
// summary/body fields), so the caller can show that instead
// of a bare decode error — or, when nothing is recoverable,
// report an explicit error with the raw record kept.
// ok=false means nothing readable was found.
func ExtractReadableText(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err == nil {
		if text := readableFromValue(v, 0); strings.TrimSpace(text) != "" {
			if _, content, found := SplitThink(text); found {
				text = content
			}
			return strings.TrimSpace(text), strings.TrimSpace(text) != ""
		}
		return "", false
	}
	// Malformed JSON: recover a quoted summary/body/content
	// field if one survived.
	for _, key := range []string{"body", "summary", "content", "text", "answer", "message"} {
		re := regexp.MustCompile(`(?s)"` + key + `"\s*:\s*"((?:\\.|[^"\\])*)"`)
		if m := re.FindStringSubmatch(raw); m != nil {
			var s string
			if err := json.Unmarshal([]byte(`"`+m[1]+`"`), &s); err == nil &&
				strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s), true
			}
		}
	}
	return "", false
}

func readableFromValue(v any, depth int) string {
	if depth > 6 {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	case []any:
		var parts []string
		for _, item := range t {
			if s := readableFromValue(item, depth+1); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, "")
	case map[string]any:
		// Chat-completion shape first.
		if choices, ok := t["choices"].([]any); ok && len(choices) > 0 {
			if first, ok := choices[0].(map[string]any); ok {
				for _, key := range []string{"message", "delta", "text"} {
					if s := readableFromValue(first[key], depth+1); s != "" {
						return s
					}
				}
			}
		}
		for _, key := range []string{"content", "body", "summary", "text", "answer", "result", "output"} {
			if s := readableFromValue(t[key], depth+1); strings.TrimSpace(s) != "" {
				return s
			}
		}
		if errObj, ok := t["error"].(map[string]any); ok {
			if s, ok := errObj["message"].(string); ok {
				return s
			}
		}
		// Abnormal wrapper shapes: recurse into nested
		// objects/arrays (never reasoning/tool payloads).
		for key, val := range t {
			switch key {
			case "reasoning", "reasoning_content", "tool_calls", "usage", "error":
				continue
			}
			// Only containers: a bare string here is an id /
			// model name / label, not body text.
			switch val.(type) {
			case map[string]any, []any:
			default:
				continue
			}
			if s := readableFromValue(val, depth+1); strings.TrimSpace(s) != "" {
				return s
			}
		}
	}
	return ""
}
