package provider

// Multi-turn conversation chat (对话中心讨论模式): full message list,
// thinking level (low/medium/high/max, or off), and multimodal image
// parts. Thinking is conveyed three ways so heterogeneous local
// servers honour at least one: reasoning_effort, chat_template_kwargs
// (enable_thinking + thinking_budget, Qwen/llama.cpp style), and a
// system-prompt depth instruction. If a strict server rejects the
// extra fields with HTTP 400, the request is retried once plain.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"lever/internal/kernel"
)

// ConvMessage is one conversation turn. Images holds data: URLs
// (image_url parts); empty means plain text content.
type ConvMessage struct {
	Role    string
	Content string
	Images  []string
}

// ConvOptions controls one conversation call.
type ConvOptions struct {
	// Thinking: "off" | "low" | "medium" | "high" | "max".
	// Empty means medium.
	Thinking string
	MaxOut   int
	// OnEvent, when set, receives real stream activity as it
	// arrives (phase changes, reasoning/text deltas, tool-call
	// fragments, retries) so callers can show detected state
	// instead of guessing from elapsed time. Called serially
	// from the request goroutine; must not block.
	OnEvent func(ConvEvent)
}

// ConvEvent is one detected stream-activity event. Type is one of
// phase | reasoning_delta | text_delta | tool_call | retry. Kind
// is the Phase 4 classification (content_delta | reasoning_delta
// | tool_call | status | ...) the frontend renders by; Type is
// kept for wire compatibility. Phase is connecting |
// waiting_first_token | thinking | answering | tool_call |
// retrying. Char counts are cumulative for the attempt.
type ConvEvent struct {
	Type           string `json:"type"`
	Kind           string `json:"kind,omitempty"`
	Phase          string `json:"phase,omitempty"`
	Delta          string `json:"delta,omitempty"`
	ReasoningChars int    `json:"reasoning_chars,omitempty"`
	TextChars      int    `json:"text_chars,omitempty"`
	ToolName       string `json:"tool_name,omitempty"`
	Attempt        int    `json:"attempt,omitempty"`
	Message        string `json:"message,omitempty"`
}

func (o ConvOptions) emit(ev ConvEvent) {
	if ev.Kind == "" {
		ev.Kind = kernel.StreamKindForType(ev.Type)
	}
	if o.OnEvent != nil {
		o.OnEvent(ev)
	}
}

// ConvResult is the assistant reply plus separated reasoning text
// (reasoning_content), when the server exposes it. Phase 4:
// tool calls, finish reason, model and degradation state are
// separate fields too — see Response() for the unified
// kernel.ModelResponse projection. Raw is the capped raw
// payload record (diagnostics only, never rendered).
type ConvResult struct {
	Text             string
	Reasoning        string
	ToolCalls        []kernel.ToolCall
	FinishReason     string
	Model            string
	PromptTokens     int
	CompletionTokens int
	DurationMs       int64
	Degraded         bool
	DegradeNote      string
	Raw              string
}

var thinkingBudget = map[string]int{
	"low": 1024, "medium": 4096, "high": 16384, "max": 65536,
}

var thinkingInstruction = map[string]string{
	"off":    "Do not expand into lengthy reasoning; give the conclusion and the key reasons directly.",
	"low":    "Thinking level low: think it through quickly; keep the answer concise, conclusion first, then reasons.",
	"medium": "Thinking level medium: think through the key trade-offs before answering, giving reasons and alternatives.",
	"high":   "Thinking level high: reason deeply, check edge cases and counterexamples, then give the conclusion, reasons, and risks.",
	"max":    "Thinking level max: reason as thoroughly as it takes: break the problem down, verify each assumption, consider failure modes and rollback, and finally give an actionable recommendation for the decision.",
}

// NormalizeThinking validates a thinking level; ok=false if unknown.
func NormalizeThinking(v string) (string, bool) {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" {
		return "medium", true
	}
	switch v {
	case "off", "low", "medium", "high", "max":
		return v, true
	}
	return "", false
}

type convRequest struct {
	Model              string           `json:"model"`
	Messages           []map[string]any `json:"messages"`
	MaxTokens          int              `json:"max_tokens,omitempty"`
	Temperature        *float64         `json:"temperature,omitempty"`
	Stream             bool             `json:"stream"`
	StreamOptions      *streamOptions   `json:"stream_options,omitempty"`
	ReasoningEffort    string           `json:"reasoning_effort,omitempty"`
	ChatTemplateKwargs map[string]any   `json:"chat_template_kwargs,omitempty"`
}

// ChatConversation sends a multi-turn conversation and returns the
// reply. system may be empty; the thinking instruction is appended.
//
// Transient failures retry up to maxChatAttempts attempts (see
// retry.go); an empty reply retries with thinking off. A 400 that
// rejects the thinking fields retries once plain (not counted
// against the transient budget) — except a context-too-long 400,
// where plain would fail identically and the caller should shrink
// history instead. If every attempt fails but some reply text was
// received, that partial text is returned with an interruption note
// and no error, so the user keeps what the model already said
// (caller cancellation still returns an error).
func (c *Client) ChatConversation(ctx context.Context, system string, msgs []ConvMessage, opts ConvOptions) (ConvResult, error) {
	thinking, ok := NormalizeThinking(opts.Thinking)
	if !ok {
		return ConvResult{}, fmt.Errorf("provider: unknown thinking level %q", opts.Thinking)
	}
	start := time.Now()
	effThinking := thinking
	withThinkingFields := true
	var res, best ConvResult
	var err error
	attempts := 0
	for attempt := 1; ; attempt++ {
		attempts = attempt
		res, err = c.chatConversationAttempt(ctx, system, msgs, opts, effThinking, withThinkingFields)
		if len(res.Text) > len(best.Text) {
			best = res
		}
		if err == nil {
			break
		}
		if isBadRequest(err) && withThinkingFields && !IsContextTooLong(err) {
			// Strict server rejected reasoning fields: retry plain
			// once, without consuming a transient-retry attempt.
			withThinkingFields = false
			attempt--
			continue
		}
		if isEmptyContent(err) {
			// Reasoning ate the whole budget: retry with thinking
			// off (enable_thinking=false + /no_think).
			effThinking = "off"
		}
		if attempt >= maxChatAttempts || !isRetryableErr(err) || ctx.Err() != nil {
			break
		}
		opts.emit(ConvEvent{Type: "retry", Phase: "retrying",
			Attempt: attempt + 1, Message: truncate(err.Error(), 200)})
		if !sleepBackoff(ctx, attempt) {
			err = fmt.Errorf("provider: %w", ctx.Err())
			break
		}
	}
	if err != nil && len(best.Text) > 0 {
		// Keep the longest partial any attempt produced; a
		// successful attempt's reply always wins as-is.
		res = best
	}
	recovered := false
	if err != nil && res.Text != "" && !errors.Is(err, context.Canceled) {
		// English: this suffix enters model history as well as
		// the user-visible reply.
		res.Text += "\n\n(reply interrupted: " + err.Error() +
			"; the above is the partial content received — resend to continue.)"
		err = nil
		recovered = true
	}
	if thinking == "off" {
		// Deep-think off means off in the UI too: some servers
		// still stream reasoning_content despite the switches.
		res.Reasoning = ""
	}
	res.DurationMs = time.Since(start).Milliseconds()
	if c.log != nil {
		kv := []any{"model", c.Settings().Model, "thinking", thinking,
			"attempts", attempts, "recovered_partial", recovered,
			"turns", len(msgs), "latency_ms", time.Since(start).Milliseconds(),
			"reply_chars", len(res.Text), "reasoning_chars", len(res.Reasoning)}
		if err != nil {
			c.log.Warn("provider_conversation_failed", append(kv, "error", err.Error())...)
		} else {
			c.log.Info("provider_conversation", kv...)
		}
	}
	return res, err
}

// httpStatusError is a non-2xx model-endpoint response. The
// raw upstream body is kept in body for internal classification
// only (context-too-long phrasing, retry policy): it is never
// part of Error(), because Error() flows into user-visible
// summary/content/error_message fields and an upstream 502 page
// (proxy HTML, stack traces, echoed request data, tokens in
// URLs) must not land there verbatim. Only the status code and
// a sanitised structured error type/code identifier surface.
type httpStatusError struct {
	code int
	body string
}

func (e *httpStatusError) Error() string {
	return upstreamHTTPMessage("provider: chat completions", e.code, e.body)
}

// upstreamHTTPMessage renders a normalized upstream HTTP error:
// status code plus, when the body is structured JSON, the
// error type/code identifiers (identifier characters only,
// capped). The body text itself is always omitted.
func upstreamHTTPMessage(what string, code int, body string) string {
	msg := fmt.Sprintf("%s HTTP %d (upstream error body omitted; check the model service / proxy status)", what, code)
	var parsed struct {
		Error struct {
			Type string `json:"type"`
			Code any    `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(body), &parsed) == nil {
		var ids []string
		if t := sanitizeErrorID(parsed.Error.Type); t != "" {
			ids = append(ids, "type="+t)
		}
		if c, ok := parsed.Error.Code.(string); ok {
			if c = sanitizeErrorID(c); c != "" {
				ids = append(ids, "code="+c)
			}
		}
		if len(ids) > 0 {
			msg += " [" + strings.Join(ids, " ") + "]"
		}
	}
	return msg
}

// sanitizeErrorID keeps only identifier-shaped error type/code
// values; anything else (free text, URLs, secrets) is dropped.
func sanitizeErrorID(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 64 {
		return ""
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '_' || r == '-' || r == '.') {
			return ""
		}
	}
	return s
}

func isBadRequest(err error) bool {
	var he *httpStatusError
	return errors.As(err, &he) && he.code == http.StatusBadRequest
}

func (c *Client) chatConversationAttempt(ctx context.Context, system string, msgs []ConvMessage, opts ConvOptions, thinking string, withThinkingFields bool) (ConvResult, error) {
	s := c.Settings()
	if s.BaseURL == "" {
		return ConvResult{}, errors.New("provider: base URL not configured")
	}
	if s.Model == "" {
		return ConvResult{}, errors.New("provider: model not configured")
	}
	sys := strings.TrimSpace(system)
	if ins := thinkingInstruction[thinking]; ins != "" {
		if sys != "" {
			sys += "\n"
		}
		sys += ins
	}
	out := make([]map[string]any, 0, len(msgs)+1)
	if sys != "" {
		out = append(out, map[string]any{"role": "system", "content": sys})
	}
	for _, m := range msgs {
		if len(m.Images) == 0 {
			out = append(out, map[string]any{"role": m.Role, "content": m.Content})
			continue
		}
		parts := []map[string]any{{"type": "text", "text": m.Content}}
		for _, img := range m.Images {
			parts = append(parts, map[string]any{
				"type": "image_url", "image_url": map[string]any{"url": img}})
		}
		out = append(out, map[string]any{"role": m.Role, "content": parts})
	}
	reqBody := convRequest{Model: s.Model, Messages: out, MaxTokens: opts.MaxOut,
		Stream: true, StreamOptions: &streamOptions{IncludeUsage: true}}
	if s.Temperature >= 0 {
		t := s.Temperature
		reqBody.Temperature = &t
	}
	if thinking == "off" {
		// Qwen-style local servers (Strata/llama.cpp) often ignore
		// chat_template_kwargs but honour the /no_think soft switch
		// in the last user turn. Append it even on the plain retry
		// path so a 400 fallback cannot re-enable thinking.
		for i := len(out) - 1; i >= 0; i-- {
			if out[i]["role"] == "user" {
				if txt, ok := out[i]["content"].(string); ok &&
					!strings.Contains(txt, "/no_think") {
					out[i]["content"] = txt + " /no_think"
				}
				break
			}
		}
	}
	if withThinkingFields {
		if thinking == "off" {
			reqBody.ReasoningEffort = "none"
			reqBody.ChatTemplateKwargs = map[string]any{
				"enable_thinking": false, "thinking_budget": 0}
		} else {
			reqBody.ReasoningEffort = thinking
			reqBody.ChatTemplateKwargs = map[string]any{
				"enable_thinking": true, "thinking_budget": thinkingBudget[thinking]}
		}
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return ConvResult{}, fmt.Errorf("provider: encode request: %w", err)
	}
	// Idle timeout, not a total deadline (see retry.go): long
	// thinking that keeps streaming is never killed by it.
	guard, reqCtx := newIdleGuard(ctx, s.Timeout())
	defer guard.stop()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost,
		s.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return ConvResult{}, fmt.Errorf("provider: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if s.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+s.APIKey)
	}
	opts.emit(ConvEvent{Type: "phase", Phase: "connecting", Attempt: 1})
	resp, err := c.http.Do(req)
	if err != nil {
		return ConvResult{}, guard.wrapTransportErr(err)
	}
	defer resp.Body.Close()
	guard.touch() // headers arrived; the idle clock now watches the body
	opts.emit(ConvEvent{Type: "phase", Phase: "waiting_first_token"})
	bodyReader := idleReader{r: resp.Body, g: guard}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(bodyReader, 64<<10))
		return ConvResult{}, &httpStatusError{resp.StatusCode,
			truncate(strings.TrimSpace(string(raw)), 512)}
	}
	res, err := readConvStream(bodyReader, opts)
	if err != nil {
		return res, guard.wrapErr(err)
	}
	return res, nil
}

type toolCallDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// readConvStream is readChatStream plus reasoning_content capture
// and real activity events (deltas / tool-call fragments).
// Phase 4 adaptation: content, reasoning, tool calls, finish
// reason, model and the raw record are captured separately;
// malformed chunks are counted and recorded (never silently
// dropped), readable text is recovered from unexpected
// shapes, and a payload with nothing recoverable returns an
// explicit error carrying the raw excerpt.
func readConvStream(body io.Reader, opts ConvOptions) (ConvResult, error) {
	br := bufio.NewReaderSize(body, 64<<10)
	peek, _ := br.Peek(1)
	if len(peek) == 1 && peek[0] == '{' {
		raw, err := io.ReadAll(io.LimitReader(br, maxStreamBytes))
		if err != nil {
			return ConvResult{}, fmt.Errorf("provider: read response: %w (%w)", err, errStreamInterrupted)
		}
		var cr struct {
			Model   string `json:"model"`
			Choices []struct {
				Message struct {
					Content          json.RawMessage `json:"content"`
					ReasoningContent string          `json:"reasoning_content"`
					ToolCalls        []toolCallDelta `json:"tool_calls"`
				} `json:"message"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
			Usage *usageT `json:"usage"`
		}
		if err := json.Unmarshal(raw, &cr); err != nil {
			// Degrade: record raw, recover readable text if
			// any, else explicit error (never silent).
			if text, ok := kernel.ExtractReadableText(string(raw)); ok {
				res := ConvResult{Text: text, Raw: capRaw(string(raw)),
					Degraded: true, DegradeNote: "malformed response format; readable body extracted"}
				opts.emit(ConvEvent{Type: "text_delta", Phase: "answering",
					Delta: text, TextChars: len([]rune(text))})
				return res, nil
			}
			return ConvResult{Raw: capRaw(string(raw)), Degraded: true,
					DegradeNote: "malformed response format and no readable body could be extracted"},
				fmt.Errorf("provider: decode response: %w (%w)", err, errTransientServer)
		}
		if cr.Error != nil && cr.Error.Message != "" {
			return ConvResult{Raw: capRaw(string(raw))},
				fmt.Errorf("provider: server error: %s (%w)", truncate(cr.Error.Message, 512), errTransientServer)
		}
		if len(cr.Choices) == 0 {
			if text, ok := kernel.ExtractReadableText(string(raw)); ok {
				return ConvResult{Text: text, Model: cr.Model, Raw: capRaw(string(raw)),
					Degraded: true, DegradeNote: "response had no choices; readable body extracted"}, nil
			}
			return ConvResult{Raw: capRaw(string(raw))},
				fmt.Errorf("provider: response has no choices (%w)", errEmptyContent)
		}
		choice := cr.Choices[0]
		text, hasText := decodeContentText(choice.Message.Content)
		res := ConvResult{Text: text, Reasoning: choice.Message.ReasoningContent,
			FinishReason: choice.FinishReason, Model: cr.Model, Raw: capRaw(string(raw))}
		asm := &toolCallAssembler{}
		for _, tc := range choice.Message.ToolCalls {
			asm.add(tc)
		}
		res.ToolCalls = asm.calls()
		if res.Reasoning != "" {
			opts.emit(ConvEvent{Type: "reasoning_delta", Phase: "thinking",
				Delta: res.Reasoning, ReasoningChars: len([]rune(res.Reasoning))})
		}
		for _, tc := range res.ToolCalls {
			// Tool activity only: name, never arguments.
			opts.emit(ConvEvent{Type: "tool_call", Phase: "tool_call", ToolName: tc.Name})
		}
		if text != "" {
			opts.emit(ConvEvent{Type: "text_delta", Phase: "answering",
				Delta: text, TextChars: len([]rune(text))})
		}
		if cr.Usage != nil {
			res.PromptTokens, res.CompletionTokens = cr.Usage.PromptTokens, cr.Usage.CompletionTokens
		}
		if !hasText && len(res.ToolCalls) == 0 {
			return res, fmt.Errorf("provider: empty message content (%w)", errEmptyContent)
		}
		return res, nil
	}
	var out, reasoning strings.Builder
	var usage *usageT
	finish, model := "", ""
	sawDone := false
	asm := &toolCallAssembler{}
	malformed := 0
	rawExcerpt := ""
	sc := bufio.NewScanner(br)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			sawDone = true
			break
		}
		var chunk struct {
			Model   string `json:"model"`
			Choices []struct {
				Delta struct {
					Content          json.RawMessage `json:"content"`
					ReasoningContent string          `json:"reasoning_content"`
					ToolCalls        []toolCallDelta `json:"tool_calls"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
			Usage *usageT `json:"usage"`
		}
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			// Keep-alive / partial frames exist, but a chunk
			// that does not decode is recorded, not silently
			// dropped: counted, first excerpt kept, and the
			// result is marked degraded (or errors explicitly
			// when nothing readable arrived at all).
			malformed++
			if rawExcerpt == "" {
				rawExcerpt = capRaw(payload)
			}
			continue
		}
		if chunk.Model != "" {
			model = chunk.Model
		}
		if chunk.Usage != nil {
			usage = chunk.Usage
		}
		if chunk.Error != nil && chunk.Error.Message != "" {
			return ConvResult{Text: out.String(), Reasoning: reasoning.String(),
					ToolCalls: asm.calls(), FinishReason: finish, Model: model,
					Raw: rawExcerpt},
				fmt.Errorf("provider: server error: %s (%w)", truncate(chunk.Error.Message, 512), errTransientServer)
		}
		for _, ch := range chunk.Choices {
			if ch.FinishReason != "" {
				finish = ch.FinishReason
			}
			if ch.Delta.ReasoningContent != "" && reasoning.Len() < maxStreamBytes {
				reasoning.WriteString(ch.Delta.ReasoningContent)
				opts.emit(ConvEvent{Type: "reasoning_delta", Phase: "thinking",
					Delta:          ch.Delta.ReasoningContent,
					ReasoningChars: len([]rune(reasoning.String()))})
			}
			for _, tc := range ch.Delta.ToolCalls {
				asm.add(tc)
				// Activity only: the assembled name so far,
				// never the argument fragments.
				name := ""
				if cur := asm.byIndex[tc.Index]; cur != nil {
					name = cur.Name
				}
				opts.emit(ConvEvent{Type: "tool_call", Phase: "tool_call",
					ToolName:       name,
					ReasoningChars: len([]rune(reasoning.String())),
					TextChars:      len([]rune(out.String()))})
			}
			if len(ch.Delta.Content) == 0 || string(ch.Delta.Content) == "null" {
				continue
			}
			part, ok := decodeContentText(ch.Delta.Content)
			if !ok {
				malformed++
				if rawExcerpt == "" {
					rawExcerpt = capRaw(string(ch.Delta.Content))
				}
				continue
			}
			if out.Len()+len(part) > maxStreamBytes {
				return ConvResult{Text: out.String(), Reasoning: reasoning.String(),
						ToolCalls: asm.calls(), FinishReason: finish, Model: model},
					errors.New("provider: streamed reply exceeds 64MiB cap")
			}
			out.WriteString(part)
			if part != "" {
				opts.emit(ConvEvent{Type: "text_delta", Phase: "answering",
					Delta: part, TextChars: len([]rune(out.String())),
					ReasoningChars: len([]rune(reasoning.String()))})
			}
		}
	}
	res := ConvResult{Text: out.String(), Reasoning: reasoning.String(),
		ToolCalls: asm.calls(), FinishReason: finish, Model: model, Raw: rawExcerpt}
	if usage != nil {
		res.PromptTokens, res.CompletionTokens = usage.PromptTokens, usage.CompletionTokens
	}
	if malformed > 0 {
		res.Degraded = true
		res.DegradeNote = fmt.Sprintf("streamed response had %d malformed fragments; skipped, raw fragments recorded", malformed)
	}
	if err := sc.Err(); err != nil {
		return res, fmt.Errorf("provider: read stream: %w (%w)", err, errStreamInterrupted)
	}
	if !sawDone && finish == "" {
		// Clean EOF, no [DONE]/finish_reason: truncated reply,
		// not a complete one (R04-07). Partial text/reasoning
		// ride along; ChatConversation retries, then keeps the
		// longest partial with an interruption note.
		return res, fmt.Errorf("provider: stream ended without [DONE]/finish_reason (%w)", errStreamInterrupted)
	}
	if out.Len() == 0 && len(res.ToolCalls) == 0 {
		if malformed > 0 {
			// Nothing readable and the stream was malformed:
			// explicit error with the raw record, not a
			// silent empty reply.
			return res, fmt.Errorf("provider: malformed stream (%d bad chunks), no readable content (%w)",
				malformed, errTransientServer)
		}
		return res, fmt.Errorf("provider: empty message content (reasoning may have consumed the whole budget; max_output_tokens=0 means unlimited) (%w)", errEmptyContent)
	}
	return res, nil
}
