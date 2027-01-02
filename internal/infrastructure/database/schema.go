// Package database is the single schema owner for state.db
// (M12, ADR-0015): it opens the file with the durable posture
// (DELETE journal / synchronous FULL / foreign keys /
// busy_timeout 5000 / single pooled connection — unchanged from
// the state+storage era), enforces the schema version gate, and
// runs the versioned migration sequence with a pre-migration
// snapshot. state and storage are repositories over the handle
// returned here; they contain no DDL.
//
// The daemon and the collaboration MCP process both reach this
// package (the collab process via daemon.OpenCore), so both run
// the same gate and the same migrations against the same file;
// BEGIN IMMEDIATE per migration step serializes concurrent
// first-opens across processes.
package database

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
)

// CurrentVersion is the highest schema version this build can
// open and migrate to. A database recorded at a higher version
// is refused (version gate) instead of being silently
// downgraded by an older binary.
const CurrentVersion = 8

// DroppedDeadTables are the tables migration v5 drops (M12
// step 7 cleanup): no production code wrote them since step 2
// (writers were dead methods, now deleted). The v1 migration
// still creates them so old databases upgrade through the same
// sequence; v5 drops them in the same open. Kept as a named
// list so upgrade tests assert their absence.
var DroppedDeadTables = []string{
	"task_steps", "workflow_templates", "artifacts", "memory_index",
	"mcp_registry", "skill_registry", "sessions", "snapshots",
}

// DroppedDeadColumns are the columns migration v5 removes by
// table rebuild: approvals.expires_at (no writer/reader) and
// workflows.definition_json / workflows.version (only the dead
// storage.UpsertWorkflow wrote them).
var DroppedDeadColumns = []string{
	"approvals.expires_at", "workflows.definition_json", "workflows.version",
}

type migration struct {
	version int
	name    string
	// statements run in order inside the step's transaction.
	statements []string
	// legacyColumns: table -> column -> ALTER statement, applied
	// only when PRAGMA table_info shows the column missing
	// (narrow legacy tables). Probed inside the same
	// BEGIN IMMEDIATE transaction, so concurrent first-opens
	// cannot race into duplicate-column errors.
	legacyColumns map[string]map[string]string
	// apply, when set, runs custom idempotent DDL/data steps
	// (table rebuilds that must probe the actual shape) inside
	// the step transaction, after statements/legacyColumns.
	// It must be safe to re-run: applyMigration re-runs earlier
	// steps ensure-style before a later step.
	apply func(ctx context.Context, q querier) error
	// checksumExtra pins apply's identity into the checksum
	// (the function body cannot be hashed).
	checksumExtra string
	// disableForeignKeys turns FK enforcement off on the
	// migration connection before BEGIN and back on after
	// COMMIT/ROLLBACK, with a foreign_key_check before
	// commit — the SQLite table-rebuild procedure for tables
	// other tables reference (workflows <- node_runs).
	disableForeignKeys bool
}

func (m migration) checksum() string {
	h := sha256.New()
	fmt.Fprintf(h, "%d\n%s\n", m.version, m.name)
	if m.checksumExtra != "" {
		fmt.Fprintf(h, "%s\n", m.checksumExtra)
	}
	for _, s := range m.statements {
		h.Write([]byte(s))
		h.Write([]byte("\n"))
	}
	tables := make([]string, 0, len(m.legacyColumns))
	for t := range m.legacyColumns {
		tables = append(tables, t)
	}
	sort.Strings(tables)
	for _, t := range tables {
		cols := make([]string, 0, len(m.legacyColumns[t]))
		for c := range m.legacyColumns[t] {
			cols = append(cols, c)
		}
		sort.Strings(cols)
		for _, c := range cols {
			fmt.Fprintf(h, "%s.%s=%s\n", t, c, m.legacyColumns[t][c])
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// migrations is the append-only sequence. Steps only add
// (tables/columns/indexes); destructive change needs its own
// approved step. Versions 1-2 reproduce exactly the union the
// state and storage packages used to create between them
// (ownership/mechanism, not shape); version 3 adds
// approval_cards + migration_state (step 5), version 4 the
// task-approval index (step 6), version 5 the step-7 cleanup
// (dead tables/columns dropped, approvals CHECK), and version 6
// the Phase-1 canonical conversation history (conversations +
// conversation_entries + tasks.conversation_id, purely
// additive — see docs/architecture/CONTEXT_ARCHITECTURE.md),
// and version 7 the Phase-2 main-agent phase state machine
// columns on conversations (phase/phase_version/active
// proposal+task bindings, purely additive — see
// docs/architecture/MAIN_AGENT_STATE_MACHINE.md), and
// version 8 the Phase-3 execution proposals table (versioned
// proposal lineages with confirm lifecycle, purely additive
// — see docs/architecture/EXECUTION_PROPOSAL_PROTOCOL.md).
//
// Version 1 is the historical storage schema (recorded by every
// pre-M12 build as SchemaVersion=1, without a checksum).
// Version 2 completes the union on databases only one of the
// two old openers ever touched: node_runs + the workflow events
// index (state side) and the legacy column additions, so a
// collab-first or state-only database reaches the same shape
// as a daemon database.
var migrations = []migration{
	{
		version: 1,
		name:    "storage-schema",
		statements: []string{
			`CREATE TABLE IF NOT EXISTS schema_migrations (
				version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL,
				checksum TEXT NOT NULL DEFAULT '')`,
			`CREATE TABLE IF NOT EXISTS tasks (
				id TEXT PRIMARY KEY,
				seq INTEGER NOT NULL,
				parent_id TEXT NOT NULL DEFAULT '',
				workflow_id TEXT NOT NULL DEFAULT '',
				role TEXT NOT NULL DEFAULT '',
				title TEXT NOT NULL DEFAULT '',
				objective TEXT NOT NULL DEFAULT '',
				context TEXT NOT NULL DEFAULT '',
				status TEXT NOT NULL,
				approved INTEGER NOT NULL DEFAULT 0,
				cancel_requested INTEGER NOT NULL DEFAULT 0,
				idempotency_key TEXT NOT NULL DEFAULT '',
				result_json TEXT NOT NULL DEFAULT '',
				error_code TEXT NOT NULL DEFAULT '',
				usage_json TEXT NOT NULL DEFAULT '',
				timeout_ms INTEGER NOT NULL DEFAULT 0,
				created_at TEXT NOT NULL,
				updated_at TEXT NOT NULL,
				started_at TEXT,
				finished_at TEXT)`,
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_tasks_idempotency
				ON tasks(idempotency_key) WHERE idempotency_key <> ''`,
			`CREATE INDEX IF NOT EXISTS idx_tasks_status_seq ON tasks(status, seq)`,
			// Dead table: created by v1 for upgrade compatibility,
			// dropped by v5 (see DroppedDeadTables).
			`CREATE TABLE IF NOT EXISTS task_steps (
				id TEXT PRIMARY KEY,
				task_id TEXT NOT NULL REFERENCES tasks(id),
				seq INTEGER NOT NULL,
				kind TEXT NOT NULL,
				status TEXT NOT NULL,
				detail_json TEXT NOT NULL DEFAULT '',
				created_at TEXT NOT NULL,
				updated_at TEXT NOT NULL)`,
			`CREATE INDEX IF NOT EXISTS idx_task_steps_task ON task_steps(task_id, seq)`,
			// definition_json/version are dead columns, removed
			// by the v5 rebuild (see DroppedDeadColumns).
			`CREATE TABLE IF NOT EXISTS workflows (
				id TEXT PRIMARY KEY,
				title TEXT NOT NULL DEFAULT '',
				status TEXT NOT NULL,
				nodes_json TEXT NOT NULL DEFAULT '[]',
				definition_json TEXT NOT NULL DEFAULT '',
				version INTEGER NOT NULL DEFAULT 1,
				created_at TEXT NOT NULL,
				updated_at TEXT NOT NULL)`,
			// Dead table: created by v1 for upgrade compatibility,
			// dropped by v5 (see DroppedDeadTables).
			`CREATE TABLE IF NOT EXISTS workflow_templates (
				id TEXT PRIMARY KEY,
				name TEXT NOT NULL DEFAULT '',
				description TEXT NOT NULL DEFAULT '',
				definition_json TEXT NOT NULL DEFAULT '',
				version INTEGER NOT NULL DEFAULT 1,
				created_at TEXT NOT NULL,
				updated_at TEXT NOT NULL)`,
			// Task approvals (TaskApproval aggregate). expires_at
			// is a dead column; the v5 rebuild drops it and adds
			// the status CHECK.
			`CREATE TABLE IF NOT EXISTS approvals (
				id TEXT PRIMARY KEY,
				task_id TEXT NOT NULL DEFAULT '',
				workflow_id TEXT NOT NULL DEFAULT '',
				level INTEGER NOT NULL DEFAULT 2,
				subject TEXT NOT NULL DEFAULT '',
				detail TEXT NOT NULL DEFAULT '',
				status TEXT NOT NULL DEFAULT 'pending',
				decided_by TEXT NOT NULL DEFAULT '',
				created_at TEXT NOT NULL,
				decided_at TEXT,
				expires_at TEXT)`,
			`CREATE INDEX IF NOT EXISTS idx_approvals_status ON approvals(status, created_at)`,
			`CREATE TABLE IF NOT EXISTS events (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				workflow_id TEXT NOT NULL DEFAULT '',
				node_id TEXT NOT NULL DEFAULT '',
				task_id TEXT NOT NULL DEFAULT '',
				kind TEXT NOT NULL,
				detail TEXT NOT NULL DEFAULT '',
				at TEXT NOT NULL)`,
			// Dead table: created by v1 for upgrade compatibility,
			// dropped by v5 (see DroppedDeadTables).
			`CREATE TABLE IF NOT EXISTS artifacts (
				id TEXT PRIMARY KEY,
				task_id TEXT NOT NULL DEFAULT '',
				workflow_id TEXT NOT NULL DEFAULT '',
				path TEXT NOT NULL,
				sha256 TEXT NOT NULL DEFAULT '',
				size_bytes INTEGER NOT NULL DEFAULT 0,
				kind TEXT NOT NULL DEFAULT '',
				created_at TEXT NOT NULL)`,
			// Dead table: created by v1 for upgrade compatibility,
			// dropped by v5 (see DroppedDeadTables).
			// (The knowledge memory index is a separate file with
			// its own schema; this state.db table is unused.)
			`CREATE TABLE IF NOT EXISTS memory_index (
				id TEXT PRIMARY KEY,
				path TEXT NOT NULL,
				title TEXT NOT NULL DEFAULT '',
				summary TEXT NOT NULL DEFAULT '',
				sha256 TEXT NOT NULL DEFAULT '',
				updated_at TEXT NOT NULL)`,
			// Dead table: created by v1 for upgrade compatibility,
			// dropped by v5 (see DroppedDeadTables).
			`CREATE TABLE IF NOT EXISTS mcp_registry (
				name TEXT PRIMARY KEY,
				command TEXT NOT NULL DEFAULT '',
				args_json TEXT NOT NULL DEFAULT '[]',
				version TEXT NOT NULL DEFAULT '',
				sha256 TEXT NOT NULL DEFAULT '',
				approved INTEGER NOT NULL DEFAULT 0,
				tools_json TEXT NOT NULL DEFAULT '[]',
				updated_at TEXT NOT NULL)`,
			// Dead table: created by v1 for upgrade compatibility,
			// dropped by v5 (see DroppedDeadTables).
			`CREATE TABLE IF NOT EXISTS skill_registry (
				name TEXT PRIMARY KEY,
				path TEXT NOT NULL DEFAULT '',
				version TEXT NOT NULL DEFAULT '',
				sha256 TEXT NOT NULL DEFAULT '',
				approved INTEGER NOT NULL DEFAULT 0,
				permissions_json TEXT NOT NULL DEFAULT '[]',
				updated_at TEXT NOT NULL)`,
			// Dead table: created by v1 for upgrade compatibility,
			// dropped by v5 (see DroppedDeadTables).
			`CREATE TABLE IF NOT EXISTS sessions (
				id TEXT PRIMARY KEY,
				task_id TEXT NOT NULL DEFAULT '',
				kind TEXT NOT NULL DEFAULT '',
				status TEXT NOT NULL DEFAULT '',
				created_at TEXT NOT NULL,
				updated_at TEXT NOT NULL,
				closed_at TEXT)`,
			// Dead table: created by v1 for upgrade compatibility,
			// dropped by v5 (see DroppedDeadTables).
			`CREATE TABLE IF NOT EXISTS snapshots (
				id TEXT PRIMARY KEY,
				kind TEXT NOT NULL DEFAULT '',
				path TEXT NOT NULL DEFAULT '',
				sha256 TEXT NOT NULL DEFAULT '',
				size_bytes INTEGER NOT NULL DEFAULT 0,
				created_at TEXT NOT NULL)`,
			// Single-row cross-process model lease (id is always 1).
			`CREATE TABLE IF NOT EXISTS model_lease (
				id INTEGER PRIMARY KEY CHECK (id = 1),
				holder TEXT NOT NULL DEFAULT '',
				acquired_at TEXT NOT NULL DEFAULT '',
				heartbeat_at TEXT NOT NULL DEFAULT '',
				expires_at TEXT NOT NULL DEFAULT '')`,
			`INSERT OR IGNORE INTO model_lease (id) VALUES (1)`,
		},
	},
	{
		version: 2,
		name:    "union-state-schema",
		statements: []string{
			`CREATE TABLE IF NOT EXISTS node_runs (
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
			)`,
			`CREATE INDEX IF NOT EXISTS idx_node_runs_workflow ON node_runs(workflow_id, started_at)`,
			`CREATE INDEX IF NOT EXISTS idx_events_workflow ON events(workflow_id, id)`,
		},
		legacyColumns: map[string]map[string]string{
			"workflows": {
				"definition_json": `ALTER TABLE workflows ADD COLUMN definition_json TEXT NOT NULL DEFAULT ''`,
				"version":         `ALTER TABLE workflows ADD COLUMN version INTEGER NOT NULL DEFAULT 1`,
			},
			"events": {
				"task_id": `ALTER TABLE events ADD COLUMN task_id TEXT NOT NULL DEFAULT ''`,
			},
		},
	},
	{
		// M12 step 5: NodeApproval cards move from
		// approvals.json into approval_cards (the JSON import
		// itself runs in Open after migrations — see
		// importApprovalsJSON — so a legacy file that appears
		// beside an already-migrated database still merges
		// exactly once per content hash). Columns mirror the
		// approval.Request JSON fields one-to-one; the partial
		// unique index sinks the engine's one-pending-card-per
		// -node refresh rule into a cross-process constraint.
		version: 3,
		name:    "approval-cards",
		statements: []string{
			`CREATE TABLE IF NOT EXISTS approval_cards (
				id TEXT PRIMARY KEY,
				workflow_id TEXT NOT NULL DEFAULT '',
				node_id TEXT NOT NULL DEFAULT '',
				title TEXT NOT NULL DEFAULT '',
				detail TEXT NOT NULL DEFAULT '',
				risk TEXT NOT NULL DEFAULT '',
				scope TEXT NOT NULL DEFAULT '',
				files_json TEXT NOT NULL DEFAULT '[]',
				commands_json TEXT NOT NULL DEFAULT '[]',
				hash TEXT NOT NULL DEFAULT '',
				content_hash TEXT NOT NULL DEFAULT '',
				role TEXT NOT NULL DEFAULT '',
				action TEXT NOT NULL DEFAULT '',
				path TEXT NOT NULL DEFAULT '',
				budget TEXT NOT NULL DEFAULT '',
				reversible INTEGER NOT NULL DEFAULT 1,
				status TEXT NOT NULL CHECK (status IN
					('pending','approved','rejected','expired','cancelled')),
				created_at TEXT NOT NULL,
				expires_at TEXT,
				decided_at TEXT,
				decided_by TEXT NOT NULL DEFAULT '',
				reason TEXT NOT NULL DEFAULT '')`,
			`CREATE INDEX IF NOT EXISTS idx_approval_cards_node
				ON approval_cards(workflow_id, node_id, status)`,
			`CREATE INDEX IF NOT EXISTS idx_approval_cards_status
				ON approval_cards(status, created_at)`,
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_approval_cards_pending_node
				ON approval_cards(workflow_id, node_id) WHERE status = 'pending'`,
			// One-time data-migration markers (approvals.json
			// import content hash). Not a general KV store.
			`CREATE TABLE IF NOT EXISTS migration_state (
				key TEXT PRIMARY KEY,
				value TEXT NOT NULL DEFAULT '',
				updated_at TEXT NOT NULL)`,
		},
	},
	{
		// M12 step 6: task-approval lookups/decisions address
		// rows by task; index that path. (A status CHECK on
		// the legacy approvals table would need a table
		// rebuild and stays a separate cleanup step; the CAS
		// writers already restrict the target set.)
		version: 4,
		name:    "task-approval-task-index",
		statements: []string{
			`CREATE INDEX IF NOT EXISTS idx_approvals_task_status
				ON approvals(task_id, status)`,
		},
	},
	{
		// M12 step 7 cleanup: drop the 8 dead tables, rebuild
		// approvals without the dead expires_at column and with
		// the five-status CHECK, and rebuild workflows without
		// definition_json/version. Destructive but staged: the
		// tables/columns have had no writers since step 2, the
		// pre-migration snapshot is the rollback unit, and the
		// whole step is one transaction (failure = old schema
		// intact). apply probes the actual shape, so re-running
		// ensure-style before a future step is a no-op.
		version:            5,
		name:               "drop-dead-tables-and-columns",
		apply:              applyCleanupV5,
		checksumExtra:      "v5:drop8+approvals-rebuild-check+workflows-rebuild",
		disableForeignKeys: true,
	},
	{
		// Phase 1 unified context: the backend Conversation
		// entity + canonical history become the single source
		// of truth for discuss/work modes (previously frontend
		// localStorage only, task mode dropped history).
		// Purely additive: two new tables and one defaulted
		// tasks column, so pre-v6 rows are untouched
		// (conversation_id='' = legacy/unbound task) and the
		// pre-migration snapshot is the rollback unit (an older
		// binary refuses a v6 database via the version gate;
		// restoring the snapshot is the documented rollback).
		// Entry kinds are CHECK-pinned to the domain vocabulary
		// (internal/agent/conversation); seq is the per-
		// conversation canonical order; the partial unique
		// indexes make appends/migration idempotent across
		// processes (idempotency_key / legacy client_id).
		version: 6,
		name:    "conversations-canonical-history",
		statements: []string{
			`CREATE TABLE IF NOT EXISTS conversations (
				id TEXT PRIMARY KEY,
				title TEXT NOT NULL DEFAULT '',
				mode TEXT NOT NULL DEFAULT 'discuss'
					CHECK (mode IN ('discuss','task')),
				workspace TEXT NOT NULL DEFAULT '',
				legacy_id TEXT NOT NULL DEFAULT '',
				created_at TEXT NOT NULL,
				updated_at TEXT NOT NULL)`,
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_conversations_legacy
				ON conversations(legacy_id) WHERE legacy_id <> ''`,
			`CREATE INDEX IF NOT EXISTS idx_conversations_updated
				ON conversations(updated_at DESC)`,
			`CREATE TABLE IF NOT EXISTS conversation_entries (
				id TEXT PRIMARY KEY,
				conversation_id TEXT NOT NULL
					REFERENCES conversations(id) ON DELETE CASCADE,
				seq INTEGER NOT NULL,
				kind TEXT NOT NULL CHECK (kind IN
					('user_message','assistant_message','tool_call',
					 'tool_result','proposal','final_report',
					 'internal_event')),
				content TEXT NOT NULL DEFAULT '',
				reasoning TEXT NOT NULL DEFAULT '',
				tool_name TEXT NOT NULL DEFAULT '',
				tool_call_id TEXT NOT NULL DEFAULT '',
				task_id TEXT NOT NULL DEFAULT '',
				mode TEXT NOT NULL DEFAULT '',
				pinned INTEGER NOT NULL DEFAULT 0,
				attachments_json TEXT NOT NULL DEFAULT '[]',
				meta_json TEXT NOT NULL DEFAULT '{}',
				client_id TEXT NOT NULL DEFAULT '',
				idempotency_key TEXT NOT NULL DEFAULT '',
				created_at TEXT NOT NULL,
				UNIQUE (conversation_id, seq))`,
			`CREATE INDEX IF NOT EXISTS idx_conv_entries_conv_seq
				ON conversation_entries(conversation_id, seq)`,
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_conv_entries_idem
				ON conversation_entries(conversation_id, idempotency_key)
				WHERE idempotency_key <> ''`,
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_conv_entries_client
				ON conversation_entries(conversation_id, client_id)
				WHERE client_id <> ''`,
			`CREATE INDEX IF NOT EXISTS idx_conv_entries_task
				ON conversation_entries(task_id) WHERE task_id <> ''`,
		},
		legacyColumns: map[string]map[string]string{
			"tasks": {
				"conversation_id": `ALTER TABLE tasks ADD COLUMN conversation_id TEXT NOT NULL DEFAULT ''`,
			},
		},
	},
	{
		// Phase 2 main-agent phase state machine: the
		// Conversation phase (idle/thinking/responding/
		// proposal_ready/waiting_for_approval/dispatching/
		// running/reviewing/completed/failed) is persisted on
		// the conversation row, strictly separate from the
		// task machine's status. phase_version is the CAS
		// counter; active_proposal_id/active_task_id are the
		// bindings the phase tracks (proposal entry id / task
		// id, '' = none). Purely additive defaulted columns:
		// pre-v7 conversations read as idle/version 0/unbound,
		// and the pre-migration snapshot is the rollback unit
		// (an older binary refuses a v7 database via the
		// version gate). Phase events themselves live in
		// conversation_entries as internal_event rows, written
		// in the same transaction as the phase update.
		version: 7,
		name:    "conversation-phase-state-machine",
		legacyColumns: map[string]map[string]string{
			"conversations": {
				"phase": `ALTER TABLE conversations ADD COLUMN phase TEXT NOT NULL DEFAULT 'idle'
					CHECK (phase IN ('idle','thinking','responding','proposal_ready',
					 'waiting_for_approval','dispatching','running','reviewing',
					 'completed','failed'))`,
				"phase_version":      `ALTER TABLE conversations ADD COLUMN phase_version INTEGER NOT NULL DEFAULT 0`,
				"active_proposal_id": `ALTER TABLE conversations ADD COLUMN active_proposal_id TEXT NOT NULL DEFAULT ''`,
				"active_task_id":     `ALTER TABLE conversations ADD COLUMN active_task_id TEXT NOT NULL DEFAULT ''`,
				"phase_updated_at":   `ALTER TABLE conversations ADD COLUMN phase_updated_at TEXT NOT NULL DEFAULT ''`,
			},
		},
	},
	{
		// Phase 3 execution proposals: one row per proposal
		// VERSION (id = stable lineage, version increments on
		// modification; the superseded pending version can
		// never execute, so a stale confirm button is inert).
		// payload_json is the normalised proposal (validated
		// in the conversation domain before persistence; raw
		// model output is never stored as a proposal). The
		// canonical proposal entry (entry_id) is what the
		// phase machine binds as active_proposal_id.
		// Purely additive: pre-v8 conversations simply have no
		// proposals, and the pre-migration snapshot is the
		// rollback unit (an older binary refuses a v8
		// database via the version gate).
		version: 8,
		name:    "execution-proposals",
		statements: []string{
			`CREATE TABLE IF NOT EXISTS proposals (
				id TEXT NOT NULL,
				version INTEGER NOT NULL,
				conversation_id TEXT NOT NULL
					REFERENCES conversations(id) ON DELETE CASCADE,
				kind TEXT NOT NULL CHECK (kind IN
					('execution','workflow_create')),
				status TEXT NOT NULL CHECK (status IN
					('pending','superseded','rejected','cancelled',
					 'expired','confirmed','executed','created')),
				title TEXT NOT NULL DEFAULT '',
				payload_json TEXT NOT NULL DEFAULT '{}',
				entry_id TEXT NOT NULL DEFAULT '',
				idempotency_key TEXT NOT NULL DEFAULT '',
				confirm_key TEXT NOT NULL DEFAULT '',
				result_kind TEXT NOT NULL DEFAULT '',
				result_id TEXT NOT NULL DEFAULT '',
				expires_at TEXT NOT NULL DEFAULT '',
				created_at TEXT NOT NULL,
				updated_at TEXT NOT NULL,
				decided_at TEXT NOT NULL DEFAULT '',
				PRIMARY KEY (id, version))`,
			`CREATE INDEX IF NOT EXISTS idx_proposals_conversation
				ON proposals(conversation_id, created_at)`,
			`CREATE INDEX IF NOT EXISTS idx_proposals_pending
				ON proposals(conversation_id, status)
				WHERE status IN ('pending','confirmed')`,
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_proposals_idem
				ON proposals(conversation_id, idempotency_key)
				WHERE idempotency_key <> ''`,
			// At most one pending/confirmed version per
			// conversation, enforced cross-process: a second
			// lineage cannot sneak a parallel confirm button
			// past the application checks.
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_proposals_one_active
				ON proposals(conversation_id)
				WHERE status IN ('pending','confirmed')`,
		},
	},
}

// postLegacyStatements run after a step's legacy column
// additions, inside the same transaction: indexes that need a
// column a narrow legacy table only gains above.
var postLegacyStatements = map[int][]string{
	2: {`CREATE INDEX IF NOT EXISTS idx_events_task ON events(task_id, id)`},
	6: {`CREATE INDEX IF NOT EXISTS idx_tasks_conversation
		ON tasks(conversation_id) WHERE conversation_id <> ''`},
	7: {`CREATE INDEX IF NOT EXISTS idx_conversations_active_task
		ON conversations(active_task_id) WHERE active_task_id <> ''`},
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
