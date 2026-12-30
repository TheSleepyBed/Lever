// Package observability is the application layer for the
// observability aggregate query (ADR-0010, migration M7): it
// adapts the existing sources into obs.Providers — gateway
// Stats stay authoritative for model accounting, the approval
// sources (via app/approvals) stay authoritative for the audit,
// metrics/bus stay as they were. Nothing is recomputed or
// mutated here.
package observability

import (
	appapprovals "lever/internal/app/approvals"
	"lever/internal/model/gateway"
	"lever/internal/observability/obs"
)

// Service is the aggregate-query use case. Any subsystem may be
// nil in partial assemblies; unwired sections come back empty.
type Service struct {
	Gateway   *gateway.Gateway
	Approvals *appapprovals.Service
	Recorder  *obs.Recorder
	Metrics   *obs.Metrics
	Bus       *obs.Bus
	// QueueDepth / PendingApprovals are late-bound facts from
	// the workflow/approval services; nil = zero.
	QueueDepth       func() int
	PendingApprovals func() int
}

// Report assembles the aggregate for one query.
func (s *Service) Report(query obs.Query) obs.Report {
	return obs.Collect(obs.Providers{
		Model: func() (obs.ModelUsage, bool) {
			if s.Gateway == nil {
				return obs.ModelUsage{}, false
			}
			return modelUsageDTO(s.Gateway.Stats()), true
		},
		Approvals: func() []obs.ApprovalAuditEntry {
			if s.Approvals == nil {
				return []obs.ApprovalAuditEntry{}
			}
			return s.Approvals.AuditEntries()
		},
		Metrics: func() map[string]any {
			snap := map[string]any{}
			if s.Metrics != nil {
				snap = s.Metrics.Snapshot()
			}
			if s.Bus != nil {
				snap["bus_dropped"] = s.Bus.Dropped()
			}
			if s.QueueDepth != nil {
				snap["queue_depth"] = s.QueueDepth()
			} else {
				snap["queue_depth"] = 0
			}
			if s.PendingApprovals != nil {
				snap["pending_approvals"] = s.PendingApprovals()
			} else {
				snap["pending_approvals"] = 0
			}
			return snap
		},
		Recorder: s.Recorder,
	}, query)
}

// modelUsageDTO mirrors gateway.Stats field for field (flat
// aggregate + per-model breakdown, ADR-0003).
func modelUsageDTO(st gateway.Stats) obs.ModelUsage {
	out := obs.ModelUsage{
		Calls: st.Calls, Probes: st.Probes, ExternalNotes: st.ExternalNotes,
		Errors: st.Errors, PromptTokens: st.PromptTokens,
		CompletionTokens: st.CompletionTokens, TotalDurationMs: st.TotalDurationMs,
		LastHolder: st.LastHolder, LastErrorClass: string(st.LastClass),
	}
	if len(st.Models) > 0 {
		out.Models = make(map[string]obs.ModelUsage, len(st.Models))
		for id, ms := range st.Models {
			out.Models[id] = obs.ModelUsage{
				Calls: ms.Calls, Probes: ms.Probes, ExternalNotes: ms.ExternalNotes,
				Errors: ms.Errors, PromptTokens: ms.PromptTokens,
				CompletionTokens: ms.CompletionTokens, TotalDurationMs: ms.TotalDurationMs,
				LastHolder: ms.LastHolder, LastErrorClass: string(ms.LastClass),
			}
		}
	}
	return out
}
