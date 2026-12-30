// Package policy is the application layer for permission
// settings: the permissions file read/write and the
// always-allow whitelist remembering after an approval
// (migration M7/M8). The api handlers decode and write only.
package policy

import (
	"path/filepath"
	"strings"

	"lever/internal/infrastructure/errcode"
	"lever/internal/policy/policy"
)

// Permissions is the permission-settings document (alias so the
// api layer decodes through the application layer only).
type Permissions = policy.Permissions

// Service is the permission-settings use-case set over one
// dataDir.
type Service struct {
	DataDir string
}

// Error carries the exact HTTP status, error code and message
// the handlers always returned.
type Error struct {
	Status int
	Code   string
	Msg    string
}

func (e *Error) Error() string { return e.Msg }

// Get is the permissions payload.
func (s *Service) Get() map[string]any {
	return map[string]any{"ok": true,
		"permissions": policy.LoadPermissions(s.DataDir)}
}

// Put saves new permission settings and returns the stored
// document.
func (s *Service) Put(p Permissions) (map[string]any, *Error) {
	if err := policy.SavePermissions(s.DataDir, p); err != nil {
		return nil, &Error{400, errcode.InvalidPermissions, err.Error()}
	}
	return map[string]any{"ok": true,
		"permissions": policy.LoadPermissions(s.DataDir)}, nil
}

// RememberWhitelist applies the approve-once rule after an
// approval: approving a card for an outside-workspace absolute
// path (or an explicit always_allow) remembers action+path, so
// the same absolute path never cards again. Workspace-internal
// paths never needed the card in the first place. The rule binds
// to the card's recorded action/path — never request-body values
// — so a caller cannot widen a narrow card into a broad
// permanent rule (P1-7). Returns the response fields to merge
// (whitelist_rule / whitelist_error), empty when nothing was
// remembered.
func (s *Service) RememberWhitelist(approved, alwaysAllow bool,
	cardAction, cardPath, workspaceDir string, hasWorkspace bool) map[string]any {
	rememberPath := alwaysAllow
	if approved && !rememberPath && cardPath != "" &&
		filepath.IsAbs(cardPath) && hasWorkspace {
		ws, _ := filepath.Abs(workspaceDir)
		if rel, err := filepath.Rel(ws, filepath.Clean(cardPath)); err == nil &&
			(rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
			rememberPath = true
		}
	}
	if !approved || !rememberPath || (cardAction == "" && cardPath == "") {
		return nil
	}
	rule := policy.WhitelistRule{Action: cardAction, Path: cardPath}
	if err := policy.ValidateWhitelistRule(rule); err != nil {
		return nil
	}
	perms := policy.LoadPermissions(s.DataDir)
	for _, existing := range perms.Whitelist {
		if existing == rule {
			return map[string]any{"whitelist_rule": rule}
		}
	}
	perms.Whitelist = append(perms.Whitelist, rule)
	if err := policy.SavePermissions(s.DataDir, perms); err != nil {
		return map[string]any{"whitelist_error": err.Error()}
	}
	return map[string]any{"whitelist_rule": rule}
}
