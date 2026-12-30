package acp

// dsh discovery: find an existing DeepSeek Harness install
// BEFORE asking the user to download one. Search order:
// explicit path (config / manually entered) -> PATH -> package
// manager global bins (npm/pnpm/yarn queried live, cached) ->
// well-known install locations for npm/pnpm/yarn/nvm/fnm/volta/
// bun/scoop/chocolatey, Windows first-class. Only when all of
// that fails does the UI offer the pinned download.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"lever/internal/infrastructure/config"
	"lever/internal/infrastructure/env"
)

// ResolveExplicit resolves a user-supplied dsh path: a file, a
// directory containing the dsh binary, or a bare command name on
// PATH. Returns "" when it does not resolve.
func ResolveExplicit(explicit string) string {
	explicit = strings.Trim(strings.TrimSpace(explicit), `"'`)
	if explicit == "" {
		return ""
	}
	// A bare command name resolves via PATH only, never via a
	// same-named directory in the cwd (./dsh/node_modules/.bin
	// is exactly the planted-binary shape, R04-14). A relative
	// path the user typed with a separator (./dsh, data/tools)
	// is still honoured as an explicit choice.
	bareName := !strings.ContainsAny(explicit, `/\`) && explicit != "." && explicit != ".."
	if st, err := os.Stat(explicit); err == nil && !bareName {
		if !st.IsDir() {
			if abs, err := filepath.Abs(explicit); err == nil {
				return abs
			}
			return explicit
		}
		for _, name := range binNames(runtime.GOOS) {
			cand := filepath.Join(explicit, name)
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				if abs, err := filepath.Abs(cand); err == nil {
					return abs
				}
				return cand
			}
		}
		// A project dir with node_modules/.bin/dsh.
		for _, name := range binNames(runtime.GOOS) {
			cand := filepath.Join(explicit, "node_modules", ".bin", name)
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				if abs, err := filepath.Abs(cand); err == nil {
					return abs
				}
				return cand
			}
		}
		return ""
	}
	if p, err := exec.LookPath(explicit); err == nil && filepath.IsAbs(p) {
		// A relative PATH entry ("." / "") would resolve into
		// the cwd — never execute a dsh planted there (R04-14).
		return p
	}
	return ""
}

func binNames(goos string) []string {
	if goos == "windows" {
		return []string{"dsh.cmd", "dsh.exe", "dsh.bat", "dsh"}
	}
	return []string{"dsh"}
}

// DiscoverPath resolves the dsh executable. An explicit path
// that does not resolve falls through to auto-detection rather
// than reporting "not found" (a stale config entry must not
// hide a working install). "" means truly not found anywhere.
func DiscoverPath(explicit string) string {
	if p := ResolveExplicit(explicit); p != "" {
		return p
	}
	for _, name := range binNames(runtime.GOOS) {
		if p, err := exec.LookPath(name); err == nil && filepath.IsAbs(p) {
			return p
		}
	}
	for _, dir := range candidateDirs() {
		for _, name := range binNames(runtime.GOOS) {
			cand := filepath.Join(dir, name)
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				return cand // candidateDirs are absolute-only
			}
		}
	}
	return ""
}

// SearchedLocations summarises where discovery looked, for the
// not-found hint (so the user can see their install spot was
// actually checked, or fill the path manually).
func SearchedLocations() string {
	if runtime.GOOS == "windows" {
		return "已搜索 PATH、npm/pnpm/yarn 全局目录、nvm/fnm/volta/bun/scoop/chocolatey、Program Files\\nodejs、用户目录；也可以在下方手动填写 dsh 路径"
	}
	return "已搜索 PATH、npm/pnpm/yarn 全局目录、nvm/fnm/volta/bun、~/.local/bin、/usr/local/bin；也可以在下方手动填写 dsh 路径"
}

func candidateDirs() []string {
	home, _ := os.UserHomeDir()
	exe, _ := os.Executable()
	exeDir := filepath.Dir(exe)
	var dirs []string
	add := func(parts ...string) {
		for _, p := range parts {
			if p != "" {
				dirs = append(dirs, p)
			}
		}
	}
	join := filepath.Join

	// Our own wizard install + bundled locations first,
	// anchored at the executable's directory — never the cwd:
	// launching Lever from a directory containing a planted
	// node_modules/.bin/dsh must not execute it (R04-14). The
	// supervisor additionally checks <dataDir>/tools/dsh.
	if exeDir != "" {
		add(join(exeDir, "data", "tools", "dsh", "node_modules", ".bin"),
			join(exeDir, "dsh", "node_modules", ".bin"))
	}
	// Live package-manager global bins (custom prefixes etc.).
	add(managerGlobalBins()...)

	if runtime.GOOS == "windows" {
		appData := env.Get(env.AppData)
		local := env.Get(env.LocalAppData)
		profile := env.Get(env.UserProfile)
		if profile == "" {
			profile = home
		}
		progFiles := env.Get(env.ProgramFiles)
		progFiles86 := env.Get(env.ProgramFiles86)
		progData := env.Get(env.ProgramData)
		if appData != "" {
			add(join(appData, "npm"), join(appData, "pnpm"))
		}
		if local != "" {
			add(join(local, "npm"), join(local, "pnpm"),
				join(local, "Yarn", "bin"), join(local, "Volta", "bin"))
		}
		if profile != "" {
			add(join(profile, ".volta", "bin"),
				join(profile, ".bun", "bin"),
				join(profile, "scoop", "shims"),
				join(profile, ".npm-global"),
				join(profile, ".local", "bin"),
				join(profile, "AppData", "Local", "pnpm"),
				join(profile, "AppData", "Roaming", "npm"))
		}
		if progFiles != "" {
			add(join(progFiles, "nodejs"))
		}
		if progFiles86 != "" {
			add(join(progFiles86, "nodejs"))
		}
		if progData != "" {
			add(join(progData, "chocolatey", "bin"))
		}
		// nvm-windows: NVM_HOME holds one dir per node version,
		// NVM_SYMLINK points at the active one.
		if v := env.Get(env.NVMSymlink); v != "" {
			add(v)
		}
		for _, root := range []string{env.Get(env.NVMHome),
			join(appData, "nvm"), join(local, "nvm")} {
			add(globDirs(join(root, "*"))...)
		}
		// fnm: FNM_DIR or %APPDATA%\fnm\node-versions\<v>\installation
		fnmRoots := []string{env.Get(env.FNMDir)}
		if appData != "" {
			fnmRoots = append(fnmRoots, join(appData, "fnm"))
		}
		if local != "" {
			fnmRoots = append(fnmRoots, join(local, "fnm"))
		}
		for _, root := range fnmRoots {
			if root == "" {
				continue
			}
			add(globDirs(join(root, "node-versions", "*", "installation"))...)
			add(join(root, "aliases", "default"))
		}
		// Git-Bash style nvm under the profile.
		if profile != "" {
			add(globDirs(join(profile, ".nvm", "versions", "node", "*"))...)
			add(join(profile, "dsh-spike", "node_modules", ".bin"),
				join(profile, "dsh", "node_modules", ".bin"))
		}
	} else {
		if home != "" {
			add(join(home, ".npm-global", "bin"),
				join(home, ".volta", "bin"),
				join(home, ".bun", "bin"),
				join(home, ".local", "share", "pnpm"),
				join(home, "Library", "pnpm"),
				join(home, ".yarn", "bin"),
				join(home, ".local", "bin"),
				join(home, "dsh-spike", "node_modules", ".bin"),
				join(home, "dsh", "node_modules", ".bin"))
			add(globDirs(join(home, ".nvm", "versions", "node", "*", "bin"))...)
			add(globDirs(join(home, ".local", "share", "fnm", "node-versions", "*", "installation", "bin"))...)
			add(globDirs(join(home, "Library", "Application Support", "fnm", "node-versions", "*", "installation", "bin"))...)
		}
		add("/usr/local/bin", "/opt/homebrew/bin", "/usr/bin")
	}
	// De-duplicate, keep order; newest node version dirs first
	// is handled by globDirs sorting descending.
	seen := map[string]bool{}
	out := dirs[:0]
	for _, d := range dirs {
		// Absolute paths only (R04-14): a relative candidate
		// (relative env var, package-manager reply, exeDir)
		// would resolve against the cwd at exec time.
		if d == "" || seen[d] || !filepath.IsAbs(d) {
			continue
		}
		seen[d] = true
		out = append(out, d)
	}
	return out
}

// globDirs expands a pattern to existing directories, sorted
// descending so newer node versions win.
func globDirs(pattern string) []string {
	if pattern == "" || strings.HasPrefix(pattern, "*") {
		return nil
	}
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil
	}
	var dirs []string
	for _, m := range matches {
		if st, err := os.Stat(m); err == nil && st.IsDir() {
			dirs = append(dirs, m)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(dirs)))
	return dirs
}

// ---- live package-manager global bin queries (cached) ----

var (
	mgrMu     sync.Mutex
	mgrCache  []string
	mgrCached time.Time
)

// managerGlobalBins asks npm/pnpm/yarn where their global bins
// live (covers custom prefixes the static list cannot know).
// Bounded and cached for a minute; failures are silent.
func managerGlobalBins() []string {
	mgrMu.Lock()
	defer mgrMu.Unlock()
	if mgrCache != nil && time.Since(mgrCached) < time.Minute {
		return mgrCache
	}
	var bins []string
	query := func(name string, args ...string) string {
		p, err := exec.LookPath(name)
		if err != nil {
			return ""
		}
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		argv := wrapArgv(p, args)
		out, err := exec.CommandContext(ctx, argv[0], argv[1:]...).Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	if prefix := query("npm", "config", "get", "prefix"); prefix != "" {
		if runtime.GOOS == "windows" {
			bins = append(bins, prefix)
		} else {
			bins = append(bins, filepath.Join(prefix, "bin"))
		}
	}
	if bin := query("pnpm", "bin", "-g"); bin != "" {
		bins = append(bins, bin)
	}
	if bin := query("yarn", "global", "bin"); bin != "" {
		bins = append(bins, bin)
	}
	mgrCache, mgrCached = bins, time.Now()
	return bins
}

// wrapArgv makes .cmd/.bat shims executable on Windows: Go's
// CreateProcess cannot launch them directly, they must go
// through cmd.exe /c. This was a real failure mode for
// npm-global installs (dsh.cmd).
func wrapArgv(path string, args []string) []string {
	return wrapArgvFor(runtime.GOOS, path, args)
}

func wrapArgvFor(goos, path string, args []string) []string {
	if goos == "windows" {
		lower := strings.ToLower(path)
		if strings.HasSuffix(lower, ".cmd") || strings.HasSuffix(lower, ".bat") {
			return append([]string{"cmd.exe", "/c", path}, args...)
		}
	}
	return append([]string{path}, args...)
}

// InstallHint tells the user exactly how to get dsh; used whenever
// discovery fails so the UI never pretends sub-agents can run.
func InstallHint() string {
	return "未找到 DeepSeek Harness（" + SearchedLocations() +
		"）。填好路径点验证即可直接用；或在环境检测页确认下载固定版 " +
		config.PinnedDSHVersion + " 到 data/tools/dsh"
}
