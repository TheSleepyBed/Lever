// Package patrol is the Observability module's background
// patrol service (moved out of the composition root unchanged):
// watchdog patrol + bounded self-heal, the notify bridge
// (bus -> key events), resource sampling and the scheduled-backup
// loop. Aggregation is by injected providers (ADR-0010), so this
// package depends on no business module; the composition root
// supplies raw state and owns start/stop lifecycle. All loops
// stop with ctx; none kills the daemon, the dsh host or the
// model process (watchdog protected list).
package patrol

import (
	"context"
	"fmt"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"lever/internal/infrastructure/backup"
	"lever/internal/infrastructure/errcode"
	"lever/internal/infrastructure/resource"
	"lever/internal/observability/notify"
	"lever/internal/observability/obs"
	"lever/internal/observability/watchdog"
)

// Deps carries the injected state providers. Providers return
// raw state only; every patrol/heal/notify decision stays in
// this package, exactly as it ran in the composition root.
type Deps struct {
	Log         obs.Logger
	Bus         *obs.Bus
	Notify      *notify.Hub
	Gate        *resource.Gate
	Backup      *backup.Manager
	DataDir     string
	HealEnabled bool

	DSHPath       func() string
	ModelSettings func() (baseURL, model string)
	ACPState      func() (hasCore, running, hasDSH bool, dshState any)
	SearchState   func() (present, circuitOpen bool, until time.Time, mode string)
	BrowserState  func() (present, running bool, currentURL string)
	StopBrowser   func(ctx context.Context) error // nil = no browser manager
	// BrowserRecycleBlock reports why an automatic browser
	// recycle must be skipped right now (active session /
	// handoff / pending browser approval), "" = safe. Nil =
	// no browser manager. The heal path also checks the
	// general PendingApprovals queue before recycling.
	BrowserRecycleBlock func() string
	CloseACP            func() error // nil/absent core = no-op
	QueueDepth          func() int
	PendingApprovals    func() []map[string]any
	// LogGateSampleError is the throttled resource-sample failure
	// log, shared with the dispatch gate in the composition root.
	LogGateSampleError func(err error)
}

// Service is the patrol state (last report, publish suppression,
// resource-pause edge) plus the watchdog/healer it builds.
type Service struct {
	deps     Deps
	watchdog *watchdog.Watchdog
	healer   *watchdog.Healer

	mu            sync.Mutex
	lastWatchdog  watchdog.Report
	wdSig         string // last published watchdog signature
	wdPublishedAt time.Time
	wdSuppressed  int
	resourcePause bool
}

// New builds the patrol service over injected providers.
func New(deps Deps) *Service { return &Service{deps: deps} }

func (s *Service) logGateSampleError(err error) {
	if s.deps.LogGateSampleError != nil {
		s.deps.LogGateSampleError(err)
		return
	}
	if s.deps.Log != nil {
		s.deps.Log.Warn("resource_gate_sample_failed", "err", err.Error())
	}
}

// SafeGo runs a background loop with panic recovery + restart:
// one loop panicking must never take the HTTP daemon down with it
// (a dead daemon is what the browser reports as Failed to fetch
// on every action). Restarts are bounded by ctx and a 2s pause.
func (s *Service) SafeGo(ctx context.Context, name string, fn func(context.Context)) {
	go func() {
		for {
			func() {
				defer func() {
					if rec := recover(); rec != nil {
						s.deps.Log.Error("background_loop_panic", "loop", name,
							"panic", fmt.Sprint(rec), "stack", string(debug.Stack()))
						if s.deps.Bus != nil {
							s.deps.Bus.Publish(obs.Event{Type: "background_loop_panic",
								Level: "error", Code: errcode.BackgroundLoopPanic,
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

// ---- watchdog ----

func (s *Service) BuildWatchdog() *watchdog.Watchdog {
	checkers := []watchdog.Checker{
		watchdog.FuncChecker{Name: watchdog.DSH, Fn: func(ctx context.Context) (watchdog.Status, string) {
			p := s.deps.DSHPath()
			if p == "" {
				return watchdog.Degraded, "dsh not found (llm nodes fall back to provider direct)"
			}
			return watchdog.OK, p
		}},
		watchdog.FuncChecker{Name: watchdog.Model, Fn: func(ctx context.Context) (watchdog.Status, string) {
			baseURL, model := s.deps.ModelSettings()
			if baseURL == "" || model == "" {
				return watchdog.Degraded, "model base_url/name not configured"
			}
			return watchdog.OK, model + " @ " + baseURL
		}},
		watchdog.FuncChecker{Name: watchdog.ACP, Fn: func(ctx context.Context) (watchdog.Status, string) {
			hasCore, running, hasDSH, dshState := s.deps.ACPState()
			if !hasCore {
				return watchdog.Unknown, "no core"
			}
			if running {
				return watchdog.OK, "acp running"
			}
			if hasDSH {
				return watchdog.OK, "acp " + fmt.Sprint(dshState)
			}
			return watchdog.OK, "acp idle"
		}},
		watchdog.FuncChecker{Name: watchdog.Search, Fn: func(ctx context.Context) (watchdog.Status, string) {
			present, open, until, mode := s.deps.SearchState()
			if !present {
				return watchdog.OK, "search off"
			}
			if open {
				return watchdog.Degraded, "circuit open until " + until.Format(time.RFC3339)
			}
			return watchdog.OK, "mode=" + mode
		}},
		watchdog.FuncChecker{Name: watchdog.Browser, Fn: func(ctx context.Context) (watchdog.Status, string) {
			present, running, currentURL := s.deps.BrowserState()
			if !present {
				return watchdog.Unknown, "no browser manager"
			}
			if running {
				return watchdog.OK, "running " + currentURL
			}
			return watchdog.OK, "idle (on-demand)"
		}},
		watchdog.DiskChecker(s.deps.DataDir, resource.DefaultThresholds()),
		watchdog.QueueChecker(
			s.deps.QueueDepth,
			func() time.Duration { return 0 },
			30*time.Minute),
		watchdog.ApprovalChecker(func() (time.Duration, bool) {
			pending := s.deps.PendingApprovals()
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
	if s.deps.Gate != nil {
		checkers = append(checkers, watchdog.MemoryChecker(s.deps.Gate))
	}
	if s.deps.Backup != nil {
		checkers = append(checkers, watchdog.BackupDirChecker(s.deps.Backup.BackupDir, 48*time.Hour))
	}
	// Model endpoint reachability (cheap GET /models, no tokens).
	baseURL, _ := s.deps.ModelSettings()
	if base := strings.TrimSuffix(baseURL, "/"); base != "" {
		checkers = append(checkers, watchdog.HTTPChecker{
			Name: "model_http", URL: base + "/models",
			Client: &http.Client{Timeout: 5 * time.Second},
		})
	}
	s.watchdog = watchdog.New(10*time.Second, checkers...)
	s.healer = watchdog.NewHealer(s.Heal, 3, 5*time.Minute)
	s.healer.SetEnabled(s.deps.HealEnabled)
	s.healer.OnHealFailed = func(out watchdog.HealOutcome) {
		s.PublishNotify(notify.HealFailed, "自愈失败："+out.Component, out.Err, "")
	}
	return s.watchdog
}

// RunWatchdog runs the patrol loop until ctx ends (the
// composition root decides enablement and interval).
func (s *Service) RunWatchdog(ctx context.Context, interval time.Duration) {
	s.watchdog.Run(ctx, interval, s.onWatchdogReport)
}

// heal performs one bounded graded action. It never kills protected
// processes: browser recycle goes through the manager's own Stop,
// ACP rebuild closes only the ACP client (dsh host restarts lazily),
// MCP restart unregisters nothing — it drops idle procs via Close of
// that server only through manager internals is not exposed, so we
// report and let CallTool's crash-restart handle it.
func (s *Service) Heal(ctx context.Context, component string, action watchdog.Action) error {
	s.deps.Log.Warn("watchdog_heal", "component", component, "action", string(action))
	switch action {
	case watchdog.ActionTerminateBrowser, watchdog.ActionRecycleBrowser:
		// Automatic reclamation must never kill a browser that
		// is in use: an active session, a handoff the user is
		// in the middle of, or a pending approval (browser or
		// general queue) all skip the recycle, with the reason
		// recorded. The next patrol re-evaluates.
		if s.deps.BrowserRecycleBlock != nil {
			if reason := s.deps.BrowserRecycleBlock(); reason != "" {
				s.deps.Log.Warn("watchdog_heal_skipped", "component", component,
					"action", string(action), "reason", reason)
				return nil
			}
		}
		if s.deps.PendingApprovals != nil {
			if n := len(s.deps.PendingApprovals()); n > 0 {
				s.deps.Log.Warn("watchdog_heal_skipped", "component", component,
					"action", string(action),
					"reason", fmt.Sprintf("%d approval(s) pending in the general queue", n))
				return nil
			}
		}
		if s.deps.StopBrowser != nil {
			return s.deps.StopBrowser(ctx)
		}
	case watchdog.ActionRebuildACP:
		if s.deps.CloseACP != nil {
			return s.deps.CloseACP()
		}
	case watchdog.ActionPauseDispatch:
		// Resource gate already pauses dispatch; sample fresh state.
		if s.deps.Gate != nil {
			if _, err := s.deps.Gate.Sample(); err != nil {
				s.logGateSampleError(err)
			}
		}
		s.PublishNotify(notify.ResourceDanger, "资源危险，已暂停派单", component, "")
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
		s.deps.Log.Warn("watchdog_recovery_check_live_skipped",
			"detail", "recovery runs at startup only; not marking in-flight nodes unknown")
	}
	return nil
}

func (s *Service) onWatchdogReport(rep watchdog.Report) {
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
	s.mu.Lock()
	s.lastWatchdog = rep
	changed := sig.String() != s.wdSig
	due := now.Sub(s.wdPublishedAt) >= 5*time.Minute
	suppressed := s.wdSuppressed
	if changed || due {
		s.wdSig = sig.String()
		s.wdPublishedAt = now
		s.wdSuppressed = 0
	} else {
		s.wdSuppressed++
	}
	s.mu.Unlock()
	if s.healer != nil {
		s.healer.Heal(context.Background(), rep)
	}
	if !changed && !due {
		return
	}
	for _, r := range rep.Results {
		if r.Status == watchdog.Down {
			s.deps.Log.Warn("watchdog_down", "component", r.Component, "detail", r.Detail)
			if changed {
				s.PublishNotify(notify.CriticalFault, "组件故障："+r.Component, r.Detail, "")
			}
		} else if r.Status == watchdog.Degraded {
			s.deps.Log.Info("watchdog_degraded", "component", r.Component, "detail", r.Detail)
		}
	}
	if s.deps.Bus != nil {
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
			data["error_code"] = errcode.WatchdogDown
		}
		s.deps.Bus.Publish(obs.Event{Type: "watchdog_report", At: rep.At,
			Level: level, Code: "watchdog_" + string(rep.Overall), Source: "watchdog",
			Data: data})
	}
}

// LastWatchdog returns the most recent patrol report.
func (s *Service) LastWatchdog() watchdog.Report {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastWatchdog
}

// ---- notify bridge: bus events -> key notifications only ----

func (s *Service) PublishNotify(t notify.EventType, title, detail, taskID string) {
	if s.deps.Notify == nil {
		return
	}
	go func() {
		_, _ = s.deps.Notify.Publish(context.Background(), notify.Event{
			Type: t, Title: title, Detail: detail, TaskID: taskID, At: time.Now(),
		})
	}()
}

func (s *Service) NotifyBridge(ctx context.Context) {
	if s.deps.Bus == nil {
		return
	}
	ch := s.deps.Bus.Subscribe()
	defer s.deps.Bus.Unsubscribe(ch)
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
				s.PublishNotify(notify.TaskCompleted, "任务完成", summaryOf(ev), ev.NodeID)
			case "task_failed":
				s.PublishNotify(notify.TaskFailed, "任务失败", summaryOf(ev), ev.NodeID)
			case "node_awaiting_approval":
				s.PublishNotify(notify.ApprovalNeeded, "需要审批", summaryOf(ev), ev.WorkflowID)
			case "resource_gate_paused":
				s.PublishNotify(notify.ResourceDanger, "资源危险，已暂停派单", summaryOf(ev), "")
			case "workflow_completed":
				s.PublishNotify(notify.TaskCompleted, "工作流完成", summaryOf(ev), ev.WorkflowID)
			case "workflow_failed":
				s.PublishNotify(notify.TaskFailed, "工作流失败", summaryOf(ev), ev.WorkflowID)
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

func (s *Service) ResourceLoop(ctx context.Context) {
	if s.deps.Gate == nil {
		return
	}
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for {
		dec, err := s.deps.Gate.Sample()
		if err != nil {
			// Keep the last known pause state; log throttled
			// instead of silently sampling into the void (P2-3).
			s.deps.LogGateSampleError(err)
		}
		if err == nil {
			paused := !dec.AllowDispatch
			s.mu.Lock()
			changed := paused != s.resourcePause
			s.resourcePause = paused
			s.mu.Unlock()
			if changed && paused {
				s.deps.Log.Warn("resource_gate_danger", "reasons", strings.Join(dec.Reasons, "; "))
				s.PublishNotify(notify.ResourceDanger, "资源危险，已暂停派单",
					strings.Join(dec.Reasons, "; "), "")
				if s.deps.Bus != nil {
					s.deps.Bus.Publish(obs.Event{Type: "resource_gate_paused", At: time.Now(),
						Level: "warn", Code: errcode.ResourceGatePaused, Source: "resource",
						Data: map[string]any{"reason": strings.Join(dec.Reasons, "; ")}})
				}
			}
			if changed && !paused {
				s.deps.Log.Info("resource_gate_recovered")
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

func (s *Service) BackupLoop(ctx context.Context) {
	// Check hourly; MaybeScheduled decides daily/weekly due-ness.
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		if snaps, err := s.deps.Backup.MaybeScheduled(time.Now()); err != nil {
			s.deps.Log.Warn("backup_scheduled_failed", "err", err.Error())
			s.PublishNotify(notify.BackupFailed, "定时备份失败", err.Error(), "")
		} else {
			for _, snap := range snaps {
				s.deps.Log.Info("backup_created", "id", snap.ID, "kind", string(snap.Kind), "files", len(snap.Files))
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
