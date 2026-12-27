package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Session is a login session record. Token itself is never stored;
// only its SHA-256. Remote marks sessions that arrived via the
// tunnel/CF path so audit can distinguish them and closing remote
// access can revoke exactly those.
type Session struct {
	ID        string    `json:"id"`
	TokenHash string    `json:"-"`
	Remote    bool      `json:"remote"`
	Source    string    `json:"source"` // "local" | "remote" (audit field)
	IP        string    `json:"ip,omitempty"`
	UserAgent string    `json:"user_agent,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
	Revoked   bool      `json:"revoked"`
}

type sessionFile struct {
	Sessions []storedSession `json:"sessions"`
}

type storedSession struct {
	Session
	TokenHash string `json:"token_hash"`
}

// Sessions is a persistent, revocable session registry. Revocation
// takes effect on the next Validate call (no cache to expire).
type Sessions struct {
	dir string
	ttl time.Duration
	mu  sync.Mutex
	now func() time.Time
}

func NewSessions(dataDir string, ttl time.Duration) *Sessions {
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	return &Sessions{dir: dataDir, ttl: ttl, now: time.Now}
}

func (s *Sessions) path() string { return filepath.Join(s.dir, "sessions.json") }

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func newToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func newID(prefix string) string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%s%d", prefix, time.Now().UnixNano())
	}
	return prefix + hex.EncodeToString(buf)
}

func (s *Sessions) loadLocked() ([]storedSession, error) {
	raw, err := os.ReadFile(s.path())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f sessionFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("auth: corrupt sessions file: %w", err)
	}
	return f.Sessions, nil
}

func (s *Sessions) saveLocked(list []storedSession) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(sessionFile{Sessions: list})
	if err != nil {
		return err
	}
	tmp := s.path() + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path()); err != nil {
		if werr := os.WriteFile(s.path(), raw, 0o600); werr != nil {
			return werr
		}
		_ = os.Remove(tmp)
	}
	return nil
}

// Create issues a session token. The raw token is returned once.
func (s *Sessions) Create(remote bool, ip, userAgent string) (string, Session, error) {
	token, err := newToken()
	if err != nil {
		return "", Session{}, err
	}
	now := s.now().UTC()
	source := "local"
	if remote {
		source = "remote"
	}
	sess := Session{
		ID: newID("sess-"), Remote: remote, Source: source, IP: ip,
		UserAgent: userAgent, CreatedAt: now, ExpiresAt: now.Add(s.ttl),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	list, err := s.loadLocked()
	if err != nil {
		return "", Session{}, err
	}
	// Prune expired/revoked on write to bound file growth.
	kept := list[:0]
	for _, e := range list {
		if !e.Revoked && now.Before(e.ExpiresAt) {
			kept = append(kept, e)
		}
	}
	kept = append(kept, storedSession{Session: sess, TokenHash: tokenHash(token)})
	if err := s.saveLocked(kept); err != nil {
		return "", Session{}, err
	}
	return token, sess, nil
}

// Validate resolves a token to its session or ErrSessionInvalid.
func (s *Sessions) Validate(token string) (Session, error) {
	if token == "" {
		return Session{}, ErrSessionInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	list, err := s.loadLocked()
	if err != nil {
		return Session{}, err
	}
	want := tokenHash(token)
	now := s.now().UTC()
	for _, e := range list {
		if subtle.ConstantTimeCompare([]byte(e.TokenHash), []byte(want)) == 1 {
			if e.Revoked || !now.Before(e.ExpiresAt) {
				return Session{}, ErrSessionInvalid
			}
			out := e.Session
			out.TokenHash = ""
			return out, nil
		}
	}
	return Session{}, ErrSessionInvalid
}

// List returns session metadata (no token material).
func (s *Sessions) List() ([]Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list, err := s.loadLocked()
	if err != nil {
		return nil, err
	}
	out := make([]Session, 0, len(list))
	for _, e := range list {
		sess := e.Session
		sess.TokenHash = ""
		out = append(out, sess)
	}
	return out, nil
}

// Revoke invalidates one session by ID, effective immediately.
func (s *Sessions) Revoke(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	list, err := s.loadLocked()
	if err != nil {
		return err
	}
	for i := range list {
		if list[i].ID == id {
			list[i].Revoked = true
			return s.saveLocked(list)
		}
	}
	return errors.New("auth: session not found")
}

// RevokeAllRemote invalidates every remote session (closing remote
// access) and returns how many were revoked. Local sessions survive.
func (s *Sessions) RevokeAllRemote() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list, err := s.loadLocked()
	if err != nil {
		return 0, err
	}
	n := 0
	for i := range list {
		if list[i].Remote && !list[i].Revoked {
			list[i].Revoked = true
			n++
		}
	}
	if n > 0 {
		if err := s.saveLocked(list); err != nil {
			return 0, err
		}
	}
	return n, nil
}

// RevokeAll invalidates everything (password change / 2FA disable).
func (s *Sessions) RevokeAll() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list, err := s.loadLocked()
	if err != nil {
		return 0, err
	}
	n := 0
	for i := range list {
		if !list[i].Revoked {
			list[i].Revoked = true
			n++
		}
	}
	if n > 0 {
		if err := s.saveLocked(list); err != nil {
			return 0, err
		}
	}
	return n, nil
}

// --- dangerous-action confirmation tokens ---

type confirmEntry struct {
	hash      string
	sessionID string
	action    string
	resource  string
	expiresAt time.Time
	used      bool
}

// Confirmer issues single-use tokens bound to (session, action,
// resource) for dangerous operations (delete, restore, disable 2FA,
// close remote...). A token for one action/resource/session cannot
// confirm another, expires quickly, and burns on first use — success
// or mismatch alike, so it cannot be probed.
type Confirmer struct {
	mu      sync.Mutex
	ttl     time.Duration
	entries map[string]*confirmEntry // by token hash
	now     func() time.Time
}

func NewConfirmer(ttl time.Duration) *Confirmer {
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	return &Confirmer{ttl: ttl, entries: map[string]*confirmEntry{},
		now: time.Now}
}

// Issue creates a confirmation token; raw token returned once.
func (c *Confirmer) Issue(sessionID, action, resource string) (string, error) {
	if sessionID == "" || action == "" {
		return "", errors.New("auth: confirm needs session and action")
	}
	token, err := newToken()
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneLocked()
	c.entries[tokenHash(token)] = &confirmEntry{
		hash: tokenHash(token), sessionID: sessionID, action: action,
		resource: resource, expiresAt: c.now().UTC().Add(c.ttl),
	}
	return token, nil
}

// Verify consumes the token and checks its binding.
func (c *Confirmer) Verify(token, sessionID, action, resource string) error {
	if token == "" {
		return ErrConfirmInvalid
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[tokenHash(token)]
	if !ok || e.used {
		return ErrConfirmInvalid
	}
	e.used = true // burn on any attempt
	delete(c.entries, e.hash)
	if !c.now().UTC().Before(e.expiresAt) {
		return ErrConfirmInvalid
	}
	if e.sessionID != sessionID || e.action != action || e.resource != resource {
		return ErrConfirmInvalid
	}
	return nil
}

func (c *Confirmer) pruneLocked() {
	now := c.now().UTC()
	for k, e := range c.entries {
		if e.used || !now.Before(e.expiresAt) {
			delete(c.entries, k)
		}
	}
}
