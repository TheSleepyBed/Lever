package obs

import (
	"testing"
	"time"
)

func TestClassifyErrorEventsCarryCode(t *testing.T) {
	level, code, source := Classify("node_failed", "timeout: node exceeded")
	if level != "error" || code != "timeout" || source != "scheduler" {
		t.Fatalf("Classify node_failed = %s/%s/%s", level, code, source)
	}
	level, code, source = Classify("task_failed", "")
	if level != "error" || code == "" || source != "task" {
		t.Fatalf("Classify task_failed = %s/%s/%s", level, code, source)
	}
	level, _, source = Classify("watchdog_report", "")
	if level != "info" || source != "watchdog" {
		t.Fatalf("Classify watchdog_report = %s/%s", level, source)
	}
}

func TestBusWatchdogReportThrottledAndClassified(t *testing.T) {
	bus := NewBus()
	ch := bus.Subscribe()
	defer bus.Unsubscribe(ch)
	now := time.Now()
	for i := 0; i < 5; i++ {
		bus.Publish(Event{Type: "watchdog_report", At: now.Add(time.Duration(i) * time.Second),
			Data: map[string]any{"overall": "ok"}})
	}
	// A changed overall publishes immediately.
	bus.Publish(Event{Type: "watchdog_report", At: now.Add(6 * time.Second),
		Level: "error", Code: "watchdog_down", Source: "watchdog",
		Data: map[string]any{"overall": "down"}})
	var got []Event
drain:
	for {
		select {
		case e := <-ch:
			got = append(got, e)
		default:
			break drain
		}
	}
	if len(got) != 2 {
		t.Fatalf("delivered %d watchdog reports, want 2 (throttled): %+v", len(got), got)
	}
	if got[0].Level == "" || got[0].Code == "" || got[0].Source != "watchdog" {
		t.Fatalf("first report unclassified: %+v", got[0])
	}
	if got[1].Data["suppressed_count"] != 4 {
		t.Fatalf("suppressed_count = %v, want 4", got[1].Data["suppressed_count"])
	}
	if got[1].Data["error_code"] != "watchdog_down" {
		t.Fatalf("error report missing error_code: %v", got[1].Data)
	}
}
