package daemon

import (
	"lever/internal/infrastructure/env"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// DSHImportedConfig is model config read from an existing dsh
// profile (cordis.patch.yml / cordis.yml). API key value is never
// read from file — only the env var name (apiKeyEnv).
type DSHImportedConfig struct {
	Found         bool   `json:"found"`
	SourcePath    string `json:"source_path,omitempty"`
	Provider      string `json:"provider,omitempty"`
	BaseURL       string `json:"base_url,omitempty"`
	Model         string `json:"model,omitempty"`
	APIKeyEnv     string `json:"api_key_env,omitempty"`
	ContextWindow int    `json:"context_window,omitempty"`
	Vision        bool   `json:"vision"`
}

// DSHCandidateHomes: explicit config home, DSH_HOME env, user's
// own ~/.dsh (where a hand-installed dsh keeps profiles).
func DSHCandidateHomes(cfgHome string) []string {
	var homes []string
	seen := map[string]bool{}
	add := func(p string) {
		if p == "" {
			return
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if !seen[p] {
			seen[p] = true
			homes = append(homes, p)
		}
	}
	add(cfgHome)
	add(env.Get(env.DSHHome))
	if home, err := os.UserHomeDir(); err == nil {
		add(filepath.Join(home, ".dsh"))
	}
	return homes
}

// ReadDSHProfileConfig scans profiles/*/cordis*.yml in candidate
// homes, preferring a profile whose provider block has baseURL.
// Lever's own generated patch also matches — that is fine, it
// round-trips the same values and reports no conflict.
func ReadDSHProfileConfig(cfgHome string) DSHImportedConfig {
	var best DSHImportedConfig
	for _, home := range DSHCandidateHomes(cfgHome) {
		profiles, _ := filepath.Glob(filepath.Join(home, "profiles", "*"))
		sort.Strings(profiles)
		// Also allow cordis files directly under home.
		profiles = append(profiles, home)
		for _, prof := range profiles {
			files, _ := filepath.Glob(filepath.Join(prof, "cordis*.yml"))
			sort.Strings(files)
			for _, f := range files {
				raw, err := os.ReadFile(f)
				if err != nil {
					continue
				}
				cfg := ParseDSHProfileYAML(string(raw))
				if cfg.BaseURL == "" && cfg.Model == "" {
					continue
				}
				cfg.Found = true
				cfg.SourcePath = f
				if cfg.BaseURL != "" && cfg.Model != "" {
					return cfg
				}
				if !best.Found {
					best = cfg
				}
			}
		}
	}
	return best
}

var (
	reBaseURL  = regexp.MustCompile(`(?m)^\s*baseURL:\s*['"]?([^'"\n]+?)['"]?\s*$`)
	reAPIKey   = regexp.MustCompile(`(?m)^\s*apiKeyEnv:\s*['"]?([^'"\n]+?)['"]?\s*$`)
	reProvider = regexp.MustCompile(`(?m)^\s*provider:\s*['"]?([^'"\n]+?)['"]?\s*$`)
	reCtx      = regexp.MustCompile(`(?m)^\s*contextWindow:\s*(\d+)`)
	reModelID  = regexp.MustCompile(`(?m)^\s*-\s*id:\s*['"]?([^'"\n]+?)['"]?\s*$`)
	reDefModel = regexp.MustCompile(`(?ms)agent-default-model.*?^\s*model:\s*['"]?([^'"\n]+?)['"]?\s*$`)
)

// ParseDSHProfileYAML extracts model fields without a YAML dep:
// the generated/hand-written patch shape is line-oriented.
func ParseDSHProfileYAML(text string) DSHImportedConfig {
	var c DSHImportedConfig
	if m := reBaseURL.FindStringSubmatch(text); m != nil {
		c.BaseURL = strings.TrimSpace(m[1])
	}
	if m := reAPIKey.FindStringSubmatch(text); m != nil {
		c.APIKeyEnv = strings.TrimSpace(m[1])
	}
	if m := reProvider.FindStringSubmatch(text); m != nil {
		c.Provider = strings.TrimSpace(m[1])
	}
	if m := reCtx.FindStringSubmatch(text); m != nil {
		c.ContextWindow, _ = strconv.Atoi(m[1])
	}
	if m := reDefModel.FindStringSubmatch(text); m != nil {
		c.Model = strings.TrimSpace(m[1])
	} else if idx := strings.Index(text, "models:"); idx >= 0 {
		if m := reModelID.FindStringSubmatch(text[idx:]); m != nil {
			c.Model = strings.TrimSpace(m[1])
		}
	}
	// Vision declared via pi-ai model input modalities.
	c.Vision = strings.Contains(text, "image") &&
		(strings.Contains(text, "input:") || strings.Contains(text, "modalit"))
	return c
}
