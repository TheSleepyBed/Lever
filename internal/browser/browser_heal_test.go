package browser

import (
	"context"
	"testing"
	"time"
)

// Closing the window / dropping CDP must self-heal on next use,
// not fail forever with browser_cdp_closed.
func TestEnsureStartedSelfHealsAfterCDPClose(t *testing.T) {
	f := startFakeCDP(t)
	m := New(Config{CDPEndpoint: f.endpoint(), IdleTimeout: time.Minute})
	ctx := context.Background()
	if err := m.EnsureStarted(ctx); err != nil {
		t.Fatal(err)
	}
	// Simulate user closing the browser window: CDP drops.
	m.mu.Lock()
	m.cdp.close()
	m.mu.Unlock()
	time.Sleep(100 * time.Millisecond)
	if err := m.EnsureStarted(ctx); err != nil {
		t.Fatalf("self-heal restart failed: %v", err)
	}
	if m.cdp == nil || m.cdp.isClosed() {
		t.Fatal("cdp not reconnected")
	}
	_ = m.Stop(ctx)
}
