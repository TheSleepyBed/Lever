package obs

import (
	"encoding/json"
	"sync"
	"testing"
	"time"
)

// Regression (v0.21 real-device crash): Publish handed the same
// Data map to every subscriber and the SSE handler re-normalized
// it, so concurrent map read/write fatally crashed the daemon and
// every browser fetch failed. Subscribers must get private copies
// and the caller's map must stay untouched.
func TestPublishConcurrentSubscribersPrivateData(t *testing.T) {
	b := NewBus()
	a := b.Subscribe()
	c := b.Subscribe()
	var wg sync.WaitGroup
	for _, ch := range []<-chan Event{a, c} {
		wg.Add(1)
		go func(ch <-chan Event) {
			defer wg.Done()
			for ev := range ch {
				ev.Normalize()
				_, _ = json.Marshal(ev.Data)
			}
		}(ch)
	}
	caller := map[string]any{"summary": "x", "detail": "y"}
	for i := 0; i < 2000; i++ {
		b.Publish(Event{Type: "task_failed", At: time.Now(), Data: caller})
	}
	b.Close()
	wg.Wait()
	if len(caller) != 2 {
		t.Fatalf("caller map mutated by Publish: %v", caller)
	}
}
