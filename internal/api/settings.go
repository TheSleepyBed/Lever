package api

// Model settings + dsh config import handlers: decode/write
// only; use cases live in internal/app/settings. Browser
// settings use cases live in internal/app/browser.

import (
	"net/http"

	appbrowser "lever/internal/app/browser"
	appsettings "lever/internal/app/settings"
	"lever/internal/infrastructure/errcode"
)

func (s *Server) handleGetModelSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"model": s.settingsSvc().DTO()})
}

func (s *Server) handlePutModelSettings(w http.ResponseWriter, r *http.Request) {
	svc := s.settingsSvc()
	if !svc.HasLLM() {
		writeErr(w, http.StatusServiceUnavailable, errcode.ProviderUnavailable, "模型客户端未就绪")
		return
	}
	var req appsettings.Request
	if !decodeBody(w, r, &req) {
		return
	}
	out, aerr := svc.Put(req)
	if aerr != nil {
		writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// handleTestModelSettings tests the currently saved settings; if
// the body carries overrides they are applied+persisted first so
// "填完直接点测试" also works.
func (s *Server) handleTestModelSettings(w http.ResponseWriter, r *http.Request) {
	svc := s.settingsSvc()
	if !svc.HasLLM() {
		writeErr(w, http.StatusServiceUnavailable, errcode.ProviderUnavailable, "模型客户端未就绪")
		return
	}
	// Empty body is fine (test saved settings). A malformed body
	// is ignored exactly as before (decode error already written
	// by decodeBody, then the test still runs on saved settings).
	var req *appsettings.Request
	if r.ContentLength > 0 {
		var body appsettings.Request
		if decodeBody(w, r, &body) {
			req = &body
		}
	}
	out, aerr := svc.Test(r.Context(), req)
	if aerr != nil {
		writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------- browser settings (极简浏览器) ----------

func (s *Server) handleGetBrowserSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"browser": s.browserSvc().SettingsDTO()})
}

func (s *Server) handlePutBrowserSettings(w http.ResponseWriter, r *http.Request) {
	svc := s.browserSvc()
	if !svc.HasManager() {
		unavailable(w, "浏览器")
		return
	}
	var req appbrowser.UpdateSettingsRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if berr := svc.UpdateSettings(req); berr != nil {
		writeBrowserErr(w, berr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "browser": svc.SettingsDTO()})
}

// ---------- dsh config import ----------

func (s *Server) handleDSHConfigImportPreview(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.settingsSvc().ImportPreview())
}

func (s *Server) handleDSHConfigImport(w http.ResponseWriter, r *http.Request) {
	svc := s.settingsSvc()
	if !svc.HasLLM() {
		writeErr(w, http.StatusServiceUnavailable, errcode.ProviderUnavailable, "模型客户端未就绪")
		return
	}
	var req struct {
		Source string `json:"source"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	out, aerr := svc.Import(req.Source)
	if aerr != nil {
		writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------- unified config settings (A1) ----------

func (s *Server) handleGetConfigSettings(w http.ResponseWriter, r *http.Request) {
	out, aerr := s.settingsSvc().ConfigDTO()
	if aerr != nil {
		writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handlePutConfigSettings(w http.ResponseWriter, r *http.Request) {
	var req appsettings.ConfigRequest
	if !decodeBody(w, r, &req) {
		return
	}
	out, aerr := s.settingsSvc().PutConfig(req)
	if aerr != nil {
		writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
