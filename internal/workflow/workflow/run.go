package workflow

// Runtime/persisted workflow aggregates (M12 step 3, field
// reconciliation in docs/architecture/M12_STATE_OWNERSHIP_MAP.md
// §3.2). These types used to live in infrastructure/state next to
// the SQLite repository; they are workflow-domain aggregates, so
// they live here and the repository (infrastructure/state) merely
// persists them. No field, JSON tag or transition changed in the
// move — the DB schema and every wire shape are untouched.
//
// Field reconciliation (definition vs runtime — kept as two
// types, deliberately not merged):
//
//	Workflow (definition)     WorkflowRun (runtime/persisted)
//	-----------------------   -------------------------------
//	ID, Title, Template       ID, Title, Template (memory-only:
//	                          Template is not a DB column)
//	Nodes []Node              Nodes []Node (same merged Node)
//	—                         Status, CreatedAt, UpdatedAt
//
// Merging them would either leak runtime status into templates
// and strict definition parsing (ParseWorkflow rejects unknown
// fields) or need custom JSON to keep both shapes; the two
// aggregates have different lifecycles, so they stay two types
// and app/convert bridges them (DefinitionToRun / RunToDefinition).
//
// Node is the one merged type: the persisted and contract nodes
// had identical fields except Role (string vs the closed Role
// enum — the enum wins; JSON spelling is the same) and field
// order (the persisted order wins, so nodes_json string
// comparison in the repository stays byte-identical for rows
// written before the move).

import (
	"time"

	"lever/internal/kernel"
)

// WorkflowRun is one persisted execution instance of a workflow
// definition: the DAG plus its lifecycle status and timestamps.
type WorkflowRun struct {
	ID        string                `json:"id"`
	Title     string                `json:"title"`
	Template  string                `json:"template,omitempty"`
	Status    kernel.WorkflowStatus `json:"status"`
	Nodes     []Node                `json:"nodes"`
	CreatedAt time.Time             `json:"created_at"`
	UpdatedAt time.Time             `json:"updated_at"`
}

// NodeRun is one execution attempt of one node. InputHash plus the
// (WorkflowID, NodeID, Attempt) triple make replays idempotent;
// SideEffectState records what is known about the node's side effect:
// "none", "started", "committed", "failed" or "unknown".
type NodeRun struct {
	RunID           string            `json:"run_id"`
	WorkflowID      string            `json:"workflow_id"`
	NodeID          string            `json:"node_id"`
	Attempt         int               `json:"attempt"`
	Status          kernel.NodeStatus `json:"status"`
	StartedAt       *time.Time        `json:"started_at,omitempty"`
	FinishedAt      *time.Time        `json:"finished_at,omitempty"`
	InputHash       string            `json:"input_hash,omitempty"`
	Output          *kernel.Envelope  `json:"output,omitempty"`
	ErrorCode       string            `json:"error_code,omitempty"`
	SideEffectState string            `json:"side_effect_state,omitempty"`
}

// nodeRunTransitions is the node state machine. Terminal states
// (succeeded/failed/skipped/cancelled) have no outgoing edges. unknown may
// only be resolved by a human into failed/cancelled, or back to ready for
// a deliberate re-run after verification (scheme 16.3: no auto-rerun, and
// no unknown->succeeded shortcut that would fabricate a receipt).
var nodeRunTransitions = map[kernel.NodeStatus]map[kernel.NodeStatus]bool{
	kernel.NodeStatusPending: {
		kernel.NodeStatusReady: true, kernel.NodeStatusSkipped: true, kernel.NodeStatusCancelled: true,
	},
	kernel.NodeStatusReady: {
		kernel.NodeStatusRunning: true, kernel.NodeStatusAwaitingApproval: true,
		kernel.NodeStatusPending: true, kernel.NodeStatusSkipped: true, kernel.NodeStatusCancelled: true,
	},
	kernel.NodeStatusRunning: {
		kernel.NodeStatusAwaitingApproval: true, kernel.NodeStatusSucceeded: true,
		kernel.NodeStatusFailed: true, kernel.NodeStatusCancelled: true, kernel.NodeStatusUnknown: true,
	},
	kernel.NodeStatusAwaitingApproval: {
		kernel.NodeStatusReady: true, kernel.NodeStatusRunning: true, kernel.NodeStatusSucceeded: true,
		kernel.NodeStatusFailed: true, kernel.NodeStatusCancelled: true,
	},
	kernel.NodeStatusUnknown: {
		kernel.NodeStatusFailed: true, kernel.NodeStatusCancelled: true, kernel.NodeStatusReady: true,
	},
	kernel.NodeStatusSucceeded: {},
	kernel.NodeStatusFailed:    {},
	kernel.NodeStatusSkipped:   {},
	kernel.NodeStatusCancelled: {},
}

// workflowRunTransitions is the workflow state machine. completed/cancelled
// are terminal; failed may return to ready for an explicit retry.
var workflowRunTransitions = map[kernel.WorkflowStatus]map[kernel.WorkflowStatus]bool{
	kernel.WorkflowStatusDraft: {
		kernel.WorkflowStatusAwaitingApproval: true, kernel.WorkflowStatusReady: true,
		kernel.WorkflowStatusCancelled: true,
	},
	kernel.WorkflowStatusAwaitingApproval: {
		kernel.WorkflowStatusReady: true, kernel.WorkflowStatusRunning: true,
		kernel.WorkflowStatusDraft: true, kernel.WorkflowStatusCancelled: true,
		kernel.WorkflowStatusFailed: true,
	},
	kernel.WorkflowStatusReady: {
		kernel.WorkflowStatusRunning: true, kernel.WorkflowStatusPaused: true,
		kernel.WorkflowStatusAwaitingApproval: true, kernel.WorkflowStatusCancelled: true,
	},
	kernel.WorkflowStatusRunning: {
		kernel.WorkflowStatusPaused: true, kernel.WorkflowStatusAwaitingApproval: true,
		kernel.WorkflowStatusFailed: true, kernel.WorkflowStatusCompleted: true,
		kernel.WorkflowStatusCancelled: true,
	},
	kernel.WorkflowStatusPaused: {
		kernel.WorkflowStatusReady: true, kernel.WorkflowStatusRunning: true,
		kernel.WorkflowStatusFailed: true, kernel.WorkflowStatusCancelled: true,
	},
	kernel.WorkflowStatusFailed: {
		kernel.WorkflowStatusReady: true, kernel.WorkflowStatusCancelled: true,
	},
	kernel.WorkflowStatusCompleted: {},
	kernel.WorkflowStatusCancelled: {},
}

// ValidNodeRunTransition reports whether a node may move from -> to. An
// identity transition on a known state is valid (idempotent re-assert);
// unknown state names are never valid.
func ValidNodeRunTransition(from, to kernel.NodeStatus) bool {
	next, ok := nodeRunTransitions[from]
	if !ok {
		return false
	}
	if _, ok := nodeRunTransitions[to]; !ok {
		return false
	}
	if from == to {
		return true
	}
	return next[to]
}

// ValidWorkflowRunTransition reports whether a workflow may move from -> to.
// Identity on a known state is valid; unknown names never are.
func ValidWorkflowRunTransition(from, to kernel.WorkflowStatus) bool {
	next, ok := workflowRunTransitions[from]
	if !ok {
		return false
	}
	if _, ok := workflowRunTransitions[to]; !ok {
		return false
	}
	if from == to {
		return true
	}
	return next[to]
}

// IsTerminalNodeStatus reports whether s is a terminal node state.
func IsTerminalNodeStatus(s kernel.NodeStatus) bool {
	switch s {
	case kernel.NodeStatusSucceeded, kernel.NodeStatusFailed, kernel.NodeStatusSkipped, kernel.NodeStatusCancelled:
		return true
	}
	return false
}
