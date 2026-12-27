package api

// Deps carries the integrated subsystems (integration build). Every
// field is optional: a nil subsystem makes its endpoints return a
// structured 503 instead of panicking, so partial assemblies and the
// legacy P0 tests keep working.

import (
	"context"

	"lever/internal/approval"
	"lever/internal/auth"
	"lever/internal/backup"
	"lever/internal/browser"
	"lever/internal/knowledge"
	"lever/internal/mcp"
	"lever/internal/memory"
	"lever/internal/notify"
	"lever/internal/resource"
	"lever/internal/skill"
	"lever/internal/storage"
	"lever/internal/task"
	"lever/internal/watchdog"
	"lever/internal/workflow"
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
	// OnModelSettingsChanged syncs saved model settings into the
	// dsh profile + ACP sessions (compose wires core.UpdateModel).
	OnModelSettingsChanged func(baseURL, model string) error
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
	// ChatSearch runs one smart-search query for 对话中心 and returns
	// a plain-text digest (title/url/snippet). Nil = search off.
	ChatSearch func(ctx context.Context, query string) (string, error)
	// SyncCapabilities reconciles approved+enabled Skill/MCP into
	// dsh (cordis patch MCP mounts + profile skills dir) and
	// reports {ok,note,mcp:[names],skills:[ids]}. Idempotent.
	SyncCapabilities func() map[string]any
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
