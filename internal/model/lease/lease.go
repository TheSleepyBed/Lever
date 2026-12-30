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

// currentBackend may be implemented by Backend to read the shared
// row back, so Current() reflects other processes, not just this
// Manager's memory.
type currentBackend interface {
	LeaseCurrentRow() (holder string, acquired, heartbeat, expires *time.Time, err error)
}

// Backend is the cross-process lease store (storage.DB satisfies it).
type Backend interface {
	LeaseTryAcquire(holder string, ttl time.Duration) (bool, error)
	LeaseHeartbeat(holder string, ttl time.Duration) (bool, error)
	LeaseRelease(holder string) error
}

type Snapshot struct {
	Holder string `json:"holder"`
	// Held is the authoritative "someone actually holds it now":
	// false when free or when the recorded holder's TTL expired
	// (Holder is then cleared so status UIs cannot show a stale
	// holder for a lease that is in fact reclaimable).
	Held        bool       `json:"held"`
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
	var err error
	if m.backend != nil {
		err = m.backend.LeaseRelease(holder)
	}
	// Always clear the local view for our own holder, even if the
	// backend write failed: the task that held it has ended, and a
	// status interface still naming it would be a lie. The backend
	// row, if the write truly failed, expires by TTL.
	m.mu.Lock()
	if m.holder == holder {
		m.holder = ""
		m.expires = time.Time{}
		m.broadcastLocked()
	}
	m.mu.Unlock()
	return err
}

// Current returns the authoritative lease view: the shared
// backend row when available (another process may hold/release
// it), else this Manager's memory. An expired holder is reported
// as not held with Holder cleared — the lease is reclaimable, so
// naming the stale holder would contradict TryAcquire reality.
func (m *Manager) Current() Snapshot {
	if cb, ok := m.backend.(currentBackend); ok {
		if holder, acq, hb, exp, err := cb.LeaseCurrentRow(); err == nil {
			s := Snapshot{Holder: holder, AcquiredAt: acq, HeartbeatAt: hb, ExpiresAt: exp}
			if holder != "" && exp != nil && time.Now().After(*exp) {
				s.Expired = true
				s.Holder = ""
				return s
			}
			s.Held = holder != ""
			if !s.Held {
				s.AcquiredAt, s.HeartbeatAt, s.ExpiresAt = nil, nil, nil
			}
			// Keep the local mirror in sync for ExpireStale etc.
			m.mu.Lock()
			if s.Held {
				m.holder = holder
				if acq != nil {
					m.acquired = *acq
				}
				if hb != nil {
					m.heartbeat = *hb
				}
				if exp != nil {
					m.expires = *exp
				}
			} else if m.holder == holder || holder == "" {
				m.holder = ""
				m.expires = time.Time{}
			}
			m.mu.Unlock()
			return s
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := Snapshot{Holder: m.holder}
	if m.holder != "" {
		a, h, e := m.acquired, m.heartbeat, m.expires
		s.AcquiredAt, s.HeartbeatAt, s.ExpiresAt = &a, &h, &e
		s.Expired = time.Now().After(m.expires)
		s.Held = !s.Expired
		if s.Expired {
			s.Holder = ""
		}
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
