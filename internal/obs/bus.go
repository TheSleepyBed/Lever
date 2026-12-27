package obs

import (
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
	At         time.Time
	Data       map[string]any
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
}

func NewBus() *Bus {
	return &Bus{subs: make(map[chan Event]struct{})}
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
	for sub := range b.subs {
		select {
		case sub <- e:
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
