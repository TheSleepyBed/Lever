package api

// Environment detection / first-run wizard + dsh supervision API.
// dsh download requires explicit confirm=true in the request
// body — the frontend shows a prompt first; declining records
// direct mode. Nothing downloads silently.

import (
	"encoding/json"
	"net/http"
)

func (s *Server) handleEnv(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.EnvReport == nil {
		unavailable(w, "环境检测")
		return
	}
	writeJSON(w, http.StatusOK, d.EnvReport(r.Context()))
}

func (s *Server) handleEnvFix(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.EnvFix == nil {
		unavailable(w, "环境补全")
		return
	}
	var body struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ID == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "需要 {id}")
		return
	}
	msg, err := d.EnvFix(r.Context(), body.ID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "env_fix_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg})
}

func (s *Server) handleDSHStatus(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.DSHStatus == nil {
		unavailable(w, "dsh 状态")
		return
	}
	out := d.DSHStatus()
	if d.DSHInstallStatus != nil {
		out["install"] = d.DSHInstallStatus()
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleDSHAutoStart(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.DSHSetAutoStart == nil {
		unavailable(w, "dsh 自动拉起设置")
		return
	}
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Enabled == nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "需要 {enabled: bool}")
		return
	}
	if err := d.DSHSetAutoStart(r.Context(), *body.Enabled); err != nil {
		writeErr(w, http.StatusInternalServerError, "dsh_autostart_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "auto_start": *body.Enabled})
}

// handleDSHInstall starts the confirmed download. Without
// confirm=true it returns the prompt payload and downloads
// nothing.
func (s *Server) handleDSHInstall(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.DSHInstall == nil {
		unavailable(w, "dsh 下载")
		return
	}
	var body struct {
		Confirm bool `json:"confirm"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if !body.Confirm {
		writeJSON(w, http.StatusOK, map[string]any{
			"needs_confirm": true,
			"prompt":        "未找到 DeepSeek Harness。是否下载固定版并安装到 data/tools/dsh？（校验 sha512 哈希；拒绝则进入降级直连模式）",
		})
		return
	}
	d.DSHInstall()
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "started": true})
}

func (s *Server) handleDSHDecline(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.DSHDecline == nil {
		unavailable(w, "dsh 拒绝下载")
		return
	}
	if err := d.DSHDecline(); err != nil {
		writeErr(w, http.StatusInternalServerError, "dsh_decline_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "direct",
		"mode_label": "降级直连模式：llm 节点直连模型，子 agent / dispatch 不可用"})
}

// handleDSHPath saves a manually entered dsh path (empty
// clears). The backend validates existence + --version before
// persisting; manual path wins over auto-detection.
func (s *Server) handleDSHPath(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	if d.DSHSetPath == nil {
		unavailable(w, "dsh 路径设置")
		return
	}
	var body struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "需要 {path}")
		return
	}
	resolved, ver, err := d.DSHSetPath(r.Context(), body.Path)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "dsh_path_invalid", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "path": resolved, "version": ver,
		"manual_path": body.Path,
	})
}
