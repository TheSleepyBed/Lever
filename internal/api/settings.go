package api

import (
	"net/http"
	"os"
	"strings"

	"lever/internal/browser"
	"lever/internal/daemon"
	"lever/internal/provider"
)

// Model settings endpoints (Web UI 设置侧栏). All require auth via
// requireAuth; Host/Origin middleware applies as for every /api route.
// The API key is write-only over HTTP: GET returns api_key_set only,
// PUT with empty api_key keeps the existing key, clear_api_key=true
// removes it. Saving hot-swaps the provider client (atomic) and
// persists to dataDir/model-settings.json (0600) — effective
// immediately, no restart.

type modelSettingsRequest struct {
	BaseURL          *string  `json:"base_url"`
	ModelName        *string  `json:"model_name"`
	APIKey           *string  `json:"api_key"`
	ClearAPIKey      bool     `json:"clear_api_key"`
	Temperature      *float64 `json:"temperature"`
	MaxInputTokens   *int     `json:"max_input_tokens"`
	MaxOutputTokens  *int     `json:"max_output_tokens"`
	RequestTimeoutMs *int     `json:"request_timeout_ms"`
}

func (s *Server) modelSettingsDTO() map[string]any {
	if s.llm == nil {
		return map[string]any{"configured": false}
	}
	cur := s.llm.Settings()
	return map[string]any{
		"configured":         cur.BaseURL != "" && cur.Model != "",
		"base_url":           cur.BaseURL,
		"model_name":         cur.Model,
		"api_key_set":        cur.APIKey != "",
		"temperature":        cur.Temperature,
		"max_input_tokens":   cur.MaxInputTokens,
		"max_output_tokens":  cur.MaxOutputTokens,
		"request_timeout_ms": cur.RequestTimeoutMs,
	}
}

func (s *Server) handleGetModelSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"model": s.modelSettingsDTO()})
}

func (s *Server) handlePutModelSettings(w http.ResponseWriter, r *http.Request) {
	if s.llm == nil {
		writeErr(w, http.StatusServiceUnavailable, "provider_unavailable", "模型客户端未就绪")
		return
	}
	var req modelSettingsRequest
	if !decodeBody(w, r, &req) {
		return
	}
	next := s.llm.Settings()
	if req.BaseURL != nil {
		next.BaseURL = *req.BaseURL
	}
	if req.ModelName != nil {
		next.Model = *req.ModelName
	}
	if req.Temperature != nil {
		next.Temperature = *req.Temperature
	}
	if req.MaxInputTokens != nil {
		next.MaxInputTokens = *req.MaxInputTokens
	}
	if req.MaxOutputTokens != nil {
		next.MaxOutputTokens = *req.MaxOutputTokens
	}
	if req.RequestTimeoutMs != nil {
		next.RequestTimeoutMs = *req.RequestTimeoutMs
	}
	if req.ClearAPIKey {
		next.APIKey = ""
	} else if req.APIKey != nil && strings.TrimSpace(*req.APIKey) != "" {
		next.APIKey = *req.APIKey
	}
	next.Normalize()
	if err := next.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_model_settings", err.Error())
		return
	}
	// Persist first, then hot-swap: if the disk write fails the running
	// config stays consistent with what a restart would load.
	if err := provider.SaveSettings(s.dataDir, next); err != nil {
		s.logWarn("model_settings_save_failed", "err", err.Error())
		writeErr(w, http.StatusInternalServerError, "save_failed", "保存模型设置失败："+err.Error())
		return
	}
	s.llm.Update(next)
	if s.dep().OnModelSettingsChanged != nil {
		if err := s.dep().OnModelSettingsChanged(next.BaseURL, next.Model); err != nil {
			s.logWarn("dsh_model_sync_failed", "err", err.Error())
		}
	}
	// Log shape only — never the key, never the full URL credentials
	// (Validate already rejects embedded credentials).
	s.logInfo("model_settings_updated",
		"base_url", next.BaseURL, "model", next.Model,
		"api_key_set", next.APIKey != "")
	s.inc("model_settings_updates_total", nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "model": s.modelSettingsDTO()})
}

// handleTestModelSettings optionally applies the submitted settings
// (same semantics as PUT, without persisting unless apply=true is
// absent — the UI saves first, then tests) — simplest contract: test
// the currently saved settings. If the body carries overrides they
// are applied+persisted first so "填完直接点测试" also works.
func (s *Server) handleTestModelSettings(w http.ResponseWriter, r *http.Request) {
	if s.llm == nil {
		writeErr(w, http.StatusServiceUnavailable, "provider_unavailable", "模型客户端未就绪")
		return
	}
	// Empty body is fine (test saved settings).
	if r.ContentLength > 0 {
		var req modelSettingsRequest
		if decodeBody(w, r, &req) && (req.BaseURL != nil || req.ModelName != nil || req.APIKey != nil) {
			// Reuse PUT logic by re-dispatching through a recorder-free
			// path: apply directly here.
			next := s.llm.Settings()
			if req.BaseURL != nil {
				next.BaseURL = *req.BaseURL
			}
			if req.ModelName != nil {
				next.Model = *req.ModelName
			}
			if req.Temperature != nil {
				next.Temperature = *req.Temperature
			}
			if req.MaxInputTokens != nil {
				next.MaxInputTokens = *req.MaxInputTokens
			}
			if req.MaxOutputTokens != nil {
				next.MaxOutputTokens = *req.MaxOutputTokens
			}
			if req.RequestTimeoutMs != nil {
				next.RequestTimeoutMs = *req.RequestTimeoutMs
			}
			if req.ClearAPIKey {
				next.APIKey = ""
			} else if req.APIKey != nil && strings.TrimSpace(*req.APIKey) != "" {
				next.APIKey = *req.APIKey
			}
			next.Normalize()
			if err := next.Validate(); err != nil {
				writeErr(w, http.StatusBadRequest, "bad_model_settings", err.Error())
				return
			}
			if err := provider.SaveSettings(s.dataDir, next); err != nil {
				writeErr(w, http.StatusInternalServerError, "save_failed", "保存模型设置失败："+err.Error())
				return
			}
			s.llm.Update(next)
			if s.dep().OnModelSettingsChanged != nil {
				if err := s.dep().OnModelSettingsChanged(next.BaseURL, next.Model); err != nil {
					s.logWarn("dsh_model_sync_failed", "err", err.Error())
				}
			}
			s.logInfo("model_settings_updated", "base_url", next.BaseURL,
				"model", next.Model, "api_key_set", next.APIKey != "", "via", "test")
		}
	}
	res := s.llm.TestConnection(r.Context())
	s.inc("model_settings_tests_total", map[string]string{"ok": boolStr(res.OK)})
	writeJSON(w, http.StatusOK, map[string]any{"test": res, "model": s.modelSettingsDTO()})
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// ---------- browser settings (极简浏览器) ----------
//
// allow_private_hosts + allow_fake_ip, editable on the settings
// page, persisted to dataDir/browser-settings.json and hot-applied
// to the running browser manager (next navigation uses them).

func (s *Server) browserSettingsDTO() map[string]any {
	d := s.dep()
	if d.Browser == nil {
		return map[string]any{"available": false, "allow_private_hosts": []string{}, "allow_fake_ip": true}
	}
	bs := d.Browser.BrowserSettings()
	hosts := bs.AllowPrivateHosts
	if hosts == nil {
		hosts = []string{}
	}
	st := d.Browser.Status()
	return map[string]any{
		"available": true, "allow_private_hosts": hosts,
		"allow_private_hosts_text": strings.Join(hosts, ", "),
		"allow_fake_ip":            bs.AllowFakeIP,
		"profile_dir":              st.ProfileDir,
		"executable_path":          firstNonEmpty(bs.ExecutablePath, st.ExecutablePath),
	}
}

func (s *Server) handleGetBrowserSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"browser": s.browserSettingsDTO()})
}

func (s *Server) handlePutBrowserSettings(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.Browser == nil {
		unavailable(w, "浏览器")
		return
	}
	var req struct {
		AllowPrivateHosts     *string  `json:"allow_private_hosts"`
		AllowPrivateHostsList []string `json:"allow_private_hosts_list"`
		AllowFakeIP           *bool    `json:"allow_fake_ip"`
		ExecutablePath        *string  `json:"executable_path"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	next := d.Browser.BrowserSettings()
	if req.AllowPrivateHosts != nil {
		hosts, err := browser.ParseAllowPrivateHosts(*req.AllowPrivateHosts)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "bad_browser_settings", err.Error())
			return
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
		writeErr(w, http.StatusBadRequest, "bad_browser_settings", err.Error())
		return
	}
	// Persist first, then hot-apply (same contract as model settings).
	if err := browser.SaveSettings(s.dataDir, next); err != nil {
		writeErr(w, http.StatusInternalServerError, "save_failed", "保存浏览器设置失败："+err.Error())
		return
	}
	d.Browser.SetBrowserSettings(next)
	s.logInfo("browser_settings_updated",
		"allow_private_hosts", strings.Join(next.AllowPrivateHosts, ","),
		"allow_fake_ip", next.AllowFakeIP)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "browser": s.browserSettingsDTO()})
}

// ---------- dsh config import ----------
// Read existing dsh profile (base_url/model/apiKeyEnv) and import
// into Lever model settings. GET previews + conflicts; POST
// {source:"dsh"} applies dsh as source of truth, {source:"lever"}
// keeps Lever values. Key value only from named env var, never
// returned over HTTP.
func (s *Server) dshImportPreview() map[string]any {
	cfgHome := ""
	if s.cfg != nil {
		cfgHome = s.cfg.DSH.Home
	}
	imp := daemon.ReadDSHProfileConfig(cfgHome)
	cur := s.modelSettingsDTO()
	var conflicts []string
	if imp.Found {
		if imp.BaseURL != "" && imp.BaseURL != cur["base_url"] {
			conflicts = append(conflicts, "base_url")
		}
		if imp.Model != "" && imp.Model != cur["model_name"] {
			conflicts = append(conflicts, "model_name")
		}
	}
	if conflicts == nil {
		conflicts = []string{}
	}
	return map[string]any{"dsh": imp, "lever": cur, "conflicts": conflicts}
}
func (s *Server) handleDSHConfigImportPreview(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.dshImportPreview())
}
func (s *Server) handleDSHConfigImport(w http.ResponseWriter, r *http.Request) {
	if s.llm == nil {
		writeErr(w, http.StatusServiceUnavailable, "provider_unavailable", "模型客户端未就绪")
		return
	}
	var req struct {
		Source string `json:"source"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if req.Source == "lever" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "applied": "lever", "preview": s.dshImportPreview()})
		return
	}
	if req.Source != "dsh" {
		writeErr(w, http.StatusBadRequest, "bad_source", "source 需为 dsh 或 lever")
		return
	}
	cfgHome := ""
	if s.cfg != nil {
		cfgHome = s.cfg.DSH.Home
	}
	imp := daemon.ReadDSHProfileConfig(cfgHome)
	if !imp.Found {
		writeErr(w, http.StatusNotFound, "dsh_config_not_found", "未找到 dsh profile 配置（~/.dsh/profiles/*/cordis*.yml）")
		return
	}
	next := s.llm.Settings()
	if imp.BaseURL != "" {
		next.BaseURL = imp.BaseURL
	}
	if imp.Model != "" {
		next.Model = imp.Model
	}
	if imp.APIKeyEnv != "" {
		if v := os.Getenv(imp.APIKeyEnv); v != "" {
			next.APIKey = v
		}
	}
	next.Normalize()
	if err := next.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_dsh_config", err.Error())
		return
	}
	if err := provider.SaveSettings(s.dataDir, next); err != nil {
		writeErr(w, http.StatusInternalServerError, "save_failed", err.Error())
		return
	}
	s.llm.Update(next)
	if s.dep().OnModelSettingsChanged != nil {
		if err := s.dep().OnModelSettingsChanged(next.BaseURL, next.Model); err != nil {
			s.logWarn("dsh_model_sync_failed", "err", err.Error())
		}
	}
	s.logInfo("dsh_config_imported", "source_path", imp.SourcePath, "base_url", next.BaseURL, "model", next.Model, "api_key_set", next.APIKey != "")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "applied": "dsh", "preview": s.dshImportPreview()})
}
