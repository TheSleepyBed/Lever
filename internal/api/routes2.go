package api

// Capabilities / browser / memory / system / backup / cron / auth.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"lever/internal/backup"
	"lever/internal/browser"
	"lever/internal/mcp"
	"lever/internal/memory"
	"lever/internal/policy"
	"lever/internal/skill"
)

// ---------- capabilities ----------

func toStringSlice(v any) []string {
	switch t := v.(type) {
	case []string:
		return t
	case []any:
		out := []string{}
		for _, e := range t {
			if str, ok := e.(string); ok {
				out = append(out, str)
			}
		}
		return out
	}
	return nil
}

func approvalLabel(status string) string {
	switch status {
	case "approved":
		return "已批准"
	case "rejected":
		return "已拒绝"
	case "needs_review":
		return "待复审"
	default:
		return "待审批"
	}
}

func (s *Server) handleCapabilities(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	// Reconcile into dsh on read too: the page always shows the
	// true synced set, even after a restart or manual file edit.
	sync := s.syncCapabilities()
	syncedMCP, syncedSkill := map[string]bool{}, map[string]bool{}
	for _, n := range toStringSlice(sync["mcp"]) {
		syncedMCP[n] = true
	}
	for _, n := range toStringSlice(sync["skills"]) {
		syncedSkill[n] = true
	}
	skills := []any{}
	mcps := []any{}
	if d.Skills != nil {
		if list, err := d.Skills.List(); err == nil {
			for _, sk := range list {
				enabled := false
				if d.Toggles != nil {
					enabled = d.Toggles.SkillEnabled(sk.Manifest.ID)
				}
				skills = append(skills, map[string]any{
					"id": sk.Manifest.ID, "name": sk.Manifest.Name, "kind": "Skill",
					"source": sk.Manifest.Source, "version": sk.Manifest.Version,
					"description": sk.Manifest.Description,
					"hash":        "sha256:" + sk.Hash, "approved_hash": sk.ApprovedHash,
					"enabled": enabled && sk.Loadable(), "manual_enabled": enabled,
					"dsh_synced": syncedSkill[sk.Manifest.ID], "approval": approvalLabel(string(sk.Status)),
					"status": string(sk.Status), "risk": sk.RiskLevel(),
					"perm":         strings.Join(sk.Manifest.Permissions, " · "),
					"permissions":  sk.Manifest.Permissions,
					"capabilities": sk.Manifest.Capabilities,
				})
			}
		}
	}
	if d.MCP != nil {
		if list, err := d.MCP.List(); err == nil {
			for _, srv := range list {
				enabled := false
				if d.Toggles != nil {
					enabled = d.Toggles.MCPEnabled(srv.Config.Name)
				}
				mcps = append(mcps, map[string]any{
					"id": srv.Config.Name, "name": srv.Config.Name, "kind": "MCP",
					"source": srv.Config.Command, "version": "",
					"hash": "sha256:" + srv.Hash, "approved_hash": srv.ApprovedHash,
					"enabled": enabled && srv.Status == mcp.StatusApproved, "manual_enabled": enabled,
					"dsh_synced": syncedMCP[srv.Config.Name], "env_allowlist": srv.Config.EnvAllowlist, "risk": "L3",
					"approval": approvalLabel(string(srv.Status)),
					"status":   string(srv.Status),
					"perm":     "stdio 子进程 · 工具返回不可信",
					"command":  srv.Config.Command, "args": srv.Config.Args,
					"restarts": srv.Restarts, "last_error": srv.LastError,
				})
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"skills": skills, "mcp": mcps, "dsh_sync": sync,
		"node_capabilities": policy.Capabilities(),
		"note":              "未批准/哈希变化的 Skill/MCP 不可加载（fail-closed）；批准锁定哈希，更新需复审",
	})
}

func (s *Server) handleRegisterSkill(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Skills == nil {
		unavailable(w, "Skill 管理器")
		return
	}
	var body struct {
		Manifest skill.Manifest `json:"manifest"`
		Content  string         `json:"content"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	if body.Manifest.ID == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "manifest.id 不能为空")
		return
	}
	sk, err := d.Skills.Register(body.Manifest, []byte(body.Content))
	if err != nil {
		// Already registered: treat as update (hash change -> re-review).
		sk, err = d.Skills.Update(body.Manifest, []byte(body.Content))
		if err != nil {
			writeErr(w, http.StatusBadRequest, "register_failed", err.Error())
			return
		}
	}
	if d.Toggles != nil {
		d.Toggles.SetSkillContent(body.Manifest.ID, body.Content)
	}
	// Pre-change snapshot before extension changes take effect.
	s.snapshotBeforeChange()
	writeJSON(w, http.StatusCreated, map[string]any{"skill": sk, "status": string(sk.Status), "dsh_sync": s.syncCapabilities()})
}

func (s *Server) handleRegisterMCP(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.MCP == nil {
		unavailable(w, "MCP 管理器")
		return
	}
	var body struct {
		Config mcp.ServerConfig `json:"config"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	if body.Config.Name == "" || body.Config.Command == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "config.name/command 不能为空")
		return
	}
	srv, err := d.MCP.Register(body.Config)
	if err != nil {
		srv, err = d.MCP.Update(body.Config)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "register_failed", err.Error())
			return
		}
	}
	s.snapshotBeforeChange()
	writeJSON(w, http.StatusCreated, map[string]any{"mcp": srv, "status": string(srv.Status), "dsh_sync": s.syncCapabilities()})
}

// handleInstallCapability is the missing-capability "一键安装" path:
// it registers the named capability as pending approval. It never
// downloads or executes unknown code by itself.
func (s *Server) handleInstallCapability(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	var body struct {
		Name    string `json:"name"`
		Kind    string `json:"kind"`
		Source  string `json:"source"`
		Version string `json:"version"`
		Content string `json:"content"`
		Command string `json:"command"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	name := slugify(strings.TrimPrefix(strings.TrimPrefix(body.Name, "skill:"), "mcp:"))
	if name == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "name 不能为空")
		return
	}
	s.snapshotBeforeChange()
	if strings.EqualFold(body.Kind, "mcp") {
		if d.MCP == nil {
			unavailable(w, "MCP 管理器")
			return
		}
		if body.Command == "" {
			writeErr(w, http.StatusBadRequest, "needs_command",
				"MCP 安装需要明确的 command；不会自动下载执行未知程序")
			return
		}
		srv, err := d.MCP.Register(mcp.ServerConfig{Name: name, Command: body.Command})
		if err != nil {
			writeErr(w, http.StatusBadRequest, "register_failed", err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "status": string(srv.Status),
			"note": "已注册为待审批，批准后才可调用"})
		return
	}
	if d.Skills == nil {
		unavailable(w, "Skill 管理器")
		return
	}
	sk, err := d.Skills.Register(skill.Manifest{
		ID: name, Name: body.Name, Version: body.Version,
		Description: "待补齐能力（安装入口注册）", Source: body.Source,
	}, []byte(body.Content))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "register_failed", err.Error())
		return
	}
	if d.Toggles != nil && body.Content != "" {
		d.Toggles.SetSkillContent(name, body.Content)
	}
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "status": string(sk.Status),
		"note": "已注册为待审批，批准并锁定哈希后才可加载"})
}

func (s *Server) handleCapabilityDecision(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		d := s.dep()
		id := r.PathValue("id")
		var body struct {
			Enabled *bool  `json:"enabled"`
			Kind    string `json:"kind"`
		}
		if r.ContentLength > 0 {
			_ = decodeBody(w, r, &body)
		}
		// Resolve kind: explicit, else skill registry first, then MCP.
		kind := strings.ToLower(body.Kind)
		if kind == "" {
			if d.Skills != nil {
				if list, err := d.Skills.List(); err == nil {
					for _, sk := range list {
						if sk.Manifest.ID == id {
							kind = "skill"
						}
					}
				}
			}
			if kind == "" && d.MCP != nil {
				if list, err := d.MCP.List(); err == nil {
					for _, srv := range list {
						if srv.Config.Name == id {
							kind = "mcp"
						}
					}
				}
			}
		}
		if kind == "" {
			writeErr(w, http.StatusNotFound, "not_found", "能力不存在："+id)
			return
		}
		var err error
		switch action {
		case "approve":
			s.snapshotBeforeChange()
			if kind == "skill" {
				_, err = d.Skills.Approve(id)
			} else {
				_, err = d.MCP.Approve(id)
			}
		case "reject":
			if kind == "skill" {
				_, err = d.Skills.Reject(id)
			} else {
				_, err = d.MCP.Reject(id)
			}
		case "toggle":
			if body.Enabled == nil {
				writeErr(w, http.StatusBadRequest, "bad_request", "enabled 必填")
				return
			}
			if *body.Enabled {
				// Fail-closed: unapproved cannot be enabled.
				approved := false
				if kind == "skill" && d.Skills != nil {
					if list, e := d.Skills.List(); e == nil {
						for _, sk := range list {
							if sk.Manifest.ID == id && sk.Loadable() {
								approved = true
							}
						}
					}
				}
				if kind == "mcp" && d.MCP != nil {
					if list, e := d.MCP.List(); e == nil {
						for _, srv := range list {
							if srv.Config.Name == id && srv.Status == mcp.StatusApproved {
								approved = true
							}
						}
					}
				}
				if !approved {
					writeErr(w, http.StatusForbidden, "not_approved", "未审批的扩展不能启用（fail-closed）")
					return
				}
			}
			if d.Toggles != nil {
				if kind == "skill" {
					d.Toggles.SetSkillEnabled(id, *body.Enabled)
				} else {
					d.Toggles.SetMCPEnabled(id, *body.Enabled)
				}
			}
		case "delete":
			s.snapshotBeforeChange()
			if kind == "skill" {
				err = d.Skills.Uninstall(id)
			} else {
				err = d.MCP.Unregister(id)
			}
		}
		if err != nil {
			writeErr(w, http.StatusBadRequest, "capability_failed", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id, "kind": kind, "dsh_sync": s.syncCapabilities()})
	}
}

func (s *Server) snapshotBeforeChange() {
	if d := s.dep(); d.Backup != nil {
		go func() { _, _ = d.Backup.Snapshot(backup.PreChange) }()
	}
}

// ---------- browser ----------

func (s *Server) handleBrowserStatus(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Browser == nil {
		writeJSON(w, http.StatusOK, map[string]any{"running": false, "note": "浏览器管理器未就绪"})
		return
	}
	st := d.Browser.Status()
	writeJSON(w, http.StatusOK, map[string]any{
		"running": st.Running, "headless": st.Headless, "executable": st.Executable,
		"pid": st.PID, "cdp_address": st.CDPAddress, "current_url": st.CurrentURL,
		"current_title": st.CurrentTitle, "snapshot_id": st.SnapshotID,
		"idle_timeout_sec": st.IdleTimeoutSec, "note": st.Note,
		"profile_dir": st.ProfileDir, "user_agent": st.UserAgent,
		"executable_path":     st.ExecutablePath,
		"allow_private_hosts": st.AllowPrivateHosts, "allow_fake_ip": st.AllowFakeIP,
		"tools": browser.Tools(), "log": d.Browser.ActionLog(),
	})
}

func snapshotDTO(snap *browser.Snapshot) map[string]any {
	els := make([]any, 0, len(snap.Elements))
	for _, el := range snap.Elements {
		els = append(els, map[string]any{
			"n": el.Ref, "ref": el.Ref, "role": el.Role, "tag": el.Tag,
			"type": el.Type, "text": el.Text, "label": el.Label,
			"placeholder": el.Placeholder, "href": el.Href,
			"disabled": el.Disabled, "is_password": el.IsPassword,
		})
	}
	out := map[string]any{
		"snapshot_id": snap.ID, "url": snap.URL, "title": snap.Title,
		"elements": els, "total_elements": snap.Total, "offset": snap.Offset,
		"truncated": snap.Truncated, "untrusted": true, "warning": snap.Warning,
	}
	if snap.Source != nil {
		out["source"] = snap.Source
	}
	if snap.Mouse != nil {
		out["mouse"] = snap.Mouse
	}
	if snap.Grid != nil {
		out["grid"] = snap.Grid
	}
	return out
}

func (s *Server) handleBrowserNavigate(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Browser == nil {
		unavailable(w, "浏览器")
		return
	}
	var body struct {
		URL string `json:"url"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	snap, err := d.Browser.Navigate(ctx, body.URL)
	if err != nil {
		code := "browser_failed"
		var be *browser.Error
		if errors.As(err, &be) {
			code = be.Code
		}
		writeErr(w, http.StatusBadRequest, code, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "snapshot": snapshotDTO(snap)})
}

func (s *Server) handleBrowserSnapshot(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Browser == nil {
		unavailable(w, "浏览器")
		return
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	snap, err := d.Browser.Snapshot(ctx, offset, limit)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "browser_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"snapshot": snapshotDTO(snap)})
}

func (s *Server) handleBrowserScreenshot(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Browser == nil {
		unavailable(w, "浏览器")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	var png []byte
	var meta browser.ScreenshotMeta
	var err error
	if r.URL.Query().Get("grid") == "1" {
		png, meta, err = d.Browser.ScreenshotGrid(ctx)
	} else {
		png, meta, err = d.Browser.Screenshot(ctx)
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, "browser_failed", err.Error())
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("X-Screenshot-URL", meta.URL)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(png)
}

func (s *Server) handleBrowserAction(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	var body struct {
		Tool     string         `json:"tool"`
		Action   string         `json:"action"`
		Args     map[string]any `json:"args"`
		Approved bool           `json:"approved"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	if body.Approved && s.isAgentRequest(r) {
		writeErr(w, http.StatusForbidden, "agent_token_scope",
			"agent token 不能自带 approved 执行浏览器动作，批准只能由主人会话给出")
		return
	}
	if d.Browser == nil {
		unavailable(w, "浏览器")
		return
	}
	toolName := body.Tool
	if toolName == "" {
		toolName = body.Action
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	snap, err := d.Browser.ExecuteTool(ctx, toolName, body.Args, body.Approved)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "browser_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "snapshot": snapshotDTO(snap)})
}

func (s *Server) handleBrowserStop(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Browser == nil {
		unavailable(w, "浏览器")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	if err := d.Browser.Stop(ctx); err != nil {
		writeErr(w, http.StatusInternalServerError, "browser_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleBrowserLog(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Browser == nil {
		unavailable(w, "浏览器")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"log": d.Browser.ActionLog()})
}

// ---------- memory ----------

func (s *Server) handleListMemory(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Memory == nil {
		unavailable(w, "记忆存储")
		return
	}
	q := r.URL.Query().Get("q")
	var entries []memory.IndexEntry
	var err error
	if q != "" {
		entries, err = d.Memory.Search(q, 50)
	} else {
		entries, err = d.Memory.List()
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "memory_failed", err.Error())
		return
	}
	items := make([]any, 0, len(entries))
	for _, e := range entries {
		content, _ := d.Memory.Read(e.Path)
		items = append(items, map[string]any{
			"id": e.Path, "key": firstNonEmptyStr(e.Title, e.Path),
			"value": truncateRunes(content, 500), "content": content,
			"path": e.Path, "category": e.Category, "source": e.Category,
			"updated": e.UpdatedAt.Format("2006-01-02 15:04"), "size": e.Size,
			"sha256": e.SHA256,
		})
	}
	cands, _ := d.Memory.Candidates()
	if cands == nil {
		cands = []memory.Candidate{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"memory": items, "items": items, "entries": entries, "candidates": cands,
	})
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func (s *Server) handleCreateMemory(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Memory == nil {
		unavailable(w, "记忆存储")
		return
	}
	var body struct {
		Key      string `json:"key"`
		Value    string `json:"value"`
		Path     string `json:"path"`
		Content  string `json:"content"`
		Category string `json:"category"`
		Source   string `json:"source"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	source := firstNonEmptyStr(body.Source, "ui")
	if body.Path != "" {
		content := firstNonEmptyStr(body.Content, body.Value)
		ver, err := d.Memory.Write(body.Path, content, source)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "memory_failed", err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "path": body.Path, "version": ver})
		return
	}
	if strings.TrimSpace(body.Key) == "" || strings.TrimSpace(body.Value) == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "key/value 或 path/content 必填")
		return
	}
	// Human-entered memory: append to preferences with key heading
	// (versioned, reversible) rather than the candidate queue.
	entry := "## " + strings.TrimSpace(body.Key) + "\n\n" + strings.TrimSpace(body.Value)
	if err := d.Memory.Append("preferences.md", entry, source); err != nil {
		writeErr(w, http.StatusInternalServerError, "memory_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "path": "preferences.md"})
}

func (s *Server) handleReadMemory(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Memory == nil {
		unavailable(w, "记忆存储")
		return
	}
	path := r.PathValue("path")
	content, err := d.Memory.Read(path)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	history, _ := d.Memory.History(path)
	writeJSON(w, http.StatusOK, map[string]any{
		"path": path, "content": content, "history": history,
	})
}

func (s *Server) handleWriteMemory(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Memory == nil {
		unavailable(w, "记忆存储")
		return
	}
	var body struct {
		Content string `json:"content"`
		Value   string `json:"value"`
		Source  string `json:"source"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	ver, err := d.Memory.Write(r.PathValue("path"),
		firstNonEmptyStr(body.Content, body.Value), firstNonEmptyStr(body.Source, "ui"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "memory_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": ver})
}

func (s *Server) handleDeleteMemory(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Memory == nil {
		unavailable(w, "记忆存储")
		return
	}
	path := r.PathValue("path")
	if _, err := memory.ValidatePath(path); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_path", err.Error())
		return
	}
	abs := filepath.Join(d.Memory.Dir(), filepath.FromSlash(path))
	if err := os.Remove(abs); err != nil && !os.IsNotExist(err) {
		writeErr(w, http.StatusInternalServerError, "memory_failed", err.Error())
		return
	}
	_ = d.Memory.Reindex()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": path})
}

func (s *Server) handleMemoryCandidates(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Memory == nil {
		unavailable(w, "记忆存储")
		return
	}
	cands, err := d.Memory.Candidates()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "memory_failed", err.Error())
		return
	}
	if cands == nil {
		cands = []memory.Candidate{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"candidates": cands})
}

func (s *Server) handleMemoryCandidateDecision(confirm bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		d := s.dep()
		if d.Memory == nil {
			unavailable(w, "记忆存储")
			return
		}
		var body struct {
			Force bool `json:"force"`
		}
		if r.ContentLength > 0 {
			_ = decodeBody(w, r, &body)
		}
		var err error
		if confirm {
			err = d.Memory.Confirm(r.PathValue("id"), body.Force)
		} else {
			err = d.Memory.Reject(r.PathValue("id"))
		}
		if err != nil {
			writeErr(w, http.StatusBadRequest, "memory_failed", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

// ---------- system / metrics enrichment / events ----------

func (s *Server) handleSystem(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	leaseStr := "空闲"
	var lease any
	if d.Tasks != nil {
		snap := d.Tasks.Lease()
		lease = snap
		if snap.Held && snap.Holder != "" {
			leaseStr = snap.Holder
		}
	}
	out := map[string]any{
		"version": firstNonEmptyStr(d.Version, "dev"),
		"os":      runtime.GOOS + "/" + runtime.GOARCH,
		"lease":   leaseStr, "lease_detail": lease,
		"queue_depth": s.queueDepth(), "pending_approvals": len(s.mergedApprovals()),
		"model": s.modelSettingsDTO(), "search": nil, "browser": nil,
		"workspace": d.Workspace,
	}
	if d.SearchStatus != nil {
		out["search"] = d.SearchStatus()
	}
	if d.Browser != nil {
		out["browser"] = d.Browser.Status()
	}
	if d.CoreStatus != nil {
		out["core"] = d.CoreStatus()
	}
	if d.Resource != nil {
		dec := d.Resource.Last()
		out["resource"] = map[string]any{
			"level": dec.Level.String(), "allow_dispatch": dec.AllowDispatch,
			"reasons": dec.Reasons, "metrics": dec.Metrics,
		}
	}
	if d.Watchdog != nil {
		out["watchdog"] = d.Watchdog.Last()
	}
	if s.cfg != nil {
		out["config"] = s.cfg.Summary()
	}
	if s.metrics != nil {
		snap := s.metrics.Snapshot()
		out["rss_mb"] = rssMB(snap)
		out["uptime_s"] = snap["uptime_s"]
	}
	writeJSON(w, http.StatusOK, out)
}

func rssMB(snap map[string]any) float64 {
	switch v := snap["process_rss_bytes"].(type) {
	case int64:
		return float64(v) / (1 << 20)
	case float64:
		return v / (1 << 20)
	case int:
		return float64(v) / (1 << 20)
	}
	return 0
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok || s.bus == nil {
		writeErr(w, http.StatusServiceUnavailable, "sse_unavailable", "事件流不可用")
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
				"level": ev.Level, "code": ev.Code, "source": ev.Source,
				"at": ev.At.Format(time.RFC3339), "data": ev.Data,
			})
			fmt.Fprintf(w, "data: %s\n\n", raw)
			flusher.Flush()
		}
	}
}

// ---------- backup ----------

func (s *Server) handleListBackups(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Backup == nil {
		unavailable(w, "备份")
		return
	}
	list, err := d.Backup.List()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "backup_failed", err.Error())
		return
	}
	if list == nil {
		list = []backup.Manifest{}
	}
	var last any
	if len(list) > 0 { // newest first
		last = list[0]
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"backups": list, "snapshots": list,
		"count": len(list), "last_snapshot": last,
	})
}

func (s *Server) handleCreateBackup(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Backup == nil {
		unavailable(w, "备份")
		return
	}
	var body struct {
		Kind string `json:"kind"`
	}
	if r.ContentLength > 0 {
		_ = decodeBody(w, r, &body)
	}
	kind := backup.Kind(body.Kind)
	switch kind {
	case backup.Daily, backup.Weekly, backup.PreChange, backup.Manual:
	case "extensions-snapshot", "":
		kind = backup.PreChange
	default:
		kind = backup.Manual
	}
	man, err := d.Backup.Snapshot(kind)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "backup_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "backup": man})
}

func (s *Server) handleGetBackup(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Backup == nil {
		unavailable(w, "备份")
		return
	}
	man, err := d.Backup.Verify(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "backup_verify_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"backup": man, "verified": true})
}

func (s *Server) handleRestoreBackup(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Backup == nil {
		unavailable(w, "备份")
		return
	}
	var body struct {
		ID           string `json:"id"`
		Confirm      bool   `json:"confirm"`
		ConfirmToken string `json:"confirm_token"`
	}
	if r.ContentLength > 0 {
		_ = decodeBody(w, r, &body)
	}
	id := r.PathValue("id")
	if id == "" {
		id = body.ID
	}
	if id == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "缺少备份 id")
		return
	}
	if !body.Confirm && body.ConfirmToken == "" {
		writeErr(w, http.StatusBadRequest, "confirm_required",
			"恢复是危险操作：传 confirm=true（或二次确认令牌）；恢复前会自动快照当前状态")
		return
	}
	if body.ConfirmToken != "" && d.Confirmer != nil {
		if err := d.Confirmer.Verify(body.ConfirmToken, s.sessionID(r), "backup_restore", id); err != nil {
			writeErr(w, http.StatusForbidden, "bad_confirm_token", err.Error())
			return
		}
	}
	man, err := d.Backup.Restore(id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "restore_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "backup": man,
		"note": "已恢复（恢复前状态已自动快照）；数据库类文件需重启服务后完全生效",
	})
}

// ---------- cron ----------

func (s *Server) handleListCron(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Cron == nil {
		unavailable(w, "定时任务")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cron": d.Cron.List(), "jobs": d.Cron.List()})
}

func (s *Server) handleAddCron(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Cron == nil {
		unavailable(w, "定时任务")
		return
	}
	var job CronJob
	if !decodeBody(w, r, &job) {
		return
	}
	if job.ID == "" {
		job.ID = newID("cron_")
	}
	if err := d.Cron.Add(job); err != nil {
		writeErr(w, http.StatusBadRequest, "cron_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "job": job})
}

func (s *Server) handleDeleteCron(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Cron == nil {
		unavailable(w, "定时任务")
		return
	}
	if !d.Cron.Remove(r.PathValue("id")) {
		writeErr(w, http.StatusNotFound, "not_found", "定时任务不存在")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleToggleCron(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Cron == nil {
		unavailable(w, "定时任务")
		return
	}
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	if !d.Cron.SetEnabled(r.PathValue("id"), body.Enabled) {
		writeErr(w, http.StatusNotFound, "not_found", "定时任务不存在")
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

func (s *Server) handleTwoFAStatus(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.TwoFA == nil {
		unavailable(w, "2FA")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"enrolled": d.TwoFA.Enrolled(), "recovery_remaining": d.TwoFA.RecoveryRemaining(),
		"remote_requires_2fa": true,
	})
}

func (s *Server) handleTwoFAEnroll(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.TwoFA == nil {
		unavailable(w, "2FA")
		return
	}
	if s.isRemoteRequest(r) {
		writeErr(w, http.StatusForbidden, "loopback_only", "2FA 注册只能在本机进行")
		return
	}
	secret, uri, err := d.TwoFA.BeginEnroll("Lever", "owner")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "enroll_failed", err.Error())
		return
	}
	// Secret shown once, to the local authenticated user, for the
	// authenticator app; never logged.
	writeJSON(w, http.StatusOK, map[string]any{"secret": secret, "otpauth_uri": uri})
}

func (s *Server) handleTwoFAConfirm(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.TwoFA == nil {
		unavailable(w, "2FA")
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	recovery, err := d.TwoFA.ConfirmEnroll(body.Code)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "confirm_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "recovery_codes": recovery,
		"note": "恢复码只显示这一次，请离线保存；恢复码只能在本机使用"})
}

func (s *Server) handleTwoFADisable(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.TwoFA == nil {
		unavailable(w, "2FA")
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	if err := d.TwoFA.Disable(body.Code, !s.isRemoteRequest(r)); err != nil {
		writeErr(w, http.StatusBadRequest, "disable_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Sessions == nil {
		writeJSON(w, http.StatusOK, map[string]any{"sessions": []any{},
			"note": "持久会话未启用（内存会话）"})
		return
	}
	list, err := d.Sessions.List()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "sessions_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": list})
}

func (s *Server) handleRevokeSession(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Sessions == nil {
		unavailable(w, "会话管理")
		return
	}
	if err := d.Sessions.Revoke(r.PathValue("id")); err != nil {
		writeErr(w, http.StatusBadRequest, "revoke_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleRevokeRemote(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Sessions == nil {
		unavailable(w, "会话管理")
		return
	}
	n, err := d.Sessions.RevokeAllRemote()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "revoke_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "revoked": n})
}

func (s *Server) handleIssueConfirm(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Confirmer == nil {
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
	token, err := d.Confirmer.Issue(s.sessionID(r), body.Action, body.Resource)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "confirm_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"confirm_token": token, "ttl_s": 300})
}
