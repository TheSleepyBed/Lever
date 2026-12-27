package notify_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"private-agent/internal/notify"
)

type fakeSender struct{ events []notify.Event }

func (f *fakeSender) Send(ctx context.Context, e notify.Event) error {
	f.events = append(f.events, e)
	return nil
}

func TestHubFiltersNonKeyAndCooldown(t *testing.T) {
	sender := &fakeSender{}
	hub := notify.NewHub(time.Minute, sender)
	ch := hub.Subscribe()
	defer hub.Unsubscribe(ch)

	sent, err := hub.Publish(context.Background(),
		notify.Event{Type: "node_started", Title: "noise"})
	if err != nil || sent {
		t.Fatalf("non-key event sent=%v err=%v", sent, err)
	}
	sent, _ = hub.Publish(context.Background(),
		notify.Event{Type: notify.TaskFailed, Title: "boom", TaskID: "t1"})
	if !sent || len(sender.events) != 1 {
		t.Fatal("key event not delivered")
	}
	select {
	case e := <-ch:
		if e.Type != notify.TaskFailed {
			t.Fatalf("web event type %s", e.Type)
		}
	default:
		t.Fatal("web subscriber got nothing")
	}
	// Cooldown repeat dropped.
	sent, _ = hub.Publish(context.Background(),
		notify.Event{Type: notify.TaskFailed, Title: "boom", TaskID: "t1"})
	if sent || len(sender.events) != 1 {
		t.Fatal("cooldown repeat delivered")
	}
	hub.SetEnabled(false)
	sent, _ = hub.Publish(context.Background(),
		notify.Event{Type: notify.CriticalFault, Title: "x"})
	if sent {
		t.Fatal("disabled hub delivered")
	}
}

func TestRedact(t *testing.T) {
	got := notify.Redact("failed api_key=sk-123 token: abc Bearer xyz")
	for _, leak := range []string{"sk-123", "abc", "xyz"} {
		if strings.Contains(got, leak) {
			t.Fatalf("redact leaked %q in %q", leak, got)
		}
	}
}

func TestTelegramSenderMock(t *testing.T) {
	var gotText, gotChat string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/botTESTTOKEN/sendMessage") {
			t.Errorf("path %s", r.URL.Path)
		}
		_ = r.ParseForm()
		gotText, gotChat = r.Form.Get("text"), r.Form.Get("chat_id")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	tg := &notify.Telegram{Token: "TESTTOKEN", ChatID: "42", BaseURL: srv.URL}
	err := tg.Send(context.Background(), notify.Event{
		Type: notify.ApprovalNeeded, Title: "approve?", TaskID: "t9"})
	if err != nil {
		t.Fatal(err)
	}
	if gotChat != "42" || !strings.Contains(gotText, "approval_needed") {
		t.Fatalf("telegram payload chat=%q text=%q", gotChat, gotText)
	}
	// Unconfigured / failing endpoint: error must not contain the token.
	bad := &notify.Telegram{Token: "SECRETTOKEN", ChatID: "42",
		BaseURL: "http://127.0.0.1:1"}
	err = bad.Send(context.Background(), notify.Event{Type: notify.TaskFailed, Title: "x"})
	if err == nil || strings.Contains(err.Error(), "SECRETTOKEN") {
		t.Fatalf("error leaks token or nil: %v", err)
	}
	if err := (&notify.Telegram{}).Send(context.Background(),
		notify.Event{Type: notify.TaskFailed}); err == nil {
		t.Fatal("unconfigured telegram accepted")
	}
}

type fakeHandler struct{ created string }

func (f *fakeHandler) Status(ctx context.Context) (string, error) { return "ok", nil }
func (f *fakeHandler) Tasks(ctx context.Context) (string, error)  { return "none", nil }
func (f *fakeHandler) CreateTask(ctx context.Context, text string) (string, error) {
	f.created = text
	return "task-1", nil
}
func (f *fakeHandler) CancelTask(ctx context.Context, id string) error { return nil }

func TestWakeWhitelistAndAuth(t *testing.T) {
	h := &fakeHandler{}
	wake := &notify.Wake{
		Auth:    notify.Allowlist{ChatIDs: map[string]bool{"42": true}},
		Handler: h, Enabled: true,
	}
	ctx := context.Background()
	if reply, err := wake.Handle(ctx, "42", "u1", "/new 整理下载文件夹"); err != nil ||
		!strings.Contains(reply, "task-1") || h.created != "整理下载文件夹" {
		t.Fatalf("new task reply=%q err=%v created=%q", reply, err, h.created)
	}
	// Unauthenticated: rejected before parsing.
	if _, err := wake.Handle(ctx, "999", "u2", "/status"); !errors.Is(err, notify.ErrUnauthenticated) {
		t.Fatalf("unauth err=%v", err)
	}
	// Arbitrary / shell / approval commands rejected.
	for _, cmd := range []string{"/run rm -rf /", "/exec ls", "/approve t1",
		"rm -rf /", "/shell", "", "/new"} {
		if _, err := wake.Handle(ctx, "42", "u1", cmd); err == nil {
			t.Errorf("command %q accepted", cmd)
		}
	}
	if _, err := wake.Handle(ctx, "42", "u1", "/cancel a b"); err == nil {
		t.Error("cancel with two ids accepted")
	}
	// Empty allowlist fails closed.
	closed := &notify.Wake{Auth: notify.Allowlist{}, Handler: h, Enabled: true}
	if _, err := closed.Handle(ctx, "42", "u1", "/status"); !errors.Is(err, notify.ErrUnauthenticated) {
		t.Fatalf("empty allowlist err=%v", err)
	}
	wake.Enabled = false
	if _, err := wake.Handle(ctx, "42", "u1", "/status"); !errors.Is(err, notify.ErrWakeDisabled) {
		t.Fatalf("disabled err=%v", err)
	}
}
