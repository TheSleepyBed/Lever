package api

// Observability aggregate query (ADR-0010): the aggregation
// lives in internal/app/observability; this handler only parses
// filters and writes the report.

import (
	"net/http"
	"strconv"

	"lever/internal/observability/obs"
)

// handleObservability serves GET /api/observability with optional
// filters: trace_id (matches any existing id), task_id,
// workflow_id, node_id, session_id, approval_id, kind,
// errors=1, limit.
func (s *Server) handleObservability(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	query := obs.Query{
		TraceID:    q.Get("trace_id"),
		TaskID:     q.Get("task_id"),
		WorkflowID: q.Get("workflow_id"),
		NodeID:     q.Get("node_id"),
		SessionID:  q.Get("session_id"),
		ApprovalID: q.Get("approval_id"),
		Kind:       q.Get("kind"),
		ErrorsOnly: q.Get("errors") == "1" || q.Get("errors") == "true",
		Limit:      limit,
	}
	writeJSON(w, http.StatusOK, s.observabilitySvc().Report(query))
}
