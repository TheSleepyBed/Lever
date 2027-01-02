package conversation

// Main-agent phase state machine (Phase 2, docs/architecture/
// MAIN_AGENT_STATE_MACHINE.md). The Conversation phase is the
// MAIN agent's foreground stage in one conversation; it is
// deliberately separate from the Task state machine
// (internal/task/task: queued/planning/running/
// waiting_approval/completed/failed/cancelled/unknown), which
// stays the sole authority for a dispatched sub-agent task.
// The phase only records how the conversation relates to that
// task (ActiveTaskID) and to a pending proposal
// (ActiveProposalID, produced/confirmed in Phase 3).
//
// Invariants enforced here + in the store transaction:
//   - transitions only along the table below (identity is an
//     idempotent no-op, never an error);
//   - proposal phases bind to a proposal entry of THIS
//     conversation; running/reviewing bind to a task whose
//     tasks.conversation_id is THIS conversation;
//   - at most one active (non-terminal) task per conversation;
//   - failed/completed never lock the conversation: thinking
//     (continue discussing) and dispatching (retry/new work)
//     are always reachable from them;
//   - while a task runs the user may still talk: running ->
//     thinking keeps ActiveTaskID, and the round's end restores
//     running (task still active) or reviewing/failed/idle
//     (task finished meanwhile).

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Phase is the main-agent stage of a conversation.
type Phase string

const (
	PhaseIdle            Phase = "idle"
	PhaseThinking        Phase = "thinking"
	PhaseResponding      Phase = "responding"
	PhaseProposalReady   Phase = "proposal_ready"
	PhaseWaitingApproval Phase = "waiting_for_approval"
	PhaseDispatching     Phase = "dispatching"
	PhaseRunning         Phase = "running"
	PhaseReviewing       Phase = "reviewing"
	PhaseCompleted       Phase = "completed"
	PhaseFailed          Phase = "failed"
)

// ValidPhase reports whether p is in the phase vocabulary (the
// same set the schema v7 CHECK enforces).
func ValidPhase(p Phase) bool {
	_, ok := phaseTransitions[p]
	return ok
}

// phaseTransitions is the legal-move table. Reading guide:
//   - discuss round: idle/completed/failed/reviewing/running/
//     proposal_ready/waiting_for_approval -> thinking ->
//     responding -> idle|running|reviewing|failed (round end
//     restores whatever the active task dictates);
//   - proposal: thinking|responding -> proposal_ready ->
//     waiting_for_approval -> dispatching (confirm) |
//     thinking (modify) | idle (reject/cancel);
//     proposal_ready -> dispatching is deliberately illegal:
//     execution must pass the confirmation stage;
//   - dispatch: idle|thinking|reviewing|completed|failed|
//     waiting_for_approval -> dispatching -> running |
//     waiting_for_approval (dispatch failed, proposal kept) |
//     idle (aborted) | failed;
//   - task outcome: running -> reviewing (success/partial/
//     unknown) | failed (failure/timeout) | idle (cancelled) |
//     thinking (talk while it runs);
//   - review: reviewing -> completed|failed|idle|thinking|
//     dispatching (follow-up work);
//   - restore/recovery: thinking|responding|failed|idle ->
//     running re-attaches a still-active bound task after a
//     discuss round or a service restart.
var phaseTransitions = map[Phase]map[Phase]bool{
	PhaseIdle: {
		PhaseThinking: true, PhaseDispatching: true, PhaseRunning: true,
	},
	PhaseThinking: {
		PhaseResponding: true, PhaseProposalReady: true, PhaseIdle: true,
		PhaseRunning: true, PhaseReviewing: true, PhaseFailed: true,
		PhaseDispatching: true,
	},
	PhaseResponding: {
		PhaseProposalReady: true, PhaseIdle: true, PhaseRunning: true,
		PhaseReviewing: true, PhaseFailed: true,
	},
	PhaseProposalReady: {
		PhaseWaitingApproval: true, PhaseThinking: true, PhaseIdle: true,
	},
	PhaseWaitingApproval: {
		PhaseDispatching: true, PhaseThinking: true, PhaseIdle: true,
	},
	PhaseDispatching: {
		PhaseRunning: true, PhaseWaitingApproval: true, PhaseIdle: true,
		PhaseFailed: true, PhaseReviewing: true,
	},
	PhaseRunning: {
		PhaseThinking: true, PhaseReviewing: true, PhaseFailed: true,
		PhaseIdle: true,
	},
	PhaseReviewing: {
		PhaseCompleted: true, PhaseFailed: true, PhaseIdle: true,
		PhaseThinking: true, PhaseDispatching: true,
	},
	PhaseCompleted: {
		PhaseThinking: true, PhaseIdle: true, PhaseDispatching: true,
	},
	PhaseFailed: {
		PhaseThinking: true, PhaseIdle: true, PhaseDispatching: true,
		PhaseRunning: true, PhaseReviewing: true,
	},
}

// ValidPhaseTransition reports whether from->to is legal.
// Identity on a known phase is valid (idempotent re-assert);
// unknown names never are.
func ValidPhaseTransition(from, to Phase) bool {
	next, ok := phaseTransitions[from]
	if !ok {
		return false
	}
	if _, ok := phaseTransitions[to]; !ok {
		return false
	}
	return from == to || next[to]
}

var (
	// ErrIllegalPhaseTransition: the move is not in the table.
	ErrIllegalPhaseTransition = errors.New("conversation: illegal phase transition")
	// ErrPhaseConflict: CAS version mismatch — a concurrent
	// transition won; the caller must re-read and decide.
	ErrPhaseConflict = errors.New("conversation: phase version conflict")
	// ErrPhaseBinding: proposal/task id does not belong to this
	// conversation, or does not match the active binding.
	ErrPhaseBinding = errors.New("conversation: phase binding mismatch")
)

// CheckPhaseTransition validates from->to against the table.
func CheckPhaseTransition(from, to Phase) error {
	if !ValidPhaseTransition(from, to) {
		return fmt.Errorf("%w: %s -> %s", ErrIllegalPhaseTransition, from, to)
	}
	return nil
}

// PhaseTransition is one requested move. ProposalID/TaskID
// bind the move (required where the target phase needs them,
// must match the active binding where one exists).
// ExpectedVersion, when set, is the CAS guard: the move only
// applies if the stored phase_version still equals it.
// IdempotencyKey makes a repeated event a no-op returning the
// current state (the phase event entry carries the key).
// Event/Outcome are recorded verbatim in the phase event
// entry's meta (e.g. event=task_cancelled, outcome=partial).
type PhaseTransition struct {
	To              Phase  `json:"to"`
	ProposalID      string `json:"proposal_id,omitempty"`
	TaskID          string `json:"task_id,omitempty"`
	Event           string `json:"event,omitempty"`
	Outcome         string `json:"outcome,omitempty"`
	IdempotencyKey  string `json:"idempotency_key,omitempty"`
	ExpectedVersion *int64 `json:"expected_version,omitempty"`
}

// PhaseFacts are the store-verified facts the binding guards
// need, read inside the same transaction as the update.
type PhaseFacts struct {
	// ProposalInConversation: a proposal entry with the
	// requested id exists in this conversation.
	ProposalInConversation bool
	// TaskBoundToConversation: tasks.conversation_id of the
	// requested task is this conversation.
	TaskBoundToConversation bool
	// ActiveTaskStatus is the task-machine status of the
	// currently active task ("" = none / row gone).
	ActiveTaskStatus string
	// RequestedTaskStatus likewise for the requested task.
	RequestedTaskStatus string
}

// TaskStatusTerminal mirrors the task machine's terminal set
// plus unknown (interrupted: never auto-rerun, a human/main
// agent resolves it from reviewing). The conversation domain
// does not import the task package; these are wire strings.
func TaskStatusTerminal(status string) bool {
	switch status {
	case "completed", "failed", "cancelled", "unknown":
		return true
	}
	return false
}

// PlanPhaseTransition validates one move against the table and
// the binding guards and computes the resulting active
// proposal/task bindings. Pure: the store supplies facts and
// persists the plan atomically with the phase event entry.
func PlanPhaseTransition(cur Conversation, req PhaseTransition, facts PhaseFacts) (proposalID, taskID string, err error) {
	from, to := cur.Phase, req.To
	if err := CheckPhaseTransition(from, to); err != nil {
		return "", "", err
	}
	proposalID, taskID = cur.ActiveProposalID, cur.ActiveTaskID
	bindErr := func(format string, args ...any) (string, string, error) {
		return "", "", fmt.Errorf("%w: %s", ErrPhaseBinding, fmt.Sprintf(format, args...))
	}
	// A supplied proposal id must always be this conversation's
	// proposal entry, whatever the target phase.
	if req.ProposalID != "" && !facts.ProposalInConversation {
		return bindErr("proposal %s is not a proposal entry of conversation %s", req.ProposalID, cur.ID)
	}
	// A supplied task id must always be bound to this
	// conversation.
	if req.TaskID != "" && !facts.TaskBoundToConversation {
		return bindErr("task %s is not bound to conversation %s", req.TaskID, cur.ID)
	}
	switch to {
	case PhaseProposalReady:
		if req.ProposalID == "" {
			return bindErr("proposal_ready requires proposal_id")
		}
		proposalID = req.ProposalID
	case PhaseWaitingApproval:
		// Confirm stage binds to the active proposal; a
		// dispatch-failure fallback (dispatching -> waiting)
		// keeps the same binding.
		id := req.ProposalID
		if id == "" {
			id = cur.ActiveProposalID
		}
		if id == "" || id != cur.ActiveProposalID {
			return bindErr("waiting_for_approval requires the active proposal (active=%q, requested=%q)", cur.ActiveProposalID, req.ProposalID)
		}
		proposalID = id
	case PhaseDispatching:
		if from == PhaseWaitingApproval {
			if req.ProposalID != "" && req.ProposalID != cur.ActiveProposalID {
				return bindErr("confirm proposal %s != active proposal %s", req.ProposalID, cur.ActiveProposalID)
			}
			if cur.ActiveProposalID == "" {
				return bindErr("dispatching from waiting_for_approval without an active proposal")
			}
		} else if req.ProposalID != "" && req.ProposalID != cur.ActiveProposalID {
			return bindErr("dispatch proposal %s != active proposal %s", req.ProposalID, cur.ActiveProposalID)
		}
		if from != PhaseWaitingApproval && cur.ActiveProposalID != "" {
			// A pending proposal may only execute through the
			// confirmation stage; direct dispatch would skip it.
			return bindErr("proposal %s is pending; confirm, modify or cancel it before dispatching", cur.ActiveProposalID)
		}
		// One active task per conversation: dispatching over a
		// still-running task would orphan its phase tracking.
		if cur.ActiveTaskID != "" && !TaskStatusTerminal(facts.ActiveTaskStatus) &&
			facts.ActiveTaskStatus != "" {
			return bindErr("task %s is still %s; cancel it or wait before dispatching again", cur.ActiveTaskID, facts.ActiveTaskStatus)
		}
		// A terminal active task is superseded by the new
		// dispatch; its report already lives in history.
		taskID = ""
	case PhaseRunning:
		id := req.TaskID
		if id == "" {
			id = cur.ActiveTaskID
		}
		if id == "" {
			return bindErr("running requires task_id")
		}
		if cur.ActiveTaskID != "" && id != cur.ActiveTaskID &&
			!TaskStatusTerminal(facts.ActiveTaskStatus) && facts.ActiveTaskStatus != "" {
			return bindErr("task %s is still %s; cannot attach task %s", cur.ActiveTaskID, facts.ActiveTaskStatus, id)
		}
		// Running means the task machine still owns a live
		// task; a terminal task's outcome belongs in
		// reviewing/failed/idle, never back in running.
		status := facts.RequestedTaskStatus
		if req.TaskID == "" {
			status = facts.ActiveTaskStatus
		}
		if TaskStatusTerminal(status) {
			return bindErr("task %s is already %s; cannot enter running", id, status)
		}
		taskID = id
		proposalID = "" // consumed by the dispatch
	case PhaseReviewing, PhaseCompleted, PhaseFailed:
		if req.TaskID != "" && cur.ActiveTaskID != "" && req.TaskID != cur.ActiveTaskID {
			return bindErr("outcome task %s != active task %s", req.TaskID, cur.ActiveTaskID)
		}
		if to == PhaseReviewing && req.TaskID != "" {
			taskID = req.TaskID
		}
		if to != PhaseReviewing {
			taskID = ""
			if from == PhaseDispatching {
				// Dispatch itself failed: keep the proposal so
				// the user can retry/cancel it explicitly.
				proposalID = cur.ActiveProposalID
			} else if to == PhaseFailed && (from == PhaseThinking || from == PhaseResponding) {
				// A discuss-round failure must not drop a
				// still-running task's tracking.
				taskID = cur.ActiveTaskID
			} else {
				proposalID = ""
			}
		}
	case PhaseThinking:
		// Modify-proposal / talk-while-running keep their
		// bindings; discussing a finished result closes the
		// review (the final_report stays in history).
		if from == PhaseReviewing {
			taskID = ""
		}
	case PhaseIdle:
		switch from {
		case PhaseProposalReady, PhaseWaitingApproval:
			proposalID = "" // reject / cancel proposal
		case PhaseRunning, PhaseReviewing, PhaseDispatching:
			taskID = "" // cancel task / close review / abort
			proposalID = ""
		case PhaseThinking, PhaseResponding:
			// Round end: only idle when no task is still
			// active; otherwise the caller must restore
			// running so the task is not orphaned.
			if cur.ActiveTaskID != "" && !TaskStatusTerminal(facts.ActiveTaskStatus) &&
				facts.ActiveTaskStatus != "" {
				return bindErr("task %s is still %s; restore running instead of idle", cur.ActiveTaskID, facts.ActiveTaskStatus)
			}
			taskID = ""
		case PhaseCompleted, PhaseFailed:
			taskID, proposalID = "", ""
		}
	case PhaseResponding:
		// Bindings unchanged.
	}
	return proposalID, taskID, nil
}

// PhaseStore is the phase-transition repository surface,
// implemented by infrastructure/conversationstore alongside
// Store. Kept separate so partial assemblies/fakes that only
// carry history keep compiling; production wires both (the
// same store value).
type PhaseStore interface {
	// TransitionPhase applies one guarded move atomically
	// (BEGIN IMMEDIATE + phase_version CAS + phase event entry
	// in conversation_entries). applied=false means idempotent
	// replay / identity no-op: state is returned unchanged and
	// no event is spliced twice.
	TransitionPhase(ctx context.Context, conversationID string, req PhaseTransition) (stored Conversation, applied bool, err error)
	// LatestBoundTask returns the newest task bound to the
	// conversation (tasks.conversation_id), for restart
	// recovery of a dispatch that crashed before its running
	// transition landed.
	LatestBoundTask(ctx context.Context, conversationID string) (taskID, status string, createdAt time.Time, found bool, err error)
}

// NormalizePhase parses a wire phase name.
func NormalizePhase(v string) (Phase, bool) {
	p := Phase(strings.ToLower(strings.TrimSpace(v)))
	return p, ValidPhase(p)
}
