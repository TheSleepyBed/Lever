package api

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appbrowser "lever/internal/app/browser"
	"lever/internal/infrastructure/config"
	"lever/internal/observability/obs"
	"lever/internal/tools/browser"
)

func TestBrowserSettingsAndRecipeImportEndpoints(t *testing.T) {
	dataDir := t.TempDir()
	cfg := &config.Config{}
	cfg.UI.Mode = "local"
	cfg.UI.Listen = "127.0.0.1:8787"
	mgr := browser.New(browser.Config{
		ProfileDir: filepath.Join(dataDir, "browser-profile"),
		Policy: browser.Policy{Resolver: func(ctx context.Context, host string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("198.18.0.114")}, nil
		}},
	})
	srv := New(Options{CFOrigin: cfg.UI.CFOrigin, WorkspaceDir: cfg.WorkspaceDir, HasWorkspace: true, Log: stubLogger{}, Metrics: obs.NewMetrics(), Bus: obs.NewBus(), DataDir: dataDir})
	srv.WithServices(&Services{Browser: &appbrowser.Service{DataDir: dataDir, Manager: mgr}})
	h := srv.Handler()

	// Unauthenticated: refused.
	if rec := doReq(t, h, "GET", "/api/settings/browser", ""); rec.Code == http.StatusOK {
		t.Fatalf("browser settings without auth: %d", rec.Code)
	}
	cookie := setupAndLogin(t, h, dataDir)

	// Default: fake-IP allowed, empty allowlist.
	rec := doReq(t, h, "GET", "/api/settings/browser", "", cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"allow_fake_ip":true`) {
		t.Fatalf("GET browser settings: %d %s", rec.Code, rec.Body.String())
	}
	// Save allowlist + turn fake-IP off: hot-applied and persisted.
	rec = doReq(t, h, "PUT", "/api/settings/browser",
		`{"allow_private_hosts":"192.168.1.1, router.local:8080","allow_fake_ip":false}`, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT browser settings: %d %s", rec.Code, rec.Body.String())
	}
	if bs := mgr.BrowserSettings(); bs.AllowFakeIP || len(bs.AllowPrivateHosts) != 2 {
		t.Fatalf("hot apply failed: %+v", bs)
	}
	if _, err := mgr.Policy().ValidateNavigationURL(context.Background(), "2766666.xyz"); err == nil {
		t.Error("fake-IP still allowed after settings toggle off")
	}
	raw, err := os.ReadFile(filepath.Join(dataDir, browser.SettingsFileName))
	if err != nil || !strings.Contains(string(raw), "192.168.1.1") {
		t.Fatalf("persisted settings: %v %s", err, raw)
	}
	// Bad allowlist entry rejected, running settings unchanged.
	rec = doReq(t, h, "PUT", "/api/settings/browser",
		`{"allow_private_hosts":"https://192.168.1.1/"}`, cookie)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad allowlist: %d %s", rec.Code, rec.Body.String())
	}
	if len(mgr.BrowserSettings().AllowPrivateHosts) != 2 {
		t.Error("bad PUT mutated running settings")
	}

	// Recipe import preview endpoint (paste form).
	rec = doReq(t, h, "POST", "/api/workflows/import-recipe",
		`{"text":`+jsonQuote(goodRecipe)+`}`, cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"preview"`) ||
		strings.Contains(rec.Body.String(), "sk-should-not-survive") {
		t.Fatalf("import recipe: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, "POST", "/api/workflows/import-recipe",
		`{"version":2,"nodes":[{"id":"a","type":"llm"}]}`, cookie)
	if rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "recipe_version_unsupported") {
		t.Fatalf("bad version recipe: %d %s", rec.Code, rec.Body.String())
	}
}

func jsonQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s) + `"`
}
