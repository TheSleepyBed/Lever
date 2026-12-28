package provider

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Settings is the hot-swappable model API configuration. The whole
// struct is replaced atomically on update (see Client.Update), so an
// in-flight request always sees one consistent snapshot and saving
// from the Web UI takes effect immediately without a restart.
//
// APIKey is a secret: it must never be logged, returned to the
// frontend, or included in diagnostics. Use Masked() for display.
type Settings struct {
	BaseURL          string  `json:"base_url"`
	Model            string  `json:"model_name"`
	APIKey           string  `json:"api_key,omitempty"`
	Temperature      float64 `json:"temperature"` // -1 = unset (server default)
	MaxInputTokens   int     `json:"max_input_tokens"`
	MaxOutputTokens  int     `json:"max_output_tokens"`
	RequestTimeoutMs int     `json:"request_timeout_ms"`
}

// Normalize trims and canonicalises fields in place.
func (s *Settings) Normalize() {
	s.BaseURL = strings.TrimRight(strings.TrimSpace(s.BaseURL), "/")
	s.BaseURL = strings.TrimSuffix(s.BaseURL, "/chat/completions")
	s.Model = strings.TrimSpace(s.Model)
	s.APIKey = strings.TrimSpace(s.APIKey)
}

// Validate rejects settings the client cannot honour safely.
func (s Settings) Validate() error {
	if s.BaseURL != "" {
		u, err := url.Parse(s.BaseURL)
		if err != nil {
			return fmt.Errorf("base_url 不是合法 URL: %w", err)
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return fmt.Errorf("base_url 必须是 http 或 https")
		}
		if u.Host == "" {
			return fmt.Errorf("base_url 缺少主机名")
		}
		if u.User != nil {
			return fmt.Errorf("base_url 不能内嵌账号密码，请用 api_key 字段")
		}
		if u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("base_url 不能带 query/fragment（请求路径会拼在它后面）")
		}
	}
	if len(s.Model) > 256 {
		return fmt.Errorf("model_name 过长")
	}
	if len(s.APIKey) > 4096 {
		return fmt.Errorf("api_key 过长")
	}
	if s.Temperature != -1 && (s.Temperature < 0 || s.Temperature > 2) {
		return fmt.Errorf("temperature 须在 0..2 之间（或 -1 表示用服务端默认）")
	}
	if s.MaxInputTokens < 0 || s.MaxInputTokens > 1_000_000 {
		return fmt.Errorf("max_input_tokens 超出范围 [0, 1000000]")
	}
	if s.MaxOutputTokens < 0 || s.MaxOutputTokens > 1_000_000 {
		return fmt.Errorf("max_output_tokens 超出范围 [0, 1000000]")
	}
	if s.RequestTimeoutMs < 0 || s.RequestTimeoutMs > 86_400_000 {
		return fmt.Errorf("request_timeout_ms 超出范围 [0, 86400000]，0=不限")
	}
	return nil
}

// Masked returns a display copy with the API key removed; callers add
// an api_key_set boolean separately. This is the only form that may
// leave the process.
func (s Settings) Masked() Settings {
	s.APIKey = ""
	return s
}

// Timeout converts RequestTimeoutMs to a duration. It is an IDLE
// timeout — how long a chat request may go without response headers
// or stream bytes — not a cap on total generation time, so long
// thinking that keeps streaming is never killed by it. 0 = no idle
// limit.
func (s Settings) Timeout() time.Duration {
	if s.RequestTimeoutMs <= 0 {
		return 0
	}
	return time.Duration(s.RequestTimeoutMs) * time.Millisecond
}

// TestResult is the outcome of Client.TestConnection.
type TestResult struct {
	OK             bool     `json:"ok"`
	LatencyMs      int64    `json:"latency_ms"`
	Models         []string `json:"models,omitempty"`
	ModelAvailable bool     `json:"model_available"`
	Method         string   `json:"method"` // "models" or "chat"
	Error          string   `json:"error,omitempty"`
	Hint           string   `json:"hint,omitempty"`
}

// TestConnection verifies the current settings: GET /models first
// (cheap, no tokens); if that endpoint is missing (some local servers
// only implement chat), falls back to a 1-token chat request. It
// reports success/failure reason + latency and never logs the key.
func (c *Client) TestConnection(ctx context.Context) TestResult {
	s := c.Settings()
	start := time.Now()
	if s.BaseURL == "" {
		return TestResult{OK: false, Method: "models",
			Error: "base_url 未配置", Hint: "本地模型常见地址：Strata/Ollama 一般是 http://127.0.0.1:端口/v1"}
	}
	probe := c.Probe(ctx)
	latency := time.Since(start).Milliseconds()
	if reachable, _ := probe["reachable"].(bool); reachable {
		models, _ := probe["models"].([]string)
		avail, _ := probe["model_available"].(bool)
		res := TestResult{OK: true, LatencyMs: latency, Models: models,
			ModelAvailable: avail, Method: "models"}
		if s.Model == "" {
			res.Hint = "连接成功，但 model_name 还没填；可从 models 列表里选一个填上"
		} else if len(models) > 0 && !avail {
			res.Hint = "连接成功，但 model_name 不在服务端模型列表里，请核对名称"
		}
		return res
	}
	probeErr, _ := probe["error"].(string)
	// /models may simply not exist on minimal servers; try tiny chat.
	if s.Model != "" {
		chatCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if _, err := c.Chat(chatCtx, "", "ping", 1); err == nil {
			return TestResult{OK: true, LatencyMs: time.Since(start).Milliseconds(),
				ModelAvailable: true, Method: "chat",
				Hint: "/models 不可用，但 chat 请求成功"}
		} else if !errors.Is(err, context.Canceled) {
			return TestResult{OK: false, LatencyMs: time.Since(start).Milliseconds(),
				Method: "chat", Error: err.Error(), Hint: hintFor(probeErr)}
		}
	}
	return TestResult{OK: false, LatencyMs: latency, Method: "models",
		Error: probeErr, Hint: hintFor(probeErr)}
}

func hintFor(err string) string {
	switch {
	case strings.Contains(err, "connection refused"):
		return "连不上：确认模型服务已启动，端口和 base_url 一致（本地常见 http://127.0.0.1:8080/v1 或 Ollama 的 11434/v1）"
	case strings.Contains(err, "401"), strings.Contains(err, "403"):
		return "服务端拒绝鉴权：检查 api_key 是否正确（本地模型通常可留空）"
	case strings.Contains(err, "404"):
		return "路径不存在：base_url 一般要以 /v1 结尾"
	case strings.Contains(err, "deadline"), strings.Contains(err, "timeout"):
		return "超时：模型可能还在加载，或地址不可达；可调大 request_timeout_ms 后重试"
	default:
		return "检查 base_url、模型服务是否启动、api_key 是否需要填写"
	}
}
