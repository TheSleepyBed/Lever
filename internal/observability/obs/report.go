package obs

import (
	"sort"
	"time"
)

// ModelUsage is the plain-data mirror of the Model Gateway's Stats
// (ADR-0002/0003), declared here so observability can aggregate it
// without importing the gateway (the gateway imports obs for trace
// correlation; the reverse would cycle). The API layer adapts
// gateway.Stats into this shape — field for field, no recomputation:
// gateway accounting stays authoritative.
type ModelUsage struct {
	Calls            int64                 `json:"calls"`
	Probes           int64                 `json:"probes"`
	ExternalNotes    int64                 `json:"external_notes"`
	Errors           int64                 `json:"errors"`
	PromptTokens     int64                 `json:"prompt_tokens"`
	CompletionTokens int64                 `json:"completion_tokens"`
	TotalDurationMs  int64                 `json:"total_duration_ms"`
	LastHolder       string                `json:"last_holder,omitempty"`
	LastErrorClass   string                `json:"last_error_class,omitempty"`
	Models           map[string]ModelUsage `json:"models,omitempty"`
}

// ApprovalAuditEntry is one approval card's audit line: who/when/
// what outcome, correlated by the existing workflow/node/task ids.
// Detail/files/commands/reason are deliberately excluded (they live
// on the approval centre's own authenticated surface); this is the
// cross-cutting audit view.
type ApprovalAuditEntry struct {
	ID         string `json:"id"`
	WorkflowID string `json:"workflow_id,omitempty"`
	NodeID     string `json:"node_id,omitempty"`
	TaskID     string `json:"task_id,omitempty"`
	Status     string `json:"status"`
	Risk       string `json:"risk,omitempty"`
	DecidedBy  string `json:"decided_by,omitempty"`
	CreatedAt  string `json:"created_at,omitempty"` // RFC3339
	DecidedAt  string `json:"decided_at,omitempty"` // RFC3339
}

// Providers are the aggregate query's data sources, injected by the
// composition/API layer (same pattern as wiki.Indexer, ADR-0009):
// observability owns the query shape, each subsystem keeps owning
// its numbers. Any provider may be nil (partial assembly); the
// corresponding report section is then empty, never an error.
type Providers struct {
	Model     func() (ModelUsage, bool) // gateway Stats; bool=false = unwired
	Approvals func() []ApprovalAuditEntry
	Metrics   func() map[string]any // obs.Metrics Snapshot (+ bus drops etc.)
	Recorder  *Recorder
}

// Report is the one-place answer to "token / duration / errors /
// approval audit / what happened in this chain" (ADR-0010):
// gateway totals, approval audit, process metrics and the retained
// correlated records, in a single shape for the API and the
// diagnostics bundle.
type Report struct {
	GeneratedAt string         `json:"generated_at"`
	Query       QueryEcho      `json:"query"`
	Model       *ModelUsage    `json:"model,omitempty"`
	Approvals   ApprovalReport `json:"approvals"`
	Metrics     map[string]any `json:"metrics,omitempty"`
	Records     []Record       `json:"records"`
	Summary     Summary        `json:"record_summary"`
}

// QueryEcho reflects the filter a Report was collected with, so a
// saved diagnostics bundle is self-describing.
type QueryEcho struct {
	TraceID    string `json:"trace_id,omitempty"`
	TaskID     string `json:"task_id,omitempty"`
	WorkflowID string `json:"workflow_id,omitempty"`
	NodeID     string `json:"node_id,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
	ApprovalID string `json:"approval_id,omitempty"`
	Kind       string `json:"kind,omitempty"`
	ErrorsOnly bool   `json:"errors_only,omitempty"`
	Limit      int    `json:"limit,omitempty"`
}

// ApprovalReport counts every provided audit entry by status and
// lists the most recent ones (newest first, capped).
type ApprovalReport struct {
	Counts map[string]int       `json:"counts"`
	Recent []ApprovalAuditEntry `json:"recent"`
}

const maxApprovalRecent = 50

// Collect assembles a Report from the injected providers. It is a
// pure read: no subsystem state is mutated, and a missing provider
// degrades its section to empty rather than failing the query —
// observability must never take the daemon down with it.
func Collect(p Providers, q Query) Report {
	rep := Report{
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		Query: QueryEcho{
			TraceID: q.TraceID, TaskID: q.TaskID, WorkflowID: q.WorkflowID,
			NodeID: q.NodeID, SessionID: q.SessionID, ApprovalID: q.ApprovalID,
			Kind: q.Kind, ErrorsOnly: q.ErrorsOnly, Limit: q.Limit,
		},
		Approvals: ApprovalReport{Counts: map[string]int{}, Recent: []ApprovalAuditEntry{}},
		Records:   []Record{},
	}
	if p.Model != nil {
		if usage, ok := p.Model(); ok {
			u := usage
			rep.Model = &u
		}
	}
	if p.Approvals != nil {
		entries := p.Approvals()
		for _, e := range entries {
			rep.Approvals.Counts[e.Status]++
		}
		// Newest first by decided (falling back to created);
		// RFC3339 strings sort lexicographically.
		sort.SliceStable(entries, func(i, j int) bool {
			ki, kj := entries[i].DecidedAt, entries[j].DecidedAt
			if ki == "" {
				ki = entries[i].CreatedAt
			}
			if kj == "" {
				kj = entries[j].CreatedAt
			}
			return ki > kj
		})
		if len(entries) > maxApprovalRecent {
			entries = entries[:maxApprovalRecent]
		}
		if entries != nil {
			rep.Approvals.Recent = entries
		}
	}
	if p.Metrics != nil {
		rep.Metrics = p.Metrics()
	}
	if p.Recorder != nil {
		if recs := p.Recorder.Query(q); recs != nil {
			rep.Records = recs
		}
		rep.Summary = p.Recorder.Summary()
	} else {
		rep.Summary = Summary{ByKind: map[string]int{}}
	}
	return rep
}
