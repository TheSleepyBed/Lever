// Package approval is the approval-node engine (P1-11): requests
// suspend a workflow without holding the model lease and without
// blocking unrelated tasks. Timeout and rejection are fail-closed.
//
// The engine is storage-agnostic: Store is the persistence interface
// (approvals table later), MemoryStore is the default. Waiting is
// per-request, so one pending approval never serializes others.
package approval

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"
)

// Status is an approval request's lifecycle.
type Status string

const (
	StatusPending   Status = "pending"
	StatusApproved  Status = "approved"
	StatusRejected  Status = "rejected"
	StatusExpired   Status = "expired"   // timed out: fail-closed
	StatusCancelled Status = "cancelled" // workflow cancelled while waiting
)

// Request is one approval card's data. Files/Commands/Hash/Scope
// carry the concrete blast radius so the card never asks for a
// blind yes: exactly which files, which commands, and (for
// generated code) which hash is being approved.
type Request struct {
	ID          string    `json:"id"`
	WorkflowID  string    `json:"workflow_id"`
	NodeID      string    `json:"node_id"`
	Title       string    `json:"title"`
	Detail      string    `json:"detail,omitempty"` // what will happen, in human words
	Risk        string    `json:"risk,omitempty"`   // L0..L4
	Scope       string    `json:"scope,omitempty"`  // read/write/network boundary, human words
	Files       []string  `json:"files,omitempty"`  // files that will be read/written
	Commands    []string  `json:"commands,omitempty"`
	Hash        string    `json:"hash,omitempty"`         // sha256:... of code/config being approved
	ContentHash string    `json:"content_hash,omitempty"` // server-computed sha256 of normalized resolved inputs+config
	Role        string    `json:"role,omitempty"`
	Action      string    `json:"action,omitempty"` // permission action for always-allow
	Path        string    `json:"path,omitempty"`   // primary path for always-allow
	Budget      string    `json:"budget,omitempty"`
	Reversible  bool      `json:"reversible"`
	Status      Status    `json:"status"`
	CreatedAt   time.Time `json:"created_at"`
	ExpiresAt   time.Time `json:"expires_at,omitempty"`
	DecidedAt   time.Time `json:"decided_at,omitempty"`
	DecidedBy   string    `json:"decided_by,omitempty"`
	Reason      string    `json:"reason,omitempty"`
}

// Store is the persistence interface for approval requests.
type Store interface {
	Put(r *Request) error
	Get(id string) (*Request, bool, error)
	List(status Status) ([]*Request, error) // "" = all
}

// MemoryStore is the in-memory default.
type MemoryStore struct {
	mu    sync.Mutex
	items map[string]*Request
}

func NewMemoryStore() *MemoryStore { return &MemoryStore{items: map[string]*Request{}} }

func (s *MemoryStore) Put(r *Request) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *r
	s.items[r.ID] = &cp
	return nil
}

func (s *MemoryStore) Get(id string) (*Request, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.items[id]
	if !ok {
		return nil, false, nil
	}
	cp := *r
	return &cp, true, nil
}

func (s *MemoryStore) List(status Status) ([]*Request, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*Request
	for _, r := range s.items {
		if status == "" || r.Status == status {
			cp := *r
			out = append(out, &cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

// LeaseRelease is called before waiting so the model lease is never
// held across an approval wait (P1-11). It must be idempotent.
type LeaseRelease func()

// Engine creates requests and waits for decisions.
type Engine struct {
	store Store
	mu    sync.Mutex
	// decideMu serializes Create/Decide/Cancel/expire transitions
	// so concurrent decisions cannot both succeed or overwrite
	// each other (P2-10); the store itself is Get/Put only.
	decideMu sync.Mutex
	waiters  map[string][]chan struct{} // request id -> wake channels
	seq      int
	// DefaultTimeout applies when a request sets no expiry.
	// <=0 means requests do not expire by default.
	DefaultTimeout time.Duration
	// OnChange, if set, is notified of every request change (UI/SSE).
	// Must not block.
	OnChange func(*Request)
}

func NewEngine(store Store) *Engine {
	if store == nil {
		store = NewMemoryStore()
	}
	return &Engine{store: store, waiters: map[string][]chan struct{}{}}
}

// Create registers a pending request. ID is generated when empty.
func (e *Engine) Create(req Request) (*Request, error) {
	if req.WorkflowID == "" || req.NodeID == "" {
		return nil, fmt.Errorf("approval: workflow_id and node_id are required")
	}
	if req.Title == "" {
		return nil, fmt.Errorf("approval: title is required")
	}
	e.mu.Lock()
	if req.ID == "" {
		e.seq++
		req.ID = fmt.Sprintf("apr-%d-%d", time.Now().Unix(), e.seq)
	}
	e.mu.Unlock()
	e.decideMu.Lock()
	defer e.decideMu.Unlock()
	if existing, found, err := e.store.Get(req.ID); err == nil && found {
		if existing.Status == StatusPending {
			// Same deterministic id re-created while pending:
			// refresh the card content (new blast radius) but
			// keep original creation/expiry.
			req.CreatedAt = existing.CreatedAt
			req.ExpiresAt = existing.ExpiresAt
		} else {
			// A decided/expired/cancelled card is never
			// resurrected by Create (P1-6/P2-10). Callers that
			// legitimately re-run a node after rejection get a
			// fresh card only via a new workflow/node attempt
			// id; deterministic-id reuse returns the old card
			// so decideApproval surfaces already-decided.
			return existing, fmt.Errorf("approval: request %q already %s", req.ID, existing.Status)
		}
	}
	req.Status = StatusPending
	if req.CreatedAt.IsZero() {
		req.CreatedAt = time.Now()
	}
	if req.ExpiresAt.IsZero() && e.DefaultTimeout > 0 {
		req.ExpiresAt = req.CreatedAt.Add(e.DefaultTimeout)
	}
	if err := e.store.Put(&req); err != nil {
		return nil, err
	}
	e.notify(&req)
	cp := req
	return &cp, nil
}

// Decide records a human decision. Deciding an already-decided
// request is an error (the first decision stands).
func (e *Engine) Decide(id string, approved bool, by, reason string) (*Request, error) {
	e.decideMu.Lock()
	defer e.decideMu.Unlock()
	req, exists, err := e.store.Get(id)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("approval: request %q not found", id)
	}
	if req.Status != StatusPending {
		return nil, fmt.Errorf("approval: request %q already %s", id, req.Status)
	}
	if !req.ExpiresAt.IsZero() && time.Now().After(req.ExpiresAt) {
		req.Status = StatusExpired
		req.DecidedAt = time.Now()
		req.Reason = "approval timed out (fail-closed)"
		_ = e.store.Put(req)
		e.wake(id)
		e.notify(req)
		return nil, fmt.Errorf("approval: request %q expired at %s", id, req.ExpiresAt.Format(time.RFC3339))
	}
	if approved {
		req.Status = StatusApproved
	} else {
		req.Status = StatusRejected
	}
	req.DecidedAt = time.Now()
	req.DecidedBy = by
	req.Reason = reason
	if err := e.store.Put(req); err != nil {
		return nil, err
	}
	e.wake(id)
	e.notify(req)
	return req, nil
}

// Cancel withdraws a pending request (workflow cancelled).
func (e *Engine) Cancel(id string) (*Request, error) {
	e.decideMu.Lock()
	defer e.decideMu.Unlock()
	req, exists, err := e.store.Get(id)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("approval: request %q not found", id)
	}
	if req.Status != StatusPending {
		return req, nil
	}
	req.Status = StatusCancelled
	req.DecidedAt = time.Now()
	if err := e.store.Put(req); err != nil {
		return nil, err
	}
	e.wake(id)
	e.notify(req)
	return req, nil
}

// Wait blocks until the request is decided, expires, or ctx ends.
// releaseLease (may be nil) is invoked BEFORE blocking: the caller
// must not hold the model lease across the wait, so unrelated model
// work proceeds while a human decides (P1-11 acceptance). Expiry is
// fail-closed: the request becomes expired and approved=false.
func (e *Engine) Wait(ctx context.Context, id string, releaseLease LeaseRelease) (approved bool, err error) {
	if releaseLease != nil {
		releaseLease()
	}
	for {
		req, exists, err := e.store.Get(id)
		if err != nil {
			return false, err
		}
		if !exists {
			return false, fmt.Errorf("approval: request %q not found", id)
		}
		switch req.Status {
		case StatusApproved:
			return true, nil
		case StatusRejected, StatusExpired, StatusCancelled:
			return false, nil
		}
		// Pending: check expiry, then sleep until woken.
		var timer <-chan time.Time
		if !req.ExpiresAt.IsZero() {
			remaining := time.Until(req.ExpiresAt)
			if remaining <= 0 {
				e.decideMu.Lock()
				cur, found, _ := e.store.Get(id)
				if found && cur.Status == StatusPending {
					cur.Status = StatusExpired
					cur.DecidedAt = time.Now()
					cur.Reason = "approval timed out (fail-closed)"
					_ = e.store.Put(cur)
					e.decideMu.Unlock()
					e.wake(id)
					e.notify(cur)
				} else {
					e.decideMu.Unlock()
					if found && cur.Status == StatusApproved {
						return true, nil
					}
				}
				return false, nil
			}
			t := time.NewTimer(remaining)
			defer t.Stop()
			timer = t.C
		}
		ch := make(chan struct{})
		e.mu.Lock()
		e.waiters[id] = append(e.waiters[id], ch)
		e.mu.Unlock()
		// Re-check after registering to avoid a missed wakeup.
		if req2, _, _ := e.store.Get(id); req2 != nil && req2.Status != StatusPending {
			continue
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-ch:
		case <-timer:
		}
	}
}

// WaitNode implements the workflow.ApprovalGate shape without importing
// workflow (avoids a cycle): create-or-find the request for a node and
// wait. Callers adapt node fields into title/detail.
func (e *Engine) WaitNode(ctx context.Context, workflowID, nodeID, title, detail, risk string, releaseLease LeaseRelease) (bool, error) {
	// Reuse an existing pending request for the same node (resume).
	pending, err := e.store.List(StatusPending)
	if err != nil {
		return false, err
	}
	for _, r := range pending {
		if r.WorkflowID == workflowID && r.NodeID == nodeID {
			return e.Wait(ctx, r.ID, releaseLease)
		}
	}
	req, err := e.Create(Request{
		WorkflowID: workflowID, NodeID: nodeID,
		Title: title, Detail: detail, Risk: risk,
	})
	if err != nil {
		return false, err
	}
	return e.Wait(ctx, req.ID, releaseLease)
}

// Pending lists requests awaiting a human (approval center).
func (e *Engine) Pending() ([]*Request, error) { return e.store.List(StatusPending) }

// History lists decided/expired/cancelled requests, newest first,
// for the approval center's history section (who decided, why).
func (e *Engine) History(limit int) ([]*Request, error) {
	all, err := e.store.List("")
	if err != nil {
		return nil, err
	}
	out := make([]*Request, 0, len(all))
	for _, r := range all {
		if r.Status != StatusPending {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DecidedAt.After(out[j].DecidedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// Get returns one request.
func (e *Engine) Get(id string) (*Request, bool, error) { return e.store.Get(id) }

func (e *Engine) wake(id string) {
	e.mu.Lock()
	chans := e.waiters[id]
	delete(e.waiters, id)
	e.mu.Unlock()
	for _, ch := range chans {
		close(ch)
	}
}

func (e *Engine) notify(r *Request) {
	if e.OnChange != nil {
		cp := *r
		e.OnChange(&cp)
	}
}
