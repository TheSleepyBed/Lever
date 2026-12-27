package compose

// File-backed registries for skill/mcp/approval/cron so approvals and
// hash locks survive restarts. Files live in the data dir (0600) and
// never contain secrets: skill content is instructions, MCP config is
// command+args+env allowlist names only.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"private-agent/internal/api"
	"private-agent/internal/approval"
	"private-agent/internal/mcp"
	"private-agent/internal/skill"
)

func writeJSONFile(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		// Windows rename-over-existing can fail; fall back.
		if werr := os.WriteFile(path, raw, 0o600); werr != nil {
			return werr
		}
		_ = os.Remove(tmp)
	}
	return nil
}

func readJSONFile(path string, v any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

// ---- skill store (registry + content + enabled toggles) ----

type skillFile struct {
	Skills  []*skill.Skill    `json:"skills"`
	Content map[string]string `json:"content"`
	Enabled map[string]bool   `json:"enabled"`
}

type skillStore struct {
	mu   sync.Mutex
	path string
	data skillFile
}

func openSkillStore(dataDir string) *skillStore {
	s := &skillStore{path: filepath.Join(dataDir, "skills.json")}
	s.data.Content = map[string]string{}
	s.data.Enabled = map[string]bool{}
	_ = readJSONFile(s.path, &s.data)
	if s.data.Content == nil {
		s.data.Content = map[string]string{}
	}
	if s.data.Enabled == nil {
		s.data.Enabled = map[string]bool{}
	}
	return s
}

func (s *skillStore) saveLocked() error { return writeJSONFile(s.path, s.data) }

func (s *skillStore) Put(sk *skill.Skill) error {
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

func (s *skillStore) Get(id string) (*skill.Skill, bool, error) {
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

func (s *skillStore) List() ([]*skill.Skill, error) {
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

func (s *skillStore) Delete(id string) error {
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

func (s *skillStore) content(id string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.data.Content[id]
	return c, ok
}

func (s *skillStore) setContent(id, content string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.Content[id] = content
	_ = s.saveLocked()
}

func (s *skillStore) enabled(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.data.Enabled[id]
	return !ok || v // default enabled once approved; approval still gates use
}

func (s *skillStore) setEnabled(id string, on bool) {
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

type mcpStore struct {
	mu   sync.Mutex
	path string
	data mcpFile
}

func openMCPStore(dataDir string) *mcpStore {
	s := &mcpStore{path: filepath.Join(dataDir, "mcp.json")}
	s.data.Enabled = map[string]bool{}
	_ = readJSONFile(s.path, &s.data)
	if s.data.Enabled == nil {
		s.data.Enabled = map[string]bool{}
	}
	return s
}

func (s *mcpStore) saveLocked() error { return writeJSONFile(s.path, s.data) }

func (s *mcpStore) Put(srv *mcp.Server) error {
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

func (s *mcpStore) Get(name string) (*mcp.Server, bool, error) {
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

func (s *mcpStore) List() ([]*mcp.Server, error) {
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

func (s *mcpStore) Delete(name string) error {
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

func (s *mcpStore) enabled(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.data.Enabled[name]
	return !ok || v
}

func (s *mcpStore) setEnabled(name string, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.Enabled[name] = on
	_ = s.saveLocked()
}

// ---- approval store ----

type approvalStore struct {
	mu    sync.Mutex
	path  string
	items map[string]*approval.Request
}

func openApprovalStore(dataDir string) *approvalStore {
	s := &approvalStore{path: filepath.Join(dataDir, "approvals.json"),
		items: map[string]*approval.Request{}}
	var list []*approval.Request
	if err := readJSONFile(s.path, &list); err == nil {
		for _, r := range list {
			s.items[r.ID] = r
		}
	}
	return s
}

func (s *approvalStore) Put(r *approval.Request) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *r
	s.items[r.ID] = &cp
	list := make([]*approval.Request, 0, len(s.items))
	for _, it := range s.items {
		list = append(list, it)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt.Before(list[j].CreatedAt) })
	// Keep the file bounded: last 500 requests.
	if len(list) > 500 {
		list = list[len(list)-500:]
	}
	return writeJSONFile(s.path, list)
}

func (s *approvalStore) Get(id string) (*approval.Request, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.items[id]
	if !ok {
		return nil, false, nil
	}
	cp := *r
	return &cp, true, nil
}

func (s *approvalStore) List(status approval.Status) ([]*approval.Request, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*approval.Request
	for _, r := range s.items {
		if status == "" || r.Status == status {
			cp := *r
			out = append(out, &cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

// toggles adapts the stores to api.CapabilityToggles.
type toggles struct {
	skills *skillStore
	mcps   *mcpStore
}

func (t toggles) SkillEnabled(id string) bool        { return t.skills.enabled(id) }
func (t toggles) SetSkillEnabled(id string, on bool) { t.skills.setEnabled(id, on) }
func (t toggles) SkillContent(id string) (string, bool) {
	return t.skills.content(id)
}
func (t toggles) SetSkillContent(id, content string) { t.skills.setContent(id, content) }
func (t toggles) MCPEnabled(name string) bool        { return t.mcps.enabled(name) }
func (t toggles) SetMCPEnabled(name string, on bool) { t.mcps.setEnabled(name, on) }

var _ api.CapabilityToggles = toggles{}
