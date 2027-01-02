// Package watchdog implements P5-05/06: periodic health checks over
// dsh, the model API, ACP, MCP, search, browser, disk, memory, queue,
// approval timeouts and backups, plus graded self-healing.
//
// Self-healing is deliberately bounded:
//   - It never kills the Go daemon, the dsh host, or the model
//     process. A protected list (names + PIDs, always including this
//     process) is enforced in GuardKill, the only kill gate.
//   - Each component maps to one graded action (retry/circuit-break,
//     restart MCP, rebuild ACP, pause on model/disk/memory pressure,
//     terminate a stuck browser, recovery check on state mismatch).
//   - Attempts are capped with cooldown; beyond that it only alerts.
//   - Heal can be disabled entirely (alert-only rollback).
package watchdog

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"lever/internal/infrastructure/resource"
)

// Component names (stable identifiers for checks, heal actions, UI).
const (
	DSH      = "dsh"
	Model    = "model"
	ACP      = "acp"
	MCP      = "mcp"
	Search   = "search"
	Browser  = "browser"
	Disk     = "disk"
	Memory   = "memory"
	Queue    = "queue"
	Approval = "approval"
	Backup   = "backup"
	State    = "state"
)

// Status of one component.
type Status string

const (
	OK       Status = "ok"
	Degraded Status = "degraded"
	Down     Status = "down"
	Unknown  Status = "unknown"
)

// Result is one check outcome.
type Result struct {
	Component string        `json:"component"`
	Status    Status        `json:"status"`
	Detail    string        `json:"detail,omitempty"`
	Latency   time.Duration `json:"latency_ns"`
	At        time.Time     `json:"at"`
}

// Checker probes one component. Implementations must honour ctx.
type Checker interface {
	Component() string
	Check(ctx context.Context) Result
}

// FuncChecker adapts a function.
type FuncChecker struct {
	Name string
	Fn   func(ctx context.Context) (Status, string)
}

func (f FuncChecker) Component() string { return f.Name }
func (f FuncChecker) Check(ctx context.Context) Result {
	st, detail := f.Fn(ctx)
	return Result{Component: f.Name, Status: st, Detail: detail}
}

// HTTPChecker probes an HTTP endpoint (model /models, dsh health,
// SearXNG, browser debug port...). Any 2xx/3xx is OK; 5xx is Down;
// transport error is Down; timeout is Degraded-then-Down by caller
// policy — here timeout reports Down with detail.
type HTTPChecker struct {
	Name   string
	URL    string
	Client *http.Client
}

func (h HTTPChecker) Component() string { return h.Name }
func (h HTTPChecker) Check(ctx context.Context) Result {
	client := h.Client
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.URL, nil)
	if err != nil {
		return Result{Component: h.Name, Status: Unknown, Detail: "bad url"}
	}
	resp, err := client.Do(req)
	if err != nil {
		return Result{Component: h.Name, Status: Down, Detail: "unreachable"}
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode < 400:
		return Result{Component: h.Name, Status: OK}
	case resp.StatusCode < 500:
		return Result{Component: h.Name, Status: Degraded,
			Detail: fmt.Sprintf("http %d", resp.StatusCode)}
	default:
		return Result{Component: h.Name, Status: Down,
			Detail: fmt.Sprintf("http %d", resp.StatusCode)}
	}
}

// DiskChecker uses resource metrics for a path.
func DiskChecker(path string, thresholds resource.Thresholds) Checker {
	return FuncChecker{Name: Disk, Fn: func(ctx context.Context) (Status, string) {
		m, err := resource.Collect(path)
		if err != nil || m.DiskTotalBytes <= 0 {
			return Unknown, "disk metrics unavailable"
		}
		// Evaluate disk alone: blank memory fields to unknown.
		m.TotalBytes, m.AvailableBytes = -1, -1
		m.CommitLimitBytes, m.CommitUsedBytes, m.ProcessRSSBytes = -1, -1, -1
		d := resource.Evaluate(m, thresholds)
		// Memory pressure is expected beside a local model that
		// occupies most of RAM; the resource gate already pauses
		// dispatch. Report Degraded (warn), not Down (error), so
		// diagnostics do not spam watchdog_down every patrol.
		if d.Level == resource.Danger || d.Level == resource.Warning {
			return Degraded, strings.Join(d.Reasons, "; ")
		}
		return OK, ""
	}}
}

// MemoryChecker reports the memory tier only. The resource
// gate decision mixes disk reasons in (disk has its own
// DiskChecker + pause_dispatch); letting a chronically tight
// disk mark memory degraded armed a browser recycle every
// cooldown on machines whose memory was fine (2027-01-02
// Gemini run: disk 7.7% free kept memory permanently degraded
// and watchdog recycled the live session mid-task).
// Only memory Danger is Down (the healer's recycle trigger);
// memory Warning is Degraded/alert-only — beside a local model
// that occupies most of RAM, warning-level available memory is
// the normal state, not a reason to kill the browser.
func MemoryChecker(gate *resource.Gate) Checker {
	return FuncChecker{Name: Memory, Fn: func(ctx context.Context) (Status, string) {
		d, err := gate.Sample()
		if err != nil {
			return Unknown, err.Error()
		}
		return classifyMemoryDecision(d)
	}}
}

// classifyMemoryDecision is the pure core: disk reasons never
// count toward memory, and the tier is recomputed from the
// remaining reasons' severity markers rather than trusting the
// mixed gate level (a disk-danger + memory-warning sample is
// memory Warning, not Danger).
func classifyMemoryDecision(d resource.Decision) (Status, string) {
	var mem []string
	danger := false
	for _, r := range d.Reasons {
		if strings.HasPrefix(r, "disk free") {
			continue
		}
		mem = append(mem, r)
		if strings.Contains(r, "danger") && !strings.Contains(r, "reference only") {
			danger = true
		}
	}
	if len(mem) == 0 {
		return OK, ""
	}
	if danger {
		return Down, strings.Join(mem, "; ")
	}
	return Degraded, strings.Join(mem, "; ")
}

// QueueChecker flags a stuck queue: depth > 0 and the oldest queued
// item older than maxAge. depth/oldest are supplied by the scheduler.
func QueueChecker(depth func() int, oldestAge func() time.Duration, maxAge time.Duration) Checker {
	return FuncChecker{Name: Queue, Fn: func(ctx context.Context) (Status, string) {
		d := depth()
		if d == 0 {
			return OK, ""
		}
		if oldestAge() > maxAge {
			return Down, fmt.Sprintf("queue stuck: depth=%d oldest=%s", d, oldestAge())
		}
		return Degraded, fmt.Sprintf("queue depth=%d", d)
	}}
}

// ApprovalChecker flags approvals waiting longer than maxWait.
func ApprovalChecker(oldestWait func() (time.Duration, bool), maxWait time.Duration) Checker {
	return FuncChecker{Name: Approval, Fn: func(ctx context.Context) (Status, string) {
		wait, pending := oldestWait()
		if !pending {
			return OK, ""
		}
		if wait > maxWait {
			return Degraded, fmt.Sprintf("approval waiting %s", wait)
		}
		return OK, ""
	}}
}

// BackupChecker flags a stale last-backup time (zero = never).
func BackupChecker(lastBackup func() time.Time, maxAge time.Duration) Checker {
	return FuncChecker{Name: Backup, Fn: func(ctx context.Context) (Status, string) {
		last := lastBackup()
		if last.IsZero() {
			return Down, "no backup yet"
		}
		if time.Since(last) > maxAge {
			return Degraded, fmt.Sprintf("last backup %s ago", time.Since(last).Round(time.Minute))
		}
		return OK, ""
	}}
}

// BackupDirChecker is BackupChecker over the newest snapshot dir mtime.
func BackupDirChecker(dir string, maxAge time.Duration) Checker {
	return BackupChecker(func() time.Time {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return time.Time{}
		}
		var newest time.Time
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".tmp-") {
				continue
			}
			if info, err := e.Info(); err == nil && info.ModTime().After(newest) {
				newest = info.ModTime()
			}
			// manifest mtime is the snapshot completion time
			if info, err := os.Stat(filepath.Join(dir, e.Name(), "manifest.json")); err == nil &&
				info.ModTime().After(newest) {
				newest = info.ModTime()
			}
		}
		return newest
	}, maxAge)
}

// Report is one patrol round.
type Report struct {
	At      time.Time `json:"at"`
	Results []Result  `json:"results"`
	Overall Status    `json:"overall"`
}

// Watchdog runs checkers serially (resource budget: no parallel
// probing storm) with a per-check timeout.
type Watchdog struct {
	checkers []Checker
	timeout  time.Duration
	mu       sync.Mutex
	last     Report
}

func New(timeout time.Duration, checkers ...Checker) *Watchdog {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return &Watchdog{checkers: checkers, timeout: timeout}
}

func (w *Watchdog) Add(c Checker) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.checkers = append(w.checkers, c)
}

// RunOnce executes one patrol round.
func (w *Watchdog) RunOnce(ctx context.Context) Report {
	w.mu.Lock()
	checkers := append([]Checker(nil), w.checkers...)
	w.mu.Unlock()
	rep := Report{At: time.Now().UTC(), Overall: OK}
	for _, c := range checkers {
		start := time.Now()
		cctx, cancel := context.WithTimeout(ctx, w.timeout)
		res := func() (r Result) {
			defer func() {
				if rec := recover(); rec != nil {
					r = Result{Component: c.Component(), Status: Unknown,
						Detail: fmt.Sprintf("checker panic: %v", rec)}
				}
			}()
			return c.Check(cctx)
		}()
		cancel()
		if res.Component == "" {
			res.Component = c.Component()
		}
		res.Latency = time.Since(start)
		res.At = rep.At
		rep.Results = append(rep.Results, res)
		rep.Overall = worse(rep.Overall, res.Status)
	}
	w.mu.Lock()
	w.last = rep
	w.mu.Unlock()
	return rep
}

func worse(a, b Status) Status {
	rank := map[Status]int{OK: 0, Unknown: 1, Degraded: 2, Down: 3}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

// Last returns the most recent report.
func (w *Watchdog) Last() Report {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.last
}

// Run patrols on an interval until ctx ends, invoking onReport each
// round (heal + notify wiring lives there).
func (w *Watchdog) Run(ctx context.Context, interval time.Duration, onReport func(Report)) {
	if interval <= 0 {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		rep := w.RunOnce(ctx)
		if onReport != nil {
			onReport(rep)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// --- self-healing ---

// Action is a graded heal step.
type Action string

const (
	ActionNone              Action = "none"
	ActionAlertOnly         Action = "alert_only"
	ActionRetryCircuitBreak Action = "retry_circuit_break" // search
	ActionRestartMCP        Action = "restart_mcp"         // mcp
	ActionRebuildACP        Action = "rebuild_acp"         // acp
	ActionPauseDispatch     Action = "pause_dispatch"      // model/disk/memory
	ActionRecycleBrowser    Action = "recycle_browser"     // memory pressure
	ActionTerminateBrowser  Action = "terminate_browser"   // stuck browser
	ActionRecoveryCheck     Action = "recovery_check"      // state mismatch
)

// ActionFor maps a failed component to its graded action.
func ActionFor(component string) Action {
	switch component {
	case Search:
		return ActionRetryCircuitBreak
	case MCP:
		return ActionRestartMCP
	case ACP:
		return ActionRebuildACP
	case Model, Disk:
		return ActionPauseDispatch
	case Memory:
		return ActionRecycleBrowser
	case Browser:
		return ActionTerminateBrowser
	case State:
		return ActionRecoveryCheck
	case DSH:
		// dsh host is never killed/restarted by self-heal: alert.
		return ActionAlertOnly
	default: // queue, approval, backup, unknown
		return ActionAlertOnly
	}
}

// HealHandler performs an action for a component. Handlers that kill
// a process must pass through GuardKill first.
type HealHandler func(ctx context.Context, component string, action Action) error

// HealOutcome records one heal decision.
type HealOutcome struct {
	Component string    `json:"component"`
	Action    Action    `json:"action"`
	Attempted bool      `json:"attempted"`
	Err       string    `json:"err,omitempty"`
	At        time.Time `json:"at"`
}

// Healer applies graded actions with per-component attempt caps and
// cooldown. Beyond the cap, or when disabled, it alerts only.
type Healer struct {
	mu          sync.Mutex
	enabled     bool
	handler     HealHandler
	maxAttempts int
	cooldown    time.Duration
	attempts    map[string]int
	lastTry     map[string]time.Time
	now         func() time.Time
	// OnHealFailed is called when an attempted action errors or the
	// cap is exhausted (wire to notify.HealFailed).
	OnHealFailed func(HealOutcome)
}

func NewHealer(handler HealHandler, maxAttempts int, cooldown time.Duration) *Healer {
	if maxAttempts <= 0 {
		maxAttempts = 3
	}
	if cooldown < 0 {
		cooldown = 0
	}
	return &Healer{enabled: true, handler: handler,
		maxAttempts: maxAttempts, cooldown: cooldown,
		attempts: map[string]int{}, lastTry: map[string]time.Time{},
		now: time.Now}
}

// SetEnabled(false) is the alert-only rollback.
func (h *Healer) SetEnabled(on bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.enabled = on
}

// Heal processes one report: Down components get their graded action,
// Degraded components alert only (memory included: only memory
// Danger, reported Down, recycles the browser). OK components
// reset their attempt counters.
func (h *Healer) Heal(ctx context.Context, rep Report) []HealOutcome {
	var outcomes []HealOutcome
	for _, res := range rep.Results {
		if res.Status == OK {
			h.mu.Lock()
			delete(h.attempts, res.Component)
			h.mu.Unlock()
			continue
		}
		action := ActionFor(res.Component)
		if res.Status == Degraded {
			action = ActionAlertOnly
		}
		if res.Status == Unknown {
			action = ActionAlertOnly
		}
		out := HealOutcome{Component: res.Component, Action: action,
			At: h.now().UTC()}
		h.mu.Lock()
		enabled := h.enabled
		attempts := h.attempts[res.Component]
		last := h.lastTry[res.Component]
		h.mu.Unlock()
		switch {
		case action == ActionAlertOnly || action == ActionNone:
			// alert only
		case !enabled:
			out.Action = ActionAlertOnly
		case attempts >= h.maxAttempts:
			out.Action = ActionAlertOnly
			out.Err = "heal attempt cap exhausted"
			h.notifyFailed(out)
		case h.cooldown > 0 && !last.IsZero() && h.now().Sub(last) < h.cooldown:
			out.Err = "heal cooldown"
		case h.handler == nil:
			out.Err = "no heal handler"
			h.notifyFailed(out)
		default:
			h.mu.Lock()
			h.attempts[res.Component]++
			h.lastTry[res.Component] = h.now()
			h.mu.Unlock()
			out.Attempted = true
			if err := h.handler(ctx, res.Component, action); err != nil {
				out.Err = err.Error()
				h.notifyFailed(out)
			}
		}
		outcomes = append(outcomes, out)
	}
	return outcomes
}

func (h *Healer) notifyFailed(out HealOutcome) {
	if h.OnHealFailed != nil {
		h.OnHealFailed(out)
	}
}

// --- protected list: never kill host / model / Go ---

var ErrProtected = errors.New("watchdog: protected process, kill refused")

// DefaultProtectedNames are substrings matched case-insensitively
// against a process name. The dsh host and model runtimes are here;
// the browser and MCP/ACP children deliberately are not.
var DefaultProtectedNames = []string{
	"lever", "lever-linux", "lever-windows", "private-agent", "agent.exe", "dsh", "deepseek",
	"llama", "ollama", "vllm", "strata", "model",
}

// GuardKill is the only gate a kill must pass. It refuses: this
// process, its parent, PID <= 1, any explicitly protected PID, and
// any name matching the protected list. When in doubt (empty name),
// it refuses.
func GuardKill(pid int, name string, protectedPIDs map[int]bool) error {
	if pid <= 1 {
		return fmt.Errorf("%w: pid %d", ErrProtected, pid)
	}
	if pid == os.Getpid() || pid == os.Getppid() {
		return fmt.Errorf("%w: self/parent pid %d", ErrProtected, pid)
	}
	if protectedPIDs[pid] {
		return fmt.Errorf("%w: pid %d in protected list", ErrProtected, pid)
	}
	base := strings.ToLower(filepath.Base(strings.TrimSpace(name)))
	if base == "" || base == "." {
		return fmt.Errorf("%w: unknown process name", ErrProtected)
	}
	for _, p := range DefaultProtectedNames {
		if strings.Contains(base, p) {
			return fmt.Errorf("%w: %s matches %q", ErrProtected, base, p)
		}
	}
	return nil
}
