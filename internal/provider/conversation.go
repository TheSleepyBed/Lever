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
}

// ConvResult is the assistant reply plus separated reasoning text
// (reasoning_content), when the server exposes it.
type ConvResult struct {
	Text             string
	Reasoning        string
	PromptTokens     int
	CompletionTokens int
	DurationMs       int64
}

var thinkingBudget = map[string]int{
	"low": 1024, "medium": 4096, "high": 16384, "max": 65536,
}

var thinkingInstruction = map[string]string{
	"off":    "不要展开长篇思考，直接给出结论与理由要点。",
	"low":    "思考档位 low：快速想一遍即可，回答简洁，先结论后理由。",
	"medium": "思考档位 medium：想清楚关键取舍再回答，给出理由与备选。",
	"high":   "思考档位 high：深入推演，检查边界情况与反例，再给出结论、理由与风险。",
	"max":    "思考档位 max：不惜篇幅地彻底推演：拆解问题、逐项验证假设、考虑失败模式与回滚，最后给出可执行的拍板建议。",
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
func (c *Client) ChatConversation(ctx context.Context, system string, msgs []ConvMessage, opts ConvOptions) (ConvResult, error) {
	thinking, ok := NormalizeThinking(opts.Thinking)
	if !ok {
		return ConvResult{}, fmt.Errorf("provider: unknown thinking level %q", opts.Thinking)
	}
	start := time.Now()
	res, err := c.chatConversation(ctx, system, msgs, opts, thinking, true)
	if err != nil && isBadRequest(err) {
		// Strict server rejected reasoning fields: retry plain once.
		if res2, err2 := c.chatConversation(ctx, system, msgs, opts, thinking, false); err2 == nil {
			res, err = res2, nil
		}
	}
	if thinking == "off" {
		// Deep-think off means off in the UI too: some servers
		// still stream reasoning_content despite the switches.
		res.Reasoning = ""
	}
	res.DurationMs = time.Since(start).Milliseconds()
	if c.log != nil {
		kv := []any{"model", c.Settings().Model, "thinking", thinking,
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

type httpStatusError struct {
	code int
	body string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("provider: chat completions HTTP %d: %s", e.code, e.body)
}

func isBadRequest(err error) bool {
	var he *httpStatusError
	return errors.As(err, &he) && he.code == http.StatusBadRequest
}

func (c *Client) chatConversation(ctx context.Context, system string, msgs []ConvMessage, opts ConvOptions, thinking string, withThinkingFields bool) (ConvResult, error) {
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
	reqCtx := ctx
	cancel := context.CancelFunc(nil)
	if s.Timeout() > 0 {
		reqCtx, cancel = context.WithTimeout(ctx, s.Timeout())
		defer cancel()
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost,
		s.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return ConvResult{}, fmt.Errorf("provider: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if s.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+s.APIKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return ConvResult{}, wrapCtxErr(reqCtx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return ConvResult{}, &httpStatusError{resp.StatusCode,
			truncate(strings.TrimSpace(string(raw)), 512)}
	}
	res, err := readConvStream(resp.Body)
	if err != nil {
		return res, wrapCtxErr(reqCtx, err)
	}
	return res, nil
}

// readConvStream is readChatStream plus reasoning_content capture.
func readConvStream(body io.Reader) (ConvResult, error) {
	br := bufio.NewReaderSize(body, 64<<10)
	peek, _ := br.Peek(1)
	if len(peek) == 1 && peek[0] == '{' {
		raw, err := io.ReadAll(io.LimitReader(br, maxStreamBytes))
		if err != nil {
			return ConvResult{}, fmt.Errorf("provider: read response: %w", err)
		}
		var cr struct {
			Choices []struct {
				Message struct {
					Content          json.RawMessage `json:"content"`
					ReasoningContent string          `json:"reasoning_content"`
				} `json:"message"`
			} `json:"choices"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
			Usage *usageT `json:"usage"`
		}
		if err := json.Unmarshal(raw, &cr); err != nil {
			return ConvResult{}, fmt.Errorf("provider: decode response: %w", err)
		}
		if cr.Error != nil && cr.Error.Message != "" {
			return ConvResult{}, fmt.Errorf("provider: server error: %s", truncate(cr.Error.Message, 512))
		}
		if len(cr.Choices) == 0 {
			return ConvResult{}, errors.New("provider: response has no choices")
		}
		text, err := decodeContent(cr.Choices[0].Message.Content)
		res := ConvResult{Text: text, Reasoning: cr.Choices[0].Message.ReasoningContent}
		if cr.Usage != nil {
			res.PromptTokens, res.CompletionTokens = cr.Usage.PromptTokens, cr.Usage.CompletionTokens
		}
		return res, err
	}
	var out, reasoning strings.Builder
	var usage *usageT
	sc := bufio.NewScanner(br)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			break
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content          json.RawMessage `json:"content"`
					ReasoningContent string          `json:"reasoning_content"`
				} `json:"delta"`
			} `json:"choices"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
			Usage *usageT `json:"usage"`
		}
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			continue
		}
		if chunk.Usage != nil {
			usage = chunk.Usage
		}
		if chunk.Error != nil && chunk.Error.Message != "" {
			return ConvResult{Text: out.String(), Reasoning: reasoning.String()},
				fmt.Errorf("provider: server error: %s", truncate(chunk.Error.Message, 512))
		}
		for _, ch := range chunk.Choices {
			if reasoning.Len() < maxStreamBytes {
				reasoning.WriteString(ch.Delta.ReasoningContent)
			}
			if len(ch.Delta.Content) == 0 || string(ch.Delta.Content) == "null" {
				continue
			}
			part, err := decodeContent(ch.Delta.Content)
			if err != nil {
				continue
			}
			if out.Len()+len(part) > maxStreamBytes {
				return ConvResult{Text: out.String(), Reasoning: reasoning.String()},
					errors.New("provider: streamed reply exceeds 64MiB cap")
			}
			out.WriteString(part)
		}
	}
	if err := sc.Err(); err != nil {
		return ConvResult{Text: out.String(), Reasoning: reasoning.String()},
			fmt.Errorf("provider: read stream: %w", err)
	}
	if out.Len() == 0 {
		return ConvResult{Reasoning: reasoning.String()},
			errors.New("provider: empty message content (reasoning may have consumed the whole budget; max_output_tokens=0 means unlimited)")
	}
	res := ConvResult{Text: out.String(), Reasoning: reasoning.String()}
	if usage != nil {
		res.PromptTokens, res.CompletionTokens = usage.PromptTokens, usage.CompletionTokens
	}
	return res, nil
}
