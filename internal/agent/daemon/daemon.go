// Package daemon is the Go supervisor skeleton (P0-04): single
// instance lock, signal-aware context, child-process supervision
// with process-tree cleanup, and a health endpoint. It also
// assembles the P0 core (storage + lease + task service + ACP
// executor) shared by cmd/agent and the collaboration MCP server.
//
// Self-protection rule: the supervisor only ever kills processes
// it started itself — never the host, the model server, or dsh
// processes it did not spawn.
package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"lever/internal/infrastructure/instancelock"
	"lever/internal/observability/obs"
)

// AcquireInstanceLock takes the single-instance lock for dataDir
// (delegates to the instancelock leaf package).
func AcquireInstanceLock(dataDir string) (func(), error) {
	return instancelock.Acquire(dataDir)
}

// SignalContext returns a context cancelled on SIGINT/SIGTERM.
func SignalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// ChildSpec describes one supervised child process.
type ChildSpec struct {
	Name    string
	Command []string
	Dir     string
	Env     []string
	// Restart re-spawns the child after unexpected exit (bounded
	// backoff). Stopped children are never restarted.
	Restart bool
}

type childState struct {
	spec     ChildSpec
	cmd      *exec.Cmd
	proc     procContainment
	running  bool
	restarts int
	lastErr  string
}

type Supervisor struct {
	log      obs.Logger
	mu       sync.Mutex
	children map[string]*childState
	stopping bool
	wg       sync.WaitGroup
}

func NewSupervisor(log obs.Logger) *Supervisor {
	return &Supervisor{log: obs.OrNop(log), children: map[string]*childState{}}
}

// Start spawns a child and supervises it until StopAll.
func (s *Supervisor) Start(spec ChildSpec) error {
	if len(spec.Command) == 0 {
		return fmt.Errorf("daemon: child %q has empty command", spec.Name)
	}
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return fmt.Errorf("daemon: supervisor stopping")
	}
	if _, dup := s.children[spec.Name]; dup {
		s.mu.Unlock()
		return fmt.Errorf("daemon: child %q already registered", spec.Name)
	}
	cs := &childState{spec: spec}
	s.children[spec.Name] = cs
	s.mu.Unlock()
	s.wg.Add(1)
	go s.supervise(cs)
	return nil
}

func (s *Supervisor) supervise(cs *childState) {
	defer s.wg.Done()
	backoff := 500 * time.Millisecond
	for {
		cmd := exec.Command(cs.spec.Command[0], cs.spec.Command[1:]...)
		cmd.Dir = cs.spec.Dir
		if len(cs.spec.Env) > 0 {
			cmd.Env = append(os.Environ(), cs.spec.Env...)
		}
		// Contained start: Unix process group / Windows Job
		// Object, so StopAll kills the whole tree (R04-08).
		proc, err := startContained(cmd)
		if err != nil {
			s.mu.Lock()
			cs.lastErr = err.Error()
			stopping := s.stopping
			s.mu.Unlock()
			s.log.Warn("child_start_failed", "child", cs.spec.Name, "err", err.Error())
			if stopping || !cs.spec.Restart {
				return
			}
		} else {
			s.mu.Lock()
			cs.cmd, cs.proc, cs.running = cmd, proc, true
			s.mu.Unlock()
			s.log.Info("child_started", "child", cs.spec.Name, "pid", cmd.Process.Pid)
			err = cmd.Wait()
			proc.cleanup()
			s.mu.Lock()
			cs.running = false
			if err != nil {
				cs.lastErr = err.Error()
			}
			stopping := s.stopping
			s.mu.Unlock()
			s.log.Info("child_exited", "child", cs.spec.Name, "err", fmt.Sprint(err))
			if stopping || !cs.spec.Restart {
				return
			}
		}
		s.mu.Lock()
		cs.restarts++
		s.mu.Unlock()
		select {
		case <-time.After(backoff):
		}
		if backoff < 10*time.Second {
			backoff *= 2
		}
	}
}

// StopAll kills every supervised process tree and waits for the
// supervisors to observe the exits (bounded).
func (s *Supervisor) StopAll(timeout time.Duration) {
	s.mu.Lock()
	s.stopping = true
	var procs []procContainment
	for _, cs := range s.children {
		if cs.running && cs.proc != nil {
			procs = append(procs, cs.proc)
		}
	}
	s.mu.Unlock()
	for _, proc := range procs {
		_ = proc.killTree()
	}
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(timeout):
		s.log.Warn("supervisor_stop_timeout")
	}
}

type ChildStatus struct {
	Name     string `json:"name"`
	Running  bool   `json:"running"`
	PID      int    `json:"pid,omitempty"`
	Restarts int    `json:"restarts"`
	LastErr  string `json:"last_error,omitempty"`
}

func (s *Supervisor) Status() []ChildStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ChildStatus, 0, len(s.children))
	for _, cs := range s.children {
		st := ChildStatus{Name: cs.spec.Name, Running: cs.running,
			Restarts: cs.restarts, LastErr: cs.lastErr}
		if cs.cmd != nil && cs.cmd.Process != nil {
			st.PID = cs.cmd.Process.Pid
		}
		out = append(out, st)
	}
	return out
}

// HealthHandler serves /healthz-style JSON: process liveness plus
// supervised children. No auth, no secrets, no config values.
func (s *Supervisor) HealthHandler(extra func() map[string]any) http.HandlerFunc {
	started := time.Now()
	return func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{
			"status":         "ok",
			"uptime_seconds": int(time.Since(started).Seconds()),
			"children":       s.Status(),
		}
		if extra != nil {
			for k, v := range extra() {
				body[k] = v
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}
}
