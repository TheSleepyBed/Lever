// Package provider is the P0 single-model client: an OpenAI-compatible
// chat-completions client for a local model server (llama.cpp / Ollama /
// vLLM style endpoints), plus capability probing.
//
// Scheme references: section 3.1 (one serial model, disposable per-node
// request context), 3.4 (cancellation must propagate into the HTTP
// request), 16.2 (provider capability probing is P0; unsupported metrics
// are reported as "unknown", never faked; KV cleanup is the provider's
// business and is not promised here).
//
// Transient failures (connection resets, 429/5xx incl. tunnel
// 524/530, cut streams, empty content) are retried inside the client
// — see retry.go — because a local endpoint behind a tunnel drops
// requests routinely and every caller wanted the same policy.
// Prompt/response content is never logged (only lengths, status and
// timing), because node inputs may contain private material.
package provider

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
	"sync/atomic"
	"time"

	"lever/internal/infrastructure/env"
	"lever/internal/observability/obs"
)

// Client talks to one OpenAI-compatible endpoint. It is safe for
// concurrent use, although P0 dispatches LLM nodes serially. Settings
// are held in an atomic pointer and can be hot-swapped via Update
// (Web UI model settings take effect immediately, no restart).
type Client struct {
	cfg     atomic.Pointer[Settings]
	log     obs.Logger
	metrics *obs.Metrics
	http    *http.Client
}

// Settings returns a copy of the current settings snapshot.
func (c *Client) Settings() Settings {
	if p := c.cfg.Load(); p != nil {
		return *p
	}
	return Settings{Temperature: -1}
}

// Update atomically replaces the settings. In-flight requests keep
// the snapshot they started with; the next request uses the new one.
func (c *Client) Update(s Settings) {
	s.Normalize()
	c.cfg.Store(&s)
}

// New builds a Client. baseURL is the API root (usually ending in /v1);
// a trailing slash is trimmed, and if the caller already passed the full
// .../chat/completions URL it is normalised back to the root so Probe's
// /models also works. timeout is the idle timeout (silence bound, not
// a total deadline — see retry.go); timeout <= 0 means no idle limit
// (the caller's ctx still applies). log and m may be nil.
func New(baseURL, model string, timeout time.Duration, log obs.Logger, m *obs.Metrics) *Client {
	return NewWithSettings(Settings{
		BaseURL: baseURL, Model: model,
		APIKey:           env.Get(env.OpenAIAPIKey),
		Temperature:      -1,
		RequestTimeoutMs: int(timeout / time.Millisecond),
	}, log, m)
}

// NewWithSettings builds a Client from full Settings.
func NewWithSettings(s Settings, log obs.Logger, m *obs.Metrics) *Client {
	c := &Client{
		log:     log,
		metrics: m,
		// No http.Client.Timeout: deadlines are per-request via ctx so
		// that caller cancellation and the configured timeout compose,
		// and errors.Is(err, context.DeadlineExceeded) stays meaningful.
		http: &http.Client{},
	}
	c.Update(s)
	return c
}

// Model returns the configured model name.
func (c *Client) Model() string { return c.Settings().Model }

// BaseURL returns the normalised API root.
func (c *Client) BaseURL() string { return c.Settings().BaseURL }

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model         string         `json:"model"`
	Messages      []chatMessage  `json:"messages"`
	MaxTokens     int            `json:"max_tokens,omitempty"`
	Temperature   *float64       `json:"temperature,omitempty"`
	Stream        bool           `json:"stream"`
	StreamOptions *streamOptions `json:"stream_options,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// contentPart covers servers that return message content as an array of
// parts instead of a plain string.
type contentPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	} `json:"error"`
}

const maxResponseBytes = 8 << 20 // a node reply is small; cap runaway bodies

// Chat sends one system+user exchange and returns the assistant text.
// maxOut > 0 is forwarded as max_tokens; maxOut <= 0 (the default)
// omits max_tokens entirely so reasoning + answer run until the work
// is done. Requests always stream (SSE): a long generation keeps
// bytes flowing, so a Cloudflare-fronted endpoint does not 524 on a
// silent non-streaming request. The request honours ctx cancellation
// and the configured idle timeout (RequestTimeoutMs bounds silence,
// not total generation time; see retry.go); the returned error wraps
// context.Canceled / context.DeadlineExceeded in those cases so
// callers can tell "aborted, confirmed" apart from a transport
// failure. Transient failures are retried up to maxChatAttempts
// attempts; an empty reply (reasoning ate the budget) retries with
// thinking switched off via /no_think. Latency and outcome are
// recorded in metrics.
func (c *Client) Chat(ctx context.Context, system, user string, maxOut int) (string, error) {
	model := c.Settings().Model
	start := time.Now()
	var text string
	var usage *usageT
	var err error
	noThink := false
	attempts := 0
	best := ""
	for attempt := 1; ; attempt++ {
		attempts = attempt
		text, usage, err = c.chatAttempt(ctx, system, user, maxOut, noThink)
		if len(text) > len(best) {
			best = text
		}
		if err == nil {
			break
		}
		if isEmptyContent(err) {
			noThink = true
		}
		if attempt >= maxChatAttempts || !isRetryableErr(err) || ctx.Err() != nil {
			break
		}
		if !sleepBackoff(ctx, attempt) {
			err = fmt.Errorf("provider: %w", ctx.Err())
			break
		}
	}
	if err != nil && text == "" {
		text = best // longest partial from any attempt
	}
	elapsed := time.Since(start)

	result := "ok"
	if err != nil {
		result = "error"
		switch {
		case errors.Is(err, context.Canceled):
			result = "cancelled"
		case errors.Is(err, context.DeadlineExceeded):
			result = "timeout"
		}
	}
	if c.metrics != nil {
		labels := map[string]string{"model": model, "result": result}
		c.metrics.Inc("provider_chat_requests_total", labels)
		c.metrics.Observe("provider_chat_latency_ms", float64(elapsed.Milliseconds()), labels)
		if usage != nil {
			c.metrics.Observe("provider_prompt_tokens", float64(usage.PromptTokens), map[string]string{"model": model})
			c.metrics.Observe("provider_completion_tokens", float64(usage.CompletionTokens), map[string]string{"model": model})
		}
	}
	if c.log != nil {
		kv := []any{"model", model, "result", result, "attempts", attempts,
			"latency_ms", elapsed.Milliseconds(),
			"system_chars", len(system), "user_chars", len(user), "reply_chars", len(text)}
		if err != nil {
			c.log.Warn("provider_chat_failed", append(kv, "error", err.Error())...)
		} else {
			c.log.Info("provider_chat", kv...)
		}
	}
	return text, err
}

// chatAttempt is one Chat attempt. noThink appends the /no_think
// soft switch (used when a previous attempt came back empty because
// reasoning consumed the whole budget).
func (c *Client) chatAttempt(ctx context.Context, system, user string, maxOut int, noThink bool) (string, *usageT, error) {
	s := c.Settings()
	if s.BaseURL == "" {
		return "", nil, errors.New("provider: base URL not configured")
	}
	if s.Model == "" {
		return "", nil, errors.New("provider: model not configured")
	}
	if noThink && !strings.Contains(user, "/no_think") {
		user += " /no_think"
	}
	msgs := make([]chatMessage, 0, 2)
	if strings.TrimSpace(system) != "" {
		msgs = append(msgs, chatMessage{Role: "system", Content: system})
	}
	msgs = append(msgs, chatMessage{Role: "user", Content: user})
	reqBody := chatRequest{Model: s.Model, Messages: msgs, MaxTokens: maxOut, Stream: true,
		StreamOptions: &streamOptions{IncludeUsage: true}}
	if s.Temperature >= 0 {
		t := s.Temperature
		reqBody.Temperature = &t
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return "", nil, fmt.Errorf("provider: encode request: %w", err)
	}

	// Idle timeout, not a total deadline: silence longer than
	// RequestTimeoutMs (waiting for headers, or a stalled stream)
	// aborts; a reply that keeps streaming runs as long as it needs.
	guard, reqCtx := newIdleGuard(ctx, s.Timeout())
	defer guard.stop()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, s.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", nil, fmt.Errorf("provider: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if s.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+s.APIKey)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return "", nil, guard.wrapTransportErr(err)
	}
	defer resp.Body.Close()
	guard.touch() // headers arrived; the idle clock now watches the body
	bodyReader := idleReader{r: resp.Body, g: guard}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(bodyReader, 64<<10))
		return "", nil, &httpStatusError{resp.StatusCode,
			truncate(strings.TrimSpace(string(raw)), 512)}
	}
	text, usage, finish, err := readChatStream(bodyReader)
	if err != nil {
		// Keep the partial text: Chat returns it alongside the
		// error after retries so callers can show/save what the
		// model already produced instead of discarding it.
		return text, usage, guard.wrapErr(err)
	}
	if finish == "length" && c.log != nil {
		c.log.Warn("provider_chat_truncated", "model", s.Model, "reply_chars", len(text))
	}
	return text, usage, nil
}

type usageT = struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// readChatStream consumes an SSE chat-completions stream, joining
// delta.content (reasoning_content is thinking, not the answer, and
// is dropped). Servers that ignore stream=true and return one JSON
// body are handled too. Total content is capped at maxStreamBytes so
// a runaway generation cannot exhaust memory; the cap is far above
// any real node reply.
const maxStreamBytes = 64 << 20

func readChatStream(body io.Reader) (string, *usageT, string, error) {
	br := bufio.NewReaderSize(body, 64<<10)
	// Peek: SSE starts with "data:" (or a comment ":"); plain JSON
	// starts with "{". Some servers send leading whitespace.
	peek, _ := br.Peek(1)
	if len(peek) == 1 && peek[0] == '{' {
		raw, err := io.ReadAll(io.LimitReader(br, maxStreamBytes))
		if err != nil {
			return "", nil, "", fmt.Errorf("provider: read response: %w (%w)", err, errStreamInterrupted)
		}
		var cr chatResponse
		if err := json.Unmarshal(raw, &cr); err != nil {
			return "", nil, "", fmt.Errorf("provider: decode response: %w (%w)", err, errTransientServer)
		}
		if cr.Error != nil && cr.Error.Message != "" {
			return "", cr.Usage, "", fmt.Errorf("provider: server error: %s (%w)", truncate(cr.Error.Message, 512), errTransientServer)
		}
		if len(cr.Choices) == 0 {
			return "", cr.Usage, "", fmt.Errorf("provider: response has no choices (%w)", errEmptyContent)
		}
		text, err := decodeContent(cr.Choices[0].Message.Content)
		return text, cr.Usage, cr.Choices[0].FinishReason, err
	}
	var out strings.Builder
	var usage *usageT
	finish := ""
	sawDone := false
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
			Choices []struct {
				Delta struct {
					Content json.RawMessage `json:"content"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Usage *usageT `json:"usage"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			continue // keep-alive / partial frames from some servers
		}
		if chunk.Error != nil && chunk.Error.Message != "" {
			return out.String(), usage, finish, fmt.Errorf("provider: server error: %s (%w)", truncate(chunk.Error.Message, 512), errTransientServer)
		}
		if chunk.Usage != nil {
			usage = chunk.Usage
		}
		for _, ch := range chunk.Choices {
			if ch.FinishReason != "" {
				finish = ch.FinishReason
			}
			if len(ch.Delta.Content) == 0 || string(ch.Delta.Content) == "null" {
				continue
			}
			part, err := decodeContent(ch.Delta.Content)
			if err != nil {
				continue
			}
			if out.Len()+len(part) > maxStreamBytes {
				return out.String(), usage, finish, errors.New("provider: streamed reply exceeds 64MiB cap")
			}
			out.WriteString(part)
		}
	}
	if err := sc.Err(); err != nil {
		return out.String(), usage, finish, fmt.Errorf("provider: read stream: %w (%w)", err, errStreamInterrupted)
	}
	if !sawDone && finish == "" {
		// Clean EOF with neither [DONE] nor finish_reason: the
		// connection closed mid-generation (tunnel/proxy cut).
		// Treating the partial text as a complete reply would
		// feed a truncated conclusion downstream (R04-07);
		// surface it as interrupted (retryable) with the
		// partial preserved for the caller.
		return out.String(), usage, finish, fmt.Errorf("provider: stream ended without [DONE]/finish_reason (%w)", errStreamInterrupted)
	}
	if out.Len() == 0 {
		return "", usage, finish, fmt.Errorf("provider: empty message content (reasoning may have consumed the whole budget; max_output_tokens=0 means unlimited) (%w)", errEmptyContent)
	}
	return out.String(), usage, finish, nil
}

func decodeContent(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", fmt.Errorf("provider: empty message content (%w)", errEmptyContent)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if s == "" {
			return "", fmt.Errorf("provider: empty message content (%w)", errEmptyContent)
		}
		return s, nil
	}
	var parts []contentPart
	if err := json.Unmarshal(raw, &parts); err == nil {
		var b strings.Builder
		for _, p := range parts {
			b.WriteString(p.Text)
		}
		if b.Len() > 0 {
			return b.String(), nil
		}
		return "", fmt.Errorf("provider: empty message content (%w)", errEmptyContent)
	}
	return "", fmt.Errorf("provider: unsupported message content shape: %s", truncate(string(raw), 200))
}

// Probe checks reachability via GET /models and reports what P0 can and
// cannot know about the server (scheme 16.2: capability probing is P0,
// unsupported indicators are voided as "unknown", not faked). It never
// returns an error; failures are reported in the map so the diagnostics
// UI can render them.
//
// Keys: reachable (bool), models ([]string of ids, possibly empty),
// model (configured name), model_available (bool, only meaningful when
// models is non-empty), latency_ms (int64), constrained_decoding
// ("unknown" — /models cannot tell us; a real schema-constrained call
// would be needed), kv_cleanup ("unknown" — no portable endpoint proves
// KV release after cancel; the scheduler waits for request abort
// confirmation instead), error (string, only when unreachable).
func (c *Client) Probe(ctx context.Context) map[string]any {
	s := c.Settings()
	out := map[string]any{
		"reachable":            false,
		"models":               []string{},
		"model":                s.Model,
		"model_available":      false,
		"constrained_decoding": "unknown",
		"kv_cleanup":           "unknown",
	}
	if s.BaseURL == "" {
		out["error"] = "base URL not configured"
		return out
	}
	probeTimeout := 10 * time.Second
	if s.Timeout() > 0 && s.Timeout() < probeTimeout {
		probeTimeout = s.Timeout()
	}
	reqCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, s.BaseURL+"/models", nil)
	if err != nil {
		out["error"] = err.Error()
		return out
	}
	if s.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+s.APIKey)
	}
	start := time.Now()
	resp, err := c.http.Do(req)
	out["latency_ms"] = time.Since(start).Milliseconds()
	if err != nil {
		out["error"] = wrapCtxErr(reqCtx, err).Error()
		if c.metrics != nil {
			c.metrics.Inc("provider_probe_total", map[string]string{"result": "unreachable"})
		}
		return out
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		out["error"] = err.Error()
		return out
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		out["error"] = fmt.Sprintf("GET /models HTTP %d: %s", resp.StatusCode, truncate(strings.TrimSpace(string(raw)), 256))
		if c.metrics != nil {
			c.metrics.Inc("provider_probe_total", map[string]string{"result": "error"})
		}
		return out
	}
	var mr struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	models := []string{}
	if err := json.Unmarshal(raw, &mr); err == nil {
		for _, d := range mr.Data {
			if d.ID != "" {
				models = append(models, d.ID)
				if d.ID == s.Model {
					out["model_available"] = true
				}
			}
		}
	}
	out["reachable"] = true
	out["models"] = models
	if c.metrics != nil {
		c.metrics.Inc("provider_probe_total", map[string]string{"result": "ok"})
	}
	if c.log != nil {
		c.log.Info("provider_probe", "reachable", true, "models", len(models), "latency_ms", out["latency_ms"])
	}
	return out
}

// wrapCtxErr makes context cancellation/timeout recognisable via
// errors.Is even though net/http wraps it in *url.Error.
func wrapCtxErr(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("provider: %w", ctxErr)
	}
	return fmt.Errorf("provider: %w", err)
}

func truncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}
