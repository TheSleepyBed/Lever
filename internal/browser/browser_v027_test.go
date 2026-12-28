package browser

import (
	"context"
	"errors"
	"testing"
)

// R04-02: a redirect/click into a private target must be caught
// by the post-action current-URL re-check: policy error, jump to
// about:blank, and no private snapshot content returned.
func TestCurrentURLPrivateRedirectBlocked(t *testing.T) {
	m, f := fakeManager(t)
	ctx := context.Background()
	snap, err := m.Navigate(ctx, "https://example.com/login")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate the page redirecting (or a click landing) on a
	// private target after the initial navigation check passed.
	f.mu.Lock()
	f.currentURL = "http://127.0.0.1:8787/admin"
	f.mu.Unlock()

	got, err := m.Snapshot(ctx, 0, 0)
	if got != nil {
		t.Fatalf("snapshot of private page returned: %+v", got)
	}
	var be *Error
	if !errors.As(err, &be) || be.Code != "browser_blocked_private" {
		t.Fatalf("err=%v want browser_blocked_private", err)
	}
	f.mu.Lock()
	navs := append([]string(nil), f.navigations...)
	f.mu.Unlock()
	foundBlank := false
	for _, u := range navs {
		if u == "about:blank" {
			foundBlank = true
		}
	}
	if !foundBlank {
		t.Fatalf("browser not navigated to about:blank, navigations=%v", navs)
	}
	if m.snapshot != nil {
		t.Fatal("stored snapshot not dropped after policy block")
	}
	_ = snap

	// Same for an action: page timer-redirects, then a click
	// must be refused before it acts on the private page.
	if _, err := m.Navigate(ctx, "https://example.com/login"); err != nil {
		t.Fatal(err)
	}
	snap, err = m.Snapshot(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.currentURL = "http://192.168.1.1/"
	f.mu.Unlock()
	if _, err := m.Click(ctx, snap.ID, 1, false); err == nil {
		t.Fatal("click on private page allowed")
	} else if !errors.As(err, &be) || be.Code != "browser_blocked_private" {
		t.Fatalf("click err=%v want browser_blocked_private", err)
	}
	// Source/screenshot are content exits too.
	f.mu.Lock()
	f.currentURL = "http://127.0.0.1:8787/"
	f.mu.Unlock()
	if _, err := m.Source(ctx, "body", "", 5); err == nil {
		t.Fatal("source on private page allowed")
	}
	f.mu.Lock()
	f.currentURL = "http://127.0.0.1:8787/"
	f.mu.Unlock()
	if _, _, err := m.Screenshot(ctx); err == nil {
		t.Fatal("screenshot of private page allowed")
	}
}

func TestValidateCurrentURL(t *testing.T) {
	p := Policy{Resolver: publicResolver}
	ctx := context.Background()
	for _, u := range []string{"about:blank", "https://example.com/x"} {
		if err := p.ValidateCurrentURL(ctx, u); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
	for _, u := range []string{
		"http://127.0.0.1:8787/", "http://10.0.0.5/", "file:///etc/passwd",
		"chrome://settings", "data:text/html,hi", "https://user:pass@example.com/",
	} {
		if err := p.ValidateCurrentURL(ctx, u); err == nil {
			t.Errorf("%s accepted as current URL", u)
		}
	}
}
