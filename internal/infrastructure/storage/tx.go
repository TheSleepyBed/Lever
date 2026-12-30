package storage

// M12 step 6: TaskApproval transactions. Suspending a task
// for approval, deciding it, and cancelling it each commit
// the approval row(s), the task transition and the event in
// one BEGIN IMMEDIATE transaction, so approval state and
// task state can never diverge across processes: no
// waiting task without a pending card, no pending orphan
// row, no decided row in front of a still-waiting task.
//
// Tx is the transaction-scoped repository the Task Engine
// orchestrates through InTx. Inside the callback only Tx
// methods may be used — the pool has one connection, so
// calling DB methods would deadlock until busy_timeout.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"lever/internal/infrastructure/database"
)

// Tx is one BEGIN IMMEDIATE transaction over tasks /
// approvals / events.
type Tx struct {
	q database.Querier
}

// InTx runs fn in one BEGIN IMMEDIATE transaction; an error
// rolls every write back.
func (d *DB) InTx(fn func(tx *Tx) error) error {
	return d.handle.InTx(func(q database.Querier) error {
		return fn(&Tx{q: q})
	})
}

func getTask(ctx context.Context, q database.Querier, id string) (*Task, error) {
	t, err := scanTask(q.QueryRowContext(ctx,
		`SELECT `+taskCols+` FROM tasks WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return t, err
}

// GetTask reads the task inside the transaction (the write
// lock is held, so the status cannot change under the
// caller — the basis for count/state validation).
func (tx *Tx) GetTask(id string) (*Task, error) {
	return getTask(context.Background(), tx.q, id)
}

func transitionTask(ctx context.Context, q database.Querier,
	id, from, to string, set map[string]any) (bool, error) {
	allowed := map[string]bool{
		"result_json": true, "error_code": true, "usage_json": true,
		"approved": true, "cancel_requested": true,
	}
	query := `UPDATE tasks SET status = ?, updated_at = ?`
	args := []any{to, nowStr()}
	if to == "running" || to == "planning" {
		query += `, started_at = COALESCE(started_at, ?)`
		args = append(args, nowStr())
	}
	switch to {
	case "completed", "failed", "cancelled":
		query += `, finished_at = ?`
		args = append(args, nowStr())
	}
	for col, v := range set {
		if !allowed[col] {
			return false, fmt.Errorf("storage: TransitionTask column %q not allowed", col)
		}
		query += `, ` + col + ` = ?`
		args = append(args, v)
	}
	query += ` WHERE id = ? AND status = ?`
	args = append(args, id, from)
	res, err := q.ExecContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// TransitionTask is the CAS task transition inside the
// transaction.
func (tx *Tx) TransitionTask(id, from, to string, set map[string]any) (bool, error) {
	return transitionTask(context.Background(), tx.q, id, from, to, set)
}

func setCancelRequested(ctx context.Context, q database.Querier, id string) error {
	_, err := q.ExecContext(ctx,
		`UPDATE tasks SET cancel_requested = 1, updated_at = ? WHERE id = ?`,
		nowStr(), id)
	return err
}

// SetCancelRequested flags the task inside the transaction.
func (tx *Tx) SetCancelRequested(id string) error {
	return setCancelRequested(context.Background(), tx.q, id)
}

func createApproval(ctx context.Context, q database.Querier, a *Approval) error {
	_, err := q.ExecContext(ctx, `INSERT INTO approvals
		(id, task_id, workflow_id, level, subject, detail, status, created_at)
		VALUES (?, ?, ?, ?, ?, ?, 'pending', ?)`,
		a.ID, a.TaskID, a.WorkflowID, a.Level, a.Subject, a.Detail, nowStr())
	return err
}

// CreateApproval inserts a pending task-approval row inside
// the transaction.
func (tx *Tx) CreateApproval(a *Approval) error {
	return createApproval(context.Background(), tx.q, a)
}

func validApprovalDecision(status string) bool {
	return status == "approved" || status == "rejected" ||
		status == "expired" || status == "cancelled"
}

func decideApprovalsByTask(ctx context.Context, q database.Querier,
	taskID, status, by string) (int, error) {
	if !validApprovalDecision(status) {
		return 0, fmt.Errorf("storage: bad approval status %q", status)
	}
	res, err := q.ExecContext(ctx, `UPDATE approvals SET status = ?, decided_by = ?, decided_at = ?
		WHERE task_id = ? AND status = 'pending'`, status, by, nowStr(), taskID)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// DecideApprovalsByTask decides every pending row for the
// task inside the transaction and returns the count — the
// caller validates it (0 while the task is still waiting
// is an inconsistency, not a silent success).
func (tx *Tx) DecideApprovalsByTask(taskID, status, by string) (int, error) {
	return decideApprovalsByTask(context.Background(), tx.q, taskID, status, by)
}

func decideApproval(ctx context.Context, q database.Querier,
	id, status, by string) (bool, error) {
	if !validApprovalDecision(status) {
		return false, fmt.Errorf("storage: bad approval status %q", status)
	}
	res, err := q.ExecContext(ctx, `UPDATE approvals SET status = ?, decided_by = ?, decided_at = ?
		WHERE id = ? AND status = 'pending'`, status, by, nowStr(), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// DecideApproval decides one pending row inside the
// transaction.
func (tx *Tx) DecideApproval(id, status, by string) (bool, error) {
	return decideApproval(context.Background(), tx.q, id, status, by)
}

func appendEvent(ctx context.Context, q database.Querier,
	taskID, workflowID, kind, detail string) error {
	_, err := q.ExecContext(ctx,
		`INSERT INTO events (task_id, workflow_id, kind, detail, at) VALUES (?, ?, ?, ?, ?)`,
		taskID, workflowID, kind, detail, nowStr())
	return err
}

// AppendEvent records the event inside the transaction, so
// the audit row commits or rolls back with the state change
// it describes.
func (tx *Tx) AppendEvent(taskID, workflowID, kind, detail string) error {
	return appendEvent(context.Background(), tx.q, taskID, workflowID, kind, detail)
}

// DeleteTaskRows removes the task with its events inside the
// transaction (task_steps was dropped in migration v5). Approval rows are kept (decided
// history); the caller cancels pending ones in the same
// transaction first.
func (tx *Tx) DeleteTaskRows(id string) (bool, error) {
	ctx := context.Background()
	for _, query := range []string{
		`DELETE FROM events WHERE task_id = ?`,
	} {
		if _, err := tx.q.ExecContext(ctx, query, id); err != nil {
			return false, err
		}
	}
	res, err := tx.q.ExecContext(ctx, `DELETE FROM tasks WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}
