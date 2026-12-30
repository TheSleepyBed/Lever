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
			Message: fmt.Sprintf("configured browser executable %q does not exist（检查 config.toml 的 browser.executable，或清空它让程序自动检测 Edge/Chrome）", explicit)}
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
			Message: "未找到 Edge/Chrome/Chromium：请安装 Microsoft Edge 或 Google Chrome，或在 config.toml 设置 browser.executable 指向 msedge.exe/chrome.exe（已搜索: " +
				strings.Join(searched, ", ") + ")"}
	}
	return candidates, searched, nil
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
			Message: fmt.Sprintf("拒绝启动：browser profile 目录 %q 是日常浏览器（Edge/Chrome）的 profile，极简浏览器必须用独立目录（默认 data/browser-profile），不会接管日常浏览器。请把 config.toml 的 browser.profile_dir 改回空或独立目录", abs)}
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return "", &Error{Code: errcode.BrowserProfileFailed,
			Message: fmt.Sprintf("cannot create isolated browser profile dir %q: %v（检查目录权限/磁盘空间）", abs, err)}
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
func buildLaunchArgs(profile string, port int, cfg Config) []string {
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
	if cfg.ProxyURL != "" {
		args = append(args, "--proxy-server="+cfg.ProxyURL)
	}
	args = append(args, sanitiseExtraArgs(cfg.ExtraArgs)...)
	// A brand-new window in the isolated profile, never a tab handed
	// to an already-running daily instance.
	args = append(args, "--new-window", "about:blank")
	return args
}

var forbiddenExtraArgPrefixes = []string{
	"--user-data-dir", "--profile-directory",
	"--remote-debugging-address", "--remote-debugging-port",
	"--remote-debugging-pipe", "--headless", "--proxy-server",
}

func sanitiseExtraArgs(extra []string) []string {
	var out []string
	for _, a := range extra {
		a = strings.TrimSpace(a)
		if a == "" || !strings.HasPrefix(a, "--") {
			continue // positional args would open URLs/profiles we did not choose
		}
		name := a
		if i := strings.Index(a, "="); i >= 0 {
			name = a[:i]
		}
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
