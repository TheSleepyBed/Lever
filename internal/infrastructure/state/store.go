// Package state is the workflow-run repository over state.db
// (M12 step 3): it persists the workflow domain aggregates
// (workflow.WorkflowRun / Node / NodeRun) and kernel envelopes;
// the types themselves live in internal/workflow/workflow and
// internal/kernel, schema/opening in infrastructure/database,
// and the single-instance lock in infrastructure/instancelock.
// What remains here is only the SQL implementation and its
// sentinel errors.
package state

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"lever/internal/infrastructure/approvalstore"
	"lever/internal/infrastructure/conversationstore"
	"lever/internal/infrastructure/database"
	"lever/internal/kernel"
	"lever/internal/observability/obs"
	"lever/internal/workflow/workflow"
)

// Sentinel errors returned by Store.
var (
	ErrNotFound          = errors.New("state: not found")
	ErrAlreadyExists     = errors.New("state: already exists with different content")
	ErrInvalidTransition = errors.New("state: invalid status transition")
)

// Store is the workflow/node-run repository over state.db. Schema,
// opening and migration belong to infrastructure/database (M12);
// this package contains no DDL. It uses a rollback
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
	db        *sql.DB      // never nilled (unlocked readers); closed handle errors
	handle    *database.DB // borrowed or owned; ApprovalCards shares it
	owner     *database.DB // non-nil only when Open created the handle
	log       obs.Logger
	mu        sync.Mutex
	closeOnce sync.Once
	closeErr  error
}

type noopLogger struct{}

func (noopLogger) Info(string, ...any)  {}
func (noopLogger) Warn(string, ...any)  {}
func (noopLogger) Error(string, ...any) {}

// Open opens (creating if needed) the database at path through
// infrastructure/database — the same entry the collaboration MCP
// process uses via daemon.OpenCore — and returns a Store owning
// that handle. log may be nil. Pragmas are database.Open's
// durable preset: journal_mode=DELETE (see Store),
// busy_timeout=5000, cache_size=-2000, synchronous=FULL.
func Open(path string, log obs.Logger) (*Store, error) {
	if path == "" {
		return nil, errors.New("state: empty database path")
	}
	handle, err := database.Open(path)
	if err != nil {
		return nil, err
	}
	store := New(handle, log)
	store.owner = handle
	if log != nil {
		log.Info("state_opened", "path", path)
	}
	return store, nil
}

// New returns a Store borrowing an already-open database handle
// (M12 step 2: one handle per process, shared with storage).
// Close on a borrowing Store does not close the handle; the
// opener owns its lifetime. log may be nil.
func New(handle *database.DB, log obs.Logger) *Store {
	if log == nil {
		log = noopLogger{}
	}
	return &Store{db: handle.SQL(), handle: handle, log: log}
}

// ApprovalCards returns the NodeApproval card repository
// over the same shared handle (M12 step 5), so compose can
// wire the approval engine to approval_cards without the
// raw handle escaping infrastructure.
func (s *Store) ApprovalCards(log obs.Logger) *approvalstore.Store {
	return approvalstore.New(s.handle, log)
}

// Conversations returns the canonical conversation-history
// repository over the same shared handle (Phase 1), so
// compose can wire the chat application service without the
// raw handle escaping infrastructure.
func (s *Store) Conversations(log obs.Logger) *conversationstore.Store {
	return conversationstore.New(s.handle, log)
}

// Close releases the handle only when this Store opened it
// (Open); a borrowing Store (New) leaves the shared handle to
// its owner. Safe to call more than once.
func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		if s.owner != nil {
			s.closeErr = s.owner.Close()
		}
	})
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
func (s *Store) CreateWorkflow(w *workflow.WorkflowRun) error {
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
		w.Status = kernel.WorkflowStatusDraft
	}
	// Identity transition is valid exactly for known states.
	if !workflow.ValidWorkflowRunTransition(w.Status, w.Status) {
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
		w.Nodes = []workflow.Node{}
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

func scanWorkflow(row interface{ Scan(...any) error }) (*workflow.WorkflowRun, error) {
	var w workflow.WorkflowRun
	var status, nodesJSON, created, updated string
	if err := row.Scan(&w.ID, &w.Title, &status, &nodesJSON, &created, &updated); err != nil {
		return nil, err
	}
	w.Status = kernel.WorkflowStatus(status)
	if err := json.Unmarshal([]byte(nodesJSON), &w.Nodes); err != nil {
		return nil, fmt.Errorf("state: decode nodes of %s: %w", w.ID, err)
	}
	if w.Nodes == nil {
		w.Nodes = []workflow.Node{}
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
func (s *Store) GetWorkflow(id string) (*workflow.WorkflowRun, error) {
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
func (s *Store) ListWorkflows(limit int) ([]*workflow.WorkflowRun, error) {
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
	out := []*workflow.WorkflowRun{}
	for rows.Next() {
		w, err := scanWorkflow(rows)
		if err != nil {
			return nil, fmt.Errorf("state: list workflows: %w", err)
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// ListWorkflowsByStatus returns every workflow in one of the given
// statuses, oldest-created first, with no row cap. Recovery must use
// this, never ListWorkflows(limit): a non-terminal workflow older
// than the newest `limit` rows would otherwise never be recovered
// and Approve/Cancel would report it unknown while the DB row stays
// non-terminal forever (P2-4).
func (s *Store) ListWorkflowsByStatus(statuses ...kernel.WorkflowStatus) ([]*workflow.WorkflowRun, error) {
	if len(statuses) == 0 {
		return []*workflow.WorkflowRun{}, nil
	}
	placeholders := make([]string, len(statuses))
	args := make([]any, len(statuses))
	for i, st := range statuses {
		placeholders[i] = "?"
		args[i] = string(st)
	}
	rows, err := s.db.Query(
		`SELECT id, title, status, nodes_json, created_at, updated_at
		 FROM workflows WHERE status IN (`+strings.Join(placeholders, ",")+`)
		 ORDER BY created_at ASC, id`, args...)
	if err != nil {
		return nil, fmt.Errorf("state: list workflows by status: %w", err)
	}
	defer rows.Close()
	out := []*workflow.WorkflowRun{}
	for rows.Next() {
		w, err := scanWorkflow(rows)
		if err != nil {
			return nil, fmt.Errorf("state: list workflows by status: %w", err)
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// DeleteWorkflow removes a workflow with its node runs and events
// in one transaction. Callers must ensure it is terminal first.
// Events are dual-dimension (workflow/node rows here, task rows
// via storage): deleting a workflow removes ALL its events,
// including task-dimension rows — retained semantics, locked by
// storage.TestDeleteWorkflowRemovesTaskDimensionEvents (M12
// ownership map §4.3); changing it is a separate behaviour
// change, not a migration detail.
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
func (s *Store) SetWorkflowStatus(id string, status kernel.WorkflowStatus) error {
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
	if kernel.WorkflowStatus(cur) == status {
		return nil
	}
	if !workflow.ValidWorkflowRunTransition(kernel.WorkflowStatus(cur), status) {
		return fmt.Errorf("%w: workflow %s %s -> %s", ErrInvalidTransition, id, cur, status)
	}
	// CAS on the status just read: s.mu only serializes this
	// process, so a second process (stray daemon) could otherwise
	// move the workflow between the read and this write and be
	// silently overwritten — including out of a terminal state.
	res, err := s.db.Exec(
		`UPDATE workflows SET status = ?, updated_at = ? WHERE id = ? AND status = ?`,
		string(status), fmtTime(time.Now().UTC()), id, cur)
	if err != nil {
		return fmt.Errorf("state: set workflow status: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("state: set workflow status: %w", err)
	} else if n == 0 {
		var now string
		if qerr := s.db.QueryRow(`SELECT status FROM workflows WHERE id = ?`, id).
			Scan(&now); qerr != nil {
			return fmt.Errorf("state: set workflow status: %w", qerr)
		}
		if kernel.WorkflowStatus(now) == status {
			return nil // the other writer made the same move
		}
		return fmt.Errorf("%w: workflow %s %s -> %s (concurrent transition)",
			ErrInvalidTransition, id, now, status)
	}
	s.appendEventLocked(id, "", "workflow_status", cur+"->"+string(status))
	return nil
}

// StartNodeRun records a node attempt before any side effect runs
// (persist-then-act, scheme 3.2). Status defaults to running, Attempt to
// 1, StartedAt to now. Re-starting the same RunID, or the same
// (workflow, node, attempt) with the same input hash, is an idempotent
// no-op; a conflicting reuse returns ErrAlreadyExists.
func (s *Store) StartNodeRun(r *workflow.NodeRun) error {
	if r == nil || r.RunID == "" || r.WorkflowID == "" || r.NodeID == "" {
		return errors.New("state: run_id, workflow_id and node_id are required")
	}
	if r.Attempt <= 0 {
		r.Attempt = 1
	}
	if r.Status == "" {
		r.Status = kernel.NodeStatusRunning
	}
	if !workflow.ValidNodeRunTransition(r.Status, r.Status) {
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
func (s *Store) FinishNodeRun(runID string, status kernel.NodeStatus, out *kernel.Envelope, errCode string) error {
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
	if kernel.NodeStatus(cur) == status {
		return nil // idempotent replay of the same finish
	}
	if !workflow.ValidNodeRunTransition(kernel.NodeStatus(cur), status) {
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
	case kernel.NodeStatusSucceeded:
		sideEffect = "committed"
	case kernel.NodeStatusFailed, kernel.NodeStatusCancelled, kernel.NodeStatusSkipped:
		sideEffect = "failed"
	case kernel.NodeStatusUnknown:
		sideEffect = "unknown"
	}
	finished := any(nil)
	if workflow.IsTerminalNodeStatus(status) || status == kernel.NodeStatusUnknown {
		finished = fmtTime(time.Now().UTC())
	}
	// CAS on the status just read (see SetWorkflowStatus): a
	// concurrent finisher in another process must win or lose
	// cleanly, never be overwritten after reaching a terminal state.
	res, err := s.db.Exec(
		`UPDATE node_runs SET status = ?, finished_at = ?, output_json = ?,
			error_code = ?, side_effect_state = ? WHERE run_id = ? AND status = ?`,
		string(status), finished, outJSON, errCode, sideEffect, runID, cur)
	if err != nil {
		return fmt.Errorf("state: finish node run: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("state: finish node run: %w", err)
	} else if n == 0 {
		var now string
		if qerr := s.db.QueryRow(`SELECT status FROM node_runs WHERE run_id = ?`, runID).
			Scan(&now); qerr != nil {
			return fmt.Errorf("state: finish node run: %w", qerr)
		}
		if kernel.NodeStatus(now) == status {
			return nil // the other writer made the same move
		}
		return fmt.Errorf("%w: node run %s %s -> %s (concurrent transition)",
			ErrInvalidTransition, runID, now, status)
	}
	s.appendEventLocked(wfID, nodeID, "node_finished",
		fmt.Sprintf("run=%s %s->%s err=%s", runID, cur, status, errCode))
	return nil
}

// NodeRuns returns all attempts of a workflow, oldest first.
func (s *Store) NodeRuns(workflowID string) ([]*workflow.NodeRun, error) {
	rows, err := s.db.Query(
		`SELECT run_id, workflow_id, node_id, attempt, status, started_at,
			finished_at, input_hash, output_json, error_code, side_effect_state
		 FROM node_runs WHERE workflow_id = ?
		 ORDER BY started_at, attempt, run_id`, workflowID)
	if err != nil {
		return nil, fmt.Errorf("state: list node runs: %w", err)
	}
	defer rows.Close()
	out := []*workflow.NodeRun{}
	for rows.Next() {
		var r workflow.NodeRun
		var status string
		var started, finished, output sql.NullString
		if err := rows.Scan(&r.RunID, &r.WorkflowID, &r.NodeID, &r.Attempt, &status,
			&started, &finished, &r.InputHash, &output, &r.ErrorCode,
			&r.SideEffectState); err != nil {
			return nil, fmt.Errorf("state: scan node run: %w", err)
		}
		r.Status = kernel.NodeStatus(status)
		r.StartedAt = parseTime(started)
		r.FinishedAt = parseTime(finished)
		if output.Valid && output.String != "" {
			var env kernel.Envelope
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
		string(kernel.NodeStatusRunning))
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
			string(kernel.NodeStatusUnknown), now, r.run, string(kernel.NodeStatusRunning)); err != nil {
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
				string(kernel.WorkflowStatusPaused), now, r.wf,
				string(kernel.WorkflowStatusRunning)); err != nil {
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
