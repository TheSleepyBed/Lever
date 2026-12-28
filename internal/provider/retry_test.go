package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// shrinkBackoffs makes retry tests fast; production backoff values
// are asserted in TestRetryBackoffDefaults.
func shrinkBackoffs(t *testing.T) {
	t.Helper()
	old := retryBackoffs
	retryBackoffs = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { retryBackoffs = old })
}

func TestRetryBackoffDefaults(t *testing.T) {
	if len(retryBackoffs) != 2 ||
		retryBackoffs[0] != 600*time.Millisecond ||
		retryBackoffs[1] != 1800*time.Millisecond {
		t.Fatalf("retryBackoffs = %v, want [600ms 1.8s]", retryBackoffs)
	}
}

func TestIsRetryableErrClassification(t *testing.T) {
	for _, code := range []int{408, 409, 425, 429, 500, 502, 503, 524, 530} {
		if !isRetryableErr(&httpStatusError{code, "x"}) {
			t.Fatalf("HTTP %d must be retryable", code)
		}
	}
	for _, code := range []int{400, 401, 403, 404, 413, 422} {
		if isRetryableErr(&httpStatusError{code, "x"}) {
			t.Fatalf("HTTP %d must not be retryable", code)
		}
	}
	if !isRetryableErr(fmt.Errorf("provider: %w", io.ErrUnexpectedEOF)) {
		t.Fatal("unexpected EOF must be retryable")
	}
	if isRetryableErr(fmt.Errorf("provider: %w", context.Canceled)) ||
		isRetryableErr(fmt.Errorf("provider: %w", context.DeadlineExceeded)) {
		t.Fatal("ctx cancel/deadline must not be retryable")
	}
	if !IsContextTooLong(&httpStatusError{400,
		`{"error":{"message":"maximum context length exceeded"}}`}) {
		t.Fatal("context-length 400 must be detected")
	}
	if IsContextTooLong(&httpStatusError{400, `{"error":{"message":"unknown field"}}`}) {
		t.Fatal("plain 400 must not look like context overflow")
	}
	if isRetryableErr(&httpStatusError{503, "context length exceeded"}) {
		t.Fatal("context overflow must not transient-retry the identical prompt")
	}
}

// cutStream writes one SSE chunk carrying partial text, then drops
// the connection mid-body (no terminating chunk), like a tunnel or
// proxy cutting a long generation.
func cutStream(t *testing.T, w http.ResponseWriter, partial string) {
	t.Helper()
	hj, ok := w.(http.Hijacker)
	if !ok {
		t.Error("ResponseWriter is not a Hijacker")
		return
	}
	conn, buf, err := hj.Hijack()
	if err != nil {
		t.Error(err)
		return
	}
	defer conn.Close()
	data := "data: {\"choices\":[{\"delta\":{\"content\":\"" + partial + "\"}}]}\n\n"
	_, _ = fmt.Fprintf(buf, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n"+
		"Transfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n", len(data), data)
	_ = buf.Flush()
	// Close without the terminating 0-chunk: client sees a cut stream.
}

func sseOK(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"" + text +
		"\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
}

func TestChatRetries503ThenSuccess(t *testing.T) {
	shrinkBackoffs(t)
	for _, code := range []int{503, 524, 429} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			var calls atomic.Int32
			mock := newMock(t, func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) < 3 {
					http.Error(w, `{"error":{"message":"upstream down"}}`, code)
					return
				}
				okChat(w, r)
			})
			c := New(mock.URL+"/v1", "qwen3-4b", 5*time.Second, nil, nil)
			text, err := c.Chat(context.Background(), "", "hi", 100)
			if err != nil || text != `{"status":"ok"}` || calls.Load() != 3 {
				t.Fatalf("code %d: text=%q err=%v calls=%d", code, text, err, calls.Load())
			}
		})
	}
}

func TestChatConversationStreamInterruptedThenSuccess(t *testing.T) {
	shrinkBackoffs(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			cutStream(t, w, "写到一半")
			return
		}
		sseOK(w, "完整回复")
	}))
	defer srv.Close()
	c := NewWithSettings(Settings{BaseURL: srv.URL + "/v1", Model: "m", Temperature: -1}, nil, nil)
	res, err := c.ChatConversation(context.Background(), "",
		[]ConvMessage{{Role: "user", Content: "hi"}}, ConvOptions{Thinking: "medium"})
	if err != nil || res.Text != "完整回复" || calls.Load() != 2 {
		t.Fatalf("res=%+v err=%v calls=%d", res, err, calls.Load())
	}
}

func TestChatConversationPartialTextOnFinalFailure(t *testing.T) {
	shrinkBackoffs(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		cutStream(t, w, "已经说出的部分")
	}))
	defer srv.Close()
	c := NewWithSettings(Settings{BaseURL: srv.URL + "/v1", Model: "m", Temperature: -1}, nil, nil)
	res, err := c.ChatConversation(context.Background(), "",
		[]ConvMessage{{Role: "user", Content: "hi"}}, ConvOptions{Thinking: "medium"})
	if err != nil {
		t.Fatalf("partial text must not surface as error: %v", err)
	}
	if calls.Load() != maxChatAttempts {
		t.Fatalf("calls=%d, want %d attempts", calls.Load(), maxChatAttempts)
	}
	if !strings.Contains(res.Text, "已经说出的部分") ||
		!strings.Contains(res.Text, "回复中断") {
		t.Fatalf("res.Text = %q, want partial + interruption note", res.Text)
	}
}

func TestChatConversationEmptyContentRetriesThinkingOff(t *testing.T) {
	shrinkBackoffs(t)
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "text/event-stream")
		if len(bodies) == 1 {
			// Reasoning ate the whole budget: no content at all.
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"想了很久\"}}]}\n\n" +
				"data: [DONE]\n\n"))
			return
		}
		sseOK(w, "直接给结论")
	}))
	defer srv.Close()
	c := NewWithSettings(Settings{BaseURL: srv.URL + "/v1", Model: "m", Temperature: -1}, nil, nil)
	res, err := c.ChatConversation(context.Background(), "",
		[]ConvMessage{{Role: "user", Content: "hi"}}, ConvOptions{Thinking: "high"})
	if err != nil || res.Text != "直接给结论" || len(bodies) != 2 {
		t.Fatalf("res=%+v err=%v calls=%d", res, err, len(bodies))
	}
	kwargs, _ := bodies[1]["chat_template_kwargs"].(map[string]any)
	if kwargs["enable_thinking"] != false {
		t.Fatalf("empty-content retry must disable thinking: %v", kwargs)
	}
	msgs, _ := bodies[1]["messages"].([]any)
	last, _ := msgs[len(msgs)-1].(map[string]any)["content"].(string)
	if !strings.Contains(last, "/no_think") {
		t.Fatalf("empty-content retry must append /no_think, got %q", last)
	}
}

func TestChatEmptyContentRetriesNoThink(t *testing.T) {
	shrinkBackoffs(t)
	var users []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		users = append(users, body.Messages[len(body.Messages)-1].Content)
		w.Header().Set("Content-Type", "application/json")
		if len(users) == 1 {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":""}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer srv.Close()
	c := New(srv.URL+"/v1", "m", 5*time.Second, nil, nil)
	text, err := c.Chat(context.Background(), "", "hi", 0)
	if err != nil || text != "ok" || len(users) != 2 {
		t.Fatalf("text=%q err=%v calls=%d", text, err, len(users))
	}
	if !strings.Contains(users[1], "/no_think") {
		t.Fatalf("empty-content retry must append /no_think, got %q", users[1])
	}
}

func TestChatNoRetryOn400(t *testing.T) {
	shrinkBackoffs(t)
	var calls atomic.Int32
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, `{"error":{"message":"bad request"}}`, http.StatusBadRequest)
	})
	c := New(mock.URL+"/v1", "m", 5*time.Second, nil, nil)
	if _, err := c.Chat(context.Background(), "", "hi", 100); err == nil {
		t.Fatal("400 must error")
	}
	if calls.Load() != 1 {
		t.Fatalf("400 must not retry, calls=%d", calls.Load())
	}
}

func TestChatConversationContextTooLong400NoPlainRetry(t *testing.T) {
	shrinkBackoffs(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"This model's maximum context length is 8192 tokens"}}`))
	}))
	defer srv.Close()
	c := NewWithSettings(Settings{BaseURL: srv.URL + "/v1", Model: "m", Temperature: -1}, nil, nil)
	_, err := c.ChatConversation(context.Background(), "",
		[]ConvMessage{{Role: "user", Content: "hi"}}, ConvOptions{Thinking: "high"})
	if err == nil || !IsContextTooLong(err) {
		t.Fatalf("err=%v, want context-too-long", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("context-too-long 400 must not plain-retry, calls=%d", calls.Load())
	}
}

// The idle timeout bounds silence, not total time: a stream that
// keeps producing bytes for far longer than RequestTimeoutMs must
// complete.
func TestIdleTimeoutDoesNotKillLongStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		for i := 0; i < 8; i++ {
			_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"%d\"}}]}\n\n", i)
			if fl != nil {
				fl.Flush()
			}
			time.Sleep(45 * time.Millisecond) // total ~360ms >> idle 150ms
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()
	c := New(srv.URL+"/v1", "m", 150*time.Millisecond, nil, nil)
	start := time.Now()
	text, err := c.Chat(context.Background(), "", "hi", 0)
	if err != nil || text != "01234567" {
		t.Fatalf("long stream killed: text=%q err=%v", text, err)
	}
	if elapsed := time.Since(start); elapsed < 300*time.Millisecond {
		t.Fatalf("stream finished suspiciously fast (%v); test not exercising idle", elapsed)
	}
}

// ...but a stream that goes silent past the idle bound still times
// out as context.DeadlineExceeded, without retrying.
func TestIdleTimeoutStalledStream(t *testing.T) {
	shrinkBackoffs(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"))
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	c := New(srv.URL+"/v1", "m", 100*time.Millisecond, nil, nil)
	start := time.Now()
	_, err := c.Chat(context.Background(), "", "hi", 0)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err=%v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("idle timeout took %v", elapsed)
	}
	if calls.Load() != 1 {
		t.Fatalf("idle timeout must not retry, calls=%d", calls.Load())
	}
}
