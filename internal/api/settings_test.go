package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	appsettings "lever/internal/app/settings"
	"lever/internal/infrastructure/config"
	"lever/internal/model/gateway"
	"lever/internal/model/provider"
	"lever/internal/observability/obs"
)

// mockModel is a fake OpenAI-compatible server.
func mockModel(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"mock-model-1"}]}`))
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"{\"status\":\"ok\",\"summary\":\"hi\"}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func newSettingsServer(t *testing.T) (http.Handler, string, *provider.Client) {
	t.Helper()
	dataDir := t.TempDir()
	cfg := &config.Config{}
	cfg.UI.Mode = "local"
	cfg.UI.Listen = "127.0.0.1:8787"
	llm := provider.NewWithSettings(provider.Settings{
		BaseURL: "http://127.0.0.1:1/v1", Model: "", Temperature: -1,
		RequestTimeoutMs: 5000,
	}, stubLogger{}, obs.NewMetrics())
	metrics := obs.NewMetrics()
	srv := New(Options{CFOrigin: cfg.UI.CFOrigin, WorkspaceDir: cfg.WorkspaceDir,
		HasWorkspace: true, Log: stubLogger{}, Metrics: metrics,
		Bus: obs.NewBus(), DataDir: dataDir})
	srv.WithServices(&Services{Settings: &appsettings.Service{
		DataDir: dataDir, LLM: llm, Gateway: gateway.New(llm, nil),
		Log: stubLogger{}, Metrics: metrics,
	}})
	return srv.Handler(), dataDir, llm
}

func TestModelSettingsRequiresAuth(t *testing.T) {
	h, dataDir, _ := newSettingsServer(t)
	// Before password setup: 403 setup_required.
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/api/settings/model", ""},
		{"PUT", "/api/settings/model", `{"base_url":"http://127.0.0.1:8080/v1"}`},
		{"POST", "/api/settings/model/test", `{}`},
		{"GET", "/api/capabilities", ""},
		{"GET", "/api/browser/status", ""},
	} {
		rec := doReq(t, h, tc.method, tc.path, tc.body)
		if rec.Code != http.StatusForbidden {
			t.Errorf("pre-setup %s %s: status=%d, want 403", tc.method, tc.path, rec.Code)
		}
	}
	_ = setupAndLogin(t, h, dataDir)
	// After setup but without session: 401.
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/api/settings/model", ""},
		{"PUT", "/api/settings/model", `{"base_url":"http://127.0.0.1:8080/v1"}`},
		{"POST", "/api/settings/model/test", `{}`},
	} {
		rec := doReq(t, h, tc.method, tc.path, tc.body)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("unauthenticated %s %s: status=%d, want 401", tc.method, tc.path, rec.Code)
		}
	}
}

func TestModelSettingsSaveMaskPersistHotSwap(t *testing.T) {
	h, dataDir, llm := newSettingsServer(t)
	cookie := setupAndLogin(t, h, dataDir)
	mock := mockModel(t)

	// Save pointing at the mock, with a key.
	body := `{"base_url":"` + mock.URL + `/v1","model_name":"mock-model-1",` +
		`"api_key":"sk-test-secret-123","temperature":0.7,` +
		`"max_input_tokens":8192,"max_output_tokens":2000,"request_timeout_ms":30000}`
	rec := doReq(t, h, "PUT", "/api/settings/model", body, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT settings: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "sk-test-secret-123") {
		t.Fatal("PUT response leaks api_key")
	}
	// Hot-swap: same client, no restart, chat works immediately.
	if got := llm.Settings(); got.BaseURL != mock.URL+"/v1" || got.Model != "mock-model-1" {
		t.Fatalf("client not hot-swapped: %+v", got.Masked())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	text, err := llm.Chat(ctx, "", "hello", 16)
	if err != nil || !strings.Contains(text, `"ok"`) {
		t.Fatalf("chat after hot-swap: text=%q err=%v", text, err)
	}
	// GET masks the key.
	rec = doReq(t, h, "GET", "/api/settings/model", "", cookie)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "sk-test-secret") {
		t.Fatalf("GET settings leaks or fails: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var got struct {
		Model struct {
			APIKeySet bool `json:"api_key_set"`
		} `json:"model"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || !got.Model.APIKeySet {
		t.Fatalf("api_key_set not true: %s", rec.Body.String())
	}
	// Persisted 0600 and reloadable (restart keeps it).
	fi, err := os.Stat(filepath.Join(dataDir, provider.SettingsFileName))
	if err != nil {
		t.Fatalf("settings file missing: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("settings file perm=%o, want 600", fi.Mode().Perm())
	}
	loaded, persisted, err := provider.LoadSettings(dataDir, provider.Settings{Temperature: -1})
	if err != nil || !persisted || loaded.Model != "mock-model-1" || loaded.APIKey != "sk-test-secret-123" {
		t.Fatalf("reload settings: persisted=%v err=%v loaded=%+v", persisted, err, loaded.Masked())
	}
	// Empty api_key keeps existing; clear removes it.
	rec = doReq(t, h, "PUT", "/api/settings/model", `{"api_key":""}`, cookie)
	if rec.Code != http.StatusOK || llm.Settings().APIKey != "sk-test-secret-123" {
		t.Fatalf("empty api_key should keep existing: status=%d", rec.Code)
	}
	rec = doReq(t, h, "PUT", "/api/settings/model", `{"clear_api_key":true}`, cookie)
	if rec.Code != http.StatusOK || llm.Settings().APIKey != "" {
		t.Fatalf("clear_api_key failed: status=%d", rec.Code)
	}
	// Invalid values rejected, running config untouched.
	rec = doReq(t, h, "PUT", "/api/settings/model", `{"base_url":"ftp://x/v1"}`, cookie)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("bad base_url: status=%d, want 400", rec.Code)
	}
	rec = doReq(t, h, "PUT", "/api/settings/model", `{"temperature":9}`, cookie)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("bad temperature: status=%d, want 400", rec.Code)
	}
	if llm.Settings().BaseURL != mock.URL+"/v1" {
		t.Error("invalid PUT mutated running settings")
	}
}

func TestModelSettingsTestConnection(t *testing.T) {
	h, dataDir, _ := newSettingsServer(t)
	cookie := setupAndLogin(t, h, dataDir)
	mock := mockModel(t)

	// Test with inline settings (apply + test in one call).
	body := `{"base_url":"` + mock.URL + `/v1","model_name":"mock-model-1"}`
	rec := doReq(t, h, "POST", "/api/settings/model/test", body, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("test connection: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Test provider.TestResult `json:"test"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !out.Test.OK || !out.Test.ModelAvailable || len(out.Test.Models) != 1 {
		t.Fatalf("test result not ok: %+v", out.Test)
	}
	// Unreachable endpoint reports failure reason + hint, HTTP 200.
	rec = doReq(t, h, "POST", "/api/settings/model/test",
		`{"base_url":"http://127.0.0.1:1/v1","model_name":"x","request_timeout_ms":2000}`, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("unreachable test: status=%d", rec.Code)
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Test.OK || out.Test.Error == "" || out.Test.Hint == "" {
		t.Fatalf("unreachable should report error+hint: %+v", out.Test)
	}
	// Diagnostics must not contain the key even after saving one.
	rec = doReq(t, h, "PUT", "/api/settings/model", `{"api_key":"sk-diag-secret-9"}`, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("save key: status=%d", rec.Code)
	}
	rec = doReq(t, h, "GET", "/api/diagnostics", "", cookie)
	if strings.Contains(rec.Body.String(), "sk-diag-secret-9") {
		t.Fatal("diagnostics zip leaks api_key")
	}
}
