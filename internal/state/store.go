package state

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"lever/internal/obs"
)

// Sentinel errors returned by Store.
var (
	ErrNotFound          = errors.New("state: not found")
	ErrAlreadyExists     = errors.New("state: already exists with different content")
	ErrInvalidTransition = errors.New("state: invalid status transition")
)

// Store is the SQLite-backed persistence layer. It uses a rollback
// journal (not WAL) with a small page cache and a single writer:
// every mutating method serializes on one mutex and the pool is
// capped at one connection, so two goroutines (or a stray second
// daemon that slipped past the instance lock) cannot interleave
// writes.
//
// Why not WAL: this file is also opened by the storage package in
// this process and by the collaboration MCP process, which dsh
// spawns, kills ~90ms later, and respawns on first use. The killed
// process's DB close checkpoints and unlinks the -wal/-shm files
// while this process's idle handles still have them open; those
// handles then keep writing to the deleted inode — the API (same
// handles) sees node_runs/events, the file on disk and any restart
// do not (2026-12-27 loop trial: workflows completed in the API,
// state.db stuck at ready/running). A rollback journal has no
// side files to orphan; cross-process writers serialize through
// busy_timeout instead.
type Store struct {
	db        *sql.DB // never nilled (unlocked readers); closed handle errors
	log       obs.Logger
	mu        sync.Mutex
	closeOnce sync.Once
	closeErr  error
}

type noopLogger struct{}

func (noopLogger) Info(string, ...any)  {}
func (noopLogger) Warn(string, ...any)  {}
func (noopLogger) Error(string, ...any) {}

const schema = `
CREATE TABLE IF NOT EXISTS workflows (
	id         TEXT PRIMARY KEY,
	title      TEXT NOT NULL DEFAULT '',
	status     TEXT NOT NULL,
	nodes_json TEXT NOT NULL DEFAULT '[]',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS node_runs (
	run_id            TEXT PRIMARY KEY,
	workflow_id       TEXT NOT NULL REFERENCES workflows(id),
	node_id           TEXT NOT NULL,
	attempt           INTEGER NOT NULL,
	status            TEXT NOT NULL,
	started_at        TEXT,
	finished_at       TEXT,
	input_hash        TEXT NOT NULL DEFAULT '',
	output_json       TEXT,
	error_code        TEXT NOT NULL DEFAULT '',
	side_effect_state TEXT NOT NULL DEFAULT '',
	UNIQUE (workflow_id, node_id, attempt)
);
CREATE INDEX IF NOT EXISTS idx_node_runs_workflow ON node_runs(workflow_id, started_at);
CREATE TABLE IF NOT EXISTS events (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	workflow_id TEXT NOT NULL DEFAULT '',
	node_id     TEXT NOT NULL DEFAULT '',
	kind        TEXT NOT NULL,
	detail      TEXT NOT NULL DEFAULT '',
	at          TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_events_workflow ON events(workflow_id, id);
`

// Open opens (creating if needed) the SQLite database at path. log may be
// nil. Pragmas: journal_mode=DELETE (see Store), busy_timeout=5000,
// cache_size=-2000 (2 MiB page cache), synchronous=FULL (rollback
// journal + NORMAL can corrupt on power loss; writes here are small).
func Open(path string, log obs.Logger) (*Store, error) {
	if path == "" {
		return nil, errors.New("state: empty database path")
	}
	if log == nil {
		log = noopLogger{}
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("state: create data dir: %w", err)
		}
	}
	dsn := "file:" + path +
		"?_pragma=journal_mode(DELETE)" +
		"&_pragma=busy_timeout(5000)" +
		"&_pragma=cache_size(-2000)" +
		"&_pragma=synchronous(FULL)" +
		"&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("state: open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1) // single writer at the pool level too
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("state: ping sqlite: %w", err)
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("state: create schema: %w", err)
	}
	log.Info("state_opened", "path", path)
	return &Store{db: db, log: log}, nil
}

// Close closes the database. It is safe to call more than once.
func (s *Store) Close() error {
	s.closeOnce.Do(func() { s.closeErr = s.db.Close() })
	return s.closeErr
}

func fmtTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func parseTime(v sql.NullString) *time.Time {
	if !v.Valid || v.String == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, v.String)
	if err != nil {
		return nil
	}
	return &t
}

// CreateWorkflow persists a new workflow. Re-creating the same ID with
// identical content is an idempotent no-op (safe replay after a crash);
// the same ID with different content returns ErrAlreadyExists. Missing
// Status defaults to draft, missing timestamps to now. The caller's
// struct is updated with the defaults actually stored.
func (s *Store) CreateWorkflow(w *Workflow) error {
	if w == nil || strings.TrimSpace(w.ID) == "" {
		return errors.New("state: workflow id is required")
	}
	seen := map[string]bool{}
	for _, n := range w.Nodes {
		if strings.TrimSpace(n.ID) == "" {
			return errors.New("state: every node needs an id")
		}
		if seen[n.ID] {
			return fmt.Errorf("state: duplicate node id %q", n.ID)
		}
		seen[n.ID] = true
	}
	if w.Status == "" {
		w.Status = WorkflowStatusDraft
	}
	if _, ok := workflowTransitions[w.Status]; !ok {
		return fmt.Errorf("state: unknown workflow status %q", w.Status)
	}
	now := time.Now().UTC()
	if w.CreatedAt.IsZero() {
		w.CreatedAt = now
	}
	if w.UpdatedAt.IsZero() {
		w.UpdatedAt = w.CreatedAt
	}
	if w.Nodes == nil {
		w.Nodes = []Node{}
	}
	nodesJSON, err := json.Marshal(w.Nodes)
	if err != nil {
		return fmt.Errorf("state: encode nodes: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	var exTitle, exStatus, exNodes string
	err = s.db.QueryRow(`SELECT title, status, nodes_json FROM workflows WHERE id = ?`, w.ID).
		Scan(&exTitle, &exStatus, &exNodes)
	switch {
	case err == nil:
		if exTitle == w.Title && exStatus == string(w.Status) && exNodes == string(nodesJSON) {
			return nil // idempotent replay
		}
		return fmt.Errorf("%w: workflow %s", ErrAlreadyExists, w.ID)
	case errors.Is(err, sql.ErrNoRows):
	default:
		return fmt.Errorf("state: check workflow: %w", err)
	}
	if _, err := s.db.Exec(
		`INSERT INTO workflows(id, title, status, nodes_json, created_at, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?)`,
		w.ID, w.Title, string(w.Status), string(nodesJSON),
		fmtTime(w.CreatedAt), fmtTime(w.UpdatedAt)); err != nil {
		return fmt.Errorf("state: insert workflow: %w", err)
	}
	s.appendEventLocked(w.ID, "", "workflow_created", string(w.Status))
	return nil
}

func scanWorkflow(row interface{ Scan(...any) error }) (*Workflow, error) {
	var w Workflow
	var status, nodesJSON, created, updated string
	if err := row.Scan(&w.ID, &w.Title, &status, &nodesJSON, &created, &updated); err != nil {
		return nil, err
	}
	w.Status = WorkflowStatus(status)
	if err := json.Unmarshal([]byte(nodesJSON), &w.Nodes); err != nil {
		return nil, fmt.Errorf("state: decode nodes of %s: %w", w.ID, err)
	}
	if w.Nodes == nil {
		w.Nodes = []Node{}
	}
	if t := parseTime(sql.NullString{String: created, Valid: true}); t != nil {
		w.CreatedAt = *t
	}
	if t := parseTime(sql.NullString{String: updated, Valid: true}); t != nil {
		w.UpdatedAt = *t
	}
	return &w, nil
}

// GetWorkflow returns one workflow or ErrNotFound.
func (s *Store) GetWorkflow(id string) (*Workflow, error) {
	row := s.db.QueryRow(
		`SELECT id, title, status, nodes_json, created_at, updated_at
		 FROM workflows WHERE id = ?`, id)
	w, err := scanWorkflow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: workflow %s", ErrNotFound, id)
	}
	if err != nil {
		return nil, fmt.Errorf("state: get workflow: %w", err)
	}
	return w, nil
}

// ListWorkflows returns workflows newest-updated first. limit <= 0 means
// 50; the cap is 500.
func (s *Store) ListWorkflows(limit int) ([]*Workflow, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := s.db.Query(
		`SELECT id, title, status, nodes_json, created_at, updated_at
		 FROM workflows ORDER BY updated_at DESC, id LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("state: list workflows: %w", err)
	}
	defer rows.Close()
	out := []*Workflow{}
	for rows.Next() {
		w, err := scanWorkflow(rows)
		if err != nil {
			return nil, fmt.Errorf("state: list workflows: %w", err)
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// DeleteWorkflow removes a workflow with its node runs and events
// in one transaction. Callers must ensure it is terminal first.
func (s *Store) DeleteWorkflow(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`DELETE FROM events WHERE workflow_id = ?`,
		`DELETE FROM node_runs WHERE workflow_id = ?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return false, err
		}
	}
	res, err := tx.Exec(`DELETE FROM workflows WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	return true, tx.Commit()
}

// SetWorkflowStatus moves a workflow through the state machine, rejecting
// invalid transitions with ErrInvalidTransition. Setting the current
// status again is a no-op. Every real transition is written to the event
// log before returning (persist-then-act).
func (s *Store) SetWorkflowStatus(id string, status WorkflowStatus) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var cur string
	err := s.db.QueryRow(`SELECT status FROM workflows WHERE id = ?`, id).Scan(&cur)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: workflow %s", ErrNotFound, id)
	}
	if err != nil {
		return fmt.Errorf("state: read workflow status: %w", err)
	}
	if WorkflowStatus(cur) == status {
		return nil
	}
	if !ValidWorkflowTransition(WorkflowStatus(cur), status) {
		return fmt.Errorf("%w: workflow %s %s -> %s", ErrInvalidTransition, id, cur, status)
	}
	if _, err := s.db.Exec(
		`UPDATE workflows SET status = ?, updated_at = ? WHERE id = ?`,
		string(status), fmtTime(time.Now().UTC()), id); err != nil {
		return fmt.Errorf("state: set workflow status: %w", err)
	}
	s.appendEventLocked(id, "", "workflow_status", cur+"->"+string(status))
	return nil
}

// StartNodeRun records a node attempt before any side effect runs
// (persist-then-act, scheme 3.2). Status defaults to running, Attempt to
// 1, StartedAt to now. Re-starting the same RunID, or the same
// (workflow, node, attempt) with the same input hash, is an idempotent
// no-op; a conflicting reuse returns ErrAlreadyExists.
func (s *Store) StartNodeRun(r *NodeRun) error {
	if r == nil || r.RunID == "" || r.WorkflowID == "" || r.NodeID == "" {
		return errors.New("state: run_id, workflow_id and node_id are required")
	}
	if r.Attempt <= 0 {
		r.Attempt = 1
	}
	if r.Status == "" {
		r.Status = NodeStatusRunning
	}
	if _, ok := nodeTransitions[r.Status]; !ok {
		return fmt.Errorf("state: unknown node status %q", r.Status)
	}
	if r.StartedAt == nil {
		now := time.Now().UTC()
		r.StartedAt = &now
	}
	if r.SideEffectState == "" {
		r.SideEffectState = "started"
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	var wfCount int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM workflows WHERE id = ?`, r.WorkflowID).
		Scan(&wfCount); err != nil {
		return fmt.Errorf("state: check workflow: %w", err)
	}
	if wfCount == 0 {
		return fmt.Errorf("%w: workflow %s", ErrNotFound, r.WorkflowID)
	}
	// Idempotency: same run id, or same attempt slot with same input.
	var exRunID, exHash string
	err := s.db.QueryRow(
		`SELECT run_id, input_hash FROM node_runs
		 WHERE run_id = ? OR (workflow_id = ? AND node_id = ? AND attempt = ?)`,
		r.RunID, r.WorkflowID, r.NodeID, r.Attempt).Scan(&exRunID, &exHash)
	switch {
	case err == nil:
		if exHash == r.InputHash {
			return nil
		}
		return fmt.Errorf("%w: node run %s (attempt slot taken with different input)",
			ErrAlreadyExists, exRunID)
	case errors.Is(err, sql.ErrNoRows):
	default:
		return fmt.Errorf("state: check node run: %w", err)
	}
	// Persist finished_at/output/error_code when the caller supplies
	// them: rows created directly in a terminal or suspended state
	// (skipped, awaiting_approval, reconciled succeeded) otherwise
	// lose their envelope, and a later restart would restore the node
	// without the output downstream bindings need.
	var finished, outJSON any
	if r.FinishedAt != nil {
		finished = fmtTime(*r.FinishedAt)
	}
	if r.Output != nil {
		b, err := json.Marshal(r.Output)
		if err != nil {
			return fmt.Errorf("state: encode envelope: %w", err)
		}
		outJSON = string(b)
	}
	if _, err := s.db.Exec(
		`INSERT INTO node_runs(run_id, workflow_id, node_id, attempt, status,
			started_at, finished_at, input_hash, output_json, error_code,
			side_effect_state)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.RunID, r.WorkflowID, r.NodeID, r.Attempt, string(r.Status),
		fmtTime(*r.StartedAt), finished, r.InputHash, outJSON, r.ErrorCode,
		r.SideEffectState); err != nil {
		return fmt.Errorf("state: insert node run: %w", err)
	}
	s.appendEventLocked(r.WorkflowID, r.NodeID, "node_started",
		fmt.Sprintf("run=%s attempt=%d", r.RunID, r.Attempt))
	return nil
}

// FinishNodeRun moves a run to a new status (usually terminal, or
// awaiting_approval / unknown), storing the output envelope and error
// code. The transition is validated against the state machine; finishing
// an already-finished run with the same status is an idempotent no-op,
// with a different status it is ErrInvalidTransition. side_effect_state
// is derived: succeeded->committed, failed/cancelled->failed,
// unknown->unknown, awaiting_approval->started.
func (s *Store) FinishNodeRun(runID string, status NodeStatus, out *Envelope, errCode string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var cur, wfID, nodeID string
	err := s.db.QueryRow(
		`SELECT status, workflow_id, node_id FROM node_runs WHERE run_id = ?`, runID).
		Scan(&cur, &wfID, &nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: node run %s", ErrNotFound, runID)
	}
	if err != nil {
		return fmt.Errorf("state: read node run: %w", err)
	}
	if NodeStatus(cur) == status {
		return nil // idempotent replay of the same finish
	}
	if !ValidNodeTransition(NodeStatus(cur), status) {
		return fmt.Errorf("%w: node run %s %s -> %s", ErrInvalidTransition, runID, cur, status)
	}
	var outJSON any
	if out != nil {
		b, err := json.Marshal(out)
		if err != nil {
			return fmt.Errorf("state: encode envelope: %w", err)
		}
		outJSON = string(b)
	}
	sideEffect := "started"
	switch status {
	case NodeStatusSucceeded:
		sideEffect = "committed"
	case NodeStatusFailed, NodeStatusCancelled, NodeStatusSkipped:
		sideEffect = "failed"
	case NodeStatusUnknown:
		sideEffect = "unknown"
	}
	finished := any(nil)
	if IsTerminalNodeStatus(status) || status == NodeStatusUnknown {
		finished = fmtTime(time.Now().UTC())
	}
	if _, err := s.db.Exec(
		`UPDATE node_runs SET status = ?, finished_at = ?, output_json = ?,
			error_code = ?, side_effect_state = ? WHERE run_id = ?`,
		string(status), finished, outJSON, errCode, sideEffect, runID); err != nil {
		return fmt.Errorf("state: finish node run: %w", err)
	}
	s.appendEventLocked(wfID, nodeID, "node_finished",
		fmt.Sprintf("run=%s %s->%s err=%s", runID, cur, status, errCode))
	return nil
}

// NodeRuns returns all attempts of a workflow, oldest first.
func (s *Store) NodeRuns(workflowID string) ([]*NodeRun, error) {
	rows, err := s.db.Query(
		`SELECT run_id, workflow_id, node_id, attempt, status, started_at,
			finished_at, input_hash, output_json, error_code, side_effect_state
		 FROM node_runs WHERE workflow_id = ?
		 ORDER BY started_at, attempt, run_id`, workflowID)
	if err != nil {
		return nil, fmt.Errorf("state: list node runs: %w", err)
	}
	defer rows.Close()
	out := []*NodeRun{}
	for rows.Next() {
		var r NodeRun
		var status string
		var started, finished, output sql.NullString
		if err := rows.Scan(&r.RunID, &r.WorkflowID, &r.NodeID, &r.Attempt, &status,
			&started, &finished, &r.InputHash, &output, &r.ErrorCode,
			&r.SideEffectState); err != nil {
			return nil, fmt.Errorf("state: scan node run: %w", err)
		}
		r.Status = NodeStatus(status)
		r.StartedAt = parseTime(started)
		r.FinishedAt = parseTime(finished)
		if output.Valid && output.String != "" {
			var env Envelope
			if err := json.Unmarshal([]byte(output.String), &env); err == nil {
				r.Output = &env
			}
		}
		out = append(out, &r)
	}
	return out, rows.Err()
}

// RecoverRunning is the crash-recovery pass run at startup (scheme 16.3):
// every run still marked running may have performed its side effect
// without the receipt reaching disk, so it becomes unknown — never
// auto-rerun — and its workflow is paused for human verification. Returns
// how many runs were moved to unknown.
func (s *Store) RecoverRunning() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT run_id, workflow_id, node_id FROM node_runs WHERE status = ?`,
		string(NodeStatusRunning))
	if err != nil {
		return 0, fmt.Errorf("state: find running runs: %w", err)
	}
	type ref struct{ run, wf, node string }
	var stuck []ref
	for rows.Next() {
		var r ref
		if err := rows.Scan(&r.run, &r.wf, &r.node); err != nil {
			rows.Close()
			return 0, fmt.Errorf("state: scan running run: %w", err)
		}
		stuck = append(stuck, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("state: find running runs: %w", err)
	}
	now := fmtTime(time.Now().UTC())
	paused := map[string]bool{}
	for _, r := range stuck {
		if _, err := s.db.Exec(
			`UPDATE node_runs SET status = ?, finished_at = ?, side_effect_state = 'unknown'
			 WHERE run_id = ? AND status = ?`,
			string(NodeStatusUnknown), now, r.run, string(NodeStatusRunning)); err != nil {
			return 0, fmt.Errorf("state: recover run %s: %w", r.run, err)
		}
		s.appendEventLocked(r.wf, r.node, "node_unknown",
			"run="+r.run+" recovered after restart; human verification required")
		if !paused[r.wf] {
			paused[r.wf] = true
			// Only a running workflow is paused; other states are left
			// alone (e.g. already cancelled by the user).
			if _, err := s.db.Exec(
				`UPDATE workflows SET status = ?, updated_at = ?
				 WHERE id = ? AND status = ?`,
				string(WorkflowStatusPaused), now, r.wf,
				string(WorkflowStatusRunning)); err != nil {
				return 0, fmt.Errorf("state: pause workflow %s: %w", r.wf, err)
			}
		}
	}
	if len(stuck) > 0 {
		s.log.Warn("state_recovered_unknown", "runs", len(stuck))
	}
	return len(stuck), nil
}

// AppendEvent writes one execution-log entry. The log is append-only.
func (s *Store) AppendEvent(workflowID, nodeID, kind, detail string) error {
	if kind == "" {
		return errors.New("state: event kind is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendEventLocked(workflowID, nodeID, kind, detail)
}

// appendEventLocked inserts an event; caller holds s.mu. Internal callers
// ignore the error only where the main write already succeeded — the
// failure is still logged.
func (s *Store) appendEventLocked(workflowID, nodeID, kind, detail string) error {
	_, err := s.db.Exec(
		`INSERT INTO events(workflow_id, node_id, kind, detail, at) VALUES(?, ?, ?, ?, ?)`,
		workflowID, nodeID, kind, detail, fmtTime(time.Now().UTC()))
	if err != nil {
		s.log.Error("state_event_append_failed", "kind", kind, "err", err.Error())
		return fmt.Errorf("state: append event: %w", err)
	}
	return nil
}

// Events returns the most recent limit events of a workflow in
// chronological order, each as a map with keys id, workflow_id, node_id,
// kind, detail, at (RFC3339 string). limit <= 0 means 100, cap 1000.
func (s *Store) Events(workflowID string, limit int) ([]map[string]any, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	rows, err := s.db.Query(
		`SELECT id, workflow_id, node_id, kind, detail, at FROM events
		 WHERE workflow_id = ? ORDER BY id DESC LIMIT ?`, workflowID, limit)
	if err != nil {
		return nil, fmt.Errorf("state: list events: %w", err)
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id int64
		var wf, node, kind, detail, at string
		if err := rows.Scan(&id, &wf, &node, &kind, &detail, &at); err != nil {
			return nil, fmt.Errorf("state: scan event: %w", err)
		}
		level, code, source := obs.Classify(kind, detail)
		out = append(out, map[string]any{
			"id": id, "workflow_id": wf, "node_id": node,
			"kind": kind, "type": kind, "detail": detail, "at": at,
			"level": level, "code": code, "source": source,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("state: list events: %w", err)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}
