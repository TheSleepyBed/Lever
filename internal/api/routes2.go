package api

// Capabilities / browser / memory / system / backup / cron / auth.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	appauth "lever/internal/app/auth"
	appbrowser "lever/internal/app/browser"
	"lever/internal/app/capabilities"
	"lever/internal/app/knowledge"
	appsystem "lever/internal/app/system"
	"lever/internal/infrastructure/errcode"
)

// ---------- capabilities ----------
// List/register/install/decision use cases live in
// internal/app/capabilities (migration M5); these handlers only
// decode bodies, check partial-assembly availability in the
// original order, and write responses.

func writeManageErr(w http.ResponseWriter, err *capabilities.ManageError) {
	writeErr(w, err.Status, err.Code, err.Msg)
}

func (s *Server) handleCapabilities(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.capabilitiesSvc().List())
}

func (s *Server) handleRegisterSkill(w http.ResponseWriter, r *http.Request) {
	svc := s.capabilitiesSvc()
	if !svc.HasSkills() {
		unavailable(w, "Skill 管理器")
		return
	}
	var body struct {
		Manifest capabilities.Manifest `json:"manifest"`
		Content  string                `json:"content"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	out, merr := svc.RegisterSkill(body.Manifest, body.Content)
	if merr != nil {
		writeManageErr(w, merr)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) handleRegisterMCP(w http.ResponseWriter, r *http.Request) {
	svc := s.capabilitiesSvc()
	if !svc.HasMCP() {
		unavailable(w, "MCP 管理器")
		return
	}
	var body struct {
		Config capabilities.ServerConfig `json:"config"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	out, merr := svc.RegisterMCP(body.Config)
	if merr != nil {
		writeManageErr(w, merr)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// handleInstallCapability is the missing-capability "一键安装" path:
// it registers the named capability as pending approval. It never
// downloads or executes unknown code by itself.
func (s *Server) handleInstallCapability(w http.ResponseWriter, r *http.Request) {
	var body capabilities.InstallRequest
	if !decodeBody(w, r, &body) {
		return
	}
	out, err := s.capabilitiesSvc().Install(body)
	if err != nil {
		var merr *capabilities.ManageError
		switch {
		case errors.Is(err, capabilities.ErrMCPUnavailable):
			unavailable(w, "MCP 管理器")
		case errors.Is(err, capabilities.ErrSkillUnavailable):
			unavailable(w, "Skill 管理器")
		case errors.As(err, &merr):
			writeManageErr(w, merr)
		default:
			writeErr(w, http.StatusBadRequest, errcode.RegisterFailed, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) handleCapabilityDecision(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Enabled *bool  `json:"enabled"`
			Kind    string `json:"kind"`
		}
		if r.ContentLength > 0 {
			_ = decodeBody(w, r, &body)
		}
		_, out, merr := s.capabilitiesSvc().Decide(action, r.PathValue("id"), body.Kind, body.Enabled)
		if merr != nil {
			writeManageErr(w, merr)
			return
		}
		writeJSON(w, http.StatusOK, out)
	}
}

func (s *Server) snapshotBeforeChange() {
	s.systemSvc().SnapshotBeforeChange()
}

// ---------- browser ----------
// Use cases live in internal/app/browser; handlers decode/write.

func (s *Server) browserSvc() *appbrowser.Service {
	if s.services != nil && s.services.Browser != nil {
		return s.services.Browser
	}
	return &appbrowser.Service{DataDir: s.dataDir, Log: s.log}
}

func writeBrowserErr(w http.ResponseWriter, err *appbrowser.Error) {
	// Structured flags ride along so the MCP/model side can
	// decide retry vs stop-and-wait without parsing text.
	writeJSON(w, err.Status, map[string]any{"error": map[string]any{
		"code": err.Code, "message": err.Msg,
		"retryable": err.Retryable, "needs_approval": err.NeedsApproval, "needs_kernel": err.NeedsKernel,
	}})
}

func (s *Server) handleBrowserStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.browserSvc().StatusFor(s.isAgentRequest(r)))
}

func (s *Server) handleBrowserNavigate(w http.ResponseWriter, r *http.Request) {
	svc := s.browserSvc()
	if !svc.HasManager() {
		unavailable(w, "浏览器")
		return
	}
	var body struct {
		URL string `json:"url"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	out, berr := svc.Navigate(r.Context(), body.URL)
	if berr != nil {
		writeBrowserErr(w, berr)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleBrowserSnapshot(w http.ResponseWriter, r *http.Request) {
	svc := s.browserSvc()
	if !svc.HasManager() {
		unavailable(w, "浏览器")
		return
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	out, berr := svc.Snapshot(r.Context(), offset, limit)
	if berr != nil {
		writeBrowserErr(w, berr)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleBrowserA11y(w http.ResponseWriter, r *http.Request) {
	svc := s.browserSvc()
	if !svc.HasManager() {
		unavailable(w, "浏览器")
		return
	}
	q := r.URL.Query()
	offset, _ := strconv.Atoi(q.Get("offset"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	out, berr := svc.A11y(r.Context(), q.Get("session_id"), offset, limit,
		q.Get("query"), q.Get("interactive_only") == "1")
	if berr != nil {
		writeBrowserErr(w, berr)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleBrowserScreenshot(w http.ResponseWriter, r *http.Request) {
	svc := s.browserSvc()
	if !svc.HasManager() {
		unavailable(w, "浏览器")
		return
	}
	png, url, berr := svc.Screenshot(r.Context(), r.URL.Query().Get("grid") == "1")
	if berr != nil {
		writeBrowserErr(w, berr)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("X-Screenshot-URL", url)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(png)
}

func (s *Server) handleBrowserAction(w http.ResponseWriter, r *http.Request) {
	var body appbrowser.ActionRequest
	if !decodeBody(w, r, &body) {
		return
	}
	out, err := s.browserSvc().Action(r.Context(), body, s.isAgentRequest(r))
	if err != nil {
		var berr *appbrowser.Error
		switch {
		case errors.Is(err, appbrowser.ErrUnavailable):
			unavailable(w, "浏览器")
		case errors.As(err, &berr):
			writeBrowserErr(w, berr)
		default:
			writeErr(w, http.StatusBadRequest, errcode.BrowserFailed, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleBrowserStop(w http.ResponseWriter, r *http.Request) {
	svc := s.browserSvc()
	if !svc.HasManager() {
		unavailable(w, "浏览器")
		return
	}
	if berr := svc.Stop(r.Context()); berr != nil {
		writeBrowserErr(w, berr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleBrowserApprovalDecision(approve bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		out, berr := s.browserSvc().DecideApproval(r.PathValue("id"), approve)
		if berr != nil {
			writeBrowserErr(w, berr)
			return
		}
		writeJSON(w, http.StatusOK, out)
	}
}

func (s *Server) handleBrowserHandoff(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SessionID string `json:"session_id"`
		Action    string `json:"action"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	out, berr := s.browserSvc().ControlAction(body.SessionID, body.Action)
	if berr != nil {
		writeBrowserErr(w, berr)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleBrowserLog(w http.ResponseWriter, r *http.Request) {
	svc := s.browserSvc()
	if !svc.HasManager() {
		unavailable(w, "浏览器")
		return
	}
	writeJSON(w, http.StatusOK, svc.ActionLog())
}

// ---------- memory ----------
// Use cases live in internal/app/knowledge; handlers decode and
// write only, availability checked before decoding as before.

func (s *Server) handleListMemory(w http.ResponseWriter, r *http.Request) {
	svc := s.knowledgeSvc()
	if !svc.HasMemory() {
		unavailable(w, "记忆存储")
		return
	}
	out, kerr := svc.ListMemory(r.URL.Query().Get("q"))
	if kerr != nil {
		writeKnowledgeErr(w, kerr)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleCreateMemory(w http.ResponseWriter, r *http.Request) {
	svc := s.knowledgeSvc()
	if !svc.HasMemory() {
		unavailable(w, "记忆存储")
		return
	}
	var body knowledge.CreateMemoryRequest
	if !decodeBody(w, r, &body) {
		return
	}
	out, kerr := svc.CreateMemory(body)
	if kerr != nil {
		writeKnowledgeErr(w, kerr)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) handleReadMemory(w http.ResponseWriter, r *http.Request) {
	svc := s.knowledgeSvc()
	if !svc.HasMemory() {
		unavailable(w, "记忆存储")
		return
	}
	out, kerr := svc.ReadMemory(r.PathValue("path"))
	if kerr != nil {
		writeKnowledgeErr(w, kerr)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleWriteMemory(w http.ResponseWriter, r *http.Request) {
	svc := s.knowledgeSvc()
	if !svc.HasMemory() {
		unavailable(w, "记忆存储")
		return
	}
	var body knowledge.WriteMemoryRequest
	if !decodeBody(w, r, &body) {
		return
	}
	out, kerr := svc.WriteMemory(r.PathValue("path"), body)
	if kerr != nil {
		writeKnowledgeErr(w, kerr)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleDeleteMemory(w http.ResponseWriter, r *http.Request) {
	svc := s.knowledgeSvc()
	if !svc.HasMemory() {
		unavailable(w, "记忆存储")
		return
	}
	out, kerr := svc.DeleteMemory(r.PathValue("path"))
	if kerr != nil {
		writeKnowledgeErr(w, kerr)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleMemoryCandidates(w http.ResponseWriter, r *http.Request) {
	svc := s.knowledgeSvc()
	if !svc.HasMemory() {
		unavailable(w, "记忆存储")
		return
	}
	out, kerr := svc.MemoryCandidates()
	if kerr != nil {
		writeKnowledgeErr(w, kerr)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleMemoryCandidateDecision(confirm bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		svc := s.knowledgeSvc()
		if !svc.HasMemory() {
			unavailable(w, "记忆存储")
			return
		}
		var body struct {
			Force bool `json:"force"`
		}
		if r.ContentLength > 0 {
			_ = decodeBody(w, r, &body)
		}
		if kerr := svc.DecideMemoryCandidate(r.PathValue("id"), confirm, body.Force); kerr != nil {
			writeKnowledgeErr(w, kerr)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

// ---------- system / metrics enrichment / events ----------

func (s *Server) handleSystem(w http.ResponseWriter, r *http.Request) {
	leaseStr := "空闲"
	var lease any
	if holder, snap, ok := s.tasksSvc().LeaseHeld(); ok {
		lease = snap
		if holder != "" {
			leaseStr = holder
		}
	}
	facts := appsystem.Facts{
		LeaseStr: leaseStr, Lease: lease,
		QueueDepth: s.queueDepth(), PendingApprovals: len(s.approvalsSvc().Merged()),
		Model: s.settingsSvc().DTO(), Browser: s.browserSvc().RawStatus(),
	}
	if s.systemSvc().ConfigSummary != nil {
		facts.Config = s.systemSvc().ConfigSummary()
	}
	if s.metrics != nil {
		facts.MetricsSnapshot = s.metrics.Snapshot()
	}
	writeJSON(w, http.StatusOK, s.systemSvc().System(facts))
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok || s.bus == nil {
		writeErr(w, http.StatusServiceUnavailable, errcode.SSEUnavailable, "事件流不可用")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")
	ch := s.bus.Subscribe()
	defer s.bus.Unsubscribe(ch)
	fmt.Fprintf(w, "data: %s\n\n", `{"type":"connected","level":"info","code":"connected","source":"system","data":{"level":"info","code":"connected","source":"system"}}`)
	flusher.Flush()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			fmt.Fprintf(w, ": heartbeat\n\n")
			flusher.Flush()
		case ev, ok := <-ch:
			if !ok {
				return
			}
			// Publish already normalized a private copy; never mutate ev.Data here.
			raw, _ := json.Marshal(map[string]any{
				"type": ev.Type, "kind": ev.Type,
				"workflow_id": ev.WorkflowID, "node_id": ev.NodeID,
				"task_id": ev.TaskID, "session_id": ev.SessionID,
				"approval_id": ev.ApprovalID, "trace_id": ev.Trace().ID(),
				"level": ev.Level, "code": ev.Code, "source": ev.Source,
				"at": ev.At.Format(time.RFC3339), "data": ev.Data,
			})
			fmt.Fprintf(w, "data: %s\n\n", raw)
			flusher.Flush()
		}
	}
}

// ---------- backup ----------
// Use cases live in internal/app/system; handlers decode/write.

func writeSystemErr(w http.ResponseWriter, err *appsystem.Error) {
	writeErr(w, err.Status, err.Code, err.Msg)
}

func (s *Server) handleListBackups(w http.ResponseWriter, r *http.Request) {
	svc := s.systemSvc()
	if !svc.HasBackup() {
		unavailable(w, "备份")
		return
	}
	out, serr := svc.ListBackups()
	if serr != nil {
		writeSystemErr(w, serr)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleCreateBackup(w http.ResponseWriter, r *http.Request) {
	svc := s.systemSvc()
	if !svc.HasBackup() {
		unavailable(w, "备份")
		return
	}
	var body struct {
		Kind string `json:"kind"`
	}
	if r.ContentLength > 0 {
		_ = decodeBody(w, r, &body)
	}
	out, serr := svc.CreateBackup(body.Kind)
	if serr != nil {
		writeSystemErr(w, serr)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) handleGetBackup(w http.ResponseWriter, r *http.Request) {
	svc := s.systemSvc()
	if !svc.HasBackup() {
		unavailable(w, "备份")
		return
	}
	out, serr := svc.GetBackup(r.PathValue("id"))
	if serr != nil {
		writeSystemErr(w, serr)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleRestoreBackup(w http.ResponseWriter, r *http.Request) {
	svc := s.systemSvc()
	if !svc.HasBackup() {
		unavailable(w, "备份")
		return
	}
	var body appsystem.RestoreRequest
	if r.ContentLength > 0 {
		_ = decodeBody(w, r, &body)
	}
	var verify func(token, id string) error
	if s.authSvc().HasConfirmer() {
		verify = func(token, id string) error {
			return s.authSvc().VerifyConfirmToken(token, s.sessionID(r), "backup_restore", id)
		}
	}
	// Restored state must not keep old sessions alive.
	out, serr := svc.RestoreBackup(r.PathValue("id"), body, verify, s.revokeAllSessions)
	if serr != nil {
		writeSystemErr(w, serr)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------- cron ----------

func (s *Server) handleListCron(w http.ResponseWriter, r *http.Request) {
	svc := s.systemSvc()
	if !svc.HasCron() {
		unavailable(w, "定时任务")
		return
	}
	writeJSON(w, http.StatusOK, svc.ListCron())
}

func (s *Server) handleAddCron(w http.ResponseWriter, r *http.Request) {
	svc := s.systemSvc()
	if !svc.HasCron() {
		unavailable(w, "定时任务")
		return
	}
	var job CronJob
	if !decodeBody(w, r, &job) {
		return
	}
	out, serr := svc.AddCron(job)
	if serr != nil {
		writeSystemErr(w, serr)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) handleDeleteCron(w http.ResponseWriter, r *http.Request) {
	svc := s.systemSvc()
	if !svc.HasCron() {
		unavailable(w, "定时任务")
		return
	}
	if serr := svc.DeleteCron(r.PathValue("id")); serr != nil {
		writeSystemErr(w, serr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleToggleCron(w http.ResponseWriter, r *http.Request) {
	svc := s.systemSvc()
	if !svc.HasCron() {
		unavailable(w, "定时任务")
		return
	}
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	if serr := svc.ToggleCron(r.PathValue("id"), body.Enabled); serr != nil {
		writeSystemErr(w, serr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------- auth hardening (2FA / sessions / confirm) ----------

func (s *Server) isRemoteRequest(r *http.Request) bool {
	if !isLoopback(r) {
		return true
	}
	// Behind cloudflared the peer is loopback but Host is the CF origin.
	if cf := s.cfOrigin(); cf != "" {
		host := strings.ToLower(hostOnly(r.Host))
		if host != "localhost" && host != "127.0.0.1" {
			return true
		}
	}
	return false
}

func (s *Server) sessionID(r *http.Request) string {
	if c, err := r.Cookie(sessionCookie); err == nil {
		return c.Value
	}
	return ""
}

func writeAuthErr(w http.ResponseWriter, err *appauth.Error) {
	writeErr(w, err.Status, err.Code, err.Msg)
}

func (s *Server) handleTwoFAStatus(w http.ResponseWriter, r *http.Request) {
	svc := s.authSvc()
	if !svc.HasTwoFA() {
		unavailable(w, "2FA")
		return
	}
	writeJSON(w, http.StatusOK, svc.TwoFAStatus())
}

func (s *Server) handleTwoFAEnroll(w http.ResponseWriter, r *http.Request) {
	svc := s.authSvc()
	if !svc.HasTwoFA() {
		unavailable(w, "2FA")
		return
	}
	if s.isRemoteRequest(r) {
		writeErr(w, http.StatusForbidden, errcode.LoopbackOnly, "2FA 注册只能在本机进行")
		return
	}
	out, aerr := svc.BeginTwoFAEnroll()
	if aerr != nil {
		writeAuthErr(w, aerr)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleTwoFAConfirm(w http.ResponseWriter, r *http.Request) {
	svc := s.authSvc()
	if !svc.HasTwoFA() {
		unavailable(w, "2FA")
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	out, aerr := svc.ConfirmTwoFAEnroll(body.Code)
	if aerr != nil {
		writeAuthErr(w, aerr)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleTwoFADisable(w http.ResponseWriter, r *http.Request) {
	svc := s.authSvc()
	if !svc.HasTwoFA() {
		unavailable(w, "2FA")
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	if aerr := svc.DisableTwoFA(body.Code, !s.isRemoteRequest(r)); aerr != nil {
		writeAuthErr(w, aerr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	svc := s.authSvc()
	if !svc.HasSessions() {
		writeJSON(w, http.StatusOK, map[string]any{"sessions": []any{},
			"note": "持久会话未启用（内存会话）"})
		return
	}
	out, aerr := svc.ListSessions()
	if aerr != nil {
		writeAuthErr(w, aerr)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleRevokeSession(w http.ResponseWriter, r *http.Request) {
	svc := s.authSvc()
	if !svc.HasSessions() {
		unavailable(w, "会话管理")
		return
	}
	if aerr := svc.RevokeSession(r.PathValue("id")); aerr != nil {
		writeAuthErr(w, aerr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleRevokeRemote(w http.ResponseWriter, r *http.Request) {
	svc := s.authSvc()
	if !svc.HasSessions() {
		unavailable(w, "会话管理")
		return
	}
	out, aerr := svc.RevokeRemoteSessions()
	if aerr != nil {
		writeAuthErr(w, aerr)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleIssueConfirm(w http.ResponseWriter, r *http.Request) {
	svc := s.authSvc()
	if !svc.HasConfirmer() {
		unavailable(w, "二次确认")
		return
	}
	var body struct {
		Action   string `json:"action"`
		Resource string `json:"resource"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	out, aerr := svc.IssueConfirmToken(s.sessionID(r), body.Action, body.Resource)
	if aerr != nil {
		writeAuthErr(w, aerr)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleBrowserProbe(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kernel     string `json:"kernel"`
		Executable string `json:"executable"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	writeJSON(w, http.StatusOK, s.browserSvc().ProbeKernel(r.Context(), body.Kernel, body.Executable))
}

func (s *Server) handleBrowserKernelInstall(w http.ResponseWriter, r *http.Request) {
	out, berr := s.browserSvc().StartKernelInstall()
	if berr != nil {
		writeBrowserErr(w, berr)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
