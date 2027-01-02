package browser

// On-demand kernel install: a machine with no Playwright
// Chromium cache and no system Chrome/Edge cannot launch the
// agent browser at all. Instead of bundling Chromium in the
// package (+~170MB for everyone) or nagging on every page, the
// mini-browser page detects the gap and offers a one-click
// install (playwright-core cli.js install chromium, using the
// embedded playwright-core + the user's Node) only when the
// user actually opens that page. Agent tool calls in the
// meantime fail with a structured browser_needs_kernel error
// pointing at that page; they never trigger a download
// themselves (a model must not start a 170MB install).

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"lever/internal/infrastructure/errcode"
)

// KernelSource is one checked kernel location for the
// mini-browser page's install card.
type KernelSource struct {
	ID        string `json:"id"` // playwright-chromium|chrome|edge|executable
	Label     string `json:"label"`
	Available bool   `json:"available"`
	Path      string `json:"path,omitempty"`
}

// KernelInstallState is the install progress the page polls
// (via /api/browser/status) while an install runs.
type KernelInstallState struct {
	State      string    `json:"state"` // idle|running|done|failed
	Percent    int       `json:"percent"`
	HasPercent bool      `json:"has_percent,omitempty"`
	Message    string    `json:"message,omitempty"`
	Error      string    `json:"error,omitempty"`
	StartedAt  time.Time `json:"started_at,omitempty"`
	FinishedAt time.Time `json:"finished_at,omitempty"`
}

// KernelAvailability answers "can the browser launch at all,
// and if not, should the page offer the Chromium install?".
type KernelAvailability struct {
	Available        bool               `json:"available"`
	NeedsInstall     bool               `json:"needs_install"`
	ConfiguredKernel string             `json:"configured_kernel"`
	UsableSource     string             `json:"usable_source,omitempty"`
	Sources          []KernelSource     `json:"sources"`
	Install          KernelInstallState `json:"install"`
}

// detectKernelAvailability is the pure core: bundled is the
// Playwright Chromium cache path ("" = absent), candidates are
// existing system browser executables. Availability respects
// the configured kernel: pinning kernel=chromium with only
// system Chrome present still needs the install, because the
// launch path would refuse the Chrome channel.
func detectKernelAvailability(kernel, explicit, bundled string, candidates []string) KernelAvailability {
	if kernel == "" {
		kernel = KernelAuto
	}
	var chromePath, edgePath string
	for _, c := range candidates {
		switch ClassifyKernel(c) {
		case KernelChrome:
			if chromePath == "" {
				chromePath = c
			}
		case KernelEdge:
			if edgePath == "" {
				edgePath = c
			}
		case KernelChromium:
			if bundled == "" {
				bundled = c
			}
		}
	}
	av := KernelAvailability{ConfiguredKernel: kernel, Sources: []KernelSource{
		{ID: "playwright-chromium", Label: "Playwright Chromium（可一键安装）", Available: bundled != "", Path: bundled},
		{ID: "chrome", Label: "系统 Google Chrome", Available: chromePath != "", Path: chromePath},
		{ID: "edge", Label: "系统 Microsoft Edge", Available: edgePath != "", Path: edgePath},
	}}
	if explicit != "" {
		_, statErr := os.Stat(explicit)
		av.Sources = append([]KernelSource{
			{ID: "executable", Label: "配置的 browser.executable", Available: statErr == nil, Path: explicit},
		}, av.Sources...)
		av.Available = statErr == nil
		if av.Available {
			av.UsableSource = "executable"
		}
		// An explicit-but-missing executable is a config error,
		// not something the Chromium install would fix (the
		// launch path honours the pin exclusively).
		av.NeedsInstall = false
		return av
	}
	switch kernel {
	case KernelChromium:
		av.Available, av.UsableSource = bundled != "", "playwright-chromium"
	case KernelChrome:
		av.Available, av.UsableSource = chromePath != "", "chrome"
	case KernelEdge:
		av.Available, av.UsableSource = edgePath != "", "edge"
	default: // auto: bundled first, then Chrome, then Edge
		switch {
		case bundled != "":
			av.Available, av.UsableSource = true, "playwright-chromium"
		case chromePath != "":
			av.Available, av.UsableSource = true, "chrome"
		case edgePath != "":
			av.Available, av.UsableSource = true, "edge"
		}
	}
	if !av.Available {
		av.UsableSource = ""
	}
	// Installing Chromium fixes auto/chromium; a pinned
	// chrome/edge with that browser missing is fixed by
	// installing that browser or switching kernel to auto —
	// the card still shows (with the sources list) so the user
	// sees why, and the install button remains useful after a
	// kernel switch. NeedsInstall therefore tracks "nothing
	// usable", not "install is the only fix".
	av.NeedsInstall = !av.Available
	return av
}

// KernelAvailability reports live kernel availability plus the
// install state. Stat-only; safe on the status poll path.
func (m *Manager) KernelAvailability() KernelAvailability {
	cfg := m.cfgSnapshot()
	av := scanKernel(cfg.Kernel, cfg.Executable).availability
	av.Install = m.kernelInstallState()
	if av.Install.State == "done" && av.Available {
		av.NeedsInstall = false
	}
	return av
}

func (m *Manager) kernelInstallState() KernelInstallState {
	m.kernelInstallMu.Lock()
	defer m.kernelInstallMu.Unlock()
	st := m.kernelInstall
	if st.State == "" {
		st.State = "idle"
	}
	return st
}

func (m *Manager) setKernelInstall(st KernelInstallState) {
	m.kernelInstallMu.Lock()
	m.kernelInstall = st
	m.kernelInstallMu.Unlock()
}

// needsKernelError is the structured refusal agent tool calls
// get when no kernel exists: not retryable, points the human
// at the mini-browser page install card.
func needsKernelError(av KernelAvailability) *Error {
	return &Error{Code: errcode.BrowserNeedsKernel, NeedsKernel: true, Retryable: false,
		Message: "No usable browser kernel on this machine (no Playwright Chromium / system Chrome / system Edge detected), so the browser cannot start. " +
			"Ask the user to open Lever's Mini browser page and click Install Chromium (on-demand download, about 150-200 MB), then retry; " +
			"do not retry this tool repeatedly — it will not succeed before installation finishes"}
}

// checkKernelAvailable gates process launch: no kernel at all
// fails fast with needs_kernel instead of a launch error the
// model might retry into window spam. Attached-CDP and
// test-pinned candidate launches skip the gate.
func (m *Manager) checkKernelAvailable(cfg Config) error {
	if cfg.CDPEndpoint != "" || len(cfg.Candidates) > 0 {
		return nil
	}
	av := m.KernelAvailability()
	if av.Available || cfg.Executable != "" {
		// Explicit executable missing is reported by the
		// launch path with the config hint; the install card
		// would not fix a pinned path.
		return nil
	}
	return needsKernelError(av)
}

// StartKernelInstall begins (or joins) the Chromium download.
// Idempotent while running; a finished/failed install can be
// retried by calling again. Owner-page only at the API layer:
// agent tokens never reach it.
func (m *Manager) StartKernelInstall() KernelAvailability {
	av := m.KernelAvailability()
	if av.Available || av.Install.State == "running" {
		return av
	}
	cfg := m.cfgSnapshot()
	m.setKernelInstall(KernelInstallState{State: "running", Message: "准备安装 Chromium…", StartedAt: time.Now()})
	go m.runKernelInstall(cfg)
	av.Install = m.kernelInstallState()
	return av
}

var installPercentRe = regexp.MustCompile(`(\d{1,3})%`)

// parseInstallProgress extracts a percent + short label from
// one playwright install output line ("Downloading Chrome for
// Testing 161... |■■■■ | 42% of 170 MiB"). ok=false when the
// line carries no progress.
func parseInstallProgress(line string) (percent int, label string, ok bool) {
	mt := installPercentRe.FindStringSubmatch(line)
	if mt == nil {
		return 0, "", false
	}
	p, err := strconv.Atoi(mt[1])
	if err != nil || p < 0 || p > 100 {
		return 0, "", false
	}
	label = strings.TrimSpace(line)
	if i := strings.Index(label, "|"); i >= 0 {
		label = strings.TrimSpace(label[:i])
	}
	if len(label) > 80 {
		label = label[:80]
	}
	return p, label, true
}

func (m *Manager) runKernelInstall(cfg Config) {
	fail := func(err error) {
		st := m.kernelInstallState()
		st.State = "failed"
		st.Error = redactDetail(err.Error(), 400)
		st.Message = "安装失败，可重试；也可手动运行 npx playwright install chromium 后刷新本页"
		st.FinishedAt = time.Now()
		m.setKernelInstall(st)
		m.appendLog(ActionLogEntry{Action: "browser_kernel_install", OK: false,
			Code: errcode.BrowserNeedsKernel, Detail: st.Error})
	}
	workerDir := cfg.WorkerDir
	if workerDir == "" {
		if cfg.ProfileDir != "" {
			abs, err := filepath.Abs(cfg.ProfileDir)
			if err != nil {
				fail(err)
				return
			}
			workerDir = filepath.Join(filepath.Dir(abs), "browser-worker")
		} else if cache, err := os.UserCacheDir(); err == nil {
			workerDir = filepath.Join(cache, "lever", "browser-worker")
		} else {
			fail(fmt.Errorf("无法确定 Worker 目录：%v", err))
			return
		}
	}
	if err := ensureWorkerAssets(workerDir); err != nil {
		fail(fmt.Errorf("解压 Playwright Worker 失败：%v", err))
		return
	}
	node, err := findNode(cfg.NodePath)
	if err != nil {
		fail(err)
		return
	}
	cli := filepath.Join(workerDir, "node_modules", "playwright-core", "cli.js")
	if _, err := os.Stat(cli); err != nil {
		fail(fmt.Errorf("playwright-core cli.js 不存在（%s）：%v", cli, err))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, cli, "install", "chromium")
	cmd.Dir = workerDir
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		fail(err)
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		fail(err)
		return
	}
	if err := cmd.Start(); err != nil {
		fail(fmt.Errorf("启动 Chromium 安装失败：%v", err))
		return
	}
	var wg sync.WaitGroup
	drain := func(r io.Reader) {
		defer wg.Done()
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		sc.Split(scanLinesCR)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			st := m.kernelInstallState()
			if st.State != "running" {
				continue
			}
			if p, label, ok := parseInstallProgress(line); ok {
				st.Percent, st.HasPercent = p, true
				if label != "" {
					st.Message = label
				}
			} else if len(line) <= 160 {
				st.Message = line
			}
			m.setKernelInstall(st)
		}
	}
	wg.Add(2)
	go drain(stdout)
	go drain(stderr)
	wg.Wait()
	if err := cmd.Wait(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			fail(fmt.Errorf("Chromium 安装超时（20 分钟），检查网络/代理后重试"))
			return
		}
		fail(fmt.Errorf("Chromium 安装未完成：%v", err))
		return
	}
	if bundledChromiumPath() == "" {
		fail(fmt.Errorf("安装命令结束但仍未检测到 Chromium 缓存"))
		return
	}
	st := m.kernelInstallState()
	st.State = "done"
	st.Percent, st.HasPercent = 100, true
	st.Message = "Chromium 已安装，浏览器现在可用"
	st.Error = ""
	st.FinishedAt = time.Now()
	m.setKernelInstall(st)
	m.appendLog(ActionLogEntry{Action: "browser_kernel_install", OK: true,
		Detail: "playwright chromium installed on demand from mini-browser page"})
}

// scanLinesCR splits on \r or \n (playwright progress redraws
// with carriage returns).
func scanLinesCR(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	for i, b := range data {
		if b == '\n' || b == '\r' {
			return i + 1, data[:i], nil
		}
	}
	if atEOF {
		return len(data), data, nil
	}
	return 0, nil, nil
}
