// Package lease is the unique model lease (P0-07): at most one
// holder may talk to the single local model at any moment. The
// lease carries holder + heartbeat + expiry so a dead holder is
// reclaimed instead of deadlocking the queue, and approval waits
// never hold it (the task service releases before suspending).
//
// With a storage backend the lease is cross-process (daemon +
// collaboration MCP process share one row); without one it is
// in-memory only (tests, single-process embedding).
package lease

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Backend is the cross-process lease store (storage.DB satisfies it).
type Backend interface {
	LeaseTryAcquire(holder string, ttl time.Duration) (bool, error)
	LeaseHeartbeat(holder string, ttl time.Duration) (bool, error)
	LeaseRelease(holder string) error
}

type Snapshot struct {
	Holder      string     `json:"holder"`
	AcquiredAt  *time.Time `json:"acquired_at,omitempty"`
	HeartbeatAt *time.Time `json:"heartbeat_at,omitempty"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	Expired     bool       `json:"expired,omitempty"`
}

type Manager struct {
	backend Backend // may be nil
	ttl     time.Duration

	mu        sync.Mutex
	holder    string
	acquired  time.Time
	heartbeat time.Time
	expires   time.Time
	changed   chan struct{}
}

func New(backend Backend, ttl time.Duration) *Manager {
	if ttl <= 0 {
		ttl = time.Minute
	}
	return &Manager{backend: backend, ttl: ttl, changed: make(chan struct{})}
}

func (m *Manager) TTL() time.Duration { return m.ttl }

func (m *Manager) broadcastLocked() {
	close(m.changed)
	m.changed = make(chan struct{})
}

// TryAcquire claims the lease if free, expired, or already held by
// holder (renewal). Never blocks.
func (m *Manager) TryAcquire(holder string) (bool, error) {
	if holder == "" {
		return false, errors.New("lease: holder is required")
	}
	if m.backend != nil {
		ok, err := m.backend.LeaseTryAcquire(holder, m.ttl)
		if err != nil || !ok {
			return ok, err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	if m.backend == nil && m.holder != "" && m.holder != holder && now.Before(m.expires) {
		return false, nil
	}
	if m.holder != holder {
		m.acquired = now
	}
	m.holder = holder
	m.heartbeat = now
	m.expires = now.Add(m.ttl)
	m.broadcastLocked()
	return true, nil
}

// Acquire blocks (polling, so cross-process expiry is observed)
// until the lease is granted or ctx ends. FIFO fairness is the
// queue's job: only the queue head should call Acquire.
func (m *Manager) Acquire(ctx context.Context, holder string) error {
	for {
		ok, err := m.TryAcquire(holder)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Heartbeat renews the lease; false means it was lost (expired and
// reclaimed, or never held) and the holder must stop model work.
func (m *Manager) Heartbeat(holder string) (bool, error) {
	if m.backend != nil {
		ok, err := m.backend.LeaseHeartbeat(holder, m.ttl)
		if err != nil || !ok {
			return ok, err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.holder != holder {
		if m.backend == nil {
			return false, nil
		}
		// Another Manager instance in this process may hold the
		// backend row; adopt the local view.
		m.holder = holder
		m.acquired = time.Now()
	}
	now := time.Now()
	m.heartbeat = now
	m.expires = now.Add(m.ttl)
	return true, nil
}

// Release frees the lease if holder owns it. Releasing someone
// else's lease is a no-op, never a steal.
func (m *Manager) Release(holder string) error {
	if m.backend != nil {
		if err := m.backend.LeaseRelease(holder); err != nil {
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.holder == holder {
		m.holder = ""
		m.expires = time.Time{}
		m.broadcastLocked()
	}
	return nil
}

// Current returns the local view of the lease.
func (m *Manager) Current() Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := Snapshot{Holder: m.holder}
	if m.holder != "" {
		a, h, e := m.acquired, m.heartbeat, m.expires
		s.AcquiredAt, s.HeartbeatAt, s.ExpiresAt = &a, &h, &e
		s.Expired = time.Now().After(m.expires)
	}
	return s
}

// ExpireStale force-reclaims an expired in-memory lease (backend
// leases reclaim lazily inside LeaseTryAcquire). Returns the
// previous holder, or "" if nothing expired.
func (m *Manager) ExpireStale() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.holder != "" && time.Now().After(m.expires) {
		prev := m.holder
		m.holder = ""
		m.broadcastLocked()
		return prev
	}
	return ""
}
