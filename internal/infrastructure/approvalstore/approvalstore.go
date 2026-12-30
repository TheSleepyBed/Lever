// Package approvalstore is the DB repository for NodeApproval
// cards (M12 step 5): approval_cards in state.db is the
// single persistent fact source, replacing approvals.json
// (whose import and retained read-compat live in
// infrastructure/database and infrastructure/registrystore).
//
// It implements policy/approval's consumer-side AtomicStore:
// create-or-refresh and decisions are compare-and-swap
// statements, so the daemon and any other process opening
// the same database produce exactly one decision winner.
// DecideWithNodeRun additionally commits the card decision
// and the suspended node's node_runs/workflows transition in
// one BEGIN IMMEDIATE transaction — a failure anywhere rolls
// the card back to pending, retryable, instead of stranding
// a decided card in front of a still-suspended node.
//
// Schema belongs to infrastructure/database; this package
// contains no DDL.
package approvalstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"lever/internal/infrastructure/database"
	"lever/internal/kernel"
	"lever/internal/observability/obs"
	"lever/internal/policy/approval"
)

// Store is the approval_cards repository over the shared
// database handle. It borrows the handle; the opener owns
// its lifetime.
type Store struct {
	handle *database.DB
	db     *sql.DB
	log    obs.Logger
}

func New(handle *database.DB, log obs.Logger) *Store {
	return &Store{handle: handle, db: handle.SQL(), log: obs.OrNop(log)}
}

const cardCols = `id, workflow_id, node_id, title, detail, risk, scope,
	files_json, commands_json, hash, content_hash, role, action, path,
	budget, reversible, status, created_at, expires_at, decided_at,
	decided_by, reason`

func fmtTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func parseTime(v sql.NullString) time.Time {
	if !v.Valid || v.String == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, v.String)
	if err != nil {
		return time.Time{}
	}
	return t
}

func scanCard(row interface{ Scan(...any) error }) (*approval.Request, error) {
	var r approval.Request
	var filesJSON, commandsJSON, created, status string
	var expires, decided sql.NullString
	var reversible int
	err := row.Scan(&r.ID, &r.WorkflowID, &r.NodeID, &r.Title, &r.Detail,
		&r.Risk, &r.Scope, &filesJSON, &commandsJSON, &r.Hash,
		&r.ContentHash, &r.Role, &r.Action, &r.Path, &r.Budget,
		&reversible, &status, &created, &expires, &decided,
		&r.DecidedBy, &r.Reason)
	if err != nil {
		return nil, err
	}
	r.Status = approval.Status(status)
	r.Reversible = reversible != 0
	r.CreatedAt = parseTime(sql.NullString{String: created, Valid: true})
	r.ExpiresAt = parseTime(expires)
	r.DecidedAt = parseTime(decided)
	if filesJSON != "" && filesJSON != "[]" {
		_ = json.Unmarshal([]byte(filesJSON), &r.Files)
	}
	if commandsJSON != "" && commandsJSON != "[]" {
		_ = json.Unmarshal([]byte(commandsJSON), &r.Commands)
	}
	return &r, nil
}

func getCard(ctx context.Context, q database.Querier, id string) (*approval.Request, bool, error) {
	r, err := scanCard(q.QueryRowContext(ctx,
		`SELECT `+cardCols+` FROM approval_cards WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("approvalstore: get card: %w", err)
	}
	return r, true, nil
}

// Get returns one card.
func (s *Store) Get(id string) (*approval.Request, bool, error) {
	return getCard(context.Background(), s.db, id)
}

// List returns cards in creation order ("" = all statuses),
// matching the legacy JSON store's ordering.
func (s *Store) List(status approval.Status) ([]*approval.Request, error) {
	q := `SELECT ` + cardCols + ` FROM approval_cards`
	args := []any{}
	if status != "" {
		q += ` WHERE status = ?`
		args = append(args, string(status))
	}
	q += ` ORDER BY created_at ASC, id ASC`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("approvalstore: list cards: %w", err)
	}
	defer rows.Close()
	var out []*approval.Request
	for rows.Next() {
		r, err := scanCard(rows)
		if err != nil {
			return nil, fmt.Errorf("approvalstore: list cards: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func cardArgs(r *approval.Request) []any {
	filesJSON, _ := json.Marshal(orEmpty(r.Files))
	commandsJSON, _ := json.Marshal(orEmpty(r.Commands))
	var expires, decided any
	if !r.ExpiresAt.IsZero() {
		expires = fmtTime(r.ExpiresAt)
	}
	if !r.DecidedAt.IsZero() {
		decided = fmtTime(r.DecidedAt)
	}
	reversible := 0
	if r.Reversible {
		reversible = 1
	}
	return []any{r.ID, r.WorkflowID, r.NodeID, r.Title, r.Detail, r.Risk,
		r.Scope, string(filesJSON), string(commandsJSON), r.Hash,
		r.ContentHash, r.Role, r.Action, r.Path, r.Budget, reversible,
		string(r.Status), fmtTime(r.CreatedAt), expires, decided,
		r.DecidedBy, r.Reason}
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

const insertCardSQL = `INSERT INTO approval_cards
	(id, workflow_id, node_id, title, detail, risk, scope, files_json,
	 commands_json, hash, content_hash, role, action, path, budget,
	 reversible, status, created_at, expires_at, decided_at,
	 decided_by, reason)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// pruneLocked keeps the store bounded like the legacy JSON
// store: at most 500 cards, oldest decided dropped first,
// pending never dropped. Runs inside the caller's
// transaction.
func pruneLocked(ctx context.Context, q database.Querier) error {
	var total int
	if err := q.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM approval_cards`).Scan(&total); err != nil {
		return err
	}
	if total <= 500 {
		return nil
	}
	_, err := q.ExecContext(ctx, `DELETE FROM approval_cards WHERE id IN
		(SELECT id FROM approval_cards WHERE status <> 'pending'
		 ORDER BY created_at ASC, id ASC LIMIT ?)`, total-500)
	return err
}

// Put is the legacy Store write, kept for interface
// compatibility: an upsert that can refresh a pending card
// or record its decision, but never overwrite a terminal
// card with different content. The engine's atomic path
// (CreateOrRefresh/TransitionCAS) is what production uses.
func (s *Store) Put(r *approval.Request) error {
	ctx := context.Background()
	return s.handle.InTx(func(q database.Querier) error {
		existing, found, err := getCard(ctx, q, r.ID)
		if err != nil {
			return err
		}
		if !found {
			if _, err := q.ExecContext(ctx, insertCardSQL, cardArgs(r)...); err != nil {
				return fmt.Errorf("approvalstore: put card: %w", err)
			}
			return pruneLocked(ctx, q)
		}
		if existing.Status != approval.StatusPending && existing.Status != r.Status {
			return fmt.Errorf("approval: request %q already %s: %w",
				r.ID, existing.Status, approval.ErrIllegalTransition)
		}
		args := cardArgs(r)
		// UPDATE every column except the id key.
		if _, err := q.ExecContext(ctx, `UPDATE approval_cards SET
			workflow_id=?, node_id=?, title=?, detail=?, risk=?, scope=?,
			files_json=?, commands_json=?, hash=?, content_hash=?, role=?,
			action=?, path=?, budget=?, reversible=?, status=?,
			created_at=?, expires_at=?, decided_at=?, decided_by=?, reason=?
			WHERE id=?`, append(args[1:], r.ID)...); err != nil {
			return fmt.Errorf("approvalstore: put card: %w", err)
		}
		return pruneLocked(ctx, q)
	})
}

// CreateOrRefresh implements approval.AtomicStore.
func (s *Store) CreateOrRefresh(req *approval.Request) (*approval.Request, error) {
	ctx := context.Background()
	var stored *approval.Request
	err := s.handle.InTx(func(q database.Querier) error {
		var err error
		stored, err = createOrRefresh(ctx, q, req)
		if err != nil {
			return err
		}
		return pruneLocked(ctx, q)
	})
	if err != nil {
		// Terminal-conflict returns the existing card with
		// the error, mirroring Engine.Create's contract; the
		// transaction rolled back, nothing was written.
		if stored != nil && errors.Is(err, approval.ErrIllegalTransition) {
			return stored, err
		}
		return nil, err
	}
	return stored, nil
}

func createOrRefresh(ctx context.Context, q database.Querier, req *approval.Request) (*approval.Request, error) {
	existing, found, err := getCard(ctx, q, req.ID)
	if err != nil {
		return nil, err
	}
	if found {
		if existing.Status != approval.StatusPending {
			return existing, fmt.Errorf("approval: request %q already %s: %w",
				req.ID, existing.Status, approval.ErrIllegalTransition)
		}
		// Refresh content, keep original creation/expiry —
		// conditional on still-pending so a decision in
		// another process cannot be overwritten. (We hold
		// BEGIN IMMEDIATE, so the read above is already
		// serialized; the WHERE keeps the CAS honest if
		// this is ever called outside a transaction.)
		cp := *req
		cp.CreatedAt = existing.CreatedAt
		cp.ExpiresAt = existing.ExpiresAt
		cp.Status = approval.StatusPending
		cp.DecidedAt = time.Time{}
		cp.DecidedBy = existing.DecidedBy
		cp.Reason = existing.Reason
		args := cardArgs(&cp)
		res, err := q.ExecContext(ctx, `UPDATE approval_cards SET
			workflow_id=?, node_id=?, title=?, detail=?, risk=?, scope=?,
			files_json=?, commands_json=?, hash=?, content_hash=?, role=?,
			action=?, path=?, budget=?, reversible=?, status=?,
			created_at=?, expires_at=?, decided_at=?, decided_by=?, reason=?
			WHERE id=? AND status='pending'`, append(args[1:], req.ID)...)
		if err != nil {
			return nil, fmt.Errorf("approvalstore: refresh card: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			now, _, gerr := getCard(ctx, q, req.ID)
			if gerr != nil {
				return nil, gerr
			}
			return now, fmt.Errorf("approval: request %q already %s: %w",
				req.ID, now.Status, approval.ErrIllegalTransition)
		}
		return &cp, nil
	}
	// One pending card per (workflow,node): the partial
	// unique index is the cross-process arbiter; check first
	// for a readable error naming the holder.
	var holder string
	err = q.QueryRowContext(ctx, `SELECT id FROM approval_cards
		WHERE workflow_id = ? AND node_id = ? AND status = 'pending'`,
		req.WorkflowID, req.NodeID).Scan(&holder)
	if err == nil {
		return nil, fmt.Errorf("approval: node %s/%s already has pending request %q",
			req.WorkflowID, req.NodeID, holder)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("approvalstore: check pending card: %w", err)
	}
	cp := *req
	cp.Status = approval.StatusPending
	if _, err := q.ExecContext(ctx, insertCardSQL, cardArgs(&cp)...); err != nil {
		return nil, fmt.Errorf("approvalstore: create card: %w", err)
	}
	return &cp, nil
}

// TransitionCAS implements approval.AtomicStore: one UPDATE
// ... WHERE status='pending' decides the winner.
func (s *Store) TransitionCAS(id string, to approval.Status, by, reason string, at time.Time) (*approval.Request, bool, error) {
	ctx := context.Background()
	var card *approval.Request
	won := false
	err := s.handle.InTx(func(q database.Querier) error {
		var err error
		card, won, err = transitionCAS(ctx, q, id, to, by, reason, at)
		if err != nil || !won {
			return err
		}
		return pruneLocked(ctx, q)
	})
	return card, won, err
}

func transitionCAS(ctx context.Context, q database.Querier, id string, to approval.Status, by, reason string, at time.Time) (*approval.Request, bool, error) {
	res, err := q.ExecContext(ctx, `UPDATE approval_cards
		SET status = ?, decided_by = ?, reason = ?, decided_at = ?
		WHERE id = ? AND status = 'pending'`,
		string(to), by, reason, fmtTime(at), id)
	if err != nil {
		return nil, false, fmt.Errorf("approvalstore: decide card: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, false, err
	}
	card, found, err := getCard(ctx, q, id)
	if err != nil {
		return nil, false, err
	}
	if !found {
		return nil, false, nil
	}
	return card, n == 1, nil
}

// NodeRunTransition describes the suspended node's persisted
// transition that must commit together with the card
// decision. It is computed by the scheduler (PlanApprove),
// which owns node semantics; this repository only executes
// it as CAS updates.
type NodeRunTransition struct {
	WorkflowID string
	NodeID     string
	// From is the acceptable current latest-run status
	// (awaiting_approval or unknown). A latest run in any
	// other status aborts the transaction (another writer
	// already resolved the node); a missing run row is
	// tolerated (the suspension receipt itself failed to
	// persist — the card decision still stands and recovery
	// re-asks rather than executing unapproved).
	From kernel.NodeStatus
	// To is the run status after the decision: succeeded
	// (approval-type node approved), ready (approved for
	// re-execution; recovery restores it as approved-pending),
	// cancelled (rejected) or failed (unknown rejected).
	To kernel.NodeStatus
	// Output, when non-nil, replaces output_json; nil keeps
	// the suspension envelope as history.
	Output    *kernel.Envelope
	ErrorCode string
	// WorkflowTo, when non-empty, moves the workflow row to
	// it from any non-terminal status (already-there is
	// fine; a terminal workflow aborts unless it already
	// equals WorkflowTo).
	WorkflowTo kernel.WorkflowStatus
	// CancelOtherRuns cancels every other node's latest
	// awaiting/ready run (workflow rejection finalises the
	// whole workflow).
	CancelOtherRuns bool
}

// DecideWithNodeRun commits a card decision and the node's
// persisted transition in one BEGIN IMMEDIATE transaction.
// create, when non-nil, is inserted as a pending card first
// if the id does not exist yet (scheduler-only suspension:
// the history card and its decision land together, never
// decision-first-history-maybe). Exactly one concurrent
// caller wins; losers get the winning card with won=false
// and nothing of theirs is written. Any transition mismatch
// rolls the whole transaction back, leaving the card
// pending and retryable.
func (s *Store) DecideWithNodeRun(cardID string, create *approval.Request,
	to approval.Status, by, reason string, at time.Time,
	tr NodeRunTransition) (card *approval.Request, won bool, err error) {
	ctx := context.Background()
	err = s.handle.InTx(func(q database.Querier) error {
		if create != nil {
			if _, found, gerr := getCard(ctx, q, cardID); gerr != nil {
				return gerr
			} else if !found {
				cp := *create
				cp.Status = approval.StatusPending
				if _, ierr := q.ExecContext(ctx, insertCardSQL, cardArgs(&cp)...); ierr != nil {
					return fmt.Errorf("approvalstore: create decision card: %w", ierr)
				}
			}
		}
		var cerr error
		card, won, cerr = transitionCAS(ctx, q, cardID, to, by, reason, at)
		if cerr != nil {
			return cerr
		}
		if card == nil {
			return fmt.Errorf("approval: request %q not found", cardID)
		}
		if !won {
			return nil // first decision stands; write nothing
		}
		if err := applyNodeRunTransition(ctx, q, tr, at); err != nil {
			return err
		}
		return pruneLocked(ctx, q)
	})
	if err != nil {
		return nil, false, err
	}
	return card, won, nil
}

// CancelCardWithNodeRun withdraws a pending card and, only
// if this call won the card, cancels the node's suspended
// run and (when still non-terminal) the workflow — the
// CancelFor path racing a decision: if the decision won,
// the run/workflow are left exactly as the decision left
// them.
func (s *Store) CancelCardWithNodeRun(cardID string, at time.Time) (card *approval.Request, won bool, err error) {
	ctx := context.Background()
	err = s.handle.InTx(func(q database.Querier) error {
		existing, found, gerr := getCard(ctx, q, cardID)
		if gerr != nil {
			return gerr
		}
		if !found {
			return fmt.Errorf("approval: request %q not found", cardID)
		}
		var cerr error
		card, won, cerr = transitionCAS(ctx, q, cardID,
			approval.StatusCancelled, existing.DecidedBy, existing.Reason, at)
		if cerr != nil || !won {
			return cerr
		}
		// Node run: cancel the latest suspended/approved-ready
		// run if there is one; terminal runs stay history.
		if _, err := q.ExecContext(ctx, `UPDATE node_runs
			SET status = 'cancelled', finished_at = ?,
				error_code = 'cancelled', side_effect_state = 'failed'
			WHERE run_id = (SELECT run_id FROM node_runs
				WHERE workflow_id = ? AND node_id = ?
				ORDER BY attempt DESC LIMIT 1)
			  AND status IN ('awaiting_approval', 'ready')`,
			fmtTime(at), existing.WorkflowID, existing.NodeID); err != nil {
			return fmt.Errorf("approvalstore: cancel node run: %w", err)
		}
		if _, err := q.ExecContext(ctx, `UPDATE workflows
			SET status = 'cancelled', updated_at = ?
			WHERE id = ? AND status NOT IN ('completed', 'cancelled', 'failed')`,
			fmtTime(at), existing.WorkflowID); err != nil {
			return fmt.Errorf("approvalstore: cancel workflow: %w", err)
		}
		return pruneLocked(ctx, q)
	})
	if err != nil {
		return nil, false, err
	}
	return card, won, nil
}

func applyNodeRunTransition(ctx context.Context, q database.Querier, tr NodeRunTransition, at time.Time) error {
	var runID, status string
	err := q.QueryRowContext(ctx, `SELECT run_id, status FROM node_runs
		WHERE workflow_id = ? AND node_id = ?
		ORDER BY attempt DESC LIMIT 1`, tr.WorkflowID, tr.NodeID).Scan(&runID, &status)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// No suspension receipt persisted; see NodeRunTransition.From.
	case err != nil:
		return fmt.Errorf("approvalstore: read node run: %w", err)
	default:
		if kernel.NodeStatus(status) != tr.From {
			return fmt.Errorf("approvalstore: node %s/%s run is %s, not %s; decision rolled back",
				tr.WorkflowID, tr.NodeID, status, tr.From)
		}
		var finished any
		sideEffect := "started"
		switch tr.To {
		case kernel.NodeStatusSucceeded:
			finished, sideEffect = fmtTime(at), "committed"
		case kernel.NodeStatusFailed, kernel.NodeStatusCancelled:
			finished, sideEffect = fmtTime(at), "failed"
		}
		query := `UPDATE node_runs SET status = ?, finished_at = ?,
			error_code = ?, side_effect_state = ?`
		args := []any{string(tr.To), finished, tr.ErrorCode, sideEffect}
		if tr.Output != nil {
			raw, merr := json.Marshal(tr.Output)
			if merr != nil {
				return fmt.Errorf("approvalstore: encode node output: %w", merr)
			}
			query += `, output_json = ?`
			args = append(args, string(raw))
		}
		query += ` WHERE run_id = ? AND status = ?`
		args = append(args, runID, string(tr.From))
		res, err := q.ExecContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("approvalstore: transition node run: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return fmt.Errorf("approvalstore: node %s/%s run changed concurrently; decision rolled back",
				tr.WorkflowID, tr.NodeID)
		}
	}
	if tr.CancelOtherRuns {
		// Latest attempt per other node only: older attempts
		// are history and stay as they finished.
		rows, err := q.QueryContext(ctx, `SELECT node_id, run_id, status
			FROM node_runs WHERE workflow_id = ? AND node_id <> ?
			ORDER BY node_id ASC, attempt DESC`, tr.WorkflowID, tr.NodeID)
		if err != nil {
			return fmt.Errorf("approvalstore: list other node runs: %w", err)
		}
		seen := map[string]bool{}
		var cancelIDs []string
		for rows.Next() {
			var nodeID, runID, status string
			if err := rows.Scan(&nodeID, &runID, &status); err != nil {
				rows.Close()
				return err
			}
			if seen[nodeID] {
				continue
			}
			seen[nodeID] = true
			if status == "awaiting_approval" || status == "ready" {
				cancelIDs = append(cancelIDs, runID)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, runID := range cancelIDs {
			if _, err := q.ExecContext(ctx, `UPDATE node_runs
				SET status = 'cancelled', finished_at = ?,
					error_code = 'cancelled', side_effect_state = 'failed'
				WHERE run_id = ? AND status IN ('awaiting_approval', 'ready')`,
				fmtTime(at), runID); err != nil {
				return fmt.Errorf("approvalstore: cancel other node run: %w", err)
			}
		}
	}
	if tr.WorkflowTo != "" {
		var wfStatus string
		err := q.QueryRowContext(ctx,
			`SELECT status FROM workflows WHERE id = ?`, tr.WorkflowID).Scan(&wfStatus)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			// Workflow row absent (partial assembly): the
			// scheduler memory remains authoritative.
		case err != nil:
			return fmt.Errorf("approvalstore: read workflow: %w", err)
		case kernel.WorkflowStatus(wfStatus) == tr.WorkflowTo:
			// Already there.
		case wfStatus == "completed" || wfStatus == "cancelled" || wfStatus == "failed":
			return fmt.Errorf("approvalstore: workflow %s is %s; decision rolled back",
				tr.WorkflowID, wfStatus)
		default:
			res, err := q.ExecContext(ctx, `UPDATE workflows
				SET status = ?, updated_at = ? WHERE id = ? AND status = ?`,
				string(tr.WorkflowTo), fmtTime(at), tr.WorkflowID, wfStatus)
			if err != nil {
				return fmt.Errorf("approvalstore: transition workflow: %w", err)
			}
			if n, _ := res.RowsAffected(); n != 1 {
				return fmt.Errorf("approvalstore: workflow %s changed concurrently; decision rolled back",
					tr.WorkflowID)
			}
		}
	}
	return nil
}

// SortedCards is a small helper for tests/diagnostics:
// pending cards for one node, newest first.
func (s *Store) PendingForNode(workflowID, nodeID string) ([]*approval.Request, error) {
	pending, err := s.List(approval.StatusPending)
	if err != nil {
		return nil, err
	}
	var out []*approval.Request
	for _, r := range pending {
		if r.WorkflowID == workflowID && r.NodeID == nodeID {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}
