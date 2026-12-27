package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// SettingsFileName is the persisted model-settings file inside the
// data directory. It contains the API key, so it is written 0600
// (owner-only on Linux; on Windows it inherits the data directory ACL,
// which setup creates for the current user — keep that directory
// private). It is never included in diagnostics or logs.
const SettingsFileName = "model-settings.json"

// LoadSettings reads persisted settings from dataDir. A missing file
// returns (fallback, false, nil): the caller uses config.toml values.
// A corrupt file is an error (fail-closed, never silently reset a
// key the user typed).
func LoadSettings(dataDir string, fallback Settings) (Settings, bool, error) {
	raw, err := os.ReadFile(filepath.Join(dataDir, SettingsFileName))
	if errors.Is(err, os.ErrNotExist) {
		return fallback, false, nil
	}
	if err != nil {
		return fallback, false, fmt.Errorf("provider: read settings: %w", err)
	}
	var s Settings
	if err := json.Unmarshal(raw, &s); err != nil {
		return fallback, false, fmt.Errorf("provider: parse %s: %w", SettingsFileName, err)
	}
	s.Normalize()
	if err := s.Validate(); err != nil {
		return fallback, false, fmt.Errorf("provider: saved settings invalid: %w", err)
	}
	return s, true, nil
}

// SaveSettings atomically persists settings (tmp file + rename) with
// 0600 permissions so a crash mid-write cannot truncate the key.
func SaveSettings(dataDir string, s Settings) error {
	s.Normalize()
	if err := s.Validate(); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	tmp := filepath.Join(dataDir, SettingsFileName+".tmp")
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return fmt.Errorf("provider: write settings: %w", err)
	}
	// WriteFile honours umask only on creation; force 0600 regardless.
	_ = os.Chmod(tmp, 0o600)
	dst := filepath.Join(dataDir, SettingsFileName)
	if err := os.Rename(tmp, dst); err != nil {
		// Windows: rename over an existing file can fail; fall back to
		// direct write (still 0600) rather than losing the setting.
		if werr := os.WriteFile(dst, append(raw, '\n'), 0o600); werr != nil {
			return fmt.Errorf("provider: save settings: %w", werr)
		}
		_ = os.Chmod(dst, 0o600)
		_ = os.Remove(tmp)
	}
	return nil
}
