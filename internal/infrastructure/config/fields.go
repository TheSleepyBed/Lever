package config

import (
	"fmt"
	"sort"
	"strings"

	"lever/internal/infrastructure/tomledit"
)

// Field is one config.toml key's schema metadata: the settings
// page renders its form from this catalog, so a key that exists
// in config.toml cannot be missing from the page (and vice
// versa). Effect/options/labelling for humans live in
// app/settings; this package owns existence + type only.
type Field struct {
	Key     string   `json:"key"`     // "section.name" or "name" (top level)
	Section string   `json:"section"` // "" for top level
	Name    string   `json:"name"`
	Type    string   `json:"type"` // string|int|float|bool
	Options []string `json:"options,omitempty"`
}

type fieldDef struct {
	Field
	get func() any
	set func(v any) error
}

func strDef(key string, p *string, options ...string) fieldDef {
	return fieldDef{fieldOf(key, "string", options), func() any { return *p },
		func(v any) error {
			s, ok := v.(string)
			if !ok {
				return fmt.Errorf("want string, got %T", v)
			}
			*p = s
			return nil
		}}
}

func intDef(key string, p *int) fieldDef {
	return fieldDef{fieldOf(key, "int", nil), func() any { return *p },
		func(v any) error {
			switch n := v.(type) {
			case int:
				*p = n
			case int64:
				*p = int(n)
			case float64: // JSON numbers
				if n != float64(int64(n)) {
					return fmt.Errorf("want integer, got %v", n)
				}
				*p = int(n)
			default:
				return fmt.Errorf("want integer, got %T", v)
			}
			return nil
		}}
}

func floatDef(key string, p *float64) fieldDef {
	return fieldDef{fieldOf(key, "float", nil), func() any { return *p },
		func(v any) error {
			switch n := v.(type) {
			case float64:
				*p = n
			case int:
				*p = float64(n)
			case int64:
				*p = float64(n)
			default:
				return fmt.Errorf("want float, got %T", v)
			}
			return nil
		}}
}

func boolDef(key string, p *bool) fieldDef {
	return fieldDef{fieldOf(key, "bool", nil), func() any { return *p },
		func(v any) error {
			b, ok := v.(bool)
			if !ok {
				return fmt.Errorf("want boolean, got %T", v)
			}
			*p = b
			return nil
		}}
}

func fieldOf(key, typ string, options []string) Field {
	section, name, found := strings.Cut(key, ".")
	if !found {
		section, name = "", key
	}
	return Field{Key: key, Section: section, Name: name, Type: typ, Options: options}
}

// fieldDefs is the single schema table: parser setters, the
// settings catalog and value get/set all derive from it, so the
// three can never drift apart. Order is display order.
func (c *Config) fieldDefs() []fieldDef {
	return []fieldDef{
		strDef("data_dir", &c.DataDir),
		strDef("workspace_dir", &c.WorkspaceDir),

		strDef("model.provider", &c.Model.Provider),
		strDef("model.base_url", &c.Model.BaseURL),
		strDef("model.name", &c.Model.Name),
		floatDef("model.temperature", &c.Model.Temperature),
		intDef("model.request_timeout_ms", &c.Model.RequestTimeoutMs),
		intDef("model.max_input_tokens", &c.Model.MaxInputTokens),
		intDef("model.max_output_tokens", &c.Model.MaxOutputTokens),

		strDef("dsh.path", &c.DSH.Path),
		strDef("dsh.version", &c.DSH.Version),
		strDef("dsh.home", &c.DSH.Home),
		strDef("dsh.profile", &c.DSH.Profile),
		strDef("dsh.provider", &c.DSH.Provider),
		strDef("dsh.api_key_env", &c.DSH.APIKeyEnv),
		intDef("dsh.context_window", &c.DSH.ContextWindow),
		strDef("dsh.collab_command", &c.DSH.CollabCommand),
		boolDef("dsh.auto_start", &c.DSH.AutoStart),
		intDef("dsh.max_restarts", &c.DSH.MaxRestarts),
		boolDef("dsh.declined_download", &c.DSH.DeclinedDownload),
		floatDef("dsh.compaction_threshold_ratio", &c.DSH.CompactionThresholdRatio),
		intDef("dsh.compaction_headroom_tokens", &c.DSH.CompactionHeadroomTokens),
		floatDef("dsh.compaction_retain_ratio", &c.DSH.CompactionRetainRatio),
		intDef("dsh.compaction_max_tokens", &c.DSH.CompactionMaxTokens),
		intDef("dsh.pruner_threshold_chars", &c.DSH.PrunerThresholdChars),
		intDef("dsh.pruner_head_chars", &c.DSH.PrunerHeadChars),
		intDef("dsh.pruner_tail_chars", &c.DSH.PrunerTailChars),

		strDef("ui.mode", &c.UI.Mode, "local", "cf", "both"),
		strDef("ui.listen", &c.UI.Listen),
		strDef("ui.cf_origin", &c.UI.CFOrigin),

		strDef("search.mode", &c.Search.Mode, "off", "local", "vps"),
		strDef("search.local_url", &c.Search.LocalURL),
		strDef("search.vps_url", &c.Search.VPSURL),
		strDef("search.api_key_env", &c.Search.APIKeyEnv),
		strDef("search.username", &c.Search.Username),
		strDef("search.password_env", &c.Search.PasswordEnv),
		intDef("search.timeout_ms", &c.Search.TimeoutMs),
		intDef("search.retries", &c.Search.Retries),
		intDef("search.max_results", &c.Search.MaxResults),

		strDef("tools.allowed_programs", &c.Tools.AllowedPrograms),
		strDef("tools.shell_kind", &c.Tools.ShellKind,
			"none", "powershell", "pwsh", "wsl", "gitbash", "bash", "sh"),
		boolDef("tools.shell_enabled", &c.Tools.ShellEnabled),

		boolDef("browser.enabled", &c.Browser.Enabled),
		strDef("browser.runtime", &c.Browser.Runtime, "playwright", "cdp"),
		strDef("browser.node_path", &c.Browser.NodePath),
		strDef("browser.kernel", &c.Browser.Kernel, "auto", "edge", "chrome", "chromium"),
		strDef("browser.executable", &c.Browser.Executable),
		boolDef("browser.headless", &c.Browser.Headless),
		intDef("browser.idle_timeout_ms", &c.Browser.IdleTimeoutMs),
		strDef("browser.profile_dir", &c.Browser.ProfileDir),
		strDef("browser.download_dir", &c.Browser.DownloadDir),
		strDef("browser.allow_private_hosts", &c.Browser.AllowPrivateHosts),
		boolDef("browser.allow_fake_ip", &c.Browser.AllowFakeIP),
		boolDef("browser.no_sandbox", &c.Browser.NoSandbox),
		strDef("browser.proxy_url", &c.Browser.ProxyURL),
		strDef("browser.extra_args", &c.Browser.ExtraArgs),

		strDef("knowledge.embedding_base_url", &c.Knowledge.EmbeddingBaseURL),
		strDef("knowledge.embedding_model", &c.Knowledge.EmbeddingModel),
		strDef("knowledge.embedding_api_key_env", &c.Knowledge.EmbeddingAPIKeyEnv),

		boolDef("notify.enabled", &c.Notify.Enabled),
		strDef("notify.telegram_token_env", &c.Notify.TelegramTokenEnv),
		strDef("notify.telegram_chat_id", &c.Notify.TelegramChatID),
		boolDef("notify.telegram_wake", &c.Notify.TelegramWake),

		boolDef("backup.enabled", &c.Backup.Enabled),
		strDef("backup.dir", &c.Backup.Dir),

		boolDef("watchdog.enabled", &c.Watchdog.Enabled),
		intDef("watchdog.interval_ms", &c.Watchdog.IntervalMs),
		boolDef("watchdog.heal", &c.Watchdog.Heal),

		intDef("approval.auto_max_level", &c.Approval.AutoMaxLevel),
		intDef("approval.timeout_ms", &c.Approval.TimeoutMs),
		strDef("approval.on_timeout", &c.Approval.OnTimeout, "reject", "pause"),

		intDef("limits.daemon_rss_hard_mb", &c.Limits.DaemonRSSHardMB),
		intDef("limits.normal_task_hard_mb", &c.Limits.NormalTaskHardMB),
		intDef("limits.max_llm_jobs", &c.Limits.MaxLLMJobs),
		intDef("limits.max_browser_instances", &c.Limits.MaxBrowserInstances),
		intDef("limits.max_tool_processes", &c.Limits.MaxToolProcesses),
		intDef("limits.lease_ttl_ms", &c.Limits.LeaseTTLMs),
		intDef("limits.heartbeat_ms", &c.Limits.HeartbeatMs),
		intDef("limits.task_timeout_ms", &c.Limits.TaskTimeoutMs),
		intDef("limits.max_queue_depth", &c.Limits.MaxQueueDepth),
		intDef("limits.tool_call_timeout_ms", &c.Limits.ToolCallTimeoutMs),
		strDef("limits.commit_gate", &c.Limits.CommitGate, "corroborate", "strict", "off"),
		floatDef("limits.warning_avail_pct", &c.Limits.WarningAvailPct),
		floatDef("limits.danger_avail_pct", &c.Limits.DangerAvailPct),

		boolDef("security.default_deny", &c.Security.DefaultDeny),
		boolDef("security.allow_lan", &c.Security.AllowLAN),
		boolDef("security.allow_remote", &c.Security.AllowRemote),

		strDef("permissions.mode", &c.Permissions.Mode, "readonly", "approval", "full"),
		strDef("permissions.whitelist", &c.Permissions.Whitelist),

		strDef("interface.language", &c.Interface.Language, "zh", "en"),
		strDef("interface.theme", &c.Interface.Theme, "light", "dark"),
		strDef("interface.font", &c.Interface.Font, "default", "pixel"),
		intDef("interface.font_size", &c.Interface.FontSize),
		floatDef("interface.dock_scale", &c.Interface.DockScale),
	}
}

// Fields returns the full schema catalog in display order.
func Fields() []Field {
	defs := Default().fieldDefs()
	out := make([]Field, len(defs))
	for i, d := range defs {
		out[i] = d.Field
	}
	return out
}

// Values returns every key's current value by full key.
func (c *Config) Values() map[string]any {
	out := map[string]any{}
	for _, d := range c.fieldDefs() {
		out[d.Key] = d.get()
	}
	return out
}

// SetValue sets one key with type checking; unknown keys error.
func (c *Config) SetValue(key string, v any) error {
	for _, d := range c.fieldDefs() {
		if d.Key == key {
			if err := d.set(v); err != nil {
				return fmt.Errorf("config: %s: %w", key, err)
			}
			return nil
		}
	}
	return fmt.Errorf("config: unknown key %q", key)
}

// UpdateFile is the settings-page write path: updates are
// type-checked against the schema, applied to the file text
// preserving comments/order (tomledit), and the full candidate
// is parsed + Validate()d before the atomic write — an unknown
// key or illegal value leaves the file byte-identical
// (fail-closed). Returns the resulting config.
func UpdateFile(path string, updates map[string]any) (*Config, error) {
	if path == "" {
		return nil, fmt.Errorf("config: no config file path")
	}
	// Type-check + normalise (JSON float64 -> int etc.) first.
	probe := Default()
	normalised := make(map[string]any, len(updates))
	keys := make([]string, 0, len(updates))
	for k := range updates {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if err := probe.SetValue(k, updates[k]); err != nil {
			return nil, err
		}
		normalised[k] = probe.Values()[k]
	}
	var result *Config
	err := tomledit.UpdateFile(path, normalised, func(candidate string) error {
		c := Default()
		if err := c.parse(candidate); err != nil {
			return fmt.Errorf("config: %s: %w", path, err)
		}
		if err := c.Validate(); err != nil {
			return err
		}
		c.SourcePath = path
		result = c
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// FileStore adapts one config.toml file to the consumer-side
// interfaces app/settings and app/browser declare (compose
// wires it; those packages never import this one).
type FileStore struct{ Path string }

// Load re-reads the file (settings page always shows disk truth,
// including hand edits since startup).
func (s FileStore) Load() (*Config, error) {
	c, err := Load(s.Path)
	if err != nil {
		return nil, err
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

// Update applies updates via UpdateFile.
func (s FileStore) Update(updates map[string]any) (*Config, error) {
	return UpdateFile(s.Path, updates)
}
