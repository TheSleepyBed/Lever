package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appauth "lever/internal/app/auth"
	"lever/internal/infrastructure/config"
	"lever/internal/observability/obs"
)

type stubLogger struct{}

func (stubLogger) Info(string, ...any)  {}
func (stubLogger) Warn(string, ...any)  {}
func (stubLogger) Error(string, ...any) {}

// newTestServer builds a Server with nil store/scheduler: auth, host
// checks and metrics must work (and reject) without them.
func newTestServer(t *testing.T) (http.Handler, string) {
	t.Helper()
	dataDir := t.TempDir()
	cfg := &config.Config{}
	cfg.UI.Mode = "local"
	cfg.UI.Listen = "127.0.0.1:8787"
	srv := New(Options{CFOrigin: cfg.UI.CFOrigin, WorkspaceDir: cfg.WorkspaceDir, HasWorkspace: true, Log: stubLogger{}, Metrics: obs.NewMetrics(), Bus: obs.NewBus(), DataDir: dataDir})
	return srv.Handler(), dataDir
}

func doReq(t *testing.T, h http.Handler, method, path, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	r.Host = "127.0.0.1:8787"
	r.RemoteAddr = "127.0.0.1:54321"
	for _, c := range cookies {
		r.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func errCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not JSON: %v body=%s", err, rec.Body.String())
	}
	return body.Error.Code
}

func sessionCookieFrom(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			if !c.HttpOnly {
				t.Errorf("session cookie must be HttpOnly")
			}
			if c.SameSite != http.SameSiteStrictMode {
				t.Errorf("session cookie SameSite = %v, want Strict", c.SameSite)
			}
			return c
		}
	}
	t.Fatalf("no session cookie in response (status %d)", rec.Code)
	return nil
}

// setupAndLogin runs the full first-time setup flow and returns a
// logged-in session cookie.
func setupAndLogin(t *testing.T, h http.Handler, dataDir string) *http.Cookie {
	t.Helper()
	codeRaw, err := os.ReadFile(filepath.Join(dataDir, appauth.SetupCodeName))
	if err != nil {
		t.Fatalf("setup code file missing: %v", err)
	}
	code := strings.TrimSpace(string(codeRaw))
	rec := doReq(t, h, "POST", "/api/setup",
		`{"code":"`+code+`","password":"correct-horse-1"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("setup status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dataDir, appauth.SetupCodeName)); !os.IsNotExist(err) {
		t.Errorf("setup code file should be deleted after setup")
	}
	if fi, err := os.Stat(filepath.Join(dataDir, appauth.AuthFileName)); err != nil {
		t.Fatalf("auth.json missing after setup: %v", err)
	} else if fi.Mode().Perm() != 0o600 {
		t.Errorf("auth.json perm = %o, want 600", fi.Mode().Perm())
	}
	return sessionCookieFrom(t, rec)
}

func TestSetupRequiredBeforePasswordSet(t *testing.T) {
	h, _ := newTestServer(t)
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/api/workflows", ""},
		{"GET", "/api/metrics", ""},
		{"GET", "/api/me", ""},
		{"GET", "/api/diagnostics", ""},
		{"POST", "/api/login", `{"password":"whatever-123"}`},
		{"POST", "/api/workflows", `{"title":"x","nodes":[]}`},
		{"POST", "/api/approve", `{"workflow_id":"a","node_id":"b","ok":true}`},
	} {
		rec := doReq(t, h, tc.method, tc.path, tc.body)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s %s: status = %d, want 403", tc.method, tc.path, rec.Code)
		}
		if code := errCode(t, rec); code != "setup_required" {
			t.Errorf("%s %s: error code = %q, want setup_required", tc.method, tc.path, code)
		}
	}
	// healthz and the UI shell stay reachable (no data exposed).
	if rec := doReq(t, h, "GET", "/healthz", ""); rec.Code != http.StatusOK {
		t.Errorf("healthz status = %d, want 200", rec.Code)
	}
	if rec := doReq(t, h, "GET", "/", ""); rec.Code != http.StatusOK {
		t.Errorf("index status = %d, want 200", rec.Code)
	}
	// Wrong setup code is rejected.
	rec := doReq(t, h, "POST", "/api/setup", `{"code":"wrong-code-0000","password":"correct-horse-1"}`)
	if rec.Code != http.StatusForbidden || errCode(t, rec) != "bad_setup_code" {
		t.Errorf("bad setup code: status=%d code=%q, want 403 bad_setup_code", rec.Code, errCode(t, rec))
	}
}

func TestSetupThenLogin(t *testing.T) {
	h, dataDir := newTestServer(t)
	cookie := setupAndLogin(t, h, dataDir)

	// Session from setup works.
	if rec := doReq(t, h, "GET", "/api/me", "", cookie); rec.Code != http.StatusOK {
		t.Fatalf("me with setup session: status = %d", rec.Code)
	}
	// Setup cannot be repeated.
	rec := doReq(t, h, "POST", "/api/setup", `{"code":"x","password":"another-pass-1"}`)
	if rec.Code != http.StatusConflict {
		t.Errorf("second setup: status = %d, want 409", rec.Code)
	}
	// Logout revokes the session.
	if rec := doReq(t, h, "POST", "/api/logout", "{}", cookie); rec.Code != http.StatusOK {
		t.Fatalf("logout status = %d", rec.Code)
	}
	if rec := doReq(t, h, "GET", "/api/me", "", cookie); rec.Code != http.StatusUnauthorized {
		t.Errorf("me after logout: status = %d, want 401", rec.Code)
	}
	// Wrong password rejected, correct password logs in.
	rec = doReq(t, h, "POST", "/api/login", `{"password":"wrong-password"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong password login: status = %d, want 401", rec.Code)
	}
	rec = doReq(t, h, "POST", "/api/login", `{"password":"correct-horse-1"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("correct login: status = %d, body=%s", rec.Code, rec.Body.String())
	}
	cookie = sessionCookieFrom(t, rec)
	if rec := doReq(t, h, "GET", "/api/me", "", cookie); rec.Code != http.StatusOK {
		t.Errorf("me after login: status = %d, want 200", rec.Code)
	}
}

func TestBadHostAndOriginRejected(t *testing.T) {
	h, dataDir := newTestServer(t)
	cookie := setupAndLogin(t, h, dataDir)

	for _, host := range []string{"evil.example.com", "evil.example.com:8787", "192.168.1.10:8787", "localhost.evil.com"} {
		r := httptest.NewRequest("GET", "/api/me", nil)
		r.Host = host
		r.RemoteAddr = "127.0.0.1:54321"
		r.AddCookie(cookie)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusForbidden || errCode(t, rec) != "host_not_allowed" {
			t.Errorf("Host %q: status=%d code=%q, want 403 host_not_allowed", host, rec.Code, errCode(t, rec))
		}
	}
	// Even healthz is host-checked.
	r := httptest.NewRequest("GET", "/healthz", nil)
	r.Host = "evil.example.com"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusForbidden {
		t.Errorf("healthz with bad Host: status = %d, want 403", rec.Code)
	}
	// Bad Origin rejected even with good Host + valid session (CSRF).
	r = httptest.NewRequest("POST", "/api/approve", strings.NewReader(`{"workflow_id":"a","node_id":"b","ok":true}`))
	r.Host = "127.0.0.1:8787"
	r.RemoteAddr = "127.0.0.1:54321"
	r.Header.Set("Origin", "https://evil.example.com")
	r.AddCookie(cookie)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusForbidden || errCode(t, rec) != "origin_not_allowed" {
		t.Errorf("bad Origin: status=%d code=%q, want 403 origin_not_allowed", rec.Code, errCode(t, rec))
	}
	// Good Origin passes the middleware (approve then fails on nil
	// scheduler with 503, proving it got past auth+origin checks).
	r = httptest.NewRequest("POST", "/api/approve", strings.NewReader(`{"workflow_id":"a","node_id":"b","ok":true}`))
	r.Host = "localhost:8787"
	r.RemoteAddr = "127.0.0.1:54321"
	r.Header.Set("Origin", "http://localhost:8787")
	r.AddCookie(cookie)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code == http.StatusForbidden {
		t.Errorf("good Host/Origin rejected: status=403 body=%s", rec.Body.String())
	}
}

func TestMetricsRequiresAuth(t *testing.T) {
	h, dataDir := newTestServer(t)
	cookie := setupAndLogin(t, h, dataDir)

	if rec := doReq(t, h, "GET", "/api/metrics", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated metrics: status = %d, want 401", rec.Code)
	}
	rec := doReq(t, h, "GET", "/api/metrics", "", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("authenticated metrics: status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var snap map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("metrics not JSON: %v", err)
	}
	if _, ok := snap["queue_depth"]; !ok {
		t.Errorf("metrics missing queue_depth: %v", snap)
	}
	if _, ok := snap["process_rss_bytes"]; !ok {
		t.Errorf("metrics missing process_rss_bytes (obs.Snapshot contract): %v", snap)
	}
	// Diagnostics also requires auth and returns a zip when authed.
	if rec := doReq(t, h, "GET", "/api/diagnostics", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated diagnostics: status = %d, want 401", rec.Code)
	}
	rec = doReq(t, h, "GET", "/api/diagnostics", "", cookie)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/zip" {
		t.Errorf("diagnostics: status=%d type=%q, want 200 application/zip",
			rec.Code, rec.Header().Get("Content-Type"))
	}
	if !strings.HasPrefix(rec.Body.String(), "PK") {
		t.Errorf("diagnostics body is not a zip archive")
	}
}
