// Package resource implements P5-07 resource gating: three tiers
// (normal / warning / danger) over system + process memory metrics,
// with configurable thresholds. Danger pauses new dispatch; it never
// kills anything by itself (that decision, with its protected list,
// belongs to watchdog).
//
// Metrics that a platform cannot supply are reported as -1 (unknown),
// never fabricated. Windows compressed-memory and true Private Bytes
// need real-hardware verification (P1-13); see collect_windows.go.
package resource

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

// Level is a gating tier.
type Level int

const (
	Normal Level = iota
	Warning
	Danger
)

func (l Level) String() string {
	switch l {
	case Warning:
		return "warning"
	case Danger:
		return "danger"
	}
	return "normal"
}

// Metrics is one sample. Byte fields are -1 when unknown.
type Metrics struct {
	At               time.Time `json:"at"`
	TotalBytes       int64     `json:"total_bytes"`
	AvailableBytes   int64     `json:"available_bytes"`
	CommitLimitBytes int64     `json:"commit_limit_bytes"` // -1 unknown (Windows: pagefile-backed total)
	CommitUsedBytes  int64     `json:"commit_used_bytes"`
	ProcessRSSBytes  int64     `json:"process_rss_bytes"` // working set on Windows
	PrivateBytes     int64     `json:"private_bytes"`     // -1 unknown
	CompressedBytes  int64     `json:"compressed_bytes"`  // -1 unknown
	DiskFreeBytes    int64     `json:"disk_free_bytes"`   // for DiskPath, -1 unknown
	DiskTotalBytes   int64     `json:"disk_total_bytes"`
	DiskPath         string    `json:"disk_path,omitempty"`
}

// Thresholds are configurable; zero fields fall back to defaults in
// Validate via WithDefaults. Percentages are of total memory.
type Thresholds struct {
	WarningAvailPct  float64 `json:"warning_avail_pct"`   // avail below -> warning (default 15)
	DangerAvailPct   float64 `json:"danger_avail_pct"`    // avail below -> danger (default 7)
	WarningAvailByte int64   `json:"warning_avail_bytes"` // absolute floor, 0 = pct only
	DangerAvailBytes int64   `json:"danger_avail_bytes"`
	WarningCommitPct float64 `json:"warning_commit_pct"`  // commit used above -> warning (default 85)
	DangerCommitPct  float64 `json:"danger_commit_pct"`   // default 95
	ProcessRSSWarnMB int64   `json:"process_rss_warn_mb"` // 0 = off
	ProcessRSSDangMB int64   `json:"process_rss_danger_mb"`
	DiskWarnFreePct  float64 `json:"disk_warn_free_pct"`   // default 10
	DiskDangFreePct  float64 `json:"disk_danger_free_pct"` // default 3
}

func DefaultThresholds() Thresholds {
	return Thresholds{
		WarningAvailPct: 15, DangerAvailPct: 7,
		WarningCommitPct: 85, DangerCommitPct: 95,
		DiskWarnFreePct: 10, DiskDangFreePct: 3,
	}
}

// WithDefaults fills zero percentage fields with defaults. Absolute
// byte/MB fields stay 0 = disabled unless set.
func (t Thresholds) WithDefaults() Thresholds {
	d := DefaultThresholds()
	if t.WarningAvailPct == 0 {
		t.WarningAvailPct = d.WarningAvailPct
	}
	if t.DangerAvailPct == 0 {
		t.DangerAvailPct = d.DangerAvailPct
	}
	if t.WarningCommitPct == 0 {
		t.WarningCommitPct = d.WarningCommitPct
	}
	if t.DangerCommitPct == 0 {
		t.DangerCommitPct = d.DangerCommitPct
	}
	if t.DiskWarnFreePct == 0 {
		t.DiskWarnFreePct = d.DiskWarnFreePct
	}
	if t.DiskDangFreePct == 0 {
		t.DiskDangFreePct = d.DiskDangFreePct
	}
	return t
}

func (t Thresholds) Validate() error {
	t = t.WithDefaults()
	for name, v := range map[string]float64{
		"warning_avail_pct": t.WarningAvailPct, "danger_avail_pct": t.DangerAvailPct,
		"warning_commit_pct": t.WarningCommitPct, "danger_commit_pct": t.DangerCommitPct,
		"disk_warn_free_pct": t.DiskWarnFreePct, "disk_danger_free_pct": t.DiskDangFreePct,
	} {
		if v < 0 || v > 100 {
			return fmt.Errorf("resource: %s %v out of [0,100]", name, v)
		}
	}
	if t.DangerAvailPct > t.WarningAvailPct {
		return errors.New("resource: danger_avail_pct must be <= warning_avail_pct")
	}
	if t.DangerCommitPct < t.WarningCommitPct {
		return errors.New("resource: danger_commit_pct must be >= warning_commit_pct")
	}
	if t.DiskDangFreePct > t.DiskWarnFreePct {
		return errors.New("resource: disk_danger_free_pct must be <= disk_warn_free_pct")
	}
	if t.WarningAvailByte < 0 || t.DangerAvailBytes < 0 ||
		t.ProcessRSSWarnMB < 0 || t.ProcessRSSDangMB < 0 {
		return errors.New("resource: negative byte threshold")
	}
	if t.DangerAvailBytes > 0 && t.WarningAvailByte > 0 &&
		t.DangerAvailBytes > t.WarningAvailByte {
		return errors.New("resource: danger_avail_bytes must be <= warning_avail_bytes")
	}
	return nil
}

// Decision is the gate verdict for one sample.
type Decision struct {
	Level         Level    `json:"level"`
	AllowDispatch bool     `json:"allow_dispatch"` // false only at Danger
	Reasons       []string `json:"reasons,omitempty"`
	Metrics       Metrics  `json:"metrics"`
}

// Evaluate is the pure tier function (unit-testable with fake metrics).
// Unknown (-1) metrics are skipped, never treated as zero.
func Evaluate(m Metrics, t Thresholds) Decision {
	t = t.WithDefaults()
	level := Normal
	var reasons []string
	raise := func(l Level, why string) {
		if l > level {
			level = l
		}
		reasons = append(reasons, why)
	}
	if m.TotalBytes > 0 && m.AvailableBytes >= 0 {
		pct := float64(m.AvailableBytes) / float64(m.TotalBytes) * 100
		switch {
		case pct < t.DangerAvailPct:
			raise(Danger, fmt.Sprintf("available memory %.1f%% < danger %.1f%%", pct, t.DangerAvailPct))
		case pct < t.WarningAvailPct:
			raise(Warning, fmt.Sprintf("available memory %.1f%% < warning %.1f%%", pct, t.WarningAvailPct))
		}
	}
	if m.AvailableBytes >= 0 {
		switch {
		case t.DangerAvailBytes > 0 && m.AvailableBytes < t.DangerAvailBytes:
			raise(Danger, "available bytes below danger floor")
		case t.WarningAvailByte > 0 && m.AvailableBytes < t.WarningAvailByte:
			raise(Warning, "available bytes below warning floor")
		}
	}
	if m.CommitLimitBytes > 0 && m.CommitUsedBytes >= 0 {
		pct := float64(m.CommitUsedBytes) / float64(m.CommitLimitBytes) * 100
		switch {
		case pct >= t.DangerCommitPct:
			raise(Danger, fmt.Sprintf("commit %.1f%% >= danger %.1f%%", pct, t.DangerCommitPct))
		case pct >= t.WarningCommitPct:
			raise(Warning, fmt.Sprintf("commit %.1f%% >= warning %.1f%%", pct, t.WarningCommitPct))
		}
	}
	if m.ProcessRSSBytes >= 0 {
		switch {
		case t.ProcessRSSDangMB > 0 && m.ProcessRSSBytes >= t.ProcessRSSDangMB<<20:
			raise(Danger, "process RSS above danger limit")
		case t.ProcessRSSWarnMB > 0 && m.ProcessRSSBytes >= t.ProcessRSSWarnMB<<20:
			raise(Warning, "process RSS above warning limit")
		}
	}
	if m.DiskTotalBytes > 0 && m.DiskFreeBytes >= 0 {
		pct := float64(m.DiskFreeBytes) / float64(m.DiskTotalBytes) * 100
		switch {
		case pct < t.DiskDangFreePct:
			raise(Danger, fmt.Sprintf("disk free %.1f%% < danger %.1f%%", pct, t.DiskDangFreePct))
		case pct < t.DiskWarnFreePct:
			raise(Warning, fmt.Sprintf("disk free %.1f%% < warning %.1f%%", pct, t.DiskWarnFreePct))
		}
	}
	return Decision{Level: level, AllowDispatch: level != Danger,
		Reasons: reasons, Metrics: m}
}

// Collector supplies metrics; tests inject fakes.
type Collector func() (Metrics, error)

// Gate is a stateful gate with hysteresis: it enters Danger
// immediately but only leaves Danger after RecoverSamples consecutive
// non-danger samples, so dispatch does not flap at the boundary.
type Gate struct {
	mu             sync.Mutex
	thresholds     Thresholds
	collect        Collector
	recoverSamples int
	level          Level
	goodStreak     int
	last           Decision
}

func NewGate(t Thresholds, collect Collector) (*Gate, error) {
	if err := t.Validate(); err != nil {
		return nil, err
	}
	if collect == nil {
		collect = func() (Metrics, error) { return Collect("") }
	}
	return &Gate{thresholds: t.WithDefaults(), collect: collect,
		recoverSamples: 3}, nil
}

// Sample collects and evaluates, applying hysteresis.
func (g *Gate) Sample() (Decision, error) {
	m, err := g.collect()
	if err != nil {
		return Decision{}, err
	}
	return g.Observe(m), nil
}

// Observe folds one sample into the gate state.
func (g *Gate) Observe(m Metrics) Decision {
	g.mu.Lock()
	defer g.mu.Unlock()
	d := Evaluate(m, g.thresholds)
	switch {
	case d.Level == Danger:
		g.level, g.goodStreak = Danger, 0
	case g.level == Danger:
		g.goodStreak++
		if g.goodStreak >= g.recoverSamples {
			g.level, g.goodStreak = d.Level, 0
		} else {
			// Still gated: report Danger until recovery is proven.
			d.Level, d.AllowDispatch = Danger, false
			d.Reasons = append(d.Reasons, "recovering: awaiting consecutive healthy samples")
		}
	default:
		g.level = d.Level
	}
	g.last = d
	return d
}

// Level returns the current gated level.
func (g *Gate) Level() Level {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.level
}

// Last returns the most recent decision.
func (g *Gate) Last() Decision {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.last
}

// LeverThresholds is the production gate tuning for the target
// PC (M10: the overrides live here, not as hard-coded edits in
// compose). The local model intentionally occupies ~30/31.8GB,
// so available RAM sits near 5% by design: danger must protect
// only the last ~1GB, not pause dispatch forever.
func LeverThresholds(daemonRSSHardMB int64) Thresholds {
	t := DefaultThresholds()
	t.WarningAvailPct = 8
	t.DangerAvailPct = 1
	t.WarningCommitPct = 92
	t.DangerCommitPct = 99
	t.ProcessRSSDangMB = daemonRSSHardMB
	return t
}

// DispatchAllowed is the dispatch gate verdict (M9: the
// fail semantics moved out of compose). Sampling failure is
// explicit, never a zero-value Decision that blocks everything
// with a blank reason: with no prior decision it fails OPEN (a
// broken collector must not brick all dispatch; onSampleError
// reports it, throttling is the caller's), and with a prior
// danger decision it stays CLOSED on that last known state
// until sampling recovers. A stale last decision (>20s, e.g.
// the background sampler died) is re-sampled fresh.
func (g *Gate) DispatchAllowed(onSampleError func(error)) (bool, string) {
	dec := g.Last()
	sampleErr := ""
	if dec.Metrics.At.IsZero() || time.Since(dec.Metrics.At) > 20*time.Second {
		d, err := g.Sample()
		if err != nil {
			if onSampleError != nil {
				onSampleError(err)
			}
			if dec.Metrics.At.IsZero() {
				return true, "" // fail open: nothing known, collector broken
			}
			sampleErr = err.Error() // fall through on last known decision
		} else {
			dec = d
		}
	}
	if !dec.AllowDispatch {
		reason := ""
		for i, r := range dec.Reasons {
			if i > 0 {
				reason += "; "
			}
			reason += r
		}
		if reason == "" {
			reason = "resource level danger"
		}
		if sampleErr != "" {
			reason += "; latest sample failed: " + sampleErr
		}
		return false, "resource danger: " + reason
	}
	return true, ""
}
