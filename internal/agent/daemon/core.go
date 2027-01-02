package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"lever/internal/agent/acp"
	"lever/internal/agent/dsh"
	"lever/internal/agent/runtime"
	"lever/internal/infrastructure/config"
	"lever/internal/infrastructure/env"
	"lever/internal/infrastructure/storage"
	"lever/internal/model/lease"
	"lever/internal/observability/obs"
	"lever/internal/task/scheduler"
	"lever/internal/task/task"
)

// Core is the assembled P0 backend shared by the daemon and the
// collaboration MCP process. Both open the same SQLite file; the
// model lease row + task claim CAS keep model access strictly
// serial across processes.
type Core struct {
	Cfg   *config.Config
	Store *storage.DB
	// ownsStore: OpenCore opened Store itself (collab process)
	// and Close releases it. When the daemon injects a Store
	// borrowing its shared database handle (one handle per
	// process, M12 step 2), the caller owns the lifetime.
	ownsStore bool
	Lease     *lease.Manager
	Tasks     *task.Service
	ACP       *acp.Client
	Executor  *scheduler.ACPExecutor
	Runtime   runtime.Runtime
	DSH       *DSHSupervisor
	DSHPatch  string
	// mu serializes hot-refresh mutations (Cfg.Model, extraMCP,
	// DSHPatch, profileErr) across SyncMCPMounts / UpdateModel /
	// Status / ExtraMCPMounts (R04-13). Lock order: mu ->
	// supervisor.mu / acp.mu; nothing takes mu while holding
	// those.
	mu         sync.Mutex
	profileErr string // last cordis.patch.yml write failure; dsh degraded while set (R04-21)
	mount      CollabMount
	extraMCP   []MCPMount
	install    *InstallState
	dshLog     *os.File
	DataDir    string
	Workspace  string
	log        obs.Logger
	closeOnce  sync.Once
	closeErr   error
}

// OpenCore wires storage, roles, lease, ACP client and the task
// service. It does not start dsh: the daemon entrypoint calls
// StartDSH (auto-launch supervisor); the collab-mcp child must
// never launch dsh itself. Run starts the dispatch loop.
func OpenCore(cfg *config.Config, dataDir, workspaceDir string, log obs.Logger, bus *obs.Bus) (*Core, error) {
	return OpenCoreWithMount(cfg, dataDir, workspaceDir, log, bus, nil)
}

// OpenCoreWithMount additionally takes the argv dsh should use to
// spawn the collaboration MCP server when it is this binary
// (e.g. ["collab-mcp", "-config", abs, "-data", abs]).
func OpenCoreWithMount(cfg *config.Config, dataDir, workspaceDir string, log obs.Logger, bus *obs.Bus, mountArgs []string) (*Core, error) {
	return openCore(cfg, dataDir, workspaceDir, log, bus, mountArgs, nil)
}

// OpenCoreWithStore is OpenCoreWithMount over a caller-owned
// storage repository: the daemon opens state.db once via
// database.Open and shares the handle between the state
// repository and storage.New(handle) injected here (M12
// step 2, one handle per process). Core.Close does not close
// an injected Store; the caller owns it. A nil Store opens a
// dedicated one via storage.Open — which delegates to the
// same database.Open — for the collab process.
func OpenCoreWithStore(cfg *config.Config, dataDir, workspaceDir string, log obs.Logger, bus *obs.Bus, mountArgs []string, store *storage.DB) (*Core, error) {
	return openCore(cfg, dataDir, workspaceDir, log, bus, mountArgs, store)
}

func openCore(cfg *config.Config, dataDir, workspaceDir string, log obs.Logger, bus *obs.Bus, mountArgs []string, store *storage.DB) (*Core, error) {
	log = obs.OrNop(log)
	// Absolutize once at the boundary: data/workspace flow into
	// the ACP session cwd (dsh rejects relative cwd with
	// "Invalid params"), the dsh profile/home, browser profile
	// and collab-mcp argv. The config defaults are relative
	// ("data"/"workspace"), so nothing downstream may assume
	// the caller already made them absolute.
	var err error
	if dataDir, err = absDir(dataDir); err != nil {
		return nil, fmt.Errorf("daemon: data_dir: %w", err)
	}
	if workspaceDir, err = absDir(workspaceDir); err != nil {
		return nil, fmt.Errorf("daemon: workspace_dir: %w", err)
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
		return nil, err
	}
	// One database.Open entry for daemon and collab alike
	// (M12): the daemon injects a Store borrowing its shared
	// handle; collab (store == nil) opens its own here via
	// storage.Open, which delegates to database.Open — same
	// version gate, migrations and durable posture either way.
	ownsStore := false
	if store == nil {
		store, err = storage.Open(filepath.Join(dataDir, "state.db"))
		if err != nil {
			return nil, fmt.Errorf("daemon: open storage: %w", err)
		}
		ownsStore = true
	}
	roles, err := task.LoadRoles(findRolesFile(dataDir))
	if err != nil {
		if ownsStore {
			store.Close()
		}
		return nil, err
	}
	lm := lease.New(store, time.Duration(cfg.Limits.LeaseTTLMs)*time.Millisecond)

	// Collaboration mount: configured command, else this binary in
	// collab-mcp mode (single-binary deployment).
	mount := CollabMount{Command: cfg.DSH.CollabCommand}
	if mount.Command == "" {
		if exe, err := os.Executable(); err == nil {
			mount.Command = exe
			mount.Args = mountArgs
			if len(mount.Args) == 0 {
				mount.Args = []string{"collab-mcp"}
			}
		}
	}
	// A process whose config seed has no model (the collab-mcp
	// child: config.toml only, no Web-UI model-settings sync)
	// must adopt the model already in the generated patch
	// instead of clobbering it with an empty one — an empty
	// patch makes the strata provider vanish on the next dsh
	// start, and ACP then rejects every dispatch with
	// "unknown model option: [\"strata\",...]".
	if cfg.Model.Name == "" {
		existing := filepath.Join(DSHProfileDir(cfg, dataDir), "cordis.patch.yml")
		if raw, rerr := os.ReadFile(existing); rerr == nil {
			if imp := ParseDSHProfileYAML(string(raw)); imp.Model != "" {
				cfg.Model.Name = imp.Model
				if imp.BaseURL != "" {
					cfg.Model.BaseURL = imp.BaseURL
				}
				log.Info("dsh_model_adopted_from_patch",
					"model", imp.Model, "base_url", imp.BaseURL)
			}
		}
	}
	patchPath, err := WriteDSHProfile(cfg, dataDir, mount)
	profileErr := ""
	if err != nil {
		// A read-only data dir must not kill the daemon, but
		// launching dsh against a missing/stale patch would
		// fake success (R04-21): record the failure, mark dsh
		// degraded below and do not launch it until a profile
		// write succeeds (settings save / capability sync).
		profileErr = err.Error()
		log.Warn("dsh_profile_write_failed", "err", err.Error())
	}

	// dsh stderr -> data/logs/dsh.log (bounded: truncate past 5MiB
	// on open). Failure to open must not kill the daemon.
	logDir := filepath.Join(dataDir, "logs")
	_ = os.MkdirAll(logDir, 0o700)
	dshLogPath := filepath.Join(logDir, "dsh.log")
	if st, err := os.Stat(dshLogPath); err == nil && st.Size() > 5<<20 {
		_ = os.Truncate(dshLogPath, 0)
	}
	dshLogFile, err := os.OpenFile(dshLogPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		log.Warn("dsh_log_open_failed", "err", err.Error())
		dshLogFile = nil
	}
	acpEnv := []string{}
	if !env.IsSet(cfg.DSH.APIKeyEnv) {
		// Keyless local endpoint: dsh requires the env var to
		// exist; a placeholder satisfies it (spike finding). The
		// placeholder is not a secret and never logged.
		acpEnv = append(acpEnv, cfg.DSH.APIKeyEnv+"=placeholder")
	}
	acpOpts := acp.Options{
		Path: cfg.DSH.Path, Profile: cfg.DSH.Profile,
		Home: DSHHome(cfg, dataDir), Dir: workspaceDir, Env: acpEnv,
		Provider: cfg.DSH.Provider, Model: cfg.Model.Name, Logger: log,
	}
	if dshLogFile != nil {
		acpOpts.Stderr = dshLogFile
	}
	client := acp.New(acpOpts)
	executor := &scheduler.ACPExecutor{
		Client: dsh.New(client, nil), WorkspaceDir: workspaceDir,
		AutoMaxLevel: cfg.Approval.AutoMaxLevel,
		// Per-task owner injection (stage-1): LEVER_TASK_ID env
		// + identity file, cleared when the task ends.
		TaskIdentity: func(taskID string) func() {
			return injectTaskIdentity(dataDir, taskID, log)
		},
		// Sub-agent stream -> durable task events for the task
		// centre live output box (coalesced upstream).
		StreamSink: func(taskID, kind, text string) {
			if len(text) > 16384 {
				text = text[:16384]
			}
			_ = store.AppendEvent(taskID, "", "agent_"+kind, text)
		},
	}
	tasks := task.NewService(store, lm, executor, roles, log, bus, task.Options{
		HeartbeatInterval: time.Duration(cfg.Limits.HeartbeatMs) * time.Millisecond,
		DefaultTimeoutMs:  cfg.Limits.TaskTimeoutMs,
		MaxQueueDepth:     cfg.Limits.MaxQueueDepth,
		AutoMaxLevel:      cfg.Approval.AutoMaxLevel,
	})
	core := &Core{
		Cfg: cfg, Store: store, ownsStore: ownsStore,
		Lease: lm, Tasks: tasks, ACP: client,
		Executor: executor, DSHPatch: patchPath, profileErr: profileErr, mount: mount,
		install: &InstallState{}, dshLog: dshLogFile,
		DataDir: dataDir, Workspace: workspaceDir, log: log,
	}
	core.DSH = NewDSHSupervisor(cfg, dataDir, client, dshLogPath, log)
	if profileErr != "" {
		core.DSH.SetProfileError(profileErr)
	}
	// Stale-catalog self-heal: ACP restarts dsh through the
	// supervisor (correct restart accounting) when the resident
	// process does not advertise the configured model.
	client.SetRestartHook(core.DSH.RestartAndWait)
	// Runtime adapter with daemon-owned hooks: neutral types in,
	// dsh profile/supervisor shapes stay inside daemon+adapter.
	adapter := dsh.New(client, nil)
	adapter.Hooks = dsh.Hooks{
		SyncMounts: func(mounts []runtime.CapabilityMount) error {
			ms := make([]MCPMount, len(mounts))
			for i, m := range mounts {
				ms[i] = MCPMount{Name: m.Name, Command: m.Command, Args: m.Args, EnvAllowlist: m.EnvAllowlist, Cwd: m.Cwd}
			}
			_, err := core.SyncMCPMounts(ms)
			return err
		},
		SkillsDir: func() string {
			return filepath.Join(DSHProfileDir(cfg, dataDir), "skills")
		},
		Import: func() runtime.ProfileImport {
			imp := ReadDSHProfileConfig(cfg.DSH.Home)
			return runtime.ProfileImport{
				Found: imp.Found, SourcePath: imp.SourcePath, Provider: imp.Provider,
				BaseURL: imp.BaseURL, Model: imp.Model, APIKeyEnv: imp.APIKeyEnv,
				ContextWindow: imp.ContextWindow, Vision: imp.Vision,
			}
		},
		Relaunch: func(ctx context.Context) {
			if core.DSH != nil {
				core.DSH.Relaunch(ctx)
			}
		},
		State: func() (string, bool) {
			if core.DSH == nil {
				return "stopped", false
			}
			st := core.DSH.Status()
			state, _ := st["state"].(string)
			found, _ := st["found"].(bool)
			return state, found
		},
	}
	core.Runtime = adapter
	executor.Client = adapter
	return core, nil
}

// injectTaskIdentity publishes the dispatched task's identity
// for the collaboration MCP: LEVER_TASK_ID/LEVER_COLLAB_DEPTH in
// this process's environment (inherited by any MCP process dsh
// (re)spawns during the task, via the profile envAllowlist) and
// the identity file the resident MCP re-reads per browser call
// (env alone cannot reach an already-running process). The
// returned cleanup restores the previous environment and clears
// the file, so consecutive sub-agents get distinct browser
// owners and the main agent between tasks keeps its own.
func injectTaskIdentity(dataDir, taskID string, log obs.Logger) func() {
	prevTask, hadTask := env.Lookup(env.LeverTaskID)
	prevDepth, hadDepth := env.Lookup(env.LeverCollabDepth)
	_ = os.Setenv(env.LeverTaskID, taskID)
	_ = os.Setenv(env.LeverCollabDepth, "1")
	if err := env.WriteAgentIdentity(dataDir, env.AgentIdentity{
		TaskID: taskID, AgentID: "sub-agent", Depth: 1,
	}); err != nil && log != nil {
		log.Warn("agent_identity_write_failed", "task", taskID, "err", err.Error(),
			"detail", "browser owner falls back to shared sub-agent identity for this task")
	}
	return func() {
		if hadTask {
			_ = os.Setenv(env.LeverTaskID, prevTask)
		} else {
			_ = os.Unsetenv(env.LeverTaskID)
		}
		if hadDepth {
			_ = os.Setenv(env.LeverCollabDepth, prevDepth)
		} else {
			_ = os.Unsetenv(env.LeverCollabDepth)
		}
		env.ClearAgentIdentity(dataDir, taskID)
	}
}

// absDir makes p absolute+clean ("" is an error: a daemon with
// no data/workspace dir cannot run, and "" as ACP cwd is exactly
// the relative-cwd bug in another shape).
func absDir(p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("empty directory path")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}

func findRolesFile(dataDir string) string {
	for _, cand := range []string{
		"configs/roles.yaml",
		filepath.Join(dataDir, "roles.yaml"),
	} {
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return ""
}

// Run recovers interrupted tasks and runs the serial dispatch
// loop until ctx ends.
func (c *Core) Run(ctx context.Context) {
	if unknown, err := c.Tasks.Recover(); err != nil {
		c.log.Warn("task_recover_failed", "err", err.Error())
	} else if unknown > 0 {
		c.log.Warn("tasks_marked_unknown", "count", unknown)
	}
	c.Tasks.Run(ctx)
}

// Close stops the ACP process and closes storage.
// StartDSH begins dsh auto-launch supervision (daemon only).
// With a failed profile write it refuses to launch (R04-21):
// dsh would run against a missing/stale patch and every
// dispatch would fail confusingly; the degraded state + error
// stay visible in Status until a profile write succeeds.
func (c *Core) StartDSH(ctx context.Context) {
	if c.DSH == nil {
		return
	}
	c.mu.Lock()
	profileErr := c.profileErr
	c.mu.Unlock()
	if profileErr != "" {
		c.log.Warn("dsh_launch_blocked_profile_error", "err", profileErr)
		c.DSH.SetProfileError(profileErr)
		return
	}
	c.DSH.Start(ctx)
}

// noteProfileResult records a profile-write outcome: failure
// degrades dsh (blocks relaunch), success clears the degraded
// state. Caller holds c.mu.
func (c *Core) noteProfileResult(patch string, err error) {
	if err != nil {
		c.profileErr = err.Error()
		if c.DSH != nil {
			c.DSH.SetProfileError(c.profileErr)
		}
		return
	}
	c.DSHPatch = patch
	if c.profileErr != "" {
		c.profileErr = ""
		if c.DSH != nil {
			c.DSH.SetProfileError("")
		}
	}
}

func (c *Core) Close() error {
	c.closeOnce.Do(func() {
		if c.DSH != nil {
			c.DSH.Stop()
		}
		if c.ACP != nil {
			_ = c.ACP.Close()
		}
		if c.dshLog != nil {
			_ = c.dshLog.Close()
		}
		if c.ownsStore && c.Store != nil {
			c.closeErr = c.Store.Close()
		}
	})
	return c.closeErr
}

// Status is the diagnostics view: queue, lease, dsh presence.
// No secrets (api key reported as set/unset only).
func (c *Core) Status() map[string]any {
	dshPath := c.DSH.DiscoveredPath()
	c.mu.Lock()
	patch, profileErr := c.DSHPatch, c.profileErr
	model, baseURL := c.Cfg.Model.Name, c.Cfg.Model.BaseURL
	c.mu.Unlock()
	return map[string]any{
		"queue":             c.Tasks.QueueSnapshot(),
		"lease":             c.Lease.Current(),
		"dsh_path":          dshPath,
		"dsh_found":         dshPath != "",
		"dsh_version_pin":   c.Cfg.DSH.Version,
		"dsh_patch":         patch,
		"dsh_profile_error": profileErr,
		"degraded":          profileErr != "",
		"acp_running":       c.ACP.Running(),
		"dsh":               c.DSH.Status(),
		"model":             model,
		"model_base_url":    baseURL,
		"api_key_set":       env.IsSet(c.Cfg.DSH.APIKeyEnv),
	}
}

// SyncMCPMounts records the approved+enabled user MCP set and
// regenerates cordis.patch.yml so the next dsh start (or a
// relaunch) mounts exactly those servers. Returns patch path.
func (c *Core) SyncMCPMounts(mounts []MCPMount) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Non-nil even when empty: SyncMCPMounts owns the exact
	// set, so an empty set must clear user mounts from the
	// patch rather than preserve them (R04-11 nil rule).
	c.extraMCP = make([]MCPMount, len(mounts))
	copy(c.extraMCP, mounts)
	patch, err := WriteDSHProfile(c.Cfg, c.DataDir, c.mount, c.extraMCP...)
	c.noteProfileResult(patch, err)
	if err != nil {
		return "", err
	}
	return patch, nil
}

// UpdateModel syncs a settings-page model change into the dsh
// profile (regenerated cordis.patch.yml) and future ACP sessions,
// so sub-agents use the local model instead of dsh's builtin
// deepseek-official default route.
//
// Rewriting the patch is not enough: dsh reads it only at
// startup, so a resident process keeps advertising the old
// model catalog and ACP rejects the new model with "unknown
// model option". On an actual change with dsh running and the
// model lease idle, relaunch dsh (async; settings save must not
// block on it). Unchanged saves (temperature, test-connection)
// never restart. While a task holds the lease the restart is
// deferred — the ACP stale-catalog self-heal restarts dsh on
// the next dispatch instead of killing the running task.
func (c *Core) UpdateModel(baseURL, model, apiKey string) error {
	// R04-12: the UI-saved key must reach dsh via its env var,
	// otherwise cloud endpoints 401 in sub-agents only.
	if apiKey != "" && c.Cfg.DSH.APIKeyEnv != "" {
		_ = os.Setenv(c.Cfg.DSH.APIKeyEnv, apiKey)
	}
	c.mu.Lock()
	changed := c.Cfg.Model.BaseURL != baseURL || c.Cfg.Model.Name != model
	c.Cfg.Model.BaseURL = baseURL
	c.Cfg.Model.Name = model
	c.ACP.SetModel(c.Cfg.DSH.Provider, model)
	// extraMCP nil (no capability sync yet) preserves the user
	// mounts already in the patch; non-nil is the exact set.
	patch, err := WriteDSHProfile(c.Cfg, c.DataDir, c.mount, c.extraMCP...)
	c.noteProfileResult(patch, err)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	if !changed || c.DSH == nil {
		return nil
	}
	if state, _ := c.DSH.Status()["state"].(string); state != DSHRunning {
		c.log.Info("dsh_model_change_pending_next_start", "model", model, "dsh_state", state)
		return nil
	}
	if c.Lease != nil && c.Lease.Current().Holder != "" {
		c.log.Info("dsh_model_change_restart_deferred_lease_busy", "model", model)
		return nil
	}
	c.log.Info("dsh_model_change_restarting", "model", model)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := c.DSH.RestartAndWait(ctx); err != nil {
			c.log.Warn("dsh_model_change_restart_failed", "err", err.Error())
		}
	}()
	return nil
}

// ExtraMCPMounts returns the currently synced user MCP names.
func (c *Core) ExtraMCPMounts() []MCPMount {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]MCPMount(nil), c.extraMCP...)
}
