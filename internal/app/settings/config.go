package settings

// Unified settings (A1): config.toml is the single source of
// truth for every non-secret setting; the settings page reads
// and writes it through ConfigStore (candidate validated
// fail-closed, comments preserved, atomic write). Secret values
// typed into password boxes live in data/secrets.json (0600,
// infrastructure/secrets) and are write-only over HTTP: DTOs
// carry set/source only, never the value, and logs never see
// them. Environment variables remain an optional fallback
// source, labelled as such; a stored secret wins over the env
// so typing a key in the page always takes effect.

import (
	"sort"
	"strings"

	"lever/internal/infrastructure/env"
	"lever/internal/infrastructure/errcode"
	"lever/internal/model/provider"
)

// ConfigRequest is the PUT /api/settings/config body. Values
// are config keys ("section.name"); Secrets are write-only:
// empty value keeps the stored secret, Clear deletes it.
type ConfigRequest struct {
	Values       map[string]any          `json:"values"`
	Secrets      map[string]SecretUpdate `json:"secrets"`
	KeepModelKey bool                    `json:"keep_model_key"`
}

// SecretUpdate is one secret change (value never echoed back).
type SecretUpdate struct {
	Value string `json:"value"`
	Clear bool   `json:"clear"`
}

// secretEnvName resolves the env var name for a secret def
// against current config values.
func secretEnvName(def SecretDef, values map[string]any) string {
	if def.EnvNameKey != "" {
		if v, ok := values[def.EnvNameKey].(string); ok {
			return v
		}
		return ""
	}
	return def.EnvName
}

// ResolveSecret returns the effective secret value + source
// ("stored" | "env" | "") for internal consumers. The value
// must never be logged or returned to a client.
func (s *Service) ResolveSecret(name string, values map[string]any) (string, string) {
	def, ok := secretDef(name)
	if !ok {
		return "", ""
	}
	if s.Secrets != nil {
		if v, set, err := s.Secrets.Get(name); err == nil && set {
			return v, "stored"
		}
	}
	if envName := secretEnvName(def, values); envName != "" {
		if v := env.Get(envName); v != "" {
			return v, "env"
		}
	}
	return "", ""
}

// secretDTO is the masked per-secret view.
func (s *Service) secretDTO(def SecretDef, values map[string]any) map[string]any {
	_, source := s.ResolveSecret(def.Name, values)
	envName := secretEnvName(def, values)
	sourceLabel, sourceLabelEN := "未设置", "Not set"
	switch source {
	case "stored":
		sourceLabel = "已在设置页保存（优先于环境变量）"
		sourceLabelEN = "Saved in settings (wins over the env var)"
	case "env":
		sourceLabel = "来自环境变量 " + envName
		sourceLabelEN = "From env var " + envName
	}
	return map[string]any{
		"name": def.Name, "section": def.Section, "label": def.Label,
		"label_en": def.LabelEN, "help": def.Help, "help_en": def.HelpEN,
		"effect": def.Effect,
		"set":    source != "", "source": source, "source_label": sourceLabel,
		"source_label_en": sourceLabelEN,
		"env_name":        envName, "env_name_key": def.EnvNameKey,
	}
}

// ConfigDTO is the GET /api/settings/config payload: every
// config key grouped by section with label/effect, masked
// secrets, and the live browser-kernel detection.
func (s *Service) ConfigDTO() (map[string]any, *Error) {
	if s.Config == nil {
		return nil, &Error{503, errcode.ProviderUnavailable, "配置存储未就绪"}
	}
	values, fields, err := s.Config.LoadValues()
	if err != nil {
		return nil, &Error{500, errcode.SaveFailed, "读取 config.toml 失败：" + err.Error()}
	}
	bySection := map[string][]map[string]any{}
	for _, f := range fields {
		f = annotate(f)
		bySection[f.Section] = append(bySection[f.Section], map[string]any{
			"key": f.Key, "name": f.Name, "type": f.Type,
			"options": f.Options, "label": f.Label, "label_en": f.LabelEN,
			"help": f.Help, "help_en": f.HelpEN,
			"effect": f.Effect, "value": values[f.Key],
		})
	}
	var sections []map[string]any
	for _, id := range sectionOrder {
		secFields := bySection[id]
		if secFields == nil {
			secFields = []map[string]any{}
		}
		var secSecrets []map[string]any
		for _, def := range SecretDefs {
			if def.Section == id {
				secSecrets = append(secSecrets, s.secretDTO(def, values))
			}
		}
		if secSecrets == nil {
			secSecrets = []map[string]any{}
		}
		sections = append(sections, map[string]any{
			"id": id, "label": sectionLabels[id],
			"label_en": sectionLabelsEN[id],
			"fields":   secFields, "secrets": secSecrets,
		})
	}
	out := map[string]any{
		"config_path": s.Config.ConfigPath(),
		"sections":    sections,
		"values":      values,
	}
	if s.BrowserDetect != nil {
		kernel, _ := values["browser.kernel"].(string)
		exe, _ := values["browser.executable"].(string)
		out["browser_detection"] = s.BrowserDetect(kernel, exe)
	}
	return out, nil
}

// PutConfig validates + writes config values and secrets, then
// hot-applies what can be hot-applied. The response lists which
// changed keys are immediate / next-launch / restart-required
// so the UI never claims a restart-only change already works.
// Unknown keys/secrets and illegal values are rejected before
// anything is written (fail-closed, file untouched).
func (s *Service) PutConfig(req ConfigRequest) (map[string]any, *Error) {
	if s.Config == nil {
		return nil, &Error{503, errcode.ProviderUnavailable, "配置存储未就绪"}
	}
	// Pre-validate secrets before touching config, so a bad
	// secret cannot leave a half-applied save.
	for name, upd := range req.Secrets {
		if _, ok := secretDef(name); !ok {
			return nil, &Error{400, errcode.BadModelSettings, "未知密钥项：" + name}
		}
		if len(upd.Value) > 8192 || strings.ContainsAny(upd.Value, "\n\r\x00") {
			return nil, &Error{400, errcode.BadModelSettings, "密钥值不合法：" + name}
		}
	}
	before, _, err := s.Config.LoadValues()
	if err != nil {
		return nil, &Error{500, errcode.SaveFailed, "读取 config.toml 失败：" + err.Error()}
	}
	values := before
	if len(req.Values) > 0 {
		values, err = s.Config.UpdateValues(req.Values)
		if err != nil {
			return nil, &Error{400, errcode.BadModelSettings, err.Error()}
		}
	}
	// Origin-change guard: moving model.base_url to a new origin
	// without a new key (and without explicit keep) clears the
	// stored model key so it is never sent to the new endpoint.
	secretWrites := map[string]string{}
	var secretChanged []string
	for name, upd := range req.Secrets {
		switch {
		case upd.Clear:
			secretWrites[name] = ""
			secretChanged = append(secretChanged, name)
		case strings.TrimSpace(upd.Value) != "":
			secretWrites[name] = upd.Value
			secretChanged = append(secretChanged, name)
		}
	}
	if oldBase, _ := before["model.base_url"].(string); oldBase != "" {
		if newBase, _ := values["model.base_url"].(string); newBase != "" &&
			originOf(oldBase) != originOf(newBase) && !req.KeepModelKey {
			if _, supplied := secretWrites["model_api_key"]; !supplied {
				if _, source := s.ResolveSecret("model_api_key", before); source == "stored" {
					secretWrites["model_api_key"] = ""
					secretChanged = append(secretChanged, "model_api_key")
				}
			}
		}
	}
	if len(secretWrites) > 0 {
		if s.Secrets == nil {
			return nil, &Error{503, errcode.ProviderUnavailable, "密钥存储未就绪"}
		}
		if err := s.Secrets.Set(secretWrites); err != nil {
			return nil, &Error{500, errcode.SaveFailed, "保存密钥失败：" + err.Error()}
		}
	}

	changed := changedKeys(before, values)
	s.applyHot(values, changed, secretChanged)

	byEffect := map[string][]string{
		EffectImmediate: {}, EffectNextLaunch: {}, EffectRestart: {},
	}
	for _, k := range changed {
		e := effectOf(k)
		byEffect[e] = append(byEffect[e], k)
	}
	for _, name := range secretChanged {
		if def, ok := secretDef(name); ok {
			byEffect[def.Effect] = append(byEffect[def.Effect], "secret:"+name)
		}
	}
	for e := range byEffect {
		sort.Strings(byEffect[e])
	}
	s.inc("config_updates_total", nil)
	s.logInfo("config_updated", "changed", strings.Join(changed, ","),
		"secrets_changed", strings.Join(secretChanged, ","),
		"restart_required", strings.Join(byEffect[EffectRestart], ","))
	dto, derr := s.ConfigDTO()
	if derr != nil {
		return nil, derr
	}
	return map[string]any{
		"ok": true, "config": dto, "changed": changed,
		"immediate":        byEffect[EffectImmediate],
		"next_launch":      byEffect[EffectNextLaunch],
		"restart_required": byEffect[EffectRestart],
	}, nil
}

func changedKeys(before, after map[string]any) []string {
	var out []string
	for k, v := range after {
		if before[k] != v {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func anyChanged(changed []string, prefixes ...string) bool {
	for _, k := range changed {
		for _, p := range prefixes {
			if strings.HasPrefix(k, p) {
				return true
			}
		}
	}
	return false
}

func secretIn(changed []string, names ...string) bool {
	for _, c := range changed {
		for _, n := range names {
			if c == n {
				return true
			}
		}
	}
	return false
}

// applyHot hot-applies model settings itself (provider client +
// dsh sync) and delegates the rest (browser/search/notify/dsh
// auto-start/approval timeout) to the compose-wired hook.
func (s *Service) applyHot(values map[string]any, changed, secretChanged []string) {
	if s.LLM != nil && (anyChanged(changed, "model.") || secretIn(secretChanged, "model_api_key")) {
		key, _ := s.ResolveSecret("model_api_key", values)
		next := provider.Settings{
			BaseURL:          strVal(values, "model.base_url"),
			Model:            strVal(values, "model.name"),
			APIKey:           key,
			Temperature:      floatVal(values, "model.temperature", -1),
			MaxInputTokens:   intVal(values, "model.max_input_tokens"),
			MaxOutputTokens:  intVal(values, "model.max_output_tokens"),
			RequestTimeoutMs: intVal(values, "model.request_timeout_ms"),
		}
		next.Normalize()
		if err := next.Validate(); err == nil {
			s.LLM.Update(next)
			if s.OnChanged != nil {
				if err := s.OnChanged(next.BaseURL, next.Model, next.APIKey); err != nil {
					s.logWarn("dsh_model_sync_failed", "err", err.Error())
				}
			}
		} else {
			s.logWarn("model_hot_apply_skipped", "err", err.Error())
		}
	}
	if s.OnConfigChanged != nil {
		s.OnConfigChanged(values, changed, secretChanged)
	}
}

func strVal(values map[string]any, key string) string {
	v, _ := values[key].(string)
	return v
}

func intVal(values map[string]any, key string) int {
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

func floatVal(values map[string]any, key string, fallback float64) float64 {
	switch n := values[key].(type) {
	case float64:
		return n
	case int:
		return float64(n)
	}
	return fallback
}
