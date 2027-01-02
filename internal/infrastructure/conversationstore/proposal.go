package conversationstore

// Execution proposals (Phase 3): versioned proposal rows in
// state.db (schema v8). Every mutation runs in one
// BEGIN IMMEDIATE transaction together with the canonical
// proposal entry and the phase transition(s), so a proposal,
// its history entry and the conversation phase can never
// disagree — across processes too (daemon + collaboration
// MCP share the file). The partial unique index
// idx_proposals_one_active additionally guarantees at most
// one pending/confirmed version per conversation.
//
// No DDL here; schema belongs to infrastructure/database.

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

const proposalCols = `id, version, conversation_id, kind, status, title,
	payload_json, entry_id, idempotency_key, confirm_key,
	result_kind, result_id, expires_at, created_at, updated_at, decided_at`

func scanProposal(row interface{ Scan(...any) error }) (conversation.Proposal, error) {
	var p conversation.Proposal
	var kind, status, payload, expires, created, updated, decided string
	err := row.Scan(&p.ID, &p.Version, &p.ConversationID, &kind, &status,
		&p.Title, &payload, &p.EntryID, &p.IdempotencyKey, &p.ConfirmKey,
		&p.ResultKind, &p.ResultID, &expires, &created, &updated, &decided)
	if err != nil {
		return p, err
	}
	// Payload carries the normalised proposal body; columns
	// are the lifecycle authority and overlay it.
	_ = json.Unmarshal([]byte(payload), &p)
	p.Kind = conversation.ProposalKind(kind)
	p.Status = conversation.ProposalStatus(status)
	p.ExpiresAt = parseTime(expires)
	p.CreatedAt = parseTime(created)
	p.UpdatedAt = parseTime(updated)
	p.DecidedAt = parseTime(decided)
	return p, nil
}

func (s *Store) proposalBy(ctx context.Context, q database.Querier, where string, args ...any) (conversation.Proposal, error) {
	p, err := scanProposal(q.QueryRowContext(ctx,
		`SELECT `+proposalCols+` FROM proposals WHERE `+where, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return p, conversation.ErrProposalNotFound
	}
	if err != nil {
		return p, fmt.Errorf("conversationstore: get proposal: %w", err)
	}
	return p, nil
}

// GetProposal implements conversation.ProposalStore.
func (s *Store) GetProposal(ctx context.Context, conversationID, proposalID string, version int) (conversation.Proposal, error) {
	if version > 0 {
		return s.proposalBy(ctx, s.db,
			`conversation_id = ? AND id = ? AND version = ?`,
			conversationID, proposalID, version)
	}
	return s.proposalBy(ctx, s.db,
		`conversation_id = ? AND id = ? ORDER BY version DESC LIMIT 1`,
		conversationID, proposalID)
}

// ListProposals implements conversation.ProposalStore.
func (s *Store) ListProposals(ctx context.Context, conversationID string) ([]conversation.Proposal, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+proposalCols+` FROM proposals
		 WHERE conversation_id = ? ORDER BY created_at ASC, version ASC`,
		conversationID)
	if err != nil {
		return nil, fmt.Errorf("conversationstore: list proposals: %w", err)
	}
	defer rows.Close()
	out := []conversation.Proposal{}
	for rows.Next() {
		p, err := scanProposal(rows)
		if err != nil {
			return nil, fmt.Errorf("conversationstore: list proposals: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ActiveProposal implements conversation.ProposalStore: the
// pending/confirmed version (the unique index guarantees at
// most one), regardless of phase bookkeeping.
func (s *Store) ActiveProposal(ctx context.Context, conversationID string) (conversation.Proposal, bool, error) {
	p, err := s.proposalBy(ctx, s.db,
		`conversation_id = ? AND status IN ('pending','confirmed')
		 ORDER BY version DESC LIMIT 1`, conversationID)
	if errors.Is(err, conversation.ErrProposalNotFound) {
		return conversation.Proposal{}, false, nil
	}
	return p, err == nil, err
}

func insertProposalEntry(ctx context.Context, q database.Querier, p conversation.Proposal, now time.Time) (string, error) {
	entryID := conversation.NewID("entry-")
	meta, _ := json.Marshal(map[string]string{
		"event": "proposal_created", "proposal_id": p.ID,
		"version": fmt.Sprint(p.Version), "kind": string(p.Kind),
		"status":                         string(conversation.ProposalPending),
		conversation.ModelContentMetaKey: p.RenderPlan(),
	})
	if _, err := q.ExecContext(ctx,
		`INSERT INTO conversation_entries
		 (id, conversation_id, seq, kind, content, mode, meta_json, created_at)
		 VALUES (?, ?, (SELECT COALESCE(MAX(seq),0)+1 FROM conversation_entries
		                WHERE conversation_id = ?),
		         'proposal', ?, 'discuss', ?, ?)`,
		entryID, p.ConversationID, p.ConversationID,
		p.RenderPlanUser(), string(meta), fmtTime(now)); err != nil {
		return "", fmt.Errorf("conversationstore: append proposal entry: %w", err)
	}
	return entryID, nil
}

// CreateProposalVersion implements conversation.ProposalStore.
func (s *Store) CreateProposalVersion(ctx context.Context, p conversation.Proposal) (conversation.Proposal, bool, error) {
	if p.ConversationID == "" {
		return p, false, conversation.ErrNotFound
	}
	var stored conversation.Proposal
	created := false
	err := s.handle.InTx(func(q database.Querier) error {
		conv, err := s.getBy(ctx, q, `c.id = ?`, p.ConversationID)
		if err != nil {
			return err
		}
		// Idempotent replay of the same send: return the
		// version it already created, never a duplicate.
		if p.IdempotencyKey != "" {
			existing, err := s.proposalBy(ctx, q,
				`conversation_id = ? AND idempotency_key = ?`,
				p.ConversationID, p.IdempotencyKey)
			if err == nil {
				stored = existing
				return nil
			}
			if !errors.Is(err, conversation.ErrProposalNotFound) {
				return err
			}
		}
		now := time.Now().UTC()
		// Supersede the still-pending version of this lineage
		// (modification) — or refuse when a DIFFERENT lineage
		// is pending/confirmed: one confirm button at a time.
		active, err := s.proposalBy(ctx, q,
			`conversation_id = ? AND status IN ('pending','confirmed')
			 ORDER BY version DESC LIMIT 1`, p.ConversationID)
		switch {
		case err == nil && active.Status == conversation.ProposalConfirmed:
			return fmt.Errorf("%w: proposal %s v%d is being confirmed",
				conversation.ErrProposalConflict, active.ID, active.Version)
		case err == nil && p.ID != "" && active.ID != p.ID:
			return fmt.Errorf("%w: proposal %s v%d is still pending; confirm, reject or modify it first",
				conversation.ErrProposalConflict, active.ID, active.Version)
		case err == nil:
			// Same lineage (or caller did not name one and a
			// pending version exists: this is its modification).
			p.ID = active.ID
			p.Version = active.Version + 1
			if _, err := q.ExecContext(ctx,
				`UPDATE proposals SET status = 'superseded',
				     updated_at = ?, decided_at = ?
				 WHERE id = ? AND version = ? AND status = 'pending'`,
				fmtTime(now), fmtTime(now), active.ID, active.Version); err != nil {
				return fmt.Errorf("conversationstore: supersede proposal: %w", err)
			}
		case errors.Is(err, conversation.ErrProposalNotFound):
			if p.ID == "" {
				p.ID = conversation.NewID("prop-")
			}
			// New lineage, or a lineage whose last version is
			// terminal: version continues monotonically.
			var maxVersion sql.NullInt64
			if err := q.QueryRowContext(ctx,
				`SELECT MAX(version) FROM proposals
				 WHERE conversation_id = ? AND id = ?`,
				p.ConversationID, p.ID).Scan(&maxVersion); err != nil {
				return fmt.Errorf("conversationstore: proposal version: %w", err)
			}
			p.Version = int(maxVersion.Int64) + 1
		default:
			return err
		}
		p.Status = conversation.ProposalPending
		p.CreatedAt, p.UpdatedAt = now, now
		p.DecidedAt = time.Time{}
		p.ResultKind, p.ResultID, p.ConfirmKey = "", "", ""
		entryID, err := insertProposalEntry(ctx, q, p, now)
		if err != nil {
			return err
		}
		p.EntryID = entryID
		payload, err := json.Marshal(p)
		if err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx,
			`INSERT INTO proposals
			 (id, version, conversation_id, kind, status, title,
			  payload_json, entry_id, idempotency_key, expires_at,
			  created_at, updated_at)
			 VALUES (?, ?, ?, ?, 'pending', ?, ?, ?, ?, ?, ?, ?)`,
			p.ID, p.Version, p.ConversationID, string(p.Kind), p.Title,
			string(payload), entryID, p.IdempotencyKey,
			fmtTime(p.ExpiresAt), fmtTime(now), fmtTime(now)); err != nil {
			return fmt.Errorf("conversationstore: insert proposal: %w", err)
		}
		// Phase: (thinking/responding/…) -> proposal_ready ->
		// waiting_for_approval, bound to the new entry. From a
		// resting phase the round should already be thinking;
		// proposal_ready/waiting (modification round already
		// restored) rebinds through thinking.
		cur := conv
		if cur.Phase == conversation.PhaseProposalReady ||
			cur.Phase == conversation.PhaseWaitingApproval {
			cur, _, err = s.transitionTx(ctx, q, cur, conversation.PhaseTransition{
				To: conversation.PhaseThinking, Event: "proposal_modified",
			})
			if err != nil {
				return err
			}
		}
		if cur.Phase != conversation.PhaseThinking &&
			cur.Phase != conversation.PhaseResponding {
			return fmt.Errorf("%w: cannot present a proposal from phase %s",
				conversation.ErrProposalConflict, cur.Phase)
		}
		cur, _, err = s.transitionTx(ctx, q, cur, conversation.PhaseTransition{
			To: conversation.PhaseProposalReady, ProposalID: entryID,
			Event: "proposal_created",
		})
		if err != nil {
			return err
		}
		if _, _, err := s.transitionTx(ctx, q, cur, conversation.PhaseTransition{
			To: conversation.PhaseWaitingApproval, ProposalID: entryID,
			Event: "proposal_presented",
		}); err != nil {
			return err
		}
		created = true
		stored, err = s.proposalBy(ctx, q,
			`conversation_id = ? AND id = ? AND version = ?`,
			p.ConversationID, p.ID, p.Version)
		return err
	})
	return stored, created, err
}

// DecideProposal implements conversation.ProposalStore
// (reject/cancel: pending -> terminal, phase -> idle,
// nothing created, conversation continues).
func (s *Store) DecideProposal(ctx context.Context, conversationID, proposalID string, version int, status conversation.ProposalStatus) (conversation.Proposal, error) {
	if status != conversation.ProposalRejected &&
		status != conversation.ProposalCancelled {
		return conversation.Proposal{}, fmt.Errorf(
			"%w: decide status must be rejected/cancelled", conversation.ErrProposalConflict)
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
		if p.Status != conversation.ProposalPending {
			// Already decided/superseded/executed: idempotent
			// report, no state change, nothing created.
			if p.Status.Terminal() {
				return nil
			}
			return fmt.Errorf("%w: proposal %s v%d is %s",
				conversation.ErrProposalConflict, p.ID, p.Version, p.Status)
		}
		now := time.Now().UTC()
		res, err := q.ExecContext(ctx,
			`UPDATE proposals SET status = ?, updated_at = ?, decided_at = ?
			 WHERE id = ? AND version = ? AND status = 'pending'`,
			string(status), fmtTime(now), fmtTime(now), p.ID, p.Version)
		if err != nil {
			return fmt.Errorf("conversationstore: decide proposal: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return fmt.Errorf("%w: proposal changed concurrently",
				conversation.ErrProposalConflict)
		}
		if conv.ActiveProposalID == p.EntryID &&
			(conv.Phase == conversation.PhaseProposalReady ||
				conv.Phase == conversation.PhaseWaitingApproval) {
			if _, _, err := s.transitionTx(ctx, q, conv, conversation.PhaseTransition{
				To: conversation.PhaseIdle, Event: "proposal_" + string(status),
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

// ExpirePendingProposals implements conversation.ProposalStore.
func (s *Store) ExpirePendingProposals(ctx context.Context, conversationID string, now time.Time) (int, error) {
	expired := 0
	err := s.handle.InTx(func(q database.Querier) error {
		rows, err := q.QueryContext(ctx,
			`SELECT id, version, entry_id FROM proposals
			 WHERE conversation_id = ? AND status = 'pending'
			   AND expires_at <> '' AND expires_at <= ?`,
			conversationID, fmtTime(now))
		if err != nil {
			return fmt.Errorf("conversationstore: expire scan: %w", err)
		}
		type due struct {
			id      string
			version int
			entryID string
		}
		var dues []due
		for rows.Next() {
			var d due
			if err := rows.Scan(&d.id, &d.version, &d.entryID); err != nil {
				rows.Close()
				return err
			}
			dues = append(dues, d)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, d := range dues {
			res, err := q.ExecContext(ctx,
				`UPDATE proposals SET status = 'expired',
				     updated_at = ?, decided_at = ?
				 WHERE id = ? AND version = ? AND status = 'pending'`,
				fmtTime(now), fmtTime(now), d.id, d.version)
			if err != nil {
				return fmt.Errorf("conversationstore: expire proposal: %w", err)
			}
			if n, _ := res.RowsAffected(); n == 1 {
				expired++
			}
			conv, err := s.getBy(ctx, q, `c.id = ?`, conversationID)
			if err != nil {
				return err
			}
			if conv.ActiveProposalID == d.entryID &&
				(conv.Phase == conversation.PhaseProposalReady ||
					conv.Phase == conversation.PhaseWaitingApproval) {
				if _, _, err := s.transitionTx(ctx, q, conv, conversation.PhaseTransition{
					To: conversation.PhaseIdle, Event: "proposal_expired",
				}); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return expired, err
}
