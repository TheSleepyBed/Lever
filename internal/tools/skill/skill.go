// Package skill is the Skill manager (P1-07): metadata, permissions,
// content hash, approval locking and update re-review.
//
// A skill is loadable only when a human approved its exact content
// hash. Any content change after approval flips it to needs_review
// and it stops being loadable until re-approved — an update can never
// silently inherit the old approval.
package skill

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Status is the approval lifecycle of a skill.
type Status string

const (
	StatusPending     Status = "pending"      // registered, awaiting approval
	StatusApproved    Status = "approved"     // approved at ApprovedHash
	StatusRejected    Status = "rejected"     // human said no
	StatusNeedsReview Status = "needs_review" // content changed after approval
)

// Manifest is the skill's declared metadata.
type Manifest struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Version      string   `json:"version"`
	Description  string   `json:"description"`
	Capabilities []string `json:"capabilities"`
	Permissions  []string `json:"permissions"`
	Dependencies []string `json:"dependencies,omitempty"`
	Source       string   `json:"source,omitempty"` // where it came from (path/URL), for review UI
}

// Skill is a registered skill with its approval state.
type Skill struct {
	Manifest     Manifest `json:"manifest"`
	Hash         string   `json:"hash"`                    // sha256 of current content
	ApprovedHash string   `json:"approved_hash,omitempty"` // hash a human approved
	// ApprovedPackageHash is the canonical managed-package
	// content hash captured at approval (zip-imported skills);
	// sync re-computes and compares (R04-03).
	ApprovedPackageHash string    `json:"approved_package_hash,omitempty"`
	Status              Status    `json:"status"`
	RegisteredAt        time.Time `json:"registered_at"`
	UpdatedAt           time.Time `json:"updated_at"`
}

// Loadable reports whether the skill may run right now.
func (s *Skill) Loadable() bool {
	return s.Status == StatusApproved && s.Hash != "" && s.Hash == s.ApprovedHash
}

// RiskLevel summarizes declared permissions for the approval UI:
// destructive/external permissions raise the level; unknown
// permissions are refused at registration.
func (s *Skill) RiskLevel() string {
	level := "L0"
	for _, p := range s.Manifest.Permissions {
		switch p {
		case "destructive":
			return "L4"
		case "external", "browser", "mcp", "run_command", "shell":
			level = "L3"
		case "write", "file_write", "memory_write":
			if level == "L0" || level == "L1" {
				level = "L2"
			}
		case "search", "fetch":
			if level == "L0" {
				level = "L1"
			}
		}
	}
	return level
}

var (
	idPattern         = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)
	capabilityPattern = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)
)

// knownPermissions is the closed permission vocabulary.
var knownPermissions = map[string]bool{
	"read_only": true, "file_list": true, "file_read": true,
	"file_write": true, "write": true, "search": true, "fetch": true,
	"browser": true, "mcp": true, "run_command": true, "shell": true,
	"external": true, "memory_read": true, "memory_write": true,
	"destructive": true,
}

// ValidateManifest checks metadata shape and the closed vocabularies.
func ValidateManifest(m Manifest) error {
	if !idPattern.MatchString(m.ID) {
		return fmt.Errorf("skill: id %q is malformed", m.ID)
	}
	if strings.TrimSpace(m.Name) == "" {
		return fmt.Errorf("skill: %s: name is required", m.ID)
	}
	if strings.TrimSpace(m.Version) == "" {
		return fmt.Errorf("skill: %s: version is required", m.ID)
	}
	if len(m.Capabilities) == 0 {
		return fmt.Errorf("skill: %s: at least one capability is required", m.ID)
	}
	for _, c := range m.Capabilities {
		if !capabilityPattern.MatchString(c) {
			return fmt.Errorf("skill: %s: capability %q is malformed", m.ID, c)
		}
	}
	for _, p := range m.Permissions {
		if !knownPermissions[p] {
			return fmt.Errorf("skill: %s: unknown permission %q", m.ID, p)
		}
	}
	for _, d := range m.Dependencies {
		if !idPattern.MatchString(d) {
			return fmt.Errorf("skill: %s: dependency %q is malformed", m.ID, d)
		}
		if d == m.ID {
			return fmt.Errorf("skill: %s depends on itself", m.ID)
		}
	}
	return nil
}

// HashContent is the content hash approval locks onto. Manifest fields
// that affect behavior (capabilities/permissions/version) are hashed
// together with the content so a manifest-only change also re-reviews.
func HashContent(m Manifest, content []byte) string {
	h := sha256.New()
	h.Write(content)
	h.Write([]byte{0})
	h.Write([]byte(m.Version))
	h.Write([]byte{0})
	h.Write([]byte(strings.Join(m.Capabilities, ",")))
	h.Write([]byte{0})
	h.Write([]byte(strings.Join(m.Permissions, ",")))
	return hex.EncodeToString(h.Sum(nil))
}

// Store is the persistence interface (skill_registry table later).
type Store interface {
	Put(s *Skill) error
	Get(id string) (*Skill, bool, error)
	List() ([]*Skill, error)
	Delete(id string) error
}

// MemoryStore is the in-memory default.
type MemoryStore struct {
	mu    sync.Mutex
	items map[string]*Skill
}

func NewMemoryStore() *MemoryStore { return &MemoryStore{items: map[string]*Skill{}} }

func (s *MemoryStore) Put(sk *Skill) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *sk
	s.items[sk.Manifest.ID] = &cp
	return nil
}

func (s *MemoryStore) Get(id string) (*Skill, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sk, ok := s.items[id]
	if !ok {
		return nil, false, nil
	}
	cp := *sk
	return &cp, true, nil
}

func (s *MemoryStore) List() ([]*Skill, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Skill, 0, len(s.items))
	for _, sk := range s.items {
		cp := *sk
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Manifest.ID < out[j].Manifest.ID })
	return out, nil
}

func (s *MemoryStore) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.items, id)
	return nil
}

// Manager owns registration, approval and load checks.
type Manager struct {
	store Store
	// packageBaseDir is dataDir/capabilities; zip skill packages
	// live at packageBaseDir/skill-<id>. Set by the sync layer
	// (which knows dataDir) so Approve can capture the package
	// content baseline. Empty = unknown; sync then fails closed
	// for packaged skills until a re-approval captures it.
	packageBaseDir string
}

// SetPackageBaseDir records where managed zip packages live.
func (m *Manager) SetPackageBaseDir(dir string) { m.packageBaseDir = dir }

func NewManager(store Store) *Manager {
	if store == nil {
		store = NewMemoryStore()
	}
	return &Manager{store: store}
}

// Register adds a new skill in pending state. Re-registering an
// existing id is an update (see Update).
func (m *Manager) Register(manifest Manifest, content []byte) (*Skill, error) {
	if err := ValidateManifest(manifest); err != nil {
		return nil, err
	}
	if _, exists, err := m.store.Get(manifest.ID); err != nil {
		return nil, err
	} else if exists {
		return nil, fmt.Errorf("skill: %s already registered; use Update", manifest.ID)
	}
	now := time.Now()
	sk := &Skill{
		Manifest: manifest, Hash: HashContent(manifest, content),
		Status: StatusPending, RegisteredAt: now, UpdatedAt: now,
	}
	if err := m.store.Put(sk); err != nil {
		return nil, err
	}
	return sk, nil
}

// Update replaces content/manifest. If the hash differs from the
// approved hash, the skill drops to needs_review and is not loadable
// until a human re-approves (更新重审). Identical content keeps state.
func (m *Manager) Update(manifest Manifest, content []byte) (*Skill, error) {
	if err := ValidateManifest(manifest); err != nil {
		return nil, err
	}
	sk, exists, err := m.store.Get(manifest.ID)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("skill: %s is not registered", manifest.ID)
	}
	newHash := HashContent(manifest, content)
	sk.Manifest = manifest
	sk.Hash = newHash
	sk.UpdatedAt = time.Now()
	switch {
	case sk.Status == StatusApproved && newHash != sk.ApprovedHash:
		sk.Status = StatusNeedsReview
	case sk.Status == StatusRejected && newHash != sk.ApprovedHash:
		sk.Status = StatusPending // changed after rejection: may be reviewed again
	}
	if err := m.store.Put(sk); err != nil {
		return nil, err
	}
	return sk, nil
}

// Approve locks approval onto the current hash. For a zip skill
// with a managed package dir it also captures the package content
// hash, so tampering with bundled scripts after approval is
// detected at sync (R04-03); an unhashable package cannot be
// approved.
func (m *Manager) Approve(id string) (*Skill, error) {
	sk, exists, err := m.store.Get(id)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("skill: %s is not registered", id)
	}
	if m.packageBaseDir != "" {
		pkgDir := filepath.Join(m.packageBaseDir, "skill-"+id)
		if _, err := os.Stat(filepath.Join(pkgDir, ".lever-package.json")); err == nil {
			sum, _, err := hashManagedPackage(pkgDir)
			if err != nil {
				return nil, fmt.Errorf("skill: %s package cannot be verified, refusing to approve: %w", id, err)
			}
			sk.ApprovedPackageHash = sum
		} else {
			sk.ApprovedPackageHash = ""
		}
	}
	sk.Status = StatusApproved
	sk.ApprovedHash = sk.Hash
	sk.UpdatedAt = time.Now()
	if err := m.store.Put(sk); err != nil {
		return nil, err
	}
	return sk, nil
}

// VerifyPackageDir re-computes the managed package content hash
// and compares it with the baseline captured at approval. Any
// mismatch — including a missing baseline from before this check
// existed — marks the skill needs_review and returns an error;
// the caller must not materialize/sync the package.
func (m *Manager) VerifyPackageDir(id, pkgDir string) error {
	sk, exists, err := m.store.Get(id)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("skill: %s is not registered", id)
	}
	fail := func(format string, args ...any) error {
		sk.Status = StatusNeedsReview
		sk.UpdatedAt = time.Now()
		_ = m.store.Put(sk)
		return fmt.Errorf("skill: %s %s; marked needs_review, re-approve to sync",
			id, fmt.Sprintf(format, args...))
	}
	if sk.ApprovedPackageHash == "" {
		return fail("was approved before package-content verification existed; package contents cannot be confirmed")
	}
	sum, _, err := hashManagedPackage(pkgDir)
	if err != nil {
		return fail("package verification failed: %v", err)
	}
	if sum != sk.ApprovedPackageHash {
		return fail("package contents changed since approval (hash mismatch)")
	}
	return nil
}

// MarkNeedsReview forces re-review (e.g. sync detected drift the
// load check does not cover).
func (m *Manager) MarkNeedsReview(id string) {
	if sk, exists, err := m.store.Get(id); err == nil && exists {
		sk.Status = StatusNeedsReview
		sk.UpdatedAt = time.Now()
		_ = m.store.Put(sk)
	}
}

// Reject marks the skill rejected (not loadable).
func (m *Manager) Reject(id string) (*Skill, error) {
	sk, exists, err := m.store.Get(id)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("skill: %s is not registered", id)
	}
	sk.Status = StatusRejected
	sk.UpdatedAt = time.Now()
	if err := m.store.Put(sk); err != nil {
		return nil, err
	}
	return sk, nil
}

// Uninstall removes the skill entirely (rollback path).
func (m *Manager) Uninstall(id string) error { return m.store.Delete(id) }

// CheckLoadable verifies, at load time, that the skill is approved
// AND the content about to run hashes to the approved hash. This is
// the check that catches on-disk tampering between approval and use.
func (m *Manager) CheckLoadable(id string, content []byte) (*Skill, error) {
	sk, exists, err := m.store.Get(id)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("skill: %s is not registered", id)
	}
	if sk.Status != StatusApproved {
		return nil, fmt.Errorf("skill: %s is %s, not approved; refusing to load", id, sk.Status)
	}
	if got := HashContent(sk.Manifest, content); got != sk.ApprovedHash {
		// Content drifted from what was approved: force re-review.
		sk.Status = StatusNeedsReview
		sk.Hash = got
		sk.UpdatedAt = time.Now()
		_ = m.store.Put(sk)
		return nil, fmt.Errorf("skill: %s content hash changed since approval; re-review required", id)
	}
	return sk, nil
}

// Capabilities returns the capability list of loadable skills only —
// what may be shown to the model.
func (m *Manager) Capabilities() ([]map[string]any, error) {
	skills, err := m.store.List()
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for _, sk := range skills {
		if !sk.Loadable() {
			continue
		}
		out = append(out, map[string]any{
			"id": sk.Manifest.ID, "name": sk.Manifest.Name,
			"version": sk.Manifest.Version, "capabilities": sk.Manifest.Capabilities,
			"permissions": sk.Manifest.Permissions, "risk": sk.RiskLevel(),
		})
	}
	return out, nil
}

// List returns all skills (for the management UI).
func (m *Manager) List() ([]*Skill, error) { return m.store.List() }
