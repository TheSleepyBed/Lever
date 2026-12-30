package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestLoadP0Sections(t *testing.T) {
	c, err := Load(writeConfig(t, `
[dsh]
path = "/opt/dsh/bin/dsh"
version = "0.3.0-rc.5"
home = "/data/dsh-home"
profile = "acp"
provider = "strata"
api_key_env = "MY_MODEL_KEY"
context_window = 131072

[approval]
auto_max_level = 1
timeout_ms = 3600000
on_timeout = "pause"

[search]
mode = "local"
local_url = "http://127.0.0.1:8888"

[limits]
lease_ttl_ms = 60000
heartbeat_ms = 10000
task_timeout_ms = 900000
max_queue_depth = 64
tool_call_timeout_ms = 600000
`))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if c.DSH.Provider != "strata" || c.Approval.OnTimeout != "pause" || c.Search.Mode != "local" {
		t.Errorf("parsed wrong: %+v %+v %+v", c.DSH, c.Approval, c.Search)
	}
}

func TestP0ValidateFailClosed(t *testing.T) {
	cases := map[string]func(*Config){
		"dsh version drift":     func(c *Config) { c.DSH.Version = "0.4.0" },
		"dsh bad provider":      func(c *Config) { c.DSH.Provider = "a b" },
		"dsh bad env name":      func(c *Config) { c.DSH.APIKeyEnv = "1KEY=secret" },
		"approval auto-approve": func(c *Config) { c.Approval.OnTimeout = "approve" },
		"approval level 4":      func(c *Config) { c.Approval.AutoMaxLevel = 4 },
		"parallel llm jobs":     func(c *Config) { c.Limits.MaxLLMJobs = 2 },
		"heartbeat too slow":    func(c *Config) { c.Limits.HeartbeatMs = c.Limits.LeaseTTLMs },
		"search local bad url":  func(c *Config) { c.Search.Mode = "local"; c.Search.LocalURL = "ftp://x" },
	}
	for name, fn := range cases {
		c := Default()
		fn(c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: should fail closed", name)
		}
	}
	if _, err := Load(writeConfig(t, "[dsh]\nunknown_key = 1\n")); err == nil {
		t.Error("unknown dsh key should fail closed")
	}
	if _, err := Load(writeConfig(t, "[nope]\nx = 1\n")); err == nil {
		t.Error("unknown section should fail closed")
	}
}

func TestSummaryRedactsKey(t *testing.T) {
	t.Setenv("STRATA_API_KEY", "super-secret-value")
	raw, _ := json.Marshal(Default().Summary())
	if strings.Contains(string(raw), "super-secret-value") {
		t.Fatal("summary leaked the API key")
	}
	if !strings.Contains(string(raw), `"api_key_set":true`) {
		t.Errorf("summary should report api_key_set: %s", raw)
	}
}
