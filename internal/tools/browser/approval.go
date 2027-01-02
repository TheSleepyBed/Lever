package browser

// Phase 5: approval closed loop with TOCTOU binding.
//
// A high-risk action no longer dead-ends at needs_approval, and
// approval is never a caller-supplied boolean an agent can fill
// in. When classification requires approval, the server records
// a pending approval bound to everything that defines the act:
// owner, session, tool, a hash of the exact arguments (typed
// text contributes only its hash+length, never its content),
// snapshot id + ref, the live element identity observed at
// classification time, and the page URL. The human approves or
// rejects that record in the browser page (owner session only;
// the agent token cannot reach the decision endpoint). The
// agent then retries the identical call: the server re-probes
// the live element and page, and only if every bound field
// still matches does it consume the approval (exactly once) and
// dispatch. Changed arguments, a changed element, a moved page
// or an expired/rejected record all fail closed with a fresh
// needs_approval — approval can never be replayed onto a
// different act than the one the human saw.

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"lever/internal/infrastructure/errcode"
)

// approvalTTL bounds how long a pending/approved record stays
// usable; after it the act must be re-requested and re-approved.
const approvalTTL = 10 * time.Minute

// PendingApproval is the user-visible approval record. It never
// carries typed text, file contents or URL query strings.
type PendingApproval struct {
	ID         string `json:"approval_id"`
	Tool       string `json:"tool"`
	SessionID  string `json:"session_id"`
	OwnerKind  string `json:"owner_kind,omitempty"`
	OwnerAgent string `json:"owner_agent_id,omitempty"`
	OwnerTask  string `json:"owner_task_id,omitempty"`
	Reason     string `json:"reason"`
	Target     string `json:"target,omitempty"` // live element summary, untrusted page text
	PageURL    string `json:"page_url,omitempty"`
	// SnapshotID/Ref identify the bound observation element for
	// the browser page (Phase 7). The args/identity hashes stay
	// private: an args hash over typed text would be an offline
	// guessing oracle for a password.
	SnapshotID string    `json:"snapshot_id,omitempty"`
	Ref        int       `json:"ref,omitempty"`
	State      string    `json:"state"` // pending | approved | rejected | consumed | expired | invalidated
	CreatedAt  time.Time `json:"created_at"`
	ExpiresAt  time.Time `json:"expires_at"`

	ownerKey   string
	argsHash   string
	snapshotID string
	ref        int
	identity   string // hash of live element identity + page URL
	// replay re-executes the exact approved call server-side
	// the moment the human approves, so approval itself is the
	// execution trigger (the agent need not retry). In-memory
	// only, never serialised; cleared on decision/expiry paths
	// that drop the record. Captured typed text lives only in
	// this closure until decision or TTL prune.
	replay func() error
}

type approvalStore struct {
	mu   sync.Mutex
	byID map[string]*PendingApproval
}

func newApprovalStore() *approvalStore {
	return &approvalStore{byID: map[string]*PendingApproval{}}
}

// approvalBinding is everything an approval is bound to.
type approvalBinding struct {
	owner      Owner
	sessionID  string
	tool       string
	argsHash   string
	snapshotID string
	ref        int
	identity   string
	reason     string
	target     string
	pageURL    string
	replay     func() error
}

// hashArgs canonicalises tool arguments for binding. Values are
// hashed, never stored: a password being typed contributes its
// hash and length only.
func hashArgs(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%d:%s;", len(p), p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// elementIdentity hashes the live element descriptor + page URL:
// the exact thing classification saw. Any material change (tag,
// type, text, label, href, password-ness, page) changes it.
// Disabled is deliberately excluded: send/pay buttons flip
// disabled as the user/agent types, and that flip must not
// invalidate an approval for the same element.
func elementIdentity(el Element, pageURL string) string {
	return hashArgs(el.Tag, el.Role, el.Type,
		cleanPageText(el.Text, 120), cleanPageText(el.Label, 120),
		cleanPageText(el.Placeholder, 80), el.Autocomplete,
		sanitizeHref(el.Href), fmt.Sprint(el.IsPassword),
		sanitizeHref(pageURL))
}

func (s *approvalStore) pruneLocked(now time.Time) {
	for id, a := range s.byID {
		if now.After(a.ExpiresAt) && a.State != "consumed" {
			a.State = "expired"
			a.replay = nil
		}
		// Keep the table bounded: terminal records older than
		// the TTL are dropped.
		if (a.State == "consumed" || a.State == "rejected" ||
			a.State == "expired" || a.State == "invalidated") &&
			now.After(a.ExpiresAt.Add(approvalTTL)) {
			delete(s.byID, id)
		}
	}
	if len(s.byID) > 128 {
		// Drop oldest terminal records first.
		var terminal []*PendingApproval
		for _, a := range s.byID {
			if a.State != "pending" && a.State != "approved" {
				terminal = append(terminal, a)
			}
		}
		sort.Slice(terminal, func(i, j int) bool {
			return terminal[i].CreatedAt.Before(terminal[j].CreatedAt)
		})
		for _, a := range terminal {
			if len(s.byID) <= 128 {
				break
			}
			delete(s.byID, a.ID)
		}
	}
}

// request registers (or returns the existing identical) pending
// approval for a binding and returns its public record.
func (s *approvalStore) request(b approvalBinding) PendingApproval {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	for _, a := range s.byID {
		if a.State == "pending" && a.matches(b) {
			if b.replay != nil {
				a.replay = b.replay
			}
			return *a
		}
	}
	raw := make([]byte, 8)
	_, _ = rand.Read(raw)
	a := &PendingApproval{
		ID:         "bap-" + hex.EncodeToString(raw),
		Tool:       b.tool,
		SessionID:  b.sessionID,
		OwnerKind:  b.owner.Kind,
		OwnerAgent: b.owner.AgentID,
		OwnerTask:  b.owner.TaskID,
		Reason:     b.reason,
		Target:     cleanPageText(b.target, 160),
		PageURL:    sanitizeHref(b.pageURL),
		SnapshotID: b.snapshotID,
		Ref:        b.ref,
		State:      "pending",
		CreatedAt:  now,
		ExpiresAt:  now.Add(approvalTTL),
		ownerKey:   b.owner.key(),
		argsHash:   b.argsHash,
		snapshotID: b.snapshotID,
		ref:        b.ref,
		identity:   b.identity,
		replay:     b.replay,
	}
	s.byID[a.ID] = a
	return *a
}

func (a *PendingApproval) matches(b approvalBinding) bool {
	// snapshotID is not bound: re-snapshotting the same page
	// must not invalidate an approval. Element identity + ref
	// + args hash still pin the exact act.
	return a.ownerKey == b.owner.key() &&
		a.SessionID == b.sessionID &&
		a.Tool == b.tool &&
		a.argsHash == b.argsHash &&
		a.ref == b.ref &&
		a.identity == b.identity
}

// consumeApproved atomically consumes a user-approved record
// matching the binding exactly. It returns false when there is
// no such record (never requested, still pending, rejected,
// expired, already consumed, or any bound field changed) — the
// caller must then fail closed with a fresh needs_approval.
func (s *approvalStore) consumeApproved(b approvalBinding) bool {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	for _, a := range s.byID {
		if a.State == "approved" && a.matches(b) && now.Before(a.ExpiresAt) {
			a.State = "consumed"
			return true
		}
	}
	return false
}

// invalidateFor drops approved/pending records for one
// owner+session+tool whose identity no longer matches the live
// page (the act the human approved is no longer the act that
// would execute). Returns how many were invalidated.
func (s *approvalStore) invalidateStale(b approvalBinding) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, a := range s.byID {
		if (a.State == "approved" || a.State == "pending") &&
			a.ownerKey == b.owner.key() && a.SessionID == b.sessionID &&
			a.Tool == b.tool && a.argsHash == b.argsHash &&
			a.identity != b.identity {
			a.State = "invalidated"
			n++
		}
	}
	return n
}

// decide records the human's decision. Only pending records can
// be decided; deciding twice or after expiry fails.
func (s *approvalStore) decide(id string, approve bool) (PendingApproval, func() error, error) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	a, ok := s.byID[id]
	if !ok {
		return PendingApproval{}, nil, &Error{Code: errcode.BrowserNeedsApproval,
			Message: fmt.Sprintf("browser approval %q does not exist or was cleaned up", id)}
	}
	if a.State != "pending" {
		return *a, nil, &Error{Code: errcode.BrowserNeedsApproval,
			Message: fmt.Sprintf("browser approval %q is already %s and cannot be decided again", id, a.State)}
	}
	replay := a.replay
	a.replay = nil
	if approve {
		if replay != nil {
			// Server executes immediately; consumed up front
			// so an agent retry cannot double-execute.
			a.State = "consumed"
		} else {
			a.State = "approved"
			a.ExpiresAt = now.Add(approvalTTL)
		}
	} else {
		a.State = "rejected"
		replay = nil
	}
	return *a, replay, nil
}

// liveCount counts pending/approved records that have not
// expired: a human decision (or the agent's approved retry) is
// still outstanding, so the browser must not be recycled under
// it (stage-1 recycle guard).
func (s *approvalStore) liveCount() int {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	n := 0
	for _, a := range s.byID {
		if (a.State == "pending" || a.State == "approved") && now.Before(a.ExpiresAt) {
			n++
		}
	}
	return n
}

// list returns records newest-first (pending/approved first in
// practice because the UI filters; all states are returned so
// the user can see outcomes).
func (s *approvalStore) list() []PendingApproval {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	out := make([]PendingApproval, 0, len(s.byID))
	for _, a := range s.byID {
		out = append(out, *a)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	if len(out) > 32 {
		out = out[:32]
	}
	return out
}

// needsApprovalError builds the structured refusal, registering
// the pending record first. The message tells the agent exactly
// what happens next; the approval_id is not a capability (only
// the owner session can decide, and execution re-validates).
func (m *Manager) needsApprovalError(b approvalBinding) *Error {
	rec := m.approvals.request(b)
	m.appendLog(ActionLogEntry{Action: b.tool, SessionID: b.sessionID,
		Ref: b.ref, OK: false, Code: errcode.BrowserNeedsApproval,
		NeedsApproval: true,
		Detail:        redactDetail(b.reason+" approval_id="+rec.ID, 200)})
	return &Error{Code: errcode.BrowserNeedsApproval, NeedsApproval: true,
		Message: fmt.Sprintf("%s; human approval required (approval_id=%s). Stop and wait: when the user approves in the Lever browser page the server executes this exact call automatically — do not retry it; take a fresh snapshot afterwards to see the result",
			b.reason, rec.ID)}
}

// approvalGate is the single decision point every high-risk
// action passes through, immediately before dispatch, with the
// live element identity already re-probed:
//
//   - approved=true from the human frontend / an approved
//     workflow node: proceed (identity was still re-validated by
//     the caller against the snapshot).
//   - a user-approved pending record matching the binding
//     exactly: consume it once and proceed.
//   - otherwise: register/refresh the pending record and refuse.
//
// approved must never originate from agent arguments; the MCP
// and agent-token layers strip/force it false, and ExecuteToolAs
// ignores it for agent owners entirely.
func (m *Manager) approvalGate(b approvalBinding, approved bool) error {
	if approved {
		return nil
	}
	if m.approvals.consumeApproved(b) {
		m.appendLog(ActionLogEntry{Action: b.tool, SessionID: b.sessionID,
			Ref: b.ref, OK: true,
			Detail: "user-approved browser approval consumed (bound args/element/page re-validated)"})
		return nil
	}
	if n := m.approvals.invalidateStale(b); n > 0 {
		b.reason += " (previous approval invalidated: element/page changed since it was granted)"
	}
	return m.needsApprovalError(b)
}

// PendingApprovals returns approval records for the browser
// page. Owner-session only at the API layer.
func (m *Manager) PendingApprovals() []PendingApproval {
	if m.approvals == nil {
		return nil
	}
	return m.approvals.list()
}

// DecideApproval records the human decision on one record.
func (m *Manager) DecideApproval(id string, approve bool) (PendingApproval, error) {
	if err := m.checkEnabled(); err != nil {
		return PendingApproval{}, err
	}
	rec, replay, err := m.approvals.decide(strings.TrimSpace(id), approve)
	if err == nil {
		m.appendLog(ActionLogEntry{Action: "browser_approval_decision",
			SessionID: rec.SessionID, OK: true,
			Detail: fmt.Sprintf("approval_id=%s state=%s tool=%s", rec.ID, rec.State, rec.Tool)})
		if approve && replay != nil {
			go func() {
				if rerr := replay(); rerr != nil {
					m.appendLog(ActionLogEntry{Action: "browser_approval_replay",
						SessionID: rec.SessionID, OK: false, Code: errCode(rerr),
						Detail: redactDetail("approved action failed to execute: "+rerr.Error(), 200)})
				} else {
					m.appendLog(ActionLogEntry{Action: "browser_approval_replay",
						SessionID: rec.SessionID, OK: true,
						Detail: "approved action executed server-side on approval"})
				}
			}()
		}
	}
	return rec, err
}

// canonicalArgsHash hashes a generic args map deterministically
// (keys sorted, values JSON-encoded) for tools whose binding is
// the whole argument set.
func canonicalArgsHash(args map[string]any) string {
	keys := make([]string, 0, len(args))
	for k := range args {
		if k == "approved" || k == "owner_task_id" || k == "owner_agent_id" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys)*2)
	for _, k := range keys {
		raw, _ := json.Marshal(args[k])
		parts = append(parts, k, string(raw))
	}
	return hashArgs(parts...)
}
