package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"lever/internal/acp"
	"lever/internal/config"
	"lever/internal/lease"
	"lever/internal/obs"
	"lever/internal/scheduler"
	"lever/internal/storage"
	"lever/internal/task"
)

// Core is the assembled P0 backend shared by the daemon and the
// collaboration MCP process. Both open the same SQLite file; the
// model lease row + task claim CAS keep model access strictly
// serial across processes.
type Core struct {
	Cfg       *config.Config
	Store     *storage.DB
	Lease     *lease.Manager
	Tasks     *task.Service
	ACP       *acp.Client
	Executor  *scheduler.ACPExecutor
	DSH       *DSHSupervisor
	DSHPatch  string
	mount     CollabMount
	extraMCP  []MCPMount
	install   *InstallState
	dshLog    *os.File
	DataDir   string
	Workspace string
	log       obs.Logger
	closeOnce sync.Once
	closeErr  error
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
	// Same file the legacy state store uses: migrations upgrade it
	// in place, old workflows/events survive.
	store, err := storage.Open(filepath.Join(dataDir, "state.db"))
	if err != nil {
		return nil, fmt.Errorf("daemon: open storage: %w", err)
	}
	roles, err := task.LoadRoles(findRolesFile(dataDir))
	if err != nil {
		store.Close()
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
	if err != nil {
		// A read-only data dir must not kill the daemon; tasks
		// will surface dsh errors structurally.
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
	env := []string{}
	if os.Getenv(cfg.DSH.APIKeyEnv) == "" {
		// Keyless local endpoint: dsh requires the env var to
		// exist; a placeholder satisfies it (spike finding). The
		// placeholder is not a secret and never logged.
		env = append(env, cfg.DSH.APIKeyEnv+"=placeholder")
	}
	acpOpts := acp.Options{
		Path: cfg.DSH.Path, Profile: cfg.DSH.Profile,
		Home: DSHHome(cfg, dataDir), Dir: workspaceDir, Env: env,
		Provider: cfg.DSH.Provider, Model: cfg.Model.Name, Logger: log,
	}
	if dshLogFile != nil {
		acpOpts.Stderr = dshLogFile
	}
	client := acp.New(acpOpts)
	executor := &scheduler.ACPExecutor{
		Client: client, WorkspaceDir: workspaceDir,
		AutoMaxLevel: cfg.Approval.AutoMaxLevel,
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
		Cfg: cfg, Store: store, Lease: lm, Tasks: tasks, ACP: client,
		Executor: executor, DSHPatch: patchPath, mount: mount,
		install: &InstallState{}, dshLog: dshLogFile,
		DataDir: dataDir, Workspace: workspaceDir, log: log,
	}
	core.DSH = NewDSHSupervisor(cfg, dataDir, client, dshLogPath, log)
	// Stale-catalog self-heal: ACP restarts dsh through the
	// supervisor (correct restart accounting) when the resident
	// process does not advertise the configured model.
	client.SetRestartHook(core.DSH.RestartAndWait)
	return core, nil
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
func (c *Core) StartDSH(ctx context.Context) {
	if c.DSH != nil {
		c.DSH.Start(ctx)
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
		if c.Store != nil {
			c.closeErr = c.Store.Close()
		}
	})
	return c.closeErr
}

// Status is the diagnostics view: queue, lease, dsh presence.
// No secrets (api key reported as set/unset only).
func (c *Core) Status() map[string]any {
	dshPath := c.DSH.DiscoveredPath()
	return map[string]any{
		"queue":           c.Tasks.QueueSnapshot(),
		"lease":           c.Lease.Current(),
		"dsh_path":        dshPath,
		"dsh_found":       dshPath != "",
		"dsh_version_pin": c.Cfg.DSH.Version,
		"dsh_patch":       c.DSHPatch,
		"acp_running":     c.ACP.Running(),
		"dsh":             c.DSH.Status(),
		"model":           c.Cfg.Model.Name,
		"model_base_url":  c.Cfg.Model.BaseURL,
		"api_key_set":     os.Getenv(c.Cfg.DSH.APIKeyEnv) != "",
	}
}

// SyncMCPMounts records the approved+enabled user MCP set and
// regenerates cordis.patch.yml so the next dsh start (or a
// relaunch) mounts exactly those servers. Returns patch path.
func (c *Core) SyncMCPMounts(mounts []MCPMount) (string, error) {
	c.extraMCP = append([]MCPMount(nil), mounts...)
	patch, err := WriteDSHProfile(c.Cfg, c.DataDir, c.mount, c.extraMCP...)
	if err != nil {
		return "", err
	}
	c.DSHPatch = patch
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
func (c *Core) UpdateModel(baseURL, model string) error {
	changed := c.Cfg.Model.BaseURL != baseURL || c.Cfg.Model.Name != model
	c.Cfg.Model.BaseURL = baseURL
	c.Cfg.Model.Name = model
	c.ACP.SetModel(c.Cfg.DSH.Provider, model)
	patch, err := WriteDSHProfile(c.Cfg, c.DataDir, c.mount, c.extraMCP...)
	if err != nil {
		return err
	}
	c.DSHPatch = patch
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
	return append([]MCPMount(nil), c.extraMCP...)
}
