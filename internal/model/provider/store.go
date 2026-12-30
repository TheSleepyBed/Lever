package provider

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"lever/internal/infrastructure/jsonstore"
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
	var s Settings
	if err := jsonstore.Read(filepath.Join(dataDir, SettingsFileName), &s); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fallback, false, nil
		}
		var de *jsonstore.DecodeError
		if errors.As(err, &de) {
			return fallback, false, fmt.Errorf("provider: parse %s: %w", SettingsFileName, de.Err)
		}
		return fallback, false, fmt.Errorf("provider: read settings: %w", err)
	}
	s.Normalize()
	if err := s.Validate(); err != nil {
		return fallback, false, fmt.Errorf("provider: saved settings invalid: %w", err)
	}
	return s, true, nil
}

// SaveSettings atomically persists settings (jsonstore: tmp
// file + fsync + rename) with 0600 permissions so a crash
// mid-write cannot truncate the key.
func SaveSettings(dataDir string, s Settings) error {
	s.Normalize()
	if err := s.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	if err := jsonstore.Write(filepath.Join(dataDir, SettingsFileName), s, jsonstore.IndentedNewline); err != nil {
		return fmt.Errorf("provider: write settings: %w", err)
	}
	return nil
}
