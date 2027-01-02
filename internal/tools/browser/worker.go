package browser

// Browser Lifecycle Manager runtime (fork): Playwright Worker
// adapter. Go Manager stays the single source of truth for
// sessions/owners/state/policy/approvals; the Node worker
// (worker/worker.mjs, playwright-core embedded in this binary)
// owns browser process/context/page lifecycle. Page-level CDP
// is forwarded through Playwright's CDPSession so snapshot /
// a11y / screenshot / security code above is unchanged;
// browser-level Target operations are translated here into
// worker session_open/session_close. See
// docs/architecture/browser-lifecycle-manager.md.

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"lever/internal/infrastructure/env"
	"lever/internal/infrastructure/errcode"
)

//go:embed worker/worker.mjs
var workerScript []byte

// playwright-core ships as base64 TEXT (playwright-core.tgz.b64)
// so the source tree stays UTF-8-only for snapshot-based GitHub
// pushes; the .tgz itself is not in the tree. Decoded once at
// first use; extraction below is unchanged.
//
//go:embed worker/playwright-core.tgz.b64
var playwrightCoreTGZB64 []byte

var playwrightCoreTGZOnce sync.Once
var playwrightCoreTGZ []byte
var playwrightCoreTGZErr error

func playwrightCoreArchive() ([]byte, error) {
	playwrightCoreTGZOnce.Do(func() {
		playwrightCoreTGZ, playwrightCoreTGZErr = base64.StdEncoding.DecodeString(
			strings.Join(strings.Fields(string(playwrightCoreTGZB64)), ""))
	})
	return playwrightCoreTGZ, playwrightCoreTGZErr
}

const (
	RuntimePlaywright = "playwright"
	RuntimeCDP        = "cdp"
)

// workerLaunchParams is everything a worker session_open needs;
// resolved once per process start from Config (kernel/channel,
// profile root, proxy, headless). One session = one pageId =
// one explicit Page ID; persistent sessions get their own
// profile dir, isolated sessions are non-persistent contexts.
type workerLaunchParams struct {
	headless       bool
	channel        string // chrome|msedge|"" (executablePath wins)
	executablePath string
	profileDir     string // persistent (main) profile, per-kernel
	downloadDir    string
	args           []string
	proxy          *proxyConfig
	autoChannel    bool // kernel=auto fell back to channel chrome; msedge retry allowed once
}

type workerResponse struct {
	result json.RawMessage
	err    *Error
}

type workerClient struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stderr *tailBuffer

	mu      sync.Mutex
	nextID  int
	pending map[int]chan workerResponse
	closed  bool

	writeMu sync.Mutex
	onEvent func(sessionID, method string, params json.RawMessage)
	launch  workerLaunchParams

	// Adapter-side Target translation state. Guarded by mu.
	seq        int
	pendingCtx map[string]bool   // fake browserContextId awaiting createTarget
	pages      map[string]string // targetId(=pageId) -> kind
	ctxOfPage  map[string]string // pageId -> fake browserContextId
	pageOfCtx  map[string]string // fake browserContextId -> pageId
	version    string
}

func (w *workerClient) isClosed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closed
}

// call sends one protocol request and waits for its response.
func (w *workerClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil, &Error{Code: errcode.BrowserCDPClosed, Retryable: true,
			Message: "browser worker connection is closed; it will restart on next use"}
	}
	w.nextID++
	id := w.nextID
	ch := make(chan workerResponse, 1)
	w.pending[id] = ch
	w.mu.Unlock()

	payload, err := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	if err != nil {
		w.dropPending(id)
		return nil, err
	}
	w.writeMu.Lock()
	_, werr := w.stdin.Write(append(payload, '\n'))
	w.writeMu.Unlock()
	if werr != nil {
		w.dropPending(id)
		return nil, &Error{Code: errcode.BrowserCDPClosed, Retryable: true,
			Message: "writing to browser worker failed: " + redactDetail(werr.Error(), 200)}
	}
	select {
	case <-ctx.Done():
		w.dropPending(id)
		return nil, &Error{Code: errcode.BrowserTimeout, Retryable: true,
			Message: fmt.Sprintf("browser worker command %s timed out", method)}
	case resp := <-ch:
		if resp.err != nil {
			return nil, resp.err
		}
		return resp.result, nil
	}
}

func (w *workerClient) dropPending(id int) {
	w.mu.Lock()
	delete(w.pending, id)
	w.mu.Unlock()
}

func (w *workerClient) readLoop(stdout io.Reader) {
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20) // screenshots ride CDP results
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var env struct {
			ID     *int            `json:"id"`
			OK     bool            `json:"ok"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
			Event  string          `json:"event"`
			PageID string          `json:"pageId"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(line, &env) != nil {
			continue
		}
		if env.ID != nil {
			w.mu.Lock()
			ch, ok := w.pending[*env.ID]
			if ok {
				delete(w.pending, *env.ID)
			}
			w.mu.Unlock()
			if !ok {
				continue
			}
			if env.OK {
				ch <- workerResponse{result: env.Result}
			} else {
				msg := "browser worker error"
				code := errcode.BrowserCDPError
				if env.Error != nil {
					msg = env.Error.Message
					if env.Error.Code == "page_not_found" {
						code = errcode.BrowserCDPClosed
					}
				}
				ch <- workerResponse{err: &Error{Code: code, Retryable: true,
					Message: redactDetail(msg, 500)}}
			}
			continue
		}
		// Events: CDP events route by pageId (= cdpSessionID);
		// lifecycle events become target-destroyed so the Go
		// recovery governance marks the session dead.
		if w.onEvent == nil {
			continue
		}
		switch env.Event {
		case "cdp":
			w.onEvent(env.PageID, env.Method, env.Params)
		case "page_closed", "context_closed", "browser_disconnected":
			if env.PageID != "" {
				p, _ := json.Marshal(map[string]any{"targetId": env.PageID, "sessionId": env.PageID})
				w.onEvent(env.PageID, "Target.targetDestroyed", p)
			}
		}
	}
	w.mu.Lock()
	w.closed = true
	for id, ch := range w.pending {
		ch <- workerResponse{err: &Error{Code: errcode.BrowserCDPClosed, Retryable: true,
			Message: "browser worker exited"}}
		delete(w.pending, id)
	}
	w.mu.Unlock()
}

// cdpCall implements cdpClient.call over the worker: page-level
// methods forward to the page's CDPSession; browser-level
// Target/Browser methods translate to lifecycle operations.
func (w *workerClient) cdpCall(ctx context.Context, sessionID, method string, params any) (json.RawMessage, error) {
	if sessionID != "" {
		return w.call(ctx, "cdp", map[string]any{
			"pageId": sessionID, "method": method, "params": params,
		})
	}
	p := paramsMap(params)
	switch method {
	case "Target.setDiscoverTargets", "Browser.setDownloadBehavior":
		return json.RawMessage(`{}`), nil // worker handles downloads/discovery
	case "Browser.getVersion":
		return json.Marshal(map[string]any{
			"product": "Chrome/" + w.version, "userAgent": "",
		})
	case "Browser.close":
		_, _ = w.call(ctx, "shutdown", map[string]any{})
		return json.RawMessage(`{}`), nil
	case "Target.createBrowserContext":
		w.mu.Lock()
		w.seq++
		ctxID := fmt.Sprintf("pwctx-%d", w.seq)
		w.pendingCtx[ctxID] = true
		w.mu.Unlock()
		return json.Marshal(map[string]any{"browserContextId": ctxID})
	case "Target.createTarget":
		return w.createTarget(ctx, p)
	case "Target.attachToTarget":
		targetID, _ := p["targetId"].(string)
		return json.Marshal(map[string]any{"sessionId": targetID})
	case "Target.getTargets":
		raw, err := w.call(ctx, "list_pages", map[string]any{})
		if err != nil {
			return nil, err
		}
		var list struct {
			Pages []struct {
				PageID string `json:"pageId"`
				URL    string `json:"url"`
				Title  string `json:"title"`
			} `json:"pages"`
		}
		_ = json.Unmarshal(raw, &list)
		infos := []map[string]any{}
		w.mu.Lock()
		for _, pg := range list.Pages {
			infos = append(infos, map[string]any{
				"targetId": pg.PageID, "type": "page",
				"url": pg.URL, "title": pg.Title,
				"browserContextId": w.ctxOfPage[pg.PageID],
			})
		}
		w.mu.Unlock()
		return json.Marshal(map[string]any{"targetInfos": infos})
	case "Target.closeTarget":
		targetID, _ := p["targetId"].(string)
		return json.RawMessage(`{"success":true}`), w.closePage(ctx, targetID)
	case "Target.disposeBrowserContext":
		ctxID, _ := p["browserContextId"].(string)
		w.mu.Lock()
		pageID := w.pageOfCtx[ctxID]
		delete(w.pendingCtx, ctxID)
		w.mu.Unlock()
		if pageID != "" {
			return json.RawMessage(`{}`), w.closePage(ctx, pageID)
		}
		return json.RawMessage(`{}`), nil
	default:
		return nil, &Error{Code: errcode.BrowserCDPError,
			Message: "browser-level CDP method " + method + " is not available on the Playwright runtime"}
	}
}

func (w *workerClient) createTarget(ctx context.Context, p map[string]any) (json.RawMessage, error) {
	url, _ := p["url"].(string)
	ctxID, _ := p["browserContextId"].(string)
	kind := "persistent"
	if ctxID != "" {
		kind = "isolated"
	}
	w.mu.Lock()
	w.seq++
	pageID := fmt.Sprintf("page-%d", w.seq)
	w.mu.Unlock()

	open := func(channel string) (json.RawMessage, error) {
		params := map[string]any{
			"pageId": pageID, "kind": kind, "url": url,
			"headless": w.launch.headless, "channel": channel,
			"executablePath": w.launch.executablePath,
			"args":           w.launch.args,
			"downloadDir":    w.launch.downloadDir,
		}
		if kind == "persistent" {
			params["profileDir"] = w.launch.profileDir
		}
		if w.launch.proxy != nil {
			proxy := map[string]any{"server": w.launch.proxy.server}
			if w.launch.proxy.hasCreds {
				proxy["username"] = w.launch.proxy.username
				proxy["password"] = w.launch.proxy.password
			}
			params["proxy"] = proxy
		}
		return w.call(ctx, "session_open", params)
	}
	raw, err := open(w.launch.channel)
	if err != nil && w.launch.autoChannel && w.launch.channel == "chrome" {
		// kernel=auto: Chrome channel missing/broken -> one
		// Edge attempt, then the error is real. No window
		// spray: Playwright launch failure opens nothing.
		if raw2, err2 := open("msedge"); err2 == nil {
			raw, err = raw2, nil
			w.launch.channel = "msedge"
		}
	}
	if err != nil {
		return nil, &Error{Code: errcode.BrowserLaunchFailed, Retryable: false,
			Message: "Playwright failed to start the browser (no extra window opened): " + redactDetail(err.Error(), 400) +
				". Use the trial-launch check on the settings page to verify the kernel, or switch browser.kernel (auto/chrome/edge/chromium) and retry"}
	}
	var res struct {
		BrowserVersion string `json:"browserVersion"`
	}
	if json.Unmarshal(raw, &res) == nil && res.BrowserVersion != "" {
		w.version = res.BrowserVersion
	}
	w.mu.Lock()
	w.pages[pageID] = kind
	if ctxID != "" {
		w.ctxOfPage[pageID] = ctxID
		w.pageOfCtx[ctxID] = pageID
		delete(w.pendingCtx, ctxID)
	}
	w.mu.Unlock()
	return json.Marshal(map[string]any{"targetId": pageID})
}

func (w *workerClient) closePage(ctx context.Context, pageID string) error {
	if pageID == "" {
		return nil
	}
	w.mu.Lock()
	_, known := w.pages[pageID]
	delete(w.pages, pageID)
	if ctxID := w.ctxOfPage[pageID]; ctxID != "" {
		delete(w.pageOfCtx, ctxID)
		delete(w.ctxOfPage, pageID)
	}
	w.mu.Unlock()
	if !known {
		return nil // idempotent: dispose after close
	}
	_, err := w.call(ctx, "session_close", map[string]any{"pageId": pageID})
	return err
}

func paramsMap(params any) map[string]any {
	if params == nil {
		return map[string]any{}
	}
	if m, ok := params.(map[string]any); ok {
		return m
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return map[string]any{}
	}
	m := map[string]any{}
	_ = json.Unmarshal(raw, &m)
	return m
}

// ---- worker process start / asset extraction ----

var workerExtractMu sync.Mutex

// ensureWorkerAssets extracts the embedded worker script +
// playwright-core into dir (idempotent, version-stamped by
// script hash length+mtime marker file).
func ensureWorkerAssets(dir string) error {
	workerExtractMu.Lock()
	defer workerExtractMu.Unlock()
	tgz, err := playwrightCoreArchive()
	if err != nil {
		return fmt.Errorf("decode embedded playwright-core: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	scriptPath := filepath.Join(dir, "worker.mjs")
	if cur, err := os.ReadFile(scriptPath); err != nil || string(cur) != string(workerScript) {
		if err := os.WriteFile(scriptPath, workerScript, 0o600); err != nil {
			return err
		}
	}
	// Stamp by embedded tgz hash: an upgraded binary (e.g. the
	// types/vite-stripped core) re-extracts instead of silently
	// keeping the previous extraction forever. Removal is
	// best-effort — a locked file on Windows must not break a
	// working existing extraction.
	stamp := sha256.Sum256(tgz)
	stampHex := hex.EncodeToString(stamp[:])
	stampPath := filepath.Join(dir, ".playwright-core-stamp")
	coreDir := filepath.Join(dir, "node_modules", "playwright-core")
	corePkg := filepath.Join(coreDir, "package.json")
	if cur, err := os.ReadFile(stampPath); err == nil && string(cur) == stampHex {
		if _, err := os.Stat(corePkg); err == nil {
			return nil
		}
	} else if _, err := os.Stat(corePkg); err == nil {
		if err := os.RemoveAll(coreDir); err != nil {
			return nil // keep the working extraction
		}
	}
	gz, err := gzip.NewReader(strings.NewReader(string(tgz)))
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		// tgz entries are playwright-core/... -> node_modules/playwright-core/...
		clean := filepath.Clean(hdr.Name)
		if strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
			continue
		}
		dest := filepath.Join(dir, "node_modules", clean)
		if !strings.HasPrefix(dest, filepath.Join(dir, "node_modules")+string(os.PathSeparator)) {
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			_ = os.MkdirAll(dest, 0o700)
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
				return err
			}
			f, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				f.Close()
				return err
			}
			f.Close()
		}
	}
	_ = os.WriteFile(stampPath, []byte(stampHex), 0o600)
	return nil
}

func findNode(explicit string) (string, error) {
	if explicit != "" {
		if _, err := os.Stat(explicit); err == nil {
			return explicit, nil
		}
		return "", &Error{Code: errcode.BrowserLaunchFailed,
			Message: "The Node at browser.node_path does not exist: " + explicit}
	}
	if p, err := exec.LookPath("node"); err == nil {
		return p, nil
	}
	candidates := []string{}
	if runtime.GOOS == "windows" {
		candidates = []string{
			`C:\Program Files\nodejs\node.exe`,
			filepath.Join(env.Get(env.LocalAppData), "Programs", "nodejs", "node.exe"),
		}
	} else {
		candidates = []string{"/usr/local/bin/node", "/usr/bin/node", "/opt/homebrew/bin/node"}
	}
	for _, c := range candidates {
		if c != "" {
			if _, err := os.Stat(c); err == nil {
				return c, nil
			}
		}
	}
	return "", &Error{Code: errcode.BrowserLaunchFailed,
		Message: "Node.js runtime not found (the Playwright Worker needs it, and Lever's dsh also depends on Node); install Node.js LTS and retry, or set browser.node_path in config.toml"}
}

// bundledChromiumPath finds a Playwright-downloaded Chromium in
// the standard ms-playwright cache (newest revision wins).
func bundledChromiumPath() string {
	roots := []string{}
	if v := env.Get(env.PlaywrightBrowsersPath); v != "" {
		roots = append(roots, v)
	}
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "windows":
		roots = append(roots, filepath.Join(env.Get(env.LocalAppData), "ms-playwright"))
	case "darwin":
		roots = append(roots, filepath.Join(home, "Library", "Caches", "ms-playwright"))
	default:
		roots = append(roots, filepath.Join(home, ".cache", "ms-playwright"))
	}
	var found []string
	for _, root := range roots {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), "chromium-") {
				continue
			}
			for _, rel := range []string{
				"chrome-win/chrome.exe", "chrome-win64/chrome.exe",
				"chrome-linux/chrome", "chrome-linux64/chrome",
				"chrome-mac/Chromium.app/Contents/MacOS/Chromium",
			} {
				p := filepath.Join(root, e.Name(), filepath.FromSlash(rel))
				if _, err := os.Stat(p); err == nil {
					found = append(found, p)
				}
			}
		}
	}
	if len(found) == 0 {
		return ""
	}
	sort.Strings(found)
	return found[len(found)-1]
}

// resolveWorkerLaunch maps Config kernel/executable to worker
// launch parameters. Explicit executable wins; kernel selects
// channel or bundled Chromium; auto prefers bundled, then
// Chrome channel (Edge retry in createTarget).
func (m *Manager) resolveWorkerLaunch(cfg Config, profileRoot string) (workerLaunchParams, error) {
	lp := workerLaunchParams{
		headless:    m.effectiveHeadless(cfg),
		downloadDir: m.downloadDirLocked(cfg),
		args:        append([]string(nil), cfg.ExtraArgs...),
	}
	if cfg.NoSandbox {
		lp.args = append(lp.args, "--no-sandbox")
	}
	proxy, err := parseProxyURL(cfg.ProxyURL)
	if err != nil {
		return lp, err
	}
	lp.proxy = proxy

	kernel := cfg.Kernel
	if kernel == "" {
		kernel = KernelAuto
	}
	profileKernel := kernel
	switch {
	case cfg.Executable != "":
		lp.executablePath = cfg.Executable
		profileKernel = ClassifyKernel(cfg.Executable)
	case kernel == KernelEdge:
		lp.channel = "msedge"
	case kernel == KernelChrome:
		lp.channel = "chrome"
	case kernel == KernelChromium:
		lp.executablePath = bundledChromiumPath()
		if lp.executablePath == "" {
			return lp, needsKernelError(detectKernelAvailability(kernel, "", "", nil))
		}
	default: // auto
		if p := bundledChromiumPath(); p != "" {
			lp.executablePath = p
			profileKernel = KernelChromium
		} else {
			lp.channel = "chrome"
			lp.autoChannel = true
			profileKernel = KernelChrome
		}
	}
	if profileKernel == "" || profileKernel == KernelAuto {
		profileKernel = KernelChromium
	}
	profile, err := resolveProfileDir(filepath.Join(profileRoot, profileKernel))
	if err != nil {
		return lp, err
	}
	lp.profileDir = profile
	return lp, nil
}

// startWorkerLocked launches the Node worker and returns a
// cdpClient backed by it. Caller holds procSem.
func (m *Manager) startWorkerLocked(ctx context.Context, cfg Config) (*cdpClient, error) {
	root, err := resolveProfileDir(cfg.ProfileDir)
	if err != nil {
		return nil, err
	}
	m.ownProfile = cfg.ProfileDir == ""
	m.profileRoot = root
	m.profileFallback = false
	launch, err := m.resolveWorkerLaunch(cfg, root)
	if err != nil {
		return nil, err
	}
	workerDir := cfg.WorkerDir
	if workerDir == "" {
		workerDir = filepath.Join(filepath.Dir(root), "browser-worker")
	}
	if err := ensureWorkerAssets(workerDir); err != nil {
		return nil, &Error{Code: errcode.BrowserLaunchFailed, Retryable: true,
			Message: "Extracting the Playwright Worker failed: " + redactDetail(err.Error(), 300)}
	}
	node, err := findNode(cfg.NodePath)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(node, filepath.Join(workerDir, "worker.mjs"))
	cmd.Dir = workerDir
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr := &tailBuffer{max: 8192}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, &Error{Code: errcode.BrowserLaunchFailed, Retryable: true,
			Message: "Starting the Playwright Worker failed: " + redactDetail(err.Error(), 300)}
	}
	w := &workerClient{
		cmd: cmd, stdin: stdin, stderr: stderr,
		pending: map[int]chan workerResponse{},
		onEvent: m.handleCDPEvent, launch: launch,
		pendingCtx: map[string]bool{}, pages: map[string]string{},
		ctxOfPage: map[string]string{}, pageOfCtx: map[string]string{},
	}
	go w.readLoop(stdout)
	m.cmd = cmd
	m.launchStderr = stderr
	m.cmdDone = make(chan struct{})
	m.procDead.Store(false)
	pid := cmd.Process.Pid
	go func() {
		waitErr := cmd.Wait()
		close(m.cmdDone)
		m.onProcessExit(pid, waitErr)
	}()
	pingCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	_, err = w.call(pingCtx, "ping", map[string]any{})
	cancel()
	if err != nil {
		m.killProcessLocked()
		return nil, &Error{Code: errcode.BrowserLaunchFailed, Retryable: true,
			Message: "Playwright Worker did not respond: " + redactDetail(err.Error(), 300) +
				"；worker stderr: " + redactDetail(stderr.String(), 300)}
	}
	m.profileDir = launch.profileDir
	m.exePath = launch.executablePath
	if m.exePath == "" {
		m.exePath = launch.channel // status display: channel name
	}
	m.adopted = false
	cdp := &cdpClient{worker: w, pending: map[int]chan cdpResponse{}, onEvent: m.handleCDPEvent}
	return cdp, nil
}
