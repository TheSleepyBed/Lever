package browser

import (
	"fmt"
	"lever/internal/infrastructure/env"
	"lever/internal/infrastructure/errcode"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// Browser discovery + isolated-profile enforcement.
//
// Windows reality this guards against (user real-machine reports):
//   - Edge installs under "Program Files (x86)" even on 64-bit
//     Windows, Chrome under either Program Files root or
//     %LOCALAPPDATA%; the ProgramFiles(x86) env var is not always
//     present in the agent's environment, so literal fallbacks are
//     included, and the registry App Paths keys are consulted.
//   - A relative --user-data-dir (data\browser-profile, from the
//     default relative data_dir) is not reliably honoured by
//     Chromium on Windows: it can fall back to the user's daily
//     profile/instance, so the "isolated" browser opened inside
//     everyday Chrome with its logins. The profile dir is therefore
//     always resolved to an absolute path, daily-profile locations
//     are refused outright, and ExtraArgs cannot override it.

// FindBrowser locates Edge/Chromium. It returns the path, the list of
// places searched, and a structured error when nothing is found so
// the UI can tell the user exactly what to install or configure.
func FindBrowser(explicit string) (string, []string, error) {
	candidates, searched, err := FindBrowserCandidates(explicit)
	if err != nil {
		return "", searched, err
	}
	return candidates[0], searched, nil
}

// FindBrowserCandidates returns every existing browser executable in
// preference order (launch tries them in turn, so one broken install
// does not kill the feature), plus every place searched for
// diagnostics. An explicit path / LEVER_BROWSER (legacy
// PRIVATE_AGENT_BROWSER) is honoured
// exclusively: if the user pinned a browser, silently launching a
// different one would be worse than a clear error.
func FindBrowserCandidates(explicit string) (candidates, searched []string, err error) {
	exists := func(p string) bool {
		if p == "" {
			return false
		}
		searched = append(searched, p)
		info, err := os.Stat(p)
		return err == nil && !info.IsDir()
	}
	if explicit != "" {
		if exists(explicit) {
			return []string{explicit}, searched, nil
		}
		return nil, searched, &Error{Code: errcode.BrowserNotFound,
			Message: fmt.Sprintf("configured browser executable %q does not exist (check browser.executable in config.toml, or clear it to auto-detect Edge/Chrome)", explicit)}
	}
	explicitEnv := env.First(env.LeverBrowser, env.PrivateAgentBrow)
	if explicitEnv != "" {
		if exists(explicitEnv) {
			return []string{explicitEnv}, searched, nil
		}
		searched = append(searched, "(LEVER_BROWSER set but missing, falling through to auto-detect)")
	}
	seen := map[string]bool{}
	add := func(p string) {
		key := p
		if runtime.GOOS == "windows" {
			key = strings.ToLower(p)
		}
		if p == "" || seen[key] {
			return
		}
		seen[key] = true
		if exists(p) {
			candidates = append(candidates, p)
		}
	}
	for _, p := range registryBrowserPaths() { // Windows App Paths; nil elsewhere
		add(p)
	}
	for _, p := range knownBrowserPaths() {
		add(p)
	}
	// Playwright-downloaded Chromium (on-demand install from
	// the mini-browser page) is a first-class kernel too, so
	// the CDP runtime and detection see it, not only the
	// Playwright worker launch path.
	add(bundledChromiumPath())
	for _, name := range []string{"msedge", "microsoft-edge", "microsoft-edge-stable",
		"chromium", "chromium-browser", "google-chrome", "google-chrome-stable", "chrome"} {
		searched = append(searched, "PATH:"+name)
		if p, err := exec.LookPath(name); err == nil {
			key := p
			if runtime.GOOS == "windows" {
				key = strings.ToLower(p)
			}
			if !seen[key] {
				seen[key] = true
				candidates = append(candidates, p)
			}
		}
	}
	if len(candidates) == 0 {
		return nil, searched, &Error{Code: errcode.BrowserNotFound,
			Message: "No Edge/Chrome/Chromium found: install Microsoft Edge or Google Chrome, or set browser.executable in config.toml to msedge.exe/chrome.exe (searched: " +
				strings.Join(searched, ", ") + ")"}
	}
	return candidates, searched, nil
}

// Kernel names for browser.kernel / the settings page picker.
const (
	KernelAuto     = "auto"
	KernelEdge     = "edge"
	KernelChrome   = "chrome"
	KernelChromium = "chromium"
)

// ClassifyKernel names the browser family an executable path
// belongs to ("edge"|"chrome"|"chromium"|"" unknown). Path
// segments decide ambiguous chrome.exe installs (Chromium's
// chrome.exe lives under a Chromium directory).
func ClassifyKernel(path string) string {
	low := strings.ToLower(strings.ReplaceAll(path, "\\", "/"))
	base := low[strings.LastIndex(low, "/")+1:]
	switch {
	case strings.Contains(base, "msedge") || strings.Contains(base, "microsoft-edge") ||
		strings.Contains(low, "microsoft/edge") || strings.Contains(low, "microsoft edge"):
		return KernelEdge
	case strings.Contains(low, "chromium"):
		return KernelChromium
	case strings.Contains(base, "chrome") || strings.Contains(low, "google/chrome") ||
		strings.Contains(low, "google chrome"):
		return KernelChrome
	}
	return ""
}

// KernelDisplayName is the human label for a kernel id.
func KernelDisplayName(kernel string) string {
	switch kernel {
	case KernelEdge:
		return "Microsoft Edge"
	case KernelChrome:
		return "Google Chrome"
	case KernelChromium:
		return "Chromium"
	case KernelAuto:
		return "自动检测"
	}
	return kernel
}

// Detection is the settings-page kernel report: what would
// actually launch right now, and why not when nothing would.
type Detection struct {
	Kernel     string   `json:"kernel"`      // configured choice
	Actual     string   `json:"actual"`      // detected family ("" = none)
	ActualName string   `json:"actual_name"` // display label
	Path       string   `json:"path"`        // executable that would launch
	Searched   []string `json:"searched"`    // every place looked
	Error      string   `json:"error,omitempty"`
	Hint       string   `json:"hint,omitempty"`
}

// kernelScan is the single kernel-detection pass both views
// (settings Detection, mini-browser KernelAvailability) are
// derived from, so they can never disagree about what exists
// on the machine. One candidate scan, two views.
type kernelScan struct {
	candidates   []string
	searched     []string
	err          error
	availability KernelAvailability
}

func scanKernel(kernel, explicit string) kernelScan {
	if kernel == "" {
		kernel = KernelAuto
	}
	candidates, searched, err := FindBrowserCandidates(explicit)
	return kernelScan{
		candidates: candidates, searched: searched, err: err,
		availability: detectKernelAvailability(kernel, explicit, bundledChromiumPath(), candidates),
	}
}

// DetectKernel resolves kernel+explicit to the executable that
// would launch, without launching anything.
func DetectKernel(kernel, explicit string) Detection {
	if kernel == "" {
		kernel = KernelAuto
	}
	scan := scanKernel(kernel, explicit)
	candidates, searched := scan.candidates, scan.searched
	if explicit == "" && kernel != KernelAuto {
		var filtered []string
		for _, c := range candidates {
			if ClassifyKernel(c) == kernel {
				filtered = append(filtered, c)
			}
		}
		candidates = filtered
	}
	d := Detection{Kernel: kernel, Searched: searched}
	if scan.err != nil || len(candidates) == 0 {
		if scan.err != nil {
			d.Error = scan.err.Error()
		} else {
			d.Error = (&Error{Code: errcode.BrowserNotFound,
				Message: "未找到所选浏览器内核 " + KernelDisplayName(kernel) +
					"：请安装它，或在设置页改选「自动检测」/其他内核，或填 browser.executable 全路径（已搜索: " +
					strings.Join(searched, ", ") + ")"}).Error()
		}
		d.Hint = "安装所选浏览器，或改选「自动检测」，或在 browser.executable 填 msedge.exe/chrome.exe 全路径"
		return d
	}
	d.Path = candidates[0]
	d.Actual = ClassifyKernel(d.Path)
	d.ActualName = KernelDisplayName(d.Actual)
	if d.ActualName == "" {
		d.ActualName = "未知内核"
	}
	return d
}

// FindBrowserCandidatesForKernel is FindBrowserCandidates with a
// family filter: kernel=edge|chrome|chromium only returns that
// family (fail-closed with the searched list when absent —
// silently launching a different browser than chosen would be
// worse). An explicit path always wins over the kernel choice.
func FindBrowserCandidatesForKernel(explicit, kernel string) ([]string, []string, error) {
	candidates, searched, err := FindBrowserCandidates(explicit)
	if err != nil || explicit != "" || kernel == "" || kernel == KernelAuto {
		return candidates, searched, err
	}
	var filtered []string
	for _, c := range candidates {
		if ClassifyKernel(c) == kernel {
			filtered = append(filtered, c)
		}
	}
	if len(filtered) == 0 {
		return nil, searched, &Error{Code: errcode.BrowserNotFound,
			Message: "Selected browser kernel not found: " + KernelDisplayName(kernel) +
				". Install it, pick auto-detect/another kernel on the settings page, or set the full browser.executable path (searched: " +
				strings.Join(searched, ", ") + ")"}
	}
	return filtered, searched, nil
}

func knownBrowserPaths() []string {
	switch runtime.GOOS {
	case "windows":
		return windowsBrowserPaths(env.Get)
	case "darwin":
		return []string{
			"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
		}
	default:
		return []string{
			"/usr/bin/microsoft-edge", "/usr/bin/microsoft-edge-stable",
			"/usr/bin/chromium", "/usr/bin/chromium-browser",
			"/usr/bin/google-chrome", "/usr/bin/google-chrome-stable",
			"/opt/google/chrome/chrome", "/opt/microsoft/msedge/msedge",
			"/snap/bin/chromium",
		}
	}
}

// windowsBrowserPaths builds the candidate list from the environment,
// with literal C:\ fallbacks for when the agent was started without
// the usual ProgramFiles variables (service/scheduled-task/minimal
// env). Pure function of getenv so it is testable on any OS; paths
// are joined with backslashes explicitly.
func windowsBrowserPaths(getenv func(string) string) []string {
	join := func(parts ...string) string { return strings.Join(parts, `\`) }
	var bases []string
	seenBase := map[string]bool{}
	addBase := func(b string) {
		b = strings.TrimRight(strings.TrimSpace(b), `\`)
		if b == "" || seenBase[strings.ToLower(b)] {
			return
		}
		seenBase[strings.ToLower(b)] = true
		bases = append(bases, b)
	}
	// Edge's real home first: 64-bit Windows still installs it x86.
	addBase(getenv("ProgramFiles(x86)"))
	addBase(getenv("ProgramFiles"))
	addBase(getenv("LOCALAPPDATA"))
	drive := strings.TrimRight(getenv("SystemDrive"), `\`)
	if drive == "" {
		drive = "C:"
	}
	addBase(drive + `\Program Files (x86)`)
	addBase(drive + `\Program Files`)
	if home := getenv("USERPROFILE"); home != "" {
		addBase(join(strings.TrimRight(home, `\`), "AppData", "Local"))
	}
	rels := [][3]string{
		{"Microsoft", "Edge", "Application"},
		{"Google", "Chrome", "Application"},
		{"Chromium", "Application", ""},
		{"Microsoft", "Edge Beta", "Application"},
		{"Google", "Chrome Beta", "Application"},
	}
	exes := []string{"msedge.exe", "chrome.exe", "chrome.exe", "msedge.exe", "chrome.exe"}
	var paths []string
	// Vendor-major order: every Edge location before any Chrome, so
	// a machine with both keeps the previous Edge-first behaviour.
	for i, rel := range rels {
		for _, base := range bases {
			parts := []string{base, rel[0], rel[1]}
			if rel[2] != "" {
				parts = append(parts, rel[2])
			}
			paths = append(paths, join(append(parts, exes[i])...))
		}
	}
	return paths
}

// dailyProfileRoots returns the well-known everyday-browser profile
// locations for this OS/user. The agent browser must never use one:
// that would hand the model the user's logged-in sessions.
func dailyProfileRoots() []string {
	var roots []string
	switch runtime.GOOS {
	case "windows":
		local := env.Get(env.LocalAppData)
		if local == "" {
			if home := env.Get(env.UserProfile); home != "" {
				local = filepath.Join(home, "AppData", "Local")
			}
		}
		if local != "" {
			roots = append(roots,
				filepath.Join(local, "Microsoft", "Edge", "User Data"),
				filepath.Join(local, "Google", "Chrome", "User Data"),
				filepath.Join(local, "Chromium", "User Data"),
				filepath.Join(local, "BraveSoftware", "Brave-Browser", "User Data"),
			)
		}
	case "darwin":
		if home, err := os.UserHomeDir(); err == nil {
			roots = append(roots,
				filepath.Join(home, "Library", "Application Support", "Microsoft Edge"),
				filepath.Join(home, "Library", "Application Support", "Google", "Chrome"),
				filepath.Join(home, "Library", "Application Support", "Chromium"),
			)
		}
	default:
		if home, err := os.UserHomeDir(); err == nil {
			roots = append(roots,
				filepath.Join(home, ".config", "microsoft-edge"),
				filepath.Join(home, ".config", "google-chrome"),
				filepath.Join(home, ".config", "chromium"),
				filepath.Join(home, ".config", "BraveSoftware", "Brave-Browser"),
			)
		}
	}
	return roots
}

// isDailyProfilePath reports whether dir is (or is inside) a daily
// browser profile root. Pure string logic (separator- and
// case-insensitive) so Windows paths can be tested anywhere.
func isDailyProfilePath(dir string, roots []string) bool {
	norm := func(p string) string {
		p = strings.ReplaceAll(p, "/", `\`)
		p = strings.TrimRight(p, `\`)
		return strings.ToLower(p)
	}
	d := norm(dir)
	for _, root := range roots {
		r := norm(root)
		if d == r || strings.HasPrefix(d, r+`\`) {
			return true
		}
	}
	// Shape-based backstop even when LOCALAPPDATA is unknown:
	// ...\Google\Chrome\User Data[\...] and friends are never ours.
	for _, frag := range []string{
		`\google\chrome\user data`, `\microsoft\edge\user data`,
		`\chromium\user data`, `\brave-browser\user data`,
		`/.config/google-chrome`, `/.config/microsoft-edge`, `/.config/chromium`,
	} {
		f := strings.ReplaceAll(frag, "/", `\`)
		if strings.Contains(d, f+`\`) || strings.HasSuffix(d, f) {
			return true
		}
	}
	return false
}

// resolveProfileDir makes the isolated profile path absolute (a
// relative --user-data-dir can be ignored by Chromium on Windows,
// silently reusing the daily profile), creates it, refuses daily
// profile locations, and drops a sentinel so later runs can tell
// "our profile" from a foreign one.
func resolveProfileDir(dir string) (string, error) {
	if dir == "" {
		tmp, err := os.MkdirTemp("", "lever-browser-")
		if err != nil {
			return "", &Error{Code: errcode.BrowserProfileFailed, Message: "cannot create isolated browser profile dir: " + err.Error()}
		}
		dir = tmp
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", &Error{Code: errcode.BrowserProfileFailed, Message: "cannot resolve browser profile dir " + dir + ": " + err.Error()}
	}
	abs = filepath.Clean(abs)
	if isDailyProfilePath(abs, dailyProfileRoots()) {
		return "", &Error{Code: errcode.BrowserProfileIsDaily,
			Message: fmt.Sprintf("Refusing to start: browser profile directory %q is the daily browser's (Edge/Chrome) profile; the mini browser must use an isolated directory (default data/browser-profile) and never takes over the daily browser. Set browser.profile_dir in config.toml back to empty or an isolated directory", abs)}
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return "", &Error{Code: errcode.BrowserProfileFailed,
			Message: fmt.Sprintf("cannot create isolated browser profile dir %q: %v (check directory permissions/disk space)", abs, err)}
	}
	sentinel := filepath.Join(abs, ".lever-profile")
	if _, err := os.Stat(sentinel); os.IsNotExist(err) {
		_ = os.WriteFile(sentinel, []byte("Lever isolated browser profile; not your daily Edge/Chrome profile\n"), 0o600)
	}
	return abs, nil
}

// buildLaunchArgs assembles the Chromium command line. The isolated
// profile and loopback CDP bind are non-negotiable: ExtraArgs that
// try to override them (or smuggle a positional URL) are stripped.
// No startup URL/window flag: an unconditional about:blank tab used
// to survive next to the navigated one (double-tab report). The
// session layer claims the browser's own initial window target, or
// creates one (headed: that also creates the window) — see
// claimMainTarget/createSessionTarget.
func buildLaunchArgs(profile string, port int, cfg Config) ([]string, error) {
	args := []string{
		"--remote-debugging-address=127.0.0.1", // CDP loopback only, always
		fmt.Sprintf("--remote-debugging-port=%d", port),
		"--user-data-dir=" + profile, // absolute, isolated; see resolveProfileDir
		"--profile-directory=Default",
		"--no-first-run",
		"--no-default-browser-check",
		"--no-service-autorun",
		"--disable-extensions",
		"--disable-sync",
		"--disable-background-networking",
		"--mute-audio",
	}
	if cfg.Headless {
		args = append(args, "--headless=new", "--disable-gpu")
	}
	if cfg.NoSandbox {
		args = append(args, "--no-sandbox")
	}
	proxy, err := parseProxyURL(cfg.ProxyURL)
	if err != nil {
		return nil, err
	}
	if proxy != nil {
		// scheme://host:port only — credentials in argv both break
		// Chrome's proxy parser (ERR_NO_SUPPORTED_PROXIES) and leak
		// via the process list; they are answered over CDP (proxy.go).
		args = append(args, "--proxy-server="+proxy.server)
	}
	args = append(args, sanitiseExtraArgs(cfg.ExtraArgs)...)
	return args, nil
}

var forbiddenExtraArgPrefixes = []string{
	"--user-data-dir", "--profile-directory",
	"--remote-debugging-address", "--remote-debugging-port",
	"--remote-debugging-pipe", "--headless", "--proxy-server",
	// Window/tab creation belongs to the session layer; an extra
	// --new-window/--new-tab would resurrect the stray blank tab.
	"--new-window", "--new-tab",
	// Phase 5: extra_args must not weaken the security model —
	// no disabling TLS verification or web security, no DNS
	// remapping around the private-network guard, no proxy
	// bypass, no extension/sideload or download redirection.
	"--ignore-certificate-errors", "--allow-insecure-localhost",
	"--disable-web-security", "--disable-site-isolation-trials",
	"--host-resolver-rules", "--proxy-bypass-list", "--no-proxy-server",
	"--load-extension", "--disable-extensions-except",
	"--download-default-directory", "--allow-running-insecure-content",
	"--unsafely-treat-insecure-origin-as-secure",
	"--disable-features", // too broad: can disable site isolation etc.
}

func sanitiseExtraArgs(extra []string) []string {
	var out []string
	for _, a := range extra {
		a = strings.TrimSpace(a)
		if a == "" || !strings.HasPrefix(a, "-") {
			continue // positional args would open URLs/profiles we did not choose
		}
		name := a
		if i := strings.Index(a, "="); i >= 0 {
			name = a[:i]
		}
		// Chromium accepts single-dash spellings too; compare
		// the canonical double-dash form.
		name = "--" + strings.TrimLeft(name, "-")
		forbidden := false
		for _, p := range forbiddenExtraArgPrefixes {
			if name == p {
				forbidden = true
				break
			}
		}
		if !forbidden {
			out = append(out, a)
		}
	}
	return out
}
