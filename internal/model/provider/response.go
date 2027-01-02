package provider

// Phase 4 response adaptation helpers: the provider is the
// one place that knows the OpenAI-compatible wire shape, so
// it is the one place that splits a payload into content /
// reasoning / tool calls / metadata / raw (kernel.
// ModelResponse). Malformed payloads degrade safely: the
// raw excerpt is recorded, readable text is extracted when
// possible, and only when nothing is recoverable does the
// caller get an explicit error — a chunk is never silently
// dropped without a trace.

import (
	"encoding/json"
	"sort"
	"strings"

	"lever/internal/kernel"
)

// Response projects a ConvResult onto the unified
// ModelResponse. Text/Reasoning stay as the historical
// fields; this is the layered view new callers consume.
func (r ConvResult) Response() kernel.ModelResponse {
	resp := kernel.ModelResponse{
		Content:   r.Text,
		Reasoning: r.Reasoning,
		ToolCalls: r.ToolCalls,
		Metadata: kernel.ResponseMetadata{
			Model: r.Model, FinishReason: r.FinishReason,
			PromptTokens: r.PromptTokens, CompletionTokens: r.CompletionTokens,
			DurationMs: r.DurationMs, Degraded: r.Degraded,
			DegradeNote: r.DegradeNote,
		},
		Raw: r.Raw,
	}
	return *resp.Normalize()
}

// toolCallAssembler joins streamed tool_call fragments by
// index: id/name/arguments arrive in pieces across chunks.
type toolCallAssembler struct {
	byIndex map[int]*kernel.ToolCall
	order   []int
}

func (a *toolCallAssembler) add(tc toolCallDelta) {
	if a.byIndex == nil {
		a.byIndex = map[int]*kernel.ToolCall{}
	}
	cur, ok := a.byIndex[tc.Index]
	if !ok {
		cur = &kernel.ToolCall{}
		a.byIndex[tc.Index] = cur
		a.order = append(a.order, tc.Index)
	}
	if tc.ID != "" {
		cur.ID = tc.ID
	}
	cur.Name += tc.Function.Name
	cur.Arguments += tc.Function.Arguments
}

func (a *toolCallAssembler) calls() []kernel.ToolCall {
	if len(a.order) == 0 {
		return nil
	}
	idx := append([]int(nil), a.order...)
	sort.Ints(idx)
	out := make([]kernel.ToolCall, 0, len(idx))
	for _, i := range idx {
		if c := a.byIndex[i]; c.Name != "" || c.ID != "" {
			out = append(out, *c)
		}
	}
	return out
}

// capRaw bounds a raw payload record: enough to diagnose,
// never a second copy of a huge generation.
func capRaw(s string) string {
	const maxRaw = 8192
	if len(s) > maxRaw {
		return s[:maxRaw] + "…(truncated)"
	}
	return s
}

// decodeContentText decodes a message content value (string
// or parts array) into readable text, tolerating part shapes
// beyond {type,text}: {type,content}, nested text fields.
// ok=false when nothing readable is present.
func decodeContentText(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, s != ""
	}
	var parts []map[string]any
	if err := json.Unmarshal(raw, &parts); err == nil {
		var b strings.Builder
		for _, p := range parts {
			for _, key := range []string{"text", "content"} {
				if v, ok := p[key].(string); ok {
					b.WriteString(v)
					break
				}
			}
		}
		return b.String(), b.Len() > 0
	}
	if text, ok := kernel.ExtractReadableText(string(raw)); ok {
		return text, true
	}
	return "", false
}
