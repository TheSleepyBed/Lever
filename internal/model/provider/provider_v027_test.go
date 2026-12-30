package provider

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// R04-07: clean EOF without [DONE]/finish_reason is interrupted,
// not a complete reply; partial text is preserved.
func TestCleanEOFWithoutDoneIsInterrupted(t *testing.T) {
	_, _, _, err := readChatStream(strings.NewReader(
		"data: {\"choices\":[{\"delta\":{\"content\":\"半截\"}}]}\n\n"))
	if !errors.Is(err, errStreamInterrupted) {
		t.Fatalf("readChatStream clean EOF err = %v, want interrupted", err)
	}
	text, _, _, err := readChatStream(strings.NewReader(
		"data: {\"choices\":[{\"delta\":{\"content\":\"半截\"}}]}\n\n"))
	if text != "半截" {
		t.Fatalf("partial not preserved: %q", text)
	}
	res, err := readConvStream(strings.NewReader(
		"data: {\"choices\":[{\"delta\":{\"content\":\"半截\"}}]}\n\n"), ConvOptions{})
	if !errors.Is(err, errStreamInterrupted) || res.Text != "半截" {
		t.Fatalf("readConvStream clean EOF res=%+v err=%v", res, err)
	}
	// finish_reason without [DONE] is a complete stream.
	if _, _, finish, err := readChatStream(strings.NewReader(
		"data: {\"choices\":[{\"delta\":{\"content\":\"好\"},\"finish_reason\":\"stop\"}]}\n\n")); err != nil || finish != "stop" {
		t.Fatalf("finish_reason-only stream: finish=%q err=%v", finish, err)
	}
	// [DONE] without finish_reason is complete too.
	if _, err := readConvStream(strings.NewReader(
		"data: {\"choices\":[{\"delta\":{\"content\":\"好\"}}]}\n\ndata: [DONE]\n\n"), ConvOptions{}); err != nil {
		t.Fatalf("[DONE]-only stream: %v", err)
	}
}

// End to end: every attempt clean-EOFs mid-reply; Chat retries and
// finally returns the partial with the interrupted error.
func TestChatCleanEOFRetriesAndKeepsPartial(t *testing.T) {
	shrinkBackoffs(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"写到一半\"}}]}\n\n"))
		// handler returns: clean EOF, no [DONE]
	}))
	defer srv.Close()
	c := New(srv.URL+"/v1", "m", 0, nil, nil)
	text, err := c.Chat(context.Background(), "", "hi", 0)
	if err == nil {
		t.Fatal("clean EOF truncation returned success")
	}
	if text != "写到一半" {
		t.Fatalf("partial = %q", text)
	}
	if calls.Load() != maxChatAttempts {
		t.Fatalf("calls=%d want %d (interrupted is retryable)", calls.Load(), maxChatAttempts)
	}
}

func TestSettingsValidateRejectsQueryFragment(t *testing.T) {
	for _, u := range []string{"http://127.0.0.1:8080/v1?x=1", "http://127.0.0.1:8080/v1#x"} {
		if err := (Settings{BaseURL: u, Temperature: -1}).Validate(); err == nil {
			t.Errorf("Validate accepted %s", u)
		}
	}
}
