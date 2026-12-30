package auth

// Two-factor, persistent-session and secondary-confirm use
// cases. Any subsystem may be nil in partial assemblies; the
// Has* checks preserve the handlers' availability order, and
// the session helpers report "not wired" so the api layer falls
// back to its in-memory sessions exactly as before.

import (
	"lever/internal/infrastructure/errcode"
	"lever/internal/policy/auth"
)

// Service is the auth use-case set.
type Service struct {
	TwoFA     *auth.TwoFA
	Sessions  *auth.Sessions
	Confirmer *auth.Confirmer
}

// Error carries the exact HTTP status, error code and message
// the handlers always returned.
type Error struct {
	Status int
	Code   string
	Msg    string
}

func (e *Error) Error() string { return e.Msg }

func (s *Service) HasTwoFA() bool     { return s.TwoFA != nil }
func (s *Service) HasSessions() bool  { return s.Sessions != nil }
func (s *Service) HasConfirmer() bool { return s.Confirmer != nil }

// ValidatePersistentSession checks a persistent session token;
// ok=false means no persistent store or an invalid token (the
// caller then tries in-memory sessions). remote reports whether
// the session was created remotely.
func (s *Service) ValidatePersistentSession(token string) (remote, ok bool) {
	if s.Sessions == nil {
		return false, false
	}
	sess, err := s.Sessions.Validate(token)
	if err != nil {
		return false, false
	}
	return sess.Remote, true
}

// RevokeAllPersistentSessions invalidates every persistent
// session (no-op when not wired).
func (s *Service) RevokeAllPersistentSessions() {
	if s.Sessions != nil {
		_, _ = s.Sessions.RevokeAll()
	}
}

// CreatePersistentSession creates a persistent session token;
// wired=false means the caller should use an in-memory session.
func (s *Service) CreatePersistentSession(remote bool, ip, userAgent string) (token string, wired bool, err error) {
	if s.Sessions == nil {
		return "", false, nil
	}
	token, _, err = s.Sessions.Create(remote, ip, userAgent)
	return token, true, err
}

// RevokePersistentSessionByToken revokes the session a token
// belongs to (logout; no-op when not wired/invalid).
func (s *Service) RevokePersistentSessionByToken(token string) {
	if s.Sessions == nil {
		return
	}
	if sess, err := s.Sessions.Validate(token); err == nil {
		_ = s.Sessions.Revoke(sess.ID)
	}
}

// TwoFAEnrolled reports (enrolled, wired) for login/me.
func (s *Service) TwoFAEnrolled() (enrolled, wired bool) {
	if s.TwoFA == nil {
		return false, false
	}
	return s.TwoFA.Enrolled(), true
}

// VerifyTwoFA checks one TOTP code (remote login).
func (s *Service) VerifyTwoFA(code string) error {
	return s.TwoFA.Verify(code)
}

// UseRecoveryCode consumes a recovery code when 2FA is wired
// (local-only path; a no-op otherwise, as before).
func (s *Service) UseRecoveryCode(code string) error {
	if s.TwoFA == nil {
		return nil
	}
	return s.TwoFA.UseRecovery(code, true)
}

// VerifyConfirmToken checks a secondary-confirm token, or nil
// when no confirmer is wired (the original gate).
func (s *Service) VerifyConfirmToken(token, sessionID, action, resource string) error {
	if s.Confirmer == nil {
		return nil
	}
	return s.Confirmer.Verify(token, sessionID, action, resource)
}

// ---------- 2FA / sessions / confirm handlers' use cases ----------

// TwoFAStatus is the 2FA status payload.
func (s *Service) TwoFAStatus() map[string]any {
	return map[string]any{
		"enrolled": s.TwoFA.Enrolled(), "recovery_remaining": s.TwoFA.RecoveryRemaining(),
		"remote_requires_2fa": true,
	}
}

// BeginTwoFAEnroll starts enrollment; the secret is shown once,
// to the local authenticated user, for the authenticator app;
// never logged. Loopback-only is enforced by the caller.
func (s *Service) BeginTwoFAEnroll() (map[string]any, *Error) {
	secret, uri, err := s.TwoFA.BeginEnroll("Lever", "owner")
	if err != nil {
		return nil, &Error{400, errcode.EnrollFailed, err.Error()}
	}
	return map[string]any{"secret": secret, "otpauth_uri": uri}, nil
}

// ConfirmTwoFAEnroll confirms enrollment and returns the
// one-time recovery codes.
func (s *Service) ConfirmTwoFAEnroll(code string) (map[string]any, *Error) {
	recovery, err := s.TwoFA.ConfirmEnroll(code)
	if err != nil {
		return nil, &Error{400, errcode.ConfirmFailed, err.Error()}
	}
	return map[string]any{"ok": true, "recovery_codes": recovery,
		"note": "恢复码只显示这一次，请离线保存；恢复码只能在本机使用"}, nil
}

// DisableTwoFA disables the second factor.
func (s *Service) DisableTwoFA(code string, local bool) *Error {
	if err := s.TwoFA.Disable(code, local); err != nil {
		return &Error{400, errcode.DisableFailed, err.Error()}
	}
	return nil
}

// ListSessions is the sessions payload.
func (s *Service) ListSessions() (map[string]any, *Error) {
	list, err := s.Sessions.List()
	if err != nil {
		return nil, &Error{500, errcode.SessionsFailed, err.Error()}
	}
	return map[string]any{"sessions": list}, nil
}

// RevokeSession revokes one session by id.
func (s *Service) RevokeSession(id string) *Error {
	if err := s.Sessions.Revoke(id); err != nil {
		return &Error{400, errcode.RevokeFailed, err.Error()}
	}
	return nil
}

// RevokeRemoteSessions revokes every remote session.
func (s *Service) RevokeRemoteSessions() (map[string]any, *Error) {
	n, err := s.Sessions.RevokeAllRemote()
	if err != nil {
		return nil, &Error{500, errcode.RevokeFailed, err.Error()}
	}
	return map[string]any{"ok": true, "revoked": n}, nil
}

// IssueConfirmToken issues a secondary-confirm token.
func (s *Service) IssueConfirmToken(sessionID, action, resource string) (map[string]any, *Error) {
	token, err := s.Confirmer.Issue(sessionID, action, resource)
	if err != nil {
		return nil, &Error{400, errcode.ConfirmFailed, err.Error()}
	}
	return map[string]any{"confirm_token": token, "ttl_s": 300}, nil
}
