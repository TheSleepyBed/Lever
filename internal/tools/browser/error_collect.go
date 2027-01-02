package browser

// Browser error collection (adapter boundary): CDP console/log
// errors, network failures, HTTP error statuses and Page.navigate
// errorText are classified here into obs.Record{Kind:
// obs.KindBrowserError} and handed to the sink compose injects
// (the observability Recorder). Nothing in handlers/api/compose
// knows CDP event shapes; compose only wires Config.ErrorSink.
//
// Trace: async CDP events carry no context, so the collector
// stamps the trace of the most recent browser action (noted from
// that action's ctx in ensureStartedLocked — executor puts
// workflow/node ids there). That is best-effort attribution: an
// error the page logs after the action returns still names that
// action's chain, and an action with no trace clears the stamp
// rather than inheriting a stale one. Page.navigate errorText is
// synchronous, so it uses its own ctx trace exactly. Ids are
// never minted here; unknown stays empty.
//
// Volume: a page can console.error in a loop. Collection is
// bounded three ways — identical records deduped inside a short
// window, a hard per-window record cap (excess counted as
// suppressed and reported on the next admitted record), and
// oversized event params dropped unparsed. handleEvent runs on
// the CDP readLoop goroutine: it does bounded JSON parsing plus
// Recorder.Add (ring append + non-blocking persist hand-off), so
// it never blocks on IO and cannot stall in-flight CDP calls; it
// takes only the collector mutex, never Manager.mu (R04-15).

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"lever/internal/infrastructure/errcode"
	"lever/internal/observability/obs"
)

const (
	maxBrowserErrorDetail   = 200
	maxBrowserEventParams   = 256 << 10
	maxTrackedRequests      = 512
	browserErrorWindow      = 10 * time.Second
	maxBrowserErrorsPerWin  = 60
	browserErrorDedupWindow = 2 * time.Second
)

// errorCollector classifies CDP events into browser_error records
// and forwards them to sink (nil sink = collection off; the
// Log/Network CDP domains are then not even enabled).
type errorCollector struct {
	sink func(obs.Record)

	mu          sync.Mutex
	trace       obs.Trace
	windowStart time.Time
	windowCount int
	suppressed  int
	lastKey     string
	lastAt      time.Time
	reqURLs     map[string]string // requestId -> sanitized URL, for loadingFailed
}

func newErrorCollector(sink func(obs.Record)) *errorCollector {
	return &errorCollector{sink: sink, reqURLs: map[string]string{}}
}

func (c *errorCollector) enabled() bool { return c != nil && c.sink != nil }

// noteTrace stamps the current action's trace for async events.
// A ctx without a trace clears the stamp (no stale attribution).
func (c *errorCollector) noteTrace(ctx context.Context) {
	if c == nil {
		return
	}
	tr, _ := obs.TraceFrom(ctx)
	c.mu.Lock()
	c.trace = tr
	c.mu.Unlock()
}

// handleEvent is the CDP readLoop entry point. See file header
// for the non-blocking contract.
func (c *errorCollector) handleEvent(method string, params json.RawMessage) {
	if !c.enabled() || len(params) > maxBrowserEventParams {
		return
	}
	switch method {
	case "Network.requestWillBeSent":
		var p struct {
			RequestID string `json:"requestId"`
			Request   struct {
				URL string `json:"url"`
			} `json:"request"`
		}
		if json.Unmarshal(params, &p) == nil && p.RequestID != "" {
			if clean := sanitizeHref(p.Request.URL); clean != "" {
				c.mu.Lock()
				if len(c.reqURLs) >= maxTrackedRequests {
					// Bounded: drop the whole map rather than
					// tracking eviction order for a diagnostic.
					c.reqURLs = map[string]string{}
				}
				c.reqURLs[p.RequestID] = clean
				c.mu.Unlock()
			}
		}
		return
	case "Network.loadingFinished":
		var p struct {
			RequestID string `json:"requestId"`
		}
		if json.Unmarshal(params, &p) == nil {
			c.mu.Lock()
			delete(c.reqURLs, p.RequestID)
			c.mu.Unlock()
		}
		return
	case "Runtime.consoleAPICalled", "Log.entryAdded",
		"Network.loadingFailed", "Network.responseReceived":
		// classified below
	default:
		return
	}
	// Cheap pre-admit: once the window cap is hit, drop without
	// parsing so a console flood cannot tax the readLoop either.
	if c.overLimit() {
		c.mu.Lock()
		c.suppressed++
		c.mu.Unlock()
		return
	}
	reqURL := ""
	if method == "Network.loadingFailed" {
		var p struct {
			RequestID string `json:"requestId"`
		}
		if json.Unmarshal(params, &p) == nil {
			c.mu.Lock()
			reqURL = c.reqURLs[p.RequestID]
			delete(c.reqURLs, p.RequestID)
			c.mu.Unlock()
		}
	}
	rec, ok := classifyBrowserEvent(method, params, reqURL)
	if !ok {
		return
	}
	c.mu.Lock()
	rec.Trace = c.trace
	c.mu.Unlock()
	c.emit(rec, true)
}

// recordNavigation records a Page.navigate errorText failure with
// the navigation's own ctx trace. Action-rate (serialised by
// Manager.mu), so it bypasses the event throttle.
func (c *errorCollector) recordNavigation(ctx context.Context, rawURL, errorText string) {
	if !c.enabled() {
		return
	}
	tr, _ := obs.TraceFrom(ctx)
	detail := errorText
	if clean := sanitizeHref(rawURL); clean != "" {
		detail = errorText + " " + clean
	}
	c.emit(obs.Record{
		Kind:      obs.KindBrowserError,
		Name:      "navigation",
		Status:    "failed",
		ErrorCode: errcode.BrowserNavigationFailed,
		Detail:    redactDetail(detail, maxBrowserErrorDetail),
		Trace:     tr,
	}, false)
}

// overLimit reports whether the current window's cap is reached.
func (c *errorCollector) overLimit() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rollWindowLocked(time.Now())
	return c.windowCount >= maxBrowserErrorsPerWin
}

func (c *errorCollector) rollWindowLocked(now time.Time) {
	if c.windowStart.IsZero() || now.Sub(c.windowStart) >= browserErrorWindow {
		c.windowStart = now
		c.windowCount = 0
	}
}

// emit applies dedup + window cap (when throttle) and forwards
// to the sink outside the collector mutex.
func (c *errorCollector) emit(rec obs.Record, throttle bool) {
	now := time.Now()
	c.mu.Lock()
	if throttle {
		c.rollWindowLocked(now)
		key := rec.Name + "|" + rec.ErrorCode + "|" + rec.Detail
		if key == c.lastKey && now.Sub(c.lastAt) < browserErrorDedupWindow {
			c.suppressed++
			c.mu.Unlock()
			return
		}
		if c.windowCount >= maxBrowserErrorsPerWin {
			c.suppressed++
			c.mu.Unlock()
			return
		}
		c.lastKey = key
		c.lastAt = now
		c.windowCount++
	}
	if c.suppressed > 0 {
		rec.Detail = truncateStr(fmt.Sprintf("%s (+%d suppressed)",
			rec.Detail, c.suppressed), maxBrowserErrorDetail)
		c.suppressed = 0
	}
	sink := c.sink
	c.mu.Unlock()
	sink(rec)
}

// suppressedCount is for tests/diagnostics of the throttle itself.
func (c *errorCollector) suppressedCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.suppressed
}

// classifyBrowserEvent maps one CDP event to a browser_error
// record, or ok=false when the event is not an error worth
// recording (console.log/info, HTTP <400, cancelled loads).
// Warnings are recorded with Status "warning" and no ErrorCode,
// so Summary error counts and errors=1 stay error-only.
// reqURL is the sanitized URL tracked for a loadingFailed
// requestId ("" when unknown — left out, never guessed).
// Detail is capped and URLs are query/fragment-stripped: console
// text is page-generated, so it is truncated hard before it
// reaches the operator-only diagnostics record.
func classifyBrowserEvent(method string, params json.RawMessage, reqURL string) (obs.Record, bool) {
	base := obs.Record{Kind: obs.KindBrowserError, Status: "failed"}
	switch method {
	case "Runtime.consoleAPICalled":
		var p struct {
			Type string `json:"type"`
			Args []struct {
				Value       json.RawMessage `json:"value"`
				Description string          `json:"description"`
			} `json:"args"`
		}
		if json.Unmarshal(params, &p) != nil {
			return base, false
		}
		switch p.Type {
		case "error", "assert":
			base.ErrorCode = errcode.BrowserConsoleError
		case "warning":
			base.Status = "warning"
		default:
			return base, false
		}
		base.Name = "console"
		var parts []string
		for i, a := range p.Args {
			if i >= 8 {
				break
			}
			var s string
			if json.Unmarshal(a.Value, &s) == nil && s != "" {
				parts = append(parts, s)
			} else if len(a.Value) > 0 && string(a.Value) != "null" {
				parts = append(parts, string(a.Value))
			} else if a.Description != "" {
				parts = append(parts, a.Description)
			}
		}
		base.Detail = redactDetail(strings.Join(parts, " "), maxBrowserErrorDetail)
		return base, true
	case "Log.entryAdded":
		var p struct {
			Entry struct {
				Level string `json:"level"`
				Text  string `json:"text"`
				URL   string `json:"url"`
			} `json:"entry"`
		}
		if json.Unmarshal(params, &p) != nil {
			return base, false
		}
		switch p.Entry.Level {
		case "error":
			base.ErrorCode = errcode.BrowserConsoleError
		case "warning":
			base.Status = "warning"
		default:
			return base, false
		}
		base.Name = "log"
		detail := p.Entry.Text
		if clean := sanitizeHref(p.Entry.URL); clean != "" {
			detail += " " + clean
		}
		base.Detail = redactDetail(detail, maxBrowserErrorDetail)
		return base, true
	case "Network.loadingFailed":
		var p struct {
			ErrorText string `json:"errorText"`
			Type      string `json:"type"`
			Canceled  bool   `json:"canceled"`
		}
		if json.Unmarshal(params, &p) != nil || p.Canceled {
			return base, false
		}
		base.Name = "network_failed"
		base.ErrorCode = errcode.BrowserNetworkFailed
		detail := p.ErrorText
		if p.Type != "" {
			detail += " (" + p.Type + ")"
		}
		if reqURL != "" {
			detail += " " + reqURL
		}
		base.Detail = redactDetail(detail, maxBrowserErrorDetail)
		return base, true
	case "Network.responseReceived":
		var p struct {
			Response struct {
				URL        string `json:"url"`
				Status     int    `json:"status"`
				StatusText string `json:"statusText"`
			} `json:"response"`
		}
		if json.Unmarshal(params, &p) != nil || p.Response.Status < 400 {
			return base, false
		}
		base.Name = "http_status"
		base.ErrorCode = errcode.BrowserHTTPError
		detail := fmt.Sprintf("%d %s", p.Response.Status, p.Response.StatusText)
		if clean := sanitizeHref(p.Response.URL); clean != "" {
			detail += " " + clean
		}
		base.Detail = redactDetail(detail, maxBrowserErrorDetail)
		return base, true
	}
	return base, false
}
