// Package notify implements P5-08/09: notifications only for key
// events (task completed/failed, approval needed, critical fault,
// self-heal failure, backup failure, resource danger) over Telegram
// and a Web event subscription, plus a Telegram wake-up entry whose
// commands are a fixed whitelist gated by authentication — never
// arbitrary command execution.
package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"lever/internal/kernel"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// EventType is a notifiable event. Anything outside the key set is
// filtered out by Hub.Publish (no event, no disturbance).
type EventType string

const (
	TaskCompleted  EventType = "task_completed"
	TaskFailed     EventType = "task_failed"
	ApprovalNeeded EventType = "approval_needed"
	CriticalFault  EventType = "critical_fault"
	HealFailed     EventType = "heal_failed"
	BackupFailed   EventType = "backup_failed"
	ResourceDanger EventType = "resource_danger"
)

func (t EventType) IsKey() bool {
	switch t {
	case TaskCompleted, TaskFailed, ApprovalNeeded, CriticalFault,
		HealFailed, BackupFailed, ResourceDanger:
		return true
	}
	return false
}

// Event is one notification.
type Event struct {
	Type   EventType `json:"type"`
	Title  string    `json:"title"`
	Detail string    `json:"detail,omitempty"`
	TaskID string    `json:"task_id,omitempty"`
	At     time.Time `json:"at"`
}

// Sender delivers an event to one channel (Telegram, a test fake...).
type Sender interface {
	Send(ctx context.Context, e Event) error
}

// Hub fans key events out to Web subscribers and Senders, with a
// per-(type,title) cooldown so a flapping fault cannot spam.
type Hub struct {
	mu       sync.Mutex
	subs     map[chan Event]struct{}
	senders  []Sender
	cooldown time.Duration
	lastSent map[string]time.Time
	// inFlight holds keys currently being sent: a concurrent repeat
	// is dropped, but a failed send records no cooldown, so the
	// next Publish may retry instead of being muted for the whole
	// cooldown window (R04-24).
	inFlight map[string]struct{}
	now      func() time.Time
	dropped  int
	enabled  bool
	// Logger receives sender failures (callers historically
	// swallowed Publish's error). Nil = slog.Default().
	Logger *slog.Logger
}

func NewHub(cooldown time.Duration, senders ...Sender) *Hub {
	if cooldown < 0 {
		cooldown = 0
	}
	return &Hub{subs: map[chan Event]struct{}{}, senders: senders,
		cooldown: cooldown, lastSent: map[string]time.Time{},
		inFlight: map[string]struct{}{},
		now:      time.Now, enabled: true}
}

func (h *Hub) logger() *slog.Logger {
	if h.Logger != nil {
		return h.Logger
	}
	return slog.Default()
}

// SetSenders swaps the sender set (settings-page hot apply:
// telegram token/chat/enabled changed without a restart).
func (h *Hub) SetSenders(senders ...Sender) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.senders = append([]Sender(nil), senders...)
}

// SetEnabled turns notifications off/on (rollback switch).
func (h *Hub) SetEnabled(on bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.enabled = on
}

// Subscribe returns a Web (SSE) event channel; call Unsubscribe.
func (h *Hub) Subscribe() <-chan Event {
	ch := make(chan Event, 32)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.subs[ch] = struct{}{}
	return ch
}

func (h *Hub) Unsubscribe(ch <-chan Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for sub := range h.subs {
		if sub == ch {
			delete(h.subs, sub)
			close(sub)
			return
		}
	}
}

// Publish delivers a key event; non-key events and cooldown repeats
// are dropped silently (returns false). Sender errors are joined and
// returned but never block Web subscribers.
func (h *Hub) Publish(ctx context.Context, e Event) (bool, error) {
	if !e.Type.IsKey() {
		return false, nil
	}
	if e.At.IsZero() {
		e.At = h.now().UTC()
	}
	e.Title = Redact(e.Title)
	e.Detail = Redact(e.Detail)
	h.mu.Lock()
	if !h.enabled {
		h.mu.Unlock()
		return false, nil
	}
	key := string(e.Type) + "|" + e.Title + "|" + e.TaskID
	if h.cooldown > 0 {
		if last, ok := h.lastSent[key]; ok &&
			h.now().Sub(last) < h.cooldown {
			h.dropped++
			h.mu.Unlock()
			return false, nil
		}
		if _, sending := h.inFlight[key]; sending {
			h.dropped++
			h.mu.Unlock()
			return false, nil
		}
		h.inFlight[key] = struct{}{}
	}
	subs := make([]chan Event, 0, len(h.subs))
	for sub := range h.subs {
		subs = append(subs, sub)
	}
	senders := append([]Sender(nil), h.senders...)
	h.mu.Unlock()

	for _, sub := range subs {
		select {
		case sub <- e:
		default: // slow Web client: drop, never block the publisher
			h.mu.Lock()
			h.dropped++
			h.mu.Unlock()
		}
	}
	var errs []error
	for _, s := range senders {
		if err := s.Send(ctx, e); err != nil {
			errs = append(errs, err)
		}
	}
	// Cooldown is recorded only on success (R04-24): a failed send
	// must not mute the retry for the whole cooldown window.
	h.mu.Lock()
	delete(h.inFlight, key)
	if len(errs) == 0 && h.cooldown > 0 {
		h.lastSent[key] = h.now()
	}
	h.mu.Unlock()
	if len(errs) > 0 {
		// Callers have historically swallowed Publish's error;
		// make the failure visible in the log regardless.
		h.logger().Warn("notify_send_failed",
			"type", string(e.Type), "title", e.Title,
			"task_id", e.TaskID, "err", errors.Join(errs...).Error())
	}
	return true, errors.Join(errs...)
}

// Dropped counts cooldown/slow-subscriber drops.
func (h *Hub) Dropped() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.dropped
}

// Redact strips credential-shaped substrings from
// notification text. Phase 4: one shared redaction net
// (kernel.RedactSecrets) instead of a weaker local copy.
func Redact(s string) string { return kernel.RedactSecrets(s) }

// --- Telegram sender ---

// Telegram sends via the Bot API. Token/chat ID come from config /
// secret storage by the caller; the token is never logged and never
// appears in errors.
type Telegram struct {
	Token   string
	ChatID  string
	BaseURL string // default https://api.telegram.org; tests override
	Client  *http.Client
}

func (t *Telegram) Send(ctx context.Context, e Event) error {
	if t.Token == "" || t.ChatID == "" {
		return errors.New("notify: telegram not configured")
	}
	base := t.BaseURL
	if base == "" {
		base = "https://api.telegram.org"
	}
	client := t.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	text := fmt.Sprintf("[%s] %s", e.Type, e.Title)
	if e.Detail != "" {
		text += "\n" + e.Detail
	}
	if e.TaskID != "" {
		text += "\ntask: " + e.TaskID
	}
	text = truncateTelegramText(text)
	form := url.Values{}
	form.Set("chat_id", t.ChatID)
	form.Set("text", text)
	endpoint := strings.TrimRight(base, "/") + "/bot" + t.Token + "/sendMessage"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return errors.New("notify: telegram request build failed")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		// Do not wrap err: it may embed the URL (and thus the token).
		return errors.New("notify: telegram send failed (network)")
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("notify: telegram HTTP %d", resp.StatusCode)
	}
	var ack struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(body, &ack); err != nil || !ack.OK {
		return errors.New("notify: telegram rejected message")
	}
	return nil
}

// telegramMaxTextRunes is the Bot API sendMessage text limit
// (4096 characters). Longer text is rejected by Telegram outright,
// so truncate rune-safely with a marker instead of failing the
// whole notification (R04-24).
const telegramMaxTextRunes = 4096

func truncateTelegramText(text string) string {
	runes := []rune(text)
	if len(runes) <= telegramMaxTextRunes {
		return text
	}
	const marker = "\n…(truncated)"
	markerRunes := []rune(marker)
	return string(runes[:telegramMaxTextRunes-len(markerRunes)]) + marker
}
