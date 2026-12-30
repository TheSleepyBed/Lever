// Package approval is the approval-node engine (P1-11): requests
// suspend a workflow without holding the model lease and without
// blocking unrelated tasks. Timeout and rejection are fail-closed.
//
// The engine is storage-agnostic: Store is the persistence
// interface, MemoryStore the default, and the production
// repository is the approval_cards table (M12 step 5,
// infrastructure/approvalstore). Waiting is per-request, so
// one pending approval never serializes others. Stores that
// implement AtomicStore get cross-process compare-and-swap
// semantics: the first decision wins in the store itself,
// not just under this process's mutex.
//
// State ownership (ADR-0008): the transition table (state.go) and
// Engine.transition are the only way a request changes status;
// Create/Decide/Cancel/expiry all route through it.
package approval

import (
	"context"
	"crypto/rand"
	"encoding/binary"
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

// NodeApprovalID is the deterministic card id for a workflow
// node (ap_<wf>_<node>; ap_<node> when the workflow id is
// empty, which Create then rejects). One spelling site for
// handlers, the approval centre and scheduler summaries
// (M12 design §3.2).
func NodeApprovalID(workflowID, nodeID string) string {
	if workflowID == "" {
		return "ap_" + nodeID
	}
	return "ap_" + workflowID + "_" + nodeID
}

// AtomicStore is the consumer-side repository interface the
// engine prefers (M12 step 5): create-or-refresh and
// decision are single compare-and-swap operations in the
// store, so two processes deciding the same card produce
// exactly one winner. Stores without it (the legacy JSON
// registrystore, retained as read compat) keep the
// process-local Get/Put path under decideMu.
type AtomicStore interface {
	Store
	// CreateOrRefresh inserts a pending card, or refreshes a
	// still-pending card with the same id keeping its
	// original CreatedAt/ExpiresAt. A terminal card with the
	// same id is returned with an ErrIllegalTransition error
	// and never resurrected. A different pending card for the
	// same (workflow,node) is an error (one pending per node).
	CreateOrRefresh(req *Request) (*Request, error)
	// TransitionCAS moves a pending card to a terminal
	// status, stamping DecidedAt=at and the given
	// DecidedBy/Reason. won=false (with the current card)
	// means another decision landed first.
	TransitionCAS(id string, to Status, by, reason string, at time.Time) (card *Request, won bool, err error)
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

func (s *MemoryStore) CreateOrRefresh(req *Request) (*Request, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.items[req.ID]; ok {
		if existing.Status != StatusPending {
			cp := *existing
			return &cp, fmt.Errorf("approval: request %q already %s: %w",
				req.ID, existing.Status, ErrIllegalTransition)
		}
		cp := *req
		cp.CreatedAt = existing.CreatedAt
		cp.ExpiresAt = existing.ExpiresAt
		cp.Status = StatusPending
		s.items[req.ID] = &cp
		out := cp
		return &out, nil
	}
	for _, other := range s.items {
		if other.Status == StatusPending &&
			other.WorkflowID == req.WorkflowID && other.NodeID == req.NodeID {
			return nil, fmt.Errorf("approval: node %s/%s already has pending request %q",
				req.WorkflowID, req.NodeID, other.ID)
		}
	}
	cp := *req
	cp.Status = StatusPending
	s.items[req.ID] = &cp
	out := cp
	return &out, nil
}

func (s *MemoryStore) TransitionCAS(id string, to Status, by, reason string, at time.Time) (*Request, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, ok := s.items[id]
	if !ok {
		return nil, false, nil
	}
	if existing.Status != StatusPending {
		cp := *existing
		return &cp, false, nil
	}
	cp := *existing
	cp.Status = to
	cp.DecidedBy = by
	cp.Reason = reason
	cp.DecidedAt = at
	s.items[id] = &cp
	out := cp
	return &out, true, nil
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
	// Generated ids are apr-<unix>-<seq>; seed seq randomly
	// per process so a restart inside the same second cannot
	// collide with a terminal card from the previous process
	// (M12 design §3.2; the id shape is unchanged).
	var seed [4]byte
	_, _ = rand.Read(seed[:])
	return &Engine{store: store, waiters: map[string][]chan struct{}{},
		seq: int(binary.BigEndian.Uint32(seed[:]) & 0x7fffffff)}
}

func (e *Engine) atomic() (AtomicStore, bool) {
	a, ok := e.store.(AtomicStore)
	return a, ok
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
	if atomic, ok := e.atomic(); ok {
		// "" -> pending entry; the store's CAS decides
		// refresh-vs-terminal-conflict atomically, including
		// against another process.
		req.Status = StatusPending
		if req.CreatedAt.IsZero() {
			req.CreatedAt = time.Now()
		}
		if req.ExpiresAt.IsZero() && e.DefaultTimeout > 0 {
			req.ExpiresAt = req.CreatedAt.Add(e.DefaultTimeout)
		}
		stored, err := atomic.CreateOrRefresh(&req)
		if err != nil {
			return stored, err
		}
		e.notify(stored)
		return stored, nil
	}
	from := Status("")
	if existing, found, err := e.store.Get(req.ID); err == nil && found {
		from = existing.Status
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
			return existing, fmt.Errorf("approval: request %q already %s: %w",
				req.ID, existing.Status, ErrIllegalTransition)
		}
	}
	// New card ("" -> pending) or refresh of a still-pending card
	// (pending -> pending); a decided card was refused above.
	req.Status = from
	if err := e.transition(&req, StatusPending); err != nil {
		return nil, err
	}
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

// transition is the only approval status mutation entry
// (ADR-0008): it validates against the table (state.go) before
// writing, so an illegal move is refused instead of persisted.
// Creation ("" -> pending) is the entry into the machine, not a
// transition between states. DecidedAt is stamped on every move
// out of pending. Callers hold decideMu and persist via the store.
func (e *Engine) transition(req *Request, to Status) error {
	if req.Status == "" && to == StatusPending {
		req.Status = to
		return nil
	}
	if err := CheckTransition(req.Status, to); err != nil {
		return err
	}
	req.Status = to
	if to != StatusPending {
		req.DecidedAt = time.Now()
	}
	return nil
}

// Decide records a human decision. Deciding an already-decided
// request is an error (the first decision stands — across
// processes too, via the store CAS when available).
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
		return nil, fmt.Errorf("approval: request %q already %s: %w",
			id, req.Status, ErrIllegalTransition)
	}
	if !req.ExpiresAt.IsZero() && time.Now().After(req.ExpiresAt) {
		expired, err := e.transitionCard(req, StatusExpired, req.DecidedBy,
			"approval timed out (fail-closed)")
		if err != nil {
			return nil, err
		}
		if expired.Status != StatusExpired {
			// Another process decided first; its decision stands.
			return nil, fmt.Errorf("approval: request %q already %s: %w",
				id, expired.Status, ErrIllegalTransition)
		}
		return nil, fmt.Errorf("approval: request %q expired at %s", id, req.ExpiresAt.Format(time.RFC3339))
	}
	to := StatusRejected
	if approved {
		to = StatusApproved
	}
	decided, err := e.transitionCard(req, to, by, reason)
	if err != nil {
		return nil, err
	}
	if decided.Status != to {
		return nil, fmt.Errorf("approval: request %q already %s: %w",
			id, decided.Status, ErrIllegalTransition)
	}
	return decided, nil
}

// transitionCard moves a pending card to a terminal status
// through the state machine and the store, waking waiters
// and notifying on success. When another writer decided
// first it returns that winning card (Status != to) without
// waking/notifying again. Caller holds decideMu.
func (e *Engine) transitionCard(req *Request, to Status, by, reason string) (*Request, error) {
	if err := CheckTransition(req.Status, to); err != nil {
		return nil, err
	}
	if atomic, ok := e.atomic(); ok {
		card, won, err := atomic.TransitionCAS(req.ID, to, by, reason, time.Now())
		if err != nil {
			return nil, err
		}
		if card == nil {
			return nil, fmt.Errorf("approval: request %q not found", req.ID)
		}
		if won {
			e.wake(req.ID)
			e.notify(card)
		}
		return card, nil
	}
	cp := *req
	if err := e.transition(&cp, to); err != nil {
		return nil, err
	}
	cp.DecidedBy = by
	cp.Reason = reason
	if err := e.store.Put(&cp); err != nil {
		return nil, err
	}
	e.wake(cp.ID)
	e.notify(&cp)
	return &cp, nil
}

// NotifyDecided wakes waiters and fires OnChange for a card
// decided outside Engine.Decide — the approval centre's
// decision transaction (card + node_runs in one BEGIN
// IMMEDIATE) commits in the repository, then reports here so
// Wait/OnChange semantics match a plain Decide.
func (e *Engine) NotifyDecided(req *Request) {
	if req == nil {
		return
	}
	e.wake(req.ID)
	e.notify(req)
}

// Cancel withdraws a pending request (workflow cancelled).
// Cancelling a decided card is an idempotent no-op returning
// the card — including when the decision landed in another
// process first (CAS loser).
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
	return e.transitionCard(req, StatusCancelled, req.DecidedBy, req.Reason)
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
					expired, _ := e.transitionCard(cur, StatusExpired,
						cur.DecidedBy, "approval timed out (fail-closed)")
					e.decideMu.Unlock()
					if expired != nil && expired.Status == StatusApproved {
						return true, nil
					}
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
