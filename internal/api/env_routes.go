package api

// Environment detection / first-run wizard + dsh supervision
// routes: decoding + writing only. Use cases (including the
// dsh-download confirm gate) live in internal/app/env.

import (
	"encoding/json"
	"net/http"

	"lever/internal/infrastructure/errcode"
)

func (s *Server) handleEnv(w http.ResponseWriter, r *http.Request) {
	svc := s.envSvc()
	if svc.Report == nil {
		unavailable(w, "环境检测")
		return
	}
	writeJSON(w, http.StatusOK, svc.Report(r.Context()))
}

func (s *Server) handleEnvFix(w http.ResponseWriter, r *http.Request) {
	svc := s.envSvc()
	if svc.Fix == nil {
		unavailable(w, "环境补全")
		return
	}
	var body struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ID == "" {
		writeErr(w, http.StatusBadRequest, errcode.BadRequest, "需要 {id}")
		return
	}
	out, eerr := svc.FixEnv(r.Context(), body.ID)
	if eerr != nil {
		writeErr(w, eerr.Status, eerr.Code, eerr.Msg)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleDSHStatus(w http.ResponseWriter, r *http.Request) {
	svc := s.envSvc()
	if svc.DSHStatus == nil {
		unavailable(w, "dsh 状态")
		return
	}
	writeJSON(w, http.StatusOK, svc.Status())
}

func (s *Server) handleDSHAutoStart(w http.ResponseWriter, r *http.Request) {
	svc := s.envSvc()
	if svc.SetAutoStart == nil {
		unavailable(w, "dsh 自动拉起设置")
		return
	}
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Enabled == nil {
		writeErr(w, http.StatusBadRequest, errcode.BadRequest, "需要 {enabled: bool}")
		return
	}
	out, eerr := svc.SetAutoStartEnabled(r.Context(), *body.Enabled)
	if eerr != nil {
		writeErr(w, eerr.Status, eerr.Code, eerr.Msg)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// handleDSHInstall starts the confirmed download. Without
// confirm=true it returns the prompt payload and downloads
// nothing.
func (s *Server) handleDSHInstall(w http.ResponseWriter, r *http.Request) {
	svc := s.envSvc()
	if svc.Install == nil {
		unavailable(w, "dsh 下载")
		return
	}
	var body struct {
		Confirm bool `json:"confirm"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	out, started := svc.InstallDSH(body.Confirm)
	if !started {
		writeJSON(w, http.StatusOK, out)
		return
	}
	writeJSON(w, http.StatusAccepted, out)
}

func (s *Server) handleDSHDecline(w http.ResponseWriter, r *http.Request) {
	svc := s.envSvc()
	if svc.Decline == nil {
		unavailable(w, "dsh 拒绝下载")
		return
	}
	out, eerr := svc.DeclineDSH()
	if eerr != nil {
		writeErr(w, eerr.Status, eerr.Code, eerr.Msg)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// handleDSHPath saves a manually entered dsh path (empty
// clears). The backend validates existence + --version before
// persisting; manual path wins over auto-detection.
func (s *Server) handleDSHPath(w http.ResponseWriter, r *http.Request) {
	svc := s.envSvc()
	if svc.SetPath == nil {
		unavailable(w, "dsh 路径设置")
		return
	}
	var body struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, errcode.BadRequest, "需要 {path}")
		return
	}
	out, eerr := svc.SetDSHPath(r.Context(), body.Path)
	if eerr != nil {
		writeErr(w, eerr.Status, eerr.Code, eerr.Msg)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
