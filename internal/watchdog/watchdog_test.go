package watchdog_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"private-agent/internal/resource"
	"private-agent/internal/watchdog"
)

func TestPatrolDetectsFaults(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	wd := watchdog.New(time.Second,
		watchdog.HTTPChecker{Name: watchdog.Model, URL: srv.URL},
		watchdog.HTTPChecker{Name: watchdog.Search, URL: "http://127.0.0.1:1/"},
		watchdog.QueueChecker(func() int { return 3 },
			func() time.Duration { return time.Hour }, 10*time.Minute),
		watchdog.ApprovalChecker(func() (time.Duration, bool) {
			return 2 * time.Hour, true
		}, time.Hour),
		watchdog.BackupChecker(func() time.Time { return time.Time{} }, 24*time.Hour),
		watchdog.FuncChecker{Name: watchdog.DSH, Fn: func(ctx context.Context) (watchdog.Status, string) {
			return watchdog.OK, ""
		}},
		watchdog.FuncChecker{Name: "panic", Fn: func(ctx context.Context) (watchdog.Status, string) {
			panic("boom")
		}},
	)
	rep := wd.RunOnce(context.Background())
	if rep.Overall != watchdog.Down {
		t.Fatalf("overall=%s", rep.Overall)
	}
	byName := map[string]watchdog.Status{}
	for _, r := range rep.Results {
		byName[r.Component] = r.Status
	}
	want := map[string]watchdog.Status{
		watchdog.Model: watchdog.Down, watchdog.Search: watchdog.Down,
		watchdog.Queue: watchdog.Down, watchdog.Approval: watchdog.Degraded,
		watchdog.Backup: watchdog.Down, watchdog.DSH: watchdog.OK,
		"panic": watchdog.Unknown,
	}
	for name, st := range want {
		if byName[name] != st {
			t.Errorf("%s=%s want %s", name, byName[name], st)
		}
	}
}

func TestDiskAndMemoryCheckers(t *testing.T) {
	gate, err := resource.NewGate(resource.DefaultThresholds(), nil)
	if err != nil {
		t.Fatal(err)
	}
	wd := watchdog.New(5*time.Second,
		watchdog.DiskChecker(t.TempDir(), resource.DefaultThresholds()),
		watchdog.MemoryChecker(gate),
		watchdog.BackupDirChecker(t.TempDir(), time.Hour),
	)
	rep := wd.RunOnce(context.Background())
	for _, r := range rep.Results {
		t.Logf("%s=%s %s", r.Component, r.Status, r.Detail)
		if r.Component == watchdog.Backup && r.Status != watchdog.Down {
			t.Fatal("empty backup dir must be down")
		}
	}
}

func TestHealGradingAndCaps(t *testing.T) {
	var actions []string
	healer := watchdog.NewHealer(func(ctx context.Context, comp string, act watchdog.Action) error {
		actions = append(actions, comp+":"+string(act))
		if comp == watchdog.MCP {
			return errors.New("restart failed")
		}
		return nil
	}, 2, 0)
	failed := 0
	healer.OnHealFailed = func(watchdog.HealOutcome) { failed++ }
	rep := watchdog.Report{Results: []watchdog.Result{
		{Component: watchdog.Search, Status: watchdog.Down},
		{Component: watchdog.MCP, Status: watchdog.Down},
		{Component: watchdog.ACP, Status: watchdog.Down},
		{Component: watchdog.Model, Status: watchdog.Down},
		{Component: watchdog.Browser, Status: watchdog.Down},
		{Component: watchdog.DSH, Status: watchdog.Down}, // never kill host
		{Component: watchdog.Queue, Status: watchdog.Degraded},
		{Component: watchdog.Memory, Status: watchdog.Degraded},
	}}
	out := healer.Heal(context.Background(), rep)
	byComp := map[string]watchdog.HealOutcome{}
	for _, o := range out {
		byComp[o.Component] = o
	}
	if byComp[watchdog.DSH].Attempted || byComp[watchdog.DSH].Action != watchdog.ActionAlertOnly {
		t.Fatalf("dsh must be alert-only: %+v", byComp[watchdog.DSH])
	}
	if byComp[watchdog.Search].Action != watchdog.ActionRetryCircuitBreak ||
		byComp[watchdog.ACP].Action != watchdog.ActionRebuildACP ||
		byComp[watchdog.Model].Action != watchdog.ActionPauseDispatch ||
		byComp[watchdog.Browser].Action != watchdog.ActionTerminateBrowser ||
		byComp[watchdog.Memory].Action != watchdog.ActionRecycleBrowser {
		t.Fatalf("grading wrong: %+v", byComp)
	}
	if failed != 1 {
		t.Fatalf("heal-failed callbacks=%d", failed)
	}
	// Cap: two more rounds; MCP attempts stop at 2 total.
	healer.Heal(context.Background(), rep)
	out = healer.Heal(context.Background(), rep)
	for _, o := range out {
		if o.Component == watchdog.MCP && o.Attempted {
			t.Fatal("attempt cap exceeded")
		}
	}
	// Disabled = alert only.
	healer2 := watchdog.NewHealer(func(ctx context.Context, c string, a watchdog.Action) error {
		t.Fatal("handler called while disabled")
		return nil
	}, 3, 0)
	healer2.SetEnabled(false)
	for _, o := range healer2.Heal(context.Background(), rep) {
		if o.Attempted {
			t.Fatal("disabled healer attempted action")
		}
	}
	// OK resets attempts.
	healer.Heal(context.Background(), watchdog.Report{Results: []watchdog.Result{
		{Component: watchdog.MCP, Status: watchdog.OK}}})
	out = healer.Heal(context.Background(), rep)
	for _, o := range out {
		if o.Component == watchdog.MCP && !o.Attempted {
			t.Fatal("attempts not reset after OK")
		}
	}
}

func TestGuardKillProtected(t *testing.T) {
	if err := watchdog.GuardKill(os.Getpid(), "chrome", nil); !errors.Is(err, watchdog.ErrProtected) {
		t.Fatal("self kill allowed")
	}
	if err := watchdog.GuardKill(1, "chrome", nil); err == nil {
		t.Fatal("pid 1 kill allowed")
	}
	for _, name := range []string{"dsh", "private-agent", "llama-server",
		"ollama", "/usr/bin/dsh-host", ""} {
		if err := watchdog.GuardKill(99999, name, nil); err == nil {
			t.Errorf("protected name %q allowed", name)
		}
	}
	if err := watchdog.GuardKill(99999, "chrome", map[int]bool{99999: true}); err == nil {
		t.Fatal("protected pid allowed")
	}
	if err := watchdog.GuardKill(99999, "chrome", nil); err != nil {
		t.Fatalf("browser kill should pass guard: %v", err)
	}
	if err := watchdog.GuardKill(99998, "mcp-server-filesystem", nil); err != nil {
		t.Fatalf("mcp kill should pass guard: %v", err)
	}
}

func TestCronParseAndNext(t *testing.T) {
	// Daily 03:30.
	c, err := watchdog.ParseCron("30 3 * * *")
	if err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 12, 27, 4, 0, 0, 0, time.UTC)
	if next := c.Next(from); next.Day() != 28 || next.Hour() != 3 || next.Minute() != 30 {
		t.Fatalf("next=%v", next)
	}
	// Every 15 min, weekdays.
	c, _ = watchdog.ParseCron("*/15 9-17 * * 1-5")
	if !c.Matches(time.Date(2026, 12, 28, 9, 15, 0, 0, time.UTC)) { // Monday
		t.Fatal("weekday match failed")
	}
	if c.Matches(time.Date(2026, 12, 27, 9, 15, 0, 0, time.UTC)) { // Sunday
		t.Fatal("sunday matched weekday expr")
	}
	// Feb 29.
	c, _ = watchdog.ParseCron("0 0 29 2 *")
	next := c.Next(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	if next.Year() != 2028 || next.Month() != 2 || next.Day() != 29 {
		t.Fatalf("leap next=%v", next)
	}
	for _, bad := range []string{"", "* * * *", "* * * * * *", "61 * * * *",
		"*/0 * * * *", "a b c d e", "5-2 * * * *", "* * 0 * *", "* * * 13 *",
		"* * * * 8", "1,,2 * * * *", "@daily"} {
		if _, err := watchdog.ParseCron(bad); err == nil {
			t.Errorf("bad cron %q accepted", bad)
		}
	}
}

func TestCronSchedulerRunDue(t *testing.T) {
	s := watchdog.NewCronScheduler()
	ran := 0
	if err := s.Add("backup-daily", "0 3 * * *", func(ctx context.Context) error {
		ran++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Add("bad", "nope", func(ctx context.Context) error { return nil }); err == nil {
		t.Fatal("bad expr accepted")
	}
	jobs := s.Jobs()
	if len(jobs) != 1 || jobs[0].Next.IsZero() {
		t.Fatalf("jobs=%+v", jobs)
	}
	// Not due yet.
	if fired := s.RunDue(context.Background(), time.Now()); len(fired) != 0 || ran != 0 {
		t.Fatal("fired before due")
	}
	// Due (simulate wake after Next): fires once, not per missed day.
	fired := s.RunDue(context.Background(), jobs[0].Next.AddDate(0, 0, 3))
	if len(fired) != 1 || ran != 1 {
		t.Fatalf("fired=%v ran=%d", fired, ran)
	}
	s.SetEnabled("backup-daily", false)
	jobs = s.Jobs()
	if fired := s.RunDue(context.Background(), jobs[0].Next.Add(time.Hour)); len(fired) != 0 {
		t.Fatal("disabled job fired")
	}
	s.Remove("backup-daily")
	if len(s.Jobs()) != 0 {
		t.Fatal("remove failed")
	}
}
