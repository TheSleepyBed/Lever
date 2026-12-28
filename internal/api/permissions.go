package api

import (
	"net/http"

	"lever/internal/policy"
)

func (s *Server) handleGetPermissions(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true,
		"permissions": policy.LoadPermissions(s.dataDir)})
}

func (s *Server) handlePutPermissions(w http.ResponseWriter, r *http.Request) {
	var p policy.Permissions
	if !decodeBody(w, r, &p) {
		return
	}
	if err := policy.SavePermissions(s.dataDir, p); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_permissions", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true,
		"permissions": policy.LoadPermissions(s.dataDir)})
}
