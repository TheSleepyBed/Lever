package workflow

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

// SideEffectState records what is known about a node's side effect
// (P1-09). After a crash/restart, "started" with no receipt means the
// effect may or may not have happened: that is unknown, and unknown
// goes to a human — it is never auto-retried.
type SideEffectState string

const (
	EffectNone      SideEffectState = "none"      // not attempted
	EffectStarted   SideEffectState = "started"   // attempt began, no receipt yet
	EffectCommitted SideEffectState = "committed" // receipt recorded
	EffectFailed    SideEffectState = "failed"    // failed before/without effect
	EffectUnknown   SideEffectState = "unknown"   // may have happened; human must check
)

// SideEffectRecord is one durable record keyed by idempotency key.
type SideEffectRecord struct {
	Key        string          `json:"key"`
	WorkflowID string          `json:"workflow_id"`
	NodeID     string          `json:"node_id"`
	InputHash  string          `json:"input_hash"`
	State      SideEffectState `json:"state"`
	Result     *Envelope       `json:"result,omitempty"`
	UpdatedAt  time.Time       `json:"updated_at"`
}

// SideEffectStore is the persistence interface for side-effect records.
// The SQLite storage layer implements it; MemorySideEffectStore is the
// default. Implementations must make Put atomic per key.
type SideEffectStore interface {
	Get(key string) (*SideEffectRecord, bool, error)
	Put(rec *SideEffectRecord) error
	List(workflowID string) ([]*SideEffectRecord, error)
}

// MemorySideEffectStore is the in-memory default store.
type MemorySideEffectStore struct {
	mu   sync.Mutex
	recs map[string]*SideEffectRecord
}

func NewMemorySideEffectStore() *MemorySideEffectStore {
	return &MemorySideEffectStore{recs: map[string]*SideEffectRecord{}}
}

func (s *MemorySideEffectStore) Get(key string) (*SideEffectRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.recs[key]
	if !ok {
		return nil, false, nil
	}
	cp := *rec
	return &cp, true, nil
}

func (s *MemorySideEffectStore) Put(rec *SideEffectRecord) error {
	if rec == nil || rec.Key == "" {
		return fmt.Errorf("workflow: side-effect record requires a key")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *rec
	cp.UpdatedAt = time.Now()
	s.recs[rec.Key] = &cp
	return nil
}

func (s *MemorySideEffectStore) List(workflowID string) ([]*SideEffectRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*SideEffectRecord
	for _, rec := range s.recs {
		if workflowID == "" || rec.WorkflowID == workflowID {
			cp := *rec
			out = append(out, &cp)
		}
	}
	return out, nil
}

// RetryDecision is the safe-retry verdict for a node (P1-09).
type RetryDecision string

const (
	RetrySafe       RetryDecision = "safe"        // may run (again)
	RetryDedup      RetryDecision = "dedup"       // already committed; reuse receipt
	RetryNeedsHuman RetryDecision = "needs_human" // uncertain; do not auto-run
	RetryForbidden  RetryDecision = "forbidden"   // destructive: never auto-run
)

// DecideRetry judges whether a node may execute given its recorded
// side-effect state. Rules:
//
//	read_only                     -> always safe
//	destructive                   -> forbidden (approval-gated elsewhere, never auto)
//	committed (same input hash)   -> dedup: return the recorded receipt
//	committed (different inputs)  -> needs_human: key reuse with new inputs
//	started / unknown             -> needs_human: effect may have happened
//	none / failed                 -> safe
func DecideRetry(n Node, rec *SideEffectRecord, inputHash string) RetryDecision {
	eff := n.EffectiveSideEffect()
	if eff == SideEffectReadOnly {
		return RetrySafe
	}
	if eff == SideEffectDestructive {
		return RetryForbidden
	}
	if rec == nil {
		return RetrySafe
	}
	switch rec.State {
	case EffectCommitted:
		if rec.InputHash == inputHash {
			return RetryDedup
		}
		return RetryNeedsHuman
	case EffectStarted, EffectUnknown:
		return RetryNeedsHuman
	default: // none, failed
		return RetrySafe
	}
}

// IdempotencyKeyFor returns the node's declared key or derives a stable
// one from workflow + node + input hash, so a restart/resubmit of the
// same work collides with the original record instead of re-running.
func IdempotencyKeyFor(workflowID string, n Node, inputHash string) string {
	if n.IdempotencyKey != "" {
		return n.IdempotencyKey
	}
	return workflowID + ":" + n.ID + ":" + inputHash
}

// InputHash hashes resolved inputs deterministically (JSON with sorted
// keys via encoding/json map ordering).
func InputHash(inputs map[string]any) string {
	raw, err := json.Marshal(inputs)
	if err != nil {
		raw = []byte(fmt.Sprint(inputs))
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

// SubmissionRegistry deduplicates whole-workflow submissions (P1-09:
// duplicate submit returns the original run instead of a second one).
type SubmissionRegistry interface {
	// Claim atomically registers key->runID. It returns the existing
	// runID and false if the key was already claimed.
	Claim(key, runID string) (existing string, claimed bool, err error)
	Lookup(key string) (string, bool, error)
}

// MemorySubmissionRegistry is the in-memory default.
type MemorySubmissionRegistry struct {
	mu   sync.Mutex
	seen map[string]string
}

func NewMemorySubmissionRegistry() *MemorySubmissionRegistry {
	return &MemorySubmissionRegistry{seen: map[string]string{}}
}

func (r *MemorySubmissionRegistry) Claim(key, runID string) (string, bool, error) {
	if key == "" {
		return "", false, fmt.Errorf("workflow: submission key is required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, ok := r.seen[key]; ok {
		return existing, false, nil
	}
	r.seen[key] = runID
	return runID, true, nil
}

func (r *MemorySubmissionRegistry) Lookup(key string) (string, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	runID, ok := r.seen[key]
	return runID, ok, nil
}

// RecoverUnknown scans records after a restart: any record left in
// "started" (process died mid-node) is demoted to "unknown" so it is
// routed to a human instead of being silently retried. Returns the
// demoted records.
func RecoverUnknown(store SideEffectStore, workflowID string) ([]*SideEffectRecord, error) {
	recs, err := store.List(workflowID)
	if err != nil {
		return nil, err
	}
	var demoted []*SideEffectRecord
	for _, rec := range recs {
		if rec.State == EffectStarted {
			rec.State = EffectUnknown
			if err := store.Put(rec); err != nil {
				return demoted, err
			}
			demoted = append(demoted, rec)
		}
	}
	return demoted, nil
}
