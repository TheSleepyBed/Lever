package api

// Capability import + preview (Skills-MCP enterprise flow):
// paste/upload -> preview (parse, hash, risk, warnings; nothing
// registered, nothing executed) -> confirm import (registers as
// pending approval, hash-locked on approve) -> manual enable
// switch -> synced to dsh (approved+enabled only).
//
// Accepted shapes:
//   Skill: SKILL.md (YAML-ish frontmatter name/description/
//          version/permissions/capabilities), JSON manifest, or
//          plain markdown (first # heading = name).
//   MCP:   {"name","command","args","env_allowlist"},
//          {"mcpServers":{name:{command,args,env}}} (env VALUES
//          are dropped, only names become the allowlist), or a
//          bare command line "npx -y pkg" with a name.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"lever/internal/mcp"
	"lever/internal/skill"
)

type capabilityImportRequest struct {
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

type parsedCapability struct {
	Kind     string
	Manifest skill.Manifest
	Content  string // skill body
	Config   mcp.ServerConfig
	Warnings []string
	Files    []string // zip package inventory (nil for paste)
	PkgHash  string   // sha256 of the raw zip ("" for paste)
	Entry    string   // manifest path inside the zip
	Entries  []zipEntryData
}

func (p *parsedCapability) hash() string {
	if p.Kind == "mcp" {
		return "sha256:" + p.Config.ConfigHash()
	}
	return "sha256:" + skill.HashContent(p.Manifest, []byte(p.Content))
}

func (p *parsedCapability) previewDTO() map[string]any {
	out := map[string]any{
		"kind": p.Kind, "hash": p.hash(), "warnings": p.Warnings,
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

func parseCapabilityImport(req capabilityImportRequest) (*parsedCapability, error) {
	if strings.TrimSpace(req.ContentBase64) != "" {
		kind := strings.ToLower(strings.TrimSpace(req.Kind))
		pkg, err := extractCapabilityZip(kind, req.ContentBase64)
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
		parsed, err := parseCapabilityImport(req)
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

func parseMCPImport(req capabilityImportRequest, text string) (*parsedCapability, error) {
	p := &parsedCapability{Kind: "mcp"}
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
			p.Config = mcp.ServerConfig{Name: slugify(name), Command: srv.Command,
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
			cfg.Name = slugify(cfg.Name)
			p.Config = cfg
		}
	} else {
		// Bare command line, e.g. "npx -y @scope/server".
		fields := strings.Fields(text)
		name := slugify(req.Name)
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

func parseSkillImport(req capabilityImportRequest, text string) (*parsedCapability, error) {
	p := &parsedCapability{Kind: "skill"}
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
		man.ID = slugify(man.Name)
	} else {
		man.ID = slugify(man.ID)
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

func (s *Server) handlePreviewCapability(w http.ResponseWriter, r *http.Request) {
	var req capabilityImportRequest
	if !decodeCapabilityBody(w, r, &req) {
		return
	}
	parsed, err := parseCapabilityImport(req)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "preview_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"preview": parsed.previewDTO()})
}

// handleImportCapability registers the previewed capability as
// pending approval. It never executes/downloads anything; the
// manual enable switch stays off until a human approves the hash.
func (s *Server) handleImportCapability(w http.ResponseWriter, r *http.Request) {
	d := s.dep()
	var req capabilityImportRequest
	if !decodeCapabilityBody(w, r, &req) {
		return
	}
	parsed, err := parseCapabilityImport(req)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "import_failed", err.Error())
		return
	}
	s.snapshotBeforeChange()
	if parsed.Kind == "mcp" && len(parsed.Entries) > 0 {
		dir, err := s.extractZipPackageToManagedDir(parsed, parsed.Config.Name)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "import_failed", "zip 解压到受管目录失败："+err.Error())
			return
		}
		parsed.Config.Cwd = dir
		parsed.Config.PackageHash = parsed.PkgHash
	}
	if parsed.Kind == "skill" && len(parsed.Entries) > 0 {
		if _, err := s.extractZipPackageToManagedDir(parsed, parsed.Manifest.ID); err != nil {
			writeErr(w, http.StatusInternalServerError, "import_failed", "zip 解压到受管目录失败："+err.Error())
			return
		}
	}
	if parsed.Kind == "mcp" {
		if d.MCP == nil {
			unavailable(w, "MCP 管理器")
			return
		}
		srv, err := d.MCP.Register(parsed.Config)
		if err != nil {
			srv, err = d.MCP.Update(parsed.Config)
			if err != nil {
				writeErr(w, http.StatusBadRequest, "import_failed", err.Error())
				return
			}
		}
		if d.Toggles != nil {
			d.Toggles.SetMCPEnabled(parsed.Config.Name, false)
		}
		writeJSON(w, http.StatusCreated, map[string]any{
			"ok": true, "preview": parsed.previewDTO(), "status": string(srv.Status),
			"dsh_sync": s.syncCapabilities(),
			"note":     "已导入为待审批；批准锁定哈希后，手动打开开关才会同步到 dsh",
		})
		return
	}
	if d.Skills == nil {
		unavailable(w, "Skill 管理器")
		return
	}
	sk, err := d.Skills.Register(parsed.Manifest, []byte(parsed.Content))
	if err != nil {
		sk, err = d.Skills.Update(parsed.Manifest, []byte(parsed.Content))
		if err != nil {
			writeErr(w, http.StatusBadRequest, "import_failed", err.Error())
			return
		}
	}
	if d.Toggles != nil {
		d.Toggles.SetSkillContent(parsed.Manifest.ID, parsed.Content)
		d.Toggles.SetSkillEnabled(parsed.Manifest.ID, false)
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"ok": true, "preview": parsed.previewDTO(), "status": string(sk.Status),
		"dsh_sync": s.syncCapabilities(),
		"note":     "已导入为待审批；批准锁定哈希后，手动打开开关才会同步到 dsh",
	})
}

// syncCapabilities reconciles approved+enabled capabilities into
// dsh via the compose hook; nil hook (partial assembly) reports
// not-synced honestly instead of pretending.
func (s *Server) syncCapabilities() map[string]any {
	d := s.dep()
	if d.SyncCapabilities == nil {
		return map[string]any{"ok": false, "note": "dsh 同步未接线（部分装配）"}
	}
	return d.SyncCapabilities()
}
