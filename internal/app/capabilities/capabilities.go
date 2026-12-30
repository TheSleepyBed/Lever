// Package capabilities is the application layer for Skills-MCP
// capability import: paste/upload -> preview (parse, hash, risk,
// warnings; nothing registered, nothing executed) -> confirm
// import (registers as pending approval, hash-locked on approve)
// -> manual enable switch -> synced to dsh (approved+enabled
// only). The api layer only decodes the request body and writes
// responses.
//
// Accepted shapes:
//
//	Skill: SKILL.md (YAML-ish frontmatter name/description/
//	       version/permissions/capabilities), JSON manifest, or
//	       plain markdown (first # heading = name).
//	MCP:   {"name","command","args","env_allowlist"},
//	       {"mcpServers":{name:{command,args,env}}} (env VALUES
//	       are dropped, only names become the allowlist), or a
//	       bare command line "npx -y pkg" with a name.
package capabilities

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"lever/internal/app/convert"
	"lever/internal/tools/mcp"
	"lever/internal/tools/skill"
)

// Toggles persists enabled flags + skill content alongside the
// registries (implemented by compose file stores; api.Deps carries
// it as api.CapabilityToggles, an alias of this interface).
type Toggles interface {
	SkillEnabled(id string) bool
	SetSkillEnabled(id string, on bool)
	SkillContent(id string) (string, bool)
	SetSkillContent(id, content string)
	MCPEnabled(name string) bool
	SetMCPEnabled(name string, on bool)
}

// Service is the capability-import use-case set. Skills/MCP may be
// nil in partial assemblies (Import reports unavailable, after the
// zip extraction step, exactly as the handler did). SyncHook is
// the compose dsh-sync hook (Deps.SyncCapabilities); Snapshot is
// the pre-change backup hook. Both may be nil.
type Service struct {
	DataDir  string
	Skills   *skill.Manager
	MCP      *mcp.Manager
	Toggles  Toggles
	SyncHook func() map[string]any
	Snapshot func()
}

// Error is an import failure; Kind tells the api layer the status
// ("extract" = 500, everything else 400; code is always
// import_failed there). Msg is verbatim.
type Error struct{ Kind, Msg string }

func (e *Error) Error() string { return e.Msg }

// ErrMCPUnavailable / ErrSkillUnavailable: partial assembly.
var (
	ErrMCPUnavailable   = errors.New("MCP 管理器未就绪")
	ErrSkillUnavailable = errors.New("Skill 管理器未就绪")
)

// SyncCapabilities reconciles approved+enabled capabilities into
// dsh via the compose hook; nil hook (partial assembly) reports
// not-synced honestly instead of pretending.
func (s *Service) SyncCapabilities() map[string]any {
	if s.SyncHook == nil {
		return map[string]any{"ok": false, "note": "dsh 同步未接线（部分装配）"}
	}
	return s.SyncHook()
}

// Preview parses an import request without registering anything.
func (s *Service) Preview(req ImportRequest) (map[string]any, error) {
	parsed, err := ParseImport(req)
	if err != nil {
		return nil, err
	}
	return parsed.PreviewDTO(), nil
}

// ImportResult is a confirmed import's outcome for the response.
type ImportResult struct {
	Preview map[string]any
	Status  string
	Sync    map[string]any
}

// Import registers the previewed capability as pending approval.
// It never executes/downloads anything; the manual enable switch
// stays off until a human approves the hash.
func (s *Service) Import(req ImportRequest) (*ImportResult, error) {
	parsed, err := ParseImport(req)
	if err != nil {
		return nil, &Error{Kind: "parse", Msg: err.Error()}
	}
	if s.Snapshot != nil {
		s.Snapshot()
	}
	if parsed.Kind == "mcp" && len(parsed.Entries) > 0 {
		dir, err := s.extractToManagedDir(parsed, parsed.Config.Name)
		if err != nil {
			return nil, &Error{Kind: "extract", Msg: "zip 解压到受管目录失败：" + err.Error()}
		}
		parsed.Config.Cwd = dir
		parsed.Config.PackageHash = parsed.PkgHash
	}
	if parsed.Kind == "skill" && len(parsed.Entries) > 0 {
		if _, err := s.extractToManagedDir(parsed, parsed.Manifest.ID); err != nil {
			return nil, &Error{Kind: "extract", Msg: "zip 解压到受管目录失败：" + err.Error()}
		}
	}
	if parsed.Kind == "mcp" {
		if s.MCP == nil {
			return nil, ErrMCPUnavailable
		}
		srv, err := s.MCP.Register(parsed.Config)
		if err != nil {
			srv, err = s.MCP.Update(parsed.Config)
			if err != nil {
				return nil, &Error{Kind: "register", Msg: err.Error()}
			}
		}
		if s.Toggles != nil {
			s.Toggles.SetMCPEnabled(parsed.Config.Name, false)
		}
		return &ImportResult{
			Preview: parsed.PreviewDTO(), Status: string(srv.Status),
			Sync: s.SyncCapabilities(),
		}, nil
	}
	if s.Skills == nil {
		return nil, ErrSkillUnavailable
	}
	sk, err := s.Skills.Register(parsed.Manifest, []byte(parsed.Content))
	if err != nil {
		sk, err = s.Skills.Update(parsed.Manifest, []byte(parsed.Content))
		if err != nil {
			return nil, &Error{Kind: "register", Msg: err.Error()}
		}
	}
	if s.Toggles != nil {
		s.Toggles.SetSkillContent(parsed.Manifest.ID, parsed.Content)
		s.Toggles.SetSkillEnabled(parsed.Manifest.ID, false)
	}
	return &ImportResult{
		Preview: parsed.PreviewDTO(), Status: string(sk.Status),
		Sync: s.SyncCapabilities(),
	}, nil
}

type ImportRequest struct {
	Kind    string `json:"kind"` // skill | mcp
	Name    string `json:"name"`
	Content string `json:"content"`
	Text    string `json:"text"`
	Source  string `json:"source"`
	// ContentBase64 carries a .zip package (skill or MCP) unpacked
	// and validated in memory; Filename is its display name.
	ContentBase64 string `json:"content_base64"`
	Filename      string `json:"filename"`
}

type Parsed struct {
	Kind     string
	Manifest skill.Manifest
	Content  string // skill body
	Config   mcp.ServerConfig
	Warnings []string
	Files    []string // zip package inventory (nil for paste)
	PkgHash  string   // sha256 of the raw zip ("" for paste)
	Entry    string   // manifest path inside the zip
	Entries  []ZipEntryData
}

func (p *Parsed) Hash() string {
	if p.Kind == "mcp" {
		return "sha256:" + p.Config.ConfigHash()
	}
	return "sha256:" + skill.HashContent(p.Manifest, []byte(p.Content))
}

func (p *Parsed) PreviewDTO() map[string]any {
	out := map[string]any{
		"kind": p.Kind, "hash": p.Hash(), "warnings": p.Warnings,
		"files": p.Files, "package_hash": p.PkgHash, "entry": p.Entry,
		"status": "pending", "approval": "待审批",
		"note": "预览未注册、未执行；确认导入后进待审批，批准锁定哈希后才能手动启用并同步到 dsh",
	}
	if p.Warnings == nil {
		out["warnings"] = []string{}
	}
	if p.Kind == "mcp" {
		out["id"] = p.Config.Name
		out["name"] = p.Config.Name
		out["command"] = p.Config.Command
		out["args"] = p.Config.Args
		out["env_allowlist"] = p.Config.EnvAllowlist
		out["perm"] = "stdio 子进程 · 工具返回不可信"
		out["risk"] = "L3"
	} else {
		sk := &skill.Skill{Manifest: p.Manifest}
		out["id"] = p.Manifest.ID
		out["name"] = p.Manifest.Name
		out["version"] = p.Manifest.Version
		out["description"] = p.Manifest.Description
		out["permissions"] = p.Manifest.Permissions
		out["capabilities"] = p.Manifest.Capabilities
		out["perm"] = strings.Join(p.Manifest.Permissions, " · ")
		out["risk"] = sk.RiskLevel()
		body := p.Content
		if r := []rune(body); len(r) > 2000 {
			body = string(r[:2000]) + "\n…（预览截断）"
		}
		out["content_preview"] = body
	}
	return out
}

func ParseImport(req ImportRequest) (*Parsed, error) {
	if strings.TrimSpace(req.ContentBase64) != "" {
		kind := strings.ToLower(strings.TrimSpace(req.Kind))
		pkg, err := extractZip(kind, req.ContentBase64)
		if err != nil {
			return nil, err
		}
		if kind == "" {
			kind = "skill"
			lower := strings.ToLower(pkg.EntryName)
			if strings.HasSuffix(lower, ".json") &&
				!strings.HasSuffix(lower, "skill.json") &&
				!strings.HasSuffix(lower, "manifest.json") {
				kind = "mcp"
			}
		}
		req.Kind = kind
		req.Content = pkg.EntryText
		req.ContentBase64 = "" // avoid re-entering the zip branch
		if req.Source == "" {
			req.Source = req.Filename
		}
		parsed, err := ParseImport(req)
		if err != nil {
			return nil, err
		}
		parsed.Files, parsed.PkgHash, parsed.Entry, parsed.Entries = pkg.Files, pkg.PackageHash, pkg.EntryName, pkg.Entries
		parsed.Warnings = append(pkg.Warnings, parsed.Warnings...)
		if parsed.Kind == "skill" && len(pkg.Files) > 1 {
			// Fold the package inventory into the content so the
			// approval hash locks the whole package, not just
			// SKILL.md. Files extract to a managed dir on import.
			parsed.Content += "\n\n<!-- lever zip package " + pkg.PackageHash +
				" entry " + pkg.EntryName + " files: " +
				strings.Join(pkg.Files, ", ") + " -->"
		}
		return parsed, nil
	}
	text := strings.TrimSpace(req.Content)
	if text == "" {
		text = strings.TrimSpace(req.Text)
	}
	if text == "" {
		return nil, fmt.Errorf("content 不能为空：粘贴 SKILL.md / MCP JSON，或选择文件")
	}
	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	if kind == "" { // sniff: mcpServers/command JSON is MCP, else skill
		kind = "skill"
		if strings.HasPrefix(text, "{") &&
			(strings.Contains(text, "mcpServers") || strings.Contains(text, `"command"`)) {
			kind = "mcp"
		}
	}
	switch kind {
	case "mcp":
		return parseMCPImport(req, text)
	case "skill":
		return parseSkillImport(req, text)
	default:
		return nil, fmt.Errorf("kind 只能是 skill 或 mcp")
	}
}

func parseMCPImport(req ImportRequest, text string) (*Parsed, error) {
	p := &Parsed{Kind: "mcp"}
	if strings.HasPrefix(text, "{") {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal([]byte(text), &raw); err != nil {
			return nil, fmt.Errorf("MCP JSON 解析失败：%w", err)
		}
		if serversRaw, ok := raw["mcpServers"]; ok {
			var servers map[string]struct {
				Command string            `json:"command"`
				Args    []string          `json:"args"`
				Env     map[string]string `json:"env"`
			}
			if err := json.Unmarshal(serversRaw, &servers); err != nil || len(servers) == 0 {
				return nil, fmt.Errorf("mcpServers 为空或格式不对")
			}
			names := make([]string, 0, len(servers))
			for n := range servers {
				names = append(names, n)
			}
			sort.Strings(names)
			name := req.Name
			if _, ok := servers[name]; !ok {
				// The package's own server name wins over a
				// filename-derived guess (mcp.json / search-mcp.zip).
				if len(names) == 1 {
					if name != "" {
						p.Warnings = append(p.Warnings,
							"名称以包内 MCP 为准："+names[0]+"（忽略填写的 "+name+"）")
					}
					name = names[0]
				} else if name == "" {
					name = names[0]
				} else {
					return nil, fmt.Errorf("mcpServers 里没有 %q（有：%s）", name, strings.Join(names, ", "))
				}
			}
			srv := servers[name]
			if len(names) > 1 {
				p.Warnings = append(p.Warnings,
					fmt.Sprintf("文件含 %d 个 MCP，本次只导入 %q；其余请逐个导入", len(names), name))
			}
			envNames := make([]string, 0, len(srv.Env))
			for k := range srv.Env {
				envNames = append(envNames, k)
			}
			sort.Strings(envNames)
			if len(envNames) > 0 {
				p.Warnings = append(p.Warnings,
					"env 的值不会保存（避免密钥落盘），只保留变量名白名单："+strings.Join(envNames, ", ")+
						"；请确保这些变量已在本机环境中设置")
			}
			p.Config = mcp.ServerConfig{Name: convert.Slugify(name), Command: srv.Command,
				Args: srv.Args, EnvAllowlist: envNames}
		} else {
			var cfg mcp.ServerConfig
			if err := json.Unmarshal([]byte(text), &cfg); err != nil {
				// Also accept {"config": {...}} wrapper.
				var wrap struct {
					Config mcp.ServerConfig `json:"config"`
				}
				if err2 := json.Unmarshal([]byte(text), &wrap); err2 != nil || wrap.Config.Command == "" {
					return nil, fmt.Errorf("MCP JSON 需要 name+command（或 mcpServers 格式）")
				}
				cfg = wrap.Config
			}
			if cfg.Name == "" {
				cfg.Name = req.Name
			}
			cfg.Name = convert.Slugify(cfg.Name)
			p.Config = cfg
		}
	} else {
		// Bare command line, e.g. "npx -y @scope/server".
		fields := strings.Fields(text)
		name := convert.Slugify(req.Name)
		if name == "" {
			return nil, fmt.Errorf("命令行导入需要填名称")
		}
		p.Config = mcp.ServerConfig{Name: name, Command: fields[0], Args: fields[1:]}
		p.Warnings = append(p.Warnings, "按空格拆分命令行；含空格的参数请改用 JSON 格式")
	}
	for _, a := range p.Config.Args {
		low := strings.ToLower(a)
		if strings.Contains(low, "api-key") || strings.Contains(low, "apikey") ||
			strings.Contains(low, "token") || strings.Contains(low, "secret") ||
			strings.Contains(low, "password") {
			p.Warnings = append(p.Warnings,
				"args 里疑似含密钥参数（"+a+"），会明文保存并展示；建议改用 env 白名单传密钥")
			break
		}
	}
	if err := p.Config.Validate(); err != nil {
		return nil, err
	}
	return p, nil
}

func parseSkillImport(req ImportRequest, text string) (*Parsed, error) {
	p := &Parsed{Kind: "skill"}
	man := skill.Manifest{Source: req.Source}
	body := text
	if strings.HasPrefix(text, "{") {
		var wrap struct {
			Manifest *skill.Manifest `json:"manifest"`
			Content  string          `json:"content"`
		}
		if err := json.Unmarshal([]byte(text), &wrap); err == nil && wrap.Manifest != nil {
			man = *wrap.Manifest
			body = wrap.Content
		} else {
			var flat struct {
				skill.Manifest
				Content string `json:"content"`
			}
			if err := json.Unmarshal([]byte(text), &flat); err != nil {
				return nil, fmt.Errorf("Skill JSON 解析失败：%w", err)
			}
			man = flat.Manifest
			body = flat.Content
		}
		if req.Source != "" {
			man.Source = req.Source
		}
	} else if strings.HasPrefix(text, "---") {
		// SKILL.md frontmatter (simple key: value lines).
		rest := strings.TrimPrefix(text, "---")
		if i := strings.Index(rest, "\n---"); i >= 0 {
			front, after := rest[:i], rest[i+4:]
			body = strings.TrimSpace(after)
			for _, line := range strings.Split(front, "\n") {
				k, v, ok := strings.Cut(line, ":")
				if !ok {
					continue
				}
				k, v = strings.TrimSpace(strings.ToLower(k)), strings.Trim(strings.TrimSpace(v), `"'`)
				switch k {
				case "name", "title":
					man.Name = v
				case "id":
					man.ID = v
				case "description", "desc":
					man.Description = v
				case "version":
					man.Version = v
				case "permissions", "permission":
					man.Permissions = splitCSV(v)
				case "capabilities", "capability":
					man.Capabilities = splitCSV(v)
				case "source":
					man.Source = v
				}
			}
		}
	}
	if man.Name == "" {
		man.Name = req.Name
	}
	if man.Name == "" { // first markdown heading
		for _, line := range strings.Split(body, "\n") {
			if strings.HasPrefix(line, "# ") {
				man.Name = strings.TrimSpace(strings.TrimPrefix(line, "# "))
				break
			}
		}
	}
	if man.Description == "" {
		for _, line := range strings.Split(body, "\n") {
			line = strings.TrimSpace(line)
			if line != "" && !strings.HasPrefix(line, "#") {
				man.Description = line
				break
			}
		}
	}
	if man.ID == "" {
		man.ID = convert.Slugify(man.Name)
	} else {
		man.ID = convert.Slugify(man.ID)
	}
	if man.ID == "" || man.ID[0] < 'a' || man.ID[0] > 'z' {
		// Pure-Chinese (or digit-leading) names slug to nothing
		// usable; derive a stable id from the name hash instead
		// of failing the import.
		sum := sha256.Sum256([]byte(man.Name))
		man.ID = "skill-" + hex.EncodeToString(sum[:4])
		p.Warnings = append(p.Warnings, "名称无法生成英文 id，已按内容哈希生成 id "+man.ID)
	}
	if man.Version == "" {
		man.Version = "1.0.0"
		p.Warnings = append(p.Warnings, "未声明 version，按 1.0.0 注册；内容变化会触发复审")
	}
	if len(man.Capabilities) == 0 {
		man.Capabilities = []string{man.ID}
	}
	if len(man.Permissions) == 0 {
		man.Permissions = []string{"read_only"}
		p.Warnings = append(p.Warnings, "未声明 permissions，按最小权限 read_only 注册")
	}
	if strings.TrimSpace(body) == "" {
		return nil, fmt.Errorf("Skill 内容为空")
	}
	if err := skill.ValidateManifest(man); err != nil {
		return nil, err
	}
	p.Manifest, p.Content = man, body
	return p, nil
}

func splitCSV(v string) []string {
	v = strings.Trim(v, "[]")
	var out []string
	for _, part := range strings.FieldsFunc(v, func(r rune) bool {
		return r == ',' || r == ' ' || r == '，'
	}) {
		if part = strings.Trim(part, `"'`); part != "" {
			out = append(out, part)
		}
	}
	return out
}
