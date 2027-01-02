package tasks

import "strings"

// Audience split for the task-detail DTO (Bug5): the task
// centre gets the full sub-agent thought stream; the chat
// centre's polling must never receive it. Chat gets status,
// the thought character count, and a short folded summary —
// the full text lives only in the task centre. This matches
// the result-protocol design intent (reasoning belongs to the
// task-centre detail view) and the industry norm of collapsed
// summaries instead of raw chain-of-thought in the transcript.
const (
	AudienceFull = ""     // task centre: everything
	AudienceChat = "chat" // chat polling: summary + chars only
)

// thoughtSummaryRunes caps the chat-visible excerpt.
const thoughtSummaryRunes = 240

// thoughtSummary collapses whitespace and caps the excerpt;
// the ellipsis marks that the full text is in the task centre.
func thoughtSummary(full string) string {
	flat := strings.Join(strings.Fields(full), " ")
	r := []rune(flat)
	if len(r) <= thoughtSummaryRunes {
		return flat
	}
	return string(r[:thoughtSummaryRunes]) + "…"
}

// scrubThoughtForChat rewrites a Get payload in place for the
// chat audience: every reasoning/thinking/thought/raw field is
// blanked wherever it nests (top level, task DTO, result
// envelope data, workflow runs), thought events lose their
// detail, and thought_chars/thought_summary are attached at
// the top level, on the task DTO, and on the stream object.
// hideThought (the user's thinking switch is off) additionally
// drops the summary and count: no thought surface at all.
func scrubThoughtForChat(out map[string]any, hideThought bool) {
	full := longestString(
		streamThought(out),
		asString(out["reasoning"]),
		taskFieldString(out, "reasoning"),
	)
	chars := len([]rune(full))
	summary := thoughtSummary(full)
	if hideThought {
		chars, summary = 0, ""
	}
	scrubValue(out)
	out["thought_chars"] = chars
	out["thought_summary"] = summary
	if stream, ok := out["stream"].(map[string]string); ok {
		// Re-shape as map[string]any so counts ride along;
		// message/tool text stays for the chat progress view.
		out["stream"] = map[string]any{
			"message": stream["message"], "thought": "",
			"tool": stream["tool"], "thought_chars": chars,
			"thought_summary": summary,
		}
	}
	if dto, ok := out["task"].(map[string]any); ok {
		dto["thought_chars"] = chars
		dto["thought_summary"] = summary
	}
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func longestString(vals ...string) string {
	best := ""
	for _, v := range vals {
		if len([]rune(v)) > len([]rune(best)) {
			best = v
		}
	}
	return best
}

func streamThought(out map[string]any) string {
	if stream, ok := out["stream"].(map[string]string); ok {
		return stream["thought"]
	}
	return ""
}

func taskFieldString(out map[string]any, key string) string {
	if dto, ok := out["task"].(map[string]any); ok {
		return asString(dto[key])
	}
	return ""
}

// scrubValue blanks thought-bearing keys recursively. The
// result envelope is a struct, not a map: its Data copy loses
// reasoning/thinking/raw. Thought events (either shape) lose
// their detail text but keep kind/timing for status display.
func scrubValue(v any) {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			switch k {
			case "reasoning", "thinking", "thought", "raw":
				if _, isStr := val.(string); isStr {
					t[k] = ""
					continue
				}
			case "events":
				scrubEvents(t, val)
				continue
			case "result":
				if env, isEnv := val.(Envelope); isEnv {
					t[k] = scrubEnvelope(env)
					continue
				}
			}
			scrubValue(val)
		}
	case []any:
		for _, item := range t {
			scrubValue(item)
		}
	case []map[string]any:
		for _, item := range t {
			scrubValue(item)
		}
	}
}

func scrubEnvelope(env Envelope) Envelope {
	if env.Data != nil {
		data := make(map[string]any, len(env.Data))
		for k, v := range env.Data {
			if k == "reasoning" || k == "thinking" || k == "raw" {
				continue
			}
			data[k] = v
		}
		env.Data = data
	}
	return env
}

func scrubEvents(parent map[string]any, val any) {
	switch events := val.(type) {
	case []Event:
		out := make([]Event, len(events))
		copy(out, events)
		for i := range out {
			if isThoughtKind(out[i].Kind) {
				out[i].Detail = ""
			}
		}
		parent["events"] = out
	case []map[string]any:
		for _, e := range events {
			if isThoughtKind(asString(e["kind"])) {
				e["detail"] = ""
			}
			scrubValue(e)
		}
	case []any:
		for _, item := range events {
			if e, ok := item.(map[string]any); ok && isThoughtKind(asString(e["kind"])) {
				e["detail"] = ""
			}
			scrubValue(item)
		}
	}
}

func isThoughtKind(kind string) bool {
	return kind == "thought" || kind == "agent_thought"
}
