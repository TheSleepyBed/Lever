package conversationstore

// Proposal confirmation claim/finalise/release (Phase 3).
// Confirmation is a two-step claim because creating the task
// (Task Engine) or workflow recipe happens outside this
// transaction, in the application layer:
//
//	pending --ClaimProposal--> confirmed --Finalize--> executed/created
//	                              |
//	                              +--ReleaseClaim--> pending (dispatch failed)
//
// Claim is the single-winner gate: id + conversation +
// version + status + expiry + phase binding are all checked
// inside one BEGIN IMMEDIATE transaction, so concurrent
// clicks have exactly one winner and a stale button (old
// version, superseded/rejected/expired) can never execute.
// Repeat clicks after execution return the recorded result
// (claimed=false) instead of creating a second task; task
// creation itself is also idempotency-keyed by proposal
// id+version in the application layer, so a crash between
// claim and finalise resumes without duplicating work.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"lever/internal/agent/conversation"
	"lever/internal/infrastructure/database"
)

// claimStaleAfter bounds how long a confirmed claim may sit
// without finalising before a repeat confirm may resume it
// (the claiming process died mid-dispatch). Concurrent clicks
// inside the window lose with ErrProposalConflict.
const claimStaleAfter = 2 * time.Minute

// ClaimProposal implements conversation.ProposalStore.
func (s *Store) ClaimProposal(ctx context.Context, conversationID, proposalID string, version int, confirmKey string, now time.Time) (conversation.Proposal, bool, error) {
	var stored conversation.Proposal
	claimed := false
	expired := false
	err := s.handle.InTx(func(q database.Querier) error {
		conv, err := s.getBy(ctx, q, `c.id = ?`, conversationID)
		if err != nil {
			return err
		}
		p, err := s.proposalBy(ctx, q,
			`conversation_id = ? AND id = ? AND version = ?`,
			conversationID, proposalID, version)
		if errors.Is(err, conversation.ErrProposalNotFound) {
			// The lineage exists but not this version: a stale
			// or forged button, conflict — not "not found".
			if _, lerr := s.proposalBy(ctx, q,
				`conversation_id = ? AND id = ? ORDER BY version DESC LIMIT 1`,
				conversationID, proposalID); lerr == nil {
				return fmt.Errorf("%w: proposal %s has no version %d",
					conversation.ErrProposalConflict, proposalID, version)
			}
		}
		if err != nil {
			return err
		}
		stored = p
		switch p.Status {
		case conversation.ProposalExecuted, conversation.ProposalCreated:
			return nil // repeat click: idempotent, result recorded
		case conversation.ProposalConfirmed:
			if now.Sub(p.UpdatedAt) < claimStaleAfter {
				return fmt.Errorf("%w: proposal %s v%d is already being confirmed",
					conversation.ErrProposalConflict, p.ID, p.Version)
			}
			// Stale claim (crashed dispatcher): resume it.
			// The phase should already be dispatching; the
			// application re-creates with the same task
			// idempotency key, so nothing duplicates.
			if _, err := q.ExecContext(ctx,
				`UPDATE proposals SET confirm_key = ?, updated_at = ?
				 WHERE id = ? AND version = ? AND status = 'confirmed'`,
				confirmKey, fmtTime(now), p.ID, p.Version); err != nil {
				return fmt.Errorf("conversationstore: resume claim: %w", err)
			}
			claimed = true
			stored, err = s.proposalBy(ctx, q,
				`conversation_id = ? AND id = ? AND version = ?`,
				conversationID, proposalID, version)
			return err
		case conversation.ProposalPending:
			// fall through to the checks below
		default:
			return fmt.Errorf("%w: proposal %s v%d is %s and cannot execute",
				conversation.ErrProposalConflict, p.ID, p.Version, p.Status)
		}
		if !p.ExpiresAt.IsZero() && !now.Before(p.ExpiresAt) {
			// Mark expired and free the conversation in this
			// transaction, then report expiry after commit
			// (returning the error inside would roll back).
			if _, err := q.ExecContext(ctx,
				`UPDATE proposals SET status = 'expired',
				     updated_at = ?, decided_at = ?
				 WHERE id = ? AND version = ? AND status = 'pending'`,
				fmtTime(now), fmtTime(now), p.ID, p.Version); err != nil {
				return fmt.Errorf("conversationstore: expire on claim: %w", err)
			}
			if conv.ActiveProposalID == p.EntryID &&
				(conv.Phase == conversation.PhaseProposalReady ||
					conv.Phase == conversation.PhaseWaitingApproval) {
				if _, _, err := s.transitionTx(ctx, q, conv, conversation.PhaseTransition{
					To: conversation.PhaseIdle, Event: "proposal_expired",
				}); err != nil {
					return err
				}
			}
			expired = true
			stored.Status = conversation.ProposalExpired
			return nil
		}
		// Binding: only the version the phase is actually
		// presenting may execute.
		if conv.ActiveProposalID != p.EntryID ||
			(conv.Phase != conversation.PhaseProposalReady &&
				conv.Phase != conversation.PhaseWaitingApproval) {
			return fmt.Errorf("%w: proposal %s v%d is not the active pending proposal (phase %s)",
				conversation.ErrProposalConflict, p.ID, p.Version, conv.Phase)
		}
		res, err := q.ExecContext(ctx,
			`UPDATE proposals SET status = 'confirmed', confirm_key = ?,
			     updated_at = ?, decided_at = ?
			 WHERE id = ? AND version = ? AND status = 'pending'`,
			confirmKey, fmtTime(now), fmtTime(now), p.ID, p.Version)
		if err != nil {
			return fmt.Errorf("conversationstore: claim proposal: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return fmt.Errorf("%w: proposal changed concurrently",
				conversation.ErrProposalConflict)
		}
		cur := conv
		if cur.Phase == conversation.PhaseProposalReady {
			cur, _, err = s.transitionTx(ctx, q, cur, conversation.PhaseTransition{
				To: conversation.PhaseWaitingApproval, ProposalID: p.EntryID,
				Event: "proposal_presented",
			})
			if err != nil {
				return err
			}
		}
		// waiting -> dispatching: the domain guard also
		// rejects dispatching over a still-running task.
		if _, _, err := s.transitionTx(ctx, q, cur, conversation.PhaseTransition{
			To: conversation.PhaseDispatching, ProposalID: p.EntryID,
			Event: "proposal_confirmed",
		}); err != nil {
			return err
		}
		claimed = true
		stored, err = s.proposalBy(ctx, q,
			`conversation_id = ? AND id = ? AND version = ?`,
			conversationID, proposalID, version)
		return err
	})
	if err != nil {
		return stored, false, err
	}
	if expired {
		return stored, false, fmt.Errorf("%w: proposal %s v%d expired at %s",
			conversation.ErrProposalExpired, stored.ID, stored.Version,
			stored.ExpiresAt.Format(time.RFC3339))
	}
	return stored, claimed, nil
}

// FinalizeProposal implements conversation.ProposalStore.
func (s *Store) FinalizeProposal(ctx context.Context, conversationID, proposalID string, version int, status conversation.ProposalStatus, resultKind, resultID string) (conversation.Proposal, error) {
	if status != conversation.ProposalExecuted &&
		status != conversation.ProposalCreated {
		return conversation.Proposal{}, fmt.Errorf(
			"%w: finalize status must be executed/created", conversation.ErrProposalConflict)
	}
	var stored conversation.Proposal
	err := s.handle.InTx(func(q database.Querier) error {
		conv, err := s.getBy(ctx, q, `c.id = ?`, conversationID)
		if err != nil {
			return err
		}
		p, err := s.proposalBy(ctx, q,
			`conversation_id = ? AND id = ? AND version = ?`,
			conversationID, proposalID, version)
		if err != nil {
			return err
		}
		stored = p
		if p.Status == status && p.ResultID == resultID {
			return nil // idempotent finalise
		}
		if p.Status != conversation.ProposalConfirmed {
			return fmt.Errorf("%w: proposal %s v%d is %s, not confirmed",
				conversation.ErrProposalConflict, p.ID, p.Version, p.Status)
		}
		now := time.Now().UTC()
		res, err := q.ExecContext(ctx,
			`UPDATE proposals SET status = ?, result_kind = ?,
			     result_id = ?, updated_at = ?, decided_at = ?
			 WHERE id = ? AND version = ? AND status = 'confirmed'`,
			string(status), resultKind, resultID,
			fmtTime(now), fmtTime(now), p.ID, p.Version)
		if err != nil {
			return fmt.Errorf("conversationstore: finalize proposal: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return fmt.Errorf("%w: proposal changed concurrently",
				conversation.ErrProposalConflict)
		}
		// Phase follows what was produced: a dispatched task
		// runs; a created workflow does not run, so the
		// conversation returns to idle for the user to run it
		// themselves later.
		switch {
		case status == conversation.ProposalExecuted &&
			(conv.Phase == conversation.PhaseDispatching ||
				conv.Phase == conversation.PhaseRunning):
			if _, _, err := s.transitionTx(ctx, q, conv, conversation.PhaseTransition{
				To: conversation.PhaseRunning, TaskID: resultID,
				Event: "task_dispatched",
			}); err != nil {
				return err
			}
		case status == conversation.ProposalCreated &&
			conv.Phase == conversation.PhaseDispatching:
			if _, _, err := s.transitionTx(ctx, q, conv, conversation.PhaseTransition{
				To: conversation.PhaseIdle, Event: "workflow_created",
				Outcome: "created",
			}); err != nil {
				return err
			}
		}
		stored, err = s.proposalBy(ctx, q,
			`conversation_id = ? AND id = ? AND version = ?`,
			conversationID, proposalID, version)
		return err
	})
	return stored, err
}

// ReleaseProposalClaim implements conversation.ProposalStore.
func (s *Store) ReleaseProposalClaim(ctx context.Context, conversationID, proposalID string, version int) (conversation.Proposal, error) {
	var stored conversation.Proposal
	err := s.handle.InTx(func(q database.Querier) error {
		conv, err := s.getBy(ctx, q, `c.id = ?`, conversationID)
		if err != nil {
			return err
		}
		p, err := s.proposalBy(ctx, q,
			`conversation_id = ? AND id = ? AND version = ?`,
			conversationID, proposalID, version)
		if err != nil {
			return err
		}
		stored = p
		if p.Status == conversation.ProposalPending {
			return nil
		}
		if p.Status != conversation.ProposalConfirmed {
			return fmt.Errorf("%w: proposal %s v%d is %s, no claim to release",
				conversation.ErrProposalConflict, p.ID, p.Version, p.Status)
		}
		now := time.Now().UTC()
		if _, err := q.ExecContext(ctx,
			`UPDATE proposals SET status = 'pending', confirm_key = '',
			     updated_at = ?, decided_at = ''
			 WHERE id = ? AND version = ? AND status = 'confirmed'`,
			fmtTime(now), p.ID, p.Version); err != nil {
			return fmt.Errorf("conversationstore: release claim: %w", err)
		}
		if conv.Phase == conversation.PhaseDispatching &&
			conv.ActiveProposalID == p.EntryID {
			if _, _, err := s.transitionTx(ctx, q, conv, conversation.PhaseTransition{
				To: conversation.PhaseWaitingApproval, ProposalID: p.EntryID,
				Event: "dispatch_failed",
			}); err != nil {
				return err
			}
		}
		stored, err = s.proposalBy(ctx, q,
			`conversation_id = ? AND id = ? AND version = ?`,
			conversationID, proposalID, version)
		return err
	})
	if errors.Is(err, conversation.ErrProposalNotFound) {
		return stored, err
	}
	return stored, err
}
