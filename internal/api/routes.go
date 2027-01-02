package api

// Integrated routes (BUILD-CONTRACT API surface). All require auth
// except healthz/login/setup. Errors are structured
// {error:{code,message}} everywhere.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"lever/internal/app/convert"
	apptasks "lever/internal/app/tasks"
	appworkflows "lever/internal/app/workflows"
	"lever/internal/infrastructure/errcode"
)

func (s *Server) registerIntegratedRoutes(mux *http.ServeMux) {
	auth := s.requireAuth
	// Tasks CRUD + cancel/retry; chat entry.
	mux.HandleFunc("GET /api/tasks", auth(s.handleListTasks))
	mux.HandleFunc("POST /api/tasks", auth(s.handleCreateTask))
	mux.HandleFunc("GET /api/tasks/{id}", auth(s.handleGetTask))
	mux.HandleFunc("PATCH /api/tasks/{id}", auth(s.handlePatchTask))
	mux.HandleFunc("PUT /api/tasks/{id}", auth(s.handlePatchTask))
	mux.HandleFunc("DELETE /api/tasks/{id}", auth(s.handleDeleteTask))
	mux.HandleFunc("POST /api/tasks/{id}/delete", auth(s.handleDeleteTask))
	mux.HandleFunc("POST /api/tasks/{id}/cancel", auth(s.handleCancelTask))
	mux.HandleFunc("POST /api/tasks/{id}/retry", auth(s.handleRetryTask))
	mux.HandleFunc("POST /api/chat", auth(s.handleChatDispatch))
	mux.HandleFunc("GET /api/chat/meta", auth(s.handleChatMeta))
	mux.HandleFunc("POST /api/chat/upload", auth(s.handleChatUpload))
	mux.HandleFunc("GET /api/chat/files/{id}", auth(s.handleChatFile))
	// Canonical conversation history (Phase 1): one
	// Conversation for discuss+work modes; legacy localStorage
	// import is idempotent. Registered before any {id} pattern
	// conflicts — Go mux prefers the literal "import" segment.
	mux.HandleFunc("GET /api/chat/conversations", auth(s.handleListConversations))
	mux.HandleFunc("POST /api/chat/conversations", auth(s.handleCreateConversation))
	mux.HandleFunc("POST /api/chat/conversations/import", auth(s.handleImportConversations))
	mux.HandleFunc("GET /api/chat/conversations/{id}", auth(s.handleGetConversation))
	mux.HandleFunc("PATCH /api/chat/conversations/{id}", auth(s.handlePatchConversation))
	mux.HandleFunc("DELETE /api/chat/conversations/{id}", auth(s.handleDeleteConversation))
	// Main-agent phase state machine (Phase 2): guarded phase
	// transitions + proposal/task cancellation. State layer
	// only — Phase 3 confirmation UI builds on these.
	mux.HandleFunc("POST /api/chat/conversations/{id}/phase", auth(s.handleConversationPhase))
	mux.HandleFunc("POST /api/chat/conversations/{id}/cancel-proposal", auth(s.handleCancelProposal))
	mux.HandleFunc("POST /api/chat/conversations/{id}/cancel-task", auth(s.handleCancelConversationTask))
	// Execution proposals (Phase 3): confirm is the only path
	// from a proposal to a task/workflow; version-bound and
	// idempotent. Reject/cancel create nothing.
	mux.HandleFunc("POST /api/chat/conversations/{id}/proposals/{proposalId}/confirm", auth(s.handleConfirmProposal))
	mux.HandleFunc("POST /api/chat/conversations/{id}/proposals/{proposalId}/reject", auth(s.handleRejectProposal))
	mux.HandleFunc("POST /api/chat/conversations/{id}/proposals/{proposalId}/cancel", auth(s.handleCancelProposalVersion))
	// Workflows + templates + text-to-workflow.
	mux.HandleFunc("POST /api/workflows/{id}/cancel", auth(s.handleCancelWorkflow))
	mux.HandleFunc("DELETE /api/workflows/{id}", auth(s.handleCancelWorkflow))
	mux.HandleFunc("POST /api/workflows/text2workflow", auth(s.handleText2Workflow))
	mux.HandleFunc("POST /api/workflows/import-recipe", auth(s.handleImportRecipe))
	s.registerAgentUIRoutes(mux) // agent UI control (agent_ui.go)
	s.registerCanvasRoutes(mux)  // canvas draft API (canvas_api.go)
	// Saved recipe library (dataDir/recipes.json) + zip import.
	mux.HandleFunc("POST /api/workflows/import-recipe-zip", auth(s.handleImportRecipeZipPreview))
	mux.HandleFunc("POST /api/recipes/import-zip", auth(s.handleImportRecipeZipSave))
	mux.HandleFunc("GET /api/recipes", auth(s.handleListRecipes))
	mux.HandleFunc("POST /api/recipes", auth(s.handleCreateRecipe))
	mux.HandleFunc("POST /api/recipes/export-zip", auth(s.handleExportRecipesZip))
	mux.HandleFunc("GET /api/recipes/{id}", auth(s.handleGetRecipe))
	mux.HandleFunc("PATCH /api/recipes/{id}", auth(s.handleRenameRecipe))
	mux.HandleFunc("PUT /api/recipes/{id}", auth(s.handleUpdateRecipe))
	mux.HandleFunc("DELETE /api/recipes/{id}", auth(s.handleDeleteRecipe))
	mux.HandleFunc("POST /api/recipes/{id}/duplicate", auth(s.handleDuplicateRecipe))
	// Custom node library (dataDir/custom-nodes.json).
	mux.HandleFunc("GET /api/custom-nodes", auth(s.handleListCustomNodes))
	mux.HandleFunc("POST /api/custom-nodes", auth(s.handleCreateCustomNode))
	mux.HandleFunc("GET /api/custom-nodes/{id}", auth(s.handleGetCustomNode))
	mux.HandleFunc("PUT /api/custom-nodes/{id}", auth(s.handleUpdateCustomNode))
	mux.HandleFunc("DELETE /api/custom-nodes/{id}", auth(s.handleDeleteCustomNode))
	mux.HandleFunc("POST /api/custom-nodes/{id}/instantiate", auth(s.handleInstantiateCustomNode))
	mux.HandleFunc("POST /api/custom-nodes/{id}/approve", auth(s.handleApproveCustomNode))
	mux.HandleFunc("GET /api/custom-nodes/export", auth(s.handleExportCustomNodes))
	mux.HandleFunc("POST /api/custom-nodes/import", auth(s.handleImportCustomNodes))
	mux.HandleFunc("GET /api/templates", auth(s.handleListTemplates))
	mux.HandleFunc("GET /api/templates/{id}", auth(s.handleGetTemplate))
	mux.HandleFunc("POST /api/templates/{id}/run", auth(s.handleRunTemplate))
	// Approvals.
	mux.HandleFunc("GET /api/settings/permissions", auth(s.handleGetPermissions))
	mux.HandleFunc("PUT /api/settings/permissions", auth(s.handlePutPermissions))
	mux.HandleFunc("GET /api/approvals", auth(s.handleListApprovals))
	mux.HandleFunc("POST /api/approvals/{id}/approve", auth(s.handleDecideApproval(true)))
	mux.HandleFunc("POST /api/approvals/{id}/reject", auth(s.handleDecideApproval(false)))
	// Capabilities (Skill/MCP).
	mux.HandleFunc("POST /api/capabilities/skills", auth(s.handleRegisterSkill))
	mux.HandleFunc("POST /api/capabilities/mcp", auth(s.handleRegisterMCP))
	mux.HandleFunc("POST /api/capabilities/install", auth(s.handleInstallCapability))
	mux.HandleFunc("POST /api/capabilities/preview", auth(s.handlePreviewCapability))
	mux.HandleFunc("POST /api/capabilities/import", auth(s.handleImportCapability))
	mux.HandleFunc("POST /api/capabilities/{id}/approve", auth(s.handleCapabilityDecision("approve")))
	mux.HandleFunc("POST /api/capabilities/{id}/reject", auth(s.handleCapabilityDecision("reject")))
	mux.HandleFunc("POST /api/capabilities/{id}/toggle", auth(s.handleCapabilityDecision("toggle")))
	mux.HandleFunc("DELETE /api/capabilities/{id}", auth(s.handleCapabilityDecision("delete")))
	// Browser.
	mux.HandleFunc("POST /api/browser/navigate", auth(s.handleBrowserNavigate))
	mux.HandleFunc("GET /api/browser/snapshot", auth(s.handleBrowserSnapshot))
	mux.HandleFunc("POST /api/browser/snapshot", auth(s.handleBrowserSnapshot))
	mux.HandleFunc("GET /api/browser/screenshot", auth(s.handleBrowserScreenshot))
	mux.HandleFunc("POST /api/browser/screenshot", auth(s.handleBrowserScreenshot))
	mux.HandleFunc("POST /api/browser/action", auth(s.handleBrowserAction))
	mux.HandleFunc("POST /api/browser/stop", auth(s.handleBrowserStop))
	mux.HandleFunc("GET /api/browser/log", auth(s.handleBrowserLog))
	// Phase 7: read-only a11y view of any session, owner-session
	// only (agent-token allowlist excludes it like approvals).
	mux.HandleFunc("GET /api/browser/a11y", auth(s.handleBrowserA11y))
	// Phase 5: approval decisions + handoff control are
	// owner-session only (agent-token allowlist excludes them).
	mux.HandleFunc("POST /api/browser/approvals/{id}/approve", auth(s.handleBrowserApprovalDecision(true)))
	mux.HandleFunc("POST /api/browser/approvals/{id}/reject", auth(s.handleBrowserApprovalDecision(false)))
	mux.HandleFunc("POST /api/browser/handoff", auth(s.handleBrowserHandoff))
	// Mini-browser page kernel probe (real headless launch + CDP);
	// owner-session only, agent-token allowlist excludes it.
	mux.HandleFunc("POST /api/browser/probe", auth(s.handleBrowserProbe))
	// On-demand Chromium install (mini-browser page only);
	// owner-session only, agent-token allowlist excludes it —
	// a model must never trigger a ~170MB download.
	mux.HandleFunc("POST /api/browser/kernel/install", auth(s.handleBrowserKernelInstall))
	// Memory CRUD + candidates.
	mux.HandleFunc("GET /api/memory", auth(s.handleListMemory))
	mux.HandleFunc("POST /api/memory", auth(s.handleCreateMemory))
	mux.HandleFunc("GET /api/memory/candidates", auth(s.handleMemoryCandidates))
	mux.HandleFunc("POST /api/memory/candidates/{id}/confirm", auth(s.handleMemoryCandidateDecision(true)))
	mux.HandleFunc("POST /api/memory/candidates/{id}/reject", auth(s.handleMemoryCandidateDecision(false)))
	mux.HandleFunc("GET /api/memory/{path...}", auth(s.handleReadMemory))
	mux.HandleFunc("PUT /api/memory/{path...}", auth(s.handleWriteMemory))
	mux.HandleFunc("DELETE /api/memory/{path...}", auth(s.handleDeleteMemory))
	// Knowledge base + Wiki (candidates need human confirmation).
	// Go's mux prefers the concrete /search and /import segments
	// over /api/knowledge/{id}.
	mux.HandleFunc("GET /api/knowledge", auth(s.handleListKnowledge))
	mux.HandleFunc("POST /api/knowledge/import", auth(s.handleImportKnowledge))
	mux.HandleFunc("GET /api/knowledge/search", auth(s.handleSearchKnowledge))
	mux.HandleFunc("DELETE /api/knowledge/{id}", auth(s.handleDeleteKnowledgeDoc))
	mux.HandleFunc("GET /api/wiki", auth(s.handleListWiki))
	mux.HandleFunc("POST /api/wiki", auth(s.handleCreateWiki))
	mux.HandleFunc("PUT /api/wiki/{id}", auth(s.handleUpdateWiki))
	mux.HandleFunc("DELETE /api/wiki/{id}", auth(s.handleDeleteWiki))
	mux.HandleFunc("POST /api/wiki/candidates", auth(s.handleProposeWikiCandidate))
	mux.HandleFunc("POST /api/wiki/candidates/{id}/confirm", auth(s.handleWikiCandidateDecision(true)))
	mux.HandleFunc("POST /api/wiki/candidates/{id}/reject", auth(s.handleWikiCandidateDecision(false)))
	// System / events / backup / cron / auth hardening.
	mux.HandleFunc("GET /api/system", auth(s.handleSystem))
	// Environment detection / first-run wizard + dsh supervision.
	mux.HandleFunc("GET /api/env", auth(s.handleEnv))
	mux.HandleFunc("POST /api/env/fix", auth(s.handleEnvFix))
	mux.HandleFunc("GET /api/dsh", auth(s.handleDSHStatus))
	mux.HandleFunc("POST /api/dsh/auto-start", auth(s.handleDSHAutoStart))
	mux.HandleFunc("POST /api/dsh/install", auth(s.handleDSHInstall))
	mux.HandleFunc("POST /api/dsh/decline", auth(s.handleDSHDecline))
	mux.HandleFunc("POST /api/dsh/path", auth(s.handleDSHPath))
	mux.HandleFunc("GET /api/dsh/config-import", auth(s.handleDSHConfigImportPreview))
	mux.HandleFunc("POST /api/dsh/config-import", auth(s.handleDSHConfigImport))
	mux.HandleFunc("GET /api/events", auth(s.handleEvents))
	mux.HandleFunc("GET /api/backup", auth(s.handleListBackups))
	mux.HandleFunc("POST /api/backup", auth(s.handleCreateBackup))
	mux.HandleFunc("GET /api/backup/{id}", auth(s.handleGetBackup))
	mux.HandleFunc("POST /api/backup/{id}/restore", auth(s.handleRestoreBackup))
	mux.HandleFunc("POST /api/backup/restore", auth(s.handleRestoreBackup))
	mux.HandleFunc("GET /api/cron", auth(s.handleListCron))
	mux.HandleFunc("POST /api/cron", auth(s.handleAddCron))
	mux.HandleFunc("DELETE /api/cron/{id}", auth(s.handleDeleteCron))
	mux.HandleFunc("POST /api/cron/{id}/toggle", auth(s.handleToggleCron))
	mux.HandleFunc("GET /api/auth/2fa", auth(s.handleTwoFAStatus))
	mux.HandleFunc("POST /api/auth/2fa/enroll", auth(s.handleTwoFAEnroll))
	mux.HandleFunc("POST /api/auth/2fa/confirm", auth(s.handleTwoFAConfirm))
	mux.HandleFunc("POST /api/auth/2fa/disable", auth(s.handleTwoFADisable))
	mux.HandleFunc("GET /api/auth/sessions", auth(s.handleListSessions))
	mux.HandleFunc("DELETE /api/auth/sessions/{id}", auth(s.handleRevokeSession))
	mux.HandleFunc("POST /api/auth/sessions/revoke-remote", auth(s.handleRevokeRemote))
	mux.HandleFunc("POST /api/auth/confirm", auth(s.handleIssueConfirm))
}

func unavailable(w http.ResponseWriter, what string) {
	writeErr(w, http.StatusServiceUnavailable, errcode.Unavailable, what+" 未就绪")
}

// ---------- tasks ----------
// Use cases live in internal/app/tasks; handlers decode/write.

func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	out, aerr := s.tasksSvc().List(r.URL.Query().Get("status"), limit)
	if aerr != nil {
		writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	var req apptasks.CreateRequest
	if !decodeBody(w, r, &req) {
		return
	}
	out, aerr := s.tasksSvc().Create(req)
	if aerr != nil {
		writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) handleGetTask(w http.ResponseWriter, r *http.Request) {
	// Audience split (Bug5): chat polling asks ?audience=chat
	// and never receives the sub-agent thought full text (only
	// thought_chars + folded summary; thinking=off hides even
	// those). The task centre omits the parameter = full.
	q := r.URL.Query()
	out, aerr := s.tasksSvc().GetForAudience(r.PathValue("id"),
		q.Get("audience"), q.Get("thinking") == "off")
	if aerr != nil {
		writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handlePatchTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if aerr := s.tasksSvc().CheckPatch(id); aerr != nil {
		writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	var body struct {
		Title   *string `json:"title"`
		Context *string `json:"context"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	out, aerr := s.tasksSvc().ApplyPatch(id, body.Title, body.Context)
	if aerr != nil {
		writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleCancelTask(w http.ResponseWriter, r *http.Request) {
	if aerr := s.tasksSvc().Cancel(r.PathValue("id")); aerr != nil {
		writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleRetryTask(w http.ResponseWriter, r *http.Request) {
	out, aerr := s.tasksSvc().Retry(r.PathValue("id"))
	if aerr != nil {
		writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// handleDeleteTask deletes a terminal task-centre card.
// Owner-session only: agent tokens are GET-only on /api/tasks.
func (s *Server) handleDeleteTask(w http.ResponseWriter, r *http.Request) {
	out, aerr := s.tasksSvc().Delete(r.PathValue("id"))
	if aerr != nil {
		writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------- workflows ----------
// Use cases live in internal/app/workflows.

func (s *Server) handleCreateWorkflow(w http.ResponseWriter, r *http.Request) {
	if aerr := s.workflowsSvc().CheckCreate(); aerr != nil {
		writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	var raw appworkflows.CreateRequest
	if !decodeBody(w, r, &raw) {
		return
	}
	out, aerr := s.workflowsSvc().Create(raw)
	if aerr != nil {
		writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) handleCancelWorkflow(w http.ResponseWriter, r *http.Request) {
	if aerr := s.workflowsSvc().Cancel(r.PathValue("id")); aerr != nil {
		writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleText2Workflow(w http.ResponseWriter, r *http.Request) {
	if aerr := s.workflowsSvc().CheckText2Workflow(); aerr != nil {
		writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	var body appworkflows.Text2WorkflowRequest
	if !decodeBody(w, r, &body) {
		return
	}
	out, aerr := s.workflowsSvc().Text2Workflow(body)
	if aerr != nil {
		writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------- templates ----------

func (s *Server) handleListTemplates(w http.ResponseWriter, r *http.Request) {
	out, aerr := s.workflowsSvc().ListTemplates()
	if aerr != nil {
		writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetTemplate(w http.ResponseWriter, r *http.Request) {
	out, aerr := s.workflowsSvc().GetTemplate(r.PathValue("id"))
	if aerr != nil {
		writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleRunTemplate(w http.ResponseWriter, r *http.Request) {
	if aerr := s.workflowsSvc().CheckRunTemplate(r.PathValue("id")); aerr != nil {
		writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	var body appworkflows.RunTemplateRequest
	if r.ContentLength > 0 && !decodeBody(w, r, &body) {
		return
	}
	out, aerr := s.workflowsSvc().RunTemplate(r.PathValue("id"), body)
	if aerr != nil {
		writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// ---------- approvals ----------
// Merge/decide live in internal/app/approvals.

func (s *Server) handleListApprovals(w http.ResponseWriter, r *http.Request) {
	svc := s.approvalsSvc()
	writeJSON(w, http.StatusOK, map[string]any{
		"approvals": svc.Merged(), "history": svc.History(),
	})
}

func (s *Server) handleDecideApproval(ok bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Reason      string `json:"reason"`
			AlwaysAllow bool   `json:"always_allow"`
			Action      string `json:"action"`
			Path        string `json:"path"`
		}
		if r.ContentLength > 0 {
			_ = decodeBody(w, r, &body)
		}
		body.Reason = strings.TrimSpace(body.Reason)
		if !ok && body.Reason == "" {
			writeErr(w, http.StatusBadRequest, errcode.ReasonRequired,
				"拒绝必须填写原因（会记入审批历史，并反馈给 agent 调整方案）")
			return
		}
		// always_allow binds to the card's recorded action/path;
		// request-body action/path are ignored so a caller cannot
		// widen a narrow card into a broad permanent rule (P1-7).
		cardAction, cardPath := s.approvalsSvc().CardActionPath(r.PathValue("id"))
		if err := s.approvalsSvc().Decide(r.PathValue("id"), "", "", ok, body.Reason); err != nil {
			writeErr(w, http.StatusBadRequest, errcode.ApproveFailed, err.Error())
			return
		}
		out := map[string]any{"ok": true}
		// Approve-once for outside-workspace absolute paths (user
		// rule) + explicit always_allow: remembering lives in
		// internal/app/policy.
		for k, v := range s.policySvc().RememberWhitelist(
			ok, body.AlwaysAllow, cardAction, cardPath,
			s.opts.WorkspaceDir, s.opts.HasWorkspace) {
			out[k] = v
		}
		s.inc("approvals_total", map[string]string{"ok": fmt.Sprint(ok)})
		writeJSON(w, http.StatusOK, out)
	}
}

// handleApprove is the legacy endpoint, extended to accept
// approval_id as well as workflow_id+node_id.
func (s *Server) handleApprove(w http.ResponseWriter, r *http.Request) {
	var raw map[string]json.RawMessage
	if !decodeBody(w, r, &raw) {
		return
	}
	nm := convert.NormalizeKeys(raw)
	var workflowID, nodeID, approvalID string
	var okPtr, approvedPtr *bool
	convert.GetField(nm, "workflowid", &workflowID)
	convert.GetField(nm, "nodeid", &nodeID)
	convert.GetField(nm, "approvalid", &approvalID)
	convert.GetField(nm, "id", &approvalID)
	convert.GetField(nm, "ok", &okPtr)
	convert.GetField(nm, "approved", &approvedPtr)
	var reason string
	convert.GetField(nm, "reason", &reason)
	reason = strings.TrimSpace(reason)
	ok := true
	if okPtr != nil {
		ok = *okPtr
	} else if approvedPtr != nil {
		ok = *approvedPtr
	}
	if approvalID == "" && (workflowID == "" || nodeID == "") {
		writeErr(w, http.StatusBadRequest, errcode.BadRequest, "缺少 approval_id 或 workflow_id+node_id")
		return
	}
	if !ok && reason == "" {
		writeErr(w, http.StatusBadRequest, errcode.ReasonRequired, "拒绝必须填写 reason")
		return
	}
	if err := s.approvalsSvc().Decide(approvalID, workflowID, nodeID, ok, reason); err != nil {
		writeErr(w, http.StatusBadRequest, errcode.ApproveFailed, err.Error())
		return
	}
	s.inc("approvals_total", map[string]string{"ok": fmt.Sprint(ok)})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
