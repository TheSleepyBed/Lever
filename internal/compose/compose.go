// Package compose is the integration composition root: it wires the
// five parallel-built module groups (P0 core, P1 workflow, P2
// search/browser, frontend, P4-6) into one running daemon — handlers,
// API deps, watchdog/notify/backup/cron/resource background loops.
package compose

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"lever/internal/api"
	"lever/internal/approval"
	"lever/internal/auth"
	"lever/internal/backup"
	"lever/internal/browser"
	"lever/internal/config"
	"lever/internal/daemon"
	"lever/internal/fetch"
	"lever/internal/knowledge"
	"lever/internal/mcp"
	"lever/internal/memory"
	"lever/internal/notify"
	"lever/internal/obs"
	"lever/internal/policy"
	"lever/internal/provider"
	"lever/internal/resource"
	"lever/internal/scheduler"
	"lever/internal/search"
	"lever/internal/skill"
	"lever/internal/state"
	"lever/internal/storage"
	"lever/internal/task"
	"lever/internal/tools"
	"lever/internal/watchdog"
	"lever/internal/workflow"
	"lever/templates"
)

// Version is reported by /api/system.
const Version = "1.0.0-integration"

// App is the assembled daemon.
type App struct {
	cfg       *config.Config
	dataDir   string
	workspace string
	log       obs.Logger
	metrics   *obs.Metrics
	bus       *obs.Bus
	llm       *provider.Client
	store     *state.Store
	core      *daemon.Core

	sched      *scheduler.Scheduler
	executor   *workflow.Executor
	runner     *tools.Runner
	fileOps    *tools.FileOps
	controlled *tools.ControlledExecutor
	shellExec  *tools.ShellExecutor

	search    *search.Client
	fetch     *fetch.Client
	browser   *browser.Manager
	memory    *memory.Store
	knowledge *knowledge.Store
	skills    *skill.Manager
	mcp       *mcp.Manager
	toggles   toggles
	approvals *approval.Engine
	backup    *backup.Manager
	gate      *resource.Gate
	watchdog  *watchdog.Watchdog
	healer    *watchdog.Healer
	notify    *notify.Hub
	cron      *cronStore
	templates *workflow.TemplateStore

	apiSrv  *api.Server
	started time.Time

	mu            sync.Mutex
	loopMu        sync.Mutex
	loopProgress  map[string]*loopProgressRecord
	syncSig       string // last capability set synced to dsh
	closeOnce     sync.Once
	lastWatchdog  watchdog.Report
	wdSig         string // last published watchdog signature
	wdPublishedAt time.Time
	wdSuppressed  int
	resourcePause bool
}

// Build assembles everything. core/store/llm are opened by cmd/agent
// (single-instance lock + recovery live there).
func Build(cfg *config.Config, dataDir, workspace string, log obs.Logger,
	metrics *obs.Metrics, bus *obs.Bus, llm *provider.Client,
	store *state.Store, core *daemon.Core) (*App, error) {
	a := &App{cfg: cfg, dataDir: dataDir, workspace: workspace, log: obs.OrNop(log),
		metrics: metrics, bus: bus, llm: llm, store: store, core: core,
		started: time.Now()}

	// Main chat must work without dsh: wire provider-direct
	// fallback into the task executor. Availability is checked
	// per task, so fixing/installing dsh switches back.
	if core != nil && core.Executor != nil && llm != nil {
		core.Executor.DSHAvailable = func() bool { return a.dshPath() != "" }
		core.Executor.DirectChat = func(ctx context.Context, system, user string) (string, error) {
			cur := llm.Settings()
			if cur.BaseURL == "" || cur.Model == "" {
				return "", fmt.Errorf("模型 API 未配置完整（设置页填 base_url/model_name）")
			}
			return llm.Chat(ctx, system, user, cur.MaxOutputTokens)
		}
		core.Executor.DirectChatStream = func(ctx context.Context, system, user string, sink func(kind, text string)) (string, error) {
			cur := llm.Settings()
			if cur.BaseURL == "" || cur.Model == "" {
				return "", fmt.Errorf("模型 API 未配置完整（设置页填 base_url/model_name）")
			}
			res, err := llm.ChatConversation(ctx, system, []provider.ConvMessage{{Role: "user", Content: user}},
				provider.ConvOptions{Thinking: "medium", MaxOut: cur.MaxOutputTokens,
					OnEvent: func(ev provider.ConvEvent) {
						if sink == nil {
							return
						}
						switch ev.Type {
						case "text_delta":
							sink("message", ev.Delta)
						case "reasoning_delta":
							sink("thought", ev.Delta)
						case "tool_call":
							if ev.ToolName != "" {
								sink("tool", "工具："+ev.ToolName+"\n")
							}
						}
					}})
			return res.Text, err
		}
	}

	a.runner = tools.NewRunner(workspace, log, metrics)
	a.fileOps = tools.NewFileOps(a.runner)
	if progs := parsePrograms(cfg.Tools.AllowedPrograms); len(progs) > 0 {
		ce, err := tools.NewControlledExecutor(workspace, tools.ControlledExecutor{
			AllowedPrograms: progs,
			EnvAllowlist:    []string{"PATH", "HOME", "LANG", "TMPDIR", "TEMP", "TMP", "SystemRoot", "WINDIR"},
			OutputDir:       filepath.Join(dataDir, "tool-output"),
		})
		if err != nil {
			a.log.Warn("controlled_executor_failed", "err", err.Error())
		} else {
			a.controlled = ce
		}
	}
	if cfg.Tools.ShellEnabled && a.controlled != nil {
		a.shellExec = &tools.ShellExecutor{
			Config: tools.ShellConfig{Kind: tools.ShellKind(cfg.Tools.ShellKind), Enabled: true},
			Exec:   a.controlled,
		}
	}

	// Search (off by default, fail-closed).
	if cfg.Search.Mode != "" && cfg.Search.Mode != search.ModeOff {
		base := cfg.Search.LocalURL
		if cfg.Search.Mode == search.ModeVPS {
			base = cfg.Search.VPSURL
		}
		sc, err := search.New(search.Config{
			Mode: cfg.Search.Mode, BaseURL: base,
			APIKey:   envVal(cfg.Search.APIKeyEnv),
			Username: cfg.Search.Username,
			Password: envVal(cfg.Search.PasswordEnv),
			Timeout:  time.Duration(cfg.Search.TimeoutMs) * time.Millisecond,
			Retries:  cfg.Search.Retries, MaxResults: cfg.Search.MaxResults,
		})
		if err != nil {
			a.log.Warn("search_init_failed", "err", err.Error())
		} else {
			a.search = sc
		}
	}
	a.fetch = fetch.New(fetch.Config{})
	// Absolute paths only: a relative --user-data-dir can be ignored
	// by Chromium on Windows, silently reusing the daily profile.
	profileDir := cfg.Browser.ProfileDir
	if profileDir == "" {
		profileDir = filepath.Join(dataDir, "browser-profile")
	}
	if abs, err := filepath.Abs(profileDir); err == nil {
		profileDir = abs
	}
	downloadDir := cfg.Browser.DownloadDir
	if downloadDir == "" {
		downloadDir = filepath.Join(workspace, "downloads")
	}
	if abs, err := filepath.Abs(downloadDir); err == nil {
		downloadDir = abs
	}
	allowPrivate, err := browser.ParseAllowPrivateHosts(cfg.Browser.AllowPrivateHosts)
	if err != nil {
		a.log.Warn("browser_allow_private_hosts_invalid", "err", err.Error())
		allowPrivate = nil
	}
	// Settings-page values (persisted) win over the config seed.
	browserSettings := browser.Settings{AllowPrivateHosts: allowPrivate, AllowFakeIP: cfg.Browser.AllowFakeIP, ExecutablePath: cfg.Browser.Executable}
	if persisted, ok, err := browser.LoadSettings(dataDir, browserSettings); err != nil {
		a.log.Warn("browser_settings_load_failed", "err", err.Error())
	} else if ok {
		browserSettings = persisted
	}
	var extraArgs []string
	for _, a := range strings.Split(cfg.Browser.ExtraArgs, ";") {
		if a = strings.TrimSpace(a); a != "" {
			extraArgs = append(extraArgs, a)
		}
	}
	allowFakeIP := browserSettings.AllowFakeIP
	a.browser = browser.New(browser.Config{
		ExtraArgs:  extraArgs,
		Executable: browserSettings.ExecutablePath, ProfileDir: profileDir,
		Policy:      browser.Policy{AllowPrivateHosts: browserSettings.AllowPrivateHosts, AllowFakeIP: &allowFakeIP},
		DownloadDir: downloadDir, Headless: cfg.Browser.Headless, NoSandbox: cfg.Browser.NoSandbox, ProxyURL: cfg.Browser.ProxyURL,
		IdleTimeout: time.Duration(cfg.Browser.IdleTimeoutMs) * time.Millisecond,
	})

	mem, err := memory.Open(filepath.Join(dataDir, "memory"))
	if err != nil {
		a.log.Warn("memory_open_failed", "err", err.Error())
	} else {
		a.memory = mem
	}

	// Knowledge base + Wiki; embedding key comes from the env var
	// named in config, never from the config file itself. Open
	// failure leaves a.knowledge nil and its API returns 503.
	ks, err := knowledge.Open(filepath.Join(dataDir, "knowledge"), knowledge.EmbedConfig{
		BaseURL: cfg.Knowledge.EmbeddingBaseURL,
		Model:   cfg.Knowledge.EmbeddingModel,
		APIKey:  os.Getenv(cfg.Knowledge.EmbeddingAPIKeyEnv),
	})
	if err != nil {
		a.log.Warn("knowledge_open_failed", "err", err.Error())
	} else {
		a.knowledge = ks
	}

	skillStore := openSkillStore(dataDir)
	mcpStore := openMCPStore(dataDir)
	a.toggles = toggles{skills: skillStore, mcps: mcpStore}
	a.skills = skill.NewManager(skillStore)
	a.seedBuiltinSkills()
	a.mcp = mcp.NewManager(mcpStore)
	a.approvals = approval.NewEngine(openApprovalStore(dataDir))
	if cfg.Approval.TimeoutMs > 0 {
		a.approvals.DefaultTimeout = time.Duration(cfg.Approval.TimeoutMs) * time.Millisecond
	}

	// Templates: embedded built-ins, data-dir templates/ overrides/adds.
	a.templates = loadTemplates(dataDir, a.log)

	// Backup: secrets excluded (auth/model-settings/2fa never copied).
	if cfg.Backup.Enabled {
		backupDir := cfg.Backup.Dir
		if backupDir == "" {
			backupDir = filepath.Join(dataDir, "backups")
		}
		sources := []backup.Source{
			{Rel: "state.db", Abs: filepath.Join(dataDir, "state.db")},
			{Rel: "memory", Abs: filepath.Join(dataDir, "memory")},
			{Rel: "knowledge", Abs: filepath.Join(dataDir, "knowledge")},
			{Rel: "skills.json", Abs: filepath.Join(dataDir, "skills.json")},
			{Rel: "mcp.json", Abs: filepath.Join(dataDir, "mcp.json")},
			{Rel: "approvals.json", Abs: filepath.Join(dataDir, "approvals.json")},
			{Rel: "cron.json", Abs: filepath.Join(dataDir, "cron.json")},
			{Rel: "custom-nodes.json", Abs: filepath.Join(dataDir, "custom-nodes.json")},
			{Rel: "templates", Abs: filepath.Join(dataDir, "templates")},
		}
		bm, err := backup.New(dataDir, backupDir, sources)
		if err != nil {
			a.log.Warn("backup_init_failed", "err", err.Error())
		} else {
			a.backup = bm
		}
	}

	// Resource gate (danger pauses dispatch).
	thresholds := resource.DefaultThresholds()
	// The local model intentionally occupies ~30/31.8GB on the
	// target PC, so available RAM sits near 5% by design. Danger
	// must protect only the last ~1GB, not pause dispatch forever.
	thresholds.WarningAvailPct = 8
	thresholds.DangerAvailPct = 1
	thresholds.WarningCommitPct = 92
	thresholds.DangerCommitPct = 99
	thresholds.ProcessRSSDangMB = int64(cfg.Limits.DaemonRSSHardMB)
	gate, err := resource.NewGate(thresholds, func() (resource.Metrics, error) {
		return resource.Collect(dataDir)
	})
	if err != nil {
		a.log.Warn("resource_gate_failed", "err", err.Error())
	} else {
		a.gate = gate
	}

	// Notify hub (Telegram only when configured; web via SSE/bus).
	var senders []notify.Sender
	if cfg.Notify.Enabled {
		token := envVal(cfg.Notify.TelegramTokenEnv)
		if token != "" && cfg.Notify.TelegramChatID != "" {
			senders = append(senders, &notify.Telegram{Token: token, ChatID: cfg.Notify.TelegramChatID})
		} else {
			a.log.Warn("notify_enabled_but_unconfigured", "hint", "set telegram token env + chat id")
		}
	}
	a.notify = notify.NewHub(5*time.Minute, senders...)

	// Workflow executor (handler table) + serial scheduler adapter.
	// Side-effect records persist in the data dir so loop rounds /
	// approval resumes dedup across restarts, not just in-process.
	a.executor = &workflow.Executor{Handlers: a.registerHandlers(), MaxParallel: 1}
	if effects, err := workflow.NewFileSideEffectStore(
		filepath.Join(dataDir, "side-effects.json")); err != nil {
		// Fail closed is the store's job on corruption; here we
		// log loudly and keep the in-process store so the daemon
		// still starts for diagnosis. Idempotency across restarts
		// is degraded until the file is repaired — say so.
		a.log.Error("side_effect_store_unavailable", "err", err.Error(),
			"detail", "loop idempotency is in-process only until side-effects.json is fixed")
	} else {
		a.executor.Effects = effects
	}
	a.sched = scheduler.New(store, &nodeExecutor{app: a, log: a.log}, log, metrics, bus,
		scheduler.WithMemoryLimitBytes(int64(cfg.Limits.DaemonRSSHardMB)<<20),
		scheduler.WithAdmissionGate(a.dispatchGate))
	if core != nil && core.Tasks != nil {
		core.Tasks.SetDispatchGate(a.dispatchGate)
		// Permission modes gate the sub-agent task path too
		// (readonly rejects write roles, approval cards them,
		// full pre-approves) — read fresh so settings changes
		// apply without restart.
		core.Tasks.SetPermissionModeProvider(func() string {
			return policy.LoadPermissions(dataDir).Mode
		})
	}

	a.cron = openCronStore(dataDir, a)
	a.buildWatchdog()
	// ChatSearch only when a search backend exists, so 对话中心 can
	// honestly disable the 智能搜索 capsule when mode=off.
	var chatSearch func(ctx context.Context, query string) (string, error)
	if a.search != nil {
		chatSearch = a.chatSearch
	}

	a.apiSrv = api.New(cfg, store, a.sched, llm, log, metrics, bus, dataDir).WithDeps(&api.Deps{
		Tasks: coreTasks(core), Storage: coreStorage(core), Templates: a.templates,
		Approvals: a.approvals, Skills: a.skills, MCP: a.mcp, Toggles: a.toggles,
		Browser: a.browser, Memory: a.memory, Knowledge: a.knowledge, Backup: a.backup,
		Resource: a.gate, Watchdog: a.watchdog, Notify: a.notify, Cron: a.cron,
		TwoFA: auth.NewTwoFA(dataDir), Sessions: auth.NewSessions(dataDir, 12*time.Hour),
		Confirmer: auth.NewConfirmer(5 * time.Minute),
		CoreStatus: func() map[string]any {
			if core == nil {
				return map[string]any{}
			}
			return core.Status()
		},
		OnModelSettingsChanged: func(baseURL, model string) error {
			if core == nil {
				return nil
			}
			return core.UpdateModel(baseURL, model)
		},
		SearchStatus: a.searchStatus, ChatSearch: chatSearch,
		SyncCapabilities: a.syncCapabilitiesToDSH,
		EnvReport:        a.envReport,
		EnvFix: func(ctx context.Context, id string) (string, error) {
			if core == nil {
				return "", fmt.Errorf("core 未就绪")
			}
			return core.EnvFix(ctx, id)
		},
		DSHStatus: func() map[string]any {
			if core == nil || core.DSH == nil {
				return map[string]any{"state": "stopped", "found": false}
			}
			return core.DSH.Status()
		},
		DSHSetAutoStart: func(ctx context.Context, on bool) error {
			if core == nil || core.DSH == nil {
				return fmt.Errorf("core 未就绪")
			}
			// Supervisor lifetime = daemon lifetime; the request
			// ctx would cancel it when the HTTP call returns.
			return core.DSH.SetAutoStart(context.Background(), on)
		},
		DSHInstall:       a.startDSHInstall,
		DSHInstallStatus: a.dshInstallStatus,
		DSHSetPath: func(ctx context.Context, path string) (string, string, error) {
			if core == nil || core.DSH == nil {
				return "", "", fmt.Errorf("core 未就绪")
			}
			return core.DSH.SetManualPath(ctx, path)
		},
		DSHDecline: func() error {
			if core == nil || core.DSH == nil {
				return fmt.Errorf("core 未就绪")
			}
			return core.DSH.DeclineDownload()
		},
		Version: Version, Workspace: workspace,
	})
	// Sync approved+enabled capabilities into the dsh profile
	// before dsh starts, so its first launch already mounts them.
	a.syncCapabilitiesToDSH()
	return a, nil
}

func coreTasks(core *daemon.Core) *task.Service {
	if core == nil {
		return nil
	}
	return core.Tasks
}

func coreStorage(core *daemon.Core) *storage.DB {
	if core == nil {
		return nil
	}
	return core.Store
}

func parsePrograms(s string) map[string]string {
	out := map[string]string{}
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			out[p] = ""
		}
	}
	return out
}

func envVal(name string) string {
	if name == "" {
		return ""
	}
	return os.Getenv(name)
}

func loadTemplates(dataDir string, log obs.Logger) *workflow.TemplateStore {
	store, err := workflow.LoadTemplatesFS(templates.FS, ".")
	if err != nil {
		log.Warn("templates_embedded_failed", "err", err.Error())
		store, _ = workflow.NewTemplateStore(nil)
	}
	// Data-dir templates override/add by id.
	dir := filepath.Join(dataDir, "templates")
	if entries, err := os.ReadDir(dir); err == nil {
		byID := map[string]*workflow.Template{}
		for _, t := range store.List() {
			byID[t.ID] = t
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				continue
			}
			t, err := workflow.ParseTemplate(raw)
			if err != nil {
				log.Warn("template_load_failed", "file", e.Name(), "err", err.Error())
				continue
			}
			byID[t.ID] = t
		}
		all := make([]*workflow.Template, 0, len(byID))
		for _, t := range byID {
			all = append(all, t)
		}
		if merged, err := workflow.NewTemplateStore(all); err == nil {
			store = merged
		}
	}
	return store
}

// chatSearch backs 对话中心智能搜索; nil search client = off, the
// chat handler then tells the user plainly instead of faking results.
func (a *App) chatSearch(ctx context.Context, query string) (string, error) {
	if a.search == nil {
		return "", fmt.Errorf("搜索未启用：config [search] mode=local|vps 后可用")
	}
	resp, err := a.search.Search(ctx, query, search.Options{Language: "zh-CN"})
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for i, r := range resp.Results {
		fmt.Fprintf(&b, "%d. %s\n   %s\n   %s\n", i+1, r.Title, r.URL, r.Snippet)
	}
	if b.Len() == 0 {
		return "（无搜索结果）", nil
	}
	return b.String(), nil
}

func (a *App) searchStatus() map[string]any {
	if a.search == nil {
		return map[string]any{"mode": a.cfg.Search.Mode, "enabled": false}
	}
	open, until := a.search.CircuitOpen()
	return map[string]any{"mode": a.search.Mode(), "enabled": true,
		"circuit_open": open, "circuit_until": until}
}

// Handler is the HTTP handler (UI + API).
func (a *App) Handler() http.Handler { return a.apiSrv.Handler() }

// Scheduler exposes the workflow scheduler (cmd/tests).
func (a *App) Scheduler() *scheduler.Scheduler { return a.sched }

// Executor exposes the workflow handler executor (tests).
func (a *App) Executor() *workflow.Executor { return a.executor }

// dispatchGate is the resource gate consulted before dispatch.
func (a *App) dispatchGate() (bool, string) {
	if a.gate == nil {
		return true, ""
	}
	dec := a.gate.Last()
	if dec.Metrics.At.IsZero() {
		if d, err := a.gate.Sample(); err == nil {
			dec = d
		}
	}
	if !dec.AllowDispatch {
		return false, fmt.Sprintf("resource danger: %s", strings.Join(dec.Reasons, "; "))
	}
	return true, ""
}

func (a *App) notifyApproval(title, wfID string) {
	if a.notify == nil {
		return
	}
	go func() {
		_, _ = a.notify.Publish(context.Background(), notify.Event{
			Type: notify.ApprovalNeeded, Title: "需要审批",
			Detail: title, TaskID: wfID, At: time.Now(),
		})
	}()
}

// Close releases browser/mcp/memory resources.
func (a *App) Close() {
	a.closeOnce.Do(func() { a.closeLocked() })
}

func (a *App) closeLocked() {
	if a.browser != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = a.browser.Stop(ctx)
		cancel()
	}
	if a.mcp != nil {
		a.mcp.Close()
	}
	if a.memory != nil {
		_ = a.memory.Close()
	}
}
