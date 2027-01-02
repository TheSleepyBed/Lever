package conversationstore

// Phase transitions (Phase 2): one BEGIN IMMEDIATE transaction
// re-reads the conversation row, verifies the binding facts
// (proposal entry / task binding / active task status), plans
// the move with the domain guards, CAS-updates the phase
// columns on phase_version, and appends the phase event as an
// internal_event canonical entry — state and audit event
// commit together or not at all, across processes (daemon +
// collaboration MCP share state.db).
//
// Idempotency: a repeated IdempotencyKey returns the current
// state with applied=false (the original event entry carries
// the key); an identity move with matching bindings is the
// same no-op. A stale ExpectedVersion loses with
// ErrPhaseConflict — concurrent transitions have one winner.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"lever/internal/agent/conversation"
	"lever/internal/infrastructure/database"
)

// TransitionPhase implements conversation.PhaseStore.
func (s *Store) TransitionPhase(ctx context.Context, conversationID string, req conversation.PhaseTransition) (conversation.Conversation, bool, error) {
	if conversationID == "" {
		return conversation.Conversation{}, false, conversation.ErrNotFound
	}
	if !conversation.ValidPhase(req.To) {
		return conversation.Conversation{}, false,
			fmt.Errorf("%w: unknown phase %q", conversation.ErrIllegalPhaseTransition, req.To)
	}
	var stored conversation.Conversation
	applied := false
	err := s.handle.InTx(func(q database.Querier) error {
		cur, err := s.getBy(ctx, q, `c.id = ?`, conversationID)
		if err != nil {
			return err
		}
		stored, applied, err = s.transitionTx(ctx, q, cur, req)
		return err
	})
	return stored, applied, err
}

// transitionTx applies one guarded phase move inside an
// existing transaction (Phase 3 proposal create/claim/decide
// compose several moves with the proposal row update so
// proposal + entry + phase commit atomically). cur must be
// the row as read inside this transaction.
func (s *Store) transitionTx(ctx context.Context, q database.Querier, cur conversation.Conversation, req conversation.PhaseTransition) (conversation.Conversation, bool, error) {
	conversationID := cur.ID
	stored := cur
	// Idempotent replay: this exact event already landed.
	if req.IdempotencyKey != "" {
		var n int
		if err := q.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM conversation_entries
			 WHERE conversation_id = ? AND idempotency_key = ?`,
			conversationID, "phase:"+req.IdempotencyKey).Scan(&n); err != nil {
			return stored, false, fmt.Errorf("conversationstore: phase dedup check: %w", err)
		}
		if n > 0 {
			return stored, false, nil
		}
	}
	if req.ExpectedVersion != nil && *req.ExpectedVersion != cur.PhaseVersion {
		return stored, false, fmt.Errorf("%w: expected version %d, current %d (phase %s)",
			conversation.ErrPhaseConflict, *req.ExpectedVersion, cur.PhaseVersion, cur.Phase)
	}
	facts, err := s.phaseFacts(ctx, q, cur, req)
	if err != nil {
		return stored, false, err
	}
	proposalID, taskID, err := conversation.PlanPhaseTransition(cur, req, facts)
	if err != nil {
		return stored, false, err
	}
	// Identity re-assert with unchanged bindings: no-op,
	// no version bump, no duplicate event.
	if req.To == cur.Phase && proposalID == cur.ActiveProposalID && taskID == cur.ActiveTaskID {
		return stored, false, nil
	}
	now := time.Now().UTC()
	res, err := q.ExecContext(ctx,
		`UPDATE conversations
		 SET phase = ?, phase_version = phase_version + 1,
		     active_proposal_id = ?, active_task_id = ?,
		     phase_updated_at = ?, updated_at = ?
		 WHERE id = ? AND phase_version = ?`,
		string(req.To), proposalID, taskID, fmtTime(now), fmtTime(now),
		conversationID, cur.PhaseVersion)
	if err != nil {
		return stored, false, fmt.Errorf("conversationstore: transition phase: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return stored, false, fmt.Errorf("%w: phase changed concurrently", conversation.ErrPhaseConflict)
	}
	meta := map[string]string{
		"event": "phase_transition", "from": string(cur.Phase),
		"to": string(req.To),
	}
	if req.Event != "" {
		meta["transition_event"] = req.Event
	}
	if req.Outcome != "" {
		meta["outcome"] = req.Outcome
	}
	if proposalID != "" {
		meta["proposal_id"] = proposalID
	}
	if taskID != "" {
		meta["task_id"] = taskID
	}
	metaJSON, _ := json.Marshal(meta)
	content := fmt.Sprintf("phase %s->%s", cur.Phase, req.To)
	if req.Event != "" {
		content += " (" + req.Event + ")"
	}
	idem := ""
	if req.IdempotencyKey != "" {
		idem = "phase:" + req.IdempotencyKey
	}
	entryTaskID := taskID
	if entryTaskID == "" {
		entryTaskID = req.TaskID
	}
	if _, err := q.ExecContext(ctx,
		`INSERT INTO conversation_entries
		 (id, conversation_id, seq, kind, content, task_id, mode,
		  meta_json, idempotency_key, created_at)
		 VALUES (?, ?, (SELECT COALESCE(MAX(seq),0)+1 FROM conversation_entries
		                WHERE conversation_id = ?),
		         'internal_event', ?, ?, ?, ?, ?, ?)`,
		conversation.NewID("entry-"), conversationID, conversationID,
		content, entryTaskID, string(cur.Mode), string(metaJSON),
		idem, fmtTime(now)); err != nil {
		return stored, false, fmt.Errorf("conversationstore: append phase event: %w", err)
	}
	stored, err = s.getBy(ctx, q, `c.id = ?`, conversationID)
	return stored, true, err
}

// phaseFacts reads the binding facts inside the transition
// transaction: proposal entry ownership, task binding, and
// both tasks' machine statuses.
func (s *Store) phaseFacts(ctx context.Context, q database.Querier, cur conversation.Conversation, req conversation.PhaseTransition) (conversation.PhaseFacts, error) {
	var facts conversation.PhaseFacts
	if req.ProposalID != "" {
		var n int
		if err := q.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM conversation_entries
			 WHERE id = ? AND conversation_id = ? AND kind = 'proposal'`,
			req.ProposalID, cur.ID).Scan(&n); err != nil {
			return facts, fmt.Errorf("conversationstore: proposal fact: %w", err)
		}
		facts.ProposalInConversation = n > 0
	}
	taskStatus := func(taskID string) (string, string, error) {
		var status, convID string
		err := q.QueryRowContext(ctx,
			`SELECT status, conversation_id FROM tasks WHERE id = ?`, taskID).
			Scan(&status, &convID)
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", nil
		}
		return status, convID, err
	}
	if req.TaskID != "" {
		status, convID, err := taskStatus(req.TaskID)
		if err != nil {
			return facts, fmt.Errorf("conversationstore: task fact: %w", err)
		}
		facts.RequestedTaskStatus = status
		facts.TaskBoundToConversation = convID == cur.ID && status != ""
	}
	if cur.ActiveTaskID != "" {
		status, _, err := taskStatus(cur.ActiveTaskID)
		if err != nil {
			return facts, fmt.Errorf("conversationstore: active task fact: %w", err)
		}
		facts.ActiveTaskStatus = status
	}
	return facts, nil
}

// LatestBoundTask implements conversation.PhaseStore.
func (s *Store) LatestBoundTask(ctx context.Context, conversationID string) (string, string, time.Time, bool, error) {
	var taskID, status, created string
	err := s.db.QueryRowContext(ctx,
		`SELECT id, status, created_at FROM tasks WHERE conversation_id = ?
		 ORDER BY seq DESC LIMIT 1`, conversationID).Scan(&taskID, &status, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", time.Time{}, false, nil
	}
	if err != nil {
		return "", "", time.Time{}, false, fmt.Errorf("conversationstore: latest bound task: %w", err)
	}
	return taskID, status, parseTime(created), true, nil
}
