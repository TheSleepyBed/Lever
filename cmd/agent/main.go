// Command agent is the Lever daemon (Small agents. Big tasks.
// One coordinated system.): it assembles config,
// state, scheduler, provider, tools and the HTTP API/UI into a single
// binary.
//
// Usage:
//
//	lever-linux [-config config.toml] [-data dir] [-workspace dir]
//	lever-linux -version                     # print version, exit
//	lever-linux -set-password [-data dir]   # set password from console, exit
//	lever-linux export-approvals [-data dir] [-out approvals.json]
//	                                        # read-only downgrade export of
//	                                        # approval_cards to legacy JSON
//	lever-linux collab-mcp [-config ...]    # collaboration MCP server (stdio),
//	                                  # spawned by dsh via cordis.patch.yml
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"lever/internal/agent/daemon"
	appauth "lever/internal/app/auth"
	appsettings "lever/internal/app/settings"
	apptasks "lever/internal/app/tasks"
	"lever/internal/compose"
	"lever/internal/infrastructure/approvalstore"
	"lever/internal/infrastructure/config"
	"lever/internal/infrastructure/database"
	"lever/internal/infrastructure/env"
	"lever/internal/infrastructure/instancelock"
	"lever/internal/infrastructure/secrets"
	"lever/internal/infrastructure/state"
	"lever/internal/infrastructure/storage"
	"lever/internal/infrastructure/version"
	"lever/internal/model/provider"
	"lever/internal/observability/obs"
	"lever/server/mcp/collaboration"
)

func main() {
	// Last-resort crash capture: a double-clicked console window
	// closes on exit, so leave the panic + stack in lever-crash.log
	// next to the working directory instead of vanishing silently
	// (the browser then only shows Failed to fetch everywhere).
	defer func() {
		if rec := recover(); rec != nil {
			msg := fmt.Sprintf("%s panic: %v\n%s\n",
				time.Now().Format(time.RFC3339), rec, debug.Stack())
			fmt.Fprint(os.Stderr, "lever crash: ", msg)
			if f, err := os.OpenFile("lever-crash.log",
				os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
				_, _ = f.WriteString(msg)
				_ = f.Close()
			}
			os.Exit(1)
		}
	}()
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "lever:", err)
		if f, ferr := os.OpenFile("lever-crash.log",
			os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); ferr == nil {
			_, _ = fmt.Fprintf(f, "%s exit: %v\n",
				time.Now().Format(time.RFC3339), err)
			_ = f.Close()
		}
		os.Exit(1)
	}
}

func run() error {
	// Anchor relative paths (config/data/workspace/prompt/skills)
	// to the executable's directory, not the caller's cwd, so
	// double-clicking the exe is the only entry point needed.
	if exe, err := os.Executable(); err == nil {
		_ = os.Chdir(filepath.Dir(exe))
	}
	if len(os.Args) > 1 && os.Args[1] == "collab-mcp" {
		return runCollabMCP(os.Args[2:])
	}
	if len(os.Args) > 1 && os.Args[1] == "export-approvals" {
		return runExportApprovals(os.Args[2:])
	}
	configPath := flag.String("config", "config.toml", "配置文件路径（不存在则用默认值）")
	dataFlag := flag.String("data", "", "数据目录（覆盖配置）")
	workspaceFlag := flag.String("workspace", "", "工作区目录（覆盖配置）")
	setPassword := flag.Bool("set-password", false, "在控制台设置密码后退出")
	showVersion := flag.Bool("version", false, "打印版本号后退出")
	flag.Parse()
	if *showVersion {
		fmt.Println("Lever " + version.Version)
		return nil
	}

	// Soft memory limit (v3 §16.2). Respect an explicit GOMEMLIMIT env.
	if !env.IsSet(env.GoMemLimit) {
		debug.SetMemoryLimit(384 << 20) // 384MiB: zip import (20MB/50MB) + ACP lines must not GC-thrash/OOM beside the local model
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if cfg == nil {
		cfg = config.Default()
	}
	if abs, aerr := absDir(*configPath); aerr == nil {
		cfg.SourcePath = abs
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}
	dataDir := firstNonEmpty(*dataFlag, cfg.DataDir, "data")
	workspaceDir := firstNonEmpty(*workspaceFlag, cfg.WorkspaceDir, "workspace")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
		return err
	}
	if dataDir, err = absDir(dataDir); err != nil {
		return err
	}
	if workspaceDir, err = absDir(workspaceDir); err != nil {
		return err
	}

	// Single-instance lock before touching the DB or password file:
	// two daemons must never double-write SQLite (v3 §16.3).
	// Self-heal restart race: the previous instance may still be
	// shutting down (lock held, port closing) when the launcher
	// restarts us. Wait briefly instead of exiting into a dead UI;
	// a genuinely running instance still fails after the window.
	var release func()
	for deadline := time.Now().Add(15 * time.Second); ; {
		release, err = instancelock.Acquire(dataDir)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("another instance is running (or stale lock): %w", err)
		}
		fmt.Fprintln(os.Stderr, "等待旧实例退出…")
		time.Sleep(500 * time.Millisecond)
	}
	defer release()

	if *setPassword {
		return consoleSetPassword(dataDir)
	}

	// Settings unification (A1) migration: fold legacy
	// model/browser/permissions/dsh JSON stores into
	// config.toml + secrets.json once, then delete them.
	// Runs before any consumer reads settings; failure is
	// fatal rather than silently dropping user settings.
	absConfigEarly, err := absDir(*configPath)
	if err != nil {
		return err
	}
	migrator := &appsettings.Service{
		DataDir: dataDir,
		Config:  compose.SettingsConfigStore{Path: absConfigEarly},
		Secrets: secrets.New(dataDir),
	}
	if migrated, merr := migrator.MigrateLegacy(dataDir); merr != nil {
		return fmt.Errorf("migrate legacy settings: %w", merr)
	} else if len(migrated) > 0 {
		fmt.Fprintf(os.Stderr, "旧设置已迁移到 config.toml（%s），旧 JSON 文件已删除。\n",
			strings.Join(migrated, ", "))
		// Reload so migrated values drive this very startup.
		if cfg, err = config.Load(*configPath); err != nil {
			return fmt.Errorf("reload config after migration: %w", err)
		}
		cfg.SourcePath = absConfigEarly
		if err := cfg.Validate(); err != nil {
			return fmt.Errorf("invalid config after migration: %w", err)
		}
	}

	log, err := obs.NewLogger(filepath.Join(dataDir, "agent.log"), 5<<20, 3)
	if err != nil {
		return fmt.Errorf("open log: %w", err)
	}
	metrics := obs.NewMetrics()
	bus := obs.NewBus()

	// M12 step 2: one database handle for the whole daemon
	// process, shared by the state repository and the core's
	// storage repository. database.Open owns schema/migration;
	// deferred LIFO order closes core, then store (borrowing,
	// no-op), then this handle.
	handle, err := database.Open(filepath.Join(dataDir, "state.db"))
	if err != nil {
		return fmt.Errorf("open state: %w", err)
	}
	defer handle.Close()
	log.Info("state_opened", "path", filepath.Join(dataDir, "state.db"))
	store := state.New(handle, log)
	defer store.Close()

	// Crash recovery: nodes left "running" become "unknown" and need
	// human verification; they are never auto-rerun (v3 §16.3).
	if n, err := store.RecoverRunning(); err != nil {
		log.Error("recover_running_failed", "err", err.Error())
	} else if n > 0 {
		log.Warn("recovered_running_nodes", "count", n)
		fmt.Fprintf(os.Stderr, "警告：%d 个节点在上次退出时处于 running，已转为 unknown，需人工核对后处理。\n", n)
	}

	// Model settings: config.toml [model] is the single source
	// of truth; the API key resolves stored-secret-first
	// (data/secrets.json, settings-page password box),
	// OPENAI_API_KEY env as fallback.
	secretStore := secrets.New(dataDir)
	modelKey := ""
	if v, set, serr := secretStore.Get("model_api_key"); serr == nil && set {
		modelKey = v
	} else if serr != nil {
		return fmt.Errorf("load secrets: %w", serr)
	}
	if modelKey == "" {
		modelKey = env.Get(env.OpenAIAPIKey)
	}
	// dsh reads its key from the env var named by
	// dsh.api_key_env; inject the stored key so sub-agents use
	// the same credential the settings page saved.
	if modelKey != "" && cfg.DSH.APIKeyEnv != "" {
		_ = os.Setenv(cfg.DSH.APIKeyEnv, modelKey)
	}
	modelSettings := provider.Settings{
		BaseURL:          cfg.Model.BaseURL,
		Model:            cfg.Model.Name,
		APIKey:           modelKey,
		Temperature:      cfg.Model.Temperature,
		MaxInputTokens:   cfg.Model.MaxInputTokens,
		MaxOutputTokens:  cfg.Model.MaxOutputTokens,
		RequestTimeoutMs: cfg.Model.RequestTimeoutMs,
	}
	llm := provider.NewWithSettings(modelSettings, log, metrics)
	// P0 core: storage (all tables), global FIFO queue + unique
	// model lease, task state machine, dsh ACP executor. The
	// dispatch loop runs alongside the legacy workflow scheduler;
	// the cross-process lease keeps model access serial.
	absConfig, err := absDir(*configPath)
	if err != nil {
		return err
	}
	core, err := daemon.OpenCoreWithStore(cfg, dataDir, workspaceDir, log, bus,
		[]string{"collab-mcp", "-config", absConfig, "-data", dataDir, "-workspace", workspaceDir},
		storage.New(handle))
	if err != nil {
		return fmt.Errorf("open core: %w", err)
	}
	defer core.Close()
	log.Info("core_opened", "dsh_patch", core.DSHPatch, "dsh_found", core.Status()["dsh_found"])

	app, err := compose.Build(cfg, dataDir, workspaceDir, log, metrics, bus, llm, store, core)
	if err != nil {
		return fmt.Errorf("compose: %w", err)
	}
	defer app.Close()

	listen := cfg.UI.Listen
	if listen == "" {
		listen = "127.0.0.1:8787"
	}
	httpSrv := &http.Server{
		Addr:              listen,
		Handler:           app.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}

	// Bind before starting anything else and before printing
	// "已启动": a port conflict must fail fast with the real
	// error, not print success and then exit (R04-21), and must
	// not launch dsh/scheduler for a UI that cannot listen.
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", listen, err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Clear any per-task identity file a crashed predecessor
	// left behind (daemon entry only: the collab-mcp child may
	// start mid-task and must not erase the live identity).
	env.ClearAgentIdentity(dataDir, "")
	go app.Run(ctx)
	// Auto-launch DeepSeek Harness (supervisor: health check,
	// bounded crash restart, graceful stop on shutdown).
	// config dsh.auto_start / 设置页开关可关；找不到时状态页
	// 明确提示安装，不假装。collab-mcp 子进程不走这里。
	core.StartDSH(ctx)
	if st := core.DSH.Status(); st["found"] == false {
		fmt.Fprintf(os.Stderr, "提示：%s\n", st["install_hint"])
	}

	// Provider capability probe (v3 §16.2): log what is known/unknown,
	// never block startup on a model that is still loading.
	go func() {
		probeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		info := llm.Probe(probeCtx)
		log.Info("provider_probe", "info", fmt.Sprint(info))
	}()

	errCh := make(chan error, 1)
	go func() {
		log.Info("http_listen", "addr", listener.Addr().String())
		errCh <- httpSrv.Serve(listener)
	}()

	fmt.Fprintf(os.Stderr, "Lever 已启动：http://%s\n", listen)
	if !appauth.HasPassword(dataDir) {
		fmt.Fprintf(os.Stderr, "尚未设置密码：打开上面的地址，用 %s 中的一次性码完成首次设置；或运行 lever-linux / lever-windows.exe -set-password。\n",
			filepath.Join(dataDir, "setup-code.txt"))
	}

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("http server: %w", err)
		}
		return nil
	case <-ctx.Done():
		log.Info("shutdown_started")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			log.Error("http_shutdown_failed", "err", err.Error())
			_ = httpSrv.Close()
		}
		// Scheduler observes ctx cancellation; give in-flight node
		// bookkeeping a brief moment before closing the store.
		time.Sleep(200 * time.Millisecond)
		log.Info("shutdown_done")
		return nil
	}
}

// absDir resolves p to a cleaned absolute path. data/workspace
// must be absolute before they reach daemon/compose/ACP: the
// config defaults are relative ("data"/"workspace") and dsh
// rejects a relative session cwd ("Invalid params: cwd must be
// an absolute path"). Resolving here, once, keeps every
// downstream consumer (state.db, dsh profile/home, browser
// profile, collab-mcp argv) on the same absolute roots even if
// the process later changes directory.
func absDir(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("resolve %q: %w", p, err)
	}
	return filepath.Clean(abs), nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func consoleSetPassword(dataDir string) error {
	reader := bufio.NewReader(os.Stdin)
	fmt.Fprint(os.Stderr, "输入新密码（至少 8 位，输入会显示在终端上）：")
	pw1, err := reader.ReadString('\n')
	if err != nil && pw1 == "" {
		return err
	}
	fmt.Fprint(os.Stderr, "再次输入新密码：")
	pw2, err := reader.ReadString('\n')
	if err != nil && pw2 == "" {
		return err
	}
	pw1 = strings.TrimRight(pw1, "\r\n")
	pw2 = strings.TrimRight(pw2, "\r\n")
	if pw1 != pw2 {
		return errors.New("两次输入的密码不一致")
	}
	if err := appauth.SetPassword(dataDir, pw1); err != nil {
		return err
	}
	_ = appauth.RevokeAllSessionsFile(dataDir) // old sessions die with the old password
	fmt.Fprintln(os.Stderr, "密码已设置，旧会话已全部撤销。")
	return nil
}

// runCollabMCP is the collaboration MCP server mode: dsh spawns
// this process (cordis.patch.yml mount) and the main agent calls
// dispatch/wait/status/cancel/get_result/run_collaboration over
// stdio. stdout is the MCP transport; logs go to a file.
func runCollabMCP(args []string) error {
	fs := flag.NewFlagSet("collab-mcp", flag.ContinueOnError)
	configPath := fs.String("config", "config.toml", "配置文件路径")
	dataFlag := fs.String("data", "", "数据目录（覆盖配置）")
	workspaceFlag := fs.String("workspace", "", "工作区目录（覆盖配置）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}
	dataDir := firstNonEmpty(*dataFlag, cfg.DataDir, "data")
	workspaceDir := firstNonEmpty(*workspaceFlag, cfg.WorkspaceDir, "workspace")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
		return err
	}
	if dataDir, err = absDir(dataDir); err != nil {
		return err
	}
	if workspaceDir, err = absDir(workspaceDir); err != nil {
		return err
	}
	log, err := obs.NewLogger(filepath.Join(dataDir, "collaboration.log"), 5<<20, 3)
	if err != nil {
		return fmt.Errorf("open log: %w", err)
	}
	bus := obs.NewBus()
	absConfig, err := absDir(*configPath)
	if err != nil {
		return err
	}
	core, err := daemon.OpenCoreWithMount(cfg, dataDir, workspaceDir, log, bus,
		[]string{"collab-mcp", "-config", absConfig, "-data", dataDir, "-workspace", workspaceDir})
	if err != nil {
		return fmt.Errorf("open core: %w", err)
	}
	defer core.Close()
	ctx, stop := daemon.SignalContext()
	defer stop()
	go core.Run(ctx)
	srv := collaboration.New(&apptasks.Service{Tasks: core.Tasks})
	srv.IdentityFile = filepath.Join(dataDir, env.AgentIdentityFile)
	srv.Browser = collaboration.NewBrowserClient(cfg.UI.Listen, dataDir)
	return srv.Serve(ctx, os.Stdin, os.Stdout)
}

// runExportApprovals is the read-only downgrade tool: export
// approval_cards from <data>/state.db to the legacy
// approvals.json shape an old build reads. It never opens the
// database for writing and refuses to overwrite the output.
// One-way transport only — later DB decisions do not flow back
// (M12 migration doc §5.2).
func runExportApprovals(args []string) error {
	fs := flag.NewFlagSet("export-approvals", flag.ContinueOnError)
	dataFlag := fs.String("data", "data", "数据目录（state.db 所在目录）")
	outFlag := fs.String("out", "", "输出 approvals.json 路径（默认 <data>/approvals.json）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	out := *outFlag
	if out == "" {
		out = filepath.Join(*dataFlag, "approvals.json")
	}
	n, err := approvalstore.ExportLegacyJSON(filepath.Join(*dataFlag, "state.db"), out)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "已导出 %d 张审批卡到 %s（只读导出；导出后 DB 中的新决定不会回流到该文件）\n", n, out)
	return nil
}
