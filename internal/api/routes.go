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
	"time"

	"lever/internal/approval"
	"lever/internal/policy"
	"lever/internal/state"
	"lever/internal/storage"
	"lever/internal/task"
	"lever/internal/workflow"
)

func (s *Server) registerIntegratedRoutes(mux *http.ServeMux) {
	auth := s.requireAuth
	// Tasks CRUD + cancel/retry; chat entry.
	mux.HandleFunc("GET /api/tasks", auth(s.handleListTasks))
	mux.HandleFunc("POST /api/tasks", auth(s.handleCreateTask))
	mux.HandleFunc("GET /api/tasks/{id}", auth(s.handleGetTask))
	mux.HandleFunc("PATCH /api/tasks/{id}", auth(s.handlePatchTask))
	mux.HandleFunc("PUT /api/tasks/{id}", auth(s.handlePatchTask))
	mux.HandleFunc("DELETE /api/tasks/{id}", auth(s.handleCancelTask))
	mux.HandleFunc("POST /api/tasks/{id}/cancel", auth(s.handleCancelTask))
	mux.HandleFunc("POST /api/tasks/{id}/retry", auth(s.handleRetryTask))
	mux.HandleFunc("POST /api/chat", auth(s.handleChatDispatch))
	mux.HandleFunc("GET /api/chat/meta", auth(s.handleChatMeta))
	mux.HandleFunc("POST /api/chat/upload", auth(s.handleChatUpload))
	mux.HandleFunc("GET /api/chat/files/{id}", auth(s.handleChatFile))
	// Workflows + templates + text-to-workflow.
	mux.HandleFunc("POST /api/workflows/{id}/cancel", auth(s.handleCancelWorkflow))
	mux.HandleFunc("DELETE /api/workflows/{id}", auth(s.handleCancelWorkflow))
	mux.HandleFunc("POST /api/workflows/text2workflow", auth(s.handleText2Workflow))
	mux.HandleFunc("POST /api/workflows/import-recipe", auth(s.handleImportRecipe))
	s.registerAgentUIRoutes(mux) // zip import + agent UI control (agent_ui.go)
	// Saved recipe library (dataDir/recipes.json).
	mux.HandleFunc("GET /api/recipes", auth(s.handleListRecipes))
	mux.HandleFunc("POST /api/recipes", auth(s.handleCreateRecipe))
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
	mux.HandleFunc("GET /api/templates", auth(s.handleListTemplates))
	mux.HandleFunc("GET /api/templates/{id}", auth(s.handleGetTemplate))
	mux.HandleFunc("POST /api/templates/{id}/run", auth(s.handleRunTemplate))
	// Approvals.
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
	writeErr(w, http.StatusServiceUnavailable, "unavailable", what+" 未就绪")
}

// ---------- tasks ----------

func taskDTO(t *storage.Task, queuePos int) map[string]any {
	if t == nil {
		return nil
	}
	dto := map[string]any{
		"id": t.ID, "title": t.Title, "objective": t.Objective, "role": t.Role,
		"status": t.Status, "workflow_id": t.WorkflowID, "parent_id": t.ParentID,
		"queue": queuePos, "error_code": t.ErrorCode,
		"created_at": t.CreatedAt.Format(time.RFC3339),
		"updated_at": t.UpdatedAt.Format(time.RFC3339),
	}
	if t.Title == "" {
		dto["title"] = truncateRunes(t.Objective, 60)
	}
	elapsed := "—"
	if t.StartedAt != nil {
		end := time.Now()
		if t.FinishedAt != nil {
			end = *t.FinishedAt
		}
		elapsed = end.Sub(*t.StartedAt).Round(time.Second).String()
	}
	dto["elapsed"] = elapsed
	dto["tokens"] = usageTokens(t.UsageJSON)
	action := map[string]string{
		"queued": "排队中（串行，一次只跑一个）", "planning": "规划中",
		"running": "子 agent 执行中", "waiting_approval": "等你批准（不占模型租约）",
		"completed": "已完成", "failed": "失败（见结果信封）",
		"cancelled": "已取消", "unknown": "结果待确认，需人工核对",
	}[t.Status]
	if t.ResultJSON != "" {
		var env task.Envelope
		if err := json.Unmarshal([]byte(t.ResultJSON), &env); err == nil {
			env = env.Normalize()
			dto["result"] = env
			if env.Summary != "" {
				action = env.Summary
			}
		}
	}
	dto["action"] = action
	return dto
}

func usageTokens(usageJSON string) string {
	if usageJSON == "" {
		return "—"
	}
	var u map[string]any
	if err := json.Unmarshal([]byte(usageJSON), &u); err != nil {
		return "—"
	}
	for _, k := range []string{"total_tokens", "totalTokens", "tokens"} {
		if v, ok := u[k].(float64); ok {
			return strconv.Itoa(int(v))
		}
	}
	return "—"
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Tasks == nil {
		unavailable(w, "任务服务")
		return
	}
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	tasks, err := d.Tasks.List(r.URL.Query().Get("status"), limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", err.Error())
		return
	}
	queue := d.Tasks.QueueSnapshot()
	pos := map[string]int{}
	for i, id := range queue {
		pos[id] = i + 1
	}
	out := make([]any, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, taskDTO(t, pos[t.ID]))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tasks": out, "queue": queue, "lease": d.Tasks.Lease(),
	})
}

type createTaskRequest struct {
	Title          string `json:"title"`
	Objective      string `json:"objective"`
	Text           string `json:"text"`
	Role           string `json:"role"`
	Context        string `json:"context"`
	Source         string `json:"source"`
	TimeoutMs      int    `json:"timeout_ms"`
	IdempotencyKey string `json:"idempotency_key"`
}

func (s *Server) createTask(w http.ResponseWriter, req createTaskRequest) {
	d := s.dep()
	if d.Tasks == nil {
		unavailable(w, "任务服务")
		return
	}
	objective := req.Objective
	if objective == "" {
		objective = req.Text
	}
	if strings.TrimSpace(objective) == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "objective 不能为空")
		return
	}
	title := req.Title
	if title == "" {
		title = truncateRunes(objective, 60)
	}
	t, err := d.Tasks.Submit(task.SubmitRequest{
		Role: req.Role, Title: title, Objective: objective,
		Context: req.Context, TimeoutMs: req.TimeoutMs,
		IdempotencyKey: req.IdempotencyKey,
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, "submit_failed", err.Error())
		return
	}
	s.inc("tasks_submitted_total", nil)
	writeJSON(w, http.StatusCreated, map[string]any{"task": taskDTO(t, 0), "id": t.ID})
}

func (s *Server) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	var req createTaskRequest
	if !decodeBody(w, r, &req) {
		return
	}
	s.createTask(w, req)
}

func (s *Server) handleGetTask(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Tasks == nil {
		unavailable(w, "任务服务")
		return
	}
	id := r.PathValue("id")
	env, t, err := d.Tasks.Result(id)
	if err != nil || t == nil {
		writeErr(w, http.StatusNotFound, "not_found", "任务不存在")
		return
	}
	var events []storage.Event
	if d.Storage != nil {
		events, _ = d.Storage.ListEvents(id, 200)
	}
	if events == nil {
		events = []storage.Event{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"task": taskDTO(t, 0), "result": env.Normalize(), "events": events,
	})
}

func (s *Server) handlePatchTask(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Tasks == nil || d.Storage == nil {
		unavailable(w, "任务服务")
		return
	}
	id := r.PathValue("id")
	t, err := d.Tasks.Get(id)
	if err != nil || t == nil {
		writeErr(w, http.StatusNotFound, "not_found", "任务不存在")
		return
	}
	if t.Status != string(task.StatusQueued) {
		writeErr(w, http.StatusConflict, "not_editable", "只有排队中的任务可改标题/上下文")
		return
	}
	var body struct {
		Title   *string `json:"title"`
		Context *string `json:"context"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	if body.Title != nil {
		_, err = d.Storage.SQL().Exec(`UPDATE tasks SET title=? WHERE id=?`, *body.Title, id)
	}
	if err == nil && body.Context != nil {
		_, err = d.Storage.SQL().Exec(`UPDATE tasks SET context=? WHERE id=?`, *body.Context, id)
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store_error", err.Error())
		return
	}
	t, _ = d.Tasks.Get(id)
	writeJSON(w, http.StatusOK, map[string]any{"task": taskDTO(t, 0)})
}

func (s *Server) handleCancelTask(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Tasks == nil {
		unavailable(w, "任务服务")
		return
	}
	if err := d.Tasks.Cancel(r.PathValue("id")); err != nil {
		writeErr(w, http.StatusBadRequest, "cancel_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleRetryTask(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Tasks == nil {
		unavailable(w, "任务服务")
		return
	}
	old, err := d.Tasks.Get(r.PathValue("id"))
	if err != nil || old == nil {
		writeErr(w, http.StatusNotFound, "not_found", "任务不存在")
		return
	}
	t, err := d.Tasks.Submit(task.SubmitRequest{
		Role: old.Role, Title: old.Title, Objective: old.Objective,
		Context: old.Context, ParentID: old.ID, TimeoutMs: old.TimeoutMs,
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, "submit_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"task": taskDTO(t, 0), "id": t.ID})
}

// ---------- workflows ----------

func (s *Server) handleCreateWorkflow(w http.ResponseWriter, r *http.Request) {
	if s.sched == nil {
		unavailable(w, "调度器")
		return
	}
	var raw struct {
		Title    string            `json:"title"`
		Name     string            `json:"name"`
		Template string            `json:"template"`
		Params   map[string]any    `json:"params"`
		Nodes    []json.RawMessage `json:"nodes"`
		Edges    []struct {
			From         string `json:"from"`
			To           string `json:"to"`
			Branch       string `json:"branch"`
			SourcePort   string `json:"source_port"`
			SourceHandle string `json:"sourceHandle"`
		} `json:"edges"`
	}
	if !decodeBody(w, r, &raw) {
		return
	}
	title := raw.Title
	if title == "" {
		title = raw.Name
	}
	var wf *state.Workflow
	var err error
	if raw.Template != "" && len(raw.Nodes) == 0 {
		d := s.dep()
		if d.Templates == nil {
			unavailable(w, "模板库")
			return
		}
		tpl, ok := d.Templates.Get(raw.Template)
		if !ok {
			writeErr(w, http.StatusNotFound, "template_not_found", "模板不存在："+raw.Template)
			return
		}
		wfw, ierr := tpl.Instantiate(newID("wf_"), raw.Params)
		if ierr != nil {
			writeErr(w, http.StatusBadRequest, "template_params", ierr.Error())
			return
		}
		if title != "" {
			wfw.Title = title
		}
		wf = workflowToState(wfw)
	} else {
		if title == "" {
			title = "未命名工作流"
		}
		wf, err = buildWorkflow(title, raw.Template, raw.Nodes, raw.Edges)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid_workflow", err.Error())
			return
		}
	}
	if err := s.sched.Submit(wf); err != nil {
		writeErr(w, http.StatusBadRequest, "submit_failed", err.Error())
		return
	}
	s.inc("workflows_submitted_total", nil)
	s.logInfo("workflow_submitted", "workflow_id", wf.ID, "nodes", len(wf.Nodes))
	writeJSON(w, http.StatusCreated, map[string]any{
		"workflow": workflowDTO(wf), "id": wf.ID,
		"preview": workflow.HumanPreview(stateToWorkflow(wf)),
	})
}

func (s *Server) handleCancelWorkflow(w http.ResponseWriter, r *http.Request) {
	if s.sched == nil {
		unavailable(w, "调度器")
		return
	}
	if err := s.sched.CancelWorkflow(r.PathValue("id")); err != nil {
		writeErr(w, http.StatusBadRequest, "cancel_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleText2Workflow(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Templates == nil {
		unavailable(w, "模板库")
		return
	}
	var body struct {
		Text    string         `json:"text"`
		Slots   map[string]any `json:"slots"`
		Confirm bool           `json:"confirm"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	draft, err := workflow.DraftFromText(d.Templates, body.Text, body.Slots)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "draft_failed", err.Error())
		return
	}
	out := map[string]any{
		"template_id": draft.TemplateID, "params": draft.Params,
		"missing": draft.Missing, "preview": draft.Preview,
		"needs_confirmation": true, "alternatives": draft.Alternatives,
	}
	if draft.Workflow != nil {
		out["workflow"] = draft.Workflow
	}
	if body.Confirm {
		if draft.Workflow == nil {
			writeErr(w, http.StatusBadRequest, "missing_slots",
				"槽位未填齐，不能运行；先补 missing 参数")
			return
		}
		if s.sched == nil {
			unavailable(w, "调度器")
			return
		}
		wf := workflowToState(draft.Workflow)
		wf.ID = newID("wf_")
		if err := s.sched.Submit(wf); err != nil {
			writeErr(w, http.StatusBadRequest, "submit_failed", err.Error())
			return
		}
		out["id"] = wf.ID
		out["workflow"] = workflowDTO(wf)
		out["needs_confirmation"] = false
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------- templates ----------

func templateDTO(t *workflow.Template) map[string]any {
	return map[string]any{
		"id": t.ID, "name": t.Name, "description": t.Description,
		"keywords": t.Keywords, "params": t.Params, "nodes": t.Nodes, "edges": t.Edges,
	}
}

func (s *Server) handleListTemplates(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Templates == nil {
		unavailable(w, "模板库")
		return
	}
	out := []any{}
	for _, t := range d.Templates.List() {
		out = append(out, templateDTO(t))
	}
	writeJSON(w, http.StatusOK, map[string]any{"templates": out})
}

func (s *Server) handleGetTemplate(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Templates == nil {
		unavailable(w, "模板库")
		return
	}
	t, ok := d.Templates.Get(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "模板不存在")
		return
	}
	// Preview with defaults where possible.
	dto := templateDTO(t)
	if wfw, err := t.Instantiate("preview", nil); err == nil {
		dto["preview"] = workflow.HumanPreview(wfw)
	}
	writeJSON(w, http.StatusOK, map[string]any{"template": dto})
}

func (s *Server) handleRunTemplate(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Templates == nil || s.sched == nil {
		unavailable(w, "模板库/调度器")
		return
	}
	t, ok := d.Templates.Get(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "模板不存在")
		return
	}
	var body struct {
		Params map[string]any `json:"params"`
		Title  string         `json:"title"`
	}
	if r.ContentLength > 0 && !decodeBody(w, r, &body) {
		return
	}
	wfw, err := t.Instantiate(newID("wf_"), body.Params)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "template_params", err.Error())
		return
	}
	if body.Title != "" {
		wfw.Title = body.Title
	}
	wf := workflowToState(wfw)
	if err := s.sched.Submit(wf); err != nil {
		writeErr(w, http.StatusBadRequest, "submit_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"workflow": workflowDTO(wf), "id": wf.ID,
		"preview": workflow.HumanPreview(wfw),
	})
}

// ---------- approvals (merged: scheduler + engine + task rows) ----------

// approvalDTO is the full card: what/where/how risky, the exact
// files and commands, the hash being approved, and when it
// expires. Empty slices (not null) so the UI can render lists
// unconditionally; "未声明" is shown client-side when empty.
func approvalDTO(id, title, detail, risk, wfID, nodeID, taskID, kind string) map[string]any {
	if risk == "" {
		risk = "L2"
	}
	return map[string]any{
		"id": id, "title": title, "detail": detail,
		"scope": "风险等级 " + risk, "risk": risk,
		"budget":      "挂起不占模型租约、不堵队列",
		"workflow_id": wfID, "node_id": nodeID,
		"task": taskID, "task_id": taskID, "kind": kind, "status": "pending",
		"files": []string{}, "commands": []string{}, "hash": "",
		"role": "", "reversible": true,
		"created_at": "", "expires_at": "", "decided_at": "",
		"decided_by": "", "reason": "",
	}
}

// enrichApprovalDTO copies the concrete blast radius from an
// engine request onto a card DTO.
func enrichApprovalDTO(dto map[string]any, req *approval.Request) {
	if req == nil {
		return
	}
	if req.Scope != "" {
		dto["scope"] = req.Scope
	}
	if len(req.Files) > 0 {
		dto["files"] = req.Files
	}
	if len(req.Commands) > 0 {
		dto["commands"] = req.Commands
	}
	dto["hash"] = req.Hash
	dto["role"] = req.Role
	dto["reversible"] = req.Reversible
	if req.Budget != "" {
		dto["budget"] = req.Budget
	}
	if !req.CreatedAt.IsZero() {
		dto["created_at"] = req.CreatedAt.Format(time.RFC3339)
	}
	if !req.ExpiresAt.IsZero() {
		dto["expires_at"] = req.ExpiresAt.Format(time.RFC3339)
		dto["expired"] = time.Now().After(req.ExpiresAt)
	}
	if !req.DecidedAt.IsZero() {
		dto["decided_at"] = req.DecidedAt.Format(time.RFC3339)
	}
	dto["decided_by"] = req.DecidedBy
	dto["reason"] = req.Reason
	dto["status"] = string(req.Status)
}

func (s *Server) mergedApprovals() []map[string]any {
	d := s.dep()
	out := []map[string]any{}
	seen := map[string]bool{}
	add := func(dto map[string]any) {
		key := fmt.Sprint(dto["workflow_id"]) + "/" + fmt.Sprint(dto["node_id"]) + "/" + fmt.Sprint(dto["task_id"])
		if dto["node_id"] == "" && dto["task_id"] == "" {
			key = fmt.Sprint(dto["id"])
		}
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, dto)
	}
	for _, p := range s.pendingApprovals() {
		wfID, _ := p["workflow_id"].(string)
		nodeID, _ := p["node_id"].(string)
		summary, _ := p["summary"].(string)
		kind, _ := p["kind"].(string)
		title := summary
		// Scheduler summary is the preset for approval nodes; make
		// the card human: workflow title + node.
		if title == "" || title == fmt.Sprint(p["preset"]) {
			title = fmt.Sprint(p["workflow_title"]) + " · 节点 " + nodeID + " 等待审批"
		}
		detail := summary
		if detail == "" || detail == title || detail == fmt.Sprint(p["preset"]) {
			detail = "批准后继续执行该节点及其后续动作；拒绝则该动作不执行。挂起不占模型租约。"
		}
		if kind == "unknown_review" {
			// Not a fresh approval request: the node was running when
			// the service stopped, so its outcome is unconfirmed.
			// Say what approve/reject mean here, and that downstream
			// approvals only take effect after this is resolved.
			title = fmt.Sprint(p["workflow_title"]) + " · 节点 " + nodeID + " 结果待确认"
			detail = "服务停止时该节点正在运行，结果未知，未自动重跑。批准=确认后重新执行该节点；拒绝=标记失败。下游节点的审批（如有）需等此处确认后再生效。"
			if summary != "" {
				detail += "节点摘要：" + summary
			}
		}
		dto := approvalDTO("ap_"+wfID+"_"+nodeID, title, detail,
			fmt.Sprint(p["side_effect"]), wfID, nodeID, "", kind)
		dto["workflow_title"] = p["workflow_title"]
		dto["node_type"] = p["node_type"]
		dto["since"] = p["since"]
		if dto["created_at"] == "" {
			dto["created_at"] = p["since"]
		}
		// The engine request for the same node carries files/
		// commands/hash/expiry the scheduler summary lacks.
		if d.Approvals != nil {
			if req, found, _ := d.Approvals.Get("ap_" + wfID + "_" + nodeID); found {
				enrichApprovalDTO(dto, req)
				dto["status"] = "pending"
			}
		}
		add(dto)
	}
	if d.Approvals != nil {
		if pending, err := d.Approvals.Pending(); err == nil {
			for _, req := range pending {
				dto := approvalDTO(req.ID, req.Title, req.Detail, req.Risk,
					req.WorkflowID, req.NodeID, "", "engine")
				enrichApprovalDTO(dto, req)
				add(dto)
			}
		}
	}
	if d.Storage != nil {
		if rows, err := d.Storage.ListApprovals("pending", 100); err == nil {
			for _, a := range rows {
				dto := approvalDTO(a.ID, a.Subject, a.Detail,
					fmt.Sprintf("L%d", a.Level), a.WorkflowID, "", a.TaskID, "task")
				dto["created_at"] = a.CreatedAt.Format(time.RFC3339)
				add(dto)
			}
		}
	}
	return out
}

func (s *Server) handleListApprovals(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"approvals": s.mergedApprovals(), "history": s.approvalHistory(),
	})
}

// approvalHistory merges decided engine requests and storage task
// approvals, newest first (approval center history section).
func (s *Server) approvalHistory() []map[string]any {
	d := s.dep()
	out := []map[string]any{}
	if d.Approvals != nil {
		if hist, err := d.Approvals.History(50); err == nil {
			for _, req := range hist {
				dto := approvalDTO(req.ID, req.Title, req.Detail, req.Risk,
					req.WorkflowID, req.NodeID, "", "engine")
				enrichApprovalDTO(dto, req)
				out = append(out, dto)
			}
		}
	}
	if d.Storage != nil {
		for _, st := range []string{"approved", "rejected", "expired"} {
			rows, err := d.Storage.ListApprovals(st, 50)
			if err != nil {
				continue
			}
			for _, a := range rows {
				dto := approvalDTO(a.ID, a.Subject, a.Detail,
					fmt.Sprintf("L%d", a.Level), a.WorkflowID, "", a.TaskID, "task")
				dto["status"] = a.Status
				dto["decided_by"] = a.DecidedBy
				dto["created_at"] = a.CreatedAt.Format(time.RFC3339)
				if a.DecidedAt != nil {
					dto["decided_at"] = a.DecidedAt.Format(time.RFC3339)
				}
				out = append(out, dto)
			}
		}
	}
	// Newest decided first (RFC3339 sorts lexicographically).
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if fmt.Sprint(out[j]["decided_at"]) > fmt.Sprint(out[i]["decided_at"]) {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	if len(out) > 50 {
		out = out[:50]
	}
	return out
}

// decideApproval resolves an approval by any of its ids: engine id,
// storage (task) id, scheduler ap_<wf>_<node>, or wf+node pair.
func (s *Server) decideApproval(id, wfID, nodeID string, ok bool, reason string) error {
	d := s.dep()
	// Engine request.
	if d.Approvals != nil && id != "" {
		if req, found, _ := d.Approvals.Get(id); found && req.Status == approval.StatusPending {
			if _, err := d.Approvals.Decide(id, ok, "ui", reason); err != nil {
				return err
			}
			if req.WorkflowID != "" && req.NodeID != "" && s.sched != nil {
				// Scheduler may already have moved on; ignore stale.
				_ = s.sched.Approve(req.WorkflowID, req.NodeID, ok)
			}
			return nil
		}
	}
	// Storage task approval.
	if d.Storage != nil && id != "" {
		if rows, err := d.Storage.ListApprovals("pending", 200); err == nil {
			for _, a := range rows {
				if a.ID == id {
					if d.Tasks == nil {
						return fmt.Errorf("task service unavailable")
					}
					return d.Tasks.Approve(a.TaskID, ok, "ui")
				}
			}
		}
		// id may be the task id itself.
		if d.Tasks != nil {
			if t, err := d.Tasks.Get(id); err == nil && t != nil &&
				t.Status == string(task.StatusWaitingApproval) {
				return d.Tasks.Approve(id, ok, "ui")
			}
		}
	}
	// Scheduler pair: explicit or ap_<wf>_<node>.
	if wfID == "" && strings.HasPrefix(id, "ap_") {
		rest := strings.TrimPrefix(id, "ap_")
		if i := strings.LastIndex(rest, "_"); i > 0 {
			wfID, nodeID = rest[:i], rest[i+1:]
		}
	}
	if wfID != "" && nodeID != "" && s.sched != nil {
		if d.Approvals != nil {
			aid := "ap_" + wfID + "_" + nodeID
			if _, found, _ := d.Approvals.Get(aid); !found {
				// Scheduler approval nodes may not have an engine
				// request; record one so history shows the decision.
				_, _ = d.Approvals.Create(approval.Request{
					ID: aid, WorkflowID: wfID, NodeID: nodeID,
					Title: "工作流审批 " + nodeID, Risk: "L2", Reversible: true,
				})
			}
			_, _ = d.Approvals.Decide(aid, ok, "ui", reason)
		}
		return s.sched.Approve(wfID, nodeID, ok)
	}
	return fmt.Errorf("approval %q not found or already decided", id)
}

func (s *Server) handleDecideApproval(ok bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Reason string `json:"reason"`
		}
		if r.ContentLength > 0 {
			_ = decodeBody(w, r, &body)
		}
		body.Reason = strings.TrimSpace(body.Reason)
		if !ok && body.Reason == "" {
			writeErr(w, http.StatusBadRequest, "reason_required",
				"拒绝必须填写原因（会记入审批历史，并反馈给 agent 调整方案）")
			return
		}
		if err := s.decideApproval(r.PathValue("id"), "", "", ok, body.Reason); err != nil {
			writeErr(w, http.StatusBadRequest, "approve_failed", err.Error())
			return
		}
		s.inc("approvals_total", map[string]string{"ok": fmt.Sprint(ok)})
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

// handleApprove is the legacy endpoint, extended to accept
// approval_id as well as workflow_id+node_id.
func (s *Server) handleApprove(w http.ResponseWriter, r *http.Request) {
	var raw map[string]json.RawMessage
	if !decodeBody(w, r, &raw) {
		return
	}
	nm := normalizeKeys(raw)
	var workflowID, nodeID, approvalID string
	var okPtr, approvedPtr *bool
	getField(nm, "workflowid", &workflowID)
	getField(nm, "nodeid", &nodeID)
	getField(nm, "approvalid", &approvalID)
	getField(nm, "id", &approvalID)
	getField(nm, "ok", &okPtr)
	getField(nm, "approved", &approvedPtr)
	var reason string
	getField(nm, "reason", &reason)
	reason = strings.TrimSpace(reason)
	ok := true
	if okPtr != nil {
		ok = *okPtr
	} else if approvedPtr != nil {
		ok = *approvedPtr
	}
	if approvalID == "" && (workflowID == "" || nodeID == "") {
		writeErr(w, http.StatusBadRequest, "bad_request", "缺少 approval_id 或 workflow_id+node_id")
		return
	}
	if !ok && reason == "" {
		writeErr(w, http.StatusBadRequest, "reason_required", "拒绝必须填写 reason")
		return
	}
	if err := s.decideApproval(approvalID, workflowID, nodeID, ok, reason); err != nil {
		writeErr(w, http.StatusBadRequest, "approve_failed", err.Error())
		return
	}
	s.inc("approvals_total", map[string]string{"ok": fmt.Sprint(ok)})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

var _ = policy.Capabilities
