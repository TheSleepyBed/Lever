package chat

// Main-agent phase orchestration (Phase 2): the application
// layer drives the Conversation phase state machine
// (internal/agent/conversation/state.go) around the real
// discuss/dispatch paths, syncs it with dispatched-task
// outcomes, and recovers it after a service restart. The Task
// state machine is untouched; this layer only observes task
// status (app/tasks.TaskState) and records how the
// conversation relates to it.
//
// Recovery model: phase + bindings are durable (schema v7),
// so a restart re-reads them; the only ambiguous phases are
// the in-flight main-agent rounds (thinking/responding/
// dispatching), which recovery reclaims when no live round in
// this process owns the conversation (liveRounds). Proposal /
// waiting / reviewing / completed / failed survive a restart
// as-is — the user can still confirm, cancel or continue.

import (
	"context"
	"errors"
	"fmt"

	"lever/internal/agent/conversation"
	"lever/internal/infrastructure/errcode"
)

// phaseStore returns the phase repository when the wired
// conversation store implements it (production always does).
func (s *Service) phaseStore() (conversation.PhaseStore, bool) {
	if s.Conversations == nil {
		return nil, false
	}
	ps, ok := s.Conversations.(conversation.PhaseStore)
	return ps, ok
}

// transition applies one guarded phase move. Internal flows
// treat a failure as non-fatal to the user's round (metric
// only) except where the move is the guard itself (dispatch);
// the explicit API surface returns the error.
func (s *Service) transition(ctx context.Context, convID string, req conversation.PhaseTransition) (conversation.Conversation, bool, error) {
	ps, ok := s.phaseStore()
	if !ok {
		return conversation.Conversation{}, false, errors.New("phase store unavailable")
	}
	stored, applied, err := ps.TransitionPhase(ctx, convID, req)
	if err != nil {
		s.inc("chat_phase_transition_rejected_total",
			map[string]string{"to": string(req.To)})
		return stored, false, err
	}
	if applied {
		s.inc("chat_phase_transition_total", map[string]string{"to": string(req.To)})
	}
	return stored, applied, nil
}

func (s *Service) beginRound(convID string) func() {
	s.phaseMu.Lock()
	if s.liveRounds == nil {
		s.liveRounds = map[string]int{}
	}
	s.liveRounds[convID]++
	s.phaseMu.Unlock()
	return func() {
		s.phaseMu.Lock()
		if s.liveRounds[convID] <= 1 {
			delete(s.liveRounds, convID)
		} else {
			s.liveRounds[convID]--
		}
		s.phaseMu.Unlock()
	}
}

func (s *Service) roundLive(convID string) bool {
	s.phaseMu.Lock()
	defer s.phaseMu.Unlock()
	return s.liveRounds[convID] > 0
}

// outcomePhase maps a reviewed outcome to the conversation
// phase. Success/partial/unknown/needs-approval go to
// reviewing (main agent reads the final_report and
// continues); failure/timeout to failed; cancellation back
// to idle. None of them lock the conversation.
func outcomePhase(outcome string) (conversation.Phase, string) {
	switch outcome {
	case conversation.OutcomeSuccess, conversation.OutcomePartial,
		conversation.OutcomeUnknown, conversation.OutcomeNeedsApproval:
		return conversation.PhaseReviewing, outcome
	case conversation.OutcomeCancelled:
		return conversation.PhaseIdle, outcome
	default: // failed / timeout
		return conversation.PhaseFailed, outcome
	}
}

// reviewedTaskOutcome audits a terminal task's structured
// result (Phase 4: not status alone — a partial envelope or
// an ok envelope with unresolved items reviews as partial)
// and maps it to the conversation phase + outcome label.
func (s *Service) reviewedTaskOutcome(taskID string) (conversation.Phase, string, bool) {
	if s.Tasks == nil || taskID == "" {
		return "", "", false
	}
	detail, err := s.Tasks.TaskResultDetail(taskID)
	if err != nil {
		return conversation.PhaseReviewing, conversation.OutcomeUnknown, true
	}
	if !detail.Terminal {
		return conversation.PhaseRunning, "", true
	}
	review := conversation.ReviewResult(conversation.ReviewInput{
		Objective: detail.Objective, TaskStatus: detail.TaskStatus,
		ErrorCode: detail.ErrorCode, Result: detail.Result,
	})
	to, outcome := outcomePhase(review.Outcome)
	return to, outcome, true
}

// syncPhaseWithTask moves a running/dispatching conversation
// to its outcome phase when the active task reached a terminal
// state. A conversation mid-discuss (thinking/responding —
// the user is talking while the task runs) is NOT yanked: the
// discuss round's end restores the outcome phase instead.
func (s *Service) syncPhaseWithTask(ctx context.Context, convID string) {
	if s.Tasks == nil {
		return
	}
	conv, err := s.Conversations.GetConversation(ctx, convID)
	if err != nil || conv.ActiveTaskID == "" {
		return
	}
	if conv.Phase != conversation.PhaseRunning && conv.Phase != conversation.PhaseDispatching {
		return
	}
	to, outcome, ok := s.reviewedTaskOutcome(conv.ActiveTaskID)
	if !ok || to == conversation.PhaseRunning {
		return
	}
	_, _, _ = s.transition(ctx, convID, conversation.PhaseTransition{
		To: to, TaskID: conv.ActiveTaskID, Event: "task_finished",
		Outcome: outcome, IdempotencyKey: "task-finished:" + conv.ActiveTaskID,
	})
}

// recoverPhase reclaims an in-flight phase left by a dead
// process and re-attaches durable bindings. Called on
// conversation resolve/read; a no-op while a live round in
// this process owns the conversation, and for resting phases.
func (s *Service) recoverPhase(ctx context.Context, convID string) {
	if s.Conversations == nil || s.roundLive(convID) {
		return
	}
	conv, err := s.Conversations.GetConversation(ctx, convID)
	if err != nil {
		return
	}
	recoverTo := func(to conversation.Phase, taskID, event string) {
		_, _, _ = s.transition(ctx, convID, conversation.PhaseTransition{
			To: to, TaskID: taskID, Event: event,
		})
	}
	taskOutcome := func(taskID string) (conversation.Phase, string, bool) {
		return s.reviewedTaskOutcome(taskID)
	}
	switch conv.Phase {
	case conversation.PhaseThinking, conversation.PhaseResponding:
		// The round died with the process; the user entry is
		// in history and a retry is safe. Restore whatever the
		// bindings dictate.
		if to, outcome, ok := taskOutcome(conv.ActiveTaskID); ok && conv.ActiveTaskID != "" {
			_, _, _ = s.transition(ctx, convID, conversation.PhaseTransition{
				To: to, TaskID: conv.ActiveTaskID,
				Event: "recovery_interrupted_round", Outcome: outcome,
			})
		} else if conv.ActiveProposalID != "" {
			s.transitionToWaiting(ctx, convID, conv.ActiveProposalID,
				"recovery_interrupted_round")
		} else {
			recoverTo(conversation.PhaseIdle, "", "recovery_interrupted_round")
		}
	case conversation.PhaseDispatching:
		if conv.ActiveTaskID != "" {
			if to, outcome, ok := taskOutcome(conv.ActiveTaskID); ok {
				_, _, _ = s.transition(ctx, convID, conversation.PhaseTransition{
					To: to, TaskID: conv.ActiveTaskID,
					Event: "recovery_dispatch", Outcome: outcome,
				})
			}
			return
		}
		// Crash between task creation and the running
		// transition: adopt the bound task created during this
		// dispatch (created at/after the dispatching stamp),
		// never an older task from a previous dispatch.
		ps, ok := s.phaseStore()
		if !ok {
			return
		}
		taskID, status, createdAt, found, err := ps.LatestBoundTask(ctx, convID)
		if err == nil && found && !createdAt.Before(conv.PhaseUpdatedAt) {
			_, _, _ = s.Conversations.AppendEntry(ctx, conversation.Entry{
				ConversationID: convID, Kind: conversation.KindInternalEvent,
				Content: "task_dispatched " + taskID + " (recovered)",
				TaskID:  taskID, Mode: conversation.ModeWork,
				IdempotencyKey: "task-dispatch:" + taskID,
				Meta:           map[string]string{"event": "task_dispatched", "recovered": "true"},
			})
			to, outcome := conversation.PhaseRunning, ""
			if conversation.TaskStatusTerminal(status) {
				to, outcome, _ = s.reviewedTaskOutcome(taskID)
			}
			_, _, _ = s.transition(ctx, convID, conversation.PhaseTransition{
				To: to, TaskID: taskID, Event: "recovery_dispatch_adopted",
				Outcome: outcome,
			})
			s.syncTaskReports(ctx, convID)
			return
		}
		// No task was created: back to confirmation when a
		// proposal is pending, else idle.
		if conv.ActiveProposalID != "" {
			recoverTo(conversation.PhaseWaitingApproval, "", "recovery_dispatch_aborted")
		} else {
			recoverTo(conversation.PhaseIdle, "", "recovery_dispatch_aborted")
		}
	case conversation.PhaseRunning:
		if conv.ActiveTaskID == "" {
			recoverTo(conversation.PhaseIdle, "", "recovery_no_active_task")
			return
		}
		s.syncPhaseWithTask(ctx, convID)
	case conversation.PhaseIdle:
		// Inconsistent resting state (crash between binding
		// and phase write is impossible — one transaction —
		// but a task adopted by another path can land here):
		// re-attach a still-active bound task.
		if conv.ActiveTaskID != "" && s.Tasks != nil {
			if _, _, _, terminal, err := s.Tasks.TaskState(conv.ActiveTaskID); err == nil && !terminal {
				recoverTo(conversation.PhaseRunning, conv.ActiveTaskID, "recovery_reattach_task")
			}
		}
	case conversation.PhaseProposalReady, conversation.PhaseWaitingApproval:
		// A pending proposal survives restart; only a binding
		// whose proposal entry is gone is reclaimed.
		if conv.ActiveProposalID == "" {
			recoverTo(conversation.PhaseIdle, "", "recovery_invalid_proposal")
			return
		}
		entries, err := s.Conversations.ListEntries(ctx, convID, 0, 0)
		if err != nil {
			return
		}
		for _, e := range entries {
			if e.ID == conv.ActiveProposalID && e.Kind == conversation.KindProposal {
				return
			}
		}
		recoverTo(conversation.PhaseIdle, "", "recovery_invalid_proposal")
	}
}

// ---- explicit phase surface (Phase 3 builds on this) ----

// PhaseTransitionRequest is the POST .../phase body.
type PhaseTransitionRequest struct {
	To              string `json:"to"`
	ProposalID      string `json:"proposal_id"`
	TaskID          string `json:"task_id"`
	Event           string `json:"event"`
	Outcome         string `json:"outcome"`
	IdempotencyKey  string `json:"idempotency_key"`
	ExpectedVersion *int64 `json:"expected_version"`
}

func phaseError(err error) *Error {
	switch {
	case errors.Is(err, conversation.ErrNotFound):
		return &Error{404, errcode.NotFound, "会话不存在"}
	case errors.Is(err, conversation.ErrIllegalPhaseTransition),
		errors.Is(err, conversation.ErrPhaseConflict),
		errors.Is(err, conversation.ErrPhaseBinding):
		return &Error{409, errcode.PhaseConflict, err.Error()}
	default:
		return &Error{500, errcode.StoreError, err.Error()}
	}
}

// TransitionPhase applies one explicit guarded phase move
// (state layer only: dispatching here does not create a task —
// execution stays with CreateTask / the Phase 3 confirm flow).
func (s *Service) TransitionPhase(ctx context.Context, convID string, req PhaseTransitionRequest) (map[string]any, *Error) {
	if s.Conversations == nil {
		return nil, s.conversationsUnavailable()
	}
	to, ok := conversation.NormalizePhase(req.To)
	if !ok {
		return nil, &Error{400, errcode.BadRequest, "未知阶段：" + req.To}
	}
	s.syncTaskReports(ctx, convID)
	// A live Phase-3 proposal may only leave the pending
	// state through confirm/reject/cancel (version-checked);
	// the raw phase API must not become a bypass around the
	// confirm button.
	if to == conversation.PhaseDispatching || to == conversation.PhaseIdle {
		if p, found := s.activeProposal(ctx, convID); found &&
			p.Status == conversation.ProposalPending {
			return nil, &Error{409, errcode.ProposalConflict,
				"有待确认提案，请用确认/拒绝按钮处理，不能直接切换阶段绕过确认"}
		}
	}
	// No recovery reclaim here: an explicit transition caller
	// is a live actor driving the phase (e.g. thinking ->
	// proposal_ready in Phase 3 planning); recovery of
	// orphaned in-flight phases happens on read/resolve.
	stored, applied, err := s.transition(ctx, convID, conversation.PhaseTransition{
		To: to, ProposalID: req.ProposalID, TaskID: req.TaskID,
		Event: req.Event, Outcome: req.Outcome,
		IdempotencyKey: req.IdempotencyKey, ExpectedVersion: req.ExpectedVersion,
	})
	if err != nil {
		return nil, phaseError(err)
	}
	return map[string]any{
		"conversation": s.conversationDTOWithTask(stored), "applied": applied,
	}, nil
}

// CancelProposal rejects/cancels the pending proposal:
// proposal_ready|waiting_for_approval -> idle, binding
// cleared. The proposal entry stays in history. When a
// Phase-3 proposal row is pending it is marked cancelled in
// the same transaction (DecideProposal), so its confirm
// button can never execute afterwards.
func (s *Service) CancelProposal(ctx context.Context, convID string) (map[string]any, *Error) {
	if s.Conversations == nil {
		return nil, s.conversationsUnavailable()
	}
	s.recoverPhase(ctx, convID)
	if p, found := s.activeProposal(ctx, convID); found &&
		p.Status == conversation.ProposalPending {
		return s.CancelProposalVersion(ctx, convID, p.ID,
			ConfirmProposalRequest{Version: p.Version})
	}
	conv, err := s.Conversations.GetConversation(ctx, convID)
	if err != nil {
		return nil, phaseError(err)
	}
	if conv.Phase != conversation.PhaseProposalReady && conv.Phase != conversation.PhaseWaitingApproval {
		return nil, &Error{409, errcode.PhaseConflict,
			fmt.Sprintf("当前阶段 %s 没有待确认方案", conv.Phase)}
	}
	stored, applied, err := s.transition(ctx, convID, conversation.PhaseTransition{
		To: conversation.PhaseIdle, Event: "proposal_cancelled",
	})
	if err != nil {
		return nil, phaseError(err)
	}
	return map[string]any{
		"conversation": s.conversationDTOWithTask(stored), "applied": applied,
	}, nil
}

// CancelActiveTask cancels the conversation's active task
// through the task machine, then returns the conversation to
// idle. A task that already finished syncs its outcome phase
// instead (cancel is then a no-op report).
func (s *Service) CancelActiveTask(ctx context.Context, convID string) (map[string]any, *Error) {
	if s.Conversations == nil {
		return nil, s.conversationsUnavailable()
	}
	if s.Tasks == nil {
		return nil, &Error{503, errcode.Unavailable, "任务服务未就绪"}
	}
	s.syncTaskReports(ctx, convID)
	s.recoverPhase(ctx, convID)
	conv, err := s.Conversations.GetConversation(ctx, convID)
	if err != nil {
		return nil, phaseError(err)
	}
	if conv.ActiveTaskID == "" {
		return nil, &Error{409, errcode.PhaseConflict, "当前会话没有执行中的任务"}
	}
	taskID := conv.ActiveTaskID
	if _, _, _, terminal, terr := s.Tasks.TaskState(taskID); terr == nil && terminal {
		s.syncTaskReports(ctx, convID)
		s.syncPhaseWithTask(ctx, convID)
		fresh, _ := s.Conversations.GetConversation(ctx, convID)
		return map[string]any{
			"conversation": s.conversationDTOWithTask(fresh),
			"task_id":      taskID, "cancelled": false,
		}, nil
	}
	if cerr := s.Tasks.Cancel(taskID); cerr != nil {
		return nil, &Error{cerr.Status, cerr.Code, cerr.Msg}
	}
	// The task machine owns the task's own transition (queued/
	// waiting cancel immediately; running cancels via ctx and
	// lands cancelled asynchronously). The conversation returns
	// to idle now — it is never held hostage by the task — and
	// the final_report sync records the conclusion when the
	// task row settles.
	stored, applied, err := s.transition(ctx, convID, conversation.PhaseTransition{
		To: conversation.PhaseIdle, TaskID: taskID, Event: "task_cancelled",
		Outcome: "cancelled",
	})
	if err != nil {
		// Mid-discuss phase (thinking while it ran): the round
		// end restores idle from the cancelled outcome.
		fresh, _ := s.Conversations.GetConversation(ctx, convID)
		return map[string]any{
			"conversation": s.conversationDTOWithTask(fresh),
			"task_id":      taskID, "cancelled": true, "applied": false,
		}, nil
	}
	return map[string]any{
		"conversation": s.conversationDTOWithTask(stored),
		"task_id":      taskID, "cancelled": true, "applied": applied,
	}, nil
}

// beginDiscussPhase claims the conversation for one discuss
// round: -> thinking with a CAS on the version read at
// resolve time, so two concurrent rounds (or a round racing a
// dispatch) have exactly one winner; the loser gets a 409
// instead of interleaving history. Talking while a task runs
// (running -> thinking) and modifying a proposal
// (proposal_ready/waiting_for_approval -> thinking) are legal
// entries and keep their bindings. Returns the round release
// func; a nil phase store (partial assembly) degrades to the
// legacy unguarded round.
func (s *Service) beginDiscussPhase(ctx context.Context, conv *conversation.Conversation) (func(), *Error) {
	if _, ok := s.phaseStore(); !ok {
		return func() {}, nil
	}
	// Register the live round BEFORE the transition so a
	// concurrent read's recovery never reclaims this round's
	// thinking phase in the gap.
	endRound := s.beginRound(conv.ID)
	version := conv.PhaseVersion
	stored, _, err := s.transition(ctx, conv.ID, conversation.PhaseTransition{
		To: conversation.PhaseThinking, Event: "discuss_started",
		ExpectedVersion: &version,
	})
	if err != nil {
		endRound()
		return nil, phaseError(err)
	}
	*conv = stored
	return endRound, nil
}

// endDiscussPhase restores the resting phase after a discuss
// round: still-running task -> running; task finished during
// the round -> its outcome phase (report synced first, so the
// main agent's next round reads it); pending proposal ->
// proposal_ready; model failure -> failed (never locking the
// conversation); otherwise idle.
func (s *Service) endDiscussPhase(ctx context.Context, convID string, roundFailed bool) string {
	if _, ok := s.phaseStore(); !ok {
		return ""
	}
	s.syncTaskReports(ctx, convID)
	conv, err := s.Conversations.GetConversation(ctx, convID)
	if err != nil {
		return ""
	}
	if conv.Phase != conversation.PhaseThinking && conv.Phase != conversation.PhaseResponding {
		return string(conv.Phase) // someone else already moved it
	}
	to, outcome, event := conversation.PhaseIdle, "", "discuss_finished"
	taskID := conv.ActiveTaskID
	switch {
	case taskID != "" && s.Tasks != nil:
		_, _, _, terminal, terr := s.Tasks.TaskState(taskID)
		switch {
		case terr == nil && !terminal:
			to, event = conversation.PhaseRunning, "discuss_finished_task_running"
			if roundFailed {
				event = "discuss_failed_task_running"
			}
		case terr == nil && terminal:
			to, outcome, _ = s.reviewedTaskOutcome(taskID)
			event = "task_finished"
		default:
			to, outcome, event = conversation.PhaseReviewing, "unknown", "task_finished"
		}
	case conv.ActiveProposalID != "":
		// A still-pending proposal was already presented;
		// the round end returns to waiting for the user's
		// confirm click (proposal_ready is the transient
		// pre-presentation stage inside proposal creation).
		if phase, ok := s.transitionToWaiting(ctx, convID,
			conv.ActiveProposalID, "discuss_finished_proposal_pending"); ok {
			return phase
		}
		return string(conv.Phase)
	case roundFailed:
		to, event = conversation.PhaseFailed, "discuss_failed"
	}
	stored, _, err := s.transition(ctx, convID, conversation.PhaseTransition{
		To: to, TaskID: taskID, Event: event, Outcome: outcome,
	})
	if err != nil {
		return string(conv.Phase)
	}
	return string(stored.Phase)
}

// transitionToWaiting moves thinking/responding back to
// waiting_for_approval through proposal_ready (the legal
// path in the phase table; thinking/responding have no
// direct edge to waiting).
func (s *Service) transitionToWaiting(ctx context.Context, convID, proposalEntryID, event string) (string, bool) {
	if _, _, err := s.transition(ctx, convID, conversation.PhaseTransition{
		To: conversation.PhaseProposalReady, ProposalID: proposalEntryID,
		Event: event,
	}); err != nil {
		return "", false
	}
	stored, _, err := s.transition(ctx, convID, conversation.PhaseTransition{
		To: conversation.PhaseWaitingApproval, ProposalID: proposalEntryID,
		Event: event,
	})
	if err != nil {
		return "", false
	}
	return string(stored.Phase), true
}
