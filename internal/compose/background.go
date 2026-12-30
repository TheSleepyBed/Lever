package compose

// Background lifecycle glue only: the patrol/notify/resource/
// backup loops live in observability/patrol and the cron firing
// logic in task/cron. Run starts every loop under patrol's
// panic-recovering SafeGo and blocks until ctx ends; HTTP
// serving is cmd/agent's job.

import (
	"context"
	"time"
)

// Run starts scheduler, task dispatch, and background loops;
// blocks until ctx ends.
func (a *App) Run(ctx context.Context) {
	a.patrol.SafeGo(ctx, "scheduler", a.sched.Run)
	if a.core != nil {
		a.patrol.SafeGo(ctx, "core", a.core.Run)
	}
	a.patrol.SafeGo(ctx, "notify", a.patrol.NotifyBridge)
	a.patrol.SafeGo(ctx, "resource", a.patrol.ResourceLoop)
	if a.cfg.Watchdog.Enabled && a.watchdog != nil {
		a.patrol.SafeGo(ctx, "watchdog", func(c context.Context) {
			a.patrol.RunWatchdog(c,
				time.Duration(a.cfg.Watchdog.IntervalMs)*time.Millisecond)
		})
	}
	if a.backup != nil {
		a.patrol.SafeGo(ctx, "backup", a.patrol.BackupLoop)
	}
	a.patrol.SafeGo(ctx, "cron", a.cron.Run)
	<-ctx.Done()
}
