package kernel

// Unified model-response adaptation (Phase 4 result
// protocol). Every model surface — provider chat completions,
// the Model Gateway, dsh/ACP sub-agent sessions, workflow llm
// nodes — adapts its native shape into ModelResponse exactly
// once, at its own boundary. Content, reasoning, tool calls,
// tool results, status, artifacts, metadata and the raw
// payload stay separate fields end to end: nothing is spliced
// into one display string, and the raw payload is never
// serialised to the user (json:"-").
//
// Rendering rule for callers: the chat body shows Content
// only; Reasoning goes to the thinking channel; ToolCalls /
// ToolResults are activity records (name + status), never
// chat text; Metadata feeds usage/diagnostics; Raw is a
// capped diagnostic record for the task centre.

import "strings"

// ToolCall is one model-requested tool invocation. Arguments
// is the raw argument payload as the model emitted it; it is
// an internal record and must not be rendered as chat text.
type ToolCall struct {
	ID        string `json:"id,omitempty"`
	Name      string `json:"name"`
	Arguments string `json:"arguments,omitempty"`
}

// ToolResult is the outcome of one ToolCall, paired by
// CallID. Content is the tool's own output (untrusted text),
// kept apart from the model's Content.
type ToolResult struct {
	CallID  string `json:"call_id,omitempty"`
	Name    string `json:"name,omitempty"`
	Content string `json:"content,omitempty"`
	IsError bool   `json:"is_error,omitempty"`
}

// ResponseMetadata is the non-content bookkeeping of one
// model response: which model, why it stopped, what it cost,
// and whether the adapter had to degrade (malformed payload
// recovered into readable text — never silently dropped).
type ResponseMetadata struct {
	Model            string `json:"model,omitempty"`
	FinishReason     string `json:"finish_reason,omitempty"`
	PromptTokens     int    `json:"prompt_tokens,omitempty"`
	CompletionTokens int    `json:"completion_tokens,omitempty"`
	DurationMs       int64  `json:"duration_ms,omitempty"`
	SessionID        string `json:"session_id,omitempty"`
	// Degraded marks a response recovered from a malformed /
	// unexpected payload shape; DegradeNote says how, in
	// user-safe words. The raw excerpt rides in Raw.
	Degraded    bool   `json:"degraded,omitempty"`
	DegradeNote string `json:"degrade_note,omitempty"`
}

// ModelResponse is the one adapted shape. Status uses the
// envelope vocabulary (ok | partial | failed |
// needs_approval); a plain chat reply is ok, a reply that
// only requests tools is ok with ToolCalls set and empty
// Content — callers decide what that means, the adapter
// never invents text.
type ModelResponse struct {
	Content     string           `json:"content,omitempty"`
	Reasoning   string           `json:"reasoning,omitempty"`
	ToolCalls   []ToolCall       `json:"tool_calls,omitempty"`
	ToolResults []ToolResult     `json:"tool_results,omitempty"`
	Status      string           `json:"status,omitempty"`
	Artifacts   []string         `json:"artifacts,omitempty"`
	Metadata    ResponseMetadata `json:"metadata,omitempty"`
	Error       *ErrInfo         `json:"error,omitempty"`
	// Raw is the capped raw payload for diagnostics (task
	// centre detail, error records). It is excluded from JSON
	// so serialising a ModelResponse can never dump the whole
	// provider object at the user.
	Raw string `json:"-"`
}

// Normalize repairs an adapted response in place: canonical
// status, inline <think> reasoning split out of Content when
// the server did not separate it, secrets redacted from every
// user-visible text field. Raw is redacted too — it is a
// record, not a secret store.
func (r *ModelResponse) Normalize() *ModelResponse {
	if r == nil {
		return r
	}
	if r.Reasoning == "" && r.Content != "" {
		if reasoning, content, found := SplitThink(r.Content); found {
			r.Reasoning, r.Content = reasoning, content
		}
	}
	r.Content = RedactSecrets(r.Content)
	r.Reasoning = RedactSecrets(r.Reasoning)
	r.Raw = RedactSecrets(r.Raw)
	for i := range r.ToolResults {
		r.ToolResults[i].Content = RedactSecrets(r.ToolResults[i].Content)
	}
	for i := range r.Artifacts {
		r.Artifacts[i] = RedactSecrets(r.Artifacts[i])
	}
	if r.Error != nil {
		r.Error.Message = RedactSecrets(r.Error.Message)
	}
	switch r.Status {
	case EnvelopeOK, EnvelopePartial, EnvelopeFailed, EnvelopeNeedsApproval:
	case "":
		if r.Error != nil {
			r.Status = EnvelopeFailed
		} else {
			r.Status = EnvelopeOK
		}
	default:
		r.Status = NormalizeEnvelopeStatus(r.Status)
		switch r.Status {
		case EnvelopeOK, EnvelopePartial, EnvelopeFailed, EnvelopeNeedsApproval:
		default:
			r.Status = EnvelopeFailed
		}
	}
	return r
}

// UserText is the only text a chat body may show for this
// response: the (redacted) content, never reasoning, tool
// payloads or the raw object.
func (r ModelResponse) UserText() string {
	return RedactSecrets(strings.TrimSpace(r.Content))
}

// SplitThink separates an inline <think>...</think> block
// (local models that merge reasoning into content) from the
// readable answer. found=false when there is no think block;
// an unclosed block treats the rest as reasoning and leaves
// empty content rather than leaking thought as the answer.
func SplitThink(s string) (reasoning, content string, found bool) {
	open := strings.Index(s, "<think>")
	if open < 0 {
		return "", s, false
	}
	rest := s[open+len("<think>"):]
	close := strings.Index(rest, "</think>")
	if close < 0 {
		return strings.TrimSpace(rest), strings.TrimSpace(s[:open]), true
	}
	reasoning = strings.TrimSpace(rest[:close])
	content = strings.TrimSpace(s[:open] + rest[close+len("</think>"):])
	return reasoning, content, true
}

// Stream event kinds (Phase 4): the classification every
// streaming surface shares. The wire keeps the historical
// `type` values for compatibility and adds `kind` from this
// vocabulary; the frontend renders each kind in its own
// channel and only content_delta touches the chat body.
const (
	StreamContentDelta   = "content_delta"   // chat body text increment
	StreamReasoningDelta = "reasoning_delta" // thinking channel increment
	StreamToolCall       = "tool_call"       // tool activity (name only)
	StreamToolResult     = "tool_result"     // tool outcome record
	StreamStatus         = "status"          // phase / retry / progress
	StreamProposal       = "proposal"        // structured proposal ready
	StreamFinalResult    = "final_result"    // terminal result / done
	StreamError          = "error"           // terminal error
)

// StreamKindForType maps a historical stream event type onto
// the Phase 4 kind vocabulary. Unknown types classify as
// status: they may update activity indicators, never the
// chat body.
func StreamKindForType(typ string) string {
	switch typ {
	case "text_delta", StreamContentDelta:
		return StreamContentDelta
	case StreamReasoningDelta:
		return StreamReasoningDelta
	case StreamToolCall:
		return StreamToolCall
	case StreamToolResult:
		return StreamToolResult
	case StreamProposal:
		return StreamProposal
	case "done", StreamFinalResult:
		return StreamFinalResult
	case StreamError:
		return StreamError
	default: // phase, retry, heartbeat, searching, queued, ...
		return StreamStatus
	}
}
