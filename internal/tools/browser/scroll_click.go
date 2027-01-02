package browser

// Scroll / swipe / click reliability (2027-01-02 Gemini field
// report: browser_scroll dy=650, the page's own scroll-to-bottom
// button and PageDown all left the answer pane unmoved).
//
// Root cause: ScrollAs only ran window.scrollBy. Chat UIs
// (Gemini included) keep the document fixed and scroll an inner
// overflow:auto pane, so window scrolling is a no-op there.
// Research basis (Playwright docs/guides): a page has several
// scroll owners; locator.scrollIntoViewIfNeeded walks to the
// nearest scrollable ancestor, mouse.wheel acts on the element
// under the pointer, and element.scrollTop on the known
// container is the deterministic path. Clicks need Playwright's
// actionability set — visible, stable, enabled, receives-events
// (hit target at the click point is the element, not an overlay).
//
// Implementation, no new entities: scroll finds the scrollable
// ancestor under a point (default viewport centre), else the
// largest visible scrollable pane that can still move in the
// requested direction, scrolls it deterministically and verifies
// the offset actually changed; if nothing moved (virtualised
// lists, wheel-only handlers) it falls back to a real CDP
// mouseWheel over that pane. Swipe is a CDP touch gesture
// (touchStart/touchMove steps/touchEnd). Click hit-tests several
// points inside the element across a few retries and refuses
// with the obscuring element named instead of silently clicking
// an overlay.

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"lever/internal/infrastructure/errcode"
)

type scrollOutcome struct {
	Moved      bool    `json:"moved"`
	Target     string  `json:"target"`
	BeforeTop  float64 `json:"before_top"`
	AfterTop   float64 `json:"after_top"`
	BeforeLeft float64 `json:"before_left"`
	AfterLeft  float64 `json:"after_left"`
	CX         float64 `json:"cx"`
	CY         float64 `json:"cy"`
	Candidates int     `json:"candidates"`
}

// scrollJS picks the scroll owner and moves it. px/py < 0 means
// viewport centre. The ancestor chain of the element under the
// point wins (nearest first — that is the pane the user is
// looking at); otherwise the largest visible pane that can move.
const scrollJS = `(() => { /*lever-scroll*/
  const dx = %d, dy = %d;
  let px = %v, py = %v;
  if (px < 0 || py < 0) { px = innerWidth / 2; py = innerHeight / 2; }
  const canMove = (el) => {
    if (dy > 0 && el.scrollTop < el.scrollHeight - el.clientHeight - 1) return true;
    if (dy < 0 && el.scrollTop > 1) return true;
    if (dx > 0 && el.scrollLeft < el.scrollWidth - el.clientWidth - 1) return true;
    if (dx < 0 && el.scrollLeft > 1) return true;
    return false;
  };
  const scrollable = (el) => {
    if (!el || el === document.body) return false;
    const s = getComputedStyle(el);
    const oy = s.overflowY, ox = s.overflowX;
    const y = (oy === 'auto' || oy === 'scroll' || oy === 'overlay') && el.scrollHeight > el.clientHeight + 1;
    const x = (ox === 'auto' || ox === 'scroll' || ox === 'overlay') && el.scrollWidth > el.clientWidth + 1;
    return y || x;
  };
  const describe = (el) => el === document.scrollingElement ? 'document'
    : el.tagName.toLowerCase() + (el.id ? '#' + el.id : '') +
      (typeof el.className === 'string' && el.className ? '.' + el.className.trim().split(/\s+/).slice(0, 2).join('.') : '');
  let chain = [];
  let node = document.elementFromPoint(px, py);
  while (node && node !== document.body) { chain.push(node); node = node.parentElement; }
  let candidates = chain.filter(el => scrollable(el) && canMove(el));
  if (!candidates.length) {
    const panes = [];
    for (const el of document.querySelectorAll('body *')) {
      if (!scrollable(el) || !canMove(el)) continue;
      const r = el.getBoundingClientRect();
      const w = Math.min(r.right, innerWidth) - Math.max(r.left, 0);
      const h = Math.min(r.bottom, innerHeight) - Math.max(r.top, 0);
      if (w > 40 && h > 40) panes.push({el, area: w * h});
      if (panes.length > 400) break;
    }
    panes.sort((a, b) => b.area - a.area);
    candidates = panes.map(p => p.el);
  }
  const doc = document.scrollingElement;
  if (doc && canMove(doc)) candidates.push(doc);
  for (const el of candidates) {
    const bt = el.scrollTop, bl = el.scrollLeft;
    el.scrollBy({left: dx, top: dy, behavior: 'instant'});
    if (el.scrollTop !== bt || el.scrollLeft !== bl) {
      const r = el === doc ? {left: 0, top: 0, width: innerWidth, height: innerHeight} : el.getBoundingClientRect();
      return JSON.stringify({moved: true, target: describe(el),
        before_top: bt, after_top: el.scrollTop, before_left: bl, after_left: el.scrollLeft,
        cx: Math.min(Math.max(r.left + r.width / 2, 1), innerWidth - 1),
        cy: Math.min(Math.max(r.top + r.height / 2, 1), innerHeight - 1),
        candidates: candidates.length});
    }
  }
  return JSON.stringify({moved: false, target: candidates.length ? describe(candidates[0]) : '',
    cx: px, cy: py, candidates: candidates.length});
})()`

// scrollInSession scrolls the real scroll owner by dx/dy and
// reports what moved. Wheel fallback covers panes whose scroll
// position is virtualised (scrollBy accepted but offset pinned).
func (m *Manager) scrollInSession(ctx context.Context, cdp *cdpClient, sess *browserSession, dx, dy int, px, py float64) (string, error) {
	cdpSessionID, _, _ := sess.cdpIDs()
	var out scrollOutcome
	js := fmt.Sprintf(scrollJS, dx, dy, px, py)
	if err := cdp.evaluate(ctx, cdpSessionID, js, &out); err != nil {
		return "", err
	}
	if out.Moved {
		return fmt.Sprintf("dx=%d dy=%d target=%s top %.0f->%.0f left %.0f->%.0f",
			dx, dy, truncateStr(cleanPageText(out.Target, 60), 60),
			out.BeforeTop, out.AfterTop, out.BeforeLeft, out.AfterLeft), nil
	}
	// Nothing's offset moved: dispatch a real wheel over the
	// pane/point so wheel handlers and virtual lists still react.
	if _, err := cdp.call(ctx, cdpSessionID, "Input.dispatchMouseEvent", map[string]any{
		"type": "mouseMoved", "x": out.CX, "y": out.CY,
	}); err == nil {
		_, err = cdp.call(ctx, cdpSessionID, "Input.dispatchMouseEvent", map[string]any{
			"type": "mouseWheel", "x": out.CX, "y": out.CY,
			"deltaX": float64(dx), "deltaY": float64(dy),
		})
		if err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("dx=%d dy=%d target=%s wheel-fallback at (%.0f,%.0f) candidates=%d (no offset moved; pane may be at its limit or virtualised)",
		dx, dy, truncateStr(cleanPageText(out.Target, 60), 60), out.CX, out.CY, out.Candidates), nil
}

// hitTestJS returns a clickable point inside __paRefs[ref] whose
// hit target is the element or a descendant (Playwright's
// receives-events check), trying centre then inset corners. On
// failure it names the obscuring element.
const hitTestJS = `(() => { /*lever-hittest*/
  const el = window.__paRefs && window.__paRefs[%d];
  if (!el || !el.isConnected) return JSON.stringify({gone: true});
  el.scrollIntoView({block: 'center', inline: 'center'});
  const r = el.getBoundingClientRect();
  if (r.width <= 0 || r.height <= 0) return JSON.stringify({gone: true});
  const pts = [[0.5, 0.5], [0.25, 0.25], [0.75, 0.25], [0.25, 0.75], [0.75, 0.75], [0.5, 0.2], [0.5, 0.8]];
  let obscurer = '';
  for (const [fx, fy] of pts) {
    const x = r.left + r.width * fx, y = r.top + r.height * fy;
    if (x < 0 || y < 0 || x >= innerWidth || y >= innerHeight) continue;
    const hit = document.elementFromPoint(x, y);
    if (hit && (hit === el || el.contains(hit))) return JSON.stringify({x, y});
    if (hit && !obscurer) obscurer = hit.tagName.toLowerCase() +
      (hit.id ? '#' + hit.id : '') +
      ' ' + (hit.getAttribute('aria-label') || (hit.innerText || '').trim().slice(0, 60));
  }
  return JSON.stringify({obscured_by: obscurer});
})()`

type hitOutcome struct {
	X          float64 `json:"x"`
	Y          float64 `json:"y"`
	Gone       bool    `json:"gone"`
	ObscuredBy string  `json:"obscured_by"`
}

// clickPointForRef resolves a receives-events point for a DOM
// ref, retrying briefly so transient overlays/animations settle
// (Playwright auto-waits the same way). fallback is the centre
// from liveElement, used only if the probe itself errors.
func (m *Manager) clickPointForRef(ctx context.Context, cdp *cdpClient, sess *browserSession, ref int, fallback struct{ X, Y float64 }) (struct{ X, Y float64 }, error) {
	cdpSessionID, _, _ := sess.cdpIDs()
	var last hitOutcome
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return fallback, ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}
		var out hitOutcome
		if err := cdp.evaluate(ctx, cdpSessionID, fmt.Sprintf(hitTestJS, ref), &out); err != nil {
			return fallback, nil // probe failure: keep old behaviour
		}
		last = out
		if out.Gone {
			return fallback, &Error{Code: errcode.BrowserElementGone, Retryable: true,
				Message: fmt.Sprintf("element %d is no longer on the page; re-snapshot", ref)}
		}
		if out.ObscuredBy == "" && (out.X != 0 || out.Y != 0) {
			return struct{ X, Y float64 }{out.X, out.Y}, nil
		}
	}
	if last.ObscuredBy == "" {
		return fallback, nil // probe inconclusive: keep centre point
	}
	return fallback, &Error{Code: errcode.BrowserElementObscured, Retryable: true,
		Message: fmt.Sprintf("element %d is obscured by %q at every click point; dismiss the overlay (or scroll/wait) and re-snapshot before clicking",
			ref, truncateStr(cleanPageText(last.ObscuredBy, 100), 100))}
}

// hitTestBackendNode is the a11y twin: resolves the backend node
// and runs the same receives-events check with it as `this`.
func (m *Manager) hitTestBackendNode(ctx context.Context, cdp *cdpClient, sess *browserSession, backendNodeID int64, cx, cy float64) (float64, float64, error) {
	cdpSessionID, _, _ := sess.cdpIDs()
	raw, err := cdp.call(ctx, cdpSessionID, "DOM.resolveNode",
		map[string]any{"backendNodeId": backendNodeID})
	if err != nil {
		return cx, cy, nil
	}
	var resolved struct {
		Object struct {
			ObjectID string `json:"objectId"`
		} `json:"object"`
	}
	if json.Unmarshal(raw, &resolved) != nil || resolved.Object.ObjectID == "" {
		return cx, cy, nil
	}
	fn := `function() { const el = this;
		el.scrollIntoView({block:'center', inline:'center'});
		const r = el.getBoundingClientRect();
		const pts = [[0.5,0.5],[0.25,0.25],[0.75,0.25],[0.25,0.75],[0.75,0.75],[0.5,0.2],[0.5,0.8]];
		let obscurer = '';
		for (const [fx, fy] of pts) {
			const x = r.left + r.width * fx, y = r.top + r.height * fy;
			if (x < 0 || y < 0 || x >= innerWidth || y >= innerHeight) continue;
			const hit = document.elementFromPoint(x, y);
			if (hit && (hit === el || el.contains(hit))) return JSON.stringify({x, y});
			if (hit && !obscurer) obscurer = hit.tagName.toLowerCase() + (hit.id ? '#' + hit.id : '') +
				' ' + (hit.getAttribute('aria-label') || (hit.innerText || '').trim().slice(0, 60));
		}
		return JSON.stringify({obscured_by: obscurer}); }`
	var last hitOutcome
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return cx, cy, ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}
		raw, err := cdp.call(ctx, cdpSessionID, "Runtime.callFunctionOn", map[string]any{
			"objectId": resolved.Object.ObjectID, "functionDeclaration": fn,
			"returnByValue": true,
		})
		if err != nil {
			return cx, cy, nil
		}
		var wrap struct {
			Result struct {
				Value string `json:"value"`
			} `json:"result"`
		}
		if json.Unmarshal(raw, &wrap) != nil || wrap.Result.Value == "" {
			return cx, cy, nil
		}
		var out hitOutcome
		if json.Unmarshal([]byte(wrap.Result.Value), &out) != nil {
			return cx, cy, nil
		}
		last = out
		if out.ObscuredBy == "" && (out.X != 0 || out.Y != 0) {
			return out.X, out.Y, nil
		}
	}
	if last.ObscuredBy == "" {
		return cx, cy, nil // probe inconclusive: keep centre point
	}
	return cx, cy, &Error{Code: errcode.BrowserElementObscured, Retryable: true,
		Message: fmt.Sprintf("element is obscured by %q at every click point; dismiss the overlay (or scroll/wait) and re-snapshot before clicking",
			truncateStr(cleanPageText(last.ObscuredBy, 100), 100))}
}

// swipeInSession performs a touch swipe (start -> stepped moves
// -> end) so touch-scroll panes and swipe carousels react the
// way they do to a finger. Steps keep velocity plausible; a
// single teleport move is ignored by many gesture handlers.
func (m *Manager) swipeInSession(ctx context.Context, cdp *cdpClient, sess *browserSession, x, y, toX, toY float64) error {
	cdpSessionID, _, _ := sess.cdpIDs()
	touch := func(typ string, px, py float64, withPoint bool) error {
		points := []map[string]any{}
		if withPoint {
			points = append(points, map[string]any{"x": px, "y": py, "id": 0})
		}
		_, err := cdp.call(ctx, cdpSessionID, "Input.dispatchTouchEvent", map[string]any{
			"type": typ, "touchPoints": points,
		})
		return err
	}
	if err := touch("touchStart", x, y, true); err != nil {
		return err
	}
	const steps = 10
	for i := 1; i <= steps; i++ {
		px := x + (toX-x)*float64(i)/steps
		py := y + (toY-y)*float64(i)/steps
		if err := touch("touchMove", px, py, true); err != nil {
			_ = touch("touchCancel", 0, 0, false)
			return err
		}
		select {
		case <-ctx.Done():
			_ = touch("touchCancel", 0, 0, false)
			return ctx.Err()
		case <-time.After(16 * time.Millisecond):
		}
	}
	return touch("touchEnd", 0, 0, false)
}
