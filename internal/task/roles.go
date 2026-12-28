package task

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// LoadRoles reads configs/roles.yaml (a deliberately small YAML
// subset: a top-level list of flat maps with scalar values and
// inline [a, b] lists — the same fail-closed spirit as the TOML
// config parser; unknown keys are errors). A missing file returns
// DefaultRoles. Roles absent from the file keep their defaults.
func LoadRoles(path string) (map[string]RolePreset, error) {
	roles := DefaultRoles()
	if path == "" {
		return roles, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return roles, nil
		}
		return nil, fmt.Errorf("task: read roles: %w", err)
	}
	parsed, err := parseRolesYAML(string(data))
	if err != nil {
		return nil, fmt.Errorf("task: %s: %w", path, err)
	}
	for name, r := range parsed {
		// Merge over defaults: roles.yaml carries tools/levels;
		// the system prompt stays in prompt/subagent-<role>.md
		// unless the yaml explicitly overrides it.
		base := roles[name]
		if r.Description != "" {
			base.Description = r.Description
		}
		if r.SystemPrompt != "" {
			base.SystemPrompt = r.SystemPrompt
		}
		if len(r.Tools) > 0 {
			base.Tools = r.Tools
		}
		base.PermissionLevel = r.PermissionLevel
		if r.TimeoutMs != 0 {
			base.TimeoutMs = r.TimeoutMs
		}
		base.Name = name
		roles[name] = base
	}
	if err := ValidateRoles(roles); err != nil {
		return nil, err
	}
	return roles, nil
}

func parseRolesYAML(text string) (map[string]RolePreset, error) {
	out := map[string]RolePreset{}
	var cur *RolePreset
	flush := func() error {
		if cur == nil {
			return nil
		}
		if cur.Name == "" {
			return fmt.Errorf("role entry without name")
		}
		if _, dup := out[cur.Name]; dup {
			return fmt.Errorf("duplicate role %q", cur.Name)
		}
		out[cur.Name] = *cur
		cur = nil
		return nil
	}
	for idx, raw := range strings.Split(text, "\n") {
		lineNo := idx + 1
		line := strings.TrimRight(raw, " \t\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || trimmed == "roles:" {
			continue
		}
		if strings.HasPrefix(trimmed, "- ") || trimmed == "-" {
			if err := flush(); err != nil {
				return nil, fmt.Errorf("line %d: %w", lineNo, err)
			}
			cur = &RolePreset{}
			trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, "-"))
			if trimmed == "" {
				continue
			}
		}
		if cur == nil {
			return nil, fmt.Errorf("line %d: entry outside role list: %q", lineNo, trimmed)
		}
		key, val, ok := strings.Cut(trimmed, ":")
		if !ok {
			return nil, fmt.Errorf("line %d: expected key: value, got %q", lineNo, trimmed)
		}
		key, val = strings.TrimSpace(key), strings.TrimSpace(val)
		switch key {
		case "name":
			cur.Name = unquote(val)
		case "description":
			cur.Description = unquote(val)
		case "system_prompt":
			cur.SystemPrompt = unquote(val)
		case "tools":
			cur.Tools = parseInlineList(val)
		case "permission_level", "timeout_ms":
			n, err := strconv.Atoi(val)
			if err != nil {
				return nil, fmt.Errorf("line %d: %s: %w", lineNo, key, err)
			}
			if key == "permission_level" {
				cur.PermissionLevel = n
			} else {
				cur.TimeoutMs = n
			}
		default:
			return nil, fmt.Errorf("line %d: unknown role key %q", lineNo, key)
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return out, nil
}

func unquote(s string) string {
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			if s[0] == '"' {
				if u, err := strconv.Unquote(s); err == nil {
					return u
				}
			}
			return s[1 : len(s)-1]
		}
	}
	return s
}

func parseInlineList(s string) []string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "[") || !strings.HasSuffix(s, "]") {
		if s == "" {
			return nil
		}
		return []string{unquote(s)}
	}
	inner := strings.TrimSpace(s[1 : len(s)-1])
	if inner == "" {
		return []string{}
	}
	parts := strings.Split(inner, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		out = append(out, unquote(strings.TrimSpace(p)))
	}
	return out
}
