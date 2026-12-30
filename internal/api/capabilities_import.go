package api

// Capability import HTTP handlers: request decoding + response
// writing only. Parsing, zip validation, registration and dsh sync
// live in internal/app/capabilities (application layer).

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"lever/internal/app/capabilities"
	"lever/internal/infrastructure/errcode"
)

// capability import bodies carry base64 zip payloads.
const maxCapabilityBodyBytes = 32 << 20

// capabilitiesSvc returns the compose-assembled service, or a
// manager-less fallback for partial assemblies/tests (import and
// register then report the managers unavailable, as before).
func (s *Server) capabilitiesSvc() *capabilities.Service {
	if s.services != nil && s.services.Capabilities != nil {
		return s.services.Capabilities
	}
	return &capabilities.Service{
		DataDir:  s.dataDir,
		Snapshot: s.snapshotBeforeChange,
	}
}

// syncCapabilities reconciles approved+enabled capabilities into
// dsh via the compose hook; nil hook (partial assembly) reports
// not-synced honestly instead of pretending.
func (s *Server) syncCapabilities() map[string]any {
	return s.capabilitiesSvc().SyncCapabilities()
}

func decodeCapabilityBody(w http.ResponseWriter, r *http.Request, v any) bool {
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(2 * time.Minute))
	r.Body = http.MaxBytesReader(w, r.Body, maxCapabilityBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, errcode.BadJSON, "请求体不是合法 JSON 或超过大小上限")
		return false
	}
	return true
}

func (s *Server) handlePreviewCapability(w http.ResponseWriter, r *http.Request) {
	var req capabilities.ImportRequest
	if !decodeCapabilityBody(w, r, &req) {
		return
	}
	preview, err := s.capabilitiesSvc().Preview(req)
	if err != nil {
		writeErr(w, http.StatusBadRequest, errcode.PreviewFailed, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"preview": preview})
}

// handleImportCapability registers the previewed capability as
// pending approval. It never executes/downloads anything; the
// manual enable switch stays off until a human approves the hash.
func (s *Server) handleImportCapability(w http.ResponseWriter, r *http.Request) {
	var req capabilities.ImportRequest
	if !decodeCapabilityBody(w, r, &req) {
		return
	}
	res, err := s.capabilitiesSvc().Import(req)
	if err != nil {
		var ce *capabilities.Error
		switch {
		case errors.Is(err, capabilities.ErrMCPUnavailable):
			unavailable(w, "MCP 管理器")
		case errors.Is(err, capabilities.ErrSkillUnavailable):
			unavailable(w, "Skill 管理器")
		case errors.As(err, &ce) && ce.Kind == "extract":
			writeErr(w, http.StatusInternalServerError, errcode.ImportFailed, err.Error())
		default:
			writeErr(w, http.StatusBadRequest, errcode.ImportFailed, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"ok": true, "preview": res.Preview, "status": res.Status,
		"dsh_sync": res.Sync,
		"note":     "已导入为待审批；批准锁定哈希后，手动打开开关才会同步到 dsh",
	})
}
