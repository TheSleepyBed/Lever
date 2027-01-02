package chat

// Phase 4 stream classification + chat-body guard.
//
// Every streamed event carries a kind (content_delta /
// reasoning_delta / tool_call / status / proposal /
// final_result / error) alongside the historical type, and
// each kind renders in its own channel: only content_delta
// touches the chat body, reasoning goes to the thinking
// box, tool events carry the tool name only (never argument
// fragments), status updates activity indicators. The
// content filter additionally holds back a leading JSON
// envelope / <think> block / proposal fence so internal
// structure never flashes in the chat window; the final
// reply is sanitised the same way before it is stored.

import (
	"strings"

	"lever/internal/kernel"
	"lever/internal/model/provider"
)

// emitStreamEvent maps one provider event onto the wire,
// classified. filter (may be nil) guards content deltas;
// thinking=off suppresses reasoning text (counts still
// show activity). Returns the filtered content delta so
// callers can drive phase transitions on first token.
func emitStreamEvent(emit func(map[string]any), ev provider.ConvEvent, thinking string, filter *streamContentFilter) string {
	out := map[string]any{
		"type": ev.Type, "kind": kernel.StreamKindForType(ev.Type),
		"phase": ev.Phase, "reasoning_chars": ev.ReasoningChars,
		"text_chars": ev.TextChars,
	}
	if ev.ToolName != "" {
		out["tool_name"] = ev.ToolName
	}
	if ev.Attempt > 0 {
		out["attempt"] = ev.Attempt
	}
	if ev.Message != "" {
		out["message"] = kernel.RedactSecrets(ev.Message)
	}
	delta := ""
	switch ev.Type {
	case "text_delta":
		delta = ev.Delta
		if filter != nil {
			delta = filter.feed(delta)
		}
		delta = kernel.RedactSecrets(delta)
		if delta != "" {
			out["delta"] = delta
		}
	case "reasoning_delta":
		if thinking != "off" && ev.Delta != "" {
			out["delta"] = kernel.RedactSecrets(ev.Delta)
		}
	default:
		// tool_call / phase / retry: activity only, the
		// delta (tool arguments etc.) never reaches the UI.
	}
	emit(out)
	return delta
}

// streamContentFilter guards streamed chat-body text: the
// proposal fence (Phase 3) plus a leading JSON envelope or
// <think> block (Phase 4). Held-back text is not lost —
// the final sanitised reply replaces the live text.
type streamContentFilter struct {
	proposal *proposalStreamFilter
	decided  bool
	holding  bool // leading JSON envelope: hold everything
	thinkBuf string
	inThink  bool
}

func newStreamContentFilter() *streamContentFilter {
	return &streamContentFilter{proposal: &proposalStreamFilter{}}
}

func (f *streamContentFilter) feed(delta string) string {
	if f.holding {
		return ""
	}
	if f.inThink {
		f.thinkBuf += delta
		if idx := strings.Index(f.thinkBuf, "</think>"); idx >= 0 {
			rest := f.thinkBuf[idx+len("</think>"):]
			f.inThink = false
			f.thinkBuf = ""
			f.decided = true
			return f.proposal.feed(rest)
		}
		return ""
	}
	if !f.decided {
		trimmed := strings.TrimSpace(delta)
		if trimmed == "" {
			return delta
		}
		switch {
		case strings.HasPrefix(trimmed, "{"):
			// Could be a result envelope the model emitted
			// instead of prose (or JSON the user asked for):
			// hold the stream; the final reply decides.
			f.holding = true
			f.decided = true
			return ""
		case strings.HasPrefix(trimmed, "<think>"):
			f.inThink = true
			f.thinkBuf = delta
			return f.feed("")
		case strings.HasPrefix("<think>", trimmed):
			// Partial "<thi..." at a chunk boundary.
			f.inThink = true
			f.thinkBuf = delta
			return ""
		default:
			f.decided = true
		}
	}
	return f.proposal.feed(delta)
}

// sanitizeMainReply is the final chat-body guard: inline
// think blocks move to reasoning, a whole-reply result
// envelope renders as its body/summary (or an explicit
// note when it carries neither), secrets are redacted.
// Ordinary prose and user-requested JSON pass through.
func sanitizeMainReply(text, reasoning string) (string, string) {
	if reasoning == "" {
		if think, content, found := kernel.SplitThink(text); found {
			reasoning, text = think, content
		}
	}
	if r, ok := kernel.LooksLikeResultEnvelope(text); ok {
		switch {
		case strings.TrimSpace(r.Body) != "":
			text = r.Body
		case strings.TrimSpace(r.Summary) != "":
			text = r.Summary
		default:
			text = "（模型返回了结构化结果但没有可读正文，详情见任务中心。）"
		}
	}
	return kernel.RedactSecrets(text), kernel.RedactSecrets(reasoning)
}
