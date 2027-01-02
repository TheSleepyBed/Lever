// On-demand screenshot capture/save. Split from manager.go;
// same package, no behaviour change.
package browser

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/png"
	"lever/internal/infrastructure/errcode"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Capture status values for ScreenshotMeta.CaptureStatus.
const (
	// CaptureOK: a real (policy-passing) page was captured.
	CaptureOK = "ok"
	// CaptureErrorPage: Chromium's chrome-error page was
	// captured; NetError/FinalURL describe the failure and URL
	// is the attempted target. The frame is evidence of the
	// failure, not page content from the target.
	CaptureErrorPage = "error_page"
	// CaptureFailed: no frame; TruncateReason says why.
	CaptureFailed = "failed"
)

// ScreenshotMeta describes one on-demand screenshot.
type ScreenshotMeta struct {
	URL            string    `json:"url"`
	Title          string    `json:"title"`
	Bytes          int       `json:"bytes"`
	Format         string    `json:"format"`
	MIME           string    `json:"mime,omitempty"`
	Width          int       `json:"width,omitempty"`
	Height         int       `json:"height,omitempty"`
	Captured       time.Time `json:"captured_at"`
	Streaming      bool      `json:"streaming"` // always false
	Grid           bool      `json:"grid,omitempty"`
	GridStep       int       `json:"grid_step,omitempty"`
	ViewportW      int       `json:"viewport_width,omitempty"`
	ViewportH      int       `json:"viewport_height,omitempty"`
	SessionID      string    `json:"session_id,omitempty"`
	Truncated      bool      `json:"truncated,omitempty"`
	TruncateReason string    `json:"truncate_reason,omitempty"`
	// CaptureStatus: ok | error_page | failed. FinalURL is
	// where the page actually is (chrome-error://… on the
	// error page, sanitised http/https otherwise); URL stays
	// the attempted target on the error page. NetError is the
	// structured network error (net::ERR_…) on error_page.
	CaptureStatus string `json:"capture_status,omitempty"`
	FinalURL      string `json:"final_url,omitempty"`
	NetError      string `json:"net_error,omitempty"`
}

// Screenshot captures one PNG frame of the main session for the
// frontend. There is no screencast/streaming path.
func (m *Manager) Screenshot(ctx context.Context) ([]byte, ScreenshotMeta, error) {
	return m.ScreenshotAs(ctx, OwnerFrontend, "")
}

// ScreenshotAs captures one frame of owner's session (raw bytes,
// capture cap only; model delivery applies fitModelImage).
func (m *Manager) ScreenshotAs(ctx context.Context, owner Owner, sessionID string) ([]byte, ScreenshotMeta, error) {
	var out []byte
	var meta ScreenshotMeta
	_, err := m.withSession(ctx, owner, sessionID, "browser_screenshot",
		func(ctx context.Context, cdp *cdpClient, sess *browserSession) (*Snapshot, error) {
			res, err := m.captureScreenshot(ctx, cdp, sess, false)
			if err != nil {
				return nil, err
			}
			out, meta = res.PNG, res.Meta
			return nil, nil
		})
	if err != nil {
		return nil, meta, err
	}
	m.appendLog(ActionLogEntry{Action: "screenshot", SessionID: meta.SessionID, OK: true,
		URL: meta.URL, Detail: fmt.Sprintf("%d bytes png %dx%d, single frame", len(out), meta.Width, meta.Height)})
	return out, meta, nil
}

// captureScreenshot grabs one frame; caller holds sess sem and
// has ensured the target. Meta URL/title are read at capture
// time, never copied from a stale snapshot.
func (m *Manager) captureScreenshot(ctx context.Context, cdp *cdpClient, sess *browserSession, grid bool) (*ScreenshotResult, error) {
	cdpSessionID, _, _ := sess.cdpIDs()
	// Judge the page state first (final_url / net_error),
	// independent of any DOM snapshot: Chromium's own error
	// page (chrome-error://) is capturable — it is
	// browser-generated UI naming the attempted URL and the
	// network error, not page content from a forbidden
	// target — and screenshotting exactly that stuck state is
	// what the agent is told to do on navigation failure.
	// Every other URL still goes through enforceCurrentURL,
	// so a redirect into a private target is blanked and
	// refused before any frame is taken (the error-page
	// exception never relaxes private-net interception).
	// A failed location read refuses the capture: without
	// knowing where the page is, no frame may leave.
	var current string
	if err := cdp.evaluate(ctx, cdpSessionID, `JSON.stringify(location.href)`, &current); err != nil {
		return nil, err
	}
	onErrorPage := strings.HasPrefix(current, "chrome-error://")
	if !onErrorPage {
		if err := m.enforceCurrentURL(ctx, cdp, sess, "screenshot"); err != nil {
			return nil, err
		}
	}
	raw, err := cdp.call(ctx, cdpSessionID, "Page.captureScreenshot", map[string]any{
		"format": "png", "captureBeyondViewport": false,
	})
	if err != nil {
		m.appendLog(ActionLogEntry{Action: "screenshot", SessionID: sess.id, OK: false, Code: errCode(err)})
		return nil, err
	}
	var res struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || res.Data == "" {
		return nil, &Error{Code: errcode.BrowserCDPError, Message: "screenshot returned no data"}
	}
	pngBytes, err := base64.StdEncoding.DecodeString(res.Data)
	if err != nil {
		return nil, &Error{Code: errcode.BrowserCDPError, Message: "screenshot data is not base64"}
	}
	if len(pngBytes) > maxCaptureBytes {
		return nil, &Error{Code: errcode.BrowserScreenshotTooLarge,
			Message: fmt.Sprintf("screenshot is %d bytes, exceeds capture limit %d", len(pngBytes), maxCaptureBytes)}
	}
	meta := ScreenshotMeta{Bytes: len(pngBytes), Format: "png", MIME: "image/png",
		Captured: time.Now(), Streaming: false, Grid: grid, SessionID: sess.id,
		CaptureStatus: CaptureOK}
	var loc struct {
		URL   string `json:"url"`
		Title string `json:"title"`
	}
	if err := cdp.evaluate(ctx, cdpSessionID,
		`JSON.stringify({url: location.href, title: document.title || ''})`, &loc); err == nil {
		meta.URL = sanitizeHref(loc.URL)
		meta.Title = cleanPageText(loc.Title, 200)
		meta.FinalURL = finalURLFor(loc.URL)
		if onErrorPage {
			meta.CaptureStatus = CaptureErrorPage
			meta.FinalURL = finalURLFor(current)
			meta.URL = ""
			meta.NetError = sess.netErrorValue()
			if meta.NetError != "" {
				// We recorded this navigation failure ourselves
				// (Page.navigate errorText): sess.url is the
				// attempted target. Report it (not
				// chrome-error://) only when it passes the
				// literal policy (scheme/host/allowlist; DNS
				// was checked at navigate time) — a private
				// target is never echoed back as if approved.
				attempted := sess.info().URL
				pol := m.Policy()
				pol.DisableDNSCheck = true
				if attempted != "" {
					if _, err := pol.ValidateNavigationURL(ctx, attempted); err == nil {
						meta.URL = sanitizeHref(attempted)
					}
				}
			} else {
				// Failure did not come through Page.navigate
				// errorText (click/redirect): sess.url is the
				// previous page, not the attempted target, so
				// URL stays empty rather than mislabelled.
				// Read only the ERR_* token off the
				// browser-generated page.
				meta.NetError = extractNetError(ctx, cdp, cdpSessionID)
			}
		} else {
			sess.setNetError("")
			sess.infoMu.Lock()
			sess.url, sess.title = loc.URL, meta.Title
			sess.infoMu.Unlock()
		}
	} else if onErrorPage {
		// Frame is captured; still report the structured state
		// judged before capture.
		meta.CaptureStatus = CaptureErrorPage
		meta.FinalURL = finalURLFor(current)
		meta.NetError = sess.netErrorValue()
	}
	out := &ScreenshotResult{PNG: pngBytes, MIME: "image/png", Meta: meta}
	if cfg, err := pngDecodeConfig(pngBytes); err == nil {
		out.Width, out.Height = cfg.Width, cfg.Height
		out.Meta.Width, out.Meta.Height = cfg.Width, cfg.Height
	}
	return out, nil
}

// finalURLFor renders where the page actually is, safe to
// report: http/https sanitised (no query/fragment/credentials),
// about:blank and chrome-error:// verbatim minus any
// query/fragment, anything else empty.
func finalURLFor(raw string) string {
	if raw == "about:blank" {
		return raw
	}
	if strings.HasPrefix(raw, "chrome-error://") {
		if u, err := url.Parse(raw); err == nil {
			u.RawQuery, u.Fragment, u.User = "", "", nil
			return u.String()
		}
		return "chrome-error://chromewebdata/"
	}
	return sanitizeHref(raw)
}

var netErrorRE = regexp.MustCompile(`(?:net::)?ERR_[A-Z0-9_]+`)

// extractNetError reads the ERR_* token from Chromium's error
// page body. Only the token leaves — never the page text.
func extractNetError(ctx context.Context, cdp *cdpClient, cdpSessionID string) string {
	var text string
	js := `JSON.stringify((() => { /*lever-error-page*/ return (document.body && document.body.innerText || '').slice(0, 2000); })())`
	if err := cdp.evaluate(ctx, cdpSessionID, js, &text); err != nil {
		return ""
	}
	return netErrorRE.FindString(text)
}

// attachModelImage fits a captured frame for model delivery and
// attaches it to snap (base64 + meta). Over-cap frames are
// downscaled; still-over-cap frames set Truncated with a reason
// on both the result and the snapshot — never a silent drop.
func attachModelImage(snap *Snapshot, res *ScreenshotResult) {
	fitted, w, h, truncated, reason := fitModelImage(res.PNG)
	meta := res.Meta
	meta.Truncated = truncated
	meta.TruncateReason = reason
	if !truncated {
		meta.Bytes = len(fitted)
		meta.Width, meta.Height = w, h
		snap.ImageBase64 = base64.StdEncoding.EncodeToString(fitted)
		snap.ImageMIME = "image/png"
	} else {
		snap.ImageBase64 = ""
		snap.ImageMIME = ""
	}
	snap.Screenshot = &meta
	if meta.Grid {
		snap.Grid = &meta
	}
}

// SaveScreenshot writes one screenshot under dir (0600).
func (m *Manager) SaveScreenshot(ctx context.Context, dir string) (string, ScreenshotMeta, error) {
	pngBytes, meta, err := m.Screenshot(ctx)
	if err != nil {
		return "", meta, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", meta, err
	}
	name := "browser-" + meta.Captured.Format("20060102-150405") + ".png"
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, pngBytes, 0o600); err != nil {
		return "", meta, err
	}
	return path, meta, nil
}

func pngDecodeConfig(b []byte) (struct{ Width, Height int }, error) {
	cfg, err := png.DecodeConfig(bytes.NewReader(b))
	return struct{ Width, Height int }{cfg.Width, cfg.Height}, err
}
