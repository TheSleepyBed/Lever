package database

import (
	"context"
	"fmt"
)

// applyCleanupV5 is migration v5 (M12 step 7): drop the dead
// tables and rebuild approvals/workflows without their dead
// columns. It runs inside the step's BEGIN IMMEDIATE
// transaction with foreign_keys OFF (see migration.
// disableForeignKeys); applyMigration runs foreign_key_check
// before commit. Every step probes the actual shape first, so
// re-running it ensure-style (before a future migration) is a
// no-op, and a failure anywhere rolls the whole step back —
// the database stays at v4 and the pre-migration snapshot is
// the rollback unit for a completed-but-unwanted upgrade.
//
// approvals rows whose status is outside the five-status
// vocabulary abort the migration with a clear error instead of
// being silently rewritten: no production writer ever produced
// such a row, so one means manual corruption the operator
// should see. Fix or delete the row and reopen; the snapshot
// taken before the attempt is retained.
func applyCleanupV5(ctx context.Context, q querier) error {
	var bad int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM approvals
		WHERE status NOT IN ('pending','approved','rejected','expired','cancelled')`).Scan(&bad); err != nil {
		return fmt.Errorf("database: migrate v5 check approvals status: %w", err)
	}
	if bad > 0 {
		return fmt.Errorf("database: migrate v5: %d approvals row(s) have a status outside pending/approved/rejected/expired/cancelled; fix or delete them and reopen (database left at v4, pre-migration snapshot retained)", bad)
	}
	for _, table := range DroppedDeadTables {
		if _, err := q.ExecContext(ctx, `DROP TABLE IF EXISTS `+table); err != nil {
			return fmt.Errorf("database: migrate v5 drop %s: %w", table, err)
		}
	}
	if err := rebuildApprovals(ctx, q); err != nil {
		return err
	}
	return rebuildWorkflows(ctx, q)
}

// rebuildApprovals drops approvals.expires_at and adds the
// status CHECK (the same five-status vocabulary approval_cards
// carries). Skipped when the table already has the new shape.
func rebuildApprovals(ctx context.Context, q querier) error {
	cols, err := tableColumns(ctx, q, "approvals")
	if err != nil {
		return err
	}
	var ddl string
	if err := q.QueryRowContext(ctx,
		`SELECT sql FROM sqlite_master WHERE type='table' AND name='approvals'`).Scan(&ddl); err != nil {
		return fmt.Errorf("database: migrate v5 read approvals ddl: %w", err)
	}
	if !cols["expires_at"] && containsCheck(ddl) {
		return nil // already rebuilt
	}
	stmts := []string{
		`CREATE TABLE approvals_new (
			id TEXT PRIMARY KEY,
			task_id TEXT NOT NULL DEFAULT '',
			workflow_id TEXT NOT NULL DEFAULT '',
			level INTEGER NOT NULL DEFAULT 2,
			subject TEXT NOT NULL DEFAULT '',
			detail TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'pending'
				CHECK (status IN ('pending','approved','rejected','expired','cancelled')),
			decided_by TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			decided_at TEXT)`,
		`INSERT INTO approvals_new
			(id, task_id, workflow_id, level, subject, detail, status,
			 decided_by, created_at, decided_at)
		 SELECT id, task_id, workflow_id, level, subject, detail, status,
			 decided_by, created_at, decided_at FROM approvals`,
		`DROP TABLE approvals`,
		`ALTER TABLE approvals_new RENAME TO approvals`,
		`CREATE INDEX idx_approvals_status ON approvals(status, created_at)`,
		`CREATE INDEX idx_approvals_task_status ON approvals(task_id, status)`,
	}
	for _, stmt := range stmts {
		if _, err := q.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("database: migrate v5 rebuild approvals: %w\n%s", err, firstLine(stmt))
		}
	}
	return nil
}

// rebuildWorkflows drops workflows.definition_json/version.
// node_runs references workflows(id); with foreign_keys OFF for
// the step and foreign_key_check before commit this is the
// standard SQLite rebuild. Skipped when already narrow.
func rebuildWorkflows(ctx context.Context, q querier) error {
	cols, err := tableColumns(ctx, q, "workflows")
	if err != nil {
		return err
	}
	if !cols["definition_json"] && !cols["version"] {
		return nil // already rebuilt (or a narrow legacy table)
	}
	stmts := []string{
		`CREATE TABLE workflows_new (
			id TEXT PRIMARY KEY,
			title TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL,
			nodes_json TEXT NOT NULL DEFAULT '[]',
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL)`,
		`INSERT INTO workflows_new (id, title, status, nodes_json, created_at, updated_at)
		 SELECT id, title, status, nodes_json, created_at, updated_at FROM workflows`,
		`DROP TABLE workflows`,
		`ALTER TABLE workflows_new RENAME TO workflows`,
	}
	for _, stmt := range stmts {
		if _, err := q.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("database: migrate v5 rebuild workflows: %w\n%s", err, firstLine(stmt))
		}
	}
	return nil
}

func containsCheck(ddl string) bool {
	for i := 0; i+5 <= len(ddl); i++ {
		if ddl[i:i+5] == "CHECK" || ddl[i:i+5] == "check" {
			return true
		}
	}
	return false
}
