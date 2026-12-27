package watchdog

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// CronExpr is a simple 5-field cron expression:
// minute hour day-of-month month day-of-week.
// Fields support *, */n, a, a-b, a-b/n and comma lists. Day-of-week
// 0 and 7 are Sunday. No names, no seconds, no @daily aliases —
// deliberately small for a small-model tool.
type CronExpr struct {
	raw     string
	minute  map[int]bool
	hour    map[int]bool
	dom     map[int]bool
	month   map[int]bool
	dow     map[int]bool
	domStar bool
	dowStar bool
}

func ParseCron(expr string) (*CronExpr, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return nil, fmt.Errorf("watchdog: cron needs 5 fields, got %d", len(fields))
	}
	c := &CronExpr{raw: expr, domStar: fields[2] == "*", dowStar: fields[4] == "*"}
	var err error
	if c.minute, err = parseField(fields[0], 0, 59); err != nil {
		return nil, fmt.Errorf("watchdog: minute: %w", err)
	}
	if c.hour, err = parseField(fields[1], 0, 23); err != nil {
		return nil, fmt.Errorf("watchdog: hour: %w", err)
	}
	if c.dom, err = parseField(fields[2], 1, 31); err != nil {
		return nil, fmt.Errorf("watchdog: day-of-month: %w", err)
	}
	if c.month, err = parseField(fields[3], 1, 12); err != nil {
		return nil, fmt.Errorf("watchdog: month: %w", err)
	}
	if c.dow, err = parseField(fields[4], 0, 7); err != nil {
		return nil, fmt.Errorf("watchdog: day-of-week: %w", err)
	}
	if c.dow[7] {
		c.dow[0] = true
		delete(c.dow, 7)
	}
	return c, nil
}

func parseField(field string, lo, hi int) (map[int]bool, error) {
	out := map[int]bool{}
	for _, part := range strings.Split(field, ",") {
		if part == "" {
			return nil, errors.New("empty list element")
		}
		base, step := part, 1
		if i := strings.Index(part, "/"); i >= 0 {
			base = part[:i]
			n, err := strconv.Atoi(part[i+1:])
			if err != nil || n <= 0 {
				return nil, fmt.Errorf("bad step %q", part)
			}
			step = n
		}
		var start, end int
		switch {
		case base == "*":
			start, end = lo, hi
		case strings.Contains(base, "-"):
			bits := strings.SplitN(base, "-", 2)
			var err error
			if start, err = strconv.Atoi(bits[0]); err != nil {
				return nil, fmt.Errorf("bad range %q", part)
			}
			if end, err = strconv.Atoi(bits[1]); err != nil {
				return nil, fmt.Errorf("bad range %q", part)
			}
		default:
			n, err := strconv.Atoi(base)
			if err != nil {
				return nil, fmt.Errorf("bad value %q", part)
			}
			start, end = n, n
			if strings.Contains(part, "/") {
				end = hi // "2/5" means from 2 to max step 5
			}
		}
		if start < lo || end > hi || start > end {
			return nil, fmt.Errorf("value out of range [%d,%d]: %q", lo, hi, part)
		}
		for v := start; v <= end; v += step {
			out[v] = true
		}
	}
	if len(out) == 0 {
		return nil, errors.New("field matches nothing")
	}
	return out, nil
}

func (c *CronExpr) String() string { return c.raw }

// Matches reports whether t (truncated to the minute) matches.
// Standard cron DOM/DOW rule: if both are restricted, either matches.
func (c *CronExpr) Matches(t time.Time) bool {
	if !c.minute[t.Minute()] || !c.hour[t.Hour()] || !c.month[int(t.Month())] {
		return false
	}
	domOK := c.dom[t.Day()]
	dowOK := c.dow[int(t.Weekday())]
	switch {
	case c.domStar && c.dowStar:
		return true
	case c.domStar:
		return dowOK
	case c.dowStar:
		return domOK
	default:
		return domOK || dowOK
	}
}

// Next returns the first matching minute strictly after from,
// searching up to 5 years (covers Feb 29). Zero if none.
func (c *CronExpr) Next(from time.Time) time.Time {
	t := from.Truncate(time.Minute).Add(time.Minute)
	limit := from.AddDate(5, 0, 1)
	for t.Before(limit) {
		if c.Matches(t) {
			return t
		}
		t = t.Add(time.Minute)
	}
	return time.Time{}
}

// Job is one scheduled task.
type Job struct {
	ID      string
	Expr    *CronExpr
	Fn      func(ctx context.Context) error
	Enabled bool
	Next    time.Time
	LastRun time.Time
	LastErr string
	running bool
}

// CronScheduler runs jobs on cron expressions. A job never overlaps
// itself; a missed minute (daemon asleep) fires once on wake, not
// once per missed minute.
type CronScheduler struct {
	mu   sync.Mutex
	jobs map[string]*Job
	now  func() time.Time
}

func NewCronScheduler() *CronScheduler {
	return &CronScheduler{jobs: map[string]*Job{}, now: time.Now}
}

// Add registers (or replaces) a job.
func (s *CronScheduler) Add(id, expr string, fn func(ctx context.Context) error) error {
	if id == "" || fn == nil {
		return errors.New("watchdog: job needs id and func")
	}
	parsed, err := ParseCron(expr)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobs[id] = &Job{ID: id, Expr: parsed, Fn: fn, Enabled: true,
		Next: parsed.Next(s.now())}
	return nil
}

func (s *CronScheduler) Remove(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.jobs, id)
}

func (s *CronScheduler) SetEnabled(id string, on bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, ok := s.jobs[id]
	if !ok {
		return false
	}
	job.Enabled = on
	if on {
		job.Next = job.Expr.Next(s.now())
	}
	return true
}

// Jobs returns a snapshot sorted by ID.
func (s *CronScheduler) Jobs() []Job {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Job, 0, len(s.jobs))
	for _, j := range s.jobs {
		out = append(out, *j)
	}
	sort.Slice(out, func(i, k int) bool { return out[i].ID < out[k].ID })
	return out
}

// RunDue fires every enabled job whose Next <= now, synchronously in
// ID order, and returns the IDs fired. Testable without sleeping.
func (s *CronScheduler) RunDue(ctx context.Context, now time.Time) []string {
	s.mu.Lock()
	var due []*Job
	for _, j := range s.jobs {
		if j.Enabled && !j.running && !j.Next.IsZero() && !j.Next.After(now) {
			j.running = true
			due = append(due, j)
		}
	}
	s.mu.Unlock()
	sort.Slice(due, func(i, k int) bool { return due[i].ID < due[k].ID })
	var fired []string
	for _, j := range due {
		err := func() (err error) {
			defer func() {
				if rec := recover(); rec != nil {
					err = fmt.Errorf("job panic: %v", rec)
				}
			}()
			return j.Fn(ctx)
		}()
		s.mu.Lock()
		j.running = false
		j.LastRun = now
		j.Next = j.Expr.Next(now)
		if err != nil {
			j.LastErr = err.Error()
		} else {
			j.LastErr = ""
		}
		s.mu.Unlock()
		fired = append(fired, j.ID)
	}
	return fired
}

// Run ticks every 20s until ctx ends.
func (s *CronScheduler) Run(ctx context.Context) {
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			s.RunDue(ctx, now)
		}
	}
}
