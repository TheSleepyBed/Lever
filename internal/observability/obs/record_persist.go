package obs

// Durable Recorder: bounded JSONL persistence for the record ring.
//
// Shape choice: append-only JSONL, the same posture as this
// package's FileLogger (one JSON object per line, 0600, parent dir
// 0700) and the shape Record already marshals to for
// /api/observability. SQLite (infrastructure/sqlite) would buy
// indexed queries the ring already answers in memory, at the cost
// of a schema/migration and a second database file to back up and
// lock; a whole-file JSON store (infrastructure/jsonstore) would
// rewrite the full history on every record. JSONL appends are
// O(record), a crash can only tear the final line (skipped on
// load), and trimming rewrites through infrastructure/atomicfile,
// the tree's single crash-safe replacement path (ADR-0011).
//
// Retention is bounded twice: at most MaxRecords records and none
// older than MaxAge. Both bounds are enforced exactly at startup
// (load) and at Close, and during runtime the background writer
// trims when the file exceeds MaxRecords by a slack margin (so a
// rewrite is amortized, not per-record) and re-checks age at most
// hourly. The file therefore stays within MaxRecords+slack lines
// and MaxAge+1h of history between trims — bounded, never
// unbounded, without paying a rewrite on the hot path.
//
// Add never touches the disk: it hands the record to a buffered
// queue drained by one writer goroutine. A full queue drops the
// disk copy (PersistDropped) and keeps the ring copy; a failed
// write is counted (PersistErrors), logged at most once a minute,
// and the next record retries (reopening the file first), so a
// transient disk failure self-heals and a permanent one degrades
// to the old memory-only behaviour instead of taking the daemon
// down with it.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"lever/internal/infrastructure/atomicfile"
)

const (
	// DefaultPersistMaxRecords / DefaultPersistMaxAge are the
	// retention bounds NewPersistentRecorder applies when the
	// options leave them unset: 10000 records, 7 days.
	DefaultPersistMaxRecords = 10000
	DefaultPersistMaxAge     = 7 * 24 * time.Hour

	persistQueueCap   = 1024        // buffered hand-off; beyond it the disk copy drops
	persistLogEvery   = time.Minute // write-failure log throttle
	persistAgeCheck   = time.Hour   // runtime age-trim cadence
	persistRetryAfter = time.Minute // pause after a failed trim rewrite
	persistMaxLine    = 1 << 20     // load scanner cap per line (records are ~200B)
)

// PersistOptions configures NewPersistentRecorder.
type PersistOptions struct {
	// Path is the JSONL file (compose passes
	// <dataDir>/observability.jsonl). Required.
	Path string
	// MaxRecords bounds retained records on disk (<=0 =
	// DefaultPersistMaxRecords).
	MaxRecords int
	// MaxAge bounds retained record age by Record.At (<=0 =
	// DefaultPersistMaxAge).
	MaxAge time.Duration
	// Logger receives throttled persistence-failure warnings;
	// nil discards them (the counters still move).
	Logger Logger
}

type persistItem struct {
	rec Record
}

// NewPersistentRecorder builds a Recorder backed by the JSONL
// file at opts.Path: retained history (within the retention
// bounds) is loaded into the ring before returning, so records
// from before a restart are immediately queryable, and every
// subsequent Add is appended by the background writer.
//
// cap bounds the in-memory ring as in NewRecorder, except that
// cap <= 0 selects the disk retention bound (MaxRecords) instead
// of the memory-only default, so everything retained on disk is
// also queryable after a restart.
//
// The returned Recorder is always usable. A non-nil error means
// persistence is degraded — the file could not be read/opened
// (memory-only until the next restart; history we could not read
// is never clobbered) or the startup trim rewrite failed
// (appends continue, the next trim retries) — and the caller
// should log it and carry on, exactly like the other data-dir
// stores in compose. Call Close at shutdown to flush the queue
// and enforce the retention bounds exactly.
func NewPersistentRecorder(cap int, opts PersistOptions) (*Recorder, error) {
	maxRecords := opts.MaxRecords
	if maxRecords <= 0 {
		maxRecords = DefaultPersistMaxRecords
	}
	maxAge := opts.MaxAge
	if maxAge <= 0 {
		maxAge = DefaultPersistMaxAge
	}
	if cap <= 0 {
		cap = maxRecords
	}
	r := &Recorder{cap: cap}
	log := OrNop(opts.Logger)
	if opts.Path == "" {
		r.persistErrors.Add(1)
		return r, fmt.Errorf("obs: persistent recorder path is empty")
	}
	if dir := filepath.Dir(opts.Path); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			r.persistErrors.Add(1)
			return r, fmt.Errorf("obs: create recorder dir: %w", err)
		}
	}

	loaded, skipped, err := loadPersistFile(opts.Path, maxRecords)
	if err != nil {
		// Unreadable history: stay memory-only rather than
		// appending blind (unbounded growth, and a later trim
		// rewrite would destroy records we never saw).
		r.persistErrors.Add(1)
		log.Warn("observability_recorder_load_failed", "path", opts.Path, "err", err.Error())
		return r, err
	}
	retained := retainRecords(loaded, maxRecords, maxAge, time.Now())
	// Ring keeps the most recent cap of the retained history;
	// the rest stays on disk (only possible when cap <
	// MaxRecords) and is not counted as dropped.
	ring := retained
	if len(ring) > cap {
		ring = ring[len(ring)-cap:]
	}
	r.buf = append(r.buf, ring...)
	r.dropped += uint64(len(loaded) - len(retained))

	w := &persistWriter{
		r: r, path: opts.Path, maxRecords: maxRecords, maxAge: maxAge,
		log: log, retained: retained, lastTrim: time.Now(),
	}
	r.writer = w
	r.queue = make(chan persistItem, persistQueueCap)
	r.done = make(chan struct{})
	r.procCond = sync.NewCond(&r.procMu)

	var firstErr error
	if skipped > 0 || len(retained) != len(loaded) {
		// Corrupt/torn lines or out-of-retention history: rewrite
		// now so the file on disk matches what we retained.
		if size, rerr := rewritePersistFile(opts.Path, retained); rerr != nil {
			r.persistErrors.Add(1)
			log.Warn("observability_recorder_trim_failed", "path", opts.Path, "err", rerr.Error())
			firstErr = rerr
			if st, serr := os.Stat(opts.Path); serr == nil {
				w.size = st.Size()
			}
		} else {
			w.size = size
		}
	} else if st, serr := os.Stat(opts.Path); serr == nil {
		w.size = st.Size()
	}
	if err := w.open(); err != nil {
		r.persistErrors.Add(1)
		log.Warn("observability_recorder_open_failed", "path", opts.Path, "err", err.Error())
		if firstErr == nil {
			firstErr = err
		}
		// Still start the writer: it retries the open on every
		// record, so a transient failure (permissions fixed,
		// disk freed) recovers without a restart.
	}
	go w.run(r.queue, r.done)
	return r, firstErr
}

// loadPersistFile reads the JSONL history. Memory stays bounded
// on a file far beyond retention: only a tail window is kept, so
// the caller's dropped count covers that window, not necessarily
// every ancient line. Corrupt or torn lines are skipped and
// counted; a missing file is an empty history, not an error. Any
// other read failure is returned so the caller can degrade
// without clobbering history it could not read.
func loadPersistFile(path string, maxRecords int) (records []Record, skipped int, err error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, nil
		}
		return nil, 0, fmt.Errorf("obs: open recorder file: %w", err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), persistMaxLine)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var rec Record
		if jerr := json.Unmarshal(line, &rec); jerr != nil || rec.At.IsZero() {
			skipped++ // torn tail from a crash, or foreign bytes
			continue
		}
		if rec.TraceID == "" {
			rec.TraceID = rec.Trace.ID()
		}
		records = append(records, rec)
		if len(records) > 2*maxRecords {
			// Keep memory bounded on a file far beyond retention
			// (e.g. bounds lowered between runs): only the tail
			// can survive retainRecords anyway.
			records = append(records[:0], records[len(records)-maxRecords:]...)
		}
	}
	if serr := sc.Err(); serr != nil {
		return nil, skipped, fmt.Errorf("obs: read recorder file: %w", serr)
	}
	return records, skipped, nil
}

// retainRecords applies the retention bounds: drop records older
// than maxAge (by At, relative to now) and keep the most recent
// maxRecords of what remains. Input order is preserved.
func retainRecords(records []Record, maxRecords int, maxAge time.Duration, now time.Time) []Record {
	cutoff := now.Add(-maxAge)
	// Fresh slice: the input may be the writer's retained mirror,
	// which must stay untouched if the trim rewrite then fails.
	out := make([]Record, 0, len(records))
	for _, rec := range records {
		if rec.At.Before(cutoff) {
			continue
		}
		out = append(out, rec)
	}
	if len(out) > maxRecords {
		out = out[len(out)-maxRecords:]
	}
	return out
}

// rewritePersistFile atomically replaces the JSONL file with
// exactly records (0600), returning the new size.
func rewritePersistFile(path string, records []Record) (int64, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, rec := range records {
		if err := enc.Encode(rec); err != nil {
			return 0, fmt.Errorf("obs: encode recorder history: %w", err)
		}
	}
	if err := atomicfile.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		return 0, fmt.Errorf("obs: rewrite recorder file: %w", err)
	}
	return int64(buf.Len()), nil
}

// enqueuePersistLocked hands rec to the writer without blocking.
// Caller holds r.mu (Add), which keeps file order == ring order.
func (r *Recorder) enqueuePersistLocked(rec Record) {
	if r.queue == nil {
		return // memory-only
	}
	if r.closed {
		r.persistDropped.Add(1)
		return
	}
	select {
	case r.queue <- persistItem{rec: rec}:
		r.enqueued++
	default:
		// Writer is behind (disk stall, trim rewrite): drop the
		// disk copy rather than blocking the hot path. Only
		// successfully queued records count toward Flush's
		// target, so a dropped record never stalls it.
		r.persistDropped.Add(1)
	}
}

// markProcessed records one queued record as handled (written or
// failed); the writer calls it in queue order.
func (r *Recorder) markProcessed() {
	r.procMu.Lock()
	r.processed++
	r.procCond.Broadcast()
	r.procMu.Unlock()
}

// Flush blocks until every record queued so far has been written
// (or has failed / been dropped). It is a shutdown/test barrier,
// not for the hot path. No-op on a nil or memory-only Recorder.
func (r *Recorder) Flush() {
	if r == nil || r.queue == nil {
		return
	}
	r.mu.Lock()
	target := r.enqueued
	r.mu.Unlock()
	r.procMu.Lock()
	for r.processed < target {
		r.procCond.Wait()
	}
	r.procMu.Unlock()
}

// Close flushes the writer queue, enforces the retention bounds
// exactly (final trim), and closes the file. The ring stays
// queryable afterwards; further Adds are memory-only (counted in
// PersistDropped). Idempotent; no-op on a nil or memory-only
// Recorder.
func (r *Recorder) Close() {
	if r == nil || r.queue == nil {
		return
	}
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		r.mu.Unlock()
		// Safe: enqueue happens under mu and now sees closed, so
		// nothing can send on the queue after this point.
		close(r.queue)
	})
	<-r.done
}

// PersistErrors returns how many disk operations (load, open,
// write, trim) have failed. Each failure degrades persistence
// only; the ring and the caller are unaffected.
func (r *Recorder) PersistErrors() uint64 {
	if r == nil {
		return 0
	}
	return r.persistErrors.Load()
}

// PersistDropped returns how many records lost their disk copy
// because the writer queue was full or the Recorder was closed.
func (r *Recorder) PersistDropped() uint64 {
	if r == nil {
		return 0
	}
	return r.persistDropped.Load()
}

// persistWriter owns the JSONL file. All fields are touched only
// by the writer goroutine after construction (open is called once
// by the constructor before the goroutine starts), except that
// tests may swap file before the first Add — the queue hand-off
// provides the happens-before edge.
type persistWriter struct {
	r          *Recorder
	path       string
	maxRecords int
	maxAge     time.Duration
	log        Logger

	file     io.WriteCloser // append handle; nil = reopen on next record
	size     int64          // bytes known-good at the tail (for torn-write truncate)
	retained []Record       // mirror of the file's records, oldest first
	lastLog  time.Time      // last failure log (throttle)
	lastTrim time.Time      // last trim (age-check cadence)
	trimFail time.Time      // last failed trim rewrite (retry pause)
}

func (w *persistWriter) open() error {
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("obs: open recorder file: %w", err)
	}
	w.file = f
	return nil
}

func (w *persistWriter) run(queue <-chan persistItem, done chan<- struct{}) {
	defer close(done)
	for item := range queue {
		w.append(item.rec)
		w.maybeTrim(time.Now(), false)
		w.r.markProcessed()
	}
	// Queue closed (Recorder.Close): enforce bounds exactly, then
	// release the file.
	w.maybeTrim(time.Now(), true)
	if w.file != nil {
		_ = w.file.Close()
		w.file = nil
	}
}

// append writes one record line. On failure the record is not
// retained (the retained mirror must match the disk), the error
// is counted/logged throttled, and the handle is dropped so the
// next record reopens — transient failures self-heal.
func (w *persistWriter) append(rec Record) {
	line, err := json.Marshal(rec)
	if err != nil {
		w.noteError(err)
		return
	}
	line = append(line, '\n')
	if w.file == nil {
		if err := w.open(); err != nil {
			w.noteError(err)
			return
		}
		if st, serr := os.Stat(w.path); serr == nil {
			w.size = st.Size()
		}
	}
	n, err := w.file.Write(line)
	if err != nil || n != len(line) {
		if err == nil {
			err = io.ErrShortWrite
		}
		// Roll back a torn partial line so the next append does
		// not concatenate onto it and corrupt two records.
		if tf, ok := w.file.(interface{ Truncate(int64) error }); ok {
			_ = tf.Truncate(w.size)
		}
		_ = w.file.Close()
		w.file = nil
		w.noteError(err)
		return
	}
	w.size += int64(n)
	w.retained = append(w.retained, rec)
}

// slack is how far past MaxRecords the file may grow before a
// runtime trim rewrite: amortizes the rewrite over slack appends.
func (w *persistWriter) slack() int {
	s := w.maxRecords / 8
	if s < 1 {
		s = 1
	}
	if s > 512 {
		s = 512
	}
	return s
}

// maybeTrim rewrites the file to the retention bounds when they
// are exceeded. Non-forced (runtime) trims trigger on count
// overflow past the slack margin, or on expired records once the
// age-check cadence has elapsed; forced (Close) trims whenever
// either bound is exceeded at all.
func (w *persistWriter) maybeTrim(now time.Time, force bool) {
	if !force && !w.trimFail.IsZero() && now.Sub(w.trimFail) < persistRetryAfter {
		return // last rewrite failed; don't hammer a broken disk
	}
	expired := 0
	cutoff := now.Add(-w.maxAge)
	for _, rec := range w.retained {
		if rec.At.Before(cutoff) {
			expired++
		}
	}
	over := len(w.retained) > w.maxRecords
	if !over && expired == 0 {
		return
	}
	if !force {
		countTrigger := len(w.retained) > w.maxRecords+w.slack()
		ageTrigger := expired > 0 && now.Sub(w.lastTrim) >= persistAgeCheck
		if !countTrigger && !ageTrigger {
			return
		}
	}
	retained := retainRecords(w.retained, w.maxRecords, w.maxAge, now)
	// Close before rewrite: renaming over an open file fails on
	// Windows, and appends must land in the new file, not the
	// replaced inode.
	if w.file != nil {
		_ = w.file.Close()
		w.file = nil
	}
	size, err := rewritePersistFile(w.path, retained)
	w.lastTrim = now
	if err != nil {
		w.trimFail = now
		w.noteError(err)
		// retained mirror stays untrimmed (it must match the
		// disk); reopen so appends continue meanwhile.
		if oerr := w.open(); oerr != nil {
			w.noteError(oerr)
		} else if st, serr := os.Stat(w.path); serr == nil {
			w.size = st.Size()
		}
		return
	}
	w.trimFail = time.Time{}
	w.retained = retained
	w.size = size
	if err := w.open(); err != nil {
		w.noteError(err) // next append retries the open
	}
}

// noteError counts a persistence failure and logs it at most once
// per persistLogEvery: a full disk must not flood the log it is
// failing to write alongside.
func (w *persistWriter) noteError(err error) {
	n := w.r.persistErrors.Add(1)
	now := time.Now()
	if !w.lastLog.IsZero() && now.Sub(w.lastLog) < persistLogEvery {
		return
	}
	w.lastLog = now
	w.log.Warn("observability_recorder_persist_failed",
		"path", w.path, "err", err.Error(), "persist_errors", n)
}
