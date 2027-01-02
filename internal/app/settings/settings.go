// Package settings is the application layer for settings
// (migration M7 + settings unification A1): the unified
// config.toml settings page (config.go/catalog.go), the legacy
// model-settings endpoints (now thin adapters over the same
// config write path), and the dsh config import. The api
// handlers decode and write only.
//
// config.toml is the single source of truth for non-secret
// settings; secret values live in data/secrets.json (0600) and
// are write-only over HTTP (DTOs carry set/source only, empty
// keeps, clear removes). Saving model settings hot-swaps the
// provider client — effective immediately, no restart.
//
// The connection test goes through the Model Gateway read-only
// probe (no lease, counted; ADR-0002). There is no gateway-nil
// direct-to-provider fallback: compose always builds the
// gateway when a provider client exists, and a nil gateway
// fails the test closed instead of bypassing accounting.
package settings

import (
	"context"
	"net/url"
	"strings"

	"lever/internal/agent/runtime"
	"lever/internal/infrastructure/env"
	"lever/internal/infrastructure/errcode"
	"lever/internal/infrastructure/secrets"
	"lever/internal/model/gateway"
	"lever/internal/model/provider"
	"lever/internal/observability/obs"
)

// Service is the model-settings use-case set.
type Service struct {
	DataDir string
	LLM     *provider.Client
	Gateway *gateway.Gateway
	Runtime runtime.Runtime
	Log     obs.Logger
	Metrics *obs.Metrics
	// OnChanged syncs saved model settings into the dsh profile
	// + ACP sessions (compose wires core.UpdateModel).
	OnChanged func(baseURL, model, apiKey string) error
	// Fallback model identity for diagnostics when no provider
	// client is wired (config values, verbatim).
	FallbackProvider string
	FallbackBaseURL  string
	FallbackModel    string
	// Config is the config.toml store (compose-wired adapter
	// over infrastructure/config.FileStore).
	Config ConfigStore
	// Secrets is the 0600 secret-value store (leaf package).
	Secrets *secrets.Store
	// OnConfigChanged hot-applies non-model config in compose
	// (browser/search/notify/dsh auto-start/approval timeout).
	OnConfigChanged func(values map[string]any, changed, secretChanged []string)
	// BrowserDetect reports the actual browser kernel/path for
	// a kernel+executable choice (compose wires tools/browser).
	BrowserDetect func(kernel, executable string) map[string]any
}

// Error carries the exact HTTP status, error code and message
// the handlers always returned.
type Error struct {
	Status int
	Code   string
	Msg    string
}

func (e *Error) Error() string { return e.Msg }

func (s *Service) logInfo(event string, kv ...any) {
	if s.Log != nil {
		s.Log.Info(event, kv...)
	}
}

func (s *Service) logWarn(event string, kv ...any) {
	if s.Log != nil {
		s.Log.Warn(event, kv...)
	}
}

func (s *Service) inc(name string, labels map[string]string) {
	if s.Metrics != nil {
		s.Metrics.Inc(name, labels)
	}
}

// Request is the model-settings body.
type Request struct {
	BaseURL          *string  `json:"base_url"`
	ModelName        *string  `json:"model_name"`
	APIKey           *string  `json:"api_key"`
	ClearAPIKey      bool     `json:"clear_api_key"`
	KeepAPIKey       bool     `json:"keep_api_key"` // explicit confirm to keep key across origin change
	Temperature      *float64 `json:"temperature"`
	MaxInputTokens   *int     `json:"max_input_tokens"`
	MaxOutputTokens  *int     `json:"max_output_tokens"`
	RequestTimeoutMs *int     `json:"request_timeout_ms"`
}

// originOf returns scheme://host for base_url comparison.
func originOf(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return strings.TrimSpace(raw)
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

// clearKeyOnOriginChange drops the stored API key when base_url
// moves to a different origin and the request neither supplies a
// new key nor explicitly confirms keeping the old one — otherwise
// the old key would be sent to the new endpoint.
func clearKeyOnOriginChange(next *provider.Settings, oldBase string, req Request) {
	if req.BaseURL == nil || req.KeepAPIKey || req.ClearAPIKey {
		return
	}
	if req.APIKey != nil && strings.TrimSpace(*req.APIKey) != "" {
		return
	}
	if originOf(oldBase) != originOf(*req.BaseURL) {
		next.APIKey = ""
	}
}

// validAPIKeyEnvName only allows *_API_KEY style env names for dsh
// import, so a tampered profile cannot exfiltrate arbitrary env vars.
func validAPIKeyEnvName(name string) bool {
	if !strings.HasSuffix(name, "_API_KEY") || len(name) > 64 {
		return false
	}
	for _, c := range name {
		if !(c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

// DTO is the model-settings payload (key reduced to a boolean).
func (s *Service) DTO() map[string]any {
	if s.LLM == nil {
		return map[string]any{"configured": false}
	}
	cur := s.LLM.Settings()
	_, keySource := s.ResolveSecret("model_api_key", nil)
	if cur.APIKey != "" && keySource == "" {
		keySource = "stored"
	}
	return map[string]any{
		"configured":         cur.BaseURL != "" && cur.Model != "",
		"base_url":           cur.BaseURL,
		"model_name":         cur.Model,
		"api_key_set":        cur.APIKey != "",
		"api_key_source":     keySource,
		"temperature":        cur.Temperature,
		"max_input_tokens":   cur.MaxInputTokens,
		"max_output_tokens":  cur.MaxOutputTokens,
		"request_timeout_ms": cur.RequestTimeoutMs,
	}
}

// DiagnosticsModel reports current (hot-swapped) model settings
// with the API key reduced to a boolean — never the key itself.
func (s *Service) DiagnosticsModel() map[string]any {
	if s.LLM != nil {
		cur := s.LLM.Settings()
		return map[string]any{
			"base_url": cur.BaseURL, "name": cur.Model,
			"api_key_set": cur.APIKey != "",
		}
	}
	return map[string]any{"provider": s.FallbackProvider,
		"base_url": s.FallbackBaseURL, "name": s.FallbackModel}
}

// HasLLM gates the handlers that 503 without a provider client.
func (s *Service) HasLLM() bool { return s.LLM != nil }

// apply merges req into the current settings, validates,
// persists, then hot-swaps (persist first: if the disk write
// fails the running config stays consistent with what a restart
// would load). Returns the sync warning, if any.
func (s *Service) apply(req Request, viaTest bool) (string, *Error) {
	next := s.LLM.Settings()
	oldBase := next.BaseURL
	if req.BaseURL != nil {
		next.BaseURL = *req.BaseURL
	}
	if req.ModelName != nil {
		next.Model = *req.ModelName
	}
	if req.Temperature != nil {
		next.Temperature = *req.Temperature
	}
	if req.MaxInputTokens != nil {
		next.MaxInputTokens = *req.MaxInputTokens
	}
	if req.MaxOutputTokens != nil {
		next.MaxOutputTokens = *req.MaxOutputTokens
	}
	if req.RequestTimeoutMs != nil {
		next.RequestTimeoutMs = *req.RequestTimeoutMs
	}
	if req.ClearAPIKey {
		next.APIKey = ""
	} else if req.APIKey != nil && strings.TrimSpace(*req.APIKey) != "" {
		next.APIKey = *req.APIKey
	}
	clearKeyOnOriginChange(&next, oldBase, req)
	next.Normalize()
	if err := next.Validate(); err != nil {
		return "", &Error{400, errcode.BadModelSettings, err.Error()}
	}
	// Persist through the unified path: non-secret fields to
	// config.toml, the key to secrets.json. No model-settings
	// .json double-write remains.
	if s.Config != nil {
		// Only fields the request actually carried: writing
		// zero-valued untouched fields would fail config
		// validation (e.g. max_input_tokens=0) or clobber.
		values := map[string]any{}
		if req.BaseURL != nil {
			values["model.base_url"] = next.BaseURL
		}
		if req.ModelName != nil {
			values["model.name"] = next.Model
		}
		if req.Temperature != nil {
			values["model.temperature"] = next.Temperature
		}
		if req.MaxInputTokens != nil {
			values["model.max_input_tokens"] = next.MaxInputTokens
		}
		if req.MaxOutputTokens != nil {
			values["model.max_output_tokens"] = next.MaxOutputTokens
		}
		if req.RequestTimeoutMs != nil {
			values["model.request_timeout_ms"] = next.RequestTimeoutMs
		}
		secretReq := map[string]SecretUpdate{}
		curKey, _ := s.ResolveSecret("model_api_key", nil)
		if next.APIKey != curKey {
			if next.APIKey == "" {
				secretReq["model_api_key"] = SecretUpdate{Clear: true}
			} else {
				secretReq["model_api_key"] = SecretUpdate{Value: next.APIKey}
			}
		}
		if _, aerr := s.PutConfig(ConfigRequest{
			Values: values, Secrets: secretReq, KeepModelKey: true,
		}); aerr != nil {
			if !viaTest {
				s.logWarn("model_settings_save_failed", "err", aerr.Msg)
			}
			return "", aerr
		}
		// PutConfig already hot-swapped + synced dsh.
		if viaTest {
			s.logInfo("model_settings_updated", "base_url", next.BaseURL,
				"model", next.Model, "api_key_set", next.APIKey != "", "via", "test")
		}
		return "", nil
	}
	// Partial assembly without a config store (unit tests):
	// hot-swap only, nothing persisted.
	s.LLM.Update(next)
	syncWarning := ""
	if s.OnChanged != nil {
		if err := s.OnChanged(next.BaseURL, next.Model, next.APIKey); err != nil {
			s.logWarn("dsh_model_sync_failed", "err", err.Error())
			syncWarning = "设置已保存，但同步到 dsh 失败：" + err.Error()
		}
	}
	// Log shape only — never the key, never the full URL credentials
	// (Validate already rejects embedded credentials).
	if viaTest {
		s.logInfo("model_settings_updated", "base_url", next.BaseURL,
			"model", next.Model, "api_key_set", next.APIKey != "", "via", "test")
	} else {
		s.logInfo("model_settings_updated",
			"base_url", next.BaseURL, "model", next.Model,
			"api_key_set", next.APIKey != "")
	}
	return syncWarning, nil
}

// Put saves new model settings. The handler checks HasLLM
// before decoding, as before.
func (s *Service) Put(req Request) (map[string]any, *Error) {
	syncWarning, aerr := s.apply(req, false)
	if aerr != nil {
		return nil, aerr
	}
	s.inc("model_settings_updates_total", nil)
	out := map[string]any{"ok": true, "model": s.DTO()}
	if syncWarning != "" {
		out["warning"] = syncWarning
	}
	return out, nil
}

// Test optionally applies submitted overrides (same semantics
// as Put) and then probes the saved settings via the gateway.
// req is nil for an empty body.
func (s *Service) Test(ctx context.Context, req *Request) (map[string]any, *Error) {
	if req != nil && (req.BaseURL != nil || req.ModelName != nil || req.APIKey != nil) {
		if _, aerr := s.apply(*req, true); aerr != nil {
			return nil, aerr
		}
	}
	res := s.testConnection(ctx)
	s.inc("model_settings_tests_total", map[string]string{"ok": boolStr(res.OK)})
	return map[string]any{"test": res, "model": s.DTO()}, nil
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// testConnection is a read-only probe via the Model Gateway
// (no lease, counted). Fail-closed without a gateway: the
// direct-to-provider bypass is gone (ADR-0002).
func (s *Service) testConnection(ctx context.Context) provider.TestResult {
	if s.Gateway == nil {
		return provider.TestResult{OK: false,
			Error: "model gateway unavailable"}
	}
	return s.Gateway.TestConnection(ctx)
}

// ---------- dsh config import ----------
// Read existing dsh profile (base_url/model/apiKeyEnv) and import
// into Lever model settings. Preview shows conflicts; apply with
// source "dsh" takes dsh as source of truth, "lever" keeps Lever
// values. Key value only from named env var, never returned.

// importProfile reads existing kernel model config via the
// Runtime adapter; no runtime = nothing to import.
func (s *Service) importProfile() (imp struct {
	Found                                           bool
	SourcePath, Provider, BaseURL, Model, APIKeyEnv string
	ContextWindow                                   int
	Vision                                          bool
}) {
	if s.Runtime != nil {
		if got, err := s.Runtime.ImportProfile(); err == nil {
			imp.Found, imp.SourcePath, imp.Provider = got.Found, got.SourcePath, got.Provider
			imp.BaseURL, imp.Model, imp.APIKeyEnv = got.BaseURL, got.Model, got.APIKeyEnv
			imp.ContextWindow, imp.Vision = got.ContextWindow, got.Vision
		}
	}
	return imp
}

// ImportPreview is the GET /api/dsh/config-import payload.
func (s *Service) ImportPreview() map[string]any {
	imp := s.importProfile()
	cur := s.DTO()
	var conflicts []string
	if imp.Found {
		if imp.BaseURL != "" && imp.BaseURL != cur["base_url"] {
			conflicts = append(conflicts, "base_url")
		}
		if imp.Model != "" && imp.Model != cur["model_name"] {
			conflicts = append(conflicts, "model_name")
		}
	}
	if conflicts == nil {
		conflicts = []string{}
	}
	return map[string]any{"dsh": imp, "lever": cur, "conflicts": conflicts}
}

// Import applies the chosen source. The handler checks HasLLM
// before decoding, as before.
func (s *Service) Import(source string) (map[string]any, *Error) {
	if source == "lever" {
		return map[string]any{"ok": true, "applied": "lever", "preview": s.ImportPreview()}, nil
	}
	if source != "dsh" {
		return nil, &Error{400, errcode.BadSource, "source 需为 dsh 或 lever"}
	}
	imp := s.importProfile()
	if !imp.Found {
		return nil, &Error{404, errcode.DSHConfigNotFound, "未找到内核已有配置"}
	}
	next := s.LLM.Settings()
	if imp.BaseURL != "" {
		next.BaseURL = imp.BaseURL
	}
	if imp.Model != "" {
		next.Model = imp.Model
	}
	if imp.APIKeyEnv != "" && validAPIKeyEnvName(imp.APIKeyEnv) {
		if v := env.Get(imp.APIKeyEnv); v != "" {
			next.APIKey = v
		}
	} else if imp.BaseURL != "" && originOf(imp.BaseURL) != originOf(s.LLM.Settings().BaseURL) {
		next.APIKey = "" // origin moved, no imported key: do not carry the old one
	}
	next.Normalize()
	if err := next.Validate(); err != nil {
		return nil, &Error{400, errcode.BadDSHConfig, err.Error()}
	}
	if s.Config != nil {
		secretReq := map[string]SecretUpdate{}
		curKey, _ := s.ResolveSecret("model_api_key", nil)
		if next.APIKey != curKey {
			if next.APIKey == "" {
				secretReq["model_api_key"] = SecretUpdate{Clear: true}
			} else {
				secretReq["model_api_key"] = SecretUpdate{Value: next.APIKey}
			}
		}
		if _, aerr := s.PutConfig(ConfigRequest{
			Values: map[string]any{
				"model.base_url": next.BaseURL, "model.name": next.Model,
			},
			Secrets: secretReq, KeepModelKey: true,
		}); aerr != nil {
			return nil, aerr
		}
		s.logInfo("dsh_config_imported", "source_path", imp.SourcePath, "base_url", next.BaseURL, "model", next.Model, "api_key_set", next.APIKey != "")
		return map[string]any{"ok": true, "applied": "dsh", "preview": s.ImportPreview()}, nil
	}
	s.LLM.Update(next)
	if s.OnChanged != nil {
		if err := s.OnChanged(next.BaseURL, next.Model, next.APIKey); err != nil {
			s.logWarn("dsh_model_sync_failed", "err", err.Error())
		}
	}
	s.logInfo("dsh_config_imported", "source_path", imp.SourcePath, "base_url", next.BaseURL, "model", next.Model, "api_key_set", next.APIKey != "")
	return map[string]any{"ok": true, "applied": "dsh", "preview": s.ImportPreview()}, nil
}
