package api

// Scoped agent token (v0.27, P0-1): the model/agent that operates
// the canvas must not hold the owner's login session, or it could
// approve its own approval cards, flip permissions to full, or
// approve/enable capabilities. The agent token is a separate,
// auto-generated credential (data/agent-token, 0600) that only
// reaches an explicit allowlist of operation endpoints; everything
// else is denied by default (fail-closed). The owner reads/rotates
// it from the settings page via owner-session-only endpoints.

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"lever/internal/infrastructure/atomicfile"
	"lever/internal/infrastructure/errcode"
)

const agentTokenFileName = "agent-token"
const agentTokenHeader = "X-Lever-Agent-Token"

func newAgentToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "lever_agent_" + base64.RawURLEncoding.EncodeToString(buf), nil
}

// ensureAgentToken loads the token from dataDir, generating and
// persisting one (0600) on first use.
func (s *Server) ensureAgentToken() (string, error) {
	s.agentTokenMu.Lock()
	defer s.agentTokenMu.Unlock()
	if s.agentToken != "" {
		return s.agentToken, nil
	}
	path := filepath.Join(s.dataDir, agentTokenFileName)
	if raw, err := os.ReadFile(path); err == nil {
		if tok := strings.TrimSpace(string(raw)); tok != "" {
			_ = os.Chmod(path, 0o600)
			s.agentToken = tok
			return tok, nil
		}
	}
	tok, err := newAgentToken()
	if err != nil {
		return "", err
	}
	if err := s.writeAgentTokenLocked(tok); err != nil {
		return "", err
	}
	s.agentToken = tok
	return tok, nil
}

func (s *Server) writeAgentTokenLocked(tok string) error {
	if err := os.MkdirAll(s.dataDir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(s.dataDir, agentTokenFileName)
	return atomicfile.WriteFile(path, []byte(tok+"\n"), 0o600)
}

func (s *Server) rotateAgentToken() (string, error) {
	tok, err := newAgentToken()
	if err != nil {
		return "", err
	}
	s.agentTokenMu.Lock()
	defer s.agentTokenMu.Unlock()
	if err := s.writeAgentTokenLocked(tok); err != nil {
		return "", err
	}
	s.agentToken = tok
	return tok, nil
}

// presentedAgentToken extracts the token from X-Lever-Agent-Token
// or Authorization: Bearer.
func presentedAgentToken(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get(agentTokenHeader)); v != "" {
		return v
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	return ""
}

// isAgentRequest reports whether the request carries the valid
// agent token (constant-time compare). Such requests are scoped
// even if they also carry an owner session cookie.
func (s *Server) isAgentRequest(r *http.Request) bool {
	presented := presentedAgentToken(r)
	if presented == "" {
		return false
	}
	want, err := s.ensureAgentToken()
	if err != nil || want == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(presented), []byte(want)) == 1
}

func (s *Server) handleGetAgentToken(w http.ResponseWriter, r *http.Request) {
	tok, err := s.ensureAgentToken()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errcode.AgentTokenFailed, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": tok})
}

func (s *Server) handleRotateAgentToken(w http.ResponseWriter, r *http.Request) {
	tok, err := s.rotateAgentToken()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errcode.AgentTokenFailed, err.Error())
		return
	}
	s.logInfo("agent_token_rotated")
	writeJSON(w, http.StatusOK, map[string]any{"token": tok})
}

// agentAllowed is the fail-closed allowlist for agent-token
// requests: canvas read/write/run, workflow/task status, agent-ui
// commands, templates/recipes/custom-node operation, read-only
// approvals/knowledge search, and unapproved browser use.
// Explicitly NOT allowed: approval decisions, permission/whitelist
// settings, capability approve/enable/import, any settings,
// backup/restore, model endpoint or dsh path changes, auth/2FA,
// cron, memory/wiki writes, chat, and the agent-token endpoints
// themselves.
func agentAllowed(method, path string) bool {
	seg := strings.Split(strings.Trim(path, "/"), "/")
	// seg[0] == "api"
	if len(seg) < 2 || seg[0] != "api" {
		return false
	}
	switch seg[1] {
	case "me":
		return method == http.MethodGet
	case "canvas":
		if len(seg) == 2 {
			return method == http.MethodGet || method == http.MethodPut
		}
		switch seg[2] {
		case "problems":
			return method == http.MethodGet
		case "nodes":
			if len(seg) == 3 {
				return method == http.MethodPost
			}
			return method == http.MethodPatch || method == http.MethodDelete
		case "edges":
			return method == http.MethodPost || method == http.MethodDelete
		case "params", "run":
			return method == http.MethodPost
		}
		return false
	case "node-types":
		return method == http.MethodGet
	case "workflows":
		if len(seg) == 2 {
			return method == http.MethodGet || method == http.MethodPost
		}
		if len(seg) == 3 {
			// {id} status, or text2workflow / import-recipe(-zip)
			if seg[2] == "text2workflow" || seg[2] == "import-recipe" || seg[2] == "import-recipe-zip" {
				return method == http.MethodPost
			}
			return method == http.MethodGet || method == http.MethodDelete
		}
		if len(seg) == 4 {
			if seg[3] == "nodes" {
				return method == http.MethodGet
			}
			if seg[3] == "cancel" {
				return method == http.MethodPost
			}
		}
		return false
	case "tasks":
		// Status only: creating/patching/retrying tasks directly
		// bypasses the workflow approval surface.
		return method == http.MethodGet
	case "approvals":
		// Read pending cards; deciding is owner-only.
		return method == http.MethodGet && len(seg) == 2
	case "templates":
		if len(seg) <= 3 {
			return method == http.MethodGet
		}
		return len(seg) == 4 && seg[3] == "run" && method == http.MethodPost
	case "recipes":
		if len(seg) == 2 {
			return method == http.MethodGet || method == http.MethodPost
		}
		if len(seg) == 3 && seg[2] == "import-zip" {
			return method == http.MethodPost
		}
		if len(seg) == 3 {
			return method == http.MethodGet
		}
		return false
	case "custom-nodes":
		if len(seg) == 2 {
			return method == http.MethodGet || method == http.MethodPost
		}
		if len(seg) == 3 {
			// export (read) and import (register, still pending
			// owner approval) are agent-usable; approve is not.
			if seg[2] == "export" {
				return method == http.MethodGet
			}
			if seg[2] == "import" {
				return method == http.MethodPost
			}
			return method == http.MethodGet || method == http.MethodPut
		}
		return len(seg) == 4 && seg[3] == "instantiate" && method == http.MethodPost
	case "agent-ui":
		if len(seg) == 2 {
			return method == http.MethodGet
		}
		if len(seg) == 3 && seg[2] == "state" {
			return method == http.MethodGet
		}
		if len(seg) == 3 && seg[2] == "commands" {
			return method == http.MethodPost
		}
		return false // report is the browser bridge, owner session only
	case "knowledge":
		return len(seg) == 3 && seg[2] == "search" && method == http.MethodGet
	case "browser":
		if len(seg) != 3 {
			return false
		}
		switch seg[2] {
		case "status", "log":
			return method == http.MethodGet
		case "snapshot", "screenshot":
			return method == http.MethodGet || method == http.MethodPost
		case "navigate", "action":
			// action with approved=true is rejected in the handler
			// for agent requests.
			return method == http.MethodPost
		}
		return false
	}
	return false
}
