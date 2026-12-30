package obs

import (
	"sync"
	"sync/atomic"
	"time"
)

// Record kinds: the observable steps of one chain plus bus
// events and browser page errors. Kind values are stable
// machine vocabulary.
const (
	KindModel        = "model"         // one Model Gateway request/probe/external occupancy
	KindTool         = "tool"          // one Tool Adapter invocation
	KindAgent        = "agent"         // one agent-kernel session (Dispatch attempt)
	KindApproval     = "approval"      // one approval-card transition
	KindEvent        = "event"         // one bus event (task/node/workflow/watchdog/...)
	KindBrowserError = "browser_error" // one page console/log/network/navigation error (tools/browser)
)

// Record is one observed step, correlated by Trace (existing ids
// only, ADR-0010). It deliberately carries no payloads: no prompts,
// no tool inputs/outputs, no approval detail — only identity,
// timing, token counts, status and error code, so the aggregate
// query is safe to expose to the authenticated operator UI and to
// include in diagnostics bundles.
type Record struct {
	At               time.Time `json:"at"`
	Kind             string    `json:"kind"`
	Name             string    `json:"name,omitempty"`   // chat|probe|file/read|session|pending|task_completed|...
	Status           string    `json:"status,omitempty"` // ok|failed|needs_approval|pending|approved|...
	ErrorCode        string    `json:"error_code,omitempty"`
	DurationMs       int64     `json:"duration_ms,omitempty"`
	PromptTokens     int64     `json:"prompt_tokens,omitempty"`
	CompletionTokens int64     `json:"completion_tokens,omitempty"`
	Detail           string    `json:"detail,omitempty"` // short, non-sensitive (risk level, decided_by, level/code)
	Trace            Trace     `json:"trace"`
	TraceID          string    `json:"trace_id,omitempty"` // derived: Trace.ID()
}

// Query filters records. Empty fields match everything; TraceID
// matches ANY id field of a record (task/workflow/node/session/
// approval/parent/holder), so an operator can start from whichever
// id they have. TaskID also matches ParentTaskID, so querying a
// dispatching task surfaces its sub-tasks' steps.
type Query struct {
	TraceID    string
	TaskID     string
	WorkflowID string
	NodeID     string
	SessionID  string
	ApprovalID string
	Kind       string
	ErrorsOnly bool
	Limit      int // <=0 = default cap; most recent N, returned chronologically
}

const (
	defaultRecordCap  = 2048
	defaultQueryLimit = 200
	maxQueryLimit     = 2048
)

// Recorder is a bounded in-process ring of recent Records: the
// retained half of observability that bus events (fan-out only) and
// aggregate stats (totals only) never had. Eviction is counted
// (Dropped) so loss is observable instead of silent, same posture
// as Bus.Dropped.
//
// A Recorder built by NewRecorder is memory-only. One built by
// NewPersistentRecorder (record_persist.go) additionally appends
// every record to a bounded JSONL file via a background writer and
// reloads the retained history into the ring at startup, so the
// chain survives a daemon restart; persistence failures degrade
// to memory-only and are counted (PersistErrors/PersistDropped),
// never blocking or failing Add.
type Recorder struct {
	mu      sync.Mutex
	cap     int
	buf     []Record // chronological, oldest first
	dropped uint64

	// Persistence (nil queue = memory-only). queue/done/writer are
	// set once by NewPersistentRecorder before the Recorder is
	// shared; closed/enqueued are guarded by mu. Enqueue happens
	// under mu (non-blocking) so file order matches ring order and
	// Close can safely close the queue after setting closed.
	queue    chan persistItem
	done     chan struct{}
	writer   *persistWriter
	closed   bool
	enqueued uint64 // records successfully handed to the writer

	// Flush barrier: the writer advances processed (under procMu,
	// broadcasting procCond) after each queued record is handled
	// (written or failed); Flush waits for processed to reach the
	// enqueued snapshot it took.
	procMu    sync.Mutex
	procCond  *sync.Cond
	processed uint64

	closeOnce      sync.Once
	persistErrors  atomic.Uint64
	persistDropped atomic.Uint64
}

// NewRecorder builds a Recorder retaining at most cap records
// (<=0 = 2048).
func NewRecorder(cap int) *Recorder {
	if cap <= 0 {
		cap = defaultRecordCap
	}
	return &Recorder{cap: cap}
}

// Add appends one record, stamping At/TraceID when unset. Safe on
// a nil Recorder (unwired assemblies simply do not record) and
// safe for concurrent use. It never blocks on anything but the
// ring mutex — persistence is a non-blocking hand-off to the
// background writer (a full queue drops the disk copy, counted in
// PersistDropped, and keeps the ring copy) — so it is usable as
// an observer callback from the gateway/adapter hot paths.
func (r *Recorder) Add(rec Record) {
	if r == nil {
		return
	}
	if rec.At.IsZero() {
		rec.At = time.Now()
	}
	if rec.TraceID == "" {
		rec.TraceID = rec.Trace.ID()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.buf) >= r.cap {
		// Evict the oldest chunk at once to keep Add amortized
		// O(1) instead of shifting on every record once full.
		drop := r.cap / 8
		if drop < 1 {
			drop = 1
		}
		if drop > len(r.buf) {
			drop = len(r.buf)
		}
		r.buf = append(r.buf[:0], r.buf[drop:]...)
		r.dropped += uint64(drop)
	}
	r.buf = append(r.buf, rec)
	r.enqueuePersistLocked(rec)
}

// Dropped returns how many records were evicted by the cap.
func (r *Recorder) Dropped() uint64 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dropped
}

// Len returns how many records are currently retained.
func (r *Recorder) Len() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.buf)
}

func (q Query) matches(rec Record) bool {
	tr := rec.Trace
	if q.TraceID != "" {
		ids := []string{tr.TaskID, tr.ParentTaskID, tr.WorkflowID, tr.NodeID,
			tr.SessionID, tr.ApprovalID, tr.Holder, rec.TraceID}
		found := false
		for _, id := range ids {
			if id == q.TraceID {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	if q.TaskID != "" && tr.TaskID != q.TaskID && tr.ParentTaskID != q.TaskID {
		return false
	}
	if q.WorkflowID != "" && tr.WorkflowID != q.WorkflowID {
		return false
	}
	if q.NodeID != "" && tr.NodeID != q.NodeID {
		return false
	}
	if q.SessionID != "" && tr.SessionID != q.SessionID {
		return false
	}
	if q.ApprovalID != "" && tr.ApprovalID != q.ApprovalID {
		return false
	}
	if q.Kind != "" && rec.Kind != q.Kind {
		return false
	}
	if q.ErrorsOnly && rec.ErrorCode == "" && rec.Status != "failed" {
		return false
	}
	return true
}

// Query returns matching records chronologically (oldest first, so
// a chain reads top-down), capped to the most recent Limit.
func (r *Recorder) Query(q Query) []Record {
	if r == nil {
		return nil
	}
	limit := q.Limit
	if limit <= 0 {
		limit = defaultQueryLimit
	}
	if limit > maxQueryLimit {
		limit = maxQueryLimit
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Record
	for _, rec := range r.buf {
		if q.matches(rec) {
			out = append(out, rec)
		}
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// Summary aggregates the retained records: counts by kind and by
// error code, plus eviction/retention counters. Token/duration
// totals are NOT summed here — the Model Gateway Stats are the
// authoritative accounting; this is the error/kind overview.
type Summary struct {
	Retained    int            `json:"retained"`
	Dropped     uint64         `json:"dropped"`
	ByKind      map[string]int `json:"by_kind"`
	ByErrorCode map[string]int `json:"by_error_code,omitempty"`
	Errors      int            `json:"errors"`
	// PersistErrors counts failed disk writes/loads of a
	// persistent Recorder; PersistDropped counts records whose
	// disk copy was dropped because the writer queue was full
	// (or the Recorder was already closed). Both stay 0 for a
	// memory-only Recorder, and both are omitted then.
	PersistErrors  uint64 `json:"persist_errors,omitempty"`
	PersistDropped uint64 `json:"persist_dropped,omitempty"`
}

func (r *Recorder) Summary() Summary {
	s := Summary{ByKind: map[string]int{}, ByErrorCode: map[string]int{}}
	if r == nil {
		return s
	}
	s.PersistErrors = r.persistErrors.Load()
	s.PersistDropped = r.persistDropped.Load()
	r.mu.Lock()
	defer r.mu.Unlock()
	s.Retained = len(r.buf)
	s.Dropped = r.dropped
	for _, rec := range r.buf {
		s.ByKind[rec.Kind]++
		if rec.ErrorCode != "" {
			s.ByErrorCode[rec.ErrorCode]++
			s.Errors++
		} else if rec.Status == "failed" {
			s.Errors++
		}
	}
	if len(s.ByErrorCode) == 0 {
		s.ByErrorCode = nil
	}
	return s
}
