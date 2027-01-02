// Package compose is the composition root: it only creates
// objects, injects dependencies, starts services and manages
// lifecycle. Business use cases live in their modules (node
// handlers in workflow/handlers, capability sync in
// tools/capabilities, environment report in agent/envreport,
// watchdog/notify/resource/backup patrol in observability/patrol,
// cron in task/cron, registry stores in
// infrastructure/registrystore).
package compose

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"lever/internal/agent/conversation"
	"lever/internal/agent/daemon"
	"lever/internal/agent/envreport"
	"lever/internal/agent/runtime"
	"lever/internal/api"
	appapprovals "lever/internal/app/approvals"
	appauth "lever/internal/app/auth"
	appbrowser "lever/internal/app/browser"
	"lever/internal/app/canvas"
	appcapabilities "lever/internal/app/capabilities"
	appchat "lever/internal/app/chat"
	"lever/internal/app/customnodes"
	appenv "lever/internal/app/env"
	appknowledge "lever/internal/app/knowledge"
	appobservability "lever/internal/app/observability"
	apppolicy "lever/internal/app/policy"
	"lever/internal/app/recipes"
	appsettings "lever/internal/app/settings"
	appsystem "lever/internal/app/system"
	apptasks "lever/internal/app/tasks"
	appworkflows "lever/internal/app/workflows"
	"lever/internal/infrastructure/approvalstore"
	"lever/internal/infrastructure/backup"
	"lever/internal/infrastructure/config"
	"lever/internal/infrastructure/database"
	"lever/internal/infrastructure/env"
	"lever/internal/infrastructure/registrystore"
	"lever/internal/infrastructure/resource"
	"lever/internal/infrastructure/secrets"
	"lever/internal/infrastructure/state"
	"lever/internal/infrastructure/storage"
	"lever/internal/infrastructure/version"
	"lever/internal/knowledge/memory"
	"lever/internal/knowledge/retrieval"
	"lever/internal/knowledge/wiki"
	"lever/internal/model/gateway"
	"lever/internal/model/provider"
	"lever/internal/observability/notify"
	"lever/internal/observability/obs"
	"lever/internal/observability/patrol"
	"lever/internal/observability/watchdog"
	"lever/internal/policy/approval"
	"lever/internal/policy/auth"
	"lever/internal/policy/policy"
	"lever/internal/task/cron"
	"lever/internal/task/scheduler"
	"lever/internal/task/task"
	"lever/internal/tools/adapter"
	"lever/internal/tools/browser"
	"lever/internal/tools/capabilities"
	"lever/internal/tools/fetch"
	"lever/internal/tools/mcp"
	"lever/internal/tools/search"
	"lever/internal/tools/skill"
	"lever/internal/tools/tools"
	"lever/internal/workflow/handlers"
	"lever/internal/workflow/workflow"
	"lever/templates"
)

// Version is reported by /api/system; the single source is
// internal/infrastructure/version.
const Version = version.Version

// App is the assembled daemon.
type App struct {
	cfg       *config.Config
	dataDir   string
	workspace string
	log       obs.Logger
	metrics   *obs.Metrics
	bus       *obs.Bus
	// recorder is the retained observability ring (ADR-0010):
	// model/tool/agent/approval/bus records correlated by
	// existing ids, queried via /api/observability, persisted
	// as bounded JSONL in the data dir across restarts.
	recorder *obs.Recorder
	llm      *provider.Client
	gateway  *gateway.Gateway
	store    *state.Store
	core     *daemon.Core

	sched      *scheduler.Scheduler
	executor   *workflow.Executor
	runner     *tools.Runner
	controlled *tools.ControlledExecutor
	shellExec  *tools.ShellExecutor

	search    *search.Client
	fetch     *fetch.Client
	browser   *browser.Manager
	memory    memory.Service
	knowledge retrieval.Service
	wiki      wiki.Service
	skills    *skill.Manager
	mcp       *mcp.Manager
	toggles   registrystore.Toggles
	approvals *approval.Engine
	// approvalCards is the DB card repository behind the
	// engine (nil in partial assemblies without a store,
	// where the engine falls back to the JSON registry).
	approvalCards *approvalstore.Store
	backup        *backup.Manager
	gate          *resource.Gate
	watchdog      *watchdog.Watchdog
	notify        *notify.Hub
	cron          *cron.Store
	templates     *workflow.TemplateStore

	// Injected use-case services (logic lives in their modules).
	capSync *capabilities.Syncer
	envSvc  *envreport.Service
	patrol  *patrol.Service

	apiSrv  *api.Server
	started time.Time

	mu sync.Mutex
	// nodeDeps is the Workflow handlers' injected dependencies,
	// built once by handlerDeps (handlers_wiring.go); it owns the
	// loop-progress state the handlers share.
	nodeDeps     *handlers.Deps
	nodeDepsOnce sync.Once
	closeOnce    sync.Once
	// gateSampleLogAt throttles resource-sample failure logs
	// (dispatchGate + patrol sampler share it via a.mu).
	gateSampleLogAt time.Time
}

// storeAs narrows the concrete workflow-run repository to a
// consumer-side interface (M12 step 4), preserving nil: a typed
// nil *state.Store inside an interface is non-nil and would
// defeat every consumer's unwired check, so an absent store
// becomes a true nil interface here, at the assembly root.
func storeAs[T any](s *state.Store) T {
	if s == nil {
		var zero T
		return zero
	}
	return any(s).(T)
}

// Build assembles everything. core/store/llm are opened by cmd/agent
// (single-instance lock + recovery live there).
func Build(cfg *config.Config, dataDir, workspace string, log obs.Logger,
	metrics *obs.Metrics, bus *obs.Bus, llm *provider.Client,
	store *state.Store, core *daemon.Core) (*App, error) {
	// Recorder history persists as bounded JSONL in the data dir
	// (10000 records / 7 days) and reloads into the ring here, so
	// /api/observability still answers for chains from before a
	// restart. Persistence failure degrades to the memory-only
	// ring with a warning — observability must not block startup.
	// An empty dataDir (partial assemblies) stays memory-only
	// rather than writing into the working directory.
	recorder := obs.NewRecorder(0)
	if dataDir != "" {
		var rerr error
		recorder, rerr = obs.NewPersistentRecorder(0, obs.PersistOptions{
			Path:   filepath.Join(dataDir, "observability.jsonl"),
			Logger: log,
		})
		if rerr != nil {
			obs.OrNop(log).Warn("observability_recorder_persist_degraded",
				"err", rerr.Error(),
				"detail", "records retained in memory; disk history may be unavailable until fixed")
		}
	}
	a := &App{cfg: cfg, dataDir: dataDir, workspace: workspace, log: obs.OrNop(log),
		metrics: metrics, bus: bus, llm: llm, store: store, core: core,
		recorder: recorder, started: time.Now()}
	// Settings unification (A1): config.toml owns [permissions]
	// too; secret values resolve stored-first, env-fallback.
	settingsStore := SettingsConfigStore{Path: configPathFor(cfg, dataDir)}
	secretStore := secrets.New(dataDir)
	policy.UseConfigFile(settingsStore.Path)
	cfgValues := cfg.Values()
	// Bus events get retention via the recorder (fan-out and
	// throttling semantics unchanged).
	if bus != nil {
		bus.SetSink(func(e obs.Event) { a.recorder.Add(obs.RecordFromEvent(e)) })
	}
	// Model Gateway (ADR-0002): every model request goes through
	// it. The lease acquirer is the Task Engine's; nil core (unit
	// tests) leaves calls unleased, as before.
	if llm != nil {
		var acquire gateway.LeaseAcquirer
		if core != nil && core.Tasks != nil {
			acquire = core.Tasks.AcquireModelLease
		}
		a.gateway = gateway.New(llm, acquire)
		a.gateway.SetObserver(a.recorder.Add)
	}

	// Environment report use case (agent/envreport).
	a.envSvc = &envreport.Service{Core: core, Model: modelProbe(llm, a.gateway), Log: a.log}

	// Agent-session observability is independent of the direct
	// model client: dsh sessions record even when llm is unset.
	if core != nil && core.Executor != nil {
		core.Executor.Observe = a.recorder.Add
	}

	// Main chat must work without dsh: wire provider-direct
	// fallback into the task executor. Availability is checked
	// per task, so fixing/installing dsh switches back.
	if core != nil && core.Executor != nil && llm != nil {
		core.Executor.DSHAvailable = a.dshAvailable
		core.Executor.OnExternalModelUse = a.gateway.NoteExternal
		direct := &appchat.DirectChat{Gateway: a.gateway, Settings: llm.Settings}
		core.Executor.DirectChat = direct.Chat
		core.Executor.DirectChatStream = direct.ChatStream
		core.Executor.DirectChatResponse = direct.ChatResponse
	}

	a.runner = tools.NewRunner(workspace, log, metrics)
	if progs := parsePrograms(cfg.Tools.AllowedPrograms); len(progs) > 0 {
		ce, err := tools.NewControlledExecutor(workspace, tools.ControlledExecutor{
			AllowedPrograms: progs,
			// Proxy/CA variables pass through so shell tools
			// (curl/node) see the same egress + trust setup as
			// the user's own terminal; without them a proxy-only
			// or MITM-CA environment fails in shell but works
			// interactively. Values come from the parent env
			// only (buildEnv), never from the model.
			EnvAllowlist: []string{"PATH", "HOME", "LANG", "TMPDIR", "TEMP", "TMP", "SystemRoot", "WINDIR",
				"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
				"http_proxy", "https_proxy", "all_proxy", "no_proxy",
				"NODE_USE_SYSTEM_CA", "NODE_EXTRA_CA_CERTS",
				"SSL_CERT_FILE", "SSL_CERT_DIR", "CURL_CA_BUNDLE"},
			OutputDir: filepath.Join(dataDir, "tool-output"),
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

	// Search (off by default, fail-closed). Key/password resolve
	// stored-secret-first, env-fallback (settings page password
	// boxes; *_env keys only name the env override).
	if sc, err := buildSearchClient(cfgValues, secretStore); err != nil {
		a.log.Warn("search_init_failed", "err", err.Error())
	} else {
		a.search = sc
	}
	// a.fetch is built below, once the shared browser network
	// settings (allowlist / fake-IP / proxy) are parsed.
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
	// config.toml [browser] is the single source of truth
	// (legacy browser-settings.json was migrated at startup).
	browserSettings := browser.Settings{AllowPrivateHosts: allowPrivate, AllowFakeIP: cfg.Browser.AllowFakeIP, ExecutablePath: cfg.Browser.Executable, Kernel: cfg.Browser.Kernel}
	var extraArgs []string
	for _, a := range strings.Split(cfg.Browser.ExtraArgs, ";") {
		if a = strings.TrimSpace(a); a != "" {
			extraArgs = append(extraArgs, a)
		}
	}
	allowFakeIP := browserSettings.AllowFakeIP
	browserEnabled := cfg.Browser.Enabled
	a.browser = browser.New(browser.Config{
		Enabled:    &browserEnabled, // independent MCP module, default on
		ExtraArgs:  extraArgs,
		Kernel:     browserSettings.Kernel,
		Runtime:    cfg.Browser.Runtime,
		NodePath:   cfg.Browser.NodePath,
		Executable: browserSettings.ExecutablePath, ProfileDir: profileDir,
		Policy:      browser.Policy{AllowPrivateHosts: browserSettings.AllowPrivateHosts, AllowFakeIP: &allowFakeIP},
		DownloadDir: downloadDir, UploadRoot: workspace, Headless: cfg.Browser.Headless, NoSandbox: cfg.Browser.NoSandbox, ProxyURL: cfg.Browser.ProxyURL,
		IdleTimeout: time.Duration(cfg.Browser.IdleTimeoutMs) * time.Millisecond,
		ErrorSink:   a.recorder.Add, // browser_error records -> observability ring
	})
	// Fetch shares the browser's network environment judgement
	// (allow_private_hosts / allow_fake_ip / proxy_url): one
	// setting, both tools. Before this, fetch ran with an empty
	// config and blocked every public site behind Clash fake-IP
	// DNS while the browser allowed it. TLS stays verified
	// against the system pool; the two env escape hatches are
	// explicit opt-ins, logged loudly, never fallbacks.
	insecureTLS := env.Get(env.LeverFetchInsecureTLS) == "1"
	if insecureTLS {
		a.log.Warn("fetch_tls_verification_disabled", "env", env.LeverFetchInsecureTLS,
			"detail", "LEVER_FETCH_INSECURE_TLS=1: fetch 不再验证 TLS 证书，中间人可篡改抓取内容；优先把本地代理 CA 装入系统池或用 LEVER_FETCH_EXTRA_CA")
	}
	a.fetch = fetch.New(fetch.Config{
		AllowPrivateHosts:  browserSettings.AllowPrivateHosts,
		AllowFakeIP:        &allowFakeIP,
		ProxyURL:           cfg.Browser.ProxyURL,
		ExtraCAFile:        env.Get(env.LeverFetchExtraCA),
		InsecureSkipVerify: insecureTLS,
	})
	if err := a.fetch.ExtraCAError(); err != nil {
		a.log.Warn("fetch_extra_ca_ignored", "err", err.Error())
	}

	mem, err := memory.Open(filepath.Join(dataDir, "memory"))
	if err != nil {
		a.log.Warn("memory_open_failed", "err", err.Error())
	} else {
		a.memory = mem
	}

	// Knowledge base + Wiki (ADR-0009: retrieval + wiki, separate
	// interfaces over one shared dir); embedding key comes from the
	// env var named in config, never from the config file itself.
	// Open failure leaves both nil and their APIs return 503.
	ks, err := retrieval.Open(filepath.Join(dataDir, "knowledge"), retrieval.EmbedConfig{
		BaseURL: cfg.Knowledge.EmbeddingBaseURL,
		Model:   cfg.Knowledge.EmbeddingModel,
		APIKey:  resolveSecret(secretStore, "embedding_api_key", cfg.Knowledge.EmbeddingAPIKeyEnv),
	})
	if err != nil {
		a.log.Warn("knowledge_open_failed", "err", err.Error())
	} else if ws, werr := wiki.Open(filepath.Join(dataDir, "knowledge"), ks); werr != nil {
		a.log.Warn("knowledge_open_failed", "err", werr.Error())
	} else {
		a.knowledge = ks
		a.wiki = ws
	}

	skillStore := registrystore.OpenSkillStoreLog(dataDir, a.log)
	mcpStore := registrystore.OpenMCPStoreLog(dataDir, a.log)
	a.toggles = registrystore.Toggles{Skills: skillStore, MCPs: mcpStore}
	a.skills = skill.NewManager(skillStore)
	a.mcp = mcp.NewManager(mcpStore)
	a.capSync = &capabilities.Syncer{
		DataDir: dataDir, Skills: a.skills, MCP: a.mcp, Toggles: a.toggles, Log: a.log,
		Runtime: func() runtime.Runtime {
			if a.core != nil {
				return a.core.Runtime
			}
			return nil
		},
		LeaseBusy: func() bool {
			return a.core != nil && a.core.Lease != nil &&
				a.core.Lease.Current().Holder != ""
		},
	}
	a.capSync.SeedBuiltinSkills()
	// M12 steps 5+7: NodeApproval cards live in approval_cards
	// (database.Open already imported any legacy
	// approvals.json); the JSON registry compat code is
	// deleted. A no-database partial assembly gets the
	// engine's in-memory store (cards do not survive restart;
	// production always has the database).
	if store != nil {
		a.approvalCards = store.ApprovalCards(a.log)
		a.approvals = approval.NewEngine(a.approvalCards)
	} else if coreStorage(core) != nil {
		a.approvalCards = coreStorage(core).ApprovalCards(a.log)
		a.approvals = approval.NewEngine(a.approvalCards)
	} else {
		a.approvals = approval.NewEngine(nil)
	}
	// Approval audit feed (ADR-0010): every card transition is
	// recorded correlated by workflow/node/approval ids. The
	// engine's state machine and card semantics are untouched;
	// detail/reason are not recorded.
	a.approvals.OnChange = func(req *approval.Request) {
		a.recorder.Add(obs.Record{
			Kind: obs.KindApproval, Name: string(req.Status), Status: string(req.Status),
			Detail: "risk=" + req.Risk + " decided_by=" + req.DecidedBy,
			Trace:  obs.Trace{WorkflowID: req.WorkflowID, NodeID: req.NodeID, ApprovalID: req.ID},
		})
	}
	if cfg.Approval.TimeoutMs > 0 {
		a.approvals.DefaultTimeout = time.Duration(cfg.Approval.TimeoutMs) * time.Millisecond
	}

	// Templates: embedded built-ins, data-dir templates/ overrides/adds.
	// Templates: embedded built-ins, data-dir templates/
	// overrides/adds (merge policy: workflow.LoadMergedTemplates).
	{
		store, issues := workflow.LoadMergedTemplates(templates.FS,
			filepath.Join(dataDir, "templates"))
		for _, issue := range issues {
			if issue.File == "" {
				a.log.Warn("templates_embedded_failed", "err", issue.Err.Error())
			} else {
				a.log.Warn("template_load_failed", "file", issue.File, "err", issue.Err.Error())
			}
		}
		a.templates = store
	}

	// Backup: secrets excluded (auth/model-settings/2fa never copied).
	if cfg.Backup.Enabled {
		backupDir := cfg.Backup.Dir
		if backupDir == "" {
			backupDir = filepath.Join(dataDir, "backups")
		}
		bm, err := backup.New(dataDir, backupDir, backup.DefaultSources(dataDir))
		if err != nil {
			a.log.Warn("backup_init_failed", "err", err.Error())
		} else {
			bm.AppVersion = Version
			bm.SchemaVersion = database.CurrentVersion
			// Restored files do not reload already-open stores;
			// say so loudly instead of leaving the hook unwired
			// (the API response carries restart_required too).
			bm.OnRestore = func(man backup.Manifest) {
				a.log.Warn("backup_restored_restart_required",
					"snapshot", man.ID,
					"detail", "restored files take full effect after restarting Lever; in-memory stores keep serving pre-restore state until then")
			}
			a.backup = bm
		}
	}

	// Resource gate (danger pauses dispatch).
	thresholds := resource.LeverThresholds(int64(cfg.Limits.DaemonRSSHardMB))
	thresholds.CommitMode = cfg.Limits.CommitGate
	thresholds.WarningAvailPct = cfg.Limits.WarningAvailPct
	thresholds.DangerAvailPct = cfg.Limits.DangerAvailPct
	gate, err := resource.NewGate(thresholds, func() (resource.Metrics, error) {
		return resource.Collect(dataDir)
	})
	if err != nil {
		a.log.Warn("resource_gate_failed", "err", err.Error())
	} else {
		a.gate = gate
	}

	// Notify hub (Telegram only when configured; web via SSE/bus).
	// Token resolves stored-secret-first, env-fallback.
	senders := telegramSenders(cfgValues, secretStore)
	if cfg.Notify.Enabled && len(senders) == 0 {
		a.log.Warn("notify_enabled_but_unconfigured", "hint", "在设置页填 Telegram token + chat id，或设置 token 环境变量")
	}
	a.notify = notify.NewHub(5*time.Minute, senders...)
	// Notify failures land in the same JSONL log as everything
	// else (slog bridge), not slog's default stderr text handler.
	a.notify.Logger = obs.SlogLogger(a.log)

	// Patrol service (observability/patrol): providers return raw
	// state read fresh off the App, as the loops read it before
	// the move; every patrol/heal/notify decision is patrol's.
	var stopBrowser func(ctx context.Context) error
	if a.browser != nil {
		// Watchdog reclamation goes through the guarded stop:
		// even if the patrol pre-check raced a new session /
		// handoff / approval, the manager re-checks and skips
		// instead of killing an in-use browser. Explicit user
		// stop (browser page / settings) still uses Stop.
		stopBrowser = func(ctx context.Context) error {
			stopped, reason, err := a.browser.StopIfIdle(ctx)
			if err == nil && !stopped {
				a.log.Warn("watchdog_browser_recycle_skipped", "reason", reason)
			}
			return err
		}
	}
	a.patrol = patrol.New(patrol.Deps{
		Log: a.log, Bus: bus, Notify: a.notify, Gate: a.gate, Backup: a.backup,
		DataDir: dataDir, HealEnabled: cfg.Watchdog.Heal,
		DSHPath: a.dshPath,
		ModelSettings: func() (string, string) {
			cur := a.llm.Settings()
			return cur.BaseURL, cur.Model
		},
		ACPState: func() (bool, bool, bool, any) {
			if a.core == nil || a.core.ACP == nil {
				return false, false, false, nil
			}
			if a.core.ACP.Running() {
				return true, true, false, nil
			}
			if a.core.DSH != nil {
				return true, false, true, a.core.DSH.Status()["state"]
			}
			return true, false, false, nil
		},
		SearchState: func() (bool, bool, time.Time, string) {
			if a.search == nil {
				return false, false, time.Time{}, ""
			}
			open, until := a.search.CircuitOpen()
			return true, open, until, a.search.Mode()
		},
		BrowserState: func() (bool, bool, string) {
			if a.browser == nil {
				return false, false, ""
			}
			st := a.browser.Status()
			return true, st.Running, st.CurrentURL
		},
		StopBrowser: stopBrowser,
		BrowserRecycleBlock: func() string {
			if a.browser == nil {
				return ""
			}
			return a.browser.RecycleBlockReason()
		},
		CloseACP: func() error {
			if a.core != nil && a.core.ACP != nil {
				return a.core.ACP.Close()
			}
			return nil
		},
		QueueDepth:         func() int { return a.sched.QueueDepth() },
		PendingApprovals:   func() []map[string]any { return a.sched.PendingApprovals() },
		LogGateSampleError: a.logGateSampleError,
	})

	// Workflow executor (handler table) + serial scheduler adapter.
	// Side-effect records persist in the data dir so loop rounds /
	// approval resumes dedup across restarts, not just in-process.
	a.executor = &workflow.Executor{Handlers: a.registerHandlers(), MaxParallel: 1, PolicyFor: a.nodePolicy,
		TraceContext: func(ctx context.Context, workflowID, nodeID string) context.Context {
			return obs.WithTrace(ctx, obs.Trace{WorkflowID: workflowID, NodeID: nodeID})
		}}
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
	a.sched = scheduler.New(storeAs[scheduler.Store](store), a.newNodeExecutor(), log, metrics, bus,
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

	var submitTask func(task.SubmitRequest) error
	if core != nil {
		submitTask = func(req task.SubmitRequest) error {
			_, err := core.Tasks.Submit(req)
			return err
		}
	}
	a.cron = cron.Open(dataDir, cron.Deps{
		Log: a.log, Templates: a.templates,
		SubmitWorkflow: a.sched.Submit, SubmitTask: submitTask,
	})
	a.watchdog = a.patrol.BuildWatchdog()
	// ChatSearch checks a.search at call time: enabling search
	// in settings hot-rebuilds the client without a restart.
	chatSearch := a.chatSearch

	// Application services for the migrated domains are assembled
	// here (migration M8) and injected; api no longer builds them
	// per request from Deps. Canvas Push and (when backup is
	// absent) the capabilities snapshot are wired by api.
	customNodesSvc := &customnodes.Service{DataDir: dataDir}
	systemSvc := &appsystem.Service{
		Backup: a.backup, Cron: a.cron,
		Resource: a.gate, Watchdog: a.watchdog,
		Version: Version, Workspace: workspace,
		CoreStatus: func() map[string]any {
			if core == nil {
				return map[string]any{}
			}
			return core.Status()
		},
		SearchStatus:  a.searchStatus,
		ConfigSummary: cfg.Summary,
	}
	approvalsSvc := &appapprovals.Service{
		Engine: a.approvals, Rows: taskApprovalRows(coreStorage(core)),
		Tasks: coreTasks(core), Sched: a.sched,
		Committer: nodeDecisionCommitter(a.approvalCards),
	}
	recipesSvc := &recipes.Service{
		DataDir: dataDir, CustomNodes: customNodesSvc,
		Metrics: metrics, Log: log,
	}
	tasksSvc := &apptasks.Service{
		Tasks: coreTasks(core), Events: taskEventRows(coreStorage(core)),
		Store: storeAs[apptasks.WorkflowStore](store), Sched: a.sched, Metrics: metrics,
		CancelApprovals: approvalsSvc.CancelFor,
	}
	appServices := &api.Services{
		Tasks: tasksSvc,
		Workflows: &appworkflows.Service{
			Store: storeAs[appworkflows.WorkflowStore](store), Sched: a.sched, Templates: a.templates,
			Metrics: metrics, Log: log,
			CancelApprovals: approvalsSvc.CancelFor,
		},
		Approvals: approvalsSvc,
		Observability: &appobservability.Service{
			Gateway: a.gateway, Approvals: approvalsSvc,
			Recorder: a.recorder, Metrics: metrics, Bus: bus,
			QueueDepth:       func() int { return a.sched.QueueDepth() },
			PendingApprovals: func() int { return len(approvalsSvc.Merged()) },
		},
		Auth: &appauth.Service{
			TwoFA:     auth.NewTwoFA(dataDir),
			Sessions:  auth.NewSessions(dataDir, 12*time.Hour),
			Confirmer: auth.NewConfirmer(5 * time.Minute),
		},
		Env: &appenv.Service{
			Report: a.envSvc.Report,
			Fix: func(ctx context.Context, id string) (string, error) {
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
			SetAutoStart: func(ctx context.Context, on bool) error {
				if core == nil || core.DSH == nil {
					return fmt.Errorf("core 未就绪")
				}
				// Supervisor lifetime = daemon lifetime; the request
				// ctx would cancel it when the HTTP call returns.
				return core.DSH.SetAutoStart(context.Background(), on)
			},
			Install:       a.envSvc.StartDSHInstall,
			InstallStatus: a.envSvc.InstallStatus,
			Decline: func() error {
				if core == nil || core.DSH == nil {
					return fmt.Errorf("core 未就绪")
				}
				return core.DSH.DeclineDownload()
			},
			SetPath: func(ctx context.Context, path string) (string, string, error) {
				if core == nil || core.DSH == nil {
					return "", "", fmt.Errorf("core 未就绪")
				}
				return core.DSH.SetManualPath(ctx, path)
			},
		},
		System:  systemSvc,
		Policy:  &apppolicy.Service{DataDir: dataDir},
		Recipes: recipesSvc,
		Canvas: &canvas.Service{
			DataDir: dataDir, Workspace: workspace,
			Sched: a.sched, Store: storeAs[canvas.WorkflowReader](store), Metrics: metrics,
		},
		CustomNodes: customNodesSvc,
		Browser: &appbrowser.Service{
			DataDir: dataDir, Manager: a.browser, Log: log,
			Config: settingsStore,
		},
		Knowledge: &appknowledge.Service{
			Memory: a.memory, Retrieval: a.knowledge, Wiki: a.wiki,
		},
		Capabilities: &appcapabilities.Service{
			DataDir: dataDir, Skills: a.skills, MCP: a.mcp,
			Toggles: a.toggles, SyncHook: a.capSync.Sync,
			Snapshot: systemSvc.SnapshotBeforeChange,
		},
		Chat: &appchat.Service{
			DataDir: dataDir, Gateway: a.gateway, Tasks: tasksSvc,
			Conversations: conversationStore(store, core),
			Recipes:       recipesSvc,
			Metrics:       metrics, Search: chatSearch,
			SearchStatus:    systemSvc.SearchStatus,
			WorkspaceDir:    cfg.WorkspaceDir,
			SystemWorkspace: workspace,
			ContextWindow:   cfg.DSH.ContextWindow,
		},
		Settings: &appsettings.Service{
			DataDir: dataDir, LLM: llm, Gateway: a.gateway,
			Runtime: coreRuntime(core), Log: log, Metrics: metrics,
			OnChanged: func(baseURL, model, apiKey string) error {
				if core == nil {
					return nil
				}
				return core.UpdateModel(baseURL, model, apiKey)
			},
			FallbackProvider: cfg.Model.Provider,
			FallbackBaseURL:  cfg.Model.BaseURL,
			FallbackModel:    cfg.Model.Name,
			Config:           settingsStore,
			Secrets:          secretStore,
			OnConfigChanged:  a.onConfigChanged(secretStore),
			BrowserDetect: func(kernel, executable string) map[string]any {
				det := browser.DetectKernel(kernel, executable)
				return map[string]any{
					"kernel": det.Kernel, "actual": det.Actual,
					"actual_name": det.ActualName, "path": det.Path,
					"searched": det.Searched, "error": det.Error, "hint": det.Hint,
				}
			},
		},
	}
	a.apiSrv = api.New(api.Options{
		CFOrigin: cfg.UI.CFOrigin, WorkspaceDir: cfg.WorkspaceDir,
		HasWorkspace: true,
		DiagnosticsConfig: func() map[string]any {
			return map[string]any{
				// Browser section was missing entirely, making
				// launch failures undiagnosable after the fact.
				"browser": cfg.Summary()["browser"],
				"ui":      map[string]any{"mode": cfg.UI.Mode, "listen": cfg.UI.Listen},
				"search":  map[string]any{"mode": cfg.Search.Mode},
				"limits": map[string]any{
					"daemon_rss_hard_mb": cfg.Limits.DaemonRSSHardMB,
					"max_llm_jobs":       cfg.Limits.MaxLLMJobs,
				},
				"security": map[string]any{
					"default_deny": cfg.Security.DefaultDeny,
					"allow_lan":    cfg.Security.AllowLAN,
					"allow_remote": cfg.Security.AllowRemote,
				},
			}
		},
		Log: log, Metrics: metrics, Bus: bus, DataDir: dataDir,
	}).WithServices(appServices)
	// Sync approved+enabled capabilities into the dsh profile
	// before dsh starts, so its first launch already mounts them.
	a.capSync.Sync()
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

// toolRegistry assembles the Tool Integration layer (ADR-0007)
// from the App's current tool implementations. It is built per
// call — cheap value structs, no state — so late wiring and test
// injection of App fields behave exactly as direct field access
// did. Node handlers only ever see adapter.Registry; concrete
// tool types stay in this composition root (and the management
// plane: api registry/settings routes, capability sync).
func (a *App) toolRegistry() *adapter.Registry {
	d := adapter.Deps{
		DataDir: a.dataDir, Runner: a.runner, Controlled: a.controlled,
		Shell: a.shellExec, Search: a.search, Fetch: a.fetch,
		Browser: a.browser, Skills: a.skills, MCP: a.mcp,
	}
	if a.toggles.Skills != nil {
		d.SkillEnabled = a.toggles.SkillEnabled
		d.SkillContent = a.toggles.SkillContent
	}
	if a.toggles.MCPs != nil {
		d.MCPEnabled = a.toggles.MCPEnabled
	}
	reg := adapter.New(d)
	reg.Observer = a.recorder.Add
	return reg
}

// chatSearch backs 对话中心智能搜索; nil search client = off, the
// chat handler then tells the user plainly instead of faking results.
// The call itself goes through the tool adapter like every other
// tool invocation.
func (a *App) chatSearch(ctx context.Context, query string) (string, error) {
	if a.search == nil {
		return "", fmt.Errorf("search is not enabled: set config [search] mode=local|vps to use it")
	}
	res := a.toolRegistry().Invoke(ctx, adapter.Request{
		Kind: adapter.KindSearch, Inputs: map[string]any{"query": query, "language": "zh-CN"},
	})
	if !res.OK() {
		if res.Err != nil {
			return "", res.Err
		}
		return "", fmt.Errorf("%s", res.ErrorMessage)
	}
	results, _ := res.Data["results"].([]any)
	return search.FormatDigest(results), nil
}

func (a *App) searchStatus() map[string]any {
	return search.StatusOf(a.search, a.cfg.Search.Mode)
}

// Handler is the HTTP handler (UI + API).
func (a *App) Handler() http.Handler { return a.apiSrv.Handler() }

// logGateSampleError records a resource-sampling failure at most
// once a minute: the background sampler retries every 15s and
// dispatchGate may be consulted per node, so unthrottled logging
// would flood the log while the collector is broken (P2-3).
func (a *App) logGateSampleError(err error) {
	a.mu.Lock()
	if time.Since(a.gateSampleLogAt) < time.Minute {
		a.mu.Unlock()
		return
	}
	a.gateSampleLogAt = time.Now()
	a.mu.Unlock()
	if a.log != nil {
		a.log.Warn("resource_gate_sample_failed", "err", err.Error())
	}
}

// dispatchGate is the resource gate consulted before dispatch;
// the fail-open/fail-closed semantics live in
// resource.Gate.DispatchAllowed (M9). Unwired gate = open.
func (a *App) dispatchGate() (bool, string) {
	if a.gate == nil {
		return true, ""
	}
	return a.gate.DispatchAllowed(a.logGateSampleError)
}

// dshAvailable is the single definition of "the dsh sub-agent
// path is usable", shared by the task executor and the node
// handlers (they previously spelled it two ways:
// dshPath() != "" vs dshPath() != "" && core != nil — equivalent
// because a non-empty dshPath already implies a core with a dsh
// supervisor, but now there is one place to change).
func (a *App) dshAvailable() bool { return a.dshPath() != "" }

// dshPath is the effective dsh path (agent/envreport); the
// fallback covers partial assemblies built without Build.
func (a *App) dshPath() string {
	if a.envSvc != nil {
		return a.envSvc.DSHPath()
	}
	if a.core != nil && a.core.DSH != nil {
		return a.core.DSH.DiscoveredPath()
	}
	return ""
}

// Close releases browser/mcp/memory resources and flushes the
// persistent recorder (queued records written, retention bounds
// enforced exactly) so a clean shutdown loses no history.
func (a *App) Close() {
	a.closeOnce.Do(func() { a.closeLocked() })
}

func (a *App) closeLocked() {
	if a.recorder != nil {
		a.recorder.Close()
	}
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

func coreRuntime(core *daemon.Core) runtime.Runtime {
	if core == nil {
		return nil
	}
	return core.Runtime
}

// nodeDecisionCommitter adapts the approval_cards repository
// to the approval centre's decision-transaction interface
// (nil repository = unwired, legacy sequential path).
func nodeDecisionCommitter(cards *approvalstore.Store) appapprovals.DecisionCommitter {
	if cards == nil {
		return nil
	}
	return decisionCommitter{cards: cards}
}

type decisionCommitter struct{ cards *approvalstore.Store }

func (c decisionCommitter) CommitNodeDecision(plan *scheduler.DecisionPlan,
	cardID string, create *approval.Request, ok bool, by, reason string) (*approval.Request, bool, error) {
	to := approval.StatusRejected
	if ok {
		to = approval.StatusApproved
	}
	return c.cards.DecideWithNodeRun(cardID, create, to, by, reason, time.Now(),
		approvalstore.NodeRunTransition{
			WorkflowID: plan.WorkflowID, NodeID: plan.NodeID,
			From: plan.From, To: plan.RunTo, Output: plan.RunOutput,
			ErrorCode: plan.RunErrorCode, WorkflowTo: plan.WorkflowTo,
			CancelOtherRuns: plan.CancelOtherRuns,
		})
}

func (c decisionCommitter) CancelNodeCard(cardID string) (*approval.Request, bool, error) {
	return c.cards.CancelCardWithNodeRun(cardID, time.Now())
}

// taskApprovalRows adapts storage.DB to the approvals service's
// consumer-side row interface (nil storage = source unwired).
func taskApprovalRows(db *storage.DB) appapprovals.TaskApprovals {
	if db == nil {
		return nil
	}
	return approvalRowAdapter{db: db}
}

type approvalRowAdapter struct{ db *storage.DB }

func (a approvalRowAdapter) ListTaskApprovals(status string, limit int) ([]appapprovals.TaskApproval, error) {
	rows, err := a.db.ListApprovals(status, limit)
	if err != nil {
		return nil, err
	}
	out := make([]appapprovals.TaskApproval, 0, len(rows))
	for _, r := range rows {
		out = append(out, appapprovals.TaskApproval{
			ID: r.ID, TaskID: r.TaskID, WorkflowID: r.WorkflowID,
			Level: r.Level, Subject: r.Subject, Detail: r.Detail,
			Status: r.Status, DecidedBy: r.DecidedBy,
			CreatedAt: r.CreatedAt, DecidedAt: r.DecidedAt,
		})
	}
	return out, nil
}

func (a approvalRowAdapter) DecideTaskApproval(id, status, by string) (bool, error) {
	return a.db.DecideApproval(id, status, by)
}

// taskEventRows adapts storage.DB to the tasks service's
// consumer-side event interface (nil storage = unwired).
func taskEventRows(db *storage.DB) apptasks.EventStore {
	if db == nil {
		return nil
	}
	return eventRowAdapter{db: db}
}

type eventRowAdapter struct{ db *storage.DB }

func (a eventRowAdapter) ListEvents(taskID string, limit int) ([]apptasks.Event, error) {
	rows, err := a.db.ListEvents(taskID, limit)
	if err != nil {
		return nil, err
	}
	out := make([]apptasks.Event, 0, len(rows))
	for _, r := range rows {
		out = append(out, apptasks.Event{
			ID: r.ID, TaskID: r.TaskID, WorkflowID: r.WorkflowID,
			Kind: r.Kind, Type: r.Type, Detail: r.Detail, At: r.At,
			Level: r.Level, Code: r.Code, Source: r.Source,
		})
	}
	return out, nil
}

// modelProbe adapts gateway+client to envreport's consumer
// interface; nil when no provider client exists (the gateway
// is built exactly when the client is, so Probe never bypasses
// gateway accounting).
func modelProbe(llm *provider.Client, gw *gateway.Gateway) envreport.ModelProbe {
	if llm == nil || gw == nil {
		return nil
	}
	return modelProbeAdapter{llm: llm, gw: gw}
}

type modelProbeAdapter struct {
	llm *provider.Client
	gw  *gateway.Gateway
}

func (a modelProbeAdapter) Probe(ctx context.Context) map[string]any {
	return a.gw.Probe(ctx)
}

func (a modelProbeAdapter) Endpoint() (string, string) {
	cur := a.llm.Settings()
	return cur.BaseURL, cur.Model
}

// conversationStore returns the canonical conversation-history
// repository over the shared state.db handle (Phase 1), or nil
// in partial assemblies without a database (chat then keeps
// the legacy stateless behaviour). The typed-nil guard mirrors
// storeAs: a nil store must become a true nil interface.
func conversationStore(store *state.Store, core *daemon.Core) conversation.Store {
	if store != nil {
		return store.Conversations(nil)
	}
	if cs := coreStorage(core); cs != nil {
		return cs.Conversations(nil)
	}
	return nil
}
