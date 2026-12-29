package compose

// Daemon background loops: watchdog patrol + bounded self-heal,
// notify bridge (bus -> key events), scheduled backup, cron jobs,
// resource sampling. All stop with ctx; none kills the daemon, the
// dsh host or the model process (watchdog protected list).

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"lever/internal/api"
	"lever/internal/backup"
	"lever/internal/notify"
	"lever/internal/obs"
	"lever/internal/resource"
	"lever/internal/state"
	"lever/internal/task"
	"lever/internal/watchdog"
	"lever/internal/workflow"
)

// Run starts scheduler, task dispatch, and background loops; blocks
// until ctx ends. HTTP serving is cmd/agent's job.
// safeGo runs a background loop with panic recovery + restart:
// one loop panicking must never take the HTTP daemon down with it
// (a dead daemon is what the browser reports as Failed to fetch
// on every action). Restarts are bounded by ctx and a 2s pause.
func (a *App) safeGo(ctx context.Context, name string, fn func(context.Context)) {
	go func() {
		for {
			func() {
				defer func() {
					if rec := recover(); rec != nil {
						a.log.Error("background_loop_panic", "loop", name,
							"panic", fmt.Sprint(rec), "stack", string(debug.Stack()))
						if a.bus != nil {
							a.bus.Publish(obs.Event{Type: "background_loop_panic",
								Level: "error", Code: "background_loop_panic",
								Source: "system",
								Data:   map[string]any{"loop": name, "detail": fmt.Sprint(rec)}})
						}
					}
				}()
				fn(ctx)
			}()
			if ctx.Err() != nil {
				return
			}
			// Loop returned (or panicked) while daemon lives: restart.
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
	}()
}

func (a *App) Run(ctx context.Context) {
	a.safeGo(ctx, "scheduler", a.sched.Run)
	if a.core != nil {
		a.safeGo(ctx, "core", a.core.Run)
	}
	a.safeGo(ctx, "notify", a.notifyBridge)
	a.safeGo(ctx, "resource", a.resourceLoop)
	if a.cfg.Watchdog.Enabled && a.watchdog != nil {
		a.safeGo(ctx, "watchdog", func(c context.Context) {
			a.watchdog.Run(c, time.Duration(a.cfg.Watchdog.IntervalMs)*time.Millisecond,
				a.onWatchdogReport)
		})
	}
	if a.backup != nil {
		a.safeGo(ctx, "backup", a.backupLoop)
	}
	a.safeGo(ctx, "cron", a.cronLoop)
	<-ctx.Done()
}

// ---- watchdog ----

func (a *App) buildWatchdog() {
	checkers := []watchdog.Checker{
		watchdog.FuncChecker{Name: watchdog.DSH, Fn: func(ctx context.Context) (watchdog.Status, string) {
			p := a.dshPath()
			if p == "" {
				return watchdog.Degraded, "dsh not found (llm nodes fall back to provider direct)"
			}
			return watchdog.OK, p
		}},
		watchdog.FuncChecker{Name: watchdog.Model, Fn: func(ctx context.Context) (watchdog.Status, string) {
			cur := a.llm.Settings()
			if cur.BaseURL == "" || cur.Model == "" {
				return watchdog.Degraded, "model base_url/name not configured"
			}
			return watchdog.OK, cur.Model + " @ " + cur.BaseURL
		}},
		watchdog.FuncChecker{Name: watchdog.ACP, Fn: func(ctx context.Context) (watchdog.Status, string) {
			if a.core == nil || a.core.ACP == nil {
				return watchdog.Unknown, "no core"
			}
			if a.core.ACP.Running() {
				return watchdog.OK, "acp running"
			}
			if a.core.DSH != nil {
				return watchdog.OK, "acp " + fmt.Sprint(a.core.DSH.Status()["state"])
			}
			return watchdog.OK, "acp idle"
		}},
		watchdog.FuncChecker{Name: watchdog.Search, Fn: func(ctx context.Context) (watchdog.Status, string) {
			if a.search == nil {
				return watchdog.OK, "search off"
			}
			if open, until := a.search.CircuitOpen(); open {
				return watchdog.Degraded, "circuit open until " + until.Format(time.RFC3339)
			}
			return watchdog.OK, "mode=" + a.search.Mode()
		}},
		watchdog.FuncChecker{Name: watchdog.Browser, Fn: func(ctx context.Context) (watchdog.Status, string) {
			if a.browser == nil {
				return watchdog.Unknown, "no browser manager"
			}
			st := a.browser.Status()
			if st.Running {
				return watchdog.OK, "running " + st.CurrentURL
			}
			return watchdog.OK, "idle (on-demand)"
		}},
		watchdog.DiskChecker(a.dataDir, resource.DefaultThresholds()),
		watchdog.QueueChecker(
			func() int { return a.sched.QueueDepth() },
			func() time.Duration { return 0 },
			30*time.Minute),
		watchdog.ApprovalChecker(func() (time.Duration, bool) {
			pending := a.sched.PendingApprovals()
			if len(pending) == 0 {
				return 0, false
			}
			oldest := time.Now()
			for _, p := range pending {
				if since, ok := p["since"].(time.Time); ok && since.Before(oldest) {
					oldest = since
				}
			}
			return time.Since(oldest), true
		}, 24*time.Hour),
	}
	if a.gate != nil {
		checkers = append(checkers, watchdog.MemoryChecker(a.gate))
	}
	if a.backup != nil {
		checkers = append(checkers, watchdog.BackupDirChecker(a.backup.BackupDir, 48*time.Hour))
	}
	// Model endpoint reachability (cheap GET /models, no tokens).
	if base := strings.TrimSuffix(a.llm.Settings().BaseURL, "/"); base != "" {
		checkers = append(checkers, watchdog.HTTPChecker{
			Name: "model_http", URL: base + "/models",
			Client: &http.Client{Timeout: 5 * time.Second},
		})
	}
	a.watchdog = watchdog.New(10*time.Second, checkers...)
	a.healer = watchdog.NewHealer(a.heal, 3, 5*time.Minute)
	a.healer.SetEnabled(a.cfg.Watchdog.Heal)
	a.healer.OnHealFailed = func(out watchdog.HealOutcome) {
		a.publishNotify(notify.HealFailed, "自愈失败："+out.Component, out.Err, "")
	}
}

// heal performs one bounded graded action. It never kills protected
// processes: browser recycle goes through the manager's own Stop,
// ACP rebuild closes only the ACP client (dsh host restarts lazily),
// MCP restart unregisters nothing — it drops idle procs via Close of
// that server only through manager internals is not exposed, so we
// report and let CallTool's crash-restart handle it.
func (a *App) heal(ctx context.Context, component string, action watchdog.Action) error {
	a.log.Warn("watchdog_heal", "component", component, "action", string(action))
	switch action {
	case watchdog.ActionTerminateBrowser, watchdog.ActionRecycleBrowser:
		if a.browser != nil {
			return a.browser.Stop(ctx)
		}
	case watchdog.ActionRebuildACP:
		if a.core != nil && a.core.ACP != nil {
			return a.core.ACP.Close()
		}
	case watchdog.ActionPauseDispatch:
		// Resource gate already pauses dispatch; sample fresh state.
		if a.gate != nil {
			_, _ = a.gate.Sample()
		}
		a.publishNotify(notify.ResourceDanger, "资源危险，已暂停派单", component, "")
	case watchdog.ActionRetryCircuitBreak:
		// Search circuit breaker is self-managing; nothing to force.
	case watchdog.ActionRestartMCP:
		// MCP manager restarts crashed servers on next call (bounded).
	case watchdog.ActionRecoveryCheck:
		// Recovery is startup-only (cmd/agent, before the scheduler
		// starts). Running it live would mark the node that is
		// executing right now as unknown in the store; its succeeded
		// receipt would then fail the unknown->succeeded transition,
		// downstream would still advance and create its approval, and
		// after a restart the node would resurrect as an
		// unknown_review next to that downstream approval. Alert only.
		a.log.Warn("watchdog_recovery_check_live_skipped",
			"detail", "recovery runs at startup only; not marking in-flight nodes unknown")
	}
	return nil
}

func (a *App) onWatchdogReport(rep watchdog.Report) {
	// Signature over overall + every non-OK component: an
	// unchanged patrol must not re-log, re-notify or re-publish
	// every interval (diagnostics flooding). Changes publish
	// immediately; unchanged reports publish at most every 5m
	// with suppressed_count. Healing still runs every patrol.
	var sig strings.Builder
	sig.WriteString(string(rep.Overall))
	components := make([]map[string]any, 0, len(rep.Results))
	for _, r := range rep.Results {
		components = append(components, map[string]any{
			"component": r.Component, "status": string(r.Status), "detail": r.Detail})
		if r.Status != watchdog.OK {
			sig.WriteString("|" + r.Component + "=" + string(r.Status) + ":" + r.Detail)
		}
	}
	now := rep.At
	if now.IsZero() {
		now = time.Now()
	}
	a.mu.Lock()
	a.lastWatchdog = rep
	changed := sig.String() != a.wdSig
	due := now.Sub(a.wdPublishedAt) >= 5*time.Minute
	suppressed := a.wdSuppressed
	if changed || due {
		a.wdSig = sig.String()
		a.wdPublishedAt = now
		a.wdSuppressed = 0
	} else {
		a.wdSuppressed++
	}
	a.mu.Unlock()
	if a.healer != nil {
		a.healer.Heal(context.Background(), rep)
	}
	if !changed && !due {
		return
	}
	for _, r := range rep.Results {
		if r.Status == watchdog.Down {
			a.log.Warn("watchdog_down", "component", r.Component, "detail", r.Detail)
			if changed {
				a.publishNotify(notify.CriticalFault, "组件故障："+r.Component, r.Detail, "")
			}
		} else if r.Status == watchdog.Degraded {
			a.log.Info("watchdog_degraded", "component", r.Component, "detail", r.Detail)
		}
	}
	if a.bus != nil {
		level := "info"
		switch rep.Overall {
		case watchdog.Down:
			level = "error"
		case watchdog.Degraded, watchdog.Unknown:
			level = "warn"
		}
		var bad []string
		for _, r := range rep.Results {
			if r.Status != watchdog.OK {
				bad = append(bad, r.Component+"="+string(r.Status)+" "+r.Detail)
			}
		}
		data := map[string]any{
			"overall": string(rep.Overall), "signature": sig.String(),
			"components": components,
			"message":    strings.Join(bad, "; "),
		}
		if suppressed > 0 {
			data["suppressed_count"] = suppressed
		}
		if level == "error" {
			data["error_code"] = "watchdog_down"
		}
		a.bus.Publish(obs.Event{Type: "watchdog_report", At: rep.At,
			Level: level, Code: "watchdog_" + string(rep.Overall), Source: "watchdog",
			Data: data})
	}
}

// LastWatchdog returns the most recent patrol report.
func (a *App) LastWatchdog() watchdog.Report {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastWatchdog
}

// ---- notify bridge: bus events -> key notifications only ----

func (a *App) publishNotify(t notify.EventType, title, detail, taskID string) {
	if a.notify == nil {
		return
	}
	go func() {
		_, _ = a.notify.Publish(context.Background(), notify.Event{
			Type: t, Title: title, Detail: detail, TaskID: taskID, At: time.Now(),
		})
	}()
}

func (a *App) notifyBridge(ctx context.Context) {
	if a.bus == nil {
		return
	}
	ch := a.bus.Subscribe()
	defer a.bus.Unsubscribe(ch)
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			switch ev.Type {
			case "task_completed":
				a.publishNotify(notify.TaskCompleted, "任务完成", summaryOf(ev), ev.NodeID)
			case "task_failed":
				a.publishNotify(notify.TaskFailed, "任务失败", summaryOf(ev), ev.NodeID)
			case "node_awaiting_approval":
				a.publishNotify(notify.ApprovalNeeded, "需要审批", summaryOf(ev), ev.WorkflowID)
			case "resource_gate_paused":
				a.publishNotify(notify.ResourceDanger, "资源危险，已暂停派单", summaryOf(ev), "")
			case "workflow_completed":
				a.publishNotify(notify.TaskCompleted, "工作流完成", summaryOf(ev), ev.WorkflowID)
			case "workflow_failed":
				a.publishNotify(notify.TaskFailed, "工作流失败", summaryOf(ev), ev.WorkflowID)
			}
		}
	}
}

func summaryOf(ev obs.Event) string {
	if ev.Data == nil {
		return ev.Type
	}
	if s, ok := ev.Data["summary"].(string); ok && s != "" {
		return s
	}
	if s, ok := ev.Data["reason"].(string); ok {
		return s
	}
	return ev.Type
}

// ---- resource sampling ----

func (a *App) resourceLoop(ctx context.Context) {
	if a.gate == nil {
		return
	}
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for {
		dec, err := a.gate.Sample()
		if err == nil {
			paused := !dec.AllowDispatch
			a.mu.Lock()
			changed := paused != a.resourcePause
			a.resourcePause = paused
			a.mu.Unlock()
			if changed && paused {
				a.log.Warn("resource_gate_danger", "reasons", strings.Join(dec.Reasons, "; "))
				a.publishNotify(notify.ResourceDanger, "资源危险，已暂停派单",
					strings.Join(dec.Reasons, "; "), "")
				if a.bus != nil {
					a.bus.Publish(obs.Event{Type: "resource_gate_paused", At: time.Now(),
						Level: "warn", Code: "resource_gate_paused", Source: "resource",
						Data: map[string]any{"reason": strings.Join(dec.Reasons, "; ")}})
				}
			}
			if changed && !paused {
				a.log.Info("resource_gate_recovered")
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// ---- scheduled backup ----

func (a *App) backupLoop(ctx context.Context) {
	// Check hourly; MaybeScheduled decides daily/weekly due-ness.
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		if snaps, err := a.backup.MaybeScheduled(time.Now()); err != nil {
			a.log.Warn("backup_scheduled_failed", "err", err.Error())
			a.publishNotify(notify.BackupFailed, "定时备份失败", err.Error(), "")
		} else {
			for _, s := range snaps {
				a.log.Info("backup_created", "id", s.ID, "kind", string(s.Kind), "files", len(s.Files))
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// ---- cron ----

type cronStore struct {
	mu    sync.Mutex
	path  string
	app   *App
	jobs  []api.CronJob
	sched *watchdog.CronScheduler
}

func openCronStore(dataDir string, app *App) *cronStore {
	c := &cronStore{path: filepath.Join(dataDir, "cron.json"), app: app,
		sched: watchdog.NewCronScheduler()}
	var jobs []api.CronJob
	if err := readJSONFile(c.path, &jobs); err == nil {
		c.jobs = jobs
	}
	for _, j := range c.jobs {
		c.registerLocked(j)
	}
	return c
}

func (c *cronStore) registerLocked(j api.CronJob) {
	job := j
	_ = c.sched.Add(job.ID, job.Expr, func(ctx context.Context) error {
		return c.app.runCronJob(ctx, job)
	})
	if !job.Enabled {
		c.sched.SetEnabled(job.ID, false)
	}
}

func (c *cronStore) saveLocked() error { return writeJSONFile(c.path, c.jobs) }

func (c *cronStore) List() []api.CronJob {
	c.mu.Lock()
	defer c.mu.Unlock()
	live := map[string]watchdog.Job{}
	for _, j := range c.sched.Jobs() {
		live[j.ID] = j
	}
	out := make([]api.CronJob, 0, len(c.jobs))
	for _, j := range c.jobs {
		if lj, ok := live[j.ID]; ok {
			if !lj.Next.IsZero() {
				j.Next = lj.Next.Format(time.RFC3339)
			}
			if !lj.LastRun.IsZero() {
				j.LastRun = lj.LastRun.Format(time.RFC3339)
			}
			j.LastErr = lj.LastErr
		}
		out = append(out, j)
	}
	sort.Slice(out, func(i, k int) bool { return out[i].ID < out[k].ID })
	return out
}

func (c *cronStore) Add(job api.CronJob) error {
	if _, err := watchdog.ParseCron(job.Expr); err != nil {
		return err
	}
	if job.Template == "" && strings.TrimSpace(job.Objective) == "" {
		return fmt.Errorf("cron job needs template or objective")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, old := range c.jobs {
		if old.ID == job.ID {
			c.jobs[i] = job
			c.sched.Remove(job.ID)
			c.registerLocked(job)
			return c.saveLocked()
		}
	}
	c.jobs = append(c.jobs, job)
	c.registerLocked(job)
	return c.saveLocked()
}

func (c *cronStore) Remove(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	found := false
	out := c.jobs[:0]
	for _, j := range c.jobs {
		if j.ID == id {
			found = true
			continue
		}
		out = append(out, j)
	}
	c.jobs = out
	c.sched.Remove(id)
	_ = c.saveLocked()
	return found
}

func (c *cronStore) SetEnabled(id string, on bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, j := range c.jobs {
		if j.ID == id {
			c.jobs[i].Enabled = on
			c.sched.SetEnabled(id, on)
			_ = c.saveLocked()
			return true
		}
	}
	return false
}

func (a *App) cronLoop(ctx context.Context) {
	if a.cron == nil {
		return
	}
	a.cron.sched.Run(ctx)
}

// runCronJob fires one job: template workflow or plain task.
func (a *App) runCronJob(ctx context.Context, job api.CronJob) error {
	a.log.Info("cron_fire", "id", job.ID, "template", job.Template)
	if job.Template != "" {
		tpl, ok := a.templates.Get(job.Template)
		if !ok {
			return fmt.Errorf("template %q not found", job.Template)
		}
		wfID := fmt.Sprintf("wf_cron_%s_%d", job.ID, time.Now().Unix())
		wfw, err := tpl.Instantiate(wfID, job.Params)
		if err != nil {
			return err
		}
		return a.sched.Submit(workflowToState(wfw))
	}
	if a.core == nil {
		return fmt.Errorf("core unavailable")
	}
	_, err := a.core.Tasks.Submit(task.SubmitRequest{
		Role: firstNonEmpty(job.Role, "operator"), Title: "定时任务 " + job.ID,
		Objective: job.Objective,
	})
	return err
}

// workflowToState converts a workflow.Workflow to the persisted form.
func workflowToState(w *workflow.Workflow) *state.Workflow {
	nodes := make([]state.Node, 0, len(w.Nodes))
	for _, n := range w.Nodes {
		nodes = append(nodes, state.Node{
			ID: n.ID, Type: state.NodeType(n.Type), Preset: n.Preset,
			Role: string(n.Role), Goal: n.Goal, Inputs: n.Inputs, Outputs: n.Outputs,
			Config: n.Config, Permissions: n.Permissions,
			SuccessCriteria: n.SuccessCriteria, TimeoutMs: n.TimeoutMs,
			IdempotencyKey: n.IdempotencyKey,
			SideEffect:     state.SideEffect(n.EffectiveSideEffect()),
			DependsOn:      n.DependsOn,
		})
	}
	now := time.Now().UTC()
	return &state.Workflow{ID: w.ID, Title: w.Title, Template: w.Template,
		Status: state.WorkflowStatusDraft, Nodes: nodes, CreatedAt: now, UpdatedAt: now}
}

var _ = os.Getenv
var _ = filepath.Join
var _ = backup.Daily
