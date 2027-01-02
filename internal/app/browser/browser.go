// Package browser is the application layer for the built-in
// browser: status/navigation/snapshot/screenshot/action use
// cases plus the browser-settings contract (persist first, then
// hot-apply). The api handlers decode and write only; the
// agent-token approved-action guard and per-operation timeouts
// live here, in the original order.
package browser

import (
	"context"
	"errors"
	"strings"
	"time"

	"lever/internal/infrastructure/errcode"
	"lever/internal/kernel"
	"lever/internal/observability/obs"
	"lever/internal/tools/browser"
)

// Service is the browser use-case set. Manager may be nil in
// partial assemblies (HasManager false; Status still answers).
type Service struct {
	DataDir string
	Manager *browser.Manager
	Log     obs.Logger
	// Config, when wired (compose), persists browser settings
	// to config.toml [browser] (A1 single source of truth);
	// nil keeps the legacy browser-settings.json path for
	// partial assemblies/tests.
	Config ConfigUpdater
}

// ConfigUpdater is the consumer-side config.toml write port.
type ConfigUpdater interface {
	UpdateValues(updates map[string]any) (map[string]any, error)
}

// Error carries the exact HTTP status, error code and message
// the handlers always returned.
type Error struct {
	Status int
	Code   string
	Msg    string
	// Retryable/NeedsApproval carry the structured browser
	// error flags through the API to the model side (MCP), so
	// the agent decides retry vs stop-and-wait from fields,
	// not message text.
	Retryable     bool
	NeedsApproval bool
	NeedsKernel   bool
}

func (e *Error) Error() string { return e.Msg }

func (s *Service) HasManager() bool { return s.Manager != nil }

// Status is the browser status payload; a missing manager is a
// 200 with running=false, as it always was.
func (s *Service) Status() map[string]any { return s.StatusFor(false) }

// StatusFor is Status with caller awareness: pending browser
// approvals are owner-only information (an agent must not learn
// approval ids or other sessions' pending acts).
func (s *Service) StatusFor(isAgent bool) map[string]any {
	if s.Manager == nil {
		return map[string]any{"running": false, "note": "浏览器管理器未就绪"}
	}
	st := s.Manager.Status()
	tools := browser.Tools()
	if !st.Enabled {
		tools = []browser.ToolSpec{} // module off: tools unregistered
	}
	out := map[string]any{
		"enabled": st.Enabled,
		"running": st.Running, "headless": st.Headless, "executable": st.Executable,
		"pid": st.PID, "cdp_address": st.CDPAddress, "current_url": st.CurrentURL,
		"current_title": st.CurrentTitle, "snapshot_id": st.SnapshotID,
		"idle_timeout_sec": st.IdleTimeoutSec, "note": st.Note,
		"started_at": st.StartedAt, "last_used_at": st.LastUsedAt,
		"profile_dir": st.ProfileDir, "profile_fallback": st.ProfileFallback,
		"user_agent":          st.UserAgent,
		"executable_path":     st.ExecutablePath,
		"kernel":              st.Kernel,
		"actual_kernel":       st.ActualKernel,
		"kernel_name":         st.KernelName,
		"kernel_path":         st.KernelPath,
		"kernel_error":        st.KernelError,
		"kernel_availability": st.KernelAvailability,
		"sessions":            st.Sessions,
		"allow_private_hosts": st.AllowPrivateHosts, "allow_fake_ip": st.AllowFakeIP,
		"tools": tools, "log": s.Manager.ActionLog(),
		"downloads": st.Downloads,
	}
	if !isAgent {
		out["approvals"] = st.Approvals
	}
	return out
}

// RawStatus is the manager status for the system payload, or nil
// when no manager is wired.
func (s *Service) RawStatus() any {
	if s.Manager == nil {
		return nil
	}
	return s.Manager.Status()
}

// snapshotDTO is the typed-outbound snapshot: every field the
// manager produced reaches the caller — in particular the
// screenshot image (Phase 2: the old hand-written whitelist
// silently stripped image_base64, so the model never saw a
// frame). The MCP layer converts image_base64 into an image
// content block and strips it from the text channel.
func snapshotDTO(snap *browser.Snapshot) map[string]any {
	els := make([]any, 0, len(snap.Elements))
	for _, el := range snap.Elements {
		row := map[string]any{
			"n": el.Ref, "ref": el.Ref, "role": el.Role, "tag": el.Tag,
			"type": el.Type, "text": el.Text, "label": el.Label,
			"placeholder": el.Placeholder, "href": el.Href,
			"disabled": el.Disabled, "is_password": el.IsPassword,
			"has_value": el.HasValue,
		}
		if el.Checked != nil {
			row["checked"] = *el.Checked
		}
		els = append(els, row)
	}
	out := map[string]any{
		"snapshot_id": snap.ID, "url": snap.URL, "title": snap.Title,
		"elements": els, "total_elements": snap.Total, "offset": snap.Offset,
		"truncated": snap.Truncated, "untrusted": true, "warning": snap.Warning,
		"captured_at":    snap.Captured,
		"observation":    snap.Observation,
		"content_source": snap.ContentSource,
		"control":        snap.Control,
		"session_id":     snap.SessionID,
		"session_kind":   snap.SessionKind,
		"session_state":  snap.SessionState,
	}
	if snap.A11y != nil {
		out["a11y"] = snap.A11y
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
	if snap.Screenshot != nil {
		out["screenshot"] = snap.Screenshot
	}
	if snap.CaptureStatus != "" {
		out["capture_status"] = snap.CaptureStatus
		out["final_url"] = snap.FinalURL
		out["net_error"] = snap.NetError
	}
	if snap.SnapshotError != "" {
		out["snapshot_error"] = snap.SnapshotError
	}
	if snap.Session != nil {
		out["session"] = snap.Session
	}
	if snap.Sessions != nil {
		out["sessions"] = snap.Sessions
	}
	if snap.Downloads != nil {
		out["downloads"] = snap.Downloads
	}
	if snap.ImageBase64 != "" {
		out["image_base64"] = snap.ImageBase64
		out["image_mime"] = snap.ImageMIME
	}
	return out
}

// ownerFor resolves the server-side owner identity. Agent-token
// callers present task/agent ids via the MCP client (never from
// model arguments — the MCP layer strips and injects them);
// everyone else is the human frontend.
func ownerFor(isAgent bool, taskID, agentID string) browser.Owner {
	if !isAgent {
		return browser.OwnerFrontend
	}
	if agentID == "" {
		agentID = "agent"
	}
	kind := "sub-agent"
	if agentID == "main-agent" {
		kind = "main-agent"
	}
	return browser.Owner{TaskID: taskID, AgentID: agentID, Kind: kind}
}

func browserErr(err error) *Error {
	code := errcode.BrowserFailed
	status := 400
	out := &Error{Status: status, Code: code, Msg: kernel.RedactSecrets(err.Error())}
	var be *browser.Error
	if errors.As(err, &be) && be.Code != "" {
		out.Code = be.Code
		out.Retryable = be.Retryable
		out.NeedsApproval = be.NeedsApproval
		out.NeedsKernel = be.NeedsKernel
		if be.Code == errcode.BrowserDisabled || be.Code == errcode.BrowserSessionForbidden {
			out.Status = 403
		}
	}
	return out
}

// Navigate loads a URL and returns the page snapshot payload.
func (s *Service) Navigate(ctx context.Context, url string) (map[string]any, *Error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	snap, err := s.Manager.Navigate(ctx, url)
	if err != nil {
		return nil, browserErr(err)
	}
	return map[string]any{"ok": true, "snapshot": snapshotDTO(snap)}, nil
}

// Snapshot returns the current page snapshot payload.
func (s *Service) Snapshot(ctx context.Context, offset, limit int) (map[string]any, *Error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	snap, err := s.Manager.Snapshot(ctx, offset, limit)
	if err != nil {
		return nil, browserErr(err)
	}
	return map[string]any{"snapshot": snapshotDTO(snap)}, nil
}

// A11y returns the read-only accessibility-tree view of one
// session for the browser page (Phase 7). Owner-session only at
// the API layer: the agent-token allowlist excludes the route,
// so a model can never use it to peek at another session.
func (s *Service) A11y(ctx context.Context, sessionID string, offset, limit int, query string, interactiveOnly bool) (map[string]any, *Error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	snap, err := s.Manager.A11ySnapshotForUser(ctx, sessionID, browser.A11yOptions{
		Offset: offset, Limit: limit, Query: query, InteractiveOnly: interactiveOnly,
	})
	if err != nil {
		return nil, browserErr(err)
	}
	return map[string]any{"snapshot": snapshotDTO(snap)}, nil
}

// Screenshot returns PNG bytes and the page URL (grid overlay
// variant when grid is set).
func (s *Service) Screenshot(ctx context.Context, grid bool) ([]byte, string, *Error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var png []byte
	var meta browser.ScreenshotMeta
	var err error
	if grid {
		png, meta, err = s.Manager.ScreenshotGrid(ctx)
	} else {
		png, meta, err = s.Manager.Screenshot(ctx)
	}
	if err != nil {
		return nil, "", browserErr(err)
	}
	return png, meta.URL, nil
}

// ActionRequest is the POST /api/browser/action body.
// OwnerTaskID/OwnerAgentID are injected by the MCP client from
// its own identity (model arguments cannot set them: they live
// outside Args and the MCP layer strips same-named args).
type ActionRequest struct {
	Tool         string         `json:"tool"`
	Action       string         `json:"action"`
	Args         map[string]any `json:"args"`
	Approved     bool           `json:"approved"`
	OwnerTaskID  string         `json:"owner_task_id,omitempty"`
	OwnerAgentID string         `json:"owner_agent_id,omitempty"`
}

// ErrUnavailable: partial assembly (api: structured 503).
var ErrUnavailable = errors.New("浏览器未就绪")

// Action executes one browser tool. An agent token may not carry
// its own approved flag — approval only comes from the owner's
// session. The guard runs before the availability check, as the
// handler always ordered it.
func (s *Service) Action(ctx context.Context, body ActionRequest, isAgent bool) (map[string]any, error) {
	if body.Approved && isAgent {
		return nil, &Error{Status: 403, Code: errcode.AgentTokenScope,
			Msg: "an agent token must not self-approve browser actions; approval can only come from the owner session"}
	}
	if s.Manager == nil {
		return nil, ErrUnavailable
	}
	toolName := body.Tool
	if toolName == "" {
		toolName = body.Action
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	owner := ownerFor(isAgent, body.OwnerTaskID, body.OwnerAgentID)
	snap, err := s.Manager.ExecuteToolAs(ctx, owner, toolName, body.Args, body.Approved)
	if err != nil {
		return nil, browserErr(err)
	}
	return map[string]any{"ok": true, "snapshot": snapshotDTO(snap)}, nil
}

// Stop stops the browser.
func (s *Service) Stop(ctx context.Context) *Error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := s.Manager.Stop(ctx); err != nil {
		return &Error{Status: 500, Code: errcode.BrowserFailed, Msg: kernel.RedactSecrets(err.Error())}
	}
	return nil
}

// ActionLog is the browser action log payload.
func (s *Service) ActionLog() map[string]any {
	return map[string]any{"log": s.Manager.ActionLog()}
}

// DecideApproval records the owner's decision on a pending
// browser approval (owner session only at the API layer).
func (s *Service) DecideApproval(id string, approve bool) (map[string]any, *Error) {
	if s.Manager == nil {
		return nil, &Error{Status: 503, Code: errcode.BrowserUnavailable, Msg: "浏览器未就绪"}
	}
	rec, err := s.Manager.DecideApproval(id, approve)
	if err != nil {
		return nil, browserErr(err)
	}
	return map[string]any{"ok": true, "approval": rec}, nil
}

// ControlAction applies one user handoff decision
// (confirm|reject|pause|resume|handback|request).
func (s *Service) ControlAction(sessionID, action string) (map[string]any, *Error) {
	if s.Manager == nil {
		return nil, &Error{Status: 503, Code: errcode.BrowserUnavailable, Msg: "浏览器未就绪"}
	}
	info, err := s.Manager.ControlAction(sessionID, action)
	if err != nil {
		return nil, browserErr(err)
	}
	return map[string]any{"ok": true, "session": info}, nil
}

// ---------- browser settings (极简浏览器) ----------
//
// allow_private_hosts + allow_fake_ip + kernel, editable on the
// settings page, persisted to config.toml [browser] and
// hot-applied to the running browser manager (next navigation /
// next launch uses them).

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// SettingsDTO is the browser-settings payload.
func (s *Service) SettingsDTO() map[string]any {
	if s.Manager == nil {
		return map[string]any{"available": false, "allow_private_hosts": []string{}, "allow_fake_ip": true}
	}
	bs := s.Manager.BrowserSettings()
	hosts := bs.AllowPrivateHosts
	if hosts == nil {
		hosts = []string{}
	}
	st := s.Manager.Status()
	kernel := bs.Kernel
	if kernel == "" {
		kernel = browser.KernelAuto
	}
	det := browser.DetectKernel(kernel, bs.ExecutablePath)
	return map[string]any{
		"available": true, "enabled": s.Manager.Enabled(),
		"allow_private_hosts":      hosts,
		"allow_private_hosts_text": strings.Join(hosts, ", "),
		"allow_fake_ip":            bs.AllowFakeIP,
		"profile_dir":              st.ProfileDir,
		"executable_path":          firstNonEmpty(bs.ExecutablePath, st.ExecutablePath),
		"kernel":                   kernel,
		"actual_kernel":            det.Actual,
		"kernel_name":              det.ActualName,
		"kernel_path":              det.Path,
		"kernel_error":             det.Error,
		"kernel_hint":              det.Hint,
		"kernel_searched":          det.Searched,
	}
}

// UpdateSettingsRequest is the PUT browser-settings body; nil
// fields keep their current values.
type UpdateSettingsRequest struct {
	AllowPrivateHosts     *string  `json:"allow_private_hosts"`
	AllowPrivateHostsList []string `json:"allow_private_hosts_list"`
	AllowFakeIP           *bool    `json:"allow_fake_ip"`
	ExecutablePath        *string  `json:"executable_path"`
	Kernel                *string  `json:"kernel"`
}

// UpdateSettings validates, persists, then hot-applies (same
// contract as model settings).
func (s *Service) UpdateSettings(req UpdateSettingsRequest) *Error {
	next := s.Manager.BrowserSettings()
	if req.AllowPrivateHosts != nil {
		hosts, err := browser.ParseAllowPrivateHosts(*req.AllowPrivateHosts)
		if err != nil {
			return &Error{Status: 400, Code: errcode.BadBrowserSettings, Msg: kernel.RedactSecrets(err.Error())}
		}
		next.AllowPrivateHosts = hosts
	}
	if req.AllowPrivateHostsList != nil {
		next.AllowPrivateHosts = req.AllowPrivateHostsList
	}
	if req.AllowFakeIP != nil {
		next.AllowFakeIP = *req.AllowFakeIP
	}
	if req.ExecutablePath != nil {
		next.ExecutablePath = *req.ExecutablePath
	}
	if req.Kernel != nil {
		next.Kernel = *req.Kernel
	}
	if err := next.Validate(); err != nil {
		return &Error{Status: 400, Code: errcode.BadBrowserSettings, Msg: kernel.RedactSecrets(err.Error())}
	}
	if s.Config != nil {
		updates := map[string]any{
			"browser.allow_private_hosts": strings.Join(next.AllowPrivateHosts, ", "),
			"browser.allow_fake_ip":       next.AllowFakeIP,
			"browser.executable":          next.ExecutablePath,
		}
		if next.Kernel != "" {
			updates["browser.kernel"] = next.Kernel
		}
		if _, err := s.Config.UpdateValues(updates); err != nil {
			return &Error{Status: 400, Code: errcode.BadBrowserSettings, Msg: kernel.RedactSecrets(err.Error())}
		}
	} else if err := browser.SaveSettings(s.DataDir, next); err != nil {
		return &Error{Status: 500, Code: errcode.SaveFailed, Msg: "保存浏览器设置失败：" + kernel.RedactSecrets(err.Error())}
	}
	s.Manager.SetBrowserSettings(next)
	if s.Log != nil {
		s.Log.Info("browser_settings_updated",
			"allow_private_hosts", strings.Join(next.AllowPrivateHosts, ","),
			"allow_fake_ip", next.AllowFakeIP, "kernel", next.Kernel)
	}
	return nil
}

// ProbeKernel is the mini-browser page real launch probe: it
// starts the chosen kernel headless on a temp profile and
// verifies CDP, instead of trusting file existence.
func (s *Service) ProbeKernel(ctx context.Context, kernel, executable string) map[string]any {
	noSandbox := false
	if s.Manager != nil {
		noSandbox = s.Manager.NoSandbox()
		// Empty body = probe the saved configuration (the
		// mini-browser page has no unsaved kernel picker).
		bs := s.Manager.BrowserSettings()
		if kernel == "" {
			kernel = bs.Kernel
		}
		if executable == "" {
			executable = bs.ExecutablePath
		}
	}
	res := browser.ProbeKernel(ctx, kernel, executable, noSandbox)
	return map[string]any{
		"ok": res.OK, "kernel": res.Kernel, "actual": res.Actual,
		"actual_name": res.ActualName, "path": res.Path,
		"user_agent": res.UserAgent, "duration_ms": res.DurationMs,
		"error": res.Error, "hint": res.Hint,
	}
}

// StartKernelInstall starts (or joins) the on-demand Chromium
// install offered by the mini-browser page when no kernel is
// available. Owner-session only at the API layer.
func (s *Service) StartKernelInstall() (map[string]any, *Error) {
	if s.Manager == nil {
		return nil, &Error{Status: 503, Code: errcode.BrowserUnavailable, Msg: "浏览器管理器未就绪"}
	}
	av := s.Manager.StartKernelInstall()
	return map[string]any{"ok": true, "kernel_availability": av}, nil
}
