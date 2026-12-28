package api

import (
	"net/http"
	"strings"

	"lever/internal/state"
)

// cancelApprovalsFor withdraws every pending approval card tied
// to a task/workflow id (storage task rows + engine cards), so
// cancelling or deleting from the task centre never leaves an
// actionable card behind in the approval centre.
func (s *Server) cancelApprovalsFor(id string) {
	d := s.dep()
	if d.Storage != nil {
		if rows, err := d.Storage.ListApprovals("pending", 500); err == nil {
			for _, a := range rows {
				if a.TaskID == id || a.WorkflowID == id {
					_, _ = d.Storage.DecideApproval(a.ID, "cancelled", "task-cancelled")
				}
			}
		}
	}
	if d.Approvals != nil {
		if pending, err := d.Approvals.Pending(); err == nil {
			for _, req := range pending {
				if req.WorkflowID == id || strings.HasPrefix(req.ID, "ap_"+id+"_") {
					_, _ = d.Approvals.Cancel(req.ID)
				}
			}
		}
	}
}

// handleDeleteTask deletes a terminal task-centre card (dispatch
// task or workflow). Non-terminal items must be cancelled first.
// Owner-session only: agent tokens are GET-only on /api/tasks.
func (s *Server) handleDeleteTask(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	id := r.PathValue("id")
	if d.Tasks != nil {
		if t, err := d.Tasks.Get(id); err == nil && t != nil {
			if err := d.Tasks.Delete(id); err != nil {
				writeErr(w, http.StatusConflict, "not_deletable", err.Error())
				return
			}
			s.cancelApprovalsFor(id)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": id, "kind": "task"})
			return
		}
	}
	if s.store != nil {
		if wf, err := s.store.GetWorkflow(id); err == nil && wf != nil {
			switch wf.Status {
			case state.WorkflowStatusCompleted, state.WorkflowStatusFailed, state.WorkflowStatusCancelled:
			default:
				writeErr(w, http.StatusConflict, "not_deletable",
					"工作流还在进行中（"+string(wf.Status)+"），先取消再删除")
				return
			}
			if s.sched != nil && !s.sched.ForgetWorkflow(id) {
				writeErr(w, http.StatusConflict, "not_deletable", "工作流尚未完全结束，先取消再删除")
				return
			}
			s.cancelApprovalsFor(id)
			ok, err := s.store.DeleteWorkflow(id)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, "store_error", err.Error())
				return
			}
			if !ok {
				writeErr(w, http.StatusNotFound, "not_found", "任务不存在")
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": id, "kind": "workflow"})
			return
		}
	}
	writeErr(w, http.StatusNotFound, "not_found", "任务不存在")
}
