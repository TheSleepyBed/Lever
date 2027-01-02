package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Task is one dispatchable unit of work. Status values are owned by
// internal/task; storage treats them as opaque strings except for
// the claim/recovery queries below, which name them explicitly.
type Task struct {
	ID         string `json:"id"`
	Seq        int64  `json:"seq"`
	ParentID   string `json:"parent_id,omitempty"`
	WorkflowID string `json:"workflow_id,omitempty"`
	// ConversationID binds the task to the main-agent
	// conversation that dispatched it (Phase 1; '' = legacy
	// or unbound dispatch).
	ConversationID  string     `json:"conversation_id,omitempty"`
	Role            string     `json:"role,omitempty"`
	Title           string     `json:"title,omitempty"`
	Objective       string     `json:"objective"`
	Context         string     `json:"context,omitempty"`
	Status          string     `json:"status"`
	Approved        bool       `json:"approved,omitempty"`
	CancelRequested bool       `json:"cancel_requested,omitempty"`
	IdempotencyKey  string     `json:"idempotency_key,omitempty"`
	ResultJSON      string     `json:"result_json,omitempty"`
	ErrorCode       string     `json:"error_code,omitempty"`
	UsageJSON       string     `json:"usage_json,omitempty"`
	TimeoutMs       int        `json:"timeout_ms,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
	StartedAt       *time.Time `json:"started_at,omitempty"`
	FinishedAt      *time.Time `json:"finished_at,omitempty"`
}

const taskCols = `id, seq, parent_id, workflow_id, conversation_id, role, title, objective, context,
	status, approved, cancel_requested, idempotency_key, result_json, error_code,
	usage_json, timeout_ms, created_at, updated_at, started_at, finished_at`

func scanTask(row interface{ Scan(...any) error }) (*Task, error) {
	var t Task
	var approved, cancel int
	var created, updated string
	var started, finished sql.NullString
	err := row.Scan(&t.ID, &t.Seq, &t.ParentID, &t.WorkflowID, &t.ConversationID, &t.Role, &t.Title,
		&t.Objective, &t.Context, &t.Status, &approved, &cancel, &t.IdempotencyKey,
		&t.ResultJSON, &t.ErrorCode, &t.UsageJSON, &t.TimeoutMs, &created, &updated,
		&started, &finished)
	if err != nil {
		return nil, err
	}
	t.Approved, t.CancelRequested = approved != 0, cancel != 0
	if p := parseTime(sql.NullString{String: created, Valid: true}); p != nil {
		t.CreatedAt = *p
	}
	if p := parseTime(sql.NullString{String: updated, Valid: true}); p != nil {
		t.UpdatedAt = *p
	}
	t.StartedAt, t.FinishedAt = parseTime(started), parseTime(finished)
	return &t, nil
}

// CreateTask inserts a task, assigning the next FIFO sequence number
// atomically. A duplicate idempotency key returns the existing task
// with created=false (safe resubmission).
//
// Insert-first with ON CONFLICT DO NOTHING, then re-read: d.mu only
// serializes this process, and the daemon + collab-mcp process share
// the file, so a check-then-insert let both pass the idempotency
// check and the loser got a raw unique-index error instead of the
// existing task (P2-10). The unique indexes (id, idempotency_key)
// are the cross-process arbiter.
func (d *DB) CreateTask(t *Task) (created bool, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := nowStr()
	res, err := d.db.Exec(`INSERT INTO tasks
		(id, seq, parent_id, workflow_id, conversation_id, role, title, objective, context, status,
		 approved, idempotency_key, timeout_ms, created_at, updated_at)
		VALUES (?, (SELECT COALESCE(MAX(seq),0)+1 FROM tasks), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT DO NOTHING`,
		t.ID, t.ParentID, t.WorkflowID, t.ConversationID, t.Role, t.Title, t.Objective, t.Context,
		t.Status, boolInt(t.Approved), t.IdempotencyKey, t.TimeoutMs, now, now)
	if err != nil {
		return false, fmt.Errorf("storage: create task: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("storage: create task: %w", err)
	}
	if n == 0 {
		// Lost a unique-index race: same idempotency key means a
		// safe resubmission of the winner's task; same id with no
		// (or a different) key is a genuine id collision.
		if t.IdempotencyKey != "" {
			if existing, gerr := d.getTaskByIdempotency(t.IdempotencyKey); gerr == nil {
				*t = *existing
				return false, nil
			} else if !errors.Is(gerr, ErrNotFound) {
				return false, gerr
			}
		}
		return false, fmt.Errorf("storage: create task: id %q already exists", t.ID)
	}
	got, err := d.GetTask(t.ID)
	if err != nil {
		return false, err
	}
	*t = *got
	return true, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (d *DB) getTaskByIdempotency(key string) (*Task, error) {
	t, err := scanTask(d.db.QueryRow(`SELECT `+taskCols+` FROM tasks WHERE idempotency_key = ?`, key))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return t, err
}

func (d *DB) GetTask(id string) (*Task, error) {
	return getTask(context.Background(), d.db, id)
}

// UpdateTaskTitle rewrites a task's title only. This is the
// exact update the API handler used to run as bare SQL
// (migration M2); updated_at is deliberately not touched, as
// before.
func (d *DB) UpdateTaskTitle(id, title string) error {
	_, err := d.db.Exec(`UPDATE tasks SET title=? WHERE id=?`, title, id)
	return err
}

// UpdateTaskContext rewrites a task's context only; see
// UpdateTaskTitle.
func (d *DB) UpdateTaskContext(id, context string) error {
	_, err := d.db.Exec(`UPDATE tasks SET context=? WHERE id=?`, context, id)
	return err
}

func (d *DB) ListTasks(status string, limit int) ([]*Task, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	q := `SELECT ` + taskCols + ` FROM tasks`
	args := []any{}
	if status != "" {
		q += ` WHERE status = ?`
		args = append(args, status)
	}
	q += ` ORDER BY seq ASC LIMIT ?`
	args = append(args, limit)
	rows, err := d.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// TransitionTask moves id from->to only if it is still in `from`
// (compare-and-swap: the cross-process claim primitive). Extra
// column updates ride along via set (column -> value, fixed set).
func (d *DB) TransitionTask(id, from, to string, set map[string]any) (bool, error) {
	return transitionTask(context.Background(), d.db, id, from, to, set)
}

// SetCancelRequested flags a task for cancellation; the executing
// process polls this (cross-process cancel).
func (d *DB) SetCancelRequested(id string) error {
	return setCancelRequested(context.Background(), d.db, id)
}

// OldestQueued returns the FIFO head among queued tasks, or nil.
func (d *DB) OldestQueued() (*Task, error) {
	t, err := scanTask(d.db.QueryRow(
		`SELECT ` + taskCols + ` FROM tasks WHERE status = 'queued' ORDER BY seq ASC LIMIT 1`))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return t, err
}

// RecoverInterrupted marks running tasks unknown after a restart:
// a side effect may or may not have happened, so they are never
// auto-rerun (human resolves). Planning tasks are NOT marked: a
// planning task has not started its executor (it is waiting for the
// model lease), so marking it unknown would misreport queued work
// as possibly-executed. Stale planning claims are returned to the
// queue by RequeueStalePlanning instead. Queued and
// waiting_approval tasks are untouched. Returns how many were
// marked.
//
// Only tasks whose heartbeat (updated_at, touched by the executing
// process) is older than staleBefore are marked: a second process
// starting up (daemon + collaboration MCP, or dsh spawning the MCP
// server) must never steal a task another process is running.
func (d *DB) RecoverInterrupted(staleBefore time.Time) (int, error) {
	res, err := d.db.Exec(`UPDATE tasks SET status = 'unknown', updated_at = ?,
		error_code = 'interrupted' WHERE status = 'running'
		AND updated_at < ?`, nowStr(), fmtTime(staleBefore))
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// RequeueStalePlanning returns planning tasks whose claim heartbeat
// is older than staleBefore to queued. A live claimer heartbeats
// while it waits for the lease, so a stale planning row means the
// claiming process died before the executor started — nothing ran,
// so re-queueing (not unknown) is the honest recovery. A pending
// cancel request is honoured: such tasks become cancelled instead
// of being resurrected into the queue.
func (d *DB) RequeueStalePlanning(staleBefore time.Time) (int, error) {
	if _, err := d.db.Exec(`UPDATE tasks SET status = 'cancelled', updated_at = ?,
		error_code = 'cancelled', finished_at = ?
		WHERE status = 'planning' AND cancel_requested = 1
		AND updated_at < ?`, nowStr(), nowStr(), fmtTime(staleBefore)); err != nil {
		return 0, err
	}
	res, err := d.db.Exec(`UPDATE tasks SET status = 'queued', updated_at = ?
		WHERE status = 'planning' AND updated_at < ?`,
		nowStr(), fmtTime(staleBefore))
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// TouchTask refreshes a task's heartbeat timestamp.
func (d *DB) TouchTask(id string) error {
	_, err := d.db.Exec(`UPDATE tasks SET updated_at = ? WHERE id = ?
		AND status IN ('planning','running')`, nowStr(), id)
	return err
}

// --- approvals ---

type Approval struct {
	ID         string     `json:"id"`
	TaskID     string     `json:"task_id,omitempty"`
	WorkflowID string     `json:"workflow_id,omitempty"`
	Level      int        `json:"level"`
	Subject    string     `json:"subject"`
	Detail     string     `json:"detail,omitempty"`
	Status     string     `json:"status"` // pending|approved|rejected|expired
	DecidedBy  string     `json:"decided_by,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	DecidedAt  *time.Time `json:"decided_at,omitempty"`
}

func (d *DB) CreateApproval(a *Approval) error {
	return createApproval(context.Background(), d.db, a)
}

func scanApproval(row interface{ Scan(...any) error }) (*Approval, error) {
	var a Approval
	var created string
	var decided sql.NullString
	err := row.Scan(&a.ID, &a.TaskID, &a.WorkflowID, &a.Level, &a.Subject, &a.Detail,
		&a.Status, &a.DecidedBy, &created, &decided)
	if err != nil {
		return nil, err
	}
	if p := parseTime(sql.NullString{String: created, Valid: true}); p != nil {
		a.CreatedAt = *p
	}
	a.DecidedAt = parseTime(decided)
	return &a, nil
}

const approvalCols = `id, task_id, workflow_id, level, subject, detail, status, decided_by, created_at, decided_at`

func (d *DB) ListApprovals(status string, limit int) ([]*Approval, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	q := `SELECT ` + approvalCols + ` FROM approvals`
	args := []any{}
	if status != "" {
		q += ` WHERE status = ?`
		args = append(args, status)
	}
	q += ` ORDER BY created_at ASC LIMIT ?`
	args = append(args, limit)
	rows, err := d.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Approval
	for rows.Next() {
		a, err := scanApproval(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// The approval state machine itself is owned by
// internal/policy/approval (ADR-0008): pending -> approved |
// rejected | expired | cancelled, decided states terminal. The
// two Decide* functions below are its storage projection — CAS on
// status='pending' plus exactly that target set, locked to the
// table by TestDecideApprovalMatchesStateTable. Storage does not
// import the policy module; the test carries the alignment.

// DecideApprovalsByTask records a decision on every still-pending
// approval row for one task, addressed directly by task_id with no
// row cap. Scanning ListApprovals("pending", N) and filtering in
// memory silently missed the target card once more than N approvals
// were pending, leaving it actionable forever (P2-4). Returns how
// many rows were decided.
func (d *DB) DecideApprovalsByTask(taskID, status, by string) (int, error) {
	return decideApprovalsByTask(context.Background(), d.db, taskID, status, by)
}

// DecideApproval records a decision only while still pending.
func (d *DB) DecideApproval(id, status, by string) (bool, error) {
	return decideApproval(context.Background(), d.db, id, status, by)
}

// --- cross-process model lease row ---

type LeaseRow struct {
	Holder      string
	AcquiredAt  *time.Time
	HeartbeatAt *time.Time
	ExpiresAt   *time.Time
}

// LeaseTryAcquire atomically claims the lease if free or expired
// (or already held by holder, which renews it).
func (d *DB) LeaseTryAcquire(holder string, ttl time.Duration) (bool, error) {
	if d == nil || d.db == nil {
		return false, ErrClosed
	}
	now := time.Now()
	res, err := d.db.Exec(`UPDATE model_lease SET holder = ?, acquired_at = ?,
		heartbeat_at = ?, expires_at = ?
		WHERE id = 1 AND (holder = '' OR holder = ? OR expires_at <= ?)`,
		holder, fmtTime(now), fmtTime(now), fmtTime(now.Add(ttl)), holder, fmtTime(now))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (d *DB) LeaseHeartbeat(holder string, ttl time.Duration) (bool, error) {
	if d == nil || d.db == nil {
		return false, ErrClosed
	}
	now := time.Now()
	res, err := d.db.Exec(`UPDATE model_lease SET heartbeat_at = ?, expires_at = ?
		WHERE id = 1 AND holder = ?`, fmtTime(now), fmtTime(now.Add(ttl)), holder)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (d *DB) LeaseRelease(holder string) error {
	if d == nil || d.db == nil {
		return ErrClosed
	}
	_, err := d.db.Exec(`UPDATE model_lease SET holder = '', expires_at = ''
		WHERE id = 1 AND holder = ?`, holder)
	return err
}

func (d *DB) LeaseCurrent() (*LeaseRow, error) {
	if d == nil || d.db == nil {
		return nil, ErrClosed
	}
	var holder, acquired, heartbeat, expires string
	err := d.db.QueryRow(`SELECT holder, acquired_at, heartbeat_at, expires_at
		FROM model_lease WHERE id = 1`).Scan(&holder, &acquired, &heartbeat, &expires)
	if err != nil {
		return nil, err
	}
	return &LeaseRow{
		Holder:      holder,
		AcquiredAt:  parseTime(sql.NullString{String: acquired, Valid: acquired != ""}),
		HeartbeatAt: parseTime(sql.NullString{String: heartbeat, Valid: heartbeat != ""}),
		ExpiresAt:   parseTime(sql.NullString{String: expires, Valid: expires != ""}),
	}, nil
}

// LeaseCurrentRow is LeaseCurrent in primitive form for
// lease.Manager's currentBackend interface (avoids an import cycle
// of types): holder plus acquired/heartbeat/expires, nil when unset.
func (d *DB) LeaseCurrentRow() (string, *time.Time, *time.Time, *time.Time, error) {
	row, err := d.LeaseCurrent()
	if err != nil {
		return "", nil, nil, nil, err
	}
	return row.Holder, row.AcquiredAt, row.HeartbeatAt, row.ExpiresAt, nil
}
