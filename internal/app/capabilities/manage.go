package capabilities

// Capability management use cases (migration M5): list /
// register / install / approve-reject-toggle-delete, moved from
// the api handlers so import and management share one service
// and one snapshot/sync discipline. Snapshot timing is preserved
// per operation exactly as the handlers had it (register: after
// the registry write; install: before dispatch; decision:
// approve/delete only). The api layer decodes bodies and writes
// the typed errors out.

import (
	"strings"

	"lever/internal/app/convert"
	"lever/internal/infrastructure/errcode"
	"lever/internal/policy/policy"
	"lever/internal/tools/mcp"
	"lever/internal/tools/skill"
)

// Manifest / ServerConfig aliases so the api layer decodes
// register bodies through the application layer only.
type (
	Manifest     = skill.Manifest
	ServerConfig = mcp.ServerConfig
)

// ManageError is a management failure carrying the exact HTTP
// status, error code and message the handlers always returned.
type ManageError struct {
	Status int
	Code   string
	Msg    string
}

func (e *ManageError) Error() string { return e.Msg }

func (s *Service) snapshot() {
	if s.Snapshot != nil {
		s.Snapshot()
	}
}

// HasSkills / HasMCP report partial-assembly availability; the
// register handlers check before decoding, as they always did.
func (s *Service) HasSkills() bool { return s.Skills != nil }
func (s *Service) HasMCP() bool    { return s.MCP != nil }

func toStringSlice(v any) []string {
	switch t := v.(type) {
	case []string:
		return t
	case []any:
		out := []string{}
		for _, e := range t {
			if str, ok := e.(string); ok {
				out = append(out, str)
			}
		}
		return out
	}
	return nil
}

func approvalLabel(status string) string {
	switch status {
	case "approved":
		return "已批准"
	case "rejected":
		return "已拒绝"
	case "needs_review":
		return "待复审"
	default:
		return "待审批"
	}
}

// List is the capabilities page payload. It reconciles into dsh
// on read too: the page always shows the true synced set, even
// after a restart or manual file edit.
func (s *Service) List() map[string]any {
	sync := s.SyncCapabilities()
	syncedMCP, syncedSkill := map[string]bool{}, map[string]bool{}
	for _, n := range toStringSlice(sync["mcp"]) {
		syncedMCP[n] = true
	}
	for _, n := range toStringSlice(sync["skills"]) {
		syncedSkill[n] = true
	}
	skills := []any{}
	mcps := []any{}
	if s.Skills != nil {
		if list, err := s.Skills.List(); err == nil {
			for _, sk := range list {
				enabled := false
				if s.Toggles != nil {
					enabled = s.Toggles.SkillEnabled(sk.Manifest.ID)
				}
				skills = append(skills, map[string]any{
					"id": sk.Manifest.ID, "name": sk.Manifest.Name, "kind": "Skill",
					"source": sk.Manifest.Source, "version": sk.Manifest.Version,
					"description": sk.Manifest.Description,
					"hash":        "sha256:" + sk.Hash, "approved_hash": sk.ApprovedHash,
					"enabled": enabled && sk.Loadable(), "manual_enabled": enabled,
					"dsh_synced": syncedSkill[sk.Manifest.ID], "approval": approvalLabel(string(sk.Status)),
					"status": string(sk.Status), "risk": sk.RiskLevel(),
					"perm":         strings.Join(sk.Manifest.Permissions, " · "),
					"permissions":  sk.Manifest.Permissions,
					"capabilities": sk.Manifest.Capabilities,
				})
			}
		}
	}
	if s.MCP != nil {
		if list, err := s.MCP.List(); err == nil {
			for _, srv := range list {
				enabled := false
				if s.Toggles != nil {
					enabled = s.Toggles.MCPEnabled(srv.Config.Name)
				}
				mcps = append(mcps, map[string]any{
					"id": srv.Config.Name, "name": srv.Config.Name, "kind": "MCP",
					"source": srv.Config.Command, "version": "",
					"hash": "sha256:" + srv.Hash, "approved_hash": srv.ApprovedHash,
					"enabled": enabled && srv.Status == mcp.StatusApproved, "manual_enabled": enabled,
					"dsh_synced": syncedMCP[srv.Config.Name], "env_allowlist": srv.Config.EnvAllowlist, "risk": "L3",
					"approval": approvalLabel(string(srv.Status)),
					"status":   string(srv.Status),
					"perm":     "stdio 子进程 · 工具返回不可信",
					"command":  srv.Config.Command, "args": srv.Config.Args,
					"restarts": srv.Restarts, "last_error": srv.LastError,
				})
			}
		}
	}
	return map[string]any{
		"skills": skills, "mcp": mcps, "dsh_sync": sync,
		"node_capabilities": policy.Capabilities(),
		"note":              "未批准/哈希变化的 Skill/MCP 不可加载（fail-closed）；批准锁定哈希，更新需复审",
	}
}

// DiagnosticsExtra fills the skills/mcp summaries into a
// diagnostics payload (only when the registries are wired).
func (s *Service) DiagnosticsExtra(extra map[string]any) {
	if s.Skills != nil {
		if list, err := s.Skills.List(); err == nil {
			names := make([]any, 0, len(list))
			for _, sk := range list {
				names = append(names, map[string]any{"id": sk.Manifest.ID,
					"status": string(sk.Status), "hash": sk.Hash})
			}
			extra["skills"] = names
		}
	}
	if s.MCP != nil {
		if list, err := s.MCP.List(); err == nil {
			names := make([]any, 0, len(list))
			for _, srv := range list {
				names = append(names, map[string]any{"name": srv.Config.Name,
					"status": string(srv.Status), "hash": srv.Hash})
			}
			extra["mcp"] = names
		}
	}
}

// RegisterSkill registers (or updates) one skill; the caller has
// already checked HasSkills. Returns the response payload.
func (s *Service) RegisterSkill(manifest Manifest, content string) (map[string]any, *ManageError) {
	if manifest.ID == "" {
		return nil, &ManageError{400, errcode.BadRequest, "manifest.id 不能为空"}
	}
	sk, err := s.Skills.Register(manifest, []byte(content))
	if err != nil {
		// Already registered: treat as update (hash change -> re-review).
		sk, err = s.Skills.Update(manifest, []byte(content))
		if err != nil {
			return nil, &ManageError{400, errcode.RegisterFailed, err.Error()}
		}
	}
	if s.Toggles != nil {
		s.Toggles.SetSkillContent(manifest.ID, content)
	}
	// Pre-change snapshot before extension changes take effect.
	s.snapshot()
	return map[string]any{"skill": sk, "status": string(sk.Status),
		"dsh_sync": s.SyncCapabilities()}, nil
}

// RegisterMCP registers (or updates) one MCP server; the caller
// has already checked HasMCP.
func (s *Service) RegisterMCP(cfg ServerConfig) (map[string]any, *ManageError) {
	if cfg.Name == "" || cfg.Command == "" {
		return nil, &ManageError{400, errcode.BadRequest, "config.name/command 不能为空"}
	}
	srv, err := s.MCP.Register(cfg)
	if err != nil {
		srv, err = s.MCP.Update(cfg)
		if err != nil {
			return nil, &ManageError{400, errcode.RegisterFailed, err.Error()}
		}
	}
	s.snapshot()
	return map[string]any{"mcp": srv, "status": string(srv.Status),
		"dsh_sync": s.SyncCapabilities()}, nil
}

// InstallRequest is the missing-capability "一键安装" body.
type InstallRequest struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Source  string `json:"source"`
	Version string `json:"version"`
	Content string `json:"content"`
	Command string `json:"command"`
}

// Install registers the named capability as pending approval. It
// never downloads or executes unknown code by itself. A nil
// manager is reported as ErrSkillUnavailable/ErrMCPUnavailable
// (the api layer's structured 503), after the snapshot, exactly
// as the handler ordered it.
func (s *Service) Install(body InstallRequest) (map[string]any, error) {
	name := convert.Slugify(strings.TrimPrefix(strings.TrimPrefix(body.Name, "skill:"), "mcp:"))
	if name == "" {
		return nil, &ManageError{400, errcode.BadRequest, "name 不能为空"}
	}
	s.snapshot()
	if strings.EqualFold(body.Kind, "mcp") {
		if s.MCP == nil {
			return nil, ErrMCPUnavailable
		}
		if body.Command == "" {
			return nil, &ManageError{400, errcode.NeedsCommand,
				"MCP 安装需要明确的 command；不会自动下载执行未知程序"}
		}
		srv, err := s.MCP.Register(mcp.ServerConfig{Name: name, Command: body.Command})
		if err != nil {
			return nil, &ManageError{400, errcode.RegisterFailed, err.Error()}
		}
		return map[string]any{"ok": true, "status": string(srv.Status),
			"note": "已注册为待审批，批准后才可调用"}, nil
	}
	if s.Skills == nil {
		return nil, ErrSkillUnavailable
	}
	sk, err := s.Skills.Register(skill.Manifest{
		ID: name, Name: body.Name, Version: body.Version,
		Description: "待补齐能力（安装入口注册）", Source: body.Source,
	}, []byte(body.Content))
	if err != nil {
		return nil, &ManageError{400, errcode.RegisterFailed, err.Error()}
	}
	if s.Toggles != nil && body.Content != "" {
		s.Toggles.SetSkillContent(name, body.Content)
	}
	return map[string]any{"ok": true, "status": string(sk.Status),
		"note": "已注册为待审批，批准并锁定哈希后才可加载"}, nil
}

// Decide runs one approve/reject/toggle/delete decision. Kind is
// resolved explicit-first, else skill registry, then MCP.
// Enabling an unapproved capability is refused (fail-closed).
// Returns the resolved kind and the response payload.
func (s *Service) Decide(action, id, kind string, enabled *bool) (string, map[string]any, *ManageError) {
	kind = strings.ToLower(kind)
	if kind == "" {
		if s.Skills != nil {
			if list, err := s.Skills.List(); err == nil {
				for _, sk := range list {
					if sk.Manifest.ID == id {
						kind = "skill"
					}
				}
			}
		}
		if kind == "" && s.MCP != nil {
			if list, err := s.MCP.List(); err == nil {
				for _, srv := range list {
					if srv.Config.Name == id {
						kind = "mcp"
					}
				}
			}
		}
	}
	if kind == "" {
		return "", nil, &ManageError{404, errcode.NotFound, "能力不存在：" + id}
	}
	var err error
	switch action {
	case "approve":
		s.snapshot()
		if kind == "skill" {
			_, err = s.Skills.Approve(id)
		} else {
			_, err = s.MCP.Approve(id)
		}
	case "reject":
		if kind == "skill" {
			_, err = s.Skills.Reject(id)
		} else {
			_, err = s.MCP.Reject(id)
		}
	case "toggle":
		if enabled == nil {
			return kind, nil, &ManageError{400, errcode.BadRequest, "enabled 必填"}
		}
		if *enabled {
			// Fail-closed: unapproved cannot be enabled.
			approved := false
			if kind == "skill" && s.Skills != nil {
				if list, e := s.Skills.List(); e == nil {
					for _, sk := range list {
						if sk.Manifest.ID == id && sk.Loadable() {
							approved = true
						}
					}
				}
			}
			if kind == "mcp" && s.MCP != nil {
				if list, e := s.MCP.List(); e == nil {
					for _, srv := range list {
						if srv.Config.Name == id && srv.Status == mcp.StatusApproved {
							approved = true
						}
					}
				}
			}
			if !approved {
				return kind, nil, &ManageError{403, errcode.NotApproved,
					"未审批的扩展不能启用（fail-closed）"}
			}
		}
		if s.Toggles != nil {
			if kind == "skill" {
				s.Toggles.SetSkillEnabled(id, *enabled)
			} else {
				s.Toggles.SetMCPEnabled(id, *enabled)
			}
		}
	case "delete":
		s.snapshot()
		if kind == "skill" {
			err = s.Skills.Uninstall(id)
		} else {
			err = s.MCP.Unregister(id)
		}
	}
	if err != nil {
		return kind, nil, &ManageError{400, errcode.CapabilityFailed, err.Error()}
	}
	return kind, map[string]any{"ok": true, "id": id, "kind": kind,
		"dsh_sync": s.SyncCapabilities()}, nil
}
