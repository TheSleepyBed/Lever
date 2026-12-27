package api

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
)

// Argon2id parameters per contract / v3 §16.2: m=16MiB, t=3, p=2.
// Verification is serialized through Server.authMu so concurrent login
// attempts cannot multiply the 16MiB working set.
const (
	argonMemoryKiB = 16 * 1024
	argonTime      = 3
	argonThreads   = 2
	argonKeyLen    = 32
	argonSaltLen   = 16

	authFileName  = "auth.json"
	setupCodeName = "setup-code.txt"

	minPasswordLen = 8
	maxPasswordLen = 256
)

type authFile struct {
	PasswordHash string    `json:"password_hash"`
	CreatedAt    time.Time `json:"created_at"`
}

// hashPassword returns a PHC-style encoded argon2id hash.
func hashPassword(password string) (string, error) {
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(password), salt, argonTime, argonMemoryKiB, argonThreads, argonKeyLen)
	enc := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s",
		argonMemoryKiB, argonTime, argonThreads, enc.EncodeToString(salt), enc.EncodeToString(key)), nil
}

// verifyPassword checks password against a PHC-style encoded hash.
// Parameters are read from the encoding so they can be raised later.
func verifyPassword(password, encoded string) bool {
	parts := strings.Split(encoded, "$")
	// ["", "argon2id", "v=19", "m=...,t=...,p=...", salt, hash]
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false
	}
	var mem uint32
	var tm uint32
	var par uint8
	for _, kv := range strings.Split(parts[3], ",") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return false
		}
		n, err := strconv.ParseUint(v, 10, 32)
		if err != nil {
			return false
		}
		switch k {
		case "m":
			mem = uint32(n)
		case "t":
			tm = uint32(n)
		case "p":
			par = uint8(n)
		default:
			return false
		}
	}
	// Refuse absurd parameters from a tampered file (memory DoS guard).
	if mem == 0 || mem > 256*1024 || tm == 0 || tm > 10 || par == 0 || par > 8 {
		return false
	}
	enc := base64.RawStdEncoding
	salt, err := enc.DecodeString(parts[4])
	if err != nil || len(salt) == 0 {
		return false
	}
	want, err := enc.DecodeString(parts[5])
	if err != nil || len(want) == 0 || len(want) > 64 {
		return false
	}
	got := argon2.IDKey([]byte(password), salt, tm, mem, par, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

func authPath(dataDir string) string { return filepath.Join(dataDir, authFileName) }
func setupCodePath(dataDir string) string {
	return filepath.Join(dataDir, setupCodeName)
}

// HasPassword reports whether a password has been set in dataDir.
func HasPassword(dataDir string) bool {
	_, err := readAuthFile(dataDir)
	return err == nil
}

func readAuthFile(dataDir string) (*authFile, error) {
	raw, err := os.ReadFile(authPath(dataDir))
	if err != nil {
		return nil, err
	}
	var af authFile
	if err := json.Unmarshal(raw, &af); err != nil {
		return nil, err
	}
	if af.PasswordHash == "" {
		return nil, errors.New("auth.json: empty password_hash")
	}
	return &af, nil
}

// SetPassword hashes and stores the password in dataDir/auth.json (0600),
// removing any pending setup code. Used by POST /api/setup and by
// `agent -set-password`. Callers must serialize concurrent calls.
func SetPassword(dataDir, password string) error {
	if len(password) < minPasswordLen {
		return fmt.Errorf("password too short: at least %d characters", minPasswordLen)
	}
	if len(password) > maxPasswordLen {
		return fmt.Errorf("password too long: at most %d characters", maxPasswordLen)
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(authFile{PasswordHash: hash, CreatedAt: time.Now().UTC()})
	if err != nil {
		return err
	}
	tmp := authPath(dataDir) + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, authPath(dataDir)); err != nil {
		// Windows rename-over-existing can fail; fall back to direct write.
		if werr := os.WriteFile(authPath(dataDir), raw, 0o600); werr != nil {
			return werr
		}
		_ = os.Remove(tmp)
	}
	_ = os.Chmod(authPath(dataDir), 0o600)
	_ = os.Remove(setupCodePath(dataDir))
	return nil
}

// ensureSetupCode creates dataDir/setup-code.txt (0600) if no password is
// set and no code exists yet. The code is the local proof-of-possession
// that prevents a same-machine process from claiming the account first
// (v3 §16.5). It is deleted once a password is set.
func ensureSetupCode(dataDir string) error {
	if HasPassword(dataDir) {
		_ = os.Remove(setupCodePath(dataDir))
		return nil
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	if _, err := os.Stat(setupCodePath(dataDir)); err == nil {
		return nil
	}
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return err
	}
	code := base64.RawURLEncoding.EncodeToString(buf) // 16 chars
	f, err := os.OpenFile(setupCodePath(dataDir), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()
	_, err = f.WriteString(code + "\n")
	return err
}

func readSetupCode(dataDir string) (string, error) {
	raw, err := os.ReadFile(setupCodePath(dataDir))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

// newSessionToken returns an opaque 256-bit session token.
func newSessionToken() (string, error) {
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
	return prefix + fmt.Sprintf("%x", buf)
}
