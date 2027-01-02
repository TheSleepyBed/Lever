package policy

import (
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"

	"lever/internal/infrastructure/jsonstore"
	"lever/internal/infrastructure/tomledit"
	"lever/internal/kernel"
)

// Permission modes (v0.23, user spec): readonly / approval (default)
// / full. Full access lets the model do anything — UI shows a red
// warning. Whitelist rules always allow an action and/or path
// prefix in approval mode; revocable in settings.
const (
	ModeReadonly = "readonly"
	ModeApproval = "approval"
	ModeFull     = "full"
)

type WhitelistRule struct {
	Action string `json:"action,omitempty"` // e.g. file_write, shell, download; "" = any
	Path   string `json:"path,omitempty"`   // path prefix; "" = any
}

type Permissions struct {
	Mode      string          `json:"mode"`
	Whitelist []WhitelistRule `json:"whitelist,omitempty"`
}

func DefaultPermissions() Permissions { return Permissions{Mode: ModeApproval} }

// configPath, when registered by the composition root, makes
// config.toml [permissions] the single source of truth (A1);
// permissions.json is then neither read nor written. Without
// registration (unit tests, partial assemblies) the legacy JSON
// file in dataDir is used, as before.
var configPath atomic.Value // string

// UseConfigFile registers the config.toml that owns
// [permissions]. Called once at startup (main/compose) after
// legacy migration.
func UseConfigFile(path string) {
	if path != "" {
		configPath.Store(path)
	}
}

func registeredConfigPath() string {
	if v, ok := configPath.Load().(string); ok {
		return v
	}
	return ""
}

// decodeWhitelist parses config permissions.whitelist
// ("action|path" entries, ';' separated, URL-escaped parts —
// app/settings.EncodeWhitelist writes the same format).
func decodeWhitelist(raw string) []WhitelistRule {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []WhitelistRule
	for _, entry := range strings.Split(raw, ";") {
		action, pathPart, _ := strings.Cut(entry, "|")
		a, err1 := url.QueryUnescape(action)
		p, err2 := url.QueryUnescape(pathPart)
		if err1 != nil || err2 != nil {
			continue // malformed rule never widens access
		}
		out = append(out, WhitelistRule{Action: a, Path: p})
	}
	return out
}

func encodeWhitelist(rules []WhitelistRule) string {
	parts := make([]string, 0, len(rules))
	for _, r := range rules {
		parts = append(parts, url.QueryEscape(r.Action)+"|"+url.QueryEscape(r.Path))
	}
	return strings.Join(parts, ";")
}

// loadFromConfig reads [permissions] from the registered
// config.toml with a minimal section scan (this domain package
// must not import infrastructure/config; the file was fully
// validated at startup and on every settings write).
func loadFromConfig(path string) (Permissions, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return DefaultPermissions(), false
	}
	p := DefaultPermissions()
	section := ""
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			section = strings.TrimSpace(trimmed[1 : len(trimmed)-1])
			continue
		}
		if section != "permissions" {
			continue
		}
		key, val, found := strings.Cut(trimmed, "=")
		if !found {
			continue
		}
		unq, err := strconv.Unquote(strings.TrimSpace(val))
		if err != nil {
			continue
		}
		switch strings.TrimSpace(key) {
		case "mode":
			p.Mode = unq
		case "whitelist":
			p.Whitelist = decodeWhitelist(unq)
		}
	}
	return p, true
}

func LoadPermissions(dataDir string) Permissions {
	var p Permissions
	if cp := registeredConfigPath(); cp != "" {
		loaded, _ := loadFromConfig(cp)
		p = loaded
	} else if jsonstore.Read(filepath.Join(dataDir, "permissions.json"), &p) != nil {
		return DefaultPermissions()
	}
	switch p.Mode {
	case ModeReadonly, ModeApproval, ModeFull:
	default:
		p.Mode = ModeApproval
	}
	// Drop rules that can never be legitimate (empty+empty = allow
	// everything, root path = allow everywhere) so the settings UI
	// shows the true effective set.
	kept := p.Whitelist[:0]
	for _, r := range p.Whitelist {
		if ValidateWhitelistRule(r) == nil {
			kept = append(kept, r)
		}
	}
	p.Whitelist = kept
	return p
}

// ValidateWhitelistRule rejects rules that would silently become
// allow-everything: no action and no path, or a filesystem root.
func ValidateWhitelistRule(r WhitelistRule) error {
	action := strings.TrimSpace(r.Action)
	rp := strings.TrimSpace(r.Path)
	if action == "" && rp == "" {
		return fmt.Errorf("whitelist rule needs an action or a path")
	}
	if rp != "" && isRootPath(rp) {
		return fmt.Errorf("whitelist rule path %q is a filesystem root", r.Path)
	}
	return nil
}

func isRootPath(p string) bool {
	slash := path.Clean(strings.ReplaceAll(strings.TrimSpace(p), "\\", "/"))
	if slash == "/" {
		return true
	}
	// Windows drive root C:/ (path.Clean keeps the trailing slash form C:/).
	// path.Clean("C:/") == "C:", so accept both forms.
	return (len(slash) == 2 || (len(slash) == 3 && slash[2] == '/')) && slash[1] == ':' &&
		((slash[0] >= 'a' && slash[0] <= 'z') || (slash[0] >= 'A' && slash[0] <= 'Z'))
}

func SavePermissions(dataDir string, p Permissions) error {
	for _, r := range p.Whitelist {
		if err := ValidateWhitelistRule(r); err != nil {
			return err
		}
	}
	switch p.Mode {
	case ModeReadonly, ModeApproval, ModeFull:
	default:
		p.Mode = ModeApproval
	}
	if cp := registeredConfigPath(); cp != "" {
		// Comment-preserving line edit; mode/whitelist were
		// validated above (fail-closed rules kept).
		return tomledit.UpdateFile(cp, map[string]any{
			"permissions.mode":      p.Mode,
			"permissions.whitelist": encodeWhitelist(p.Whitelist),
		}, nil)
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	return jsonstore.Write(filepath.Join(dataDir, "permissions.json"), p, jsonstore.IndentedNewline)
}

// ActionOf classifies a node into a permission action by pure code
// (type/preset/config), never by model prose.
func ActionOf(n NodeSpec) string {
	switch n.Preset {
	case "file_trash":
		return "delete"
	case "file_write":
		for _, dest := range destinationPaths(n) {
			if isScriptPath(dest) || isSensitivePath(dest) {
				return "write_script"
			}
		}
		if isScriptPath(nodePath(n)) || isSensitivePath(nodePath(n)) {
			return "write_script"
		}
		return "write_file"
	case "file_move", "file_copy":
		return "move"
	case "file_list", "file_read", "file_walk":
		return "read"
	case "shell", "run_command":
		return "execute"
	case "web_search":
		return "search"
	case "fetch_url":
		return "web_read"
	}
	switch n.Type {
	case kernel.NodeCode:
		return "execute"
	case kernel.NodeHTTP:
		method := strings.ToUpper(strCfg(n, "method"))
		if method == "" || method == "GET" || method == "HEAD" {
			return "web_read"
		}
		return "network_send"
	case kernel.NodeBrowser:
		if n.Preset == "act" {
			return "browser_act"
		}
		return "web_read"
	case kernel.NodeSearch:
		return "search"
	case kernel.NodeFetch:
		return "web_read"
	case kernel.NodeMemory:
		if n.Preset == "memory_propose" {
			return "modify"
		}
		return "read"
	case kernel.NodeKnowledge:
		if n.Preset == "write_candidate" {
			return "modify"
		}
		return "read"
	case kernel.NodeLLM, kernel.NodeDispatch, kernel.NodeApproval:
		return "read"
	case kernel.NodeCustom:
		// The definition kind decides, mirroring Decide: prompt/
		// template/agent are read work, code executes, http reads
		// or sends by method; subgraph and unknown snapshots stay
		// external (inner nodes are judged again inside).
		switch customKindOfSnapshot(n.Config["custom_definition"]) {
		case "prompt", "template", "agent":
			return "read"
		case "code":
			return "execute"
		case "http":
			return "network_send"
		}
		return "external"
	}
	if n.SideEffect == kernel.SideEffectDestructive {
		return "delete"
	}
	if n.SideEffect == kernel.SideEffectExternal {
		return "external"
	}
	if n.SideEffect == kernel.SideEffectWrite {
		return "modify"
	}
	switch n.Type {
	case kernel.NodeTimer, kernel.NodeSchedule, kernel.NodePrompt, kernel.NodeLoop,
		kernel.NodeCondLoop, kernel.NodeCondition, kernel.NodeClassifier,
		kernel.NodeTemplate, kernel.NodeAggregator, kernel.NodeAssigner,
		kernel.NodeExtractor, kernel.NodeDocExtract, kernel.NodeStart, kernel.NodeEnd:
		return "read"
	}
	return "external" // unknown/custom/mcp/skill: fail closed
}

func strCfg(n NodeSpec, key string) string {
	if v, ok := n.Config[key].(string); ok {
		return v
	}
	if v, ok := n.Inputs[key].(string); ok {
		return v
	}
	return ""
}

func nodePath(n NodeSpec) string {
	for _, k := range []string{"path", "file", "filepath", "to", "dest", "destination", "from", "source"} {
		if v := strCfg(n, k); v != "" {
			return v
		}
	}
	return ""
}

// NodePath exposes the primary path for approval cards/whitelist.
func NodePath(n NodeSpec) string { return nodePath(n) }

// NodePaths collects every path a node will touch, including batch
// move plans (resolved inputs), for outside-workspace checks.
func NodePaths(n NodeSpec) []string {
	var out []string
	seen := map[string]bool{}
	add := func(v string) {
		if v != "" && !seen[v] && !strings.Contains(v, "{{") {
			seen[v] = true
			out = append(out, v)
		}
	}
	for _, k := range []string{"path", "file", "filepath", "to", "dest", "destination", "from", "source", "dir", "folder"} {
		add(strCfg(n, k))
	}
	addPlan := func(raw any) {
		switch plan := raw.(type) {
		case []any:
			for _, item := range plan {
				if m, ok := item.(map[string]any); ok {
					for _, k := range []string{"from", "to", "path", "dest"} {
						if v, ok := m[k].(string); ok {
							add(v)
						}
					}
				}
			}
		case []map[string]any:
			for _, m := range plan {
				for _, k := range []string{"from", "to", "path", "dest"} {
					if v, ok := m[k].(string); ok {
						add(v)
					}
				}
			}
		}
	}
	addPlan(n.Inputs["plan"])
	addPlan(n.Config["plan"])
	return out
}

func isAbsPath(p string) bool {
	if filepath.IsAbs(p) || strings.HasPrefix(p, `\\`) {
		return true
	}
	return len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/')
}

func withinRoot(root, path string) bool {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if strings.EqualFold(root, path) {
		return true
	}
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// OutsidePaths returns node paths outside workspace (absolute
// outside, or relative ../ escapes). Empty workspace = no check.
func OutsidePaths(n NodeSpec, workspace string) []string {
	if workspace == "" {
		return nil
	}
	ws, err := filepath.Abs(workspace)
	if err != nil {
		return nil
	}
	if real, err := filepath.EvalSymlinks(ws); err == nil {
		ws = real
	}
	var out []string
	for _, p := range NodePaths(n) {
		abs := p
		if !isAbsPath(p) {
			abs = filepath.Join(ws, filepath.Clean(p))
		} else {
			abs = filepath.Clean(p)
		}
		if !withinRoot(ws, abs) {
			out = append(out, p)
		}
	}
	return out
}

// WhitelistedPath reports whether a path-bearing whitelist rule
// covers path for action. Action-only rules deliberately do NOT
// count here: "always allow execute" must not exempt paths outside
// the workspace (P1-7).
func (p Permissions) WhitelistedPath(action, path string) bool {
	return p.whitelistedIn(action, path, "", true)
}

// WhitelistRoots returns absolute whitelist path prefixes (cleaned,
// roots excluded) for file-tool confinement.
func (p Permissions) WhitelistRoots() []string {
	var out []string
	for _, r := range p.Whitelist {
		if r.Path != "" && isAbsPath(r.Path) && ValidateWhitelistRule(r) == nil {
			out = append(out, filepath.Clean(r.Path))
		}
	}
	return out
}

// normalizeForMatch canonicalizes a path for whitelist comparison:
// backslashes to slashes, Clean (so /ws/../etc cannot prefix-match
// /ws), absolutized against workspace when relative, symlinks
// resolved when the path exists, case folded only on
// case-insensitive filesystems.
func normalizeForMatch(p, workspace string) string {
	slash := strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	if slash == "" {
		return ""
	}
	if !isAbsPath(p) && workspace != "" {
		ws := strings.ReplaceAll(workspace, "\\", "/")
		slash = strings.TrimSuffix(ws, "/") + "/" + slash
	}
	cleaned := path.Clean(slash)
	// Resolve symlinks when possible (real OS path form).
	if real, err := filepath.EvalSymlinks(filepath.FromSlash(cleaned)); err == nil {
		cleaned = path.Clean(strings.ReplaceAll(real, "\\", "/"))
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		cleaned = strings.ToLower(cleaned)
	}
	return cleaned
}

func (p Permissions) whitelisted(action, path string) bool {
	return p.whitelistedIn(action, path, "", false)
}

// whitelistedIn: requirePath=true only counts rules carrying a
// path (used for outside-workspace, sensitive and overwrite
// exemptions, where an action-only rule must not silently widen).
func (p Permissions) whitelistedIn(action, target, workspace string, requirePath bool) bool {
	for _, r := range p.Whitelist {
		if ValidateWhitelistRule(r) != nil {
			continue
		}
		if r.Action != "" && r.Action != action {
			continue
		}
		if r.Path == "" {
			if requirePath {
				continue
			}
			return true // action-only rule, action already matched
		}
		if target == "" {
			continue
		}
		rp := normalizeForMatch(r.Path, workspace)
		pp := normalizeForMatch(target, workspace)
		if rp == "" || pp == "" {
			continue
		}
		if pp == rp || strings.HasPrefix(pp, strings.TrimSuffix(rp, "/")+"/") {
			return true
		}
	}
	return false
}

// stripWinSuffix removes Windows trailing dots/spaces and NTFS
// alternate-data-stream suffixes for extension checks, so
// "evil.ps1." / "evil.ps1:stream" cannot dodge the script list.
func stripWinSuffix(p string) string {
	base := p
	if i := strings.LastIndexAny(base, "/\\"); i >= 0 {
		base = base[i+1:]
	}
	if i := strings.Index(base, ":"); i > 0 {
		base = base[:i]
	}
	return strings.TrimRight(base, ". ")
}

func isScriptPath(p string) bool {
	l := strings.ToLower(stripWinSuffix(p))
	for _, ext := range []string{
		".ps1", ".psm1", ".bat", ".cmd", ".sh", ".bash", ".zsh", ".fish",
		".vbs", ".vbe", ".wsf", ".wsh", ".jse", ".hta", ".scr", ".com",
		".exe", ".msi", ".dll", ".so", ".dylib", ".jar", ".reg", ".inf",
		".scf", ".lnk", ".url", ".command", ".workflow", ".desktop",
		".service", ".timer", ".socket", ".cron", ".applescript",
	} {
		if strings.HasSuffix(l, ext) {
			return true
		}
	}
	return false
}

func pathSegments(p string) []string {
	slash := strings.ToLower(strings.ReplaceAll(p, "\\", "/"))
	var out []string
	for _, seg := range strings.Split(slash, "/") {
		if seg != "" && seg != "." {
			out = append(out, seg)
		}
	}
	return out
}

// isSecretPath: credential material. Touching it (read/write/move/
// copy/trash, any NodePaths entry incl. plan from/to) is a hard
// approval gate before exemptions and whitelist (P0-2).
func isSecretPath(p string) bool {
	segs := pathSegments(p)
	if len(segs) == 0 {
		return false
	}
	base := stripWinSuffix(segs[len(segs)-1])
	for _, seg := range segs {
		switch seg {
		case ".ssh", ".gnupg", ".aws":
			return true
		}
	}
	switch {
	case base == ".env" || strings.HasPrefix(base, ".env."):
		return true
	case strings.HasPrefix(base, "id_rsa") || strings.HasPrefix(base, "id_ed25519") ||
		strings.HasPrefix(base, "id_ecdsa") || strings.HasPrefix(base, "id_dsa"):
		return true
	case base == "authorized_keys" || base == ".netrc" || base == ".npmrc" ||
		base == ".pypirc" || base == "cookies" || strings.HasPrefix(base, "cookies."):
		return true
	// Lever's own control files: rewriting permissions or reading
	// the agent token / auth file is privilege escalation.
	case base == "permissions.json" || base == "auth.json" ||
		base == "secrets.json" || base == "config.toml" ||
		base == "agent-token" || base == "agent-token.txt" ||
		base == "setup-code.txt":
		return true
	}
	for _, ext := range []string{".pem", ".key", ".p12", ".pfx", ".keystore"} {
		if strings.HasSuffix(base, ext) {
			return true
		}
	}
	for _, s := range []string{"credentials", "secret", "passwd", "shadow"} {
		if strings.Contains(base, s) {
			return true
		}
	}
	return false
}

// IsSecretPath exposes the secret-path classification for approval
// card detail / callers that must label the risk.
func IsSecretPath(p string) bool { return isSecretPath(p) }

// isSensitivePath: destinations whose creation/overwrite plants
// delayed execution or persistence (hooks, CI, shell rc, autostart,
// .git/config, .ssh). Writing/moving onto them needs approval even
// when the file is new (P1-2).
func isSensitivePath(p string) bool {
	segs := pathSegments(p)
	if len(segs) == 0 {
		return false
	}
	base := stripWinSuffix(segs[len(segs)-1])
	joined := "/" + strings.Join(segs, "/") + "/"
	for _, frag := range []string{
		"/.git/hooks/", "/.github/workflows/", "/.circleci/",
		"/.config/autostart/", "/.config/systemd/", "/library/launchagents/",
		"/library/launchdaemons/", "/programs/startup/", "/.ssh/",
		"/cron.d/", "/.vscode/",
	} {
		if frag == "/.vscode/" {
			if base == "tasks.json" && strings.Contains(joined, frag) {
				return true
			}
			continue
		}
		if strings.Contains(joined, frag) {
			return true
		}
	}
	if len(segs) >= 2 && segs[len(segs)-2] == ".git" && base == "config" {
		return true
	}
	switch base {
	case ".bashrc", ".zshrc", ".bash_profile", ".zprofile", ".profile",
		".bash_login", ".zshenv", ".zlogin", "config.fish",
		"microsoft.powershell_profile.ps1", "profile.ps1",
		".gitlab-ci.yml", ".travis.yml", "azure-pipelines.yml",
		"jenkinsfile", ".gitmodules", "crontab", ".crontab",
		"sudoers", "sshd_config", "authorized_keys":
		return true
	}
	return false
}

// IsSensitivePath exposes the sensitive-destination classification.
func IsSensitivePath(p string) bool { return isSensitivePath(p) }

// destinationPaths returns paths this node writes onto: to/dest/
// destination keys, plan entries' to/dest, and (for file_write)
// the path itself.
func destinationPaths(n NodeSpec) []string {
	var out []string
	seen := map[string]bool{}
	add := func(v string) {
		if v != "" && !seen[v] && !strings.Contains(v, "{{") {
			seen[v] = true
			out = append(out, v)
		}
	}
	for _, k := range []string{"to", "dest", "destination"} {
		add(strCfg(n, k))
	}
	addPlan := func(raw any) {
		switch plan := raw.(type) {
		case []any:
			for _, item := range plan {
				if m, ok := item.(map[string]any); ok {
					for _, k := range []string{"to", "dest"} {
						if v, ok := m[k].(string); ok {
							add(v)
						}
					}
				}
			}
		case []map[string]any:
			for _, m := range plan {
				for _, k := range []string{"to", "dest"} {
					if v, ok := m[k].(string); ok {
						add(v)
					}
				}
			}
		}
	}
	addPlan(n.Inputs["plan"])
	addPlan(n.Config["plan"])
	if n.Preset == "file_write" {
		add(strCfg(n, "path"))
		add(strCfg(n, "file"))
		add(strCfg(n, "filepath"))
	}
	return out
}

// DestinationPaths exposes destinationPaths for approval detail.
func DestinationPaths(n NodeSpec) []string { return destinationPaths(n) }

// sourcePaths returns move/copy sources (plan from + from/source).
func sourcePaths(n NodeSpec) []string {
	var out []string
	seen := map[string]bool{}
	add := func(v string) {
		if v != "" && !seen[v] && !strings.Contains(v, "{{") {
			seen[v] = true
			out = append(out, v)
		}
	}
	add(strCfg(n, "from"))
	add(strCfg(n, "source"))
	addPlan := func(raw any) {
		switch plan := raw.(type) {
		case []any:
			for _, item := range plan {
				if m, ok := item.(map[string]any); ok {
					if v, ok := m["from"].(string); ok {
						add(v)
					}
				}
			}
		case []map[string]any:
			for _, m := range plan {
				if v, ok := m["from"].(string); ok {
					add(v)
				}
			}
		}
	}
	addPlan(n.Inputs["plan"])
	addPlan(n.Config["plan"])
	return out
}

// overwriteTargets returns destination paths that already exist on
// disk (so writing/moving/copying onto them destroys current
// content). Relative paths resolve against workspace; with no
// workspace only absolute paths can be checked.
func overwriteTargets(n NodeSpec, workspace string) []string {
	switch n.Preset {
	case "file_write", "file_move", "file_copy":
	default:
		return nil
	}
	sources := map[string]bool{}
	for _, s := range sourcePaths(n) {
		sources[normalizeForMatch(s, workspace)] = true
	}
	var out []string
	for _, dest := range destinationPaths(n) {
		if sources[normalizeForMatch(dest, workspace)] && n.Preset != "file_write" {
			// from == to for the same entry: the tool itself
			// rejects it; not an overwrite of other content.
			// (Plan entries moving onto another entry's source
			// still count: that source is a different file.)
			if len(sourcePaths(n)) == 1 {
				continue
			}
		}
		abs := dest
		if !isAbsPath(dest) {
			if workspace == "" {
				continue
			}
			abs = filepath.Join(workspace, filepath.FromSlash(dest))
		}
		if _, err := os.Lstat(abs); err == nil {
			out = append(out, dest)
		}
	}
	return out
}

// approvalActions need a human in approval mode (user spec +
// safety additions). move/read/write_file(code)/search/web_read
// do not.
var approvalActions = map[string]bool{
	"delete": true, "modify": true, "write_script": true,
	"execute": true, "download": true, "network_send": true,
	"browser_act": true, "external": true,
}

// DecideWithPermissions applies mode + whitelist over Decide.
// Deny is expressed as Level L4 with NeedApproval=false and
// Reason prefixed "denied:" — caller must fail, not suspend.
func DecideWithPermissions(n NodeSpec, p Permissions) Decision {
	return DecideWithPermissionsInWorkspace(n, p, "")
}

// DecideWithPermissionsInWorkspace additionally gates paths outside
// the workspace: approval mode suspends for a human (approval card
// shows the outside path; approving or always-allowing that path
// lets the file tools run there), readonly denies, full allows,
// whitelist path prefix always allows.
func DecideWithPermissionsInWorkspace(n NodeSpec, p Permissions, workspace string) Decision {
	return decideWithOutsideExempt(n, p, workspace, nil)
}

// DecideWithOutsideExempt is DecideWithPermissionsInWorkspace where
// exemptPaths (exactly the paths listed on an approved upstream
// approval card) do not count as unapproved outside paths. Every
// other gate — secret, sensitive, overwrite, delete/execute/
// write_script actions — still applies in full (P0-3).
func DecideWithOutsideExempt(n NodeSpec, p Permissions, workspace string, exemptPaths []string) Decision {
	return decideWithOutsideExempt(n, p, workspace, exemptPaths)
}

func decideWithOutsideExempt(n NodeSpec, p Permissions, workspace string, exemptPaths []string) Decision {
	dec := Decide(n)
	if n.Type == kernel.NodeApproval {
		return dec // the gate node itself always runs (it suspends)
	}
	action := ActionOf(n)
	path := nodePath(n)

	// Secret paths: hard gate over ALL NodePaths (incl. plan
	// from/to), before exemptions and whitelist (P0-2).
	var secretPaths []string
	for _, np := range NodePaths(n) {
		if isSecretPath(np) {
			secretPaths = append(secretPaths, np)
		}
	}
	// Sensitive destinations (+ move sources: moving a hook/rc
	// away disables it, same persistence surface).
	var sensitivePaths []string
	for _, dest := range destinationPaths(n) {
		// Script destinations count too: moving/copying a script
		// into place plants executable content just like writing it.
		if isSensitivePath(dest) || isScriptPath(dest) {
			sensitivePaths = append(sensitivePaths, dest)
		}
	}
	if n.Preset == "file_move" {
		for _, src := range sourcePaths(n) {
			if isSensitivePath(src) {
				sensitivePaths = append(sensitivePaths, src)
			}
		}
	}
	overwrites := overwriteTargets(n, workspace)

	exempt := map[string]bool{}
	for _, e := range exemptPaths {
		exempt[normalizeForMatch(e, workspace)] = true
	}
	var unapprovedOutside []string
	for _, op := range OutsidePaths(n, workspace) {
		if exempt[normalizeForMatch(op, workspace)] {
			continue
		}
		if !p.whitelistedIn(action, op, workspace, true) {
			unapprovedOutside = append(unapprovedOutside, op)
		}
	}

	switch p.Mode {
	case ModeFull:
		return Decision{Allow: true, Level: dec.Level,
			Reason:   "完全访问模式：已放行（" + action + "）",
			ReasonEN: "Full-access mode: allowed (" + action + ")"}
	case ModeReadonly:
		if len(unapprovedOutside) > 0 {
			return Decision{Allow: false, NeedApproval: false, Level: L4,
				Reason:   "denied: 只读模式禁止访问 workspace 外路径 " + unapprovedOutside[0],
				ReasonEN: "denied: read-only mode forbids paths outside the workspace: " + unapprovedOutside[0]}
		}
		if len(secretPaths) > 0 {
			return Decision{Allow: false, NeedApproval: false, Level: L4,
				Reason:   "denied: 只读模式禁止访问密钥/凭据路径 " + secretPaths[0],
				ReasonEN: "denied: read-only mode forbids secret/credential paths: " + secretPaths[0]}
		}
		if dec.Level >= L2 || approvalActions[action] {
			return Decision{Allow: false, NeedApproval: false, Level: L4,
				Reason:   "denied: 只读模式禁止 " + action + " 操作",
				ReasonEN: "denied: read-only mode forbids the " + action + " action"}
		}
		return Decision{Allow: true, Level: dec.Level, Reason: "只读模式：只读操作放行", ReasonEN: "Read-only mode: read-only action allowed"}
	default: // approval
		if len(secretPaths) > 0 {
			return Decision{Allow: false, NeedApproval: true, Level: L3,
				Reason:   "密钥/凭据路径需审批：" + strings.Join(secretPaths, ", "),
				ReasonEN: "Secret/credential path needs approval: " + strings.Join(secretPaths, ", ")}
		}
		if len(unapprovedOutside) > 0 {
			lvl := L2
			reason := "workspace 外路径需审批：" + strings.Join(unapprovedOutside, ", ")
			reasonEN := "Path outside the workspace needs approval: " + strings.Join(unapprovedOutside, ", ")
			if approvalActions[action] {
				lvl = L3
				reason += "；且 " + action + " 本身需审批"
				reasonEN += "; and the " + action + " action itself needs approval"
			}
			return Decision{Allow: false, NeedApproval: true, Level: lvl, Reason: reason, ReasonEN: reasonEN}
		}
		// Sensitive/overwrite: only a path-bearing whitelist rule
		// exempts; action-only rules do not.
		for _, sp := range sensitivePaths {
			if !p.whitelistedIn(action, sp, workspace, true) {
				return Decision{Allow: false, NeedApproval: true, Level: L3,
					Reason:   "敏感目标路径需审批（hooks/CI/shell rc/自启动/.git 配置等）：" + sp,
					ReasonEN: "Sensitive target path needs approval (hooks/CI/shell rc/autostart/.git config, etc.): " + sp}
			}
		}
		for _, ow := range overwrites {
			// Workspace-internal paths need no approval (user
			// rule): only overwrites outside the workspace card.
			if workspace != "" && len(OutsidePaths(NodeSpec{Preset: n.Preset, Config: map[string]any{"path": ow}}, workspace)) == 0 {
				continue
			}
			if !p.whitelistedIn(action, ow, workspace, true) {
				return Decision{Allow: false, NeedApproval: true, Level: L2,
					Reason:   "覆盖已有文件需审批：" + ow,
					ReasonEN: "Overwriting an existing file needs approval: " + ow}
			}
		}
		if p.whitelistedIn(action, path, workspace, false) {
			return Decision{Allow: true, Level: dec.Level,
				Reason:   "白名单始终允许：" + action + " " + path,
				ReasonEN: "Whitelist always allows: " + action + " " + path}
		}
		if approvalActions[action] {
			lvl := dec.Level
			if lvl < L2 {
				lvl = L2
			}
			return Decision{Allow: false, NeedApproval: true, Level: lvl,
				Reason:   "审批模式：" + action + " 需要审批",
				ReasonEN: "Approval mode: " + action + " needs approval"}
		}
		if dec.Level >= L4 {
			return dec // destructive stays forbidden in approval mode
		}
		// move/read/write code/search/web: no approval (user spec),
		// even though legacy levels marked some L2/L3.
		if action == "move" || action == "read" || action == "write_file" ||
			action == "search" || action == "web_read" {
			return Decision{Allow: true, Level: dec.Level,
				Reason:   "审批模式免批：" + action,
				ReasonEN: "Approval mode, no approval needed: " + action}
		}
		return dec
	}
}
