package config

import "testing"

// R04-25: profile "..", URL query/fragment, listen port 0.
func TestValidateRejectsDotProfileQueryURLAndPortZero(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
	}{
		{"profile dotdot", func(c *Config) { c.DSH.Profile = ".." }},
		{"profile dot", func(c *Config) { c.DSH.Profile = "." }},
		{"model url query", func(c *Config) { c.Model.BaseURL = "http://127.0.0.1:8080/v1?key=1" }},
		{"model url fragment", func(c *Config) { c.Model.BaseURL = "http://127.0.0.1:8080/v1#x" }},
		{"listen port zero", func(c *Config) { c.UI.Listen = "127.0.0.1:0" }},
	}
	for _, tc := range cases {
		c := Default()
		tc.mutate(c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: Validate accepted invalid config", tc.name)
		}
	}
	if err := Default().Validate(); err != nil {
		t.Fatalf("default config must stay valid: %v", err)
	}
}
