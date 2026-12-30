package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"lever/internal/observability/obs"
)

// mockServer is an OpenAI-compatible stand-in: /v1/chat/completions and
// /v1/models, with a hook to customise the chat handler per test.
type mockServer struct {
	*httptest.Server
	mu       sync.Mutex
	lastBody map[string]any
	lastAuth string
}

func newMock(t *testing.T, chat http.HandlerFunc) *mockServer {
	t.Helper()
	m := &mockServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		m.mu.Lock()
		_ = json.Unmarshal(raw, &m.lastBody)
		m.lastAuth = r.Header.Get("Authorization")
		m.mu.Unlock()
		// Rewind for handlers that want the body.
		r.Body = io.NopCloser(strings.NewReader(string(raw)))
		chat(w, r)
	})
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"qwen3-4b"},{"id":"other-model"}]}`))
	})
	m.Server = httptest.NewServer(mux)
	t.Cleanup(m.Close)
	return m
}

func okChat(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{
		"id":"chatcmpl-1","object":"chat.completion","model":"qwen3-4b",
		"choices":[{"index":0,"message":{"role":"assistant","content":"{\"status\":\"ok\"}"},"finish_reason":"stop"}],
		"usage":{"prompt_tokens":42,"completion_tokens":7,"total_tokens":49}
	}`))
}

func TestChatSuccess(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "test-key")
	mock := newMock(t, okChat)
	metrics := obs.NewMetrics()
	c := New(mock.URL+"/v1/", "qwen3-4b", 5*time.Second, nil, metrics)

	text, err := c.Chat(context.Background(), "you are a node", "do the thing", 2000)
	if err != nil {
		t.Fatal(err)
	}
	if text != `{"status":"ok"}` {
		t.Fatalf("text = %q", text)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if mock.lastBody["model"] != "qwen3-4b" {
		t.Fatalf("request model = %v", mock.lastBody["model"])
	}
	if mock.lastBody["max_tokens"] != float64(2000) {
		t.Fatalf("request max_tokens = %v", mock.lastBody["max_tokens"])
	}
	if mock.lastBody["stream"] != true {
		t.Fatalf("request stream = %v", mock.lastBody["stream"])
	}
	msgs, _ := mock.lastBody["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages = %v, want system+user", mock.lastBody["messages"])
	}
	if mock.lastAuth != "Bearer test-key" {
		t.Fatalf("Authorization = %q", mock.lastAuth)
	}
	snap := metrics.Snapshot()
	if snap["counters"] == nil || snap["histograms"] == nil {
		t.Fatalf("metrics snapshot missing counters/histograms: %v", snap)
	}
}

func TestChatContentPartsAndFullURLBase(t *testing.T) {
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":[{"type":"text","text":"hello "},{"type":"text","text":"world"}]},"finish_reason":"stop"}]}`))
	})
	// Passing the full endpoint URL must normalise to the API root.
	c := New(mock.URL+"/v1/chat/completions", "qwen3-4b", 5*time.Second, nil, nil)
	text, err := c.Chat(context.Background(), "", "hi", 0)
	if err != nil {
		t.Fatal(err)
	}
	if text != "hello world" {
		t.Fatalf("text = %q", text)
	}
	if c.BaseURL() != mock.URL+"/v1" {
		t.Fatalf("BaseURL = %q", c.BaseURL())
	}
}

func TestChatHTTPError(t *testing.T) {
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"message":"model loading"}}`, http.StatusServiceUnavailable)
	})
	c := New(mock.URL+"/v1", "qwen3-4b", 5*time.Second, nil, nil)
	_, err := c.Chat(context.Background(), "", "hi", 100)
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("err = %v, want HTTP 503 mention", err)
	}
}

func TestChatContextCancel(t *testing.T) {
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done() // block until the client goes away
	})
	c := New(mock.URL+"/v1", "qwen3-4b", 30*time.Second, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	_, err := c.Chat(ctx, "", "hi", 100)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("cancel took %v", elapsed)
	}
}

func TestChatClientTimeout(t *testing.T) {
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
			okChat(w, r)
		case <-r.Context().Done():
		}
	})
	c := New(mock.URL+"/v1", "qwen3-4b", 60*time.Millisecond, nil, nil)
	_, err := c.Chat(context.Background(), "", "hi", 100)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
}

func TestProbe(t *testing.T) {
	mock := newMock(t, okChat)
	c := New(mock.URL+"/v1", "qwen3-4b", 5*time.Second, nil, obs.NewMetrics())
	out := c.Probe(context.Background())
	if out["reachable"] != true {
		t.Fatalf("probe = %v", out)
	}
	models, _ := out["models"].([]string)
	if len(models) != 2 || models[0] != "qwen3-4b" {
		t.Fatalf("models = %v", out["models"])
	}
	if out["model_available"] != true {
		t.Fatalf("model_available = %v", out["model_available"])
	}
	// Capability honesty (scheme 16.2): never fake these.
	if out["constrained_decoding"] != "unknown" || out["kv_cleanup"] != "unknown" {
		t.Fatalf("capabilities must be unknown: %v", out)
	}
}

func TestProbeUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // nothing listening now
	c := New(url+"/v1", "qwen3-4b", 2*time.Second, nil, nil)
	out := c.Probe(context.Background())
	if out["reachable"] != false {
		t.Fatalf("probe = %v, want unreachable", out)
	}
	if out["error"] == nil || out["error"] == "" {
		t.Fatalf("probe error missing: %v", out)
	}
}

func TestChatUnconfigured(t *testing.T) {
	c := New("", "", time.Second, nil, nil)
	if _, err := c.Chat(context.Background(), "", "hi", 10); err == nil {
		t.Fatal("Chat with no base URL should error")
	}
	out := c.Probe(context.Background())
	if out["reachable"] != false {
		t.Fatalf("probe = %v", out)
	}
}

func TestChatStreamingSSEAndUnlimited(t *testing.T) {
	mock := newMock(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"thinking\",\"content\":\"hel\"}}]}\n\n" +
			"data: {\"choices\":[{\"delta\":{\"content\":\"lo\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":9,\"total_tokens\":12}}\n\n" +
			"data: [DONE]\n\n"))
	})
	c := New(mock.URL+"/v1", "qwen3-4b", 0, nil, nil)
	text, err := c.Chat(context.Background(), "", "hi", 0)
	if err != nil {
		t.Fatal(err)
	}
	if text != "hello" {
		t.Fatalf("text = %q", text)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if _, ok := mock.lastBody["max_tokens"]; ok {
		t.Fatalf("max_tokens must be omitted when unlimited: %v", mock.lastBody)
	}
	if mock.lastBody["stream"] != true {
		t.Fatalf("stream = %v", mock.lastBody["stream"])
	}
}
