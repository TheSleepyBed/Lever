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
	"lever/internal/observability/obs"
	"lever/internal/tools/browser"
)

// Service is the browser use-case set. Manager may be nil in
// partial assemblies (HasManager false; Status still answers).
type Service struct {
	DataDir string
	Manager *browser.Manager
	Log     obs.Logger
}

// Error carries the exact HTTP status, error code and message
// the handlers always returned.
type Error struct {
	Status int
	Code   string
	Msg    string
}

func (e *Error) Error() string { return e.Msg }

func (s *Service) HasManager() bool { return s.Manager != nil }

// Status is the browser status payload; a missing manager is a
// 200 with running=false, as it always was.
func (s *Service) Status() map[string]any {
	if s.Manager == nil {
		return map[string]any{"running": false, "note": "浏览器管理器未就绪"}
	}
	st := s.Manager.Status()
	return map[string]any{
		"running": st.Running, "headless": st.Headless, "executable": st.Executable,
		"pid": st.PID, "cdp_address": st.CDPAddress, "current_url": st.CurrentURL,
		"current_title": st.CurrentTitle, "snapshot_id": st.SnapshotID,
		"idle_timeout_sec": st.IdleTimeoutSec, "note": st.Note,
		"profile_dir": st.ProfileDir, "user_agent": st.UserAgent,
		"executable_path":     st.ExecutablePath,
		"allow_private_hosts": st.AllowPrivateHosts, "allow_fake_ip": st.AllowFakeIP,
		"tools": browser.Tools(), "log": s.Manager.ActionLog(),
	}
}

// RawStatus is the manager status for the system payload, or nil
// when no manager is wired.
func (s *Service) RawStatus() any {
	if s.Manager == nil {
		return nil
	}
	return s.Manager.Status()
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

// Navigate loads a URL and returns the page snapshot payload.
func (s *Service) Navigate(ctx context.Context, url string) (map[string]any, *Error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	snap, err := s.Manager.Navigate(ctx, url)
	if err != nil {
		code := errcode.BrowserFailed
		var be *browser.Error
		if errors.As(err, &be) {
			code = be.Code
		}
		return nil, &Error{400, code, err.Error()}
	}
	return map[string]any{"ok": true, "snapshot": snapshotDTO(snap)}, nil
}

// Snapshot returns the current page snapshot payload.
func (s *Service) Snapshot(ctx context.Context, offset, limit int) (map[string]any, *Error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	snap, err := s.Manager.Snapshot(ctx, offset, limit)
	if err != nil {
		return nil, &Error{400, errcode.BrowserFailed, err.Error()}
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
		return nil, "", &Error{400, errcode.BrowserFailed, err.Error()}
	}
	return png, meta.URL, nil
}

// ActionRequest is the POST /api/browser/action body.
type ActionRequest struct {
	Tool     string         `json:"tool"`
	Action   string         `json:"action"`
	Args     map[string]any `json:"args"`
	Approved bool           `json:"approved"`
}

// ErrUnavailable: partial assembly (api: structured 503).
var ErrUnavailable = errors.New("浏览器未就绪")

// Action executes one browser tool. An agent token may not carry
// its own approved flag — approval only comes from the owner's
// session. The guard runs before the availability check, as the
// handler always ordered it.
func (s *Service) Action(ctx context.Context, body ActionRequest, isAgent bool) (map[string]any, error) {
	if body.Approved && isAgent {
		return nil, &Error{403, errcode.AgentTokenScope,
			"agent token 不能自带 approved 执行浏览器动作，批准只能由主人会话给出"}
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
	snap, err := s.Manager.ExecuteTool(ctx, toolName, body.Args, body.Approved)
	if err != nil {
		code := errcode.BrowserFailed
		var be *browser.Error
		if errors.As(err, &be) && be.Code != "" {
			code = be.Code // needs_approval / navigation_failed reach the agent verbatim
		}
		return nil, &Error{400, code, err.Error()}
	}
	return map[string]any{"ok": true, "snapshot": snapshotDTO(snap)}, nil
}

// Stop stops the browser.
func (s *Service) Stop(ctx context.Context) *Error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := s.Manager.Stop(ctx); err != nil {
		return &Error{500, errcode.BrowserFailed, err.Error()}
	}
	return nil
}

// ActionLog is the browser action log payload.
func (s *Service) ActionLog() map[string]any {
	return map[string]any{"log": s.Manager.ActionLog()}
}

// ---------- browser settings (极简浏览器) ----------
//
// allow_private_hosts + allow_fake_ip, editable on the settings
// page, persisted to dataDir/browser-settings.json and hot-applied
// to the running browser manager (next navigation uses them).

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
	return map[string]any{
		"available": true, "allow_private_hosts": hosts,
		"allow_private_hosts_text": strings.Join(hosts, ", "),
		"allow_fake_ip":            bs.AllowFakeIP,
		"profile_dir":              st.ProfileDir,
		"executable_path":          firstNonEmpty(bs.ExecutablePath, st.ExecutablePath),
	}
}

// UpdateSettingsRequest is the PUT browser-settings body; nil
// fields keep their current values.
type UpdateSettingsRequest struct {
	AllowPrivateHosts     *string  `json:"allow_private_hosts"`
	AllowPrivateHostsList []string `json:"allow_private_hosts_list"`
	AllowFakeIP           *bool    `json:"allow_fake_ip"`
	ExecutablePath        *string  `json:"executable_path"`
}

// UpdateSettings validates, persists, then hot-applies (same
// contract as model settings).
func (s *Service) UpdateSettings(req UpdateSettingsRequest) *Error {
	next := s.Manager.BrowserSettings()
	if req.AllowPrivateHosts != nil {
		hosts, err := browser.ParseAllowPrivateHosts(*req.AllowPrivateHosts)
		if err != nil {
			return &Error{400, errcode.BadBrowserSettings, err.Error()}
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
	if err := next.Validate(); err != nil {
		return &Error{400, errcode.BadBrowserSettings, err.Error()}
	}
	if err := browser.SaveSettings(s.DataDir, next); err != nil {
		return &Error{500, errcode.SaveFailed, "保存浏览器设置失败：" + err.Error()}
	}
	s.Manager.SetBrowserSettings(next)
	if s.Log != nil {
		s.Log.Info("browser_settings_updated",
			"allow_private_hosts", strings.Join(next.AllowPrivateHosts, ","),
			"allow_fake_ip", next.AllowFakeIP)
	}
	return nil
}
