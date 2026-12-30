// Package registrystore is the Infrastructure persistence for the
// skill/mcp registries (moved out of the composition root
// unchanged): file-backed stores so hash locks survive restarts.
// Approval cards are NOT here anymore: approval_cards in
// state.db is the only fact source (M12 steps 5+7); the legacy
// approvals.json is imported once by infrastructure/database
// and can be re-exported read-only for downgrade
// (approvalstore.ExportLegacyJSON).
package registrystore

// File-backed registries for skill/mcp/cron so hash locks
// survive restarts. Files live in the data dir (0600) and
// never contain secrets: skill content is instructions, MCP config is
// command+args+env allowlist names only.

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"lever/internal/infrastructure/atomicfile"
	"lever/internal/infrastructure/jsonstore"
	"lever/internal/observability/obs"
	"lever/internal/tools/mcp"
	"lever/internal/tools/skill"
)

func WriteJSONFile(path string, v any) error {
	return jsonstore.Write(path, v, jsonstore.Indented)
}

// ReadJSONFile loads one registry file. A missing file is a fresh
// registry (callers treat any error as empty), but a corrupt file
// must never be silently treated as empty: the next save would
// overwrite the only copy. Preserve the damaged bytes as
// <path>.corrupt-<ts> and log loudly, then let the caller start
// empty (P2-5; same posture as knowledge/customnode). This is the
// single load path for skills/mcp/cron, so all of them get
// the backup.
func ReadJSONFile(path string, v any) error {
	return ReadJSONFileLog(path, v, nil)
}

// ReadJSONFileLog is ReadJSONFile reporting through the unified
// obs.Logger (ADR-0010) instead of the stdlib log package. A nil
// logger (tests, partial assemblies) falls back to a stderr JSONL
// writer so corruption is never silent.
func ReadJSONFileLog(path string, v any, log obs.Logger) error {
	if log == nil {
		log = obs.NewWriterLogger(os.Stderr)
	}
	err := jsonstore.Read(path, v)
	if err == nil {
		return nil
	}
	var de *jsonstore.DecodeError
	if errors.As(err, &de) {
		kept := preserveCorruptJSONLog(path, log)
		log.Error("registry_corrupt_preserved", "path", path, "err", de.Err.Error(),
			"preserved", kept, "detail", "starting empty")
		return err
	}
	if !os.IsNotExist(err) {
		log.Error("registry_read_failed", "path", path, "err", err.Error(),
			"detail", "starting empty; file left untouched")
	}
	return err
}

// preserveCorruptJSONLog renames a damaged registry file aside so
// its bytes survive for manual recovery (atomicfile.PreserveCorrupt);
// returns the kept path (the original path when the rename itself
// failed — file untouched, logged here).
func preserveCorruptJSONLog(path string, log obs.Logger) string {
	kept := atomicfile.PreserveCorrupt(path)
	if kept == path && log != nil {
		log.Error("registry_preserve_failed", "path", path)
	}
	return kept
}

// ---- skill store (registry + content + enabled toggles) ----

type skillFile struct {
	Skills  []*skill.Skill    `json:"skills"`
	Content map[string]string `json:"content"`
	Enabled map[string]bool   `json:"enabled"`
}

type SkillStore struct {
	mu   sync.Mutex
	path string
	data skillFile
}

func OpenSkillStore(dataDir string) *SkillStore { return OpenSkillStoreLog(dataDir, nil) }

func OpenSkillStoreLog(dataDir string, log obs.Logger) *SkillStore {
	s := &SkillStore{path: filepath.Join(dataDir, "skills.json")}
	s.data.Content = map[string]string{}
	s.data.Enabled = map[string]bool{}
	_ = ReadJSONFileLog(s.path, &s.data, log)
	if s.data.Content == nil {
		s.data.Content = map[string]string{}
	}
	if s.data.Enabled == nil {
		s.data.Enabled = map[string]bool{}
	}
	return s
}

func (s *SkillStore) saveLocked() error { return WriteJSONFile(s.path, s.data) }

func (s *SkillStore) Put(sk *skill.Skill) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, old := range s.data.Skills {
		if old.Manifest.ID == sk.Manifest.ID {
			cp := *sk
			s.data.Skills[i] = &cp
			return s.saveLocked()
		}
	}
	cp := *sk
	s.data.Skills = append(s.data.Skills, &cp)
	return s.saveLocked()
}

func (s *SkillStore) Get(id string) (*skill.Skill, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sk := range s.data.Skills {
		if sk.Manifest.ID == id {
			cp := *sk
			return &cp, true, nil
		}
	}
	return nil, false, nil
}

func (s *SkillStore) List() ([]*skill.Skill, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*skill.Skill, 0, len(s.data.Skills))
	for _, sk := range s.data.Skills {
		cp := *sk
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Manifest.ID < out[j].Manifest.ID })
	return out, nil
}

func (s *SkillStore) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.data.Skills[:0]
	for _, sk := range s.data.Skills {
		if sk.Manifest.ID != id {
			out = append(out, sk)
		}
	}
	s.data.Skills = out
	delete(s.data.Content, id)
	delete(s.data.Enabled, id)
	return s.saveLocked()
}

func (s *SkillStore) Content(id string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.data.Content[id]
	return c, ok
}

func (s *SkillStore) SetContent(id, content string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.Content[id] = content
	_ = s.saveLocked()
}

func (s *SkillStore) Enabled(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.data.Enabled[id]
	return ok && v // manual switch: default OFF until a human enables
}

func (s *SkillStore) SetEnabled(id string, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.Enabled[id] = on
	_ = s.saveLocked()
}

// ---- mcp store ----

type mcpFile struct {
	Servers []*mcp.Server   `json:"servers"`
	Enabled map[string]bool `json:"enabled"`
}

type MCPStore struct {
	mu   sync.Mutex
	path string
	data mcpFile
}

func OpenMCPStore(dataDir string) *MCPStore { return OpenMCPStoreLog(dataDir, nil) }

func OpenMCPStoreLog(dataDir string, log obs.Logger) *MCPStore {
	s := &MCPStore{path: filepath.Join(dataDir, "mcp.json")}
	s.data.Enabled = map[string]bool{}
	_ = ReadJSONFileLog(s.path, &s.data, log)
	if s.data.Enabled == nil {
		s.data.Enabled = map[string]bool{}
	}
	return s
}

func (s *MCPStore) saveLocked() error { return WriteJSONFile(s.path, s.data) }

func (s *MCPStore) Put(srv *mcp.Server) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, old := range s.data.Servers {
		if old.Config.Name == srv.Config.Name {
			cp := *srv
			s.data.Servers[i] = &cp
			return s.saveLocked()
		}
	}
	cp := *srv
	s.data.Servers = append(s.data.Servers, &cp)
	return s.saveLocked()
}

func (s *MCPStore) Get(name string) (*mcp.Server, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, srv := range s.data.Servers {
		if srv.Config.Name == name {
			cp := *srv
			return &cp, true, nil
		}
	}
	return nil, false, nil
}

func (s *MCPStore) List() ([]*mcp.Server, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*mcp.Server, 0, len(s.data.Servers))
	for _, srv := range s.data.Servers {
		cp := *srv
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Config.Name < out[j].Config.Name })
	return out, nil
}

func (s *MCPStore) Delete(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.data.Servers[:0]
	for _, srv := range s.data.Servers {
		if srv.Config.Name != name {
			out = append(out, srv)
		}
	}
	s.data.Servers = out
	delete(s.data.Enabled, name)
	return s.saveLocked()
}

func (s *MCPStore) Enabled(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.data.Enabled[name]
	return ok && v
}

func (s *MCPStore) SetEnabled(name string, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.Enabled[name] = on
	_ = s.saveLocked()
}

// Toggles adapts the stores to the API layer's capability-toggle
// interface (structural; the composition root's assignment checks it).
type Toggles struct {
	Skills *SkillStore
	MCPs   *MCPStore
}

func (t Toggles) SkillEnabled(id string) bool        { return t.Skills.Enabled(id) }
func (t Toggles) SetSkillEnabled(id string, on bool) { t.Skills.SetEnabled(id, on) }
func (t Toggles) SkillContent(id string) (string, bool) {
	return t.Skills.Content(id)
}
func (t Toggles) SetSkillContent(id, content string) { t.Skills.SetContent(id, content) }
func (t Toggles) MCPEnabled(name string) bool        { return t.MCPs.Enabled(name) }
func (t Toggles) SetMCPEnabled(name string, on bool) { t.MCPs.SetEnabled(name, on) }
