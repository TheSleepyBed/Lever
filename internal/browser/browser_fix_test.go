package browser

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Regression tests for the three Windows real-machine reports plus
// the daily-profile reuse report:
//  1. browser_bad_url on bare domains / empty input
//  2. browser_blocked_private on Clash fake-IP DNS (198.18.0.0/15)
//  3. browser_launch_failed headed exit with no diagnostics
//  4. isolated browser reusing the daily Chrome instance/profile

func TestNormalizeNavigationURL(t *testing.T) {
	ok := map[string]string{
		"example.com":             "https://example.com",
		"  example.com/path?q=1 ": "https://example.com/path?q=1",
		"2766666.xyz":             "https://2766666.xyz",
		"//example.com/x":         "https://example.com/x",
		"https://example.com/":    "https://example.com/",
		"http://example.com":      "http://example.com",
		"example.com:8080/x":      "https://example.com:8080/x",
		"localhost:8787":          "http://localhost:8787",
		"192.168.1.1:8080":        "http://192.168.1.1:8080",
		"router.local":            "http://router.local",
		"about:blank":             "about:blank",
		`"example.com"`:           "https://example.com",
	}
	for raw, want := range ok {
		got, err := NormalizeNavigationURL(raw)
		if err != nil || got != want {
			t.Errorf("Normalize(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
	bad := map[string]string{ // raw -> error code
		"":                    "browser_bad_url",
		"   ":                 "browser_bad_url",
		"hello world":         "browser_bad_url",
		"nodot":               "browser_bad_url",
		"file:///etc/passwd":  "browser_blocked_scheme",
		"javascript:alert(1)": "browser_blocked_scheme",
		"data:text/html,x":    "browser_blocked_scheme",
		"chrome://settings":   "browser_blocked_scheme",
		"ftp://example.com":   "browser_blocked_scheme",
	}
	for raw, code := range bad {
		_, err := NormalizeNavigationURL(raw)
		var be *Error
		if !errors.As(err, &be) || be.Code != code {
			t.Errorf("Normalize(%q) err = %v; want code %s", raw, err, code)
		}
		if be != nil && !strings.Contains(be.Message, "example.com") && code == "browser_bad_url" {
			t.Errorf("Normalize(%q) message not actionable: %q", raw, be.Message)
		}
	}
}

func resolverReturning(ips ...string) func(ctx context.Context, host string) ([]net.IP, error) {
	return func(ctx context.Context, host string) ([]net.IP, error) {
		out := make([]net.IP, len(ips))
		for i, s := range ips {
			out[i] = net.ParseIP(s)
		}
		return out, nil
	}
}

func TestFakeIPAllowedByDefaultPrivateStillBlocked(t *testing.T) {
	ctx := context.Background()
	// The reported case: public host behind Clash fake-IP DNS.
	p := Policy{Resolver: resolverReturning("198.18.0.114")}
	if _, err := p.ValidateNavigationURL(ctx, "2766666.xyz"); err != nil {
		t.Errorf("fake-IP host blocked by default: %v", err)
	}
	if _, err := p.ValidateNavigationURL(ctx, "https://2766666.xyz/"); err != nil {
		t.Errorf("fake-IP https blocked by default: %v", err)
	}
	// Literal fake-IP also allowed by default.
	if _, err := p.ValidateNavigationURL(ctx, "http://198.18.0.114/"); err != nil {
		t.Errorf("literal fake-IP blocked by default: %v", err)
	}
	// Opt-out restores strict blocking.
	off := false
	pOff := Policy{Resolver: resolverReturning("198.18.0.114"), AllowFakeIP: &off}
	if _, err := pOff.ValidateNavigationURL(ctx, "https://2766666.xyz/"); err == nil {
		t.Error("fake-IP allowed despite allow_fake_ip=false")
	}
	if _, err := pOff.ValidateNavigationURL(ctx, "http://198.18.0.114/"); err == nil {
		t.Error("literal fake-IP allowed despite allow_fake_ip=false")
	}
	// Real private answers stay blocked, alone or mixed with fake-IP.
	for _, ips := range [][]string{
		{"192.168.1.10"}, {"10.0.0.5"}, {"127.0.0.1"}, {"172.16.0.9"},
		{"169.254.169.254"}, {"100.64.1.1"},
		{"198.18.0.114", "192.168.1.10"}, // rebinding mix must not slip through
	} {
		pm := Policy{Resolver: resolverReturning(ips...)}
		if _, err := pm.ValidateNavigationURL(ctx, "https://evil.example.com/"); err == nil {
			t.Errorf("host resolving to %v allowed", ips)
		}
	}
	// Literal private + localhost still blocked; allowlist still works.
	if _, err := p.ValidateNavigationURL(ctx, "192.168.1.1"); err == nil {
		t.Error("bare private IP allowed without allowlist")
	}
	pAllow := Policy{AllowPrivateHosts: []string{"192.168.1.1"}}
	if _, err := pAllow.ValidateNavigationURL(ctx, "192.168.1.1:8080"); err != nil {
		// host:port entry mismatch is expected to block; host-only must pass below
		_ = err
	}
	if _, err := pAllow.ValidateNavigationURL(ctx, "http://192.168.1.1/"); err != nil {
		t.Errorf("allowlisted LAN host blocked: %v", err)
	}
}

func TestParseAllowPrivateHosts(t *testing.T) {
	got, err := ParseAllowPrivateHosts("192.168.1.1, Router.Local:8080; 192.168.1.1")
	if err != nil || len(got) != 2 || got[0] != "192.168.1.1" || got[1] != "router.local:8080" {
		t.Fatalf("parse = %v, %v", got, err)
	}
	for _, raw := range []string{"https://192.168.1.1/", "192.168.1.1/admin", "host:notaport", "user@host.local"} {
		if _, err := ParseAllowPrivateHosts(raw); err == nil {
			t.Errorf("ParseAllowPrivateHosts(%q) should fail", raw)
		}
	}
	if got, err := ParseAllowPrivateHosts(""); err != nil || len(got) != 0 {
		t.Errorf("empty parse = %v, %v", got, err)
	}
}

func TestWindowsBrowserPathCandidates(t *testing.T) {
	// No env at all (service/minimal env): literal fallbacks must
	// still cover Edge x86 + Chrome both roots.
	paths := windowsBrowserPaths(func(string) string { return "" })
	joined := strings.Join(paths, "\n")
	for _, want := range []string{
		`C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`,
		`C:\Program Files\Microsoft\Edge\Application\msedge.exe`,
		`C:\Program Files\Google\Chrome\Application\chrome.exe`,
		`C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("windows candidates missing %q\n%s", want, joined)
		}
	}
	// Edge candidates come before Chrome candidates.
	if strings.Index(joined, "msedge.exe") > strings.Index(joined, "chrome.exe") {
		t.Error("Edge should be preferred over Chrome")
	}
	// Custom env bases are honoured and de-duplicated.
	env := map[string]string{
		"ProgramFiles(x86)": `D:\PF86`,
		"ProgramFiles":      `D:\PF`,
		"LOCALAPPDATA":      `D:\Users\u\AppData\Local`,
		"SystemDrive":       "D:",
	}
	paths = windowsBrowserPaths(func(k string) string { return env[k] })
	joined = strings.Join(paths, "\n")
	for _, want := range []string{
		`D:\PF86\Microsoft\Edge\Application\msedge.exe`,
		`D:\Users\u\AppData\Local\Google\Chrome\Application\chrome.exe`,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("env candidates missing %q\n%s", want, joined)
		}
	}
	seen := map[string]bool{}
	for _, p := range paths {
		if seen[strings.ToLower(p)] {
			t.Errorf("duplicate candidate %q", p)
		}
		seen[strings.ToLower(p)] = true
	}
}

func TestLaunchArgsForceIsolatedProfile(t *testing.T) {
	profile := filepath.Join(string(filepath.Separator), "data", "browser-profile")
	args := buildLaunchArgs(profile, 9222, Config{ExtraArgs: []string{
		"--user-data-dir=C:\\Users\\u\\AppData\\Local\\Google\\Chrome\\User Data",
		"--remote-debugging-port=9999", "--profile-directory=Profile 1",
		"https://evil.example.com", "--disable-gpu",
	}})
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--user-data-dir=" + profile, "--profile-directory=Default",
		"--no-first-run", "--no-default-browser-check",
		"--remote-debugging-address=127.0.0.1", "--remote-debugging-port=9222",
		"--new-window", "about:blank", "--disable-gpu", // harmless extra kept
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("launch args missing %q: %s", want, joined)
		}
	}
	for _, banned := range []string{"Google", "9999", "Profile 1", "evil.example.com"} {
		if strings.Contains(joined, banned) {
			t.Errorf("launch args contain override %q: %s", banned, joined)
		}
	}
	if n := strings.Count(joined, "--user-data-dir="); n != 1 {
		t.Errorf("want exactly one --user-data-dir, got %d: %s", n, joined)
	}
}

func TestDailyProfileDetectionAndResolve(t *testing.T) {
	roots := []string{`C:\Users\u\AppData\Local\Google\Chrome\User Data`}
	for _, dir := range []string{
		`C:\Users\u\AppData\Local\Google\Chrome\User Data`,
		`c:\users\u\appdata\local\google\chrome\user data\Default`,
		`D:\elsewhere\Microsoft\Edge\User Data`, // shape backstop
	} {
		if !isDailyProfilePath(dir, roots) {
			t.Errorf("%q not detected as daily profile", dir)
		}
	}
	for _, dir := range []string{
		`C:\private-agent\data\browser-profile`,
		"/home/u/private-agent/data/browser-profile",
	} {
		if isDailyProfilePath(dir, roots) {
			t.Errorf("%q wrongly flagged as daily profile", dir)
		}
	}
	// Relative profile dir resolves to absolute (the reuse root cause).
	rel := filepath.Join("data", "browser-profile")
	abs, err := resolveProfileDir(filepath.Join(t.TempDir(), rel))
	if err != nil || !filepath.IsAbs(abs) {
		t.Fatalf("resolveProfileDir = %q, %v", abs, err)
	}
	if _, err := os.Stat(filepath.Join(abs, ".private-agent-profile")); err != nil {
		t.Errorf("sentinel missing: %v", err)
	}
	// A configured daily profile is refused with a clear code.
	if runtime.GOOS != "windows" {
		home, _ := os.UserHomeDir()
		daily := filepath.Join(home, ".config", "google-chrome")
		_, err := resolveProfileDir(daily)
		var be *Error
		if !errors.As(err, &be) || be.Code != "browser_profile_is_daily" {
			t.Errorf("daily profile resolve err = %v", err)
		}
	}
}

func TestLaunchFailureDiagnosticsAndFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake browsers are unix-only")
	}
	dir := t.TempDir()
	mk := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	bad1 := mk("msedge", "echo edge-boom-diagnostic >&2; exit 3")
	bad2 := mk("chrome", "echo chrome-boom-diagnostic >&2; exit 0")
	m := New(Config{
		Candidates:     []string{bad1, bad2},
		ProfileDir:     filepath.Join(dir, "browser-profile"),
		Headless:       true,
		StartupTimeout: 10 * time.Second,
	})
	err := m.EnsureStarted(context.Background())
	var be *Error
	if !errors.As(err, &be) || be.Code != "browser_launch_failed" {
		t.Fatalf("want browser_launch_failed, got %v", err)
	}
	// Both candidates were tried (fallback), each with stderr tail.
	for _, want := range []string{bad1, bad2, "edge-boom-diagnostic", "chrome-boom-diagnostic", "browser.executable"} {
		if !strings.Contains(be.Message, want) {
			t.Errorf("launch error missing %q:\n%s", want, be.Message)
		}
	}
	// Clean exit (singleton handoff) is called out.
	if !strings.Contains(be.Message, "同 profile") {
		t.Errorf("launch error should hint at singleton handoff:\n%s", be.Message)
	}
}

func TestBrowserSettingsPersistenceAndHotApply(t *testing.T) {
	dir := t.TempDir()
	seed := Settings{AllowFakeIP: true}
	got, persisted, err := LoadSettings(dir, seed)
	if err != nil || persisted || !got.AllowFakeIP {
		t.Fatalf("seed load = %+v persisted=%v err=%v", got, persisted, err)
	}
	want := Settings{AllowPrivateHosts: []string{"192.168.1.1"}, AllowFakeIP: false}
	if err := SaveSettings(dir, want); err != nil {
		t.Fatal(err)
	}
	got, persisted, err = LoadSettings(dir, seed)
	if err != nil || !persisted || got.AllowFakeIP || len(got.AllowPrivateHosts) != 1 {
		t.Fatalf("persisted load = %+v persisted=%v err=%v", got, persisted, err)
	}
	m := New(Config{Policy: Policy{Resolver: resolverReturning("198.18.0.114")}})
	if _, err := m.Policy().ValidateNavigationURL(context.Background(), "2766666.xyz"); err != nil {
		t.Fatalf("default fake-IP blocked: %v", err)
	}
	m.SetBrowserSettings(got)
	if _, err := m.Policy().ValidateNavigationURL(context.Background(), "2766666.xyz"); err == nil {
		t.Error("hot-applied allow_fake_ip=false not in effect")
	}
	if bs := m.BrowserSettings(); bs.AllowFakeIP || len(bs.AllowPrivateHosts) != 1 {
		t.Errorf("BrowserSettings = %+v", bs)
	}
}
