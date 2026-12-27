package resource_test

import (
	"testing"

	"private-agent/internal/resource"
)

const gb = 1 << 30

func metrics(availGB, commitUsedPct float64) resource.Metrics {
	return resource.Metrics{
		TotalBytes: 32 * gb, AvailableBytes: int64(availGB * gb),
		CommitLimitBytes: 40 * gb,
		CommitUsedBytes:  int64(40 * gb * commitUsedPct / 100),
		ProcessRSSBytes:  100 << 20, PrivateBytes: -1, CompressedBytes: -1,
		DiskFreeBytes: -1, DiskTotalBytes: -1,
	}
}

func TestEvaluateTiers(t *testing.T) {
	th := resource.DefaultThresholds()
	if d := resource.Evaluate(metrics(16, 50), th); d.Level != resource.Normal || !d.AllowDispatch {
		t.Fatalf("normal expected: %+v", d)
	}
	if d := resource.Evaluate(metrics(4, 50), th); d.Level != resource.Warning {
		t.Fatalf("warning expected (12.5%% avail): %+v", d)
	}
	if d := resource.Evaluate(metrics(1, 50), th); d.Level != resource.Danger || d.AllowDispatch {
		t.Fatalf("danger expected: %+v", d)
	}
	if d := resource.Evaluate(metrics(16, 97), th); d.Level != resource.Danger {
		t.Fatalf("commit danger expected: %+v", d)
	}
	// Unknown metrics never fabricate a tier.
	unknown := resource.Metrics{TotalBytes: -1, AvailableBytes: -1,
		CommitLimitBytes: -1, CommitUsedBytes: -1, ProcessRSSBytes: -1,
		DiskFreeBytes: -1, DiskTotalBytes: -1}
	if d := resource.Evaluate(unknown, th); d.Level != resource.Normal {
		t.Fatalf("unknown metrics must not gate: %+v", d)
	}
	// Disk danger.
	m := metrics(16, 50)
	m.DiskTotalBytes, m.DiskFreeBytes = 100*gb, 1*gb
	if d := resource.Evaluate(m, th); d.Level != resource.Danger {
		t.Fatalf("disk danger expected: %+v", d)
	}
}

func TestThresholdValidation(t *testing.T) {
	bad := resource.Thresholds{WarningAvailPct: 5, DangerAvailPct: 20}
	if err := bad.Validate(); err == nil {
		t.Error("inverted avail thresholds accepted")
	}
	bad2 := resource.Thresholds{WarningCommitPct: 99, DangerCommitPct: 90}
	if err := bad2.Validate(); err == nil {
		t.Error("inverted commit thresholds accepted")
	}
	if _, err := resource.NewGate(bad, nil); err == nil {
		t.Error("gate accepted bad thresholds")
	}
	// Custom absolute floor.
	th := resource.DefaultThresholds()
	th.DangerAvailBytes = 2 * gb
	if d := resource.Evaluate(metrics(1.5, 10), th); d.Level != resource.Danger {
		t.Fatalf("absolute floor danger expected: %+v", d)
	}
}

func TestGateHysteresis(t *testing.T) {
	gate, err := resource.NewGate(resource.DefaultThresholds(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if d := gate.Observe(metrics(1, 50)); d.Level != resource.Danger {
		t.Fatal("should enter danger immediately")
	}
	// Two healthy samples: still gated.
	for i := 0; i < 2; i++ {
		if d := gate.Observe(metrics(16, 50)); d.AllowDispatch {
			t.Fatalf("recovered too early at sample %d", i)
		}
	}
	if d := gate.Observe(metrics(16, 50)); !d.AllowDispatch {
		t.Fatal("should recover after 3 healthy samples")
	}
}

func TestCollectReal(t *testing.T) {
	m, err := resource.Collect(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if m.ProcessRSSBytes <= 0 {
		t.Fatalf("RSS not collected: %+v", m)
	}
	t.Logf("collected: total=%d avail=%d rss=%d diskFree=%d",
		m.TotalBytes, m.AvailableBytes, m.ProcessRSSBytes, m.DiskFreeBytes)
}
