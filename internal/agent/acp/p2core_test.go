package acp

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// blockingStdin simulates a full pipe whose reader (dsh) never
// reads: Write blocks until release is closed (the kill).
type blockingStdin struct {
	started   chan struct{}
	release   chan struct{}
	startOnce sync.Once
}

func newBlockingStdin() *blockingStdin {
	return &blockingStdin{started: make(chan struct{}), release: make(chan struct{})}
}

func (b *blockingStdin) Write(p []byte) (int, error) {
	b.startOnce.Do(func() { close(b.started) })
	<-b.release
	return 0, errors.New("broken pipe")
}
func (b *blockingStdin) Close() error { return nil }

type fakeContainment struct {
	mu     sync.Mutex
	kills  int
	onKill func()
}

func (f *fakeContainment) killTree() error {
	f.mu.Lock()
	f.kills++
	onKill := f.onKill
	f.mu.Unlock()
	if onKill != nil {
		onKill()
	}
	return nil
}
func (f *fakeContainment) cleanup() {}
func (f *fakeContainment) killCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.kills
}

// Regression R04-09: a stdin write wedged on a full pipe used
// to hold c.mu with no deadline, freezing Running/PID/SetModel/
// Close and the kill path itself. The write must now run
// outside c.mu, time out, and kill the process tree.
func TestACPWriteTimeoutDoesNotBlockClient(t *testing.T) {
	old := acpWriteTimeout
	acpWriteTimeout = 300 * time.Millisecond
	defer func() { acpWriteTimeout = old }()

	c := New(Options{Provider: "strata", Model: "m"})
	stdin := newBlockingStdin()
	contained := &fakeContainment{onKill: func() { close(stdin.release) }}
	c.cmd = &exec.Cmd{}
	c.stdin = stdin
	c.contained = contained
	c.ready = true
	c.pid = 4242

	callErr := make(chan error, 1)
	go func() {
		_, err := c.Call(context.Background(), "session/prompt",
			map[string]any{"prompt": strings.Repeat("x", 1<<20)})
		callErr <- err
	}()
	<-stdin.started // write is wedged

	// mu-only operations must not queue behind the wedged write.
	probe := make(chan struct{})
	go func() {
		defer close(probe)
		if !c.Running() || c.PID() != 4242 {
			t.Errorf("Running/PID during wedged write = %v/%d", c.Running(), c.PID())
		}
		c.SetModel("strata", "m2")
	}()
	select {
	case <-probe:
	case <-time.After(2 * time.Second):
		t.Fatal("Running/PID/SetModel blocked behind wedged stdin write (R04-09)")
	}

	select {
	case err := <-callErr:
		var ae *Error
		if !errors.As(err, &ae) || ae.Code != "timeout" {
			t.Fatalf("wedged call err = %v, want timeout", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("wedged write never timed out (R04-09)")
	}
	if contained.killCount() != 1 {
		t.Fatalf("killTree calls = %d, want 1 on write timeout", contained.killCount())
	}

	// notify (session/cancel path) is bounded the same way.
	stdin2 := newBlockingStdin()
	contained2 := &fakeContainment{onKill: func() { close(stdin2.release) }}
	c.mu.Lock()
	c.stdin, c.contained, c.closed, c.exited = stdin2, contained2, false, false
	c.mu.Unlock()
	notifyErr := make(chan error, 1)
	go func() { notifyErr <- c.notify("session/cancel", map[string]any{"sessionId": "s"}) }()
	select {
	case err := <-notifyErr:
		var ae *Error
		if !errors.As(err, &ae) || ae.Code != "timeout" {
			t.Fatalf("wedged notify err = %v, want timeout", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("wedged notify never timed out (R04-09)")
	}
	if contained2.killCount() != 1 {
		t.Fatalf("notify killTree calls = %d, want 1", contained2.killCount())
	}
}

// Regression R04-14: discovery must never consider the cwd (or
// any relative candidate): launching Lever inside a directory
// with a planted node_modules/.bin/dsh must not execute it.
func TestDiscoverIgnoresCwdCandidates(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	cwd := t.TempDir()
	planted := writeFakeDSH(t, filepath.Join(cwd, "node_modules", ".bin"))
	writeFakeDSH(t, filepath.Join(cwd, "dsh", "node_modules", ".bin"))
	writeFakeDSH(t, filepath.Join(cwd, "data", "tools", "dsh", "node_modules", ".bin"))
	prevWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(cwd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(prevWd) })

	for _, dir := range candidateDirs() {
		if !filepath.IsAbs(dir) {
			t.Errorf("relative candidate dir %q (R04-14)", dir)
		}
		if strings.HasPrefix(dir, cwd) {
			t.Errorf("candidate dir under cwd: %q (R04-14)", dir)
		}
	}
	if got := DiscoverPath(""); got == planted || strings.HasPrefix(got, cwd) {
		t.Fatalf("discovery returned cwd-planted dsh %q (R04-14)", got)
	}
	// A relative PATH entry (".") must not resolve into cwd either.
	t.Setenv("PATH", ".")
	if got := DiscoverPath(""); strings.HasPrefix(got, cwd) {
		t.Fatalf("PATH=. discovery returned cwd dsh %q (R04-14)", got)
	}
	if got := ResolveExplicit("dsh"); strings.HasPrefix(got, cwd) {
		t.Fatalf("PATH=. explicit resolution returned cwd dsh %q (R04-14)", got)
	}
}
