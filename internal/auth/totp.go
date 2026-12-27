// Package auth implements P4 authentication hardening on top of the
// existing password login (internal/api): TOTP second factor with
// recovery codes, revocable remote sessions, and single-use
// dangerous-action confirmation tokens.
//
// Fail-closed rules:
//   - Remote access requires an enrolled second factor.
//   - Recovery codes are usable only from a local session.
//   - TOTP codes are single-use (replay of the same counter rejected).
//   - Session/confirmation tokens are stored only as SHA-256 hashes.
//   - Secrets live in 0600 files and are never logged or returned
//     after enrollment.
package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var (
	ErrNotEnrolled    = errors.New("auth: second factor not enrolled")
	ErrBadCode        = errors.New("auth: bad code")
	ErrReplay         = errors.New("auth: code already used")
	ErrRemoteRecovery = errors.New("auth: recovery codes are local-only")
	ErrRemoteNeeds2FA = errors.New("auth: remote access requires second factor")
	ErrSessionInvalid = errors.New("auth: session invalid or revoked")
	ErrConfirmInvalid = errors.New("auth: confirmation token invalid, expired or used")
)

const (
	totpPeriod    = 30
	totpDigits    = 6
	totpWindow    = 1 // +/- one step for clock skew
	recoveryCount = 8
	twoFAFile     = "auth-2fa.json"
)

// GenerateSecret returns a new base32 TOTP secret (160-bit).
func GenerateSecret() (string, error) {
	buf := make([]byte, 20)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).
		EncodeToString(buf), nil
}

func decodeSecret(secret string) ([]byte, error) {
	s := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(secret), " ", ""))
	if pad := len(s) % 8; pad != 0 {
		s += strings.Repeat("=", 8-pad)
	}
	return base32.StdEncoding.DecodeString(s)
}

// CodeAt computes the TOTP code for a time (RFC 6238, SHA-1, 6 digits).
func CodeAt(secret string, at time.Time) (string, error) {
	key, err := decodeSecret(secret)
	if err != nil {
		return "", err
	}
	return hotp(key, uint64(at.Unix()/totpPeriod)), nil
}

func hotp(key []byte, counter uint64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	mac := hmac.New(sha1.New, key)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	code := (uint32(sum[offset])&0x7f)<<24 |
		uint32(sum[offset+1])<<16 | uint32(sum[offset+2])<<8 |
		uint32(sum[offset+3])
	return fmt.Sprintf("%0*d", totpDigits, code%1_000_000)
}

// ProvisioningURI builds the otpauth:// URI for authenticator apps.
// It contains the secret: show it once at enrollment, never log it.
func ProvisioningURI(secret, issuer, account string) string {
	label := url.PathEscape(issuer + ":" + account)
	q := url.Values{}
	q.Set("secret", secret)
	q.Set("issuer", issuer)
	q.Set("algorithm", "SHA1")
	q.Set("digits", fmt.Sprint(totpDigits))
	q.Set("period", fmt.Sprint(totpPeriod))
	return "otpauth://totp/" + label + "?" + q.Encode()
}

type twoFAState struct {
	Secret         string    `json:"secret"`
	Enrolled       bool      `json:"enrolled"`
	LastCounter    int64     `json:"last_counter"`
	RecoveryHashes []string  `json:"recovery_hashes"` // sha256 hex, codes shown once
	CreatedAt      time.Time `json:"created_at"`
}

// TwoFA manages TOTP enrollment/verification persisted in dataDir.
type TwoFA struct {
	dir string
	mu  sync.Mutex
	now func() time.Time
}

func NewTwoFA(dataDir string) *TwoFA {
	return &TwoFA{dir: dataDir, now: time.Now}
}

func (t *TwoFA) path() string { return filepath.Join(t.dir, twoFAFile) }

func (t *TwoFA) load() (*twoFAState, error) {
	raw, err := os.ReadFile(t.path())
	if os.IsNotExist(err) {
		return nil, ErrNotEnrolled
	}
	if err != nil {
		return nil, err
	}
	var st twoFAState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("auth: corrupt %s: %w", twoFAFile, err)
	}
	return &st, nil
}

func (t *TwoFA) save(st *twoFAState) error {
	if err := os.MkdirAll(t.dir, 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp := t.path() + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, t.path()); err != nil {
		if werr := os.WriteFile(t.path(), raw, 0o600); werr != nil {
			return werr
		}
		_ = os.Remove(tmp)
	}
	_ = os.Chmod(t.path(), 0o600)
	return nil
}

// Enrolled reports whether a confirmed second factor exists.
func (t *TwoFA) Enrolled() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	st, err := t.load()
	return err == nil && st.Enrolled
}

// BeginEnroll creates a pending secret and returns it with its
// provisioning URI. It does not enable 2FA until ConfirmEnroll proves
// possession. Re-enrolling replaces any pending (not confirmed) secret;
// replacing a confirmed factor requires Disable first.
func (t *TwoFA) BeginEnroll(issuer, account string) (secret, uri string, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if st, err := t.load(); err == nil && st.Enrolled {
		return "", "", errors.New("auth: already enrolled; disable first")
	}
	secret, err = GenerateSecret()
	if err != nil {
		return "", "", err
	}
	st := &twoFAState{Secret: secret, LastCounter: -1, CreatedAt: t.now().UTC()}
	if err := t.save(st); err != nil {
		return "", "", err
	}
	return secret, ProvisioningURI(secret, issuer, account), nil
}

// ConfirmEnroll verifies a code against the pending secret, enables
// 2FA, and returns one-time recovery codes (shown once; only hashes
// are stored).
func (t *TwoFA) ConfirmEnroll(code string) ([]string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	st, err := t.load()
	if err != nil {
		return nil, err
	}
	if st.Enrolled {
		return nil, errors.New("auth: already enrolled")
	}
	counter, ok := matchCode(st.Secret, code, t.now())
	if !ok {
		return nil, ErrBadCode
	}
	codes, hashes, err := newRecoveryCodes()
	if err != nil {
		return nil, err
	}
	st.Enrolled = true
	st.LastCounter = counter
	st.RecoveryHashes = hashes
	if err := t.save(st); err != nil {
		return nil, err
	}
	return codes, nil
}

func matchCode(secret, code string, at time.Time) (int64, bool) {
	key, err := decodeSecret(secret)
	if err != nil {
		return 0, false
	}
	code = strings.TrimSpace(code)
	if len(code) != totpDigits {
		return 0, false
	}
	center := at.Unix() / totpPeriod
	for d := int64(-totpWindow); d <= totpWindow; d++ {
		counter := center + d
		if counter < 0 {
			continue
		}
		want := hotp(key, uint64(counter))
		if subtle.ConstantTimeCompare([]byte(want), []byte(code)) == 1 {
			return counter, true
		}
	}
	return 0, false
}

// Verify checks a TOTP code and burns its counter against replay.
func (t *TwoFA) Verify(code string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	st, err := t.load()
	if err != nil {
		return err
	}
	if !st.Enrolled {
		return ErrNotEnrolled
	}
	counter, ok := matchCode(st.Secret, code, t.now())
	if !ok {
		return ErrBadCode
	}
	if counter <= st.LastCounter {
		return ErrReplay
	}
	st.LastCounter = counter
	return t.save(st)
}

// UseRecovery consumes a recovery code. Local sessions only: a remote
// caller is rejected even with a valid code (P4-03).
func (t *TwoFA) UseRecovery(code string, isLocal bool) error {
	if !isLocal {
		return ErrRemoteRecovery
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st, err := t.load()
	if err != nil {
		return err
	}
	if !st.Enrolled {
		return ErrNotEnrolled
	}
	want := recoveryHash(code)
	for i, h := range st.RecoveryHashes {
		if subtle.ConstantTimeCompare([]byte(h), []byte(want)) == 1 {
			st.RecoveryHashes = append(st.RecoveryHashes[:i],
				st.RecoveryHashes[i+1:]...)
			return t.save(st)
		}
	}
	return ErrBadCode
}

// RecoveryRemaining reports unused recovery codes (never the codes).
func (t *TwoFA) RecoveryRemaining() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	st, err := t.load()
	if err != nil {
		return 0
	}
	return len(st.RecoveryHashes)
}

// RegenerateRecovery replaces all recovery codes after a valid TOTP.
func (t *TwoFA) RegenerateRecovery(totpCode string) ([]string, error) {
	if err := t.Verify(totpCode); err != nil {
		return nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st, err := t.load()
	if err != nil {
		return nil, err
	}
	codes, hashes, err := newRecoveryCodes()
	if err != nil {
		return nil, err
	}
	st.RecoveryHashes = hashes
	if err := t.save(st); err != nil {
		return nil, err
	}
	return codes, nil
}

// Disable removes the second factor after a valid TOTP or (local)
// recovery code. Callers must also revoke remote sessions.
func (t *TwoFA) Disable(code string, isLocal bool) error {
	if err := t.Verify(code); err != nil {
		if rerr := t.UseRecovery(code, isLocal); rerr != nil {
			return err
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return os.Remove(t.path())
}

// RequireForRemote is the fail-closed gate for remote login.
func (t *TwoFA) RequireForRemote(remote bool) error {
	if remote && !t.Enrolled() {
		return ErrRemoteNeeds2FA
	}
	return nil
}

func recoveryHash(code string) string {
	normalized := strings.ToUpper(strings.ReplaceAll(
		strings.TrimSpace(code), "-", ""))
	sum := sha256.Sum256([]byte("recovery:" + normalized))
	return hex.EncodeToString(sum[:])
}

func newRecoveryCodes() ([]string, []string, error) {
	codes := make([]string, 0, recoveryCount)
	hashes := make([]string, 0, recoveryCount)
	for i := 0; i < recoveryCount; i++ {
		buf := make([]byte, 5) // 40-bit, shown as XXXXX-XXXXX base32-ish hex
		if _, err := rand.Read(buf); err != nil {
			return nil, nil, err
		}
		raw := strings.ToUpper(hex.EncodeToString(buf))
		code := raw[:5] + "-" + raw[5:]
		codes = append(codes, code)
		hashes = append(hashes, recoveryHash(code))
	}
	return codes, hashes, nil
}
