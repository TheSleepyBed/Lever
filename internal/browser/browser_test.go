package browser

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---- fake CDP websocket server (protocol-level mock) ----

type fakeCDP struct {
	ln      net.Listener
	mu      sync.Mutex
	methods []string
	// currentURL is what location.href reports (tests flip it to
	// a private target to simulate a redirect); navigations
	// records Page.navigate URLs.
	currentURL  string
	navigations []string
}

func startFakeCDP(t *testing.T) *fakeCDP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeCDP{ln: ln}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(conn)
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return f
}

func (f *fakeCDP) endpoint() string {
	return "ws://" + f.ln.Addr().String() + "/devtools/browser/fake"
}

func (f *fakeCDP) serve(conn net.Conn) {
	defer conn.Close()
	br := bufio.NewReader(conn)
	// HTTP upgrade handshake.
	var key string
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		if strings.HasPrefix(strings.ToLower(line), "sec-websocket-key:") {
			key = strings.TrimSpace(strings.SplitN(line, ":", 2)[1])
		}
		if line == "\r\n" {
			break
		}
	}
	fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", wsAccept(key))
	for {
		payload, opcode, err := readClientFrame(br)
		if err != nil || opcode == 0x8 {
			return
		}
		if opcode == 0x9 {
			writeServerFrame(conn, 0xA, payload)
			continue
		}
		var req struct {
			ID     int `json:"id"`
			Method string
			Params struct {
				Expression string `json:"expression"`
				URL        string `json:"url"`
			}
		}
		// Method/Params keys are lowercase in CDP; json is case-insensitive.
		if err := json.Unmarshal(payload, &req); err != nil {
			continue
		}
		f.mu.Lock()
		f.methods = append(f.methods, req.Method)
		if req.Method == "Page.navigate" {
			f.navigations = append(f.navigations, req.Params.URL)
			f.currentURL = req.Params.URL
		}
		f.mu.Unlock()
		result := f.respond(req.Method, req.Params.Expression)
		resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
		writeServerFrame(conn, 0x1, resp)
	}
}

func (f *fakeCDP) respond(method, expr string) any {
	switch method {
	case "Browser.getVersion":
		return map[string]any{"userAgent": "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36 Edg/140.0.0.0"}
	case "Target.createTarget":
		return map[string]any{"targetId": "t1"}
	case "Target.attachToTarget":
		return map[string]any{"sessionId": "s1"}
	case "Page.captureScreenshot":
		png, _ := base64.StdEncoding.DecodeString(
			"iVBORw0KGgoAAAANSUhEUgAAAAQAAAAECAIAAAAmkwkpAAAAD0lEQVR4nGP4jwQYiOMAANuQL9FuRbCyAAAAAElFTkSuQmCC")
		return map[string]any{"data": base64.StdEncoding.EncodeToString(png)}
	case "Runtime.evaluate":
		var value string
		switch {
		case expr == `JSON.stringify(location.href)`:
			f.mu.Lock()
			u := f.currentURL
			f.mu.Unlock()
			if u == "" {
				u = "https://example.com/login"
			}
			b, _ := json.Marshal(u)
			value = string(b)
		case strings.Contains(expr, "innerWidth"):
			value = `{"width":1280,"height":800,"dpr":1}`
		case strings.Contains(expr, "const selector"):
			value = `{"total":25,"matches":[{"tag":"button","text":"立即支付","attrs":{"id":"pay","href":"https://example.com/pay?sid=secret"},"x":100,"y":200,"width":80,"height":40,"center_x":140,"center_y":220,"visible":true}]}`
		case strings.Contains(expr, "elementFromPoint"):
			if strings.Contains(expr, "140") {
				value = `{"tag":"button","type":"submit","text":"立即支付","label":"","href":""}`
			} else {
				value = `{"tag":"div","type":"","text":"hello","label":"","href":""}`
			}
		case strings.Contains(expr, "querySelectorAll"):
			payload := map[string]any{
				"url": "https://example.com/login?token=secret", "title": "Login",
				"elements": []map[string]any{
					{"ref": 1, "tag": "a", "text": "Home", "href": "https://example.com/?sid=abc"},
					{"ref": 2, "tag": "input", "type": "text", "label": "Username", "placeholder": "user"},
					{"ref": 3, "tag": "input", "type": "password", "label": "Password", "is_password": true, "has_value": true},
					{"ref": 4, "tag": "button", "type": "submit", "text": "立即支付"},
					{"ref": 5, "tag": "button", "text": "Search"},
				},
			}
			b, _ := json.Marshal(payload)
			value = string(b)
		case strings.Contains(expr, "readyState"):
			value = `"complete"`
		case strings.Contains(expr, "getBoundingClientRect"):
			value = `{"x":10,"y":20}`
		default:
			value = `true`
		}
		return map[string]any{"result": map[string]any{"value": value}}
	default:
		return map[string]any{}
	}
}

func readClientFrame(br *bufio.Reader) ([]byte, byte, error) {
	var h [2]byte
	if _, err := io.ReadFull(br, h[:]); err != nil {
		return nil, 0, err
	}
	opcode := h[0] & 0x0F
	masked := h[1]&0x80 != 0
	length := uint64(h[1] & 0x7F)
	switch length {
	case 126:
		var b [2]byte
		io.ReadFull(br, b[:])
		length = uint64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		io.ReadFull(br, b[:])
		length = binary.BigEndian.Uint64(b[:])
	}
	var mask [4]byte
	if masked {
		io.ReadFull(br, mask[:])
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(br, payload); err != nil {
		return nil, 0, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return payload, opcode, nil
}

func writeServerFrame(conn net.Conn, opcode byte, payload []byte) {
	header := []byte{0x80 | opcode}
	switch n := len(payload); {
	case n < 126:
		header = append(header, byte(n))
	case n <= 0xFFFF:
		header = append(header, 126, byte(n>>8), byte(n))
	default:
		header = append(header, 127)
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(n))
		header = append(header, b[:]...)
	}
	conn.Write(header)
	conn.Write(payload)
}

func publicResolver(ctx context.Context, host string) ([]net.IP, error) {
	return []net.IP{net.ParseIP("93.184.216.34")}, nil
}

func fakeManager(t *testing.T) (*Manager, *fakeCDP) {
	t.Helper()
	f := startFakeCDP(t)
	m := New(Config{
		CDPEndpoint: f.endpoint(),
		IdleTimeout: time.Minute,
		Policy:      Policy{Resolver: publicResolver},
	})
	t.Cleanup(func() { m.Stop(context.Background()) })
	return m, f
}

// ---- tests ----

func TestNavigateSnapshotAndStaleRef(t *testing.T) {
	m, _ := fakeManager(t)
	snap, err := m.Navigate(context.Background(), "https://example.com/login")
	if err != nil {
		t.Fatal(err)
	}
	if snap.Total != 5 || snap.ID == "" || !snap.Untrusted {
		t.Fatalf("snapshot wrong: %+v", snap)
	}
	// href query (session id) stripped before the model sees it.
	if strings.Contains(snap.Elements[0].Href, "sid=") {
		t.Fatalf("href query leaked: %s", snap.Elements[0].Href)
	}
	// Stale snapshot id refused.
	_, err = m.Click(context.Background(), "snap-999-deadbeef", 5, false)
	var be *Error
	if !errors.As(err, &be) || be.Code != "browser_stale_snapshot" {
		t.Fatalf("stale snapshot: got %v", err)
	}
	// Normal click works and returns a fresh snapshot id.
	snap2, err := m.Click(context.Background(), snap.ID, 5, false)
	if err != nil {
		t.Fatal(err)
	}
	if snap2.ID == snap.ID {
		t.Fatal("action must re-snapshot with a new id")
	}
	if st := m.Status(); !st.Running || st.SnapshotID != snap2.ID {
		t.Fatalf("status wrong: %+v", st)
	}
	if ua := m.Status().UserAgent; !strings.Contains(ua, "Edg/") || strings.Contains(ua, "Headless") {
		t.Fatalf("UA should be real default without Headless marker: %q", ua)
	}
}

func TestHighRiskNeedsApproval(t *testing.T) {
	m, f := fakeManager(t)
	snap, err := m.Navigate(context.Background(), "https://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	// Pay button (ref 4) without approval: refused, no mouse events.
	_, err = m.Click(context.Background(), snap.ID, 4, false)
	var be *Error
	if !errors.As(err, &be) || !be.NeedsApproval {
		t.Fatalf("pay click: got %v", err)
	}
	if env := ErrorEnvelope(err); env.Status != "needs_approval" {
		t.Fatalf("envelope should pause for approval, got %s", env.Status)
	}
	f.mu.Lock()
	for _, meth := range f.methods {
		if meth == "Input.dispatchMouseEvent" {
			t.Fatal("high-risk click executed without approval")
		}
	}
	f.mu.Unlock()
	// Approved: executes.
	if _, err := m.Click(context.Background(), snap.ID, 4, true); err != nil {
		t.Fatal(err)
	}
	// Password field typing needs approval; approved works and the
	// secret never lands in the action log.
	snap, _ = m.Snapshot(context.Background(), 0, 0)
	_, err = m.Type(context.Background(), snap.ID, 3, "hunter2-secret", false, false)
	if !errors.As(err, &be) || !be.NeedsApproval {
		t.Fatalf("password type: got %v", err)
	}
	if _, err := m.Type(context.Background(), snap.ID, 3, "hunter2-secret", false, true); err != nil {
		t.Fatal(err)
	}
	for _, e := range m.ActionLog() {
		if strings.Contains(e.Detail, "hunter2") || strings.Contains(e.URL, "token=") {
			t.Fatalf("secret leaked into action log: %+v", e)
		}
	}
}

func TestScreenshotSingleFrameAndTools(t *testing.T) {
	m, _ := fakeManager(t)
	if _, err := m.Navigate(context.Background(), "https://example.com/"); err != nil {
		t.Fatal(err)
	}
	png, meta, err := m.Screenshot(context.Background())
	if err != nil || len(png) == 0 || meta.Streaming {
		t.Fatalf("screenshot: len=%d meta=%+v err=%v", len(png), meta, err)
	}
	if len(Tools()) != 11 {
		t.Fatalf("want exactly 11 tools, got %d", len(Tools()))
	}
	if _, err := m.ExecuteTool(context.Background(), "browser_eval", nil, false); err == nil {
		t.Fatal("unknown tool must be refused (no arbitrary JS)")
	}
	snap, err := m.ExecuteTool(context.Background(), "browser_snapshot", map[string]any{"offset": float64(2), "limit": float64(2)}, false)
	if err != nil || len(snap.Elements) != 2 || snap.Elements[0].Ref != 3 || !snap.Truncated {
		t.Fatalf("paged snapshot wrong: %+v err=%v", snap, err)
	}
}

func TestNavigationPolicy(t *testing.T) {
	p := Policy{Resolver: publicResolver}
	for _, raw := range []string{
		"file:///etc/passwd", "javascript:alert(1)", "data:text/html,x",
		"chrome://settings", "view-source:https://example.com",
		"http://127.0.0.1:8787/", "http://192.168.1.1/", "http://localhost/",
		"https://user:pass@example.com/", "http://10.0.0.1/",
	} {
		if _, err := p.ValidateNavigationURL(context.Background(), raw); err == nil {
			t.Errorf("%s should be blocked", raw)
		}
	}
	if _, err := p.ValidateNavigationURL(context.Background(), "https://example.com/"); err != nil {
		t.Errorf("public https blocked: %v", err)
	}
	// DNS resolving to private = blocked (rebinding defence).
	p2 := Policy{Resolver: func(ctx context.Context, host string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("127.0.0.1")}, nil
	}}
	if _, err := p2.ValidateNavigationURL(context.Background(), "https://evil.example.com/"); err == nil {
		t.Error("host resolving to loopback should be blocked")
	}
	// Explicit allowlist permits a LAN target.
	p3 := Policy{AllowPrivateHosts: []string{"192.168.1.1"}}
	if _, err := p3.ValidateNavigationURL(context.Background(), "http://192.168.1.1/"); err != nil {
		t.Errorf("allowlisted LAN host blocked: %v", err)
	}
}

func TestFindBrowserNotFoundStructured(t *testing.T) {
	_, searched, err := FindBrowser("/nonexistent/msedge")
	var be *Error
	if !errors.As(err, &be) || be.Code != "browser_not_found" || len(searched) == 0 {
		t.Fatalf("want structured browser_not_found, got %v searched=%v", err, searched)
	}
}

func TestCDPEndpointMustBeLoopback(t *testing.T) {
	m := New(Config{CDPEndpoint: "ws://192.168.1.5:9222/devtools/browser/x"})
	err := m.EnsureStarted(context.Background())
	var be *Error
	if !errors.As(err, &be) || be.Code != "browser_cdp_not_loopback" {
		t.Fatalf("non-loopback CDP must be refused, got %v", err)
	}
}

func TestIdleClose(t *testing.T) {
	f := startFakeCDP(t)
	m := New(Config{CDPEndpoint: f.endpoint(), IdleTimeout: 150 * time.Millisecond,
		Policy: Policy{Resolver: publicResolver}})
	if err := m.EnsureStarted(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !m.Status().Running {
		t.Fatal("should be running")
	}
	deadline := time.Now().Add(3 * time.Second)
	for m.Status().Running && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if m.Status().Running {
		t.Fatal("idle browser was not closed")
	}
}

func TestDownloadQuarantine(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "big.bin")
	if err := os.WriteFile(big, make([]byte, 2048), 0o600); err != nil {
		t.Fatal(err)
	}
	small := filepath.Join(dir, "small.txt")
	os.WriteFile(small, []byte("ok"), 0o600)
	q := checkDownloads(dir, 1024)
	if len(q) != 1 || q[0] != "big.bin" {
		t.Fatalf("quarantine wrong: %v", q)
	}
	if _, err := os.Stat(filepath.Join(dir, "quarantine", "big.bin.oversize")); err != nil {
		t.Fatal("oversize file not quarantined")
	}
	if _, err := os.Stat(small); err != nil {
		t.Fatal("small download must stay")
	}
}

// TestRealChromiumExample runs only when PA_REAL_BROWSER=1 and
// PA_BROWSER_EXE points at a real Chromium/Edge. Headless here
// because CI/VM has no display; production default is headed.
func TestRealChromiumExample(t *testing.T) {
	if os.Getenv("PA_REAL_BROWSER") != "1" {
		t.Skip("set PA_REAL_BROWSER=1 to run against a real browser")
	}
	exe := os.Getenv("PA_BROWSER_EXE")
	m := New(Config{
		Executable:  exe,
		ProfileDir:  t.TempDir(),
		Headless:    true,
		NoSandbox:   os.Geteuid() == 0, // root in VM/container
		IdleTimeout: time.Minute,
		// VM DNS is fake-IP (198.18.0.0/15) which the policy rightly
		// treats as non-public; literal/localhost checks stay on.
		Policy: Policy{DisableDNSCheck: true},
	})
	defer m.Stop(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	snap, err := m.Navigate(ctx, "https://example.com/")
	if err != nil {
		t.Fatalf("navigate example.com: %v", err)
	}
	t.Logf("title=%q url=%s elements=%d", snap.Title, snap.URL, snap.Total)
	for _, el := range snap.Elements {
		t.Logf("  [%d] %s %q href=%s", el.Ref, el.Tag, el.Text, el.Href)
	}
	if !strings.Contains(strings.ToLower(snap.Title), "example") {
		t.Fatalf("unexpected title %q", snap.Title)
	}
	png, meta, err := m.Screenshot(ctx)
	if err != nil || len(png) < 1000 {
		t.Fatalf("real screenshot: len=%d meta=%+v err=%v", len(png), meta, err)
	}
	t.Logf("screenshot %d bytes", len(png))
	// file:// must be refused even with a real browser running.
	if _, err := m.Navigate(ctx, "file:///etc/passwd"); err == nil {
		t.Fatal("file:// navigation must be refused")
	}
	var _ = http.MethodGet
}

func TestSourceMouseGrid(t *testing.T) {
	m, f := fakeManager(t)
	if _, err := m.Navigate(context.Background(), "https://example.com/"); err != nil {
		t.Fatal(err)
	}
	// Source: limit capped, href query stripped, untrusted labelled.
	res, err := m.Source(context.Background(), "#pay", "", 999)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Untrusted || res.Total != 25 || !res.Truncated || len(res.Matches) != 1 {
		t.Fatalf("source result wrong: %+v", res)
	}
	if strings.Contains(res.Matches[0].Attrs["href"], "sid=") {
		t.Fatalf("source href query leaked: %s", res.Matches[0].Attrs["href"])
	}
	if res.Matches[0].CenterX != 140 || res.ViewportW != 1280 {
		t.Fatalf("source coords wrong: %+v", res.Matches[0])
	}
	if _, err := m.Source(context.Background(), "", "", 5); err == nil {
		t.Fatal("empty source query must be refused")
	}
	// Coordinate click on high-risk target needs approval.
	_, err = m.Mouse(context.Background(), "click", 140, 220, 0, 0, false)
	var be *Error
	if !errors.As(err, &be) || !be.NeedsApproval {
		t.Fatalf("coord pay click: got %v", err)
	}
	snap, err := m.Mouse(context.Background(), "click", 140, 220, 0, 0, true)
	if err != nil || snap.Mouse == nil || snap.Mouse.Action != "click" {
		t.Fatalf("approved coord click: %+v err=%v", snap, err)
	}
	// Out-of-viewport refused before dispatch.
	before := 0
	f.mu.Lock()
	before = len(f.methods)
	f.mu.Unlock()
	if _, err := m.Mouse(context.Background(), "click", 9999, 10, 0, 0, true); err == nil {
		t.Fatal("out-of-viewport click must be refused")
	} else if !errors.As(err, &be) || be.Code != "browser_coords_out_of_viewport" {
		t.Fatalf("want coords error, got %v", err)
	}
	if _, err := m.Mouse(context.Background(), "drag", 10, 10, -5, 10, true); err == nil {
		t.Fatal("drag target out of viewport must be refused")
	}
	if _, err := m.Mouse(context.Background(), "teleport", 10, 10, 0, 0, true); err == nil {
		t.Fatal("unknown mouse action must be refused")
	}
	_ = before
	// Move + drag happy paths.
	if _, err := m.Mouse(context.Background(), "move", 10, 10, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Mouse(context.Background(), "drag", 10, 10, 300, 300, false); err != nil {
		t.Fatal(err)
	}
	// Grid screenshot: fake capture is 1x1; grid draw must still
	// produce a valid PNG and correct meta.
	pngBytes, meta, err := m.ScreenshotGrid(context.Background())
	if err != nil || len(pngBytes) == 0 || !meta.Grid || meta.GridStep != 100 || meta.ViewportW != 1280 {
		t.Fatalf("grid screenshot: len=%d meta=%+v err=%v", len(pngBytes), meta, err)
	}
	// ExecuteTool routing for the three new tools.
	snap, err = m.ExecuteTool(context.Background(), "browser_source", map[string]any{"text": "支付"}, false)
	if err != nil || snap.Source == nil {
		t.Fatalf("ExecuteTool source: %+v err=%v", snap, err)
	}
	snap, err = m.ExecuteTool(context.Background(), "browser_screenshot_grid", nil, false)
	if err != nil || snap.Grid == nil {
		t.Fatalf("ExecuteTool grid: %+v err=%v", snap, err)
	}
}

func TestDrawGridLabels(t *testing.T) {
	// 400x300 white PNG, viewport 400x300: grid lines at 0/100/200/300.
	img := makeWhitePNG(t, 400, 300)
	out, err := drawGrid(img, 400, 300, 100)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := pngDecode(out)
	if err != nil {
		t.Fatal(err)
	}
	// Pixel on the x=100 line (away from labels) must be tinted.
	r, g, b, _ := decoded.At(100, 250).RGBA()
	if r>>8 < 150 || g>>8 > 150 {
		t.Fatalf("grid line pixel not magenta-ish: r=%d g=%d b=%d", r>>8, g>>8, b>>8)
	}
	// Off-grid pixel stays white.
	r, g, b, _ = decoded.At(150, 250).RGBA()
	if r>>8 != 255 || g>>8 != 255 || b>>8 != 255 {
		t.Fatalf("off-grid pixel changed: %d %d %d", r>>8, g>>8, b>>8)
	}
}

func makeWhitePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.White)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func pngDecode(b []byte) (image.Image, error) {
	return png.Decode(bytes.NewReader(b))
}
