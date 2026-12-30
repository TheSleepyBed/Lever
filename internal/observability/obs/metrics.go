package obs

import (
	"math"
	"sort"
	"strings"
	"sync"
	"time"
)

// Metrics is a tiny in-process metrics registry: labelled counters and
// histograms with an approximate p90, plus process RSS and uptime in
// every Snapshot. It is deliberately not Prometheus-shaped; Snapshot
// returns plain JSON-marshalable maps for /api/metrics and for the
// scheduler's admission control.
//
// Histogram p90 approximation: observations are bucketed by magnitude
// with a bucket width factor of 2^(1/4) (~1.19), so the reported p90
// (the upper bound of the bucket containing the 90th percentile) is
// within ~19% above the true value for positive observations, with no
// per-observation storage. Negative and zero observations are bucketed
// separately and ordered correctly.
type Metrics struct {
	mu         sync.Mutex
	startedAt  time.Time
	counters   map[string]*counter
	histograms map[string]*histogram
}

type counter struct {
	value uint64
}

type histogram struct {
	count uint64
	sum   float64
	min   float64
	max   float64
	neg   map[int]uint64 // bucket index of |v| for v < 0
	zero  uint64
	pos   map[int]uint64 // bucket index of v for v > 0
}

func NewMetrics() *Metrics {
	return &Metrics{
		startedAt:  time.Now(),
		counters:   make(map[string]*counter),
		histograms: make(map[string]*histogram),
	}
}

// seriesKey renders name + sorted labels canonically: name{k1=v1,k2=v2}.
func seriesKey(name string, labels map[string]string) string {
	if len(labels) == 0 {
		return name
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(name)
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(labels[k])
	}
	b.WriteByte('}')
	return b.String()
}

// Inc increments the counter name{labels} by one.
func (m *Metrics) Inc(name string, labels map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := seriesKey(name, labels)
	c, ok := m.counters[key]
	if !ok {
		c = &counter{}
		m.counters[key] = c
	}
	c.value++
}

// bucketIndex maps a positive magnitude to its bucket: bucket i covers
// [2^(i/4), 2^((i+1)/4)).
func bucketIndex(v float64) int {
	return int(math.Floor(math.Log2(v) * 4))
}

func bucketUpper(i int) float64 { return math.Pow(2, float64(i+1)/4) }
func bucketLower(i int) float64 { return math.Pow(2, float64(i)/4) }

// Observe records one histogram observation. NaN/Inf observations are
// ignored (they would poison sum/min/max irreversibly).
func (m *Metrics) Observe(name string, v float64, labels map[string]string) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := seriesKey(name, labels)
	h, ok := m.histograms[key]
	if !ok {
		h = &histogram{min: v, max: v, neg: make(map[int]uint64), pos: make(map[int]uint64)}
		m.histograms[key] = h
	}
	h.count++
	h.sum += v
	if v < h.min {
		h.min = v
	}
	if v > h.max {
		h.max = v
	}
	switch {
	case v < 0:
		h.neg[bucketIndex(-v)]++
	case v == 0:
		h.zero++
	default:
		h.pos[bucketIndex(v)]++
	}
}

// p90 returns the approximate 90th percentile: the upper bound of the
// bucket in which the ceil(0.9*count)-th observation (in sorted order)
// falls. For a negative bucket the upper bound is the edge closest to
// zero. Caller must hold m.mu.
func (h *histogram) p90() float64 {
	if h.count == 0 {
		return 0
	}
	target := uint64(math.Ceil(0.9 * float64(h.count)))
	var seen uint64
	// Negatives first, largest magnitude (most negative) first.
	negIdx := make([]int, 0, len(h.neg))
	for i := range h.neg {
		negIdx = append(negIdx, i)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(negIdx)))
	for _, i := range negIdx {
		seen += h.neg[i]
		if seen >= target {
			return -bucketLower(i)
		}
	}
	seen += h.zero
	if seen >= target {
		return 0
	}
	posIdx := make([]int, 0, len(h.pos))
	for i := range h.pos {
		posIdx = append(posIdx, i)
	}
	sort.Ints(posIdx)
	for _, i := range posIdx {
		seen += h.pos[i]
		if seen >= target {
			return bucketUpper(i)
		}
	}
	return h.max
}

// Snapshot returns a JSON-marshalable view:
//
//	{
//	  "process_rss_bytes": int64,   // real RSS on Linux/Windows, see rss_*.go
//	  "uptime_s":          float64,
//	  "counters":          {"name{k=v}": uint64, ...},
//	  "histograms":        {"name{k=v}": {"count","sum","avg","p90","min","max"}, ...},
//	}
func (m *Metrics) Snapshot() map[string]any {
	m.mu.Lock()
	counters := make(map[string]uint64, len(m.counters))
	for k, c := range m.counters {
		counters[k] = c.value
	}
	histograms := make(map[string]any, len(m.histograms))
	for k, h := range m.histograms {
		avg := 0.0
		if h.count > 0 {
			avg = h.sum / float64(h.count)
		}
		histograms[k] = map[string]any{
			"count": h.count,
			"sum":   h.sum,
			"avg":   avg,
			"p90":   h.p90(),
			"min":   h.min,
			"max":   h.max,
		}
	}
	m.mu.Unlock()
	return map[string]any{
		"process_rss_bytes": processRSSBytes(),
		"uptime_s":          time.Since(m.startedAt).Seconds(),
		"counters":          counters,
		"histograms":        histograms,
	}
}
