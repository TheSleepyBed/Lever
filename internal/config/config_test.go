package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDefaultValid(t *testing.T) {
	c := Default()
	if c.UI.Mode != "local" || c.UI.Listen != "127.0.0.1:8787" || c.Search.Mode != "off" {
		t.Errorf("contract defaults wrong: ui=%+v search=%+v", c.UI, c.Search)
	}
	if !c.Security.DefaultDeny || c.Security.AllowLAN || c.Security.AllowRemote {
		t.Errorf("security defaults must be default-deny, no LAN/remote: %+v", c.Security)
	}
	if err := c.Validate(); err != nil {
		t.Errorf("Default must validate: %v", err)
	}
}

func TestLoadMissingFileReturnsDefault(t *testing.T) {
	for _, path := range []string{"", filepath.Join(t.TempDir(), "nope.toml")} {
		c, err := Load(path)
		if err != nil {
			t.Fatalf("Load(%q): %v", path, err)
		}
		if c.UI.Listen != "127.0.0.1:8787" {
			t.Errorf("Load(%q) did not return defaults", path)
		}
	}
}

func TestLoadFullFile(t *testing.T) {
	path := writeConfig(t, `
# comment line
data_dir = "/tmp/agent-data"   # trailing comment
workspace_dir = 'C:\ws # not a comment'

[model]
provider = "openai-compatible"
base_url = "http://127.0.0.1:11434/v1"
name = "qwen3-8b"
request_timeout_ms = 60_000
max_input_tokens = 4096
max_output_tokens = 2000

[ui]
mode = "local"
listen = "127.0.0.1:9999"

[search]
mode = "vps"
vps_url = "https://search.example.com/query"
timeout_ms = 5000
retries = 2
max_results = 5

[limits]
daemon_rss_hard_mb = 150
normal_task_hard_mb = 256
max_llm_jobs = 1
max_browser_instances = 0
max_tool_processes = 4

[security]
default_deny = true
allow_lan = false
allow_remote = false
`)
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.DataDir != "/tmp/agent-data" || c.WorkspaceDir != `C:\ws # not a comment` {
		t.Errorf("top-level parse wrong: %q %q", c.DataDir, c.WorkspaceDir)
	}
	if c.Model.Name != "qwen3-8b" || c.Model.RequestTimeoutMs != 60000 || c.Model.MaxInputTokens != 4096 {
		t.Errorf("model parse wrong: %+v", c.Model)
	}
	if c.UI.Listen != "127.0.0.1:9999" || c.Search.Mode != "vps" || c.Search.Retries != 2 {
		t.Errorf("ui/search parse wrong: %+v %+v", c.UI, c.Search)
	}
	if c.Limits.MaxToolProcesses != 4 || c.Limits.MaxBrowserInstances != 0 {
		t.Errorf("limits parse wrong: %+v", c.Limits)
	}
	if err := c.Validate(); err != nil {
		t.Errorf("full valid config must validate: %v", err)
	}
}

func TestLoadRejectsBadFiles(t *testing.T) {
	cases := map[string]string{
		"unknown key":       "[ui]\nlisten_addr = \"127.0.0.1:1\"\n",
		"unknown section":   "[telemetry]\nenabled = true\n",
		"unknown top key":   "password = \"x\"\n",
		"duplicate key":     "[ui]\nmode = \"local\"\nmode = \"local\"\n",
		"type mismatch":     "[security]\nallow_lan = \"yes\"\n",
		"int as string":     "[limits]\nmax_llm_jobs = \"1\"\n",
		"malformed line":    "[ui]\nmode \"local\"\n",
		"unterminated str":  "[ui]\nmode = \"local\n",
		"float unsupported": "[limits]\nmax_llm_jobs = 1.5\n",
		"array unsupported": "[ui]\nmode = [\"local\"]\n",
		"bare word":         "[ui]\nmode = local\n",
		"section malformed": "[ui\nmode = \"local\"\n",
		"key in wrong sect": "[model]\nlisten = \"127.0.0.1:1\"\n",
		"missing value":     "[ui]\nmode =\n",
		"security typo":     "[security]\nallow_remote_access = true\n",
	}
	for name, text := range cases {
		if _, err := Load(writeConfig(t, text)); err == nil {
			t.Errorf("%s: Load should fail closed, got nil error", name)
		}
	}
}

func TestValidateFailClosed(t *testing.T) {
	mutate := func(fn func(*Config)) *Config {
		c := Default()
		fn(c)
		return c
	}
	cases := map[string]*Config{
		"cf mode": mutate(func(c *Config) { c.UI.Mode = "cf" }),
		"cf without remote": mutate(func(c *Config) {
			c.UI.Mode = "cf"
			c.UI.CFOrigin = "https://a.example.com"
		}),
		"both without origin": mutate(func(c *Config) {
			c.UI.Mode = "both"
			c.Security.AllowRemote = true
		}),
		"unknown ui mode":     mutate(func(c *Config) { c.UI.Mode = "public" }),
		"lan listen no allow": mutate(func(c *Config) { c.UI.Listen = "0.0.0.0:8787" }),
		"lan ip no allow":     mutate(func(c *Config) { c.UI.Listen = "192.168.1.5:8787" }),
		"bad listen":          mutate(func(c *Config) { c.UI.Listen = "8787" }),
		"bad port":            mutate(func(c *Config) { c.UI.Listen = "127.0.0.1:99999" }),
		"cf origin http":      mutate(func(c *Config) { c.UI.CFOrigin = "http://a.example.com" }),
		"cf origin with path": mutate(func(c *Config) { c.UI.CFOrigin = "https://a.example.com/x" }),
		"model url creds":     mutate(func(c *Config) { c.Model.BaseURL = "http://user:pass@127.0.0.1:8080/v1" }),
		"model url scheme":    mutate(func(c *Config) { c.Model.BaseURL = "ftp://127.0.0.1" }),
		"negative timeout":    mutate(func(c *Config) { c.Model.RequestTimeoutMs = -1 }),
		"negative tokens":     mutate(func(c *Config) { c.Model.MaxOutputTokens = -1 }),
		"search vps no url":   mutate(func(c *Config) { c.Search.Mode = "vps" }),
		"search unknown mode": mutate(func(c *Config) { c.Search.Mode = "bing" }),
		"zero llm jobs":       mutate(func(c *Config) { c.Limits.MaxLLMJobs = 0 }),
		"rss hard too small":  mutate(func(c *Config) { c.Limits.DaemonRSSHardMB = 1 }),
		"empty data dir":      mutate(func(c *Config) { c.DataDir = " " }),
		"empty workspace dir": mutate(func(c *Config) { c.WorkspaceDir = "" }),
	}
	for name, c := range cases {
		if err := c.Validate(); err == nil {
			t.Errorf("%s: Validate should fail closed", name)
		}
	}
	// cf/both with origin + allow_remote validate (P4 remote shape).
	for _, mode := range []string{"cf", "both"} {
		cf := mutate(func(c *Config) {
			c.UI.Mode = mode
			c.Security.AllowRemote = true
			c.UI.CFOrigin = "https://a.example.com"
		})
		if err := cf.Validate(); err != nil {
			t.Errorf("ui.mode=%s with origin+allow_remote should validate: %v", mode, err)
		}
	}
	_ = strings.Contains
	// Explicit LAN opt-in is honoured.
	lan := mutate(func(c *Config) { c.UI.Listen = "0.0.0.0:8787"; c.Security.AllowLAN = true })
	if err := lan.Validate(); err != nil {
		t.Errorf("allow_lan + 0.0.0.0 should validate: %v", err)
	}
	var nilCfg *Config
	if err := nilCfg.Validate(); err == nil {
		t.Error("nil config should not validate")
	}
}
