// Package config loads the daemon configuration from a deliberately
// minimal TOML subset: [section] headers and key = value lines where
// value is a double/single-quoted string, an integer, or a boolean.
// No arrays, tables, dates or floats — if a setting needs one of
// those, that is a design decision to make explicitly, not something
// to smuggle in through a bigger parser.
//
// Fail-closed semantics:
//   - Unknown sections, unknown keys, duplicate keys, type mismatches
//     and malformed lines are load errors, never silently ignored
//     (a typo'd security key must not quietly fall back to a default
//     the operator did not choose... or worse, look applied when it
//     is not).
//   - A missing file (or empty path) returns Default(); any other
//     read error is returned.
//   - Load does NOT call Validate: callers must call Validate after
//     Load and refuse to start on error. Validate rejects the
//     reserved cf UI mode, non-loopback listen addresses unless LAN
//     access was explicitly allowed, and out-of-range limits.
package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// PinnedDSHVersion is the only dsh version this build is verified
// against (spike 2026-12-27). A different configured version is a
// load-time error, not a silent drift: dsh is a developer preview.
const PinnedDSHVersion = "0.3.0-rc.5"

// Config mirrors CONTRACT.md exactly.
type Config struct {
	// DSH is the external agent runtime (official package, no fork).
	// Path may be empty: discovery then tries PATH and the spike
	// install; an empty result is a structured dsh_not_found error
	// at use time, never a silent fallback to a home-grown loop.
	DSH struct {
		Path          string // dsh executable; "" = discover
		Version       string // must equal PinnedDSHVersion
		Home          string // DSH_HOME; "" = <data_dir>/dsh-home
		Profile       string // ACP profile name
		Provider      string // provider id inserted into cordis.patch.yml
		APIKeyEnv     string // env var NAME holding the key (never the key)
		ContextWindow int
		CollabCommand string // collaboration MCP command; "" = this binary
		AutoStart     bool   // launch dsh at daemon startup (supervisor)
		MaxRestarts   int    // bounded crash restarts by the supervisor
	}
	// Approval grading: operations at or below AutoMaxLevel run
	// automatically; above it they wait for a human. OnTimeout is
	// fail-closed: only "reject" and "pause" are accepted.
	Approval struct {
		AutoMaxLevel int
		TimeoutMs    int
		OnTimeout    string
	}
	Model struct {
		Provider         string
		BaseURL          string
		Name             string
		RequestTimeoutMs int
		MaxInputTokens   int
		MaxOutputTokens  int
	}
	UI struct {
		Mode     string
		Listen   string
		CFOrigin string
	}
	Search struct {
		Mode        string
		LocalURL    string
		VPSURL      string
		APIKeyEnv   string // env var NAME for VPS bearer key (never the key)
		Username    string // optional basic-auth user for VPS proxy
		PasswordEnv string // env var NAME for basic-auth password
		TimeoutMs   int
		Retries     int
		MaxResults  int
	}
	// Browser is the headed agent browser (CDP, isolated profile).
	Browser struct {
		Executable    string // "" = discover Edge/Chromium
		Headless      bool   // default false: headed, user can take over
		IdleTimeoutMs int
		ProfileDir    string // "" = <data_dir>/browser-profile
		DownloadDir   string // "" = <workspace>/downloads
		// AllowPrivateHosts: comma-separated exact host[:port] entries
		// allowed to resolve to private addresses (LAN pages). Empty
		// = all private targets blocked (fail-closed). Also editable
		// on the settings page (persisted, hot-applied, wins over
		// this seed once saved).
		AllowPrivateHosts string
		// AllowFakeIP permits Clash/Surge fake-IP DNS answers
		// (198.18.0.0/15) for public hosts. Default true: those
		// addresses are intercepted by the local proxy core, not LAN
		// hosts. Real private ranges stay blocked either way.
		AllowFakeIP bool
		NoSandbox   bool   // container/root only; default false
		ProxyURL    string // "" = direct
		ExtraArgs   string // semicolon-separated extra Chromium flags
	}
	// Knowledge is the local knowledge base + Agent Wiki. Retrieval
	// is BM25 by default; setting both embedding fields adds an
	// OpenAI-compatible /embeddings endpoint fused into search.
	// The API key itself is never stored: only its env var name.
	Knowledge struct {
		EmbeddingBaseURL   string // "" = BM25 only
		EmbeddingModel     string
		EmbeddingAPIKeyEnv string // env var NAME holding the key
	}
	// Tools gates controlled command execution. Empty allowlist =
	// run_command/shell presets fail closed.
	Tools struct {
		AllowedPrograms string // comma-separated bare program names
		ShellKind       string // none|powershell|pwsh|wsl|gitbash|bash|sh
		ShellEnabled    bool
	}
	// Notify: key-event notifications. Token only via env var name.
	Notify struct {
		Enabled          bool
		TelegramTokenEnv string
		TelegramChatID   string
		TelegramWake     bool // whitelist command entry (default off)
	}
	// Backup: scheduled snapshots (secrets excluded, see compose).
	Backup struct {
		Enabled bool
		Dir     string // "" = <data_dir>/backups
	}
	// Watchdog: health patrol + bounded self-heal.
	Watchdog struct {
		Enabled    bool
		IntervalMs int
		Heal       bool
	}
	Limits struct {
		DaemonRSSHardMB     int
		NormalTaskHardMB    int
		MaxLLMJobs          int
		MaxBrowserInstances int
		MaxToolProcesses    int
		LeaseTTLMs          int // model lease heartbeat expiry
		HeartbeatMs         int
		TaskTimeoutMs       int // default per-task timeout; 0 = none
		MaxQueueDepth       int
		ToolCallTimeoutMs   int // MCP toolCallTimeoutMs for collaboration
	}
	Security struct {
		DefaultDeny bool
		AllowLAN    bool
		AllowRemote bool
	}
	DataDir      string
	WorkspaceDir string
}

// Default returns the P0 defaults: local UI on 127.0.0.1:8787, search
// off, default-deny security, serial LLM jobs (small local model),
// 150 MiB daemon RSS hard limit (design §16.2), max_output unlimited (0 = omit max_tokens). Model.Name is left empty: the provider probe lists
// what the local endpoint actually serves rather than guessing.
func Default() *Config {
	c := &Config{}
	c.Model.Provider = "openai-compatible"
	c.Model.BaseURL = "http://127.0.0.1:8080/v1"
	c.Model.Name = ""
	c.Model.RequestTimeoutMs = 0 // 0 = no deadline: generate until done
	c.Model.MaxInputTokens = 8192
	c.Model.MaxOutputTokens = 0 // 0 = unlimited: omit max_tokens, run to completion

	c.UI.Mode = "local"
	c.UI.Listen = "127.0.0.1:8787"
	c.UI.CFOrigin = ""

	c.Search.Mode = "off"
	c.Search.LocalURL = "http://127.0.0.1:8888"
	c.Search.VPSURL = ""
	c.Search.APIKeyEnv = "SEARXNG_API_KEY"
	c.Search.PasswordEnv = "SEARXNG_PASSWORD"
	c.Browser.Headless = false
	c.Browser.IdleTimeoutMs = 300_000
	c.Browser.AllowFakeIP = true
	c.Knowledge.EmbeddingAPIKeyEnv = "EMBEDDING_API_KEY"
	c.Tools.ShellKind = "none"
	c.Tools.ShellEnabled = false
	c.Notify.Enabled = false
	c.Notify.TelegramTokenEnv = "TELEGRAM_BOT_TOKEN"
	c.Backup.Enabled = true
	c.Watchdog.Enabled = true
	c.Watchdog.IntervalMs = 60_000
	c.Watchdog.Heal = true
	c.Search.TimeoutMs = 10_000
	c.Search.Retries = 1
	c.Search.MaxResults = 10

	c.Limits.DaemonRSSHardMB = 150
	c.Limits.NormalTaskHardMB = 512
	c.Limits.MaxLLMJobs = 1
	c.Limits.MaxBrowserInstances = 1
	c.Limits.MaxToolProcesses = 2
	c.Limits.LeaseTTLMs = 60_000
	c.Limits.HeartbeatMs = 10_000
	c.Limits.TaskTimeoutMs = 0
	c.Limits.MaxQueueDepth = 256
	c.Limits.ToolCallTimeoutMs = 600_000

	c.Security.DefaultDeny = true
	c.Security.AllowLAN = false
	c.Security.AllowRemote = false

	c.DSH.Path = ""
	c.DSH.Version = PinnedDSHVersion
	c.DSH.Home = ""
	c.DSH.Profile = "acp"
	c.DSH.Provider = "strata"
	c.DSH.APIKeyEnv = "STRATA_API_KEY"
	c.DSH.ContextWindow = 131072
	c.DSH.CollabCommand = ""
	c.DSH.AutoStart = true
	c.DSH.MaxRestarts = 3

	c.Approval.AutoMaxLevel = 1
	c.Approval.TimeoutMs = 0 // wait indefinitely for a human
	c.Approval.OnTimeout = "reject"

	c.DataDir = "data"
	c.WorkspaceDir = "workspace"
	return c
}

// Load reads path and overlays it on Default(). A missing file (or an
// empty path) returns Default() with no error. Parse errors, unknown
// keys/sections and type mismatches are errors. Load does not call
// Validate; the caller must.
func Load(path string) (*Config, error) {
	c := Default()
	if path == "" {
		return c, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return c, nil
		}
		return nil, fmt.Errorf("config: read %s: %w", path, err)
	}
	if err := c.parse(string(data)); err != nil {
		return nil, fmt.Errorf("config: %s: %w", path, err)
	}
	return c, nil
}

// setters maps "section.key" (section "" for top level) to a function
// applying a parsed value. This table is the single source of truth
// for which keys exist; anything not in it is rejected.
func (c *Config) setters() map[string]func(v value) error {
	str := func(dst *string) func(value) error {
		return func(v value) error {
			if v.kind != kindString {
				return fmt.Errorf("want string, got %s", v.kind)
			}
			*dst = v.s
			return nil
		}
	}
	num := func(dst *int) func(value) error {
		return func(v value) error {
			if v.kind != kindInt {
				return fmt.Errorf("want integer, got %s", v.kind)
			}
			*dst = int(v.i)
			return nil
		}
	}
	boolean := func(dst *bool) func(value) error {
		return func(v value) error {
			if v.kind != kindBool {
				return fmt.Errorf("want boolean, got %s", v.kind)
			}
			*dst = v.b
			return nil
		}
	}
	return map[string]func(value) error{
		".data_dir":      str(&c.DataDir),
		".workspace_dir": str(&c.WorkspaceDir),

		"model.provider":           str(&c.Model.Provider),
		"model.base_url":           str(&c.Model.BaseURL),
		"model.name":               str(&c.Model.Name),
		"model.request_timeout_ms": num(&c.Model.RequestTimeoutMs),
		"model.max_input_tokens":   num(&c.Model.MaxInputTokens),
		"model.max_output_tokens":  num(&c.Model.MaxOutputTokens),

		"ui.mode":      str(&c.UI.Mode),
		"ui.listen":    str(&c.UI.Listen),
		"ui.cf_origin": str(&c.UI.CFOrigin),

		"search.mode":         str(&c.Search.Mode),
		"search.vps_url":      str(&c.Search.VPSURL),
		"search.api_key_env":  str(&c.Search.APIKeyEnv),
		"search.username":     str(&c.Search.Username),
		"search.password_env": str(&c.Search.PasswordEnv),

		"browser.executable":          str(&c.Browser.Executable),
		"browser.headless":            boolean(&c.Browser.Headless),
		"browser.idle_timeout_ms":     num(&c.Browser.IdleTimeoutMs),
		"browser.profile_dir":         str(&c.Browser.ProfileDir),
		"browser.download_dir":        str(&c.Browser.DownloadDir),
		"browser.allow_private_hosts": str(&c.Browser.AllowPrivateHosts),
		"browser.allow_fake_ip":       boolean(&c.Browser.AllowFakeIP),
		"browser.no_sandbox":          boolean(&c.Browser.NoSandbox),
		"browser.proxy_url":           str(&c.Browser.ProxyURL),
		"browser.extra_args":          str(&c.Browser.ExtraArgs),

		"knowledge.embedding_base_url":    str(&c.Knowledge.EmbeddingBaseURL),
		"knowledge.embedding_model":       str(&c.Knowledge.EmbeddingModel),
		"knowledge.embedding_api_key_env": str(&c.Knowledge.EmbeddingAPIKeyEnv),

		"tools.allowed_programs": str(&c.Tools.AllowedPrograms),
		"tools.shell_kind":       str(&c.Tools.ShellKind),
		"tools.shell_enabled":    boolean(&c.Tools.ShellEnabled),

		"notify.enabled":            boolean(&c.Notify.Enabled),
		"notify.telegram_token_env": str(&c.Notify.TelegramTokenEnv),
		"notify.telegram_chat_id":   str(&c.Notify.TelegramChatID),
		"notify.telegram_wake":      boolean(&c.Notify.TelegramWake),

		"backup.enabled": boolean(&c.Backup.Enabled),
		"backup.dir":     str(&c.Backup.Dir),

		"watchdog.enabled":     boolean(&c.Watchdog.Enabled),
		"watchdog.interval_ms": num(&c.Watchdog.IntervalMs),
		"watchdog.heal":        boolean(&c.Watchdog.Heal),
		"search.timeout_ms":    num(&c.Search.TimeoutMs),
		"search.retries":       num(&c.Search.Retries),
		"search.max_results":   num(&c.Search.MaxResults),

		"limits.daemon_rss_hard_mb":    num(&c.Limits.DaemonRSSHardMB),
		"limits.normal_task_hard_mb":   num(&c.Limits.NormalTaskHardMB),
		"limits.max_llm_jobs":          num(&c.Limits.MaxLLMJobs),
		"limits.max_browser_instances": num(&c.Limits.MaxBrowserInstances),
		"limits.max_tool_processes":    num(&c.Limits.MaxToolProcesses),

		"dsh.path":           str(&c.DSH.Path),
		"dsh.version":        str(&c.DSH.Version),
		"dsh.home":           str(&c.DSH.Home),
		"dsh.profile":        str(&c.DSH.Profile),
		"dsh.provider":       str(&c.DSH.Provider),
		"dsh.api_key_env":    str(&c.DSH.APIKeyEnv),
		"dsh.context_window": num(&c.DSH.ContextWindow),
		"dsh.collab_command": str(&c.DSH.CollabCommand),
		"dsh.auto_start":     boolean(&c.DSH.AutoStart),
		"dsh.max_restarts":   num(&c.DSH.MaxRestarts),

		"approval.auto_max_level": num(&c.Approval.AutoMaxLevel),
		"approval.timeout_ms":     num(&c.Approval.TimeoutMs),
		"approval.on_timeout":     str(&c.Approval.OnTimeout),

		"search.local_url": str(&c.Search.LocalURL),

		"limits.lease_ttl_ms":         num(&c.Limits.LeaseTTLMs),
		"limits.heartbeat_ms":         num(&c.Limits.HeartbeatMs),
		"limits.task_timeout_ms":      num(&c.Limits.TaskTimeoutMs),
		"limits.max_queue_depth":      num(&c.Limits.MaxQueueDepth),
		"limits.tool_call_timeout_ms": num(&c.Limits.ToolCallTimeoutMs),

		"security.default_deny": boolean(&c.Security.DefaultDeny),
		"security.allow_lan":    boolean(&c.Security.AllowLAN),
		"security.allow_remote": boolean(&c.Security.AllowRemote),
	}
}

var knownSections = map[string]bool{
	"model": true, "ui": true, "search": true, "limits": true, "security": true,
	"dsh": true, "approval": true, "browser": true, "tools": true,
	"notify": true, "backup": true, "watchdog": true, "knowledge": true,
}

type valueKind string

const (
	kindString valueKind = "string"
	kindInt    valueKind = "integer"
	kindBool   valueKind = "boolean"
)

type value struct {
	kind valueKind
	s    string
	i    int64
	b    bool
}

// parse applies the TOML subset in text onto c.
func (c *Config) parse(text string) error {
	setters := c.setters()
	seen := make(map[string]int) // full key -> line first set
	section := ""
	for idx, raw := range strings.Split(text, "\n") {
		lineNo := idx + 1
		line := strings.TrimSpace(stripComment(raw))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") {
			if !strings.HasSuffix(line, "]") || len(line) < 3 {
				return fmt.Errorf("line %d: malformed section header %q", lineNo, line)
			}
			section = strings.TrimSpace(line[1 : len(line)-1])
			if !knownSections[section] {
				return fmt.Errorf("line %d: unknown section [%s]", lineNo, section)
			}
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq < 0 {
			return fmt.Errorf("line %d: expected key = value, got %q", lineNo, line)
		}
		key := strings.TrimSpace(line[:eq])
		if key == "" || strings.ContainsAny(key, " \t.[]\"'") {
			return fmt.Errorf("line %d: malformed key %q", lineNo, key)
		}
		full := section + "." + key
		set, ok := setters[full]
		if !ok {
			if section == "" {
				return fmt.Errorf("line %d: unknown top-level key %q", lineNo, key)
			}
			return fmt.Errorf("line %d: unknown key %q in section [%s]", lineNo, key, section)
		}
		if prev, dup := seen[full]; dup {
			return fmt.Errorf("line %d: duplicate key %q (first set on line %d)", lineNo, full, prev)
		}
		seen[full] = lineNo
		v, err := parseValue(strings.TrimSpace(line[eq+1:]))
		if err != nil {
			return fmt.Errorf("line %d: %s: %w", lineNo, full, err)
		}
		if err := set(v); err != nil {
			return fmt.Errorf("line %d: %s: %w", lineNo, full, err)
		}
	}
	return nil
}

// stripComment removes a trailing # comment, respecting quoted strings.
func stripComment(line string) string {
	inDouble, inSingle := false, false
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '\\':
			if inDouble {
				i++ // skip escaped char
			}
		case '"':
			if !inSingle {
				inDouble = !inDouble
			}
		case '\'':
			if !inDouble {
				inSingle = !inSingle
			}
		case '#':
			if !inDouble && !inSingle {
				return line[:i]
			}
		}
	}
	return line
}

func parseValue(s string) (value, error) {
	if s == "" {
		return value{}, fmt.Errorf("missing value")
	}
	switch {
	case s == "true":
		return value{kind: kindBool, b: true}, nil
	case s == "false":
		return value{kind: kindBool, b: false}, nil
	case strings.HasPrefix(s, `"`):
		unq, err := strconv.Unquote(s)
		if err != nil {
			return value{}, fmt.Errorf("malformed string %q", s)
		}
		return value{kind: kindString, s: unq}, nil
	case strings.HasPrefix(s, "'"):
		if len(s) < 2 || !strings.HasSuffix(s, "'") || strings.Contains(s[1:len(s)-1], "'") {
			return value{}, fmt.Errorf("malformed literal string %q", s)
		}
		return value{kind: kindString, s: s[1 : len(s)-1]}, nil
	default:
		// Integer, optionally signed, underscores allowed as in TOML.
		cleaned := strings.ReplaceAll(s, "_", "")
		n, err := strconv.ParseInt(cleaned, 10, 64)
		if err != nil {
			return value{}, fmt.Errorf("unsupported value %q (want string, integer or boolean)", s)
		}
		return value{kind: kindInt, i: n}, nil
	}
}

// Validate checks the configuration. It is fail-closed: any value
// the daemon does not understand or cannot honour safely is an
// error. Remote ui modes require an explicit https origin plus
// allow_remote; the dsh version must be the pinned verified one;
// max_llm_jobs must be exactly 1 (strict serial model access).
func (c *Config) Validate() error {
	if c == nil {
		return fmt.Errorf("config: nil config")
	}
	// --- UI / exposure ---
	switch c.UI.Mode {
	case "local":
	case "cf", "both":
		// Remote UI is fail-closed: it needs an explicit https
		// origin and allow_remote; anything less refuses to start
		// rather than pretending remote access is configured.
		if c.UI.CFOrigin == "" {
			return fmt.Errorf("config: ui.mode %q requires ui.cf_origin", c.UI.Mode)
		}
		if !c.Security.AllowRemote {
			return fmt.Errorf("config: ui.mode %q requires security.allow_remote = true", c.UI.Mode)
		}
	default:
		return fmt.Errorf("config: unknown ui.mode %q (want \"local\", \"cf\" or \"both\")", c.UI.Mode)
	}
	host, portStr, err := net.SplitHostPort(c.UI.Listen)
	if err != nil {
		return fmt.Errorf("config: ui.listen %q is not host:port: %w", c.UI.Listen, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("config: ui.listen %q has invalid port", c.UI.Listen)
	}
	if !isLoopbackHost(host) && !c.Security.AllowLAN {
		return fmt.Errorf("config: ui.listen host %q is not loopback; set security.allow_lan = true to expose on the LAN", host)
	}
	if c.UI.CFOrigin != "" {
		if err := validateOrigin(c.UI.CFOrigin); err != nil {
			return fmt.Errorf("config: ui.cf_origin: %w", err)
		}
	}
	// --- Model ---
	if c.Model.Provider == "" {
		return fmt.Errorf("config: model.provider is empty")
	}
	if err := validateHTTPURL(c.Model.BaseURL); err != nil {
		return fmt.Errorf("config: model.base_url: %w", err)
	}
	if err := checkRange("model.request_timeout_ms", c.Model.RequestTimeoutMs, 0, 86_400_000); err != nil {
		return err
	}
	if err := checkRange("model.max_input_tokens", c.Model.MaxInputTokens, 1, 1_000_000); err != nil {
		return err
	}
	if err := checkRange("model.max_output_tokens", c.Model.MaxOutputTokens, 0, 1_000_000); err != nil {
		return err
	}
	// --- Search ---
	switch c.Search.Mode {
	case "off":
	case "local":
		if err := validateHTTPURL(c.Search.LocalURL); err != nil {
			return fmt.Errorf("config: search.local_url (required when search.mode = \"local\"): %w", err)
		}
	case "vps":
		if err := validateHTTPURL(c.Search.VPSURL); err != nil {
			return fmt.Errorf("config: search.vps_url (required when search.mode = \"vps\"): %w", err)
		}
	default:
		return fmt.Errorf("config: unknown search.mode %q (want \"off\", \"local\" or \"vps\")", c.Search.Mode)
	}
	if err := checkRange("search.timeout_ms", c.Search.TimeoutMs, 1, 600_000); err != nil {
		return err
	}
	if err := checkRange("search.retries", c.Search.Retries, 0, 10); err != nil {
		return err
	}
	if err := checkRange("search.max_results", c.Search.MaxResults, 1, 100); err != nil {
		return err
	}
	// --- Limits ---
	if err := checkRange("limits.daemon_rss_hard_mb", c.Limits.DaemonRSSHardMB, 16, 65_536); err != nil {
		return err
	}
	if err := checkRange("limits.normal_task_hard_mb", c.Limits.NormalTaskHardMB, 16, 65_536); err != nil {
		return err
	}
	if err := checkRange("limits.max_llm_jobs", c.Limits.MaxLLMJobs, 1, 64); err != nil {
		return err
	}
	if err := checkRange("limits.max_browser_instances", c.Limits.MaxBrowserInstances, 0, 64); err != nil {
		return err
	}
	if err := checkRange("limits.max_tool_processes", c.Limits.MaxToolProcesses, 1, 256); err != nil {
		return err
	}
	if c.Limits.MaxLLMJobs != 1 {
		return fmt.Errorf("config: limits.max_llm_jobs must be 1 (single local model, strict serial); got %d", c.Limits.MaxLLMJobs)
	}
	if err := checkRange("limits.lease_ttl_ms", c.Limits.LeaseTTLMs, 1_000, 3_600_000); err != nil {
		return err
	}
	if err := checkRange("limits.heartbeat_ms", c.Limits.HeartbeatMs, 100, 600_000); err != nil {
		return err
	}
	if c.Limits.HeartbeatMs*2 >= c.Limits.LeaseTTLMs {
		return fmt.Errorf("config: limits.heartbeat_ms (%d) must be less than half of limits.lease_ttl_ms (%d)", c.Limits.HeartbeatMs, c.Limits.LeaseTTLMs)
	}
	if err := checkRange("limits.task_timeout_ms", c.Limits.TaskTimeoutMs, 0, 86_400_000); err != nil {
		return err
	}
	if err := checkRange("limits.max_queue_depth", c.Limits.MaxQueueDepth, 1, 100_000); err != nil {
		return err
	}
	if err := checkRange("limits.tool_call_timeout_ms", c.Limits.ToolCallTimeoutMs, 1_000, 86_400_000); err != nil {
		return err
	}
	// --- dsh ---
	if c.DSH.Version != PinnedDSHVersion {
		return fmt.Errorf("config: dsh.version %q is not the pinned verified version %q; upgrade requires the spike regression first", c.DSH.Version, PinnedDSHVersion)
	}
	if !validID(c.DSH.Profile) {
		return fmt.Errorf("config: dsh.profile %q is not a valid profile name", c.DSH.Profile)
	}
	if !validID(c.DSH.Provider) {
		return fmt.Errorf("config: dsh.provider %q is not a valid provider id", c.DSH.Provider)
	}
	if !validEnvName(c.DSH.APIKeyEnv) {
		return fmt.Errorf("config: dsh.api_key_env %q is not a valid environment variable name", c.DSH.APIKeyEnv)
	}
	if err := checkRange("dsh.context_window", c.DSH.ContextWindow, 1024, 10_000_000); err != nil {
		return err
	}
	if err := checkRange("dsh.max_restarts", c.DSH.MaxRestarts, 0, 10); err != nil {
		return err
	}
	for _, kv := range [][2]string{{"dsh.path", c.DSH.Path}, {"dsh.home", c.DSH.Home}, {"dsh.collab_command", c.DSH.CollabCommand}} {
		if strings.ContainsAny(kv[1], "\n\r\x00") {
			return fmt.Errorf("config: %s contains control characters", kv[0])
		}
	}
	// --- Approval grading ---
	if err := checkRange("approval.auto_max_level", c.Approval.AutoMaxLevel, 0, 3); err != nil {
		return err
	}
	if err := checkRange("approval.timeout_ms", c.Approval.TimeoutMs, 0, 86_400_000); err != nil {
		return err
	}
	switch c.Approval.OnTimeout {
	case "reject", "pause":
	default:
		return fmt.Errorf("config: approval.on_timeout %q unknown (want \"reject\" or \"pause\"; auto-approve on timeout is forbidden)", c.Approval.OnTimeout)
	}
	// --- Search credentials (env names only) / browser / tools / misc ---
	if c.Search.APIKeyEnv != "" && !validEnvName(c.Search.APIKeyEnv) {
		return fmt.Errorf("config: search.api_key_env %q is not a valid environment variable name", c.Search.APIKeyEnv)
	}
	if c.Search.PasswordEnv != "" && !validEnvName(c.Search.PasswordEnv) {
		return fmt.Errorf("config: search.password_env %q is not a valid environment variable name", c.Search.PasswordEnv)
	}
	if err := checkRange("browser.idle_timeout_ms", c.Browser.IdleTimeoutMs, 10_000, 3_600_000); err != nil {
		return err
	}
	switch c.Tools.ShellKind {
	case "none", "powershell", "pwsh", "wsl", "gitbash", "bash", "sh":
	default:
		return fmt.Errorf("config: tools.shell_kind %q unknown", c.Tools.ShellKind)
	}
	if c.Tools.ShellEnabled && c.Tools.ShellKind == "none" {
		return fmt.Errorf("config: tools.shell_enabled requires tools.shell_kind != \"none\"")
	}
	if c.Notify.TelegramTokenEnv != "" && !validEnvName(c.Notify.TelegramTokenEnv) {
		return fmt.Errorf("config: notify.telegram_token_env %q is not a valid environment variable name", c.Notify.TelegramTokenEnv)
	}
	if c.Notify.Enabled && c.Notify.TelegramChatID == "" {
		return fmt.Errorf("config: notify.enabled requires notify.telegram_chat_id")
	}
	if err := checkRange("watchdog.interval_ms", c.Watchdog.IntervalMs, 5_000, 3_600_000); err != nil {
		return err
	}
	// --- Knowledge embedding (both fields or neither; BM25-only
	// is the default, a half-configured endpoint must not look on) ---
	if (c.Knowledge.EmbeddingBaseURL == "") != (c.Knowledge.EmbeddingModel == "") {
		return fmt.Errorf("config: knowledge.embedding_base_url and knowledge.embedding_model must be set together (both empty = BM25 only)")
	}
	if c.Knowledge.EmbeddingBaseURL != "" {
		if err := validateHTTPURL(c.Knowledge.EmbeddingBaseURL); err != nil {
			return fmt.Errorf("config: knowledge.embedding_base_url: %w", err)
		}
	}
	if c.Knowledge.EmbeddingAPIKeyEnv != "" && !validEnvName(c.Knowledge.EmbeddingAPIKeyEnv) {
		return fmt.Errorf("config: knowledge.embedding_api_key_env %q is not a valid environment variable name", c.Knowledge.EmbeddingAPIKeyEnv)
	}
	// --- Paths ---
	if strings.TrimSpace(c.DataDir) == "" {
		return fmt.Errorf("config: data_dir is empty")
	}
	if strings.TrimSpace(c.WorkspaceDir) == "" {
		return fmt.Errorf("config: workspace_dir is empty")
	}
	return nil
}

func checkRange(name string, v, lo, hi int) error {
	if v < lo || v > hi {
		return fmt.Errorf("config: %s = %d out of range [%d, %d]", name, v, lo, hi)
	}
	return nil
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func validateHTTPURL(s string) error {
	u, err := url.Parse(s)
	if err != nil {
		return fmt.Errorf("invalid URL %q: %w", s, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("URL %q must be http or https", s)
	}
	if u.Host == "" {
		return fmt.Errorf("URL %q has no host", s)
	}
	if u.User != nil {
		return fmt.Errorf("URL %q must not embed credentials", s)
	}
	if u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		// Callers append paths (/chat/completions, /search...);
		// a query/fragment would silently corrupt the joined URL.
		return fmt.Errorf("URL %q must not contain a query or fragment", s)
	}
	return nil
}

// validateOrigin requires an https origin with no path/query/fragment,
// e.g. https://agent.example.com — the shape an Origin header carries.
func validateOrigin(s string) error {
	u, err := url.Parse(s)
	if err != nil {
		return fmt.Errorf("invalid origin %q: %w", s, err)
	}
	if u.Scheme != "https" || u.Host == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("origin %q must look like https://host[:port]", s)
	}
	return nil
}

func validID(s string) bool {
	// "." / ".." pass the charset below but escape the profile
	// root when joined into a path (dsh.profile) — reject pure
	// dot strings outright.
	if s == "" || len(s) > 64 || strings.Trim(s, ".") == "" {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}

func validEnvName(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i, r := range s {
		if r == '_' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || i > 0 && r >= '0' && r <= '9' {
			continue
		}
		return false
	}
	return true
}

// Summary returns a redacted, UI/log-safe view: the API key itself is
// never present, only whether its env var is set.
func (c *Config) Summary() map[string]any {
	return map[string]any{
		"model": map[string]any{
			"provider": c.Model.Provider, "base_url": c.Model.BaseURL,
			"name": c.Model.Name, "request_timeout_ms": c.Model.RequestTimeoutMs,
			"max_input_tokens": c.Model.MaxInputTokens, "max_output_tokens": c.Model.MaxOutputTokens,
		},
		"dsh": map[string]any{
			"path": c.DSH.Path, "version": c.DSH.Version, "home": c.DSH.Home,
			"profile": c.DSH.Profile, "provider": c.DSH.Provider,
			"api_key_env": c.DSH.APIKeyEnv, "api_key_set": os.Getenv(c.DSH.APIKeyEnv) != "",
			"context_window": c.DSH.ContextWindow, "collab_command": c.DSH.CollabCommand,
			"auto_start": c.DSH.AutoStart, "max_restarts": c.DSH.MaxRestarts,
		},
		"ui": map[string]any{"mode": c.UI.Mode, "listen": c.UI.Listen, "cf_origin": c.UI.CFOrigin},
		"search": map[string]any{"mode": c.Search.Mode, "local_url": c.Search.LocalURL, "vps_url": c.Search.VPSURL,
			"api_key_env": c.Search.APIKeyEnv, "api_key_set": c.Search.APIKeyEnv != "" && os.Getenv(c.Search.APIKeyEnv) != "",
			"username": c.Search.Username},
		"browser": map[string]any{"executable": c.Browser.Executable, "headless": c.Browser.Headless, "idle_timeout_ms": c.Browser.IdleTimeoutMs, "allow_private_hosts": c.Browser.AllowPrivateHosts, "allow_fake_ip": c.Browser.AllowFakeIP},
		"knowledge": map[string]any{"embedding_base_url": c.Knowledge.EmbeddingBaseURL, "embedding_model": c.Knowledge.EmbeddingModel,
			"embedding_api_key_env": c.Knowledge.EmbeddingAPIKeyEnv,
			"embedding_api_key_set": c.Knowledge.EmbeddingAPIKeyEnv != "" && os.Getenv(c.Knowledge.EmbeddingAPIKeyEnv) != ""},
		"tools":    map[string]any{"allowed_programs": c.Tools.AllowedPrograms, "shell_kind": c.Tools.ShellKind, "shell_enabled": c.Tools.ShellEnabled},
		"notify":   map[string]any{"enabled": c.Notify.Enabled, "telegram_chat_id_set": c.Notify.TelegramChatID != "", "telegram_wake": c.Notify.TelegramWake},
		"backup":   map[string]any{"enabled": c.Backup.Enabled, "dir": c.Backup.Dir},
		"watchdog": map[string]any{"enabled": c.Watchdog.Enabled, "interval_ms": c.Watchdog.IntervalMs, "heal": c.Watchdog.Heal},
		"approval": map[string]any{"auto_max_level": c.Approval.AutoMaxLevel, "timeout_ms": c.Approval.TimeoutMs, "on_timeout": c.Approval.OnTimeout},
		"limits": map[string]any{
			"max_llm_jobs": c.Limits.MaxLLMJobs, "lease_ttl_ms": c.Limits.LeaseTTLMs,
			"heartbeat_ms": c.Limits.HeartbeatMs, "task_timeout_ms": c.Limits.TaskTimeoutMs,
			"max_queue_depth": c.Limits.MaxQueueDepth, "tool_call_timeout_ms": c.Limits.ToolCallTimeoutMs,
			"daemon_rss_hard_mb": c.Limits.DaemonRSSHardMB, "normal_task_hard_mb": c.Limits.NormalTaskHardMB,
			"max_browser_instances": c.Limits.MaxBrowserInstances, "max_tool_processes": c.Limits.MaxToolProcesses,
		},
		"security": map[string]any{"default_deny": c.Security.DefaultDeny, "allow_lan": c.Security.AllowLAN, "allow_remote": c.Security.AllowRemote},
		"data_dir": c.DataDir, "workspace_dir": c.WorkspaceDir,
	}
}
