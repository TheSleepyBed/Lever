package obs

import (
	"lever/internal/infrastructure/errcode"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Event is one in-process notification (workflow/node state changes,
// approval requests, resource-gate pauses, ...). Data is free-form and
// must be JSON-marshalable if it is forwarded to the UI.
type Event struct {
	Type       string
	WorkflowID string
	NodeID     string
	// TaskID/SessionID/ApprovalID complete the correlation chain
	// (ADR-0010); all are existing subsystem ids. Task events
	// historically stuffed the task id into NodeID — that stays
	// for SSE compatibility, TaskID now carries it properly too.
	TaskID     string
	SessionID  string
	ApprovalID string
	At         time.Time
	Data       map[string]any
	// Level is info|warn|error, Code a machine-readable reason
	// (error events always carry one), Source the emitting
	// subsystem (task|scheduler|watchdog|resource|approval|
	// system|...). Publish fills any left empty via Classify so
	// diagnostics consumers never see a bare unclassified event.
	Level  string
	Code   string
	Source string
}

// Trace returns the event's correlation identity (existing ids
// only). A task event's historical NodeID-as-task-id is NOT
// reinterpreted here; publishers set TaskID explicitly.
func (e Event) Trace() Trace {
	return Trace{
		TaskID: e.TaskID, WorkflowID: e.WorkflowID, NodeID: e.NodeID,
		SessionID: e.SessionID, ApprovalID: e.ApprovalID,
	}
}

// Classify derives (level, code, source) for an event kind. detail
// may carry a leading "code: message" (scheduler failure events),
// which wins as the code. Error-ish kinds always yield a non-empty
// code so a failure is never an anonymous line in diagnostics.
func Classify(kind, detail string) (level, code, source string) {
	k := strings.ToLower(strings.TrimSpace(kind))
	switch {
	case strings.HasPrefix(k, "watchdog"):
		source = "watchdog"
	case strings.HasPrefix(k, "task_") || strings.HasPrefix(k, "lease"):
		source = "task"
	case strings.HasPrefix(k, "node_") || strings.HasPrefix(k, "workflow_") ||
		strings.HasPrefix(k, "scheduler"):
		source = "scheduler"
	case strings.Contains(k, "resource") || strings.Contains(k, "admission"):
		source = "resource"
	case strings.Contains(k, "approval"):
		source = "approval"
	case strings.Contains(k, "backup"):
		source = "backup"
	case strings.Contains(k, "browser"):
		source = "browser"
	default:
		source = "system"
	}
	level = "info"
	for _, m := range []string{"failed", "error", "down", "zombie", "panic",
		"timeout", "unknown", "rejected", "lost", "unavailable", "interrupted"} {
		if strings.Contains(k, m) {
			level = "error"
			break
		}
	}
	if level == "info" {
		for _, m := range []string{"degraded", "paused", "blocked", "waiting",
			"awaiting", "cancelled", "canceled", "retry", "warn", "gate"} {
			if strings.Contains(k, m) {
				level = "warn"
				break
			}
		}
	}
	code = k
	if i := strings.Index(detail, ":"); i > 0 && i <= 64 {
		cand := strings.TrimSpace(detail[:i])
		if cand != "" && !strings.ContainsAny(cand, " \t") {
			code = cand
		}
	}
	if code == "" {
		code = errcode.Event
	}
	return level, code, source
}

// Normalize fills Level/Code/Source (and mirrors them into Data so
// SSE/JSON consumers that only read data still see them).
func (e *Event) Normalize() {
	detail := ""
	if e.Data != nil {
		for _, key := range []string{"error_code", "code"} {
			if v, ok := e.Data[key].(string); ok && v != "" && e.Code == "" {
				e.Code = v
			}
		}
		if v, ok := e.Data["detail"].(string); ok {
			detail = v
		}
		if v, ok := e.Data["level"].(string); ok && v != "" && e.Level == "" {
			e.Level = v
		}
		if v, ok := e.Data["source"].(string); ok && v != "" && e.Source == "" {
			e.Source = v
		}
	}
	level, code, source := Classify(e.Type, detail)
	if e.Level == "" {
		e.Level = level
	}
	// An explicit error_code in Data is more specific than the
	// kind-derived code Classify returned; keep it (set above).
	if e.Code == "" {
		e.Code = code
	}
	if e.Source == "" {
		e.Source = source
	}
	if e.Data == nil {
		e.Data = map[string]any{}
	}
	e.Data["level"] = e.Level
	e.Data["code"] = e.Code
	e.Data["source"] = e.Source
	// Mirror correlation ids into Data for consumers that only
	// read data (SSE/JSON), same as level/code/source above.
	// Existing keys win: publishers that already set task_id in
	// Data keep their value.
	for k, v := range map[string]string{
		"task_id": e.TaskID, "workflow_id": e.WorkflowID, "node_id": e.NodeID,
		"session_id": e.SessionID, "approval_id": e.ApprovalID,
	} {
		if v != "" {
			if _, ok := e.Data[k]; !ok {
				e.Data[k] = v
			}
		}
	}
	if tid := e.Trace().ID(); tid != "" {
		if _, ok := e.Data["trace_id"]; !ok {
			e.Data["trace_id"] = tid
		}
	}
	if e.Level == "error" {
		if _, ok := e.Data["error_code"]; !ok {
			e.Data["error_code"] = e.Code
		}
	}
}

// Bus is a fan-out event bus. Each subscriber gets a channel buffered
// at 64; Publish never blocks — a subscriber that falls more than 64
// events behind drops events, and every drop is counted (see Dropped)
// so the loss is observable instead of silent. The bus is a
// notification path only; durable state lives in the store, so a
// dropped event must never lose information the system depends on.
type Bus struct {
	mu      sync.RWMutex
	subs    map[chan Event]struct{}
	dropped atomic.Uint64
	closed  bool

	// sink, when set, receives every delivered event once (after
	// watchdog throttling, before fan-out) — the Recorder feed
	// that gives bus events retention (ADR-0010). Set via SetSink
	// before publishing starts; read under mu in Publish.
	sink func(Event)

	// watchdog_report throttle: patrols run every interval and an
	// unchanged report must not flood SSE/diagnostics. Identical
	// signatures are suppressed for watchdogThrottle; the next
	// delivered report carries suppressed_count.
	wdMu         sync.Mutex
	wdLastSig    string
	wdLastAt     time.Time
	wdSuppressed int
}

// watchdogThrottle is the minimum gap between identical
// watchdog_report events delivered to subscribers.
const watchdogThrottle = 60 * time.Second

func watchdogSignature(e Event) string {
	sig := e.Type
	if e.Data != nil {
		for _, k := range []string{"overall", "signature", "detail"} {
			if v, ok := e.Data[k].(string); ok {
				sig += "|" + v
			}
		}
	}
	return sig
}

func NewBus() *Bus {
	return &Bus{subs: make(map[chan Event]struct{})}
}

// SetSink installs the delivered-event sink (Recorder feed). It
// must not block; Recorder.Add satisfies that. Call before the
// bus starts publishing (composition root).
func (b *Bus) SetSink(sink func(Event)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sink = sink
}

// RecordFromEvent converts a delivered bus event into a retained
// Record: kind=event, name=type, error code/level from the
// normalized classification, trace from the event's ids.
func RecordFromEvent(e Event) Record {
	status := "ok"
	if e.Level == "error" {
		status = "failed"
	}
	rec := Record{
		At: e.At, Kind: KindEvent, Name: e.Type, Status: status,
		Detail: e.Level + "/" + e.Source, Trace: e.Trace(),
	}
	if e.Level == "error" {
		rec.ErrorCode = e.Code
	}
	return rec
}

// Subscribe returns a new buffered event channel. Call Unsubscribe
// when done, or the channel (and its buffer) leaks for the life of
// the bus. Subscribing to a closed bus returns an already-closed
// channel.
func (b *Bus) Subscribe() <-chan Event {
	ch := make(chan Event, 64)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		close(ch)
		return ch
	}
	b.subs[ch] = struct{}{}
	return ch
}

// Unsubscribe removes a subscription and closes its channel. It is
// safe to call with a channel that was never subscribed or already
// removed (no-op), and safe concurrently with Publish.
func (b *Bus) Unsubscribe(ch <-chan Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for sub := range b.subs {
		if sub == ch {
			delete(b.subs, sub)
			close(sub)
			return
		}
	}
}

// Publish delivers e to every subscriber without blocking. If e.At is
// zero it is stamped with the current time. Events published to a
// closed bus, and events a slow subscriber cannot accept, increment
// the dropped counter.
func (b *Bus) Publish(e Event) {
	if e.At.IsZero() {
		e.At = time.Now()
	}
	// Never mutate the caller's Data map, and never hand the same
	// map to two subscribers: SSE handlers and the notify bridge
	// read/normalize concurrently, and concurrent map read/write is
	// a fatal error that kills the whole daemon (v0.21 real-device
	// crash: every fetch then fails with "Failed to fetch").
	// Clone before Normalize, clone again per subscriber below.
	e.Data = cloneData(e.Data)
	e.Normalize()
	if e.Type == "watchdog_report" {
		sig := watchdogSignature(e)
		b.wdMu.Lock()
		if sig == b.wdLastSig && e.At.Sub(b.wdLastAt) < watchdogThrottle {
			b.wdSuppressed++
			b.wdMu.Unlock()
			return
		}
		if b.wdSuppressed > 0 {
			e.Data["suppressed_count"] = b.wdSuppressed
		}
		b.wdLastSig, b.wdLastAt, b.wdSuppressed = sig, e.At, 0
		b.wdMu.Unlock()
	}
	// Hold the read lock across the sends: Unsubscribe/Close take the
	// write lock before closing a channel, so a send here can never
	// race with a close. Sends are non-blocking, so the lock is held
	// only briefly.
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		b.dropped.Add(1)
		return
	}
	if b.sink != nil {
		// Record once per delivered event (throttled watchdog
		// repeats and closed-bus drops are not recorded; a slow
		// subscriber dropping its copy still leaves the record).
		b.sink(e)
	}
	for sub := range b.subs {
		ev := e
		ev.Data = cloneData(e.Data)
		select {
		case sub <- ev:
		default:
			b.dropped.Add(1)
		}
	}
}

// Dropped returns the total number of events dropped because a
// subscriber was too slow (or the bus was closed).
func (b *Bus) Dropped() uint64 { return b.dropped.Load() }

// Close closes every subscriber channel. Publish after Close drops
// (and counts) events. Close is idempotent.
func (b *Bus) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	for sub := range b.subs {
		close(sub)
		delete(b.subs, sub)
	}
}

// cloneData shallow-copies an event Data map (nil stays nil;
// Normalize allocates). Nested values are treated as immutable
// once published.
func cloneData(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
