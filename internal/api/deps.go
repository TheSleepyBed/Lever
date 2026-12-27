package api

// Deps carries the integrated subsystems (integration build). Every
// field is optional: a nil subsystem makes its endpoints return a
// structured 503 instead of panicking, so partial assemblies and the
// legacy P0 tests keep working.

import (
	"context"

	"private-agent/internal/approval"
	"private-agent/internal/auth"
	"private-agent/internal/backup"
	"private-agent/internal/browser"
	"private-agent/internal/knowledge"
	"private-agent/internal/mcp"
	"private-agent/internal/memory"
	"private-agent/internal/notify"
	"private-agent/internal/resource"
	"private-agent/internal/skill"
	"private-agent/internal/storage"
	"private-agent/internal/task"
	"private-agent/internal/watchdog"
	"private-agent/internal/workflow"
)

// CapabilityToggles persists enabled flags + skill content alongside
// the registries (implemented by compose file stores).
type CapabilityToggles interface {
	SkillEnabled(id string) bool
	SetSkillEnabled(id string, on bool)
	SkillContent(id string) (string, bool)
	SetSkillContent(id, content string)
	MCPEnabled(name string) bool
	SetMCPEnabled(name string, on bool)
}

// CronJob is one scheduled job (template run or task creation).
type CronJob struct {
	ID        string         `json:"id"`
	Expr      string         `json:"expr"`
	Template  string         `json:"template,omitempty"`
	Params    map[string]any `json:"params,omitempty"`
	Objective string         `json:"objective,omitempty"`
	Role      string         `json:"role,omitempty"`
	Enabled   bool           `json:"enabled"`
	Next      string         `json:"next,omitempty"`
	LastRun   string         `json:"last_run,omitempty"`
	LastErr   string         `json:"last_err,omitempty"`
}

// CronManager is the persisted cron registry (compose).
type CronManager interface {
	List() []CronJob
	Add(job CronJob) error
	Remove(id string) bool
	SetEnabled(id string, on bool) bool
}

// Deps is the integrated subsystem set.
type Deps struct {
	Tasks     *task.Service
	Storage   *storage.DB
	Templates *workflow.TemplateStore
	Approvals *approval.Engine
	Skills    *skill.Manager
	MCP       *mcp.Manager
	Toggles   CapabilityToggles
	Browser   *browser.Manager
	Memory    *memory.Store
	Knowledge *knowledge.Store
	Backup    *backup.Manager
	Resource  *resource.Gate
	Watchdog  *watchdog.Watchdog
	Notify    *notify.Hub
	Cron      CronManager

	TwoFA     *auth.TwoFA
	Sessions  *auth.Sessions
	Confirmer *auth.Confirmer

	CoreStatus func() map[string]any
	// Environment wizard + dsh supervision (compose wires core).
	EnvReport        func(ctx context.Context) map[string]any
	EnvFix           func(ctx context.Context, id string) (string, error)
	DSHStatus        func() map[string]any
	DSHSetAutoStart  func(ctx context.Context, on bool) error
	DSHInstall       func() // background; confirm checked in handler
	DSHInstallStatus func() map[string]any
	DSHDecline       func() error
	DSHSetPath       func(ctx context.Context, path string) (string, string, error)
	SearchStatus     func() map[string]any
	Version          string
	Workspace        string
}

// WithDeps attaches integrated subsystems; returns the server.
func (s *Server) WithDeps(d *Deps) *Server {
	s.deps = d
	return s
}

func (s *Server) dep() *Deps {
	if s.deps == nil {
		return &Deps{}
	}
	return s.deps
}
