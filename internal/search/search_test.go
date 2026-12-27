package search

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func searxServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

func TestOffModeFailsClosed(t *testing.T) {
	c, err := New(Config{Mode: ModeOff})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Search(context.Background(), "hello", Options{})
	var se *Error
	if !errors.As(err, &se) || se.Code != "search_disabled" {
		t.Fatalf("want search_disabled, got %v", err)
	}
}

func TestConfigValidation(t *testing.T) {
	for name, cfg := range map[string]Config{
		"unknown mode":     {Mode: "bing"},
		"vps no url":       {Mode: ModeVPS},
		"vps plaintext":    {Mode: ModeVPS, BaseURL: "http://search.example.com"},
		"embedded creds":   {Mode: ModeVPS, BaseURL: "https://u:p@search.example.com"},
		"local bad scheme": {Mode: ModeLocal, BaseURL: "ftp://127.0.0.1"},
	} {
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: expected construction error", name)
		}
	}
	if _, err := New(Config{Mode: ModeLocal}); err != nil {
		t.Errorf("local default should construct: %v", err)
	}
	if _, err := New(Config{Mode: ModeVPS, BaseURL: "http://127.0.0.1:8888"}); err != nil {
		t.Errorf("vps loopback http (tunnel) should construct: %v", err)
	}
}

func TestSearchDedupTruncateTop8(t *testing.T) {
	var sb strings.Builder
	sb.WriteString(`{"results":[`)
	for i := 0; i < 12; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		// i=1 duplicates i=0 modulo tracking params/fragment.
		u := fmt.Sprintf("https://example.com/page%d", i)
		if i == 1 {
			u = "https://EXAMPLE.com/page0/?utm_source=x#frag"
		}
		fmt.Fprintf(&sb, `{"title":"<b>T%d</b> %s","url":%q,"content":"snippet &amp; %s","engine":"bing"}`,
			i, strings.Repeat("长", 300), u, strings.Repeat("s", 900))
	}
	sb.WriteString(`,{"title":"evil","url":"javascript:alert(1)","content":"x"}]}`)
	body := sb.String()
	srv := searxServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search" || r.URL.Query().Get("format") != "json" {
			t.Errorf("unexpected request %s", r.URL)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer testkey" {
			t.Errorf("auth header = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)
	})
	c, err := New(Config{Mode: ModeVPS, BaseURL: srv.URL, APIKey: "testkey"})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Search(context.Background(), "query", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Results) != 8 {
		t.Fatalf("want Top8, got %d", len(resp.Results))
	}
	if !resp.Untrusted {
		t.Fatal("results must be labelled untrusted")
	}
	for _, r := range resp.Results {
		if strings.Contains(r.Title, "<b>") || len([]rune(r.Title)) > 201 {
			t.Errorf("title not cleaned/truncated: %q", r.Title)
		}
		if len([]rune(r.Snippet)) > 501 {
			t.Errorf("snippet too long: %d runes", len([]rune(r.Snippet)))
		}
		if strings.HasPrefix(r.URL, "javascript:") {
			t.Errorf("non-http result leaked: %s", r.URL)
		}
	}
	if resp.Results[0].URL == resp.Results[1].URL {
		t.Fatal("dedup failed")
	}
	env := resp.Envelope()
	if env.Status != "ok" || env.Data["untrusted"] != true {
		t.Fatalf("envelope wrong: %+v", env)
	}
}

func TestRetryOnceThenSuccess(t *testing.T) {
	var calls atomic.Int32
	srv := searxServer(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, `{"results":[{"title":"a","url":"https://example.com/","content":"c"}]}`)
	})
	c, _ := New(Config{Mode: ModeLocal, BaseURL: srv.URL, Backoff: time.Millisecond})
	resp, err := c.Search(context.Background(), "q", Options{})
	if err != nil || len(resp.Results) != 1 || calls.Load() != 2 {
		t.Fatalf("resp=%+v err=%v calls=%d", resp, err, calls.Load())
	}
}

func TestNoRetryOnAuthFailure(t *testing.T) {
	var calls atomic.Int32
	srv := searxServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	})
	c, _ := New(Config{Mode: ModeLocal, BaseURL: srv.URL, Backoff: time.Millisecond})
	_, err := c.Search(context.Background(), "q", Options{})
	var se *Error
	if !errors.As(err, &se) || se.Code != "search_http_status" || se.StatusCode != 401 {
		t.Fatalf("want structured 401, got %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("401 must not retry, calls=%d", calls.Load())
	}
}

func TestTimeoutStructured(t *testing.T) {
	srv := searxServer(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		fmt.Fprint(w, `{"results":[]}`)
	})
	c, _ := New(Config{Mode: ModeLocal, BaseURL: srv.URL, Timeout: 50 * time.Millisecond, Retries: -1})
	_, err := c.Search(context.Background(), "q", Options{})
	var se *Error
	if !errors.As(err, &se) || se.Code != "search_timeout" || !se.Retryable {
		t.Fatalf("want search_timeout retryable, got %v", err)
	}
}

func TestCircuitBreakerOpensAndHalfOpenRecovers(t *testing.T) {
	var calls atomic.Int32
	var fail atomic.Bool
	fail.Store(true)
	srv := searxServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, `{"results":[]}`)
	})
	now := time.Now()
	c, _ := New(Config{
		Mode: ModeLocal, BaseURL: srv.URL, Retries: -1,
		CircuitFailures: 3, CircuitCooldown: 5 * time.Minute,
		Now: func() time.Time { return now },
	})
	for i := 0; i < 3; i++ {
		if _, err := c.Search(context.Background(), "q", Options{}); err == nil {
			t.Fatal("expected failure")
		}
	}
	if open, _ := c.CircuitOpen(); !open {
		t.Fatal("circuit should be open after 3 failures")
	}
	before := calls.Load()
	_, err := c.Search(context.Background(), "q", Options{})
	var se *Error
	if !errors.As(err, &se) || se.Code != "search_circuit_open" {
		t.Fatalf("want circuit_open, got %v", err)
	}
	if calls.Load() != before {
		t.Fatal("open circuit must not hit the backend (queue must not block)")
	}
	// Cooldown elapses, backend healthy: half-open probe succeeds.
	now = now.Add(6 * time.Minute)
	fail.Store(false)
	if _, err := c.Search(context.Background(), "q", Options{}); err != nil {
		t.Fatalf("half-open probe should succeed: %v", err)
	}
	if open, _ := c.CircuitOpen(); open {
		t.Fatal("circuit should close after successful probe")
	}
}

func TestBadJSONStructured(t *testing.T) {
	srv := searxServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "<html>not json</html>")
	})
	c, _ := New(Config{Mode: ModeLocal, BaseURL: srv.URL})
	_, err := c.Search(context.Background(), "q", Options{})
	var se *Error
	if !errors.As(err, &se) || se.Code != "search_bad_response" {
		t.Fatalf("want search_bad_response, got %v", err)
	}
}
