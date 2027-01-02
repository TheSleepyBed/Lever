package settings

// One-time migration of the legacy settings stores into the
// unified truth (A1): model-settings.json, browser-settings
// .json, permissions.json and dsh-settings.json are folded into
// config.toml (+ secrets.json for the model key) at startup,
// then deleted — no double-write remains. Legacy values win
// over the config seed, matching the old "persisted UI settings
// override config.toml" semantics, so nothing the user set in
// the UI is lost. A failed write leaves the legacy files in
// place and returns an error (startup must not silently drop
// settings).

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// EncodeWhitelist encodes permission rules for
// config permissions.whitelist ("action|path" entries, ';'
// separated, each part URL-escaped so paths may contain the
// separators). policy/policy decodes the same format.
func EncodeWhitelist(rules [][2]string) string {
	parts := make([]string, 0, len(rules))
	for _, r := range rules {
		parts = append(parts, url.QueryEscape(r[0])+"|"+url.QueryEscape(r[1]))
	}
	return strings.Join(parts, ";")
}

type legacyModel struct {
	BaseURL          string  `json:"base_url"`
	Model            string  `json:"model"`
	APIKey           string  `json:"api_key"`
	Temperature      float64 `json:"temperature"`
	MaxInputTokens   int     `json:"max_input_tokens"`
	MaxOutputTokens  int     `json:"max_output_tokens"`
	RequestTimeoutMs int     `json:"request_timeout_ms"`
}

type legacyBrowser struct {
	AllowPrivateHosts []string `json:"allow_private_hosts"`
	AllowFakeIP       bool     `json:"allow_fake_ip"`
	ExecutablePath    string   `json:"executable_path"`
	Kernel            string   `json:"kernel"`
}

type legacyPermissions struct {
	Mode      string `json:"mode"`
	Whitelist []struct {
		Action string `json:"action"`
		Path   string `json:"path"`
	} `json:"whitelist"`
}

type legacyDSH struct {
	AutoStart *bool  `json:"auto_start"`
	Declined  bool   `json:"declined_download"`
	Path      string `json:"path"`
}

func readLegacy(dataDir, name string, out any) (bool, error) {
	raw, err := os.ReadFile(filepath.Join(dataDir, name))
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return true, fmt.Errorf("迁移 %s 失败（文件损坏，未删除，请人工处理）: %w", name, err)
	}
	return true, nil
}

// MigrateLegacy folds legacy settings files in dataDir into
// config.toml/secrets via the service's stores and deletes
// them. Returns the names migrated. No-op when none exist or
// stores are unwired (partial assemblies).
func (s *Service) MigrateLegacy(dataDir string) ([]string, error) {
	if s.Config == nil {
		return nil, nil
	}
	updates := map[string]any{}
	secretWrites := map[string]string{}
	var files []string

	var model legacyModel
	if ok, err := readLegacy(dataDir, "model-settings.json", &model); err != nil {
		return nil, err
	} else if ok {
		files = append(files, "model-settings.json")
		if model.BaseURL != "" {
			updates["model.base_url"] = model.BaseURL
		}
		if model.Model != "" {
			updates["model.name"] = model.Model
		}
		updates["model.temperature"] = model.Temperature
		if model.MaxInputTokens > 0 {
			updates["model.max_input_tokens"] = model.MaxInputTokens
		}
		updates["model.max_output_tokens"] = model.MaxOutputTokens
		updates["model.request_timeout_ms"] = model.RequestTimeoutMs
		if model.APIKey != "" {
			secretWrites["model_api_key"] = model.APIKey
		}
	}

	var br legacyBrowser
	if ok, err := readLegacy(dataDir, "browser-settings.json", &br); err != nil {
		return nil, err
	} else if ok {
		files = append(files, "browser-settings.json")
		updates["browser.allow_private_hosts"] = strings.Join(br.AllowPrivateHosts, ", ")
		updates["browser.allow_fake_ip"] = br.AllowFakeIP
		if br.ExecutablePath != "" {
			updates["browser.executable"] = br.ExecutablePath
		}
		if br.Kernel != "" {
			updates["browser.kernel"] = br.Kernel
		}
	}

	var perms legacyPermissions
	if ok, err := readLegacy(dataDir, "permissions.json", &perms); err != nil {
		return nil, err
	} else if ok {
		files = append(files, "permissions.json")
		switch perms.Mode {
		case "readonly", "approval", "full":
			updates["permissions.mode"] = perms.Mode
		}
		rules := make([][2]string, 0, len(perms.Whitelist))
		for _, r := range perms.Whitelist {
			rules = append(rules, [2]string{r.Action, r.Path})
		}
		updates["permissions.whitelist"] = EncodeWhitelist(rules)
	}

	var dsh legacyDSH
	if ok, err := readLegacy(dataDir, "dsh-settings.json", &dsh); err != nil {
		return nil, err
	} else if ok {
		files = append(files, "dsh-settings.json")
		if dsh.AutoStart != nil {
			updates["dsh.auto_start"] = *dsh.AutoStart
		}
		updates["dsh.declined_download"] = dsh.Declined
		if dsh.Path != "" {
			updates["dsh.path"] = dsh.Path
		}
	}

	if len(files) == 0 {
		return nil, nil
	}
	if len(updates) > 0 {
		if _, err := s.Config.UpdateValues(updates); err != nil {
			return nil, fmt.Errorf("迁移旧设置到 config.toml 失败（旧文件保留）: %w", err)
		}
	}
	if len(secretWrites) > 0 {
		if s.Secrets == nil {
			return nil, fmt.Errorf("迁移模型密钥失败：密钥存储未就绪（旧文件保留）")
		}
		if err := s.Secrets.Set(secretWrites); err != nil {
			return nil, fmt.Errorf("迁移模型密钥到 secrets.json 失败（旧文件保留）: %w", err)
		}
	}
	for _, name := range files {
		if err := os.Remove(filepath.Join(dataDir, name)); err != nil && !os.IsNotExist(err) {
			return files, fmt.Errorf("旧设置已迁移但删除 %s 失败: %w", name, err)
		}
	}
	s.logInfo("legacy_settings_migrated", "files", strings.Join(files, ","))
	return files, nil
}
