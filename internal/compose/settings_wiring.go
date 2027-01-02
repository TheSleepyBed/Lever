package compose

// Settings-unification wiring (A1): adapts infrastructure/config
// to the consumer-side interfaces app/settings + app/browser
// declare, resolves secrets (stored value wins over env), and
// hot-applies config changes that do not need a restart
// (browser next-launch/navigation, search client rebuild,
// Telegram senders, dsh auto-start, approval timeout). Compose
// only assembles; validation/business rules stay in config/app.

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	appsettings "lever/internal/app/settings"
	"lever/internal/infrastructure/config"
	"lever/internal/infrastructure/env"
	"lever/internal/infrastructure/secrets"
	"lever/internal/observability/notify"
	"lever/internal/tools/browser"
	"lever/internal/tools/search"
)

// SettingsConfigStore adapts one config.toml file to
// app/settings.ConfigStore (and app/browser.ConfigUpdater).
type SettingsConfigStore struct{ Path string }

func (s SettingsConfigStore) ConfigPath() string { return s.Path }

func (s SettingsConfigStore) LoadValues() (map[string]any, []appsettings.FieldMeta, error) {
	c, err := config.FileStore{Path: s.Path}.Load()
	if err != nil {
		return nil, nil, err
	}
	fields := config.Fields()
	metas := make([]appsettings.FieldMeta, len(fields))
	for i, f := range fields {
		metas[i] = appsettings.FieldMeta{
			Key: f.Key, Section: f.Section, Name: f.Name,
			Type: f.Type, Options: f.Options,
		}
	}
	return c.Values(), metas, nil
}

func (s SettingsConfigStore) UpdateValues(updates map[string]any) (map[string]any, error) {
	c, err := config.UpdateFile(s.Path, updates)
	if err != nil {
		return nil, err
	}
	return c.Values(), nil
}

// configPathFor resolves the settings write target: the file
// Load read, or <dataDir>/config.toml for partial assemblies
// built from Default() (tests) so the settings page still has
// one truth to write.
func configPathFor(cfg *config.Config, dataDir string) string {
	if cfg != nil && cfg.SourcePath != "" {
		return cfg.SourcePath
	}
	return filepath.Join(dataDir, "config.toml")
}

// resolveSecret returns stored-secret-first, env-fallback.
// The value must never be logged.
func resolveSecret(store *secrets.Store, name, envName string) string {
	if store != nil {
		if v, set, err := store.Get(name); err == nil && set {
			return v
		}
	}
	if envName != "" {
		return env.Get(envName)
	}
	return ""
}

// buildSearchClient constructs the SearXNG client from config
// values + resolved secrets; nil when mode=off or invalid
// (logged by caller, fail-closed as before).
func buildSearchClient(values map[string]any, store *secrets.Store) (*search.Client, error) {
	mode := strOf(values, "search.mode")
	if mode == "" || mode == search.ModeOff {
		return nil, nil
	}
	base := strOf(values, "search.local_url")
	if mode == search.ModeVPS {
		base = strOf(values, "search.vps_url")
	}
	return search.New(search.Config{
		Mode: mode, BaseURL: base,
		APIKey:     resolveSecret(store, "search_api_key", strOf(values, "search.api_key_env")),
		Username:   strOf(values, "search.username"),
		Password:   resolveSecret(store, "search_password", strOf(values, "search.password_env")),
		Timeout:    time.Duration(intOf(values, "search.timeout_ms")) * time.Millisecond,
		Retries:    intOf(values, "search.retries"),
		MaxResults: intOf(values, "search.max_results"),
	})
}

// telegramSenders builds the notify sender set from values.
func telegramSenders(values map[string]any, store *secrets.Store) []notify.Sender {
	if enabled, _ := values["notify.enabled"].(bool); !enabled {
		return nil
	}
	token := resolveSecret(store, "telegram_token", strOf(values, "notify.telegram_token_env"))
	chatID := strOf(values, "notify.telegram_chat_id")
	if token == "" || chatID == "" {
		return nil
	}
	return []notify.Sender{&notify.Telegram{Token: token, ChatID: chatID}}
}

// onConfigChanged is the app/settings hot-apply hook.
func (a *App) onConfigChanged(store *secrets.Store) func(map[string]any, []string, []string) {
	return func(values map[string]any, changed, secretChanged []string) {
		// Keep the in-memory cfg copy in step for restart-only
		// readers (diagnostics/summary) without pretending the
		// running subsystems re-read it.
		if a.cfg != nil {
			for _, k := range changed {
				_ = a.cfg.SetValue(k, values[k])
			}
		}
		if a.browser != nil && contains(changed, "browser.enabled") {
			// Module switch: immediate. Disabling stops the
			// browser and unregisters browser_* tools; enabling
			// re-arms entry points (browser starts on demand).
			if err := a.browser.SetEnabled(context.Background(), boolOf(values, "browser.enabled")); err != nil {
				a.log.Warn("browser_module_switch_failed", "err", err.Error())
			}
		}
		if a.browser != nil && hasPrefix(changed, "browser.") {
			hosts, err := browser.ParseAllowPrivateHosts(strOf(values, "browser.allow_private_hosts"))
			if err != nil {
				a.log.Warn("browser_allow_private_hosts_invalid", "err", err.Error())
				hosts = nil
			}
			a.browser.SetBrowserSettings(browser.Settings{
				AllowPrivateHosts: hosts,
				AllowFakeIP:       boolOf(values, "browser.allow_fake_ip"),
				ExecutablePath:    strOf(values, "browser.executable"),
				Kernel:            strOf(values, "browser.kernel"),
			})
			var extra []string
			for _, arg := range strings.Split(strOf(values, "browser.extra_args"), ";") {
				if arg = strings.TrimSpace(arg); arg != "" {
					extra = append(extra, arg)
				}
			}
			downloadDir := strOf(values, "browser.download_dir")
			if downloadDir == "" {
				downloadDir = filepath.Join(a.workspace, "downloads")
			}
			if abs, err := filepath.Abs(downloadDir); err == nil {
				downloadDir = abs
			}
			a.browser.ApplyNextLaunch(
				boolOf(values, "browser.headless"), boolOf(values, "browser.no_sandbox"),
				strOf(values, "browser.proxy_url"), extra,
				time.Duration(intOf(values, "browser.idle_timeout_ms"))*time.Millisecond,
				downloadDir, strOf(values, "browser.runtime"), strOf(values, "browser.node_path"))
			// Fetch shares the browser network settings; keep it
			// in step on the same hot-apply.
			if a.fetch != nil {
				a.fetch.UpdateNetworkPolicy(hosts,
					boolOf(values, "browser.allow_fake_ip"),
					strOf(values, "browser.proxy_url"))
			}
		}
		if hasPrefix(changed, "search.") || contains(secretChanged, "search_api_key", "search_password") {
			sc, err := buildSearchClient(values, store)
			if err != nil {
				a.log.Warn("search_rebuild_failed", "err", err.Error())
				a.search = nil
			} else {
				a.search = sc
			}
		}
		if a.notify != nil && (hasPrefix(changed, "notify.") || contains(secretChanged, "telegram_token")) {
			a.notify.SetSenders(telegramSenders(values, store)...)
		}
		if a.approvals != nil && contains(changed, "approval.timeout_ms") {
			if ms := intOf(values, "approval.timeout_ms"); ms > 0 {
				a.approvals.DefaultTimeout = time.Duration(ms) * time.Millisecond
			} else {
				a.approvals.DefaultTimeout = 0
			}
		}
		if contains(changed, "dsh.auto_start") && a.core != nil && a.core.DSH != nil {
			on := boolOf(values, "dsh.auto_start")
			go func() {
				if err := a.core.DSH.SetAutoStart(context.Background(), on); err != nil {
					a.log.Warn("dsh_auto_start_apply_failed", "err", err.Error())
				}
			}()
		}
	}
}

func hasPrefix(keys []string, prefix string) bool {
	for _, k := range keys {
		if strings.HasPrefix(k, prefix) {
			return true
		}
	}
	return false
}

func contains(keys []string, wants ...string) bool {
	for _, k := range keys {
		for _, w := range wants {
			if k == w {
				return true
			}
		}
	}
	return false
}

func strOf(values map[string]any, key string) string {
	v, _ := values[key].(string)
	return v
}

func boolOf(values map[string]any, key string) bool {
	v, _ := values[key].(bool)
	return v
}

func intOf(values map[string]any, key string) int {
	switch n := values[key].(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	}
	return 0
}
