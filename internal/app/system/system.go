// Package system is the application layer for the system
// operations surface: backups, cron jobs, resource/watchdog
// status and the /api/system aggregation (migration M7/M8). The
// api handlers decode and write only. Any subsystem may be nil
// in partial assemblies; the Has* checks preserve the handlers'
// original availability order.
package system

import (
	"runtime"
	"strings"

	"lever/internal/app/convert"
	"lever/internal/infrastructure/backup"
	"lever/internal/infrastructure/errcode"
	"lever/internal/infrastructure/resource"
	"lever/internal/observability/watchdog"
	"lever/internal/task/cron"
)

// CronJob is one scheduled job (template run or task creation);
// the type lives in the Task module (task/cron.Job, migration M1).
type CronJob = cron.Job

// CronManager is the persisted cron registry (compose).
type CronManager interface {
	List() []CronJob
	Add(job CronJob) error
	Remove(id string) bool
	SetEnabled(id string, on bool) bool
}

// Service is the system-operations use-case set.
type Service struct {
	Backup   *backup.Manager
	Cron     CronManager
	Resource *resource.Gate
	Watchdog *watchdog.Watchdog

	Version   string
	Workspace string
	// CoreStatus / SearchStatus are compose hooks into the daemon
	// core and the search backend; nil = not reported.
	CoreStatus   func() map[string]any
	SearchStatus func() map[string]any
	// ConfigSummary is the redacted config view for /api/system
	// facts; nil = no config section.
	ConfigSummary func() map[string]any
}

// Error carries the exact HTTP status, error code and message
// the handlers always returned.
type Error struct {
	Status int
	Code   string
	Msg    string
}

func (e *Error) Error() string { return e.Msg }

func (s *Service) HasBackup() bool { return s.Backup != nil }
func (s *Service) HasCron() bool   { return s.Cron != nil }

// SnapshotBeforeChange takes a pre-change backup snapshot in the
// background (capability changes); a no-op without a backup
// manager.
func (s *Service) SnapshotBeforeChange() {
	if s.Backup != nil {
		go func() { _, _ = s.Backup.Snapshot(backup.PreChange) }()
	}
}

// ---------- backup ----------

// ListBackups is the backup page payload (newest first).
func (s *Service) ListBackups() (map[string]any, *Error) {
	list, err := s.Backup.List()
	if err != nil {
		return nil, &Error{500, errcode.BackupFailed, err.Error()}
	}
	if list == nil {
		list = []backup.Manifest{}
	}
	var last any
	if len(list) > 0 { // newest first
		last = list[0]
	}
	return map[string]any{
		"backups": list, "snapshots": list,
		"count": len(list), "last_snapshot": last,
	}, nil
}

// CreateBackup snapshots now; the kind string is normalized the
// way the handler always did (unknown kinds become manual,
// empty/extensions-snapshot become pre-change).
func (s *Service) CreateBackup(kindRaw string) (map[string]any, *Error) {
	kind := backup.Kind(kindRaw)
	switch kind {
	case backup.Daily, backup.Weekly, backup.PreChange, backup.Manual:
	case "extensions-snapshot", "":
		kind = backup.PreChange
	default:
		kind = backup.Manual
	}
	man, err := s.Backup.Snapshot(kind)
	if err != nil {
		return nil, &Error{500, errcode.BackupFailed, err.Error()}
	}
	return map[string]any{"ok": true, "backup": man}, nil
}

// GetBackup verifies one snapshot.
func (s *Service) GetBackup(id string) (map[string]any, *Error) {
	man, err := s.Backup.Verify(id)
	if err != nil {
		return nil, &Error{400, errcode.BackupVerifyFailed, err.Error()}
	}
	return map[string]any{"backup": man, "verified": true}, nil
}

// RestoreRequest is the restore body (id may come from the path).
type RestoreRequest struct {
	ID           string `json:"id"`
	Confirm      bool   `json:"confirm"`
	ConfirmToken string `json:"confirm_token"`
}

// RestoreBackup restores one snapshot. verifyToken (may be nil)
// checks a secondary-confirm token; revokeSessions runs after a
// successful restore so restored state keeps no old sessions.
func (s *Service) RestoreBackup(pathID string, body RestoreRequest,
	verifyToken func(token, id string) error, revokeSessions func()) (map[string]any, *Error) {
	id := pathID
	if id == "" {
		id = body.ID
	}
	if id == "" {
		return nil, &Error{400, errcode.BadRequest, "缺少备份 id"}
	}
	if !body.Confirm && body.ConfirmToken == "" {
		return nil, &Error{400, errcode.ConfirmRequired,
			"恢复是危险操作：传 confirm=true（或二次确认令牌）；恢复前会自动快照当前状态"}
	}
	if body.ConfirmToken != "" && verifyToken != nil {
		if err := verifyToken(body.ConfirmToken, id); err != nil {
			return nil, &Error{403, errcode.BadConfirmToken, err.Error()}
		}
	}
	man, err := s.Backup.Restore(id)
	if err == nil && revokeSessions != nil {
		revokeSessions()
	}
	if err != nil {
		return nil, &Error{500, errcode.RestoreFailed, err.Error()}
	}
	return map[string]any{
		"ok": true, "backup": man, "restart_required": true,
		"note": "已恢复（恢复前状态已自动快照）；数据库类文件需重启服务后完全生效",
	}, nil
}

// ---------- cron ----------

// ListCron is the cron page payload.
func (s *Service) ListCron() map[string]any {
	return map[string]any{"cron": s.Cron.List(), "jobs": s.Cron.List()}
}

// AddCron registers one job, generating its id when absent.
func (s *Service) AddCron(job CronJob) (map[string]any, *Error) {
	if job.ID == "" {
		job.ID = convert.NewID("cron_")
	}
	if err := s.Cron.Add(job); err != nil {
		return nil, &Error{400, errcode.CronFailed, err.Error()}
	}
	return map[string]any{"ok": true, "job": job}, nil
}

// DeleteCron removes one job.
func (s *Service) DeleteCron(id string) *Error {
	if !s.Cron.Remove(id) {
		return &Error{404, errcode.NotFound, "定时任务不存在"}
	}
	return nil
}

// ToggleCron enables/disables one job.
func (s *Service) ToggleCron(id string, enabled bool) *Error {
	if !s.Cron.SetEnabled(id, enabled) {
		return &Error{404, errcode.NotFound, "定时任务不存在"}
	}
	return nil
}

// ---------- system aggregation ----------

// Facts are the server-side facts only the api layer knows
// (queue, approvals, model DTO, browser status, config summary,
// metrics snapshot); System merges them with the subsystem
// status this service owns.
type Facts struct {
	LeaseStr         string
	Lease            any
	QueueDepth       int
	PendingApprovals int
	Model            any
	Browser          any
	Config           any // nil = omit
	MetricsSnapshot  map[string]any
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// RSSMB extracts process RSS in MiB from a metrics snapshot.
func RSSMB(snap map[string]any) float64 {
	switch v := snap["process_rss_bytes"].(type) {
	case int64:
		return float64(v) / (1 << 20)
	case float64:
		return v / (1 << 20)
	case int:
		return float64(v) / (1 << 20)
	}
	return 0
}

// System is the /api/system payload.
func (s *Service) System(f Facts) map[string]any {
	out := map[string]any{
		"version": firstNonEmpty(s.Version, "dev"),
		"os":      runtime.GOOS + "/" + runtime.GOARCH,
		"lease":   f.LeaseStr, "lease_detail": f.Lease,
		"queue_depth": f.QueueDepth, "pending_approvals": f.PendingApprovals,
		"model": f.Model, "search": nil, "browser": f.Browser,
		"workspace": s.Workspace,
	}
	if s.SearchStatus != nil {
		out["search"] = s.SearchStatus()
	}
	if s.CoreStatus != nil {
		out["core"] = s.CoreStatus()
	}
	if s.Resource != nil {
		dec := s.Resource.Last()
		out["resource"] = map[string]any{
			"level": dec.Level.String(), "allow_dispatch": dec.AllowDispatch,
			"reasons": dec.Reasons, "metrics": dec.Metrics,
		}
	}
	if s.Watchdog != nil {
		out["watchdog"] = s.Watchdog.Last()
	}
	if f.Config != nil {
		out["config"] = f.Config
	}
	if f.MetricsSnapshot != nil {
		out["rss_mb"] = RSSMB(f.MetricsSnapshot)
		out["uptime_s"] = f.MetricsSnapshot["uptime_s"]
	}
	return out
}

// DiagnosticsExtra fills the system summary into a diagnostics
// payload, reporting whether any subsystem is wired (the
// original gate for including system-summary.json at all).
func (s *Service) DiagnosticsExtra(extra map[string]any) bool {
	if s.Backup == nil && s.Watchdog == nil && s.Resource == nil && s.Cron == nil {
		return false
	}
	if s.Watchdog != nil {
		extra["watchdog"] = s.Watchdog.Last()
	}
	if s.Resource != nil {
		dec := s.Resource.Last()
		extra["resource"] = map[string]any{"level": dec.Level.String(),
			"allow_dispatch": dec.AllowDispatch, "reasons": dec.Reasons}
	}
	if s.Backup != nil {
		if list, err := s.Backup.List(); err == nil {
			extra["backups"] = list
		}
	}
	if s.Cron != nil {
		extra["cron"] = s.Cron.List()
	}
	return true
}
