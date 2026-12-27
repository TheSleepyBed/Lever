package browser

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// Settings is the settings-page-editable slice of the navigation
// policy. Persisted to dataDir/browser-settings.json (0600) and
// hot-applied to the running Manager; config.toml provides the seed
// used until the user first saves from the UI (same pattern as
// model settings).
type Settings struct {
	AllowPrivateHosts []string `json:"allow_private_hosts"`
	AllowFakeIP       bool     `json:"allow_fake_ip"`
	// ExecutablePath: explicit Edge/Chromium path from the settings
	// page; empty = auto-detect. Lets users fix browser_not_found
	// without editing config.toml.
	ExecutablePath string `json:"executable_path,omitempty"`
}

// SettingsFileName is the persisted browser-settings file.
const SettingsFileName = "browser-settings.json"

// Validate normalises and checks the settings.
func (s *Settings) Validate() error {
	hosts, err := ParseAllowPrivateHosts(strings.Join(s.AllowPrivateHosts, ","))
	if err != nil {
		return err
	}
	s.AllowPrivateHosts = hosts
	s.ExecutablePath = strings.TrimSpace(s.ExecutablePath)
	return nil
}

// LoadSettings reads persisted settings from dataDir. A missing file
// returns the seed with persisted=false.
func LoadSettings(dataDir string, seed Settings) (Settings, bool, error) {
	raw, err := os.ReadFile(filepath.Join(dataDir, SettingsFileName))
	if err != nil {
		if os.IsNotExist(err) {
			return seed, false, nil
		}
		return seed, false, err
	}
	var s Settings
	if err := json.Unmarshal(raw, &s); err != nil {
		return seed, false, err
	}
	if err := s.Validate(); err != nil {
		return seed, false, err
	}
	return s, true, nil
}

// SaveSettings persists settings atomically (tmp + rename, 0600).
func SaveSettings(dataDir string, s Settings) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dataDir, SettingsFileName+".tmp")
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	dst := filepath.Join(dataDir, SettingsFileName)
	if err := os.Rename(tmp, dst); err != nil {
		// Windows rename-over-existing can fail; fall back to write.
		if werr := os.WriteFile(dst, raw, 0o600); werr != nil {
			return werr
		}
		_ = os.Remove(tmp)
	}
	_ = os.Chmod(dst, 0o600)
	return nil
}
