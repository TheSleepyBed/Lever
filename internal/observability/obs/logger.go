// Package obs provides structured JSONL logging with rotation, in-process
// metrics (counters, approximate histograms, process RSS) and a small
// in-process event bus. It has no dependencies outside the standard
// library, golang.org/x/sys on Windows (RSS readout), and the
// infrastructure/atomicfile leaf (crash-safe trim rewrites of the
// persistent Recorder's JSONL history, ADR-0011).
package obs

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Logger is the contract logging interface. kv must be alternating
// key/value pairs; a trailing key without a value is logged with a null
// value rather than panicking.
type Logger interface {
	Info(event string, kv ...any)
	Warn(event string, kv ...any)
	Error(event string, kv ...any)
}

const (
	defaultMaxBytes = 10 << 20 // 10 MiB
	defaultKeep     = 3
)

// FileLogger writes one JSON object per line to a file and mirrors every
// line to stderr. When the file would exceed maxBytes it is rotated:
// path -> path.1 -> path.2 ... keeping at most keep backups. A single
// line larger than maxBytes is still written whole (after rotating);
// lines are never split or dropped for size reasons.
//
// FileLogger is safe for concurrent use. Write failures never panic:
// they are reported once per failure to stderr and logging continues
// best-effort (the daemon must not die because its log disk filled up,
// but the failure stays visible on stderr).
type FileLogger struct {
	mu       sync.Mutex
	path     string
	maxBytes int64
	keep     int
	file     *os.File
	size     int64
	stderr   io.Writer // mirror destination; os.Stderr in production
	closed   bool
}

// NewLogger opens (creating if needed) the log file at path in append
// mode with 0600 permissions, creating parent directories with 0700.
// maxBytes <= 0 selects a 10 MiB default; keep < 0 is an error;
// keep == 0 means rotate by truncation (no backups kept).
// An empty path is an error (fail-closed: a logger that silently goes
// nowhere hides exactly the failures it exists to record).
func NewLogger(path string, maxBytes int64, keep int) (*FileLogger, error) {
	if path == "" {
		return nil, fmt.Errorf("obs: log path is empty")
	}
	if keep < 0 {
		return nil, fmt.Errorf("obs: keep must be >= 0, got %d", keep)
	}
	if maxBytes <= 0 {
		maxBytes = defaultMaxBytes
	}
	if dir := filepath.Dir(path); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("obs: create log dir: %w", err)
		}
	}
	l := &FileLogger{path: path, maxBytes: maxBytes, keep: keep, stderr: os.Stderr}
	if err := l.openLocked(); err != nil {
		return nil, err
	}
	return l, nil
}

// openLocked opens the current log file and records its size.
// Caller must hold l.mu (or be the constructor).
func (l *FileLogger) openLocked() error {
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("obs: open log file: %w", err)
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return fmt.Errorf("obs: stat log file: %w", err)
	}
	l.file = f
	l.size = st.Size()
	return nil
}

// rotateLocked shifts backups and opens a fresh current file.
// Caller must hold l.mu.
func (l *FileLogger) rotateLocked() error {
	if l.file != nil {
		l.file.Close()
		l.file = nil
	}
	if l.keep == 0 {
		// Truncate in place.
		if err := os.Truncate(l.path, 0); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("obs: truncate log: %w", err)
		}
		return l.openLocked()
	}
	// Remove the oldest, shift the rest up, current becomes .1.
	_ = os.Remove(fmt.Sprintf("%s.%d", l.path, l.keep))
	for i := l.keep - 1; i >= 1; i-- {
		_ = os.Rename(fmt.Sprintf("%s.%d", l.path, i), fmt.Sprintf("%s.%d", l.path, i+1))
	}
	if err := os.Rename(l.path, l.path+".1"); err != nil && !os.IsNotExist(err) {
		// Rotation failed (e.g. file locked by AV on Windows): reopen
		// the existing file and keep appending rather than losing logs.
		_ = l.openLocked()
		return fmt.Errorf("obs: rotate log: %w", err)
	}
	return l.openLocked()
}

// marshalRecord renders one structured log line (ts/level/event +
// kv), shared by FileLogger and WriterLogger so every sink emits
// the identical JSONL shape.
func marshalRecord(level, event string, kv []any) []byte {
	rec := map[string]any{
		"ts":    time.Now().UTC().Format(time.RFC3339Nano),
		"level": level,
		"event": event,
	}
	for i := 0; i < len(kv); i += 2 {
		key, ok := kv[i].(string)
		if !ok {
			key = fmt.Sprint(kv[i])
		}
		var val any
		if i+1 < len(kv) {
			val = kv[i+1]
		}
		// Never let a kv pair overwrite the reserved fields.
		if key == "ts" || key == "level" || key == "event" {
			key = "kv_" + key
		}
		rec[key] = val
	}
	line, err := json.Marshal(rec)
	if err != nil {
		// Some value was not JSON-marshalable; fall back to strings so
		// the event is still recorded.
		for k, v := range rec {
			if _, ok := v.(string); !ok {
				rec[k] = fmt.Sprint(v)
			}
		}
		line, err = json.Marshal(rec)
		if err != nil {
			line = []byte(`{"level":"error","event":"obs.marshal_failed"}`)
		}
	}
	return append(line, '\n')
}

func (l *FileLogger) log(level, event string, kv []any) {
	line := marshalRecord(level, event, kv)

	l.mu.Lock()
	defer l.mu.Unlock()
	// Mirror to stderr first so the line survives even if the file
	// write below fails.
	if l.stderr != nil {
		_, _ = l.stderr.Write(line)
	}
	if l.closed || l.file == nil {
		return
	}
	if l.size > 0 && l.size+int64(len(line)) > l.maxBytes {
		if err := l.rotateLocked(); err != nil && l.stderr != nil {
			fmt.Fprintf(l.stderr, "obs: log rotation failed: %v\n", err)
		}
	}
	if l.file == nil {
		return
	}
	n, err := l.file.Write(line)
	l.size += int64(n)
	if err != nil && l.stderr != nil {
		fmt.Fprintf(l.stderr, "obs: log write failed: %v\n", err)
	}
}

func (l *FileLogger) Info(event string, kv ...any)  { l.log("info", event, kv) }
func (l *FileLogger) Warn(event string, kv ...any)  { l.log("warn", event, kv) }
func (l *FileLogger) Error(event string, kv ...any) { l.log("error", event, kv) }

// Close flushes and closes the log file. Logging after Close still
// mirrors to stderr but does not write to the file. Close is idempotent.
func (l *FileLogger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}

// NopLogger discards everything; useful in tests and as a safe default
// when a caller passes a nil Logger (callers should prefer a real one).
type NopLogger struct{}

func (NopLogger) Info(string, ...any)  {}
func (NopLogger) Warn(string, ...any)  {}
func (NopLogger) Error(string, ...any) {}

// OrNop returns log, or a NopLogger if log is nil.
func OrNop(log Logger) Logger {
	if log == nil {
		return NopLogger{}
	}
	return log
}

// WriterLogger writes the same JSONL shape to an io.Writer (no
// rotation/mirroring). It is the fallback sink for code paths that
// must log before/without a FileLogger (e.g. registry loads in
// partial assemblies) so they still go through the unified entry
// instead of fmt/log.Printf. Safe for concurrent use; a nil
// writer discards.
type WriterLogger struct {
	mu sync.Mutex
	w  io.Writer
}

func NewWriterLogger(w io.Writer) *WriterLogger { return &WriterLogger{w: w} }

func (l *WriterLogger) log(level, event string, kv []any) {
	if l == nil || l.w == nil {
		return
	}
	line := marshalRecord(level, event, kv)
	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = l.w.Write(line)
}

func (l *WriterLogger) Info(event string, kv ...any)  { l.log("info", event, kv) }
func (l *WriterLogger) Warn(event string, kv ...any)  { l.log("warn", event, kv) }
func (l *WriterLogger) Error(event string, kv ...any) { l.log("error", event, kv) }
