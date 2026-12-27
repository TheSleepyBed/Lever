package obs

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoggerRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "agent.log")
	log, err := NewLogger(path, 400, 2)
	if err != nil {
		t.Fatal(err)
	}
	var mirror bytes.Buffer
	log.stderr = &mirror
	for i := 0; i < 40; i++ {
		log.Info("tick", "i", i, "pad", strings.Repeat("x", 20))
	}
	log.Warn("odd_kv", "lonely_key")          // odd kv must not panic
	log.Error("reserved", "level", "spoofed") // must not overwrite level
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	// keep=2 => current + .1 + .2, and no .3.
	for _, suffix := range []string{"", ".1", ".2"} {
		st, err := os.Stat(path + suffix)
		if err != nil {
			t.Fatalf("expected %s: %v", path+suffix, err)
		}
		if st.Size() > 400 {
			t.Errorf("%s size %d exceeds maxBytes 400", path+suffix, st.Size())
		}
		if st.Mode().Perm() != 0o600 {
			t.Errorf("%s perm %v, want 0600", path+suffix, st.Mode().Perm())
		}
	}
	if _, err := os.Stat(path + ".3"); !os.IsNotExist(err) {
		t.Errorf("path.3 should have been rotated away, stat err=%v", err)
	}
	// Every line in every file is valid JSON with reserved fields.
	for _, suffix := range []string{"", ".1", ".2"} {
		f, err := os.Open(path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			var rec map[string]any
			if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
				t.Fatalf("%s: invalid JSONL %q: %v", path+suffix, sc.Text(), err)
			}
			if rec["ts"] == nil || rec["level"] == nil || rec["event"] == nil {
				t.Fatalf("%s: missing reserved fields in %v", path+suffix, rec)
			}
		}
		f.Close()
	}
	// Latest events are in the current file; stderr mirror saw all.
	cur, _ := os.ReadFile(path)
	if !strings.Contains(string(cur), `"event":"reserved"`) ||
		!strings.Contains(string(cur), `"kv_level":"spoofed"`) ||
		!strings.Contains(string(cur), `"level":"error"`) {
		t.Errorf("current log missing expected tail events:\n%s", cur)
	}
	if got := strings.Count(mirror.String(), `"event":"tick"`); got != 40 {
		t.Errorf("stderr mirror saw %d tick lines, want 40", got)
	}
}

func TestLoggerRejectsEmptyPathAndNegativeKeep(t *testing.T) {
	if _, err := NewLogger("", 100, 1); err == nil {
		t.Error("empty path should error")
	}
	if _, err := NewLogger(filepath.Join(t.TempDir(), "x.log"), 100, -1); err == nil {
		t.Error("negative keep should error")
	}
}

func TestMetricsSnapshot(t *testing.T) {
	m := NewMetrics()
	m.Inc("tool_runs_total", map[string]string{"preset": "file_read", "status": "succeeded"})
	m.Inc("tool_runs_total", map[string]string{"status": "succeeded", "preset": "file_read"}) // label order irrelevant
	m.Inc("tool_runs_total", map[string]string{"preset": "file_list", "status": "failed"})
	for i := 1; i <= 100; i++ {
		m.Observe("latency", float64(i), nil)
	}
	m.Observe("latency", 0, nil) // zero bucket; count becomes 101

	snap := m.Snapshot()
	rss, ok := snap["process_rss_bytes"].(int64)
	if !ok || rss <= 0 {
		t.Errorf("process_rss_bytes = %v, want positive int64", snap["process_rss_bytes"])
	}
	if up, ok := snap["uptime_s"].(float64); !ok || up < 0 {
		t.Errorf("uptime_s = %v", snap["uptime_s"])
	}
	counters := snap["counters"].(map[string]uint64)
	if got := counters["tool_runs_total{preset=file_read,status=succeeded}"]; got != 2 {
		t.Errorf("counter = %d, want 2 (all: %v)", got, counters)
	}
	h := snap["histograms"].(map[string]any)["latency"].(map[string]any)
	if h["count"] != uint64(101) || h["min"] != 0.0 || h["max"] != 100.0 {
		t.Errorf("histogram basics wrong: %v", h)
	}
	if avg := h["avg"].(float64); avg < 49 || avg > 51 {
		t.Errorf("avg = %v, want ~50", avg)
	}
	// True p90 of {0,1..100} is 90; bucketed approx is the bucket upper
	// bound, within a factor 2^(1/4) above it.
	if p90 := h["p90"].(float64); p90 < 90 || p90 > 90*1.20 {
		t.Errorf("p90 = %v, want in [90, 108]", p90)
	}
	// Snapshot must be JSON-marshalable for /api/metrics.
	if _, err := json.Marshal(snap); err != nil {
		t.Errorf("snapshot not JSON-marshalable: %v", err)
	}
}

func TestBusPublishDropUnsubscribe(t *testing.T) {
	bus := NewBus()
	ch := bus.Subscribe()
	bus.Publish(Event{Type: "node.started", WorkflowID: "w1", NodeID: "n1"})
	select {
	case e := <-ch:
		if e.Type != "node.started" || e.At.IsZero() {
			t.Errorf("bad event %+v", e)
		}
	case <-time.After(time.Second):
		t.Fatal("event not delivered")
	}
	// Fill the 64-buffer plus 10 more without reading: 10 drops.
	for i := 0; i < 74; i++ {
		bus.Publish(Event{Type: fmt.Sprintf("e%d", i)})
	}
	if got := bus.Dropped(); got != 10 {
		t.Errorf("dropped = %d, want 10", got)
	}
	bus.Unsubscribe(ch)
	// Drain buffered, then channel must be closed.
	for range ch {
	}
	bus.Unsubscribe(ch) // idempotent no-op
	bus.Close()
	bus.Publish(Event{Type: "after-close"})
	if got := bus.Dropped(); got != 11 {
		t.Errorf("dropped after close = %d, want 11", got)
	}
	if _, ok := <-bus.Subscribe(); ok {
		t.Error("subscribe on closed bus should return closed channel")
	}
}
