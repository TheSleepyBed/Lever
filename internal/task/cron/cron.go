// Package cron is the Task module's scheduled-job registry and
// firing logic (moved out of the composition root unchanged):
// persisted cron jobs that instantiate a template workflow or
// submit a plain task. The job type lives here (migration M1:
// it used to be the API layer's CronJob DTO, which forced this
// domain package to import the API layer); the API keeps a type
// alias, so the cron.json and HTTP shapes are unchanged.
// Workflow/task submission is injected by the composition root,
// which owns start/stop lifecycle.
package cron

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"lever/internal/infrastructure/registrystore"
	"lever/internal/kernel"
	"lever/internal/observability/obs"
	"lever/internal/observability/watchdog"
	"lever/internal/task/task"
	"lever/internal/workflow/workflow"
)

// Job is one scheduled job (template run or task creation).
// The JSON shape is the persisted cron.json shape and the HTTP
// cron DTO shape; both are unchanged by the M1 move.
type Job struct {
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

// Deps carries the injected submission paths. A nil SubmitTask
// means the agent core is unavailable, as before the move.
type Deps struct {
	Log            obs.Logger
	Templates      *workflow.TemplateStore
	SubmitWorkflow func(*workflow.WorkflowRun) error
	SubmitTask     func(task.SubmitRequest) error
}

type Store struct {
	mu    sync.Mutex
	path  string
	deps  Deps
	jobs  []Job
	sched *watchdog.CronScheduler
}

// Open loads (or starts) the persisted cron registry in dataDir.
func Open(dataDir string, deps Deps) *Store {
	c := &Store{path: filepath.Join(dataDir, "cron.json"), deps: deps,
		sched: watchdog.NewCronScheduler()}
	var jobs []Job
	if err := registrystore.ReadJSONFileLog(c.path, &jobs, deps.Log); err == nil {
		c.jobs = jobs
	}
	for _, j := range c.jobs {
		c.registerLocked(j)
	}
	return c
}

func (c *Store) registerLocked(j Job) {
	job := j
	_ = c.sched.Add(job.ID, job.Expr, func(ctx context.Context) error {
		return c.runJob(ctx, job)
	})
	if !job.Enabled {
		c.sched.SetEnabled(job.ID, false)
	}
}

func (c *Store) saveLocked() error { return registrystore.WriteJSONFile(c.path, c.jobs) }

func (c *Store) List() []Job {
	c.mu.Lock()
	defer c.mu.Unlock()
	live := map[string]watchdog.Job{}
	for _, j := range c.sched.Jobs() {
		live[j.ID] = j
	}
	out := make([]Job, 0, len(c.jobs))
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

func (c *Store) Add(job Job) error {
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

func (c *Store) Remove(id string) bool {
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

func (c *Store) SetEnabled(id string, on bool) bool {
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

// Run drives the cron scheduler until ctx ends. A nil Store is
// a no-op, as the composition root's cron loop was.
func (c *Store) Run(ctx context.Context) {
	if c == nil {
		return
	}
	c.sched.Run(ctx)
}

// WorkflowID builds a unique workflow ID for one cron firing.
// The random suffix matters: second-resolution timestamps collided
// when the same job fired twice within a second (or a manual run
// raced the schedule), and the duplicate ID then fought over one
// scheduler runtime (P2-8).
func WorkflowID(jobID string) string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("wf_cron_%s_%d", jobID, time.Now().UnixNano())
	}
	return fmt.Sprintf("wf_cron_%s_%d_%s", jobID, time.Now().Unix(), hex.EncodeToString(b[:]))
}

// runJob fires one job: template workflow or plain task.
func (c *Store) runJob(ctx context.Context, job Job) error {
	c.deps.Log.Info("cron_fire", "id", job.ID, "template", job.Template)
	if job.Template != "" {
		tpl, ok := c.deps.Templates.Get(job.Template)
		if !ok {
			return fmt.Errorf("template %q not found", job.Template)
		}
		wfID := WorkflowID(job.ID)
		wfw, err := tpl.Instantiate(wfID, job.Params)
		if err != nil {
			return err
		}
		return c.deps.SubmitWorkflow(workflowToRun(wfw))
	}
	if c.deps.SubmitTask == nil {
		return fmt.Errorf("core unavailable")
	}
	return c.deps.SubmitTask(task.SubmitRequest{
		Role: firstNonEmpty(job.Role, "operator"), Title: "定时任务 " + job.ID,
		Objective: job.Objective,
	})
}

// workflowToRun converts a workflow.Workflow definition to the
// persisted runtime form, filling effective side effects.
func workflowToRun(w *workflow.Workflow) *workflow.WorkflowRun {
	nodes := make([]workflow.Node, 0, len(w.Nodes))
	for _, n := range w.Nodes {
		n.SideEffect = n.EffectiveSideEffect()
		nodes = append(nodes, n)
	}
	now := time.Now().UTC()
	return &workflow.WorkflowRun{ID: w.ID, Title: w.Title, Template: w.Template,
		Status: kernel.WorkflowStatusDraft, Nodes: nodes, CreatedAt: now, UpdatedAt: now}
}

// firstNonEmpty returns the first non-blank value (cron role
// fallback; the node handlers keep their own copy in the Workflow
// module).
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
