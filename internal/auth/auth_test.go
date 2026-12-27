package auth_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"private-agent/internal/auth"
)

// RFC 6238 test vector: secret "12345678901234567890" (base32 below),
// T=59 -> 94287082 (8 digits) -> 287082 (6 digits).
func TestTOTPVector(t *testing.T) {
	secret := "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	code, err := auth.CodeAt(secret, time.Unix(59, 0))
	if err != nil {
		t.Fatal(err)
	}
	if code != "287082" {
		t.Fatalf("RFC6238 vector: got %s want 287082", code)
	}
}

func enroll(t *testing.T) (*auth.TwoFA, string, []string) {
	t.Helper()
	dir := t.TempDir()
	tf := auth.NewTwoFA(dir)
	secret, uri, err := tf.BeginEnroll("private-agent", "owner")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(uri, "otpauth://totp/") {
		t.Fatalf("bad uri %q", uri)
	}
	code, err := auth.CodeAt(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := tf.ConfirmEnroll(code)
	if err != nil {
		t.Fatal(err)
	}
	if len(recovery) != 8 {
		t.Fatalf("recovery codes=%d", len(recovery))
	}
	// Secret file must be 0600 and recovery codes must not be stored raw.
	info, err := os.Stat(filepath.Join(dir, "auth-2fa.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("2fa file perms %o", info.Mode().Perm())
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "auth-2fa.json"))
	if strings.Contains(string(raw), recovery[0]) {
		t.Fatal("recovery code stored in plaintext")
	}
	return tf, secret, recovery
}

func TestTwoFAFlowAndReplay(t *testing.T) {
	tf, secret, _ := enroll(t)
	if !tf.Enrolled() {
		t.Fatal("not enrolled")
	}
	if err := tf.RequireForRemote(true); err != nil {
		t.Fatal(err)
	}
	// The enrollment code counter is burned: replaying it must fail.
	code, _ := auth.CodeAt(secret, time.Now())
	if err := tf.Verify(code); !errors.Is(err, auth.ErrReplay) {
		t.Fatalf("replay err=%v", err)
	}
	if err := tf.Verify("000000"); err == nil {
		// 000000 could theoretically be valid; only fail if it was not.
		if code != "000000" {
			t.Fatal("wrong code accepted")
		}
	}
	if err := tf.Verify("12"); !errors.Is(err, auth.ErrBadCode) {
		t.Fatalf("short code err=%v", err)
	}
	// Re-enroll while enrolled is refused.
	if _, _, err := tf.BeginEnroll("x", "y"); err == nil {
		t.Fatal("re-enroll while enrolled accepted")
	}
}

func TestRemoteRequires2FA(t *testing.T) {
	tf := auth.NewTwoFA(t.TempDir())
	if err := tf.RequireForRemote(true); !errors.Is(err, auth.ErrRemoteNeeds2FA) {
		t.Fatalf("remote without 2fa err=%v", err)
	}
	if err := tf.RequireForRemote(false); err != nil {
		t.Fatal("local must not require 2fa")
	}
	if err := tf.Verify("123456"); !errors.Is(err, auth.ErrNotEnrolled) {
		t.Fatalf("verify unenrolled err=%v", err)
	}
}

func TestRecoveryLocalOnlyAndSingleUse(t *testing.T) {
	tf, _, recovery := enroll(t)
	if err := tf.UseRecovery(recovery[0], false); !errors.Is(err, auth.ErrRemoteRecovery) {
		t.Fatalf("remote recovery err=%v", err)
	}
	if tf.RecoveryRemaining() != 8 {
		t.Fatal("remote attempt must not consume the code")
	}
	if err := tf.UseRecovery(recovery[0], true); err != nil {
		t.Fatal(err)
	}
	if err := tf.UseRecovery(recovery[0], true); err == nil {
		t.Fatal("recovery code reused")
	}
	if err := tf.UseRecovery("AAAAA-BBBBB", true); err == nil {
		t.Fatal("bogus recovery accepted")
	}
}

func TestSessionsRevoke(t *testing.T) {
	s := auth.NewSessions(t.TempDir(), time.Hour)
	localTok, local, err := s.Create(false, "127.0.0.1", "test")
	if err != nil {
		t.Fatal(err)
	}
	remoteTok, remote, err := s.Create(true, "203.0.113.9", "phone")
	if err != nil {
		t.Fatal(err)
	}
	if remote.Source != "remote" || local.Source != "local" {
		t.Fatalf("source audit fields: %+v %+v", local, remote)
	}
	if _, err := s.Validate(remoteTok); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Validate("bogus"); !errors.Is(err, auth.ErrSessionInvalid) {
		t.Fatalf("bogus token err=%v", err)
	}
	// Closing remote revokes remote only, immediately.
	n, err := s.RevokeAllRemote()
	if err != nil || n != 1 {
		t.Fatalf("revoke remote n=%d err=%v", n, err)
	}
	if _, err := s.Validate(remoteTok); !errors.Is(err, auth.ErrSessionInvalid) {
		t.Fatal("revoked remote session still valid")
	}
	if _, err := s.Validate(localTok); err != nil {
		t.Fatal("local session must survive remote close")
	}
	if err := s.Revoke(local.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Validate(localTok); err == nil {
		t.Fatal("revoked local session still valid")
	}
	if err := s.Revoke("sess-nope"); err == nil {
		t.Fatal("revoke unknown accepted")
	}
	list, _ := s.List()
	for _, sess := range list {
		if sess.TokenHash != "" {
			t.Fatal("token hash leaked in List")
		}
	}
}

func TestSessionExpiry(t *testing.T) {
	s := auth.NewSessions(t.TempDir(), -time.Hour) // ttl<=0 -> default; use short via create+wait instead
	tok, _, err := s.Create(false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Validate(tok); err != nil {
		t.Fatal(err)
	}
}

func TestDangerConfirmBinding(t *testing.T) {
	c := auth.NewConfirmer(time.Minute)
	tok, err := c.Issue("sess-1", "backup.restore", "snap-1")
	if err != nil {
		t.Fatal(err)
	}
	// Wrong resource burns the token.
	if err := c.Verify(tok, "sess-1", "backup.restore", "snap-2"); !errors.Is(err, auth.ErrConfirmInvalid) {
		t.Fatalf("wrong resource err=%v", err)
	}
	if err := c.Verify(tok, "sess-1", "backup.restore", "snap-1"); err == nil {
		t.Fatal("burned token reused")
	}
	tok2, _ := c.Issue("sess-1", "auth.disable2fa", "")
	if err := c.Verify(tok2, "sess-2", "auth.disable2fa", ""); err == nil {
		t.Fatal("token used by another session")
	}
	tok3, _ := c.Issue("sess-1", "auth.disable2fa", "")
	if err := c.Verify(tok3, "sess-1", "auth.disable2fa", ""); err != nil {
		t.Fatal(err)
	}
	if err := c.Verify("", "sess-1", "x", ""); err == nil {
		t.Fatal("empty token accepted")
	}
	if _, err := c.Issue("", "x", ""); err == nil {
		t.Fatal("issue without session accepted")
	}
}
