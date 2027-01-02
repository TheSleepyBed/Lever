// Command collaboration is the standalone collaboration MCP
// server binary (stdio). The same server is embedded in the agent
// binary as `agent collab-mcp`; this entry point exists for
// deployments that mount it separately.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"lever/internal/agent/daemon"
	apptasks "lever/internal/app/tasks"
	"lever/internal/infrastructure/config"
	"lever/internal/infrastructure/env"
	"lever/internal/observability/obs"
	"lever/server/mcp/collaboration"
)

func main() {
	configPath := flag.String("config", "config.toml", "config file path")
	dataFlag := flag.String("data", "", "data directory (overrides config)")
	workspaceFlag := flag.String("workspace", "", "workspace directory (overrides config)")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "collaboration:", err)
		os.Exit(1)
	}
	if err := cfg.Validate(); err != nil {
		fmt.Fprintln(os.Stderr, "collaboration: invalid config:", err)
		os.Exit(1)
	}
	dataDir := firstNonEmpty(*dataFlag, cfg.DataDir, "data")
	workspaceDir := firstNonEmpty(*workspaceFlag, cfg.WorkspaceDir, "workspace")
	// Logs go to a file: stdout is the MCP transport.
	log, err := obs.NewLogger(filepath.Join(dataDir, "collaboration.log"), 5<<20, 3)
	if err != nil {
		fmt.Fprintln(os.Stderr, "collaboration:", err)
		os.Exit(1)
	}
	core, err := daemon.OpenCore(cfg, dataDir, workspaceDir, log, obs.NewBus())
	if err != nil {
		fmt.Fprintln(os.Stderr, "collaboration:", err)
		os.Exit(1)
	}
	defer core.Close()
	ctx, stop := daemon.SignalContext()
	defer stop()
	go core.Run(ctx)
	if err := func() error {
		srv := collaboration.New(&apptasks.Service{Tasks: core.Tasks})
		srv.IdentityFile = filepath.Join(dataDir, env.AgentIdentityFile)
		srv.Browser = collaboration.NewBrowserClient(cfg.UI.Listen, dataDir)
		return srv.Serve(ctx, os.Stdin, os.Stdout)
	}(); err != nil {
		fmt.Fprintln(os.Stderr, "collaboration:", err)
		os.Exit(1)
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
