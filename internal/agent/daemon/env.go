package daemon

// Environment detection + one-click completion + dsh download.
//
// Detection: dsh / Node / browser / model endpoint / directory
// permissions. Completion: what can be done automatically is
// (create dirs, regenerate dsh profile, create log dir); what
// needs the user (install Node/browser, fix model settings) is
// reported with exact instructions, never faked.
// dsh download: only after explicit user confirmation (the API
// layer requires confirm=true), fixed pinned version, tarball
// sha512 verified against the npm registry integrity value,
// installed into data/tools/dsh via npm. Declining switches to
// labelled direct mode (see supervisor).

import (
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	agentruntime "lever/internal/agent/runtime"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"lever/internal/agent/acp"
	"lever/internal/infrastructure/config"
	"lever/internal/tools/browser"
)

// EnvItem is one detected environment component.
type EnvItem = agentruntime.EnvItem

// NodeRequirement is dsh 0.3.0-rc.5 engines: ^24.22.3 || >=26.13.1.
const NodeRequirement = "^24.22.3 || >=26.13.1"

func nodeVersionOK(v string) bool {
	parts := strings.Split(strings.TrimPrefix(strings.TrimSpace(v), "v"), ".")
	if len(parts) < 3 {
		return false
	}
	n := make([]int, 3)
	for i := 0; i < 3; i++ {
		n[i], _ = strconv.Atoi(parts[i])
	}
	if n[0] == 24 {
		return n[1] > 22 || (n[1] == 22 && n[2] >= 3)
	}
	if n[0] == 25 {
		return false // engines range excludes 25
	}
	if n[0] == 26 {
		return n[1] > 13 || (n[1] == 13 && n[2] >= 1)
	}
	return n[0] > 26
}

// DetectNode finds node + npm.
func DetectNode() (nodePath, nodeVer, npmPath string) {
	if p, err := exec.LookPath("node"); err == nil {
		nodePath = p
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		out, err := exec.CommandContext(ctx, p, "--version").Output()
		cancel()
		if err == nil {
			nodeVer = strings.TrimSpace(string(out))
		}
	}
	if p, err := exec.LookPath("npm"); err == nil {
		npmPath = p
	} else if nodePath != "" {
		// npm usually sits next to node.
		for _, cand := range []string{
			filepath.Join(filepath.Dir(nodePath), "npm"),
			filepath.Join(filepath.Dir(nodePath), "npm.cmd"),
		} {
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				npmPath = cand
				break
			}
		}
	}
	return nodePath, nodeVer, npmPath
}

func dirWritable(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	probe := filepath.Join(dir, ".pa-write-probe")
	if err := os.WriteFile(probe, []byte("ok"), 0o600); err != nil {
		return err
	}
	return os.Remove(probe)
}

// EnvReport detects everything except the model endpoint (the
// compose layer merges the provider probe in).
func (c *Core) EnvReport(ctx context.Context) []EnvItem {
	items := []EnvItem{}

	// dsh
	dshPath := c.DSH.discover(c.Cfg.DSH.Path)
	dsh := EnvItem{ID: "dsh", Name: "DeepSeek Harness (dsh)"}
	if dshPath == "" {
		dsh.Status = "missing"
		dsh.Detail = "未找到 dsh，子 agent / dispatch 不可用"
		dsh.DetailEN = "dsh not found; sub-agents / dispatch unavailable"
		dsh.Fixable = true
		dsh.FixLabel = "下载固定版 " + config.PinnedDSHVersion + " 到 data/tools/dsh"
		dsh.FixLabelEN = "Download pinned " + config.PinnedDSHVersion + " to data/tools/dsh"
		dsh.Action, dsh.ActionLabel, dsh.ActionLabelEN = "download", "下载 dsh 固定版", "Download pinned dsh"
		dsh.Hint = acp.InstallHint()
		if c.DSH.Declined() {
			dsh.Status = "warn"
			dsh.Detail = "已拒绝下载，降级直连模式（llm 直连，子 agent 不可用）"
			dsh.DetailEN = "Download declined; direct mode (LLM direct, no sub-agents)"
		}
	} else {
		dsh.Path = dshPath
		vctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		ver, err := acp.Version(vctx, dshPath)
		cancel()
		dsh.Version = ver
		switch {
		case err != nil:
			dsh.Status, dsh.Detail = "error", "dsh 存在但 --version 失败："+err.Error()
			dsh.DetailEN = "dsh exists but --version failed: " + err.Error()
		case ver != config.PinnedDSHVersion:
			dsh.Status = "warn"
			dsh.Detail = fmt.Sprintf("版本 %s 与固定验证版 %s 不一致", ver, config.PinnedDSHVersion)
			dsh.DetailEN = fmt.Sprintf("Version %s does not match pinned %s", ver, config.PinnedDSHVersion)
		case c.DSH.proc.Running():
			dsh.Status, dsh.Detail, dsh.DetailEN = "ok", "运行中（ACP 已初始化）", "Running (ACP initialised)"
		default:
			dsh.Status, dsh.Detail, dsh.DetailEN = "ok", "已安装，自动拉起后可用", "Installed; available after auto-start"
		}
	}
	items = append(items, dsh)

	// Node / npm (dsh runtime dependency)
	nodePath, nodeVer, npmPath := DetectNode()
	node := EnvItem{ID: "node", Name: "Node.js / npm"}
	switch {
	case nodePath == "":
		node.Status, node.Detail = "missing", "未找到 Node.js，dsh 无法运行/下载"
		node.DetailEN = "Node.js not found; dsh cannot run or download"
		node.Action, node.ActionLabel, node.ActionLabelEN, node.ActionTarget = "link", "去 nodejs.org 安装", "Install from nodejs.org", "https://nodejs.org/"
		node.Hint = "安装 Node.js（dsh 要求 " + NodeRequirement + "）：https://nodejs.org/ ，装完重启本程序"
		node.HintEN = "Install Node.js (dsh needs " + NodeRequirement + "): https://nodejs.org/ , then restart Lever"
	case npmPath == "":
		node.Status, node.Detail = "warn", "有 Node 但没找到 npm，无法下载 dsh"
		node.DetailEN = "Node present but npm not found; cannot download dsh"
		node.Action, node.ActionLabel, node.ActionLabelEN, node.ActionTarget = "link", "重装 Node.js（自带 npm）", "Reinstall Node.js (includes npm)", "https://nodejs.org/"
		node.Path, node.Version = nodePath, nodeVer
		node.Hint = "重装 Node.js 官方包（自带 npm）"
		node.HintEN = "Reinstall the official Node.js package (includes npm)"
	case !nodeVersionOK(nodeVer):
		node.Status = "warn"
		node.Action, node.ActionLabel, node.ActionLabelEN, node.ActionTarget = "link", "升级 Node.js", "Upgrade Node.js", "https://nodejs.org/"
		node.Detail = fmt.Sprintf("Node %s 不在 dsh 要求范围 %s 内，可能不兼容", nodeVer, NodeRequirement)
		node.DetailEN = fmt.Sprintf("Node %s is outside the dsh requirement %s; may be incompatible", nodeVer, NodeRequirement)
		node.Path, node.Version = nodePath, nodeVer
		node.Hint = "升级 Node.js 到 24.22.3+ 或 26.13.1+"
		node.HintEN = "Upgrade Node.js to 24.22.3+ or 26.13.1+"
	default:
		node.Status, node.Detail, node.DetailEN = "ok", "满足 dsh 运行要求", "Meets the dsh runtime requirement"
		node.Path, node.Version = nodePath, nodeVer
	}
	items = append(items, node)

	// Browser (Edge/Chromium for the mini browser)
	br := EnvItem{ID: "browser", Name: "极简浏览器（Edge/Chromium）", NameEN: "Mini browser (Edge/Chromium)"}
	if p, _, err := browser.FindBrowser(c.Cfg.Browser.Executable); err == nil {
		br.Status, br.Detail, br.DetailEN, br.Path = "ok", "已找到", "Found", p
	} else {
		br.Status, br.Detail = "missing", "未找到 Edge/Chromium，浏览器节点不可用"
		br.DetailEN = "Edge/Chromium not found; browser nodes unavailable"
		br.Action, br.ActionLabel, br.ActionLabelEN, br.ActionTarget = "link", "安装 Microsoft Edge", "Install Microsoft Edge", "https://www.microsoft.com/edge"
		br.Hint = "安装 Microsoft Edge 或 Chromium，或在 config.toml 设置 browser.executable"
		br.HintEN = "Install Microsoft Edge or Chromium, or set browser.executable in config.toml"
	}
	items = append(items, br)

	// Directories / permissions
	dirs := EnvItem{ID: "dirs", Name: "数据/工作区目录权限", NameEN: "Data/workspace directory permissions"}
	var bad []string
	for _, d := range []string{c.DataDir, c.Workspace,
		filepath.Join(c.DataDir, "logs"), filepath.Join(c.DataDir, "tools"),
		filepath.Join(c.DataDir, "knowledge")} {
		if err := dirWritable(d); err != nil {
			bad = append(bad, d+": "+err.Error())
		}
	}
	if len(bad) == 0 {
		dirs.Status, dirs.Detail, dirs.DetailEN = "ok", "data/workspace/logs/tools/knowledge 均可写", "data/workspace/logs/tools/knowledge are writable"
	} else {
		dirs.Status, dirs.Detail = "error", strings.Join(bad, "；")
		dirs.Fixable, dirs.FixLabel, dirs.FixLabelEN = true, "尝试创建/修复目录", "Try creating/fixing directories"
		dirs.Action, dirs.ActionLabel, dirs.ActionLabelEN = "fix", dirs.FixLabel, dirs.FixLabelEN
		dirs.Hint = "检查目录权限或把 data_dir/workspace_dir 改到可写位置"
		dirs.HintEN = "Check directory permissions or move data_dir/workspace_dir somewhere writable"
	}
	items = append(items, dirs)

	// dsh profile (auto-generated config)
	prof := EnvItem{ID: "dsh_profile", Name: "dsh profile 配置", NameEN: "dsh profile config"}
	if c.DSHPatch != "" {
		if _, err := os.Stat(c.DSHPatch); err == nil {
			prof.Status, prof.Detail, prof.DetailEN, prof.Path = "ok", "已生成（provider/串行/协作 MCP）", "Generated (provider/serial/collaboration MCP)", c.DSHPatch
		}
	}
	if prof.Status == "" {
		prof.Status, prof.Detail, prof.DetailEN = "missing", "profile 未生成", "Profile not generated"
		prof.Fixable, prof.FixLabel, prof.FixLabelEN = true, "重新生成 profile", "Regenerate profile"
		prof.Action, prof.ActionLabel, prof.ActionLabelEN = "fix", prof.FixLabel, prof.FixLabelEN
	}
	items = append(items, prof)
	return items
}

// EnvFix performs the automatic completion for one item.
func (c *Core) EnvFix(ctx context.Context, id string) (string, error) {
	switch id {
	case "dirs":
		for _, d := range []string{c.DataDir, c.Workspace,
			filepath.Join(c.DataDir, "logs"), filepath.Join(c.DataDir, "tools"),
			filepath.Join(c.DataDir, "knowledge"), filepath.Join(c.DataDir, "backups")} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				return "", fmt.Errorf("创建 %s 失败：%w", d, err)
			}
		}
		return "目录已创建", nil
	case "dsh_profile":
		patch, err := WriteDSHProfile(c.Cfg, c.DataDir, c.mount, c.extraMCP...)
		if err != nil {
			return "", err
		}
		c.DSHPatch = patch
		return "profile 已重新生成：" + patch, nil
	case "dsh":
		return "", fmt.Errorf("dsh 下载需要用户确认，请走下载确认流程")
	default:
		return "", fmt.Errorf("该项不能自动补全，请按提示手动处理")
	}
}

// ---- dsh download (confirmed, pinned, hash-verified) ----

type InstallState struct {
	mu      sync.Mutex
	Running bool   `json:"running"`
	Stage   string `json:"stage,omitempty"`
	Error   string `json:"error,omitempty"`
	Done    bool   `json:"done,omitempty"`
	Path    string `json:"path,omitempty"`
}

func (s *InstallState) snapshot() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return map[string]any{"running": s.Running, "stage": s.Stage,
		"error": s.Error, "done": s.Done, "path": s.Path}
}

func (s *InstallState) set(stage, errStr string, done bool, path string) {
	s.mu.Lock()
	s.Stage, s.Error, s.Done = stage, errStr, done
	if path != "" {
		s.Path = path
	}
	if done || errStr != "" {
		s.Running = false
	}
	s.mu.Unlock()
}

// registryMeta is the subset of npm registry metadata we verify.
type registryMeta struct {
	Version string `json:"version"`
	Dist    struct {
		Tarball   string `json:"tarball"`
		Integrity string `json:"integrity"`
	} `json:"dist"`
}

// verifyIntegrity checks sha512-<base64> npm integrity.
func verifyIntegrity(data []byte, integrity string) error {
	if !strings.HasPrefix(integrity, "sha512-") {
		return fmt.Errorf("不支持的 integrity 格式：%s", integrity)
	}
	sum := sha512.Sum512(data)
	got := "sha512-" + base64.StdEncoding.EncodeToString(sum[:])
	if got != integrity {
		return fmt.Errorf("哈希校验失败：期望 %s，实际 %s（已拒绝安装）", integrity, got)
	}
	return nil
}

// InstallDSH downloads the pinned dsh tarball, verifies its
// sha512 against the registry, and npm-installs it into
// data/tools/dsh. Synchronous; the API layer runs it in the
// background and reports InstallState. registryBase is
// injectable for tests ("" = npmjs).
func (c *Core) InstallDSH(ctx context.Context, registryBase string) (string, error) {
	st := c.install
	st.mu.Lock()
	if st.Running {
		st.mu.Unlock()
		return "", fmt.Errorf("dsh 正在下载中")
	}
	st.Running, st.Done, st.Error = true, false, ""
	st.mu.Unlock()
	path, err := c.installDSH(ctx, registryBase)
	if err != nil {
		st.set("failed", err.Error(), false, "")
		return "", err
	}
	st.set("done", "", true, path)
	return path, nil
}

func (c *Core) installDSH(ctx context.Context, registryBase string) (string, error) {
	st := c.install
	_, _, npmPath := DetectNode()
	if npmPath == "" {
		return "", fmt.Errorf("未找到 npm：先安装 Node.js（%s）再下载 dsh", NodeRequirement)
	}
	if registryBase == "" {
		registryBase = "https://registry.npmjs.org"
	}
	registryBase = strings.TrimSuffix(registryBase, "/")
	client := &http.Client{Timeout: 60 * time.Second}

	st.set("查询注册表元数据", "", false, "")
	metaURL := registryBase + "/@deepseek-ai%2fdsh/" + config.PinnedDSHVersion
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metaURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("查询 npm 注册表失败：%w", err)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("查询 npm 注册表失败：HTTP %d", resp.StatusCode)
	}
	var meta registryMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return "", fmt.Errorf("解析注册表元数据失败：%w", err)
	}
	if meta.Version != config.PinnedDSHVersion {
		return "", fmt.Errorf("注册表版本 %s 与固定版 %s 不符，已拒绝", meta.Version, config.PinnedDSHVersion)
	}
	if meta.Dist.Tarball == "" || meta.Dist.Integrity == "" {
		return "", fmt.Errorf("注册表元数据缺少 tarball/integrity，已拒绝")
	}

	st.set("下载 tarball", "", false, "")
	dl := &http.Client{Timeout: 10 * time.Minute}
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, meta.Dist.Tarball, nil)
	if err != nil {
		return "", err
	}
	resp, err = dl.Do(req)
	if err != nil {
		return "", fmt.Errorf("下载 dsh tarball 失败：%w", err)
	}
	tarball, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("下载 dsh tarball 失败：HTTP %d", resp.StatusCode)
	}

	st.set("校验 sha512 哈希", "", false, "")
	if err := verifyIntegrity(tarball, meta.Dist.Integrity); err != nil {
		return "", err
	}

	toolsDir := filepath.Join(c.DataDir, "tools", "dsh")
	cacheDir := filepath.Join(c.DataDir, "tools", ".cache")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return "", err
	}
	if err := os.MkdirAll(toolsDir, 0o700); err != nil {
		return "", err
	}
	tgzPath := filepath.Join(cacheDir, "dsh-"+config.PinnedDSHVersion+".tgz")
	if err := os.WriteFile(tgzPath, tarball, 0o600); err != nil {
		return "", err
	}
	// Minimal package.json so npm installs into this prefix.
	pkgPath := filepath.Join(toolsDir, "package.json")
	if _, err := os.Stat(pkgPath); os.IsNotExist(err) {
		_ = os.WriteFile(pkgPath, []byte("{\"name\":\"lever-tools\",\"private\":true}\n"), 0o644)
	}

	st.set("npm install（依赖较多，可能几分钟）", "", false, "")
	absTgz, _ := filepath.Abs(tgzPath)
	npmCtx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(npmCtx, npmPath, "install", "--prefix", toolsDir,
		"--no-audit", "--no-fund", "--loglevel=error", absTgz)
	cmd.Env = append(os.Environ(), "npm_config_update_notifier=false")
	out, err := cmd.CombinedOutput()
	if err != nil {
		tail := string(out)
		if len(tail) > 2000 {
			tail = tail[len(tail)-2000:]
		}
		return "", fmt.Errorf("npm install 失败：%v\n%s", err, tail)
	}

	binName := "dsh"
	if runtime.GOOS == "windows" {
		binName = "dsh.cmd"
	}
	binPath := filepath.Join(toolsDir, "node_modules", ".bin", binName)
	if _, err := os.Stat(binPath); err != nil {
		return "", fmt.Errorf("安装完成但未找到 %s", binPath)
	}
	st.set("验证版本", "", false, "")
	vctx, cancel2 := context.WithTimeout(ctx, 30*time.Second)
	ver, err := acp.Version(vctx, binPath)
	cancel2()
	if err != nil {
		return "", fmt.Errorf("安装后 dsh --version 失败：%w", err)
	}
	if ver != config.PinnedDSHVersion {
		return "", fmt.Errorf("安装后版本 %s 与固定版 %s 不符", ver, config.PinnedDSHVersion)
	}
	abs, _ := filepath.Abs(binPath)
	c.log.Info("dsh_installed", "path", abs, "version", ver)
	return abs, nil
}

// InstallStatus reports download progress for the wizard.
func (c *Core) InstallStatus() map[string]any { return c.install.snapshot() }
