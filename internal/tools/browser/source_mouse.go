package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"lever/internal/infrastructure/errcode"
	"strings"
	"time"
)

// Source lookup, absolute-coordinate mouse and grid screenshots:
// the vision-model path. Flow: browser_screenshot_grid -> model
// reads coordinates off the grid -> browser_mouse click (x,y).
// browser_source is the text-mode fallback: find elements by CSS
// selector or visible text and get their centre coordinates.
// Page-derived text/attributes are untrusted external data, exactly
// like snapshot element text; input values are never returned.

const (
	maxSourceMatches   = 20
	defaultSourceLimit = 10
	gridStepPx         = 100
)

// SourceMatch is one DOM element found by browser_source.
type SourceMatch struct {
	Tag     string            `json:"tag"`
	Text    string            `json:"text,omitempty"`
	Attrs   map[string]string `json:"attrs,omitempty"`
	X       float64           `json:"x"` // bounding box, viewport coords
	Y       float64           `json:"y"`
	Width   float64           `json:"width"`
	Height  float64           `json:"height"`
	CenterX float64           `json:"center_x"`
	CenterY float64           `json:"center_y"`
	Visible bool              `json:"visible"`
}

// SourceResult is the browser_source return value.
type SourceResult struct {
	Selector  string        `json:"selector,omitempty"`
	Text      string        `json:"text,omitempty"`
	Matches   []SourceMatch `json:"matches"`
	Total     int           `json:"total_matches"`
	Truncated bool          `json:"truncated,omitempty"`
	ViewportW int           `json:"viewport_width"`
	ViewportH int           `json:"viewport_height"`
	Untrusted bool          `json:"untrusted"`
	Warning   string        `json:"warning"`
}

// MouseResult describes one browser_mouse action.
type MouseResult struct {
	Action string  `json:"action"`
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	ToX    float64 `json:"to_x,omitempty"`
	ToY    float64 `json:"to_y,omitempty"`
	Target string  `json:"target,omitempty"` // element under point, untrusted
}

type viewport struct {
	Width  int     `json:"width"`
	Height int     `json:"height"`
	DPR    float64 `json:"dpr"`
}

func (m *Manager) viewportSession(ctx context.Context, cdp *cdpClient, sess *browserSession) (viewport, error) {
	var vp viewport
	js := `JSON.stringify({width: window.innerWidth, height: window.innerHeight, dpr: window.devicePixelRatio || 1})`
	cdpSessionID, _, _ := sess.cdpIDs()
	if err := cdp.evaluate(ctx, cdpSessionID, js, &vp); err != nil {
		return vp, err
	}
	if vp.Width <= 0 || vp.Height <= 0 {
		return vp, &Error{Code: errcode.BrowserNoViewport, Message: "could not read viewport size", Retryable: true}
	}
	return vp, nil
}

// Source finds DOM elements by CSS selector and/or visible text.
// Exactly one of selector/text is used (selector wins). Matches are
// capped; attribute values are summaries only (no input values, no
// cookies, href query/fragment stripped).
// Source is the frontend/main-session wrapper.
func (m *Manager) Source(ctx context.Context, selector, text string, limit int) (*SourceResult, error) {
	var out *SourceResult
	_, err := m.withSession(ctx, OwnerFrontend, "", "browser_source",
		func(ctx context.Context, cdp *cdpClient, sess *browserSession) (*Snapshot, error) {
			res, err := m.sourceSession(ctx, cdp, sess, selector, text, limit)
			out = res
			return nil, err
		})
	return out, err
}

func (m *Manager) sourceSession(ctx context.Context, cdp *cdpClient, sess *browserSession, selector, text string, limit int) (*SourceResult, error) {
	selector = strings.TrimSpace(selector)
	text = strings.TrimSpace(text)
	if selector == "" && text == "" {
		return nil, &Error{Code: errcode.BrowserBadSourceQuery, Message: "browser_source needs a selector or text"}
	}
	if len(selector) > 500 || len(text) > 200 {
		return nil, &Error{Code: errcode.BrowserBadSourceQuery, Message: "selector/text too long"}
	}
	if limit <= 0 {
		limit = defaultSourceLimit
	}
	if limit > maxSourceMatches {
		limit = maxSourceMatches
	}
	if err := m.enforceCurrentURL(ctx, cdp, sess, "source"); err != nil {
		return nil, err
	}
	vp, err := m.viewportSession(ctx, cdp, sess)
	if err != nil {
		return nil, err
	}
	selJSON, _ := json.Marshal(selector)
	textJSON, _ := json.Marshal(text)
	js := fmt.Sprintf(`(() => {
  const selector = %s, needle = %s, limit = %d;
  let els = [];
  if (selector) {
    try { els = Array.from(document.querySelectorAll(selector)); }
    catch (e) { return JSON.stringify({error: 'invalid selector: ' + e.message}); }
  } else {
    const all = Array.from(document.querySelectorAll('body *'));
    els = all.filter(el => {
      const t = (el.innerText || '').trim();
      return t && t.includes(needle) && t.length <= needle.length * 4 + 80;
    });
    // Prefer the smallest (most specific) containers first.
    els.sort((a, b) => (a.innerText || '').length - (b.innerText || '').length);
  }
  const total = els.length;
  const out = [];
  for (const el of els.slice(0, limit)) {
    const r = el.getBoundingClientRect();
    const style = getComputedStyle(el);
    const attrs = {};
    for (const k of ['id','class','role','type','name','placeholder','aria-label','title','href']) {
      const v = el.getAttribute && el.getAttribute(k);
      if (v) attrs[k] = String(v).slice(0, 120);
    }
    out.push({
      tag: el.tagName.toLowerCase(),
      text: (el.innerText || '').trim().replace(/\s+/g, ' ').slice(0, 160),
      attrs: attrs,
      x: r.left, y: r.top, width: r.width, height: r.height,
      center_x: r.left + r.width / 2, center_y: r.top + r.height / 2,
      visible: r.width > 0 && r.height > 0 && style.visibility !== 'hidden' && style.display !== 'none'
    });
  }
  return JSON.stringify({matches: out, total: total});
})()`, selJSON, textJSON, limit)
	var payload struct {
		Matches []SourceMatch `json:"matches"`
		Total   int           `json:"total"`
		Error   string        `json:"error"`
	}
	cdpSessionID, _, _ := sess.cdpIDs()
	if err := cdp.evaluate(ctx, cdpSessionID, js, &payload); err != nil {
		m.appendLog(ActionLogEntry{Action: "source", SessionID: sess.id, OK: false, Code: errCode(err)})
		return nil, err
	}
	// The page may have redirected while we read it; re-check
	// before any of its content leaves (R04-02).
	if err := m.enforceCurrentURL(ctx, cdp, sess, "source"); err != nil {
		return nil, err
	}
	if payload.Error != "" {
		m.appendLog(ActionLogEntry{Action: "source", SessionID: sess.id, OK: false, Code: errcode.BrowserBadSelector})
		return nil, &Error{Code: errcode.BrowserBadSelector, Message: truncateStr(payload.Error, 200)}
	}
	if payload.Matches == nil {
		payload.Matches = []SourceMatch{}
	}
	for i := range payload.Matches {
		payload.Matches[i].Text = cleanPageText(payload.Matches[i].Text, 160)
		for k, v := range payload.Matches[i].Attrs {
			payload.Matches[i].Attrs[k] = cleanPageText(v, 120)
		}
		if href, ok := payload.Matches[i].Attrs["href"]; ok {
			if clean := sanitizeHref(href); clean != "" {
				payload.Matches[i].Attrs["href"] = clean
			} else {
				delete(payload.Matches[i].Attrs, "href")
			}
		}
	}
	res := &SourceResult{
		Selector: selector, Text: text, Matches: payload.Matches,
		Total: payload.Total, Truncated: payload.Total > len(payload.Matches),
		ViewportW: vp.Width, ViewportH: vp.Height,
		Untrusted: true,
		Warning:   untrustedWarning + " coordinates are viewport CSS pixels",
	}
	m.appendLog(ActionLogEntry{Action: "source", SessionID: sess.id, OK: true,
		Detail: fmt.Sprintf("%d/%d matches", len(res.Matches), res.Total)})
	return res, nil
}

func validatePoint(vp viewport, x, y float64) error {
	if x < 0 || y < 0 || x >= float64(vp.Width) || y >= float64(vp.Height) {
		return &Error{Code: errcode.BrowserCoordsOutOfViewport,
			Message: fmt.Sprintf("point (%.0f,%.0f) outside viewport %dx%d; use browser_screenshot_grid coordinates", x, y, vp.Width, vp.Height)}
	}
	return nil
}

// elementAtSession describes the element under a viewport point
// for approval classification. ok=false when the probe failed
// or found nothing: click-like actions then fail closed
// (needs approval) instead of waving through (Phase 5).
func (m *Manager) elementAtSession(ctx context.Context, cdp *cdpClient, sess *browserSession, x, y float64) (Element, bool) {
	var el Element
	js := fmt.Sprintf(`(() => { const el = document.elementFromPoint(%v, %v);
		if (!el) return JSON.stringify({});
		const btn = el.closest('button,a,[role="button"],input[type="submit"]') || el;
		return JSON.stringify({tag: btn.tagName.toLowerCase(),
			type: (btn.type || '').toLowerCase(),
			text: (btn.innerText || '').trim().replace(/\s+/g, ' ').slice(0, 120),
			label: (btn.getAttribute('aria-label') || btn.title || '').slice(0, 120),
			href: btn.href || ''}); })()`, x, y)
	cdpSessionID, _, _ := sess.cdpIDs()
	if err := cdp.evaluate(ctx, cdpSessionID, js, &el); err != nil {
		return Element{}, false
	}
	if el.Tag == "" {
		return Element{}, false
	}
	el.Href = sanitizeHref(el.Href)
	el.Text = cleanPageText(el.Text, 120)
	el.Label = cleanPageText(el.Label, 120)
	return el, true
}

// Mouse performs move/click/double_click/drag at absolute viewport
// coordinates (CSS pixels, as read off the grid screenshot).
// Click-like actions on high-risk targets need approved=true, same
// classifier as numbered click. Returns a fresh snapshot with the
// mouse result attached.
// Mouse is the frontend/main-session wrapper.
func (m *Manager) Mouse(ctx context.Context, action string, x, y, toX, toY float64, approved bool) (*Snapshot, error) {
	return m.MouseAs(ctx, OwnerFrontend, "", action, x, y, toX, toY, approved)
}

func (m *Manager) MouseAs(ctx context.Context, owner Owner, sessionID, action string, x, y, toX, toY float64, approved bool) (*Snapshot, error) {
	switch action {
	case "move", "click", "double_click", "drag", "swipe":
	default:
		return nil, &Error{Code: errcode.BrowserBadMouseAction, Message: fmt.Sprintf("mouse action %q not allowed (move/click/double_click/drag/swipe)", action)}
	}
	return m.withSession(ctx, owner, sessionID, "browser_mouse",
		func(ctx context.Context, cdp *cdpClient, sess *browserSession) (*Snapshot, error) {
			return m.mouseSession(ctx, owner, cdp, sess, action, x, y, toX, toY, approved)
		})
}

func (m *Manager) mouseSession(ctx context.Context, owner Owner, cdp *cdpClient, sess *browserSession, action string, x, y, toX, toY float64, approved bool) (*Snapshot, error) {
	if err := m.enforceCurrentURL(ctx, cdp, sess, "mouse"); err != nil {
		return nil, err
	}
	vp, err := m.viewportSession(ctx, cdp, sess)
	if err != nil {
		return nil, err
	}
	if err := validatePoint(vp, x, y); err != nil {
		m.appendLog(ActionLogEntry{Action: "mouse_" + action, SessionID: sess.id, OK: false, Code: errCode(err)})
		return nil, err
	}
	if action == "drag" || action == "swipe" {
		if err := validatePoint(vp, toX, toY); err != nil {
			m.appendLog(ActionLogEntry{Action: "mouse_" + action, SessionID: sess.id, OK: false, Code: errCode(err)})
			return nil, err
		}
	}
	target, probed := m.elementAtSession(ctx, cdp, sess, x, y)
	if action != "move" {
		needs, reason := classifyClick(target)
		if !probed {
			needs, reason = true, "could not identify the element under the click point (fail-closed)"
		}
		if needs {
			pageURL := sess.info().URL
			if err := m.approvalGate(approvalBinding{
				owner: owner, sessionID: sess.id, tool: "browser_mouse",
				argsHash: hashArgs(action, fmt.Sprint(x, y, toX, toY)),
				identity: elementIdentity(target, pageURL),
				reason:   reason, target: target.Tag + " " + target.Text + " " + target.Label,
				pageURL: pageURL,
				replay: func() error {
					_, err := m.MouseAs(context.Background(), owner, sess.id, action, x, y, toX, toY, true)
					return err
				},
			}, approved); err != nil {
				return nil, err
			}
		}
	}
	dispatch := func(evType string, px, py float64, button string, clickCount int) error {
		params := map[string]any{"type": evType, "x": px, "y": py}
		if button != "" {
			params["button"] = button
		}
		if clickCount > 0 {
			params["clickCount"] = clickCount
		}
		cdpSessionID, _, _ := sess.cdpIDs()
		_, err := cdp.call(ctx, cdpSessionID, "Input.dispatchMouseEvent", params)
		return err
	}
	var actErr error
	switch action {
	case "move":
		actErr = dispatch("mouseMoved", x, y, "", 0)
	case "click":
		if actErr = dispatch("mouseMoved", x, y, "", 0); actErr == nil {
			if actErr = dispatch("mousePressed", x, y, "left", 1); actErr == nil {
				actErr = dispatch("mouseReleased", x, y, "left", 1)
			}
		}
	case "double_click":
		for count := 1; count <= 2 && actErr == nil; count++ {
			if actErr = dispatch("mousePressed", x, y, "left", count); actErr == nil {
				actErr = dispatch("mouseReleased", x, y, "left", count)
			}
		}
	case "drag":
		if actErr = dispatch("mouseMoved", x, y, "", 0); actErr == nil {
			if actErr = dispatch("mousePressed", x, y, "left", 1); actErr == nil {
				for i := 1; i <= 5 && actErr == nil; i++ {
					px := x + (toX-x)*float64(i)/5
					py := y + (toY-y)*float64(i)/5
					actErr = dispatch("mouseMoved", px, py, "left", 0)
				}
				if actErr == nil {
					actErr = dispatch("mouseReleased", toX, toY, "left", 1)
				}
			}
		}
	case "swipe":
		actErr = m.swipeInSession(ctx, cdp, sess, x, y, toX, toY)
	}
	if actErr != nil {
		m.appendLog(ActionLogEntry{Action: "mouse_" + action, SessionID: sess.id, OK: false, Code: errCode(actErr)})
		return nil, actErr
	}
	m.appendLog(ActionLogEntry{Action: "mouse_" + action, SessionID: sess.id, OK: true,
		Detail: fmt.Sprintf("(%.0f,%.0f) %s", x, y, truncateStr(target.Text+" "+target.Label, 60))})
	snap, err := m.afterAction(ctx, cdp, sess, "mouse_"+action)
	if err != nil {
		return nil, err
	}
	snap.Mouse = &MouseResult{Action: action, X: x, Y: y, ToX: toX, ToY: toY,
		Target: truncateStr(target.Tag+" "+target.Text+" "+target.Label, 120)}
	return snap, nil
}

// ScreenshotGrid captures one grid PNG frame of the main session
// for the frontend.
func (m *Manager) ScreenshotGrid(ctx context.Context) ([]byte, ScreenshotMeta, error) {
	var out []byte
	var meta ScreenshotMeta
	_, err := m.withSession(ctx, OwnerFrontend, "", "browser_screenshot_grid",
		func(ctx context.Context, cdp *cdpClient, sess *browserSession) (*Snapshot, error) {
			res, err := m.captureGrid(ctx, cdp, sess)
			if err != nil {
				return nil, err
			}
			out, meta = res.PNG, res.Meta
			return nil, nil
		})
	if err != nil {
		return nil, meta, err
	}
	return out, meta, nil
}

// captureGrid captures one frame with the coordinate grid drawn
// server-side. Caller holds sess sem.
func (m *Manager) captureGrid(ctx context.Context, cdp *cdpClient, sess *browserSession) (*ScreenshotResult, error) {
	vp, err := m.viewportSession(ctx, cdp, sess)
	if err != nil {
		return nil, err
	}
	res, err := m.captureScreenshot(ctx, cdp, sess, true)
	if err != nil {
		return nil, err
	}
	out, err := drawGrid(res.PNG, vp.Width, vp.Height, gridStepPx)
	if err != nil {
		m.appendLog(ActionLogEntry{Action: "screenshot_grid", SessionID: sess.id, OK: false, Code: errcode.BrowserGridFailed})
		return nil, &Error{Code: errcode.BrowserGridFailed, Message: "could not draw coordinate grid: " + err.Error()}
	}
	res.PNG = out
	res.Meta.Bytes = len(out)
	res.Meta.Grid = true
	res.Meta.GridStep = gridStepPx
	res.Meta.ViewportW = vp.Width
	res.Meta.ViewportH = vp.Height
	res.Meta.Captured = time.Now()
	if cfg, err := pngDecodeConfig(out); err == nil {
		res.Width, res.Height = cfg.Width, cfg.Height
		res.Meta.Width, res.Meta.Height = cfg.Width, cfg.Height
	}
	m.appendLog(ActionLogEntry{Action: "screenshot_grid", SessionID: sess.id, OK: true, URL: res.Meta.URL,
		Detail: fmt.Sprintf("%d bytes png, grid every %dpx, viewport %dx%d", len(out), gridStepPx, vp.Width, vp.Height)})
	return res, nil
}

// drawGrid overlays vertical/horizontal lines every step CSS pixels
// with coordinate labels. Pure stdlib image processing.
func drawGrid(pngBytes []byte, viewportW, viewportH, step int) ([]byte, error) {
	src, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		return nil, err
	}
	b := src.Bounds()
	img := image.NewRGBA(b)
	draw.Draw(img, b, src, b.Min, draw.Src)
	w, h := b.Dx(), b.Dy()
	if w == 0 || h == 0 || viewportW <= 0 || viewportH <= 0 {
		return nil, fmt.Errorf("empty image or viewport")
	}
	scaleX := float64(w) / float64(viewportW)
	scaleY := float64(h) / float64(viewportH)
	line := color.RGBA{255, 0, 128, 200}
	labelBg := color.RGBA{0, 0, 0, 190}
	labelFg := color.RGBA{255, 255, 0, 255}
	thick := int(scaleX + 0.5)
	if thick < 1 {
		thick = 1
	}
	if thick > 3 {
		thick = 3
	}
	for cssX := 0; cssX < viewportW; cssX += step {
		px := b.Min.X + int(float64(cssX)*scaleX)
		for dx := 0; dx < thick && px+dx < b.Max.X; dx++ {
			for yy := b.Min.Y; yy < b.Max.Y; yy++ {
				img.SetRGBA(px+dx, yy, blend(img.RGBAAt(px+dx, yy), line))
			}
		}
		drawLabel(img, px+2, b.Min.Y+2, fmt.Sprintf("%d", cssX), labelBg, labelFg, scaleX)
	}
	for cssY := 0; cssY < viewportH; cssY += step {
		py := b.Min.Y + int(float64(cssY)*scaleY)
		for dy := 0; dy < thick && py+dy < b.Max.Y; dy++ {
			for xx := b.Min.X; xx < b.Max.X; xx++ {
				img.SetRGBA(xx, py+dy, blend(img.RGBAAt(xx, py+dy), line))
			}
		}
		drawLabel(img, b.Min.X+2, py+2, fmt.Sprintf("%d", cssY), labelBg, labelFg, scaleX)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func blend(dst, src color.RGBA) color.RGBA {
	a := uint32(src.A)
	inv := 255 - a
	return color.RGBA{
		uint8((uint32(src.R)*a + uint32(dst.R)*inv) / 255),
		uint8((uint32(src.G)*a + uint32(dst.G)*inv) / 255),
		uint8((uint32(src.B)*a + uint32(dst.B)*inv) / 255),
		255,
	}
}

// 3x5 digit font, rows top to bottom, bits left to right.
var digitFont = map[rune][5]uint8{
	'0': {0b111, 0b101, 0b101, 0b101, 0b111},
	'1': {0b010, 0b110, 0b010, 0b010, 0b111},
	'2': {0b111, 0b001, 0b111, 0b100, 0b111},
	'3': {0b111, 0b001, 0b111, 0b001, 0b111},
	'4': {0b101, 0b101, 0b111, 0b001, 0b001},
	'5': {0b111, 0b100, 0b111, 0b001, 0b111},
	'6': {0b111, 0b100, 0b111, 0b101, 0b111},
	'7': {0b111, 0b001, 0b010, 0b010, 0b010},
	'8': {0b111, 0b101, 0b111, 0b101, 0b111},
	'9': {0b111, 0b101, 0b111, 0b001, 0b111},
	',': {0b000, 0b000, 0b000, 0b010, 0b100},
}

func drawLabel(img *image.RGBA, x, y int, text string, bg, fg color.RGBA, scale float64) {
	px := int(scale + 0.5)
	if px < 2 {
		px = 2
	}
	if px > 4 {
		px = 4
	}
	glyphW, glyphH := 4*px, 6*px
	w := glyphW*len(text) + px
	b := img.Bounds()
	for yy := y; yy < y+glyphH && yy < b.Max.Y; yy++ {
		for xx := x; xx < x+w && xx < b.Max.X; xx++ {
			if xx >= b.Min.X && yy >= b.Min.Y {
				img.SetRGBA(xx, yy, bg)
			}
		}
	}
	for i, ch := range text {
		glyph, ok := digitFont[ch]
		if !ok {
			continue
		}
		ox := x + px/2 + i*glyphW
		for row := 0; row < 5; row++ {
			for col := 0; col < 3; col++ {
				if glyph[row]&(1<<(2-col)) == 0 {
					continue
				}
				for dy := 0; dy < px; dy++ {
					for dx := 0; dx < px; dx++ {
						xx, yy := ox+col*px+dx, y+px/2+row*px+dy
						if xx >= b.Min.X && xx < b.Max.X && yy >= b.Min.Y && yy < b.Max.Y {
							img.SetRGBA(xx, yy, fg)
						}
					}
				}
			}
		}
	}
}
