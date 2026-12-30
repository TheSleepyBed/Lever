package tools

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
)

// MaxOutputBytes caps combined stdout+stderr captured by RunLimited.
const MaxOutputBytes = 256 << 10

// DefaultRunTimeout applies when timeout <= 0: a subprocess with no
// deadline at all is never what a caller of RunLimited wants.
const DefaultRunTimeout = 30 * time.Second

const truncationMarker = "\n[output truncated at 256KB]"

// limitedWriter captures up to limit bytes in memory and discards
// (but counts) the rest, so a chatty child never blocks on a full
// pipe. If spill is set, every byte is also written there (capped at
// spillLimit) so truncated output is recoverable from disk (P1-05).
type limitedWriter struct {
	mu         sync.Mutex
	buf        []byte
	limit      int
	total      int64
	truncated  bool
	spill      io.Writer
	spillLimit int64
	spilled    int64
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.total += int64(len(p))
	if w.spill != nil && w.spilled < w.spillLimit {
		chunk := p
		if room := w.spillLimit - w.spilled; int64(len(chunk)) > room {
			chunk = chunk[:room]
		}
		if n, err := w.spill.Write(chunk); err == nil {
			w.spilled += int64(n)
		}
	}
	if room := w.limit - len(w.buf); room > 0 {
		if len(p) <= room {
			w.buf = append(w.buf, p...)
		} else {
			w.buf = append(w.buf, p[:room]...)
			w.truncated = true
		}
	} else if len(p) > 0 {
		w.truncated = true
	}
	return len(p), nil
}

// String returns the captured output. If truncation happened, the
// marker replaces the tail so the result is still <= limit bytes.
func (w *limitedWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.truncated {
		return string(w.buf)
	}
	keep := w.limit - len(truncationMarker)
	if keep < 0 {
		keep = 0
	}
	if keep > len(w.buf) {
		keep = len(w.buf)
	}
	return string(w.buf[:keep]) + truncationMarker
}

// platformProc is the OS-specific containment handle for a started
// process: a process group on Unix, a Job Object on Windows.
type platformProc interface {
	// killTree forcibly terminates the process and its descendants.
	killTree() error
	// cleanup releases OS handles after the process has exited.
	// On Windows, closing the job handle also kills any survivors
	// (JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE).
	cleanup()
}

// startContained starts cmd under platform containment. It is
// implemented in runlimited_unix.go / runlimited_windows.go /
// runlimited_other.go. On error the process must not be left running
// uncontained (fail-closed).
//
// RunLimited runs name with args in dir ("" = current directory),
// capturing combined stdout+stderr up to MaxOutputBytes. The whole
// process tree is killed when ctx is cancelled or timeout elapses
// (timeout <= 0 selects DefaultRunTimeout). It returns the captured
// output even on error (partial output on timeout, output of a
// failed command), with err wrapping context.DeadlineExceeded on
// timeout, ctx.Err() on cancellation, or the exit error otherwise.
//
// Containment is accident prevention, not a sandbox: a descendant
// that calls setsid (Unix) or is created with breakaway flags
// (Windows) escapes the tree kill. See package doc.
func RunLimited(ctx context.Context, name string, args []string, dir string, timeout time.Duration) (stdout string, err error) {
	res, err := RunLimitedOpts(ctx, RunOptions{
		Name: name, Args: args, Dir: dir, Timeout: timeout,
	})
	return res.Output, err
}

// RunOptions extends RunLimited for the controlled executor (P1-05):
// explicit environment (nil inherits, non-nil replaces — pass an
// empty slice for a cleared environment), a custom in-memory output
// cap, and an optional spill file receiving the full output.
type RunOptions struct {
	Name          string
	Args          []string
	Dir           string
	Timeout       time.Duration
	Env           []string // nil = inherit; non-nil = exact environment
	MaxOutput     int      // in-memory cap; <=0 means MaxOutputBytes
	SpillPath     string   // if set, full output is written here
	SpillMaxBytes int64    // spill cap; <=0 means 16MB
}

// RunResult carries captured output plus truncation accounting.
type RunResult struct {
	Output     string
	TotalBytes int64
	Truncated  bool
	SpillPath  string // set when output was truncated and spilled
	ExitCode   int    // -1 when killed / unknown
}

// RunLimitedOpts is RunLimited with RunOptions. Same containment and
// error semantics.
func RunLimitedOpts(ctx context.Context, opts RunOptions) (RunResult, error) {
	name, args, dir, timeout := opts.Name, opts.Args, opts.Dir, opts.Timeout
	if name == "" {
		return RunResult{ExitCode: -1}, fmt.Errorf("tools: RunLimited: empty command name")
	}
	if dir != "" {
		st, err := os.Stat(dir)
		if err != nil {
			return RunResult{ExitCode: -1}, fmt.Errorf("tools: RunLimited: dir: %w", err)
		}
		if !st.IsDir() {
			return RunResult{ExitCode: -1}, fmt.Errorf("tools: RunLimited: dir %q is not a directory", dir)
		}
	}
	if timeout <= 0 {
		timeout = DefaultRunTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	if opts.Env != nil {
		cmd.Env = opts.Env
	}
	maxOut := opts.MaxOutput
	if maxOut <= 0 {
		maxOut = MaxOutputBytes
	}
	out := &limitedWriter{limit: maxOut}
	var spillFile *os.File
	if opts.SpillPath != "" {
		f, err := os.OpenFile(opts.SpillPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return RunResult{ExitCode: -1}, fmt.Errorf("tools: RunLimited: spill file: %w", err)
		}
		spillFile = f
		defer spillFile.Close()
		out.spill = f
		out.spillLimit = opts.SpillMaxBytes
		if out.spillLimit <= 0 {
			out.spillLimit = 16 << 20
		}
	}
	cmd.Stdout = out
	cmd.Stderr = out
	cmd.Stdin = nil
	// If a descendant escapes containment while holding the output
	// pipe, Wait would block on pipe EOF long after the child died;
	// bound that wait.
	cmd.WaitDelay = 3 * time.Second

	result := func(exitCode int) RunResult {
		out.mu.Lock()
		defer out.mu.Unlock()
		res := RunResult{
			TotalBytes: out.total, Truncated: out.truncated, ExitCode: exitCode,
		}
		if out.truncated && opts.SpillPath != "" {
			res.SpillPath = opts.SpillPath
		}
		return res
	}
	finish := func(exitCode int, err error) (RunResult, error) {
		res := result(exitCode)
		res.Output = out.String()
		return res, err
	}

	proc, err := startContained(cmd)
	if err != nil {
		return finish(-1, err)
	}
	defer proc.cleanup()

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	select {
	case waitErr := <-waitCh:
		if waitErr != nil {
			code := -1
			if cmd.ProcessState != nil {
				code = cmd.ProcessState.ExitCode()
			}
			return finish(code, fmt.Errorf("tools: RunLimited: %s: %w", name, waitErr))
		}
		return finish(0, nil)
	case <-runCtx.Done():
		_ = proc.killTree()
		<-waitCh // reap; WaitDelay bounds pipe-copy stragglers
		if ctx.Err() != nil {
			return finish(-1, fmt.Errorf("tools: RunLimited: %s: %w", name, ctx.Err()))
		}
		return finish(-1, fmt.Errorf("tools: RunLimited: %s: timeout after %s: %w",
			name, timeout, context.DeadlineExceeded))
	}
}
