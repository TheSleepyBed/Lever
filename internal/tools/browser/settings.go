package browser

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"lever/internal/infrastructure/errcode"
	"lever/internal/infrastructure/jsonstore"
)

// Settings is the settings-page-editable slice of the navigation
// policy. Since the settings unification (A1) it persists to
// config.toml [browser] and hot-applies to the running Manager;
// LoadSettings/SaveSettings below remain only so startup
// migration can read the legacy browser-settings.json once.
type Settings struct {
	AllowPrivateHosts []string `json:"allow_private_hosts"`
	AllowFakeIP       bool     `json:"allow_fake_ip"`
	// ExecutablePath: explicit Edge/Chromium path from the settings
	// page; empty = auto-detect. Lets users fix browser_not_found
	// without editing config.toml.
	ExecutablePath string `json:"executable_path,omitempty"`
	// Kernel: auto|edge|chrome|chromium (config browser.kernel).
	Kernel string `json:"kernel,omitempty"`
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
	s.Kernel = strings.TrimSpace(s.Kernel)
	switch s.Kernel {
	case "", KernelAuto, KernelEdge, KernelChrome, KernelChromium:
	default:
		return &Error{Code: errcode.BrowserNotFound,
			Message: "browser.kernel 只支持 auto/edge/chrome/chromium，收到 " + s.Kernel}
	}
	return nil
}

// LoadSettings reads persisted settings from dataDir. A missing file
// returns the seed with persisted=false.
func LoadSettings(dataDir string, seed Settings) (Settings, bool, error) {
	var s Settings
	if err := jsonstore.Read(filepath.Join(dataDir, SettingsFileName), &s); err != nil {
		if os.IsNotExist(err) {
			return seed, false, nil
		}
		var de *jsonstore.DecodeError
		if errors.As(err, &de) {
			return seed, false, de.Err
		}
		return seed, false, err
	}
	if err := s.Validate(); err != nil {
		return seed, false, err
	}
	return s, true, nil
}

// SaveSettings persists settings atomically (jsonstore: tmp +
// fsync + rename, 0600).
func SaveSettings(dataDir string, s Settings) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	return jsonstore.Write(filepath.Join(dataDir, SettingsFileName), s, jsonstore.Indented)
}
