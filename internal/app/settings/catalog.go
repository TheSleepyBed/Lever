package settings

// Settings catalog metadata: human labels, help text and the
// effect (immediate vs restart) of every config.toml key. The
// schema itself (which keys exist, their types/options) comes
// from infrastructure/config via the ConfigStore interface;
// this file only annotates it. A key with no entry here still
// renders (label = key, effect = restart) so a new config key
// can never silently vanish from the settings page.

// Effect values shown in the UI.
const (
	EffectImmediate  = "immediate"   // hot-applied on save
	EffectNextLaunch = "next_launch" // next browser/dsh launch, no daemon restart
	EffectRestart    = "restart"     // needs Lever restart
)

// FieldMeta is one config key as the settings page renders it.
type FieldMeta struct {
	Key     string   `json:"key"`
	Section string   `json:"section"`
	Name    string   `json:"name"`
	Type    string   `json:"type"`
	Options []string `json:"options,omitempty"`
	Label   string   `json:"label"`
	LabelEN string   `json:"label_en,omitempty"`
	Help    string   `json:"help,omitempty"`
	HelpEN  string   `json:"help_en,omitempty"`
	Effect  string   `json:"effect"`
}

// ConfigStore is the consumer-side interface to config.toml
// (compose adapts infrastructure/config.FileStore). Values are
// keyed by full "section.name" key; Update validates the whole
// candidate file fail-closed before writing.
type ConfigStore interface {
	LoadValues() (map[string]any, []FieldMeta, error)
	UpdateValues(updates map[string]any) (map[string]any, error)
	ConfigPath() string
}

// SecretDef describes one write-only secret typed into the
// settings page. The value lives in data/secrets.json (0600);
// EnvNameKey names the config key holding the optional
// environment-variable override name ("" = fixed EnvName).
type SecretDef struct {
	Name       string `json:"name"`
	Section    string `json:"section"`
	Label      string `json:"label"`
	LabelEN    string `json:"label_en"`
	Help       string `json:"help"`
	HelpEN     string `json:"help_en"`
	Effect     string `json:"effect"`
	EnvName    string `json:"env_name"`
	EnvNameKey string `json:"-"`
}

// SecretDefs is every secret the settings page can fill. This
// replaces the old api_key_env trap (filling a real key where an
// env var NAME was expected silently 401'd): keys go in password
// boxes here; *_env config keys only name the optional env
// override, and the UI labels the current source.
var SecretDefs = []SecretDef{
	{Name: "model_api_key", Section: "model", Label: "模型 API Key", LabelEN: "Model API key",
		Help:   "只写不回显；同时同步给 dsh 子 agent。本地端点可留空。",
		HelpEN: "Write-only, never echoed; also synced to dsh sub-agents. May be empty for local endpoints.",
		Effect: EffectImmediate, EnvName: "OPENAI_API_KEY"},
	{Name: "search_api_key", Section: "search", Label: "SearXNG API Key", LabelEN: "SearXNG API key",
		Help:   "VPS SearXNG 的 Bearer key。",
		HelpEN: "Bearer key for the VPS SearXNG.",
		Effect: EffectImmediate, EnvNameKey: "search.api_key_env"},
	{Name: "search_password", Section: "search", Label: "SearXNG Basic 密码", LabelEN: "SearXNG basic password",
		Help:   "VPS SearXNG basic-auth 密码（与用户名配对）。",
		HelpEN: "VPS SearXNG basic-auth password (paired with the username).",
		Effect: EffectImmediate, EnvNameKey: "search.password_env"},
	{Name: "embedding_api_key", Section: "knowledge", Label: "Embedding API Key", LabelEN: "Embedding API key",
		Help:   "知识库向量召回用。",
		HelpEN: "For knowledge-base vector recall.",
		Effect: EffectRestart, EnvNameKey: "knowledge.embedding_api_key_env"},
	{Name: "telegram_token", Section: "notify", Label: "Telegram Bot Token", LabelEN: "Telegram bot token",
		Help:   "BotFather 给的 token。",
		HelpEN: "Token from BotFather.",
		Effect: EffectImmediate, EnvNameKey: "notify.telegram_token_env"},
}

func secretDef(name string) (SecretDef, bool) {
	for _, d := range SecretDefs {
		if d.Name == name {
			return d, true
		}
	}
	return SecretDef{}, false
}

// sectionLabels in display order ("" = top level).
var sectionOrder = []string{"", "model", "dsh", "ui", "search", "tools",
	"browser", "knowledge", "notify", "backup", "watchdog", "approval",
	"limits", "security", "permissions", "interface"}

var sectionLabels = map[string]string{
	"": "目录", "model": "模型", "dsh": "DeepSeek Harness", "ui": "界面服务",
	"search": "搜索（SearXNG）", "tools": "工具执行", "browser": "极简浏览器",
	"knowledge": "知识库", "notify": "通知", "backup": "备份",
	"watchdog": "看门狗", "approval": "审批等级", "limits": "资源上限",
	"security": "安全", "permissions": "权限模式", "interface": "界面偏好",
}

// sectionLabelsEN mirrors sectionLabels for English mode; the
// settings page picks label_en when present (catalog_en_test
// asserts every section/field/secret has English copy).
var sectionLabelsEN = map[string]string{
	"": "Directories", "model": "Model", "dsh": "DeepSeek Harness",
	"ui": "Interface service", "search": "Search (SearXNG)",
	"tools": "Tool execution", "browser": "Minimal browser",
	"knowledge": "Knowledge base", "notify": "Notifications",
	"backup": "Backup", "watchdog": "Watchdog",
	"approval": "Approval levels", "limits": "Resource limits",
	"security": "Security", "permissions": "Permission mode",
	"interface": "Interface preferences",
}

// fieldInfo: label/help/effect per key. Labels are plain
// Chinese names; the page renders the config key beside the
// label in weakened mono, so labels must not embed the key.
// Effect defaults to
// restart; only keys with a real hot-apply path claim less.
type fieldInfo struct {
	label, labelEN, help, helpEN, effect string
}

var fieldInfos = map[string]fieldInfo{
	"data_dir": {label: "数据目录", labelEN: "Data directory",
		help: "状态/密钥/日志所在目录", helpEN: "Directory for state, secrets and logs", effect: EffectRestart},
	"workspace_dir": {label: "工作区目录", labelEN: "Workspace directory",
		help: "agent 文件工作区", helpEN: "Agent file workspace", effect: EffectRestart},

	"model.provider": {label: "提供方", labelEN: "Provider",
		help: "", helpEN: "", effect: EffectRestart},
	"model.base_url": {label: "接口地址", labelEN: "Endpoint URL",
		help: "OpenAI 兼容端点，如 http://127.0.0.1:8080/v1", helpEN: "OpenAI-compatible endpoint, e.g. http://127.0.0.1:8080/v1", effect: EffectImmediate},
	"model.name": {label: "模型名", labelEN: "Model name",
		help: "须与端点实际提供的模型名一致", helpEN: "Must match the model name the endpoint actually serves", effect: EffectImmediate},
	"model.temperature": {label: "温度", labelEN: "Temperature",
		help: "-1 = 服务端默认，0~2", helpEN: "-1 = server default, 0-2", effect: EffectImmediate},
	"model.request_timeout_ms": {label: "请求超时 (ms)", labelEN: "Request timeout (ms)",
		help: "0 = 不限时，生成到完成", helpEN: "0 = no limit, generate to completion", effect: EffectImmediate},
	"model.max_input_tokens": {label: "输入上限 (tokens)", labelEN: "Max input (tokens)",
		help: "", helpEN: "", effect: EffectImmediate},
	"model.max_output_tokens": {label: "输出上限 (tokens)", labelEN: "Max output (tokens)",
		help: "0 = 不限", helpEN: "0 = unlimited", effect: EffectImmediate},

	"dsh.path": {label: "程序路径", labelEN: "Program path",
		help: "空 = 自动发现", helpEN: "Empty = auto-discover", effect: EffectNextLaunch},
	"dsh.version": {label: "固定版本", labelEN: "Pinned version",
		help: "只接受已验证的固定版，改其他版本会被拒绝", helpEN: "Only the verified pinned version is accepted; others are rejected", effect: EffectRestart},
	"dsh.home": {label: "主目录", labelEN: "Home directory",
		help: "空 = <data_dir>/dsh-home", helpEN: "Empty = <data_dir>/dsh-home", effect: EffectRestart},
	"dsh.profile": {label: "配置档", labelEN: "Profile",
		help: "ACP profile 名", helpEN: "ACP profile name", effect: EffectRestart},
	"dsh.provider": {label: "提供方标识", labelEN: "Provider ID",
		help: "写入 cordis.patch.yml 的 provider id", helpEN: "Provider id written into cordis.patch.yml", effect: EffectRestart},
	"dsh.api_key_env": {label: "环境变量名", labelEN: "Env var name",
		help: "key 本身在「模型」组密码框填，并同步给 dsh", helpEN: "The key itself goes in the password box in the Model group and is synced to dsh", effect: EffectRestart},
	"dsh.context_window": {label: "上下文窗口", labelEN: "Context window",
		help: "", helpEN: "", effect: EffectRestart},
	"dsh.collab_command": {label: "协作命令", labelEN: "Collaboration command",
		help: "空 = 本二进制 collab-mcp 模式", helpEN: "Empty = this binary in collab-mcp mode", effect: EffectRestart},
	"dsh.auto_start": {label: "启动时自动拉起", labelEN: "Auto-start on launch",
		help: "", helpEN: "", effect: EffectImmediate},
	"dsh.max_restarts": {label: "崩溃重启上限", labelEN: "Max crash restarts",
		help: "", helpEN: "", effect: EffectRestart},
	"dsh.declined_download": {label: "已拒绝下载（直连模式）", labelEN: "Download declined (direct mode)",
		help: "", helpEN: "", effect: EffectImmediate},
	"dsh.compaction_threshold_ratio": {label: "上下文压缩触发比例", labelEN: "Compaction trigger ratio",
		help: "子 agent 上下文用到窗口的这一比例时自动压缩（0~1，默认 0.75）", helpEN: "Compact sub-agent context at this fraction of the window (0-1, default 0.75)", effect: EffectNextLaunch},
	"dsh.compaction_headroom_tokens": {label: "压缩预留空间 (tokens)", labelEN: "Compaction headroom (tokens)",
		help: "131072 窗口下的值，随 context_window 缩放", helpEN: "Value at a 131072 window; scaled with context_window", effect: EffectNextLaunch},
	"dsh.compaction_retain_ratio": {label: "压缩保留尾部比例", labelEN: "Compaction retained-tail ratio",
		help: "压缩后原文保留的最近对话比例（默认 0.16，须小于触发比例）", helpEN: "Fraction of recent conversation kept verbatim after compaction (default 0.16, must be below the trigger ratio)", effect: EffectNextLaunch},
	"dsh.compaction_max_tokens": {label: "压缩摘要上限 (tokens)", labelEN: "Compaction summary cap (tokens)",
		help: "131072 窗口下的值，随 context_window 缩放", helpEN: "Value at a 131072 window; scaled with context_window", effect: EffectNextLaunch},
	"dsh.pruner_threshold_chars": {label: "工具结果裁剪阈值 (字符)", labelEN: "Tool-result prune threshold (chars)",
		help: "超过此长度的工具结果在压缩前先裁剪", helpEN: "Tool results longer than this are pruned before compaction", effect: EffectNextLaunch},
	"dsh.pruner_head_chars": {label: "裁剪保留头部 (字符)", labelEN: "Prune kept head (chars)",
		help: "", helpEN: "", effect: EffectNextLaunch},
	"dsh.pruner_tail_chars": {label: "裁剪保留尾部 (字符)", labelEN: "Prune kept tail (chars)",
		help: "", helpEN: "", effect: EffectNextLaunch},

	"ui.mode": {label: "服务模式", labelEN: "Service mode",
		help: "local 仅本机 / cf 经 Cloudflare / both 两者", helpEN: "local = this machine only / cf = via Cloudflare / both", effect: EffectRestart},
	"ui.listen": {label: "监听地址", labelEN: "Listen address",
		help: "host:port；非回环需 security.allow_lan", helpEN: "host:port; non-loopback requires security.allow_lan", effect: EffectRestart},
	"ui.cf_origin": {label: "Cloudflare 地址", labelEN: "Cloudflare address",
		help: "https origin，如 https://agent.example.com", helpEN: "https origin, e.g. https://agent.example.com", effect: EffectRestart},

	"search.mode": {label: "搜索模式", labelEN: "Search mode",
		help: "", helpEN: "", effect: EffectImmediate},
	"search.local_url": {label: "本机地址", labelEN: "Local address",
		help: "本机 SearXNG 地址", helpEN: "Local SearXNG address", effect: EffectImmediate},
	"search.vps_url": {label: "VPS 地址", labelEN: "VPS address",
		help: "VPS SearXNG 地址", helpEN: "VPS SearXNG address", effect: EffectImmediate},
	"search.api_key_env": {label: "环境变量名", labelEN: "Env var name",
		help: "", helpEN: "", effect: EffectImmediate},
	"search.username": {label: "用户名", labelEN: "Username",
		help: "VPS basic-auth 用户名（可空）", helpEN: "VPS basic-auth username (may be empty)", effect: EffectImmediate},
	"search.password_env": {label: "密码环境变量名", labelEN: "Password env var name",
		help: "", helpEN: "", effect: EffectImmediate},
	"search.timeout_ms": {label: "超时 (ms)", labelEN: "Timeout (ms)",
		help: "", helpEN: "", effect: EffectImmediate},
	"search.retries": {label: "重试次数", labelEN: "Retries",
		help: "", helpEN: "", effect: EffectImmediate},
	"search.max_results": {label: "最大结果数", labelEN: "Max results",
		help: "", helpEN: "", effect: EffectImmediate},

	"tools.allowed_programs": {label: "命令白名单", labelEN: "Command allowlist",
		help: "逗号分隔的程序名，空 = 禁用（fail-closed）", helpEN: "Comma-separated program names; empty = disabled (fail-closed)", effect: EffectRestart},
	"tools.shell_kind": {label: "Shell 类型", labelEN: "Shell type",
		help: "", helpEN: "", effect: EffectRestart},
	"tools.shell_enabled": {label: "启用 Shell", labelEN: "Enable shell",
		help: "", helpEN: "", effect: EffectRestart},

	"browser.enabled": {label: "启用 agent 浏览器（MCP 模块）", labelEN: "Enable agent browser (MCP module)",
		help: "默认开，内置 Lever；关后 browser_* 工具不注册、浏览器入口停用。保存后立即生效（已运行的 agent 会话需新开会话刷新工具列表）", helpEN: "On by default, built into Lever; when off, browser_* tools are not registered and the browser entry is disabled. Applies immediately on save (running agent sessions need a new session to refresh the tool list)", effect: EffectImmediate},
	"browser.runtime": {label: "浏览器运行时", labelEN: "Browser runtime",
		help: "playwright = Lifecycle Manager（推荐，进程/Profile/恢复统一管理）；cdp = 旧手写 CDP 回退", helpEN: "playwright = Lifecycle Manager (recommended; unified process/profile/recovery); cdp = legacy hand-written CDP fallback", effect: EffectNextLaunch},
	"browser.node_path": {label: "Node.js 路径", labelEN: "Node.js path",
		help: "空 = 自动查找；Playwright Worker 需要 Node", helpEN: "Empty = auto-find; the Playwright worker needs Node", effect: EffectNextLaunch},
	"browser.kernel": {label: "浏览器内核", labelEN: "Browser kernel",
		help: "填了可执行路径时以路径为准；auto 优先 Playwright Chromium，其次 Chrome/Edge 通道", helpEN: "If an executable path is set it wins; auto prefers Playwright Chromium, then the Chrome/Edge channels", effect: EffectNextLaunch},
	"browser.executable": {label: "可执行路径", labelEN: "Executable path",
		help: "空 = 按内核自动检测；找不到时填 msedge.exe/chrome.exe 全路径", helpEN: "Empty = auto-detect by kernel; if not found, fill the full path to msedge.exe/chrome.exe", effect: EffectNextLaunch},
	"browser.headless": {label: "窗口模式", labelEN: "Window mode",
		help: "默认无头（agent 不开窗口）；人工接管确认时自动切有头。有头 = 每次开真窗口", helpEN: "Headless by default (the agent opens no window); human takeover switches to headed automatically. Headed = a real window every time", effect: EffectNextLaunch},
	"browser.idle_timeout_ms": {label: "空闲关闭 (ms)", labelEN: "Idle close (ms)",
		help: "", helpEN: "", effect: EffectNextLaunch},
	"browser.profile_dir": {label: "配置目录", labelEN: "Profile directory",
		help: "空 = <data_dir>/browser-profile（独立 profile，不接管日常浏览器）", helpEN: "Empty = <data_dir>/browser-profile (dedicated profile; never takes over your daily browser)", effect: EffectRestart},
	"browser.download_dir": {label: "下载目录", labelEN: "Download directory",
		help: "空 = <workspace>/downloads", helpEN: "Empty = <workspace>/downloads", effect: EffectNextLaunch},
	"browser.allow_private_hosts": {label: "私网放行名单", labelEN: "Private-host allowlist",
		help: "允许访问的本机/局域网 host，逗号分隔精确匹配，空 = 全部拦截；fetch 节点共用同一名单", helpEN: "Local/LAN hosts allowed, comma-separated exact matches; empty = block all; the fetch node shares this list", effect: EffectImmediate},
	"browser.allow_fake_ip": {label: "放行 Clash fake-IP", labelEN: "Allow Clash fake-IP",
		help: "198.18.0.0/15 解析的公网域名，默认开；真私网/hosts 钉 127.0.0.1 仍拦截；fetch 共用", helpEN: "Public domains resolving into 198.18.0.0/15, on by default; real private ranges and hosts-pinned 127.0.0.1 stay blocked; shared with fetch", effect: EffectImmediate},
	"browser.no_sandbox": {label: "关闭沙箱", labelEN: "Disable sandbox",
		help: "仅容器/root 环境开", helpEN: "Only for container/root environments", effect: EffectNextLaunch},
	"browser.proxy_url": {label: "代理地址", labelEN: "Proxy URL",
		help: "空 = 直连，如 http://127.0.0.1:7890；带认证写 http://user:pass@host:port（支持 http/https/socks4/socks5，凭据不进浏览器进程参数）；fetch 节点共用同一代理", helpEN: "Empty = direct, e.g. http://127.0.0.1:7890; with auth use http://user:pass@host:port (http/https/socks4/socks5; credentials never enter the browser process arguments); the fetch node shares this proxy", effect: EffectNextLaunch},
	"browser.extra_args": {label: "额外启动参数", labelEN: "Extra launch args",
		help: "分号分隔，一般留空", helpEN: "Semicolon-separated; normally leave empty", effect: EffectNextLaunch},

	"knowledge.embedding_base_url": {label: "向量接口地址", labelEN: "Embedding endpoint URL",
		help: "空 = 纯 BM25；与向量模型必须同时填", helpEN: "Empty = BM25 only; must be set together with the embedding model", effect: EffectRestart},
	"knowledge.embedding_model": {label: "向量模型", labelEN: "Embedding model",
		help: "", helpEN: "", effect: EffectRestart},
	"knowledge.embedding_api_key_env": {label: "环境变量名", labelEN: "Env var name",
		help: "", helpEN: "", effect: EffectRestart},

	"notify.enabled": {label: "启用通知", labelEN: "Enable notifications",
		help: "", helpEN: "", effect: EffectImmediate},
	"notify.telegram_token_env": {label: "环境变量名", labelEN: "Env var name",
		help: "", helpEN: "", effect: EffectImmediate},
	"notify.telegram_chat_id": {label: "Chat ID", labelEN: "Chat ID",
		help: "", helpEN: "", effect: EffectImmediate},
	"notify.telegram_wake": {label: "Telegram 唤醒入口", labelEN: "Telegram wake entry",
		help: "白名单命令入口，默认关", helpEN: "Allowlisted command entry; off by default", effect: EffectRestart},

	"backup.enabled": {label: "启用自动备份", labelEN: "Enable auto backup",
		help: "", helpEN: "", effect: EffectRestart},
	"backup.dir": {label: "备份目录", labelEN: "Backup directory",
		help: "空 = <data_dir>/backups", helpEN: "Empty = <data_dir>/backups", effect: EffectRestart},

	"watchdog.enabled": {label: "启用看门狗", labelEN: "Enable watchdog",
		help: "", helpEN: "", effect: EffectRestart},
	"watchdog.interval_ms": {label: "巡检间隔 (ms)", labelEN: "Check interval (ms)",
		help: "", helpEN: "", effect: EffectRestart},
	"watchdog.heal": {label: "自动自愈", labelEN: "Auto-heal",
		help: "", helpEN: "", effect: EffectRestart},

	"approval.auto_max_level": {label: "自动执行上限等级", labelEN: "Auto-run ceiling level",
		help: "不高于此等级（L0-L3）自动执行，更高等等人工批准。与权限模式是两套机制：权限模式管操作类别，审批等级管风险分级", helpEN: "At or below this level (L0-L3) runs automatically; higher waits for human approval. Separate from permission mode: permission mode governs operation categories, approval level governs risk grading", effect: EffectRestart},
	"approval.timeout_ms": {label: "审批超时 (ms)", labelEN: "Approval timeout (ms)",
		help: "0 = 无限等人工", helpEN: "0 = wait for a human indefinitely", effect: EffectImmediate},
	"approval.on_timeout": {label: "超时处理", labelEN: "On timeout",
		help: "超时自动批准被禁止", helpEN: "Auto-approving on timeout is forbidden", effect: EffectRestart},

	"limits.daemon_rss_hard_mb": {label: "守护进程内存上限 (MB)", labelEN: "Daemon memory limit (MB)",
		help: "", helpEN: "", effect: EffectRestart},
	"limits.normal_task_hard_mb": {label: "任务内存上限 (MB)", labelEN: "Task memory limit (MB)",
		help: "", helpEN: "", effect: EffectRestart},
	"limits.max_llm_jobs": {label: "模型并发", labelEN: "Model concurrency",
		help: "必须为 1（单本地模型严格串行）", helpEN: "Must be 1 (single local model, strictly serial)", effect: EffectRestart},
	"limits.max_browser_instances": {label: "浏览器实例上限", labelEN: "Max browser instances",
		help: "", helpEN: "", effect: EffectRestart},
	"limits.max_tool_processes": {label: "工具进程上限", labelEN: "Max tool processes",
		help: "", helpEN: "", effect: EffectRestart},
	"limits.lease_ttl_ms": {label: "租约过期 (ms)", labelEN: "Lease expiry (ms)",
		help: "", helpEN: "", effect: EffectRestart},
	"limits.heartbeat_ms": {label: "心跳间隔 (ms)", labelEN: "Heartbeat interval (ms)",
		help: "必须小于租约过期的一半", helpEN: "Must be less than half the lease expiry", effect: EffectRestart},
	"limits.task_timeout_ms": {label: "任务超时 (ms)", labelEN: "Task timeout (ms)",
		help: "0 = 不限", helpEN: "0 = unlimited", effect: EffectRestart},
	"limits.max_queue_depth": {label: "队列深度上限", labelEN: "Max queue depth",
		help: "", helpEN: "", effect: EffectRestart},
	"limits.tool_call_timeout_ms": {label: "工具调用超时 (ms)", labelEN: "Tool call timeout (ms)",
		help: "协作 MCP toolCallTimeoutMs", helpEN: "Collaboration MCP toolCallTimeoutMs", effect: EffectRestart},
	"limits.commit_gate": {label: "Commit 资源门", labelEN: "Commit resource gate",
		help: "corroborate = commit 高且可用内存也低才暂停派发（默认，防 VM 全局 commit 误伤）；strict = commit 高即暂停（旧行为）；off = 不看 commit", helpEN: "corroborate = pause dispatch only when commit is high AND available memory is also low (default; avoids false trips from VM-wide commit); strict = pause whenever commit is high (legacy); off = ignore commit", effect: EffectRestart},
	"limits.warning_avail_pct": {label: "可用内存警告线 (%)", labelEN: "Available-memory warning line (%)",
		help: "可用内存低于此比例只警告不暂停；本地模型常驻时约 5%，默认 8", helpEN: "Below this share of available memory only warns, never pauses; with a resident local model it sits around 5%, default 8", effect: EffectRestart},
	"limits.danger_avail_pct": {label: "可用内存危险线 (%)", labelEN: "Available-memory danger line (%)",
		help: "可用内存低于此比例暂停派发；默认 1，只保最后约 1GB，真缺内存仍保护", helpEN: "Below this share of available memory dispatch pauses; default 1, keeping roughly the last 1GB, still protecting against real exhaustion", effect: EffectRestart},

	"security.default_deny": {label: "默认拒绝", labelEN: "Default deny",
		help: "", helpEN: "", effect: EffectRestart},
	"security.allow_lan": {label: "允许局域网访问", labelEN: "Allow LAN access",
		help: "", helpEN: "", effect: EffectRestart},
	"security.allow_remote": {label: "允许远程访问", labelEN: "Allow remote access",
		help: "", helpEN: "", effect: EffectRestart},

	"permissions.mode": {label: "当前模式", labelEN: "Current mode",
		help: "与审批等级是两套机制：这里管操作类别，审批等级管风险分级", helpEN: "Separate from approval level: this governs operation categories, approval level governs risk grading", effect: EffectImmediate},
	"permissions.whitelist": {label: "白名单", labelEN: "Allowlist",
		help: "始终允许规则，下方可撤销；编码 action|path 以 ; 分隔", helpEN: "Always-allow rules, revocable below; encoded as action|path separated by ;", effect: EffectImmediate},

	"interface.language": {label: "语言", labelEN: "Language",
		help: "", helpEN: "", effect: EffectImmediate},
	"interface.theme": {label: "主题", labelEN: "Theme",
		help: "", helpEN: "", effect: EffectImmediate},
	"interface.font": {label: "字体", labelEN: "Font",
		help: "", helpEN: "", effect: EffectImmediate},
	"interface.font_size": {label: "字号", labelEN: "Font size",
		help: "12~18 px", helpEN: "12-18 px", effect: EffectImmediate},
	"interface.dock_scale": {label: "工作流工具栏大小", labelEN: "Workflow toolbar size",
		help: "0.7~2.0，默认 1.30", helpEN: "0.7-2.0, default 1.30", effect: EffectImmediate},
}

// annotate fills label/help/effect for one schema field.
func annotate(f FieldMeta) FieldMeta {
	if info, ok := fieldInfos[f.Key]; ok {
		f.Label, f.LabelEN = info.label, info.labelEN
		f.Help, f.HelpEN, f.Effect = info.help, info.helpEN, info.effect
	} else {
		f.Label, f.Effect = f.Key, EffectRestart
	}
	return f
}

// effectOf returns a key's effect (restart when unknown).
func effectOf(key string) string {
	if info, ok := fieldInfos[key]; ok {
		return info.effect
	}
	return EffectRestart
}
