package api

// Permission settings handlers: decoding + writing only; use
// cases live in internal/app/policy.

import (
	"net/http"

	apppolicy "lever/internal/app/policy"
)

func (s *Server) handleGetPermissions(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.policySvc().Get())
}

func (s *Server) handlePutPermissions(w http.ResponseWriter, r *http.Request) {
	var p apppolicy.Permissions
	if !decodeBody(w, r, &p) {
		return
	}
	out, perr := s.policySvc().Put(p)
	if perr != nil {
		writeErr(w, perr.Status, perr.Code, perr.Msg)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
