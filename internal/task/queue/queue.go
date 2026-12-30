// Package queue is the global FIFO queue for model work (P0-07).
// Strict FIFO: no priority, no reordering — the single local model
// serves tasks in submission order, and the timeline must be able
// to prove it. The queue holds task ids only; durable state lives
// in storage (a queued task row is the source of truth, this is the
// in-process ordering structure fed from it).
package queue

import (
	"context"
	"errors"
	"sync"
)

var ErrClosed = errors.New("queue: closed")
var ErrFull = errors.New("queue: full")

type Queue struct {
	mu     sync.Mutex
	cond   chan struct{} // broadcast: closed+replaced on change
	items  []string
	set    map[string]bool
	max    int
	closed bool
}

// New creates a queue; maxDepth <= 0 means unbounded.
func New(maxDepth int) *Queue {
	return &Queue{cond: make(chan struct{}), set: map[string]bool{}, max: maxDepth}
}

func (q *Queue) broadcastLocked() {
	close(q.cond)
	q.cond = make(chan struct{})
}

// Enqueue appends id. Enqueueing an id already present is a no-op
// (returns false) so DB pollers can re-offer queued tasks safely.
func (q *Queue) Enqueue(id string) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false, ErrClosed
	}
	if q.set[id] {
		return false, nil
	}
	if q.max > 0 && len(q.items) >= q.max {
		return false, ErrFull
	}
	q.items = append(q.items, id)
	q.set[id] = true
	q.broadcastLocked()
	return true, nil
}

// Dequeue blocks until an id is available, ctx ends, or Close.
func (q *Queue) Dequeue(ctx context.Context) (string, error) {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			id := q.items[0]
			q.items = q.items[1:]
			delete(q.set, id)
			q.mu.Unlock()
			return id, nil
		}
		if q.closed {
			q.mu.Unlock()
			return "", ErrClosed
		}
		ch := q.cond
		q.mu.Unlock()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ch:
		}
	}
}

// Remove drops id if present (cancel while queued).
func (q *Queue) Remove(id string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.set[id] {
		return false
	}
	for i, it := range q.items {
		if it == id {
			q.items = append(q.items[:i], q.items[i+1:]...)
			break
		}
	}
	delete(q.set, id)
	q.broadcastLocked()
	return true
}

func (q *Queue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

// Snapshot returns queued ids in FIFO order.
func (q *Queue) Snapshot() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]string(nil), q.items...)
}

// Position returns the 0-based FIFO position of id, or -1.
func (q *Queue) Position(id string) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i, it := range q.items {
		if it == id {
			return i
		}
	}
	return -1
}

func (q *Queue) Close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	q.broadcastLocked()
}
