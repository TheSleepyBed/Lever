// Package conversationstore is the SQLite repository for the
// main-agent Conversation entity and its canonical history
// (Phase 1 unified context): conversations +
// conversation_entries in state.db are the single persistent
// fact source both discuss and work mode build context from,
// replacing frontend-localStorage-only history.
//
// It implements agent/conversation's Store interface. Appends
// run in one BEGIN IMMEDIATE transaction (database.InTx) so
// seq assignment and the idempotency/client-id dedup are
// atomic across processes (daemon + collaboration MCP share
// the file): a retry, restart replay or repeated legacy
// migration returns the existing entry instead of splicing a
// duplicate into history.
//
// Schema belongs to infrastructure/database (migration v6);
// this package contains no DDL.
package conversationstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"lever/internal/agent/conversation"
	"lever/internal/infrastructure/database"
	"lever/internal/observability/obs"
)

// Store borrows the shared database handle; the opener owns
// its lifetime.
type Store struct {
	handle *database.DB
	db     *sql.DB
	log    obs.Logger
}

func New(handle *database.DB, log obs.Logger) *Store {
	return &Store{handle: handle, db: handle.SQL(), log: obs.OrNop(log)}
}

func fmtTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func parseTime(v string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return time.Time{}
	}
	return t
}

const convCols = `c.id, c.title, c.mode, c.workspace, c.legacy_id,
	c.phase, c.phase_version, c.active_proposal_id, c.active_task_id,
	c.phase_updated_at, c.created_at, c.updated_at,
	(SELECT COUNT(*) FROM conversation_entries e WHERE e.conversation_id = c.id)`

func scanConversation(row interface{ Scan(...any) error }) (conversation.Conversation, error) {
	var c conversation.Conversation
	var mode, phase, phaseUpdated, created, updated string
	err := row.Scan(&c.ID, &c.Title, &mode, &c.Workspace, &c.LegacyID,
		&phase, &c.PhaseVersion, &c.ActiveProposalID, &c.ActiveTaskID,
		&phaseUpdated, &created, &updated, &c.EntryCount)
	if err != nil {
		return c, err
	}
	c.Mode, _ = conversation.NormalizeMode(mode)
	if c.Mode == "" {
		c.Mode = conversation.ModeDiscuss
	}
	c.Phase, _ = conversation.NormalizePhase(phase)
	if c.Phase == "" {
		c.Phase = conversation.PhaseIdle
	}
	c.PhaseUpdatedAt = parseTime(phaseUpdated)
	c.CreatedAt = parseTime(created)
	c.UpdatedAt = parseTime(updated)
	return c, nil
}

func (s *Store) getBy(ctx context.Context, q database.Querier, where string, arg string) (conversation.Conversation, error) {
	c, err := scanConversation(q.QueryRowContext(ctx,
		`SELECT `+convCols+` FROM conversations c WHERE `+where, arg))
	if errors.Is(err, sql.ErrNoRows) {
		return c, conversation.ErrNotFound
	}
	if err != nil {
		return c, fmt.Errorf("conversationstore: get conversation: %w", err)
	}
	return c, nil
}

// EnsureConversation implements conversation.Store.
func (s *Store) EnsureConversation(ctx context.Context, conv conversation.Conversation) (conversation.Conversation, bool, error) {
	if conv.ID == "" && conv.LegacyID == "" {
		conv.ID = conversation.NewID("conv-")
	}
	mode := conv.Mode
	if mode == "" {
		mode = conversation.ModeDiscuss
	}
	var stored conversation.Conversation
	created := false
	err := s.handle.InTx(func(q database.Querier) error {
		// Match by id first, then by legacy id (migration
		// re-run with a fresh client id must land on the same
		// row, never a duplicate conversation).
		var err error
		if conv.ID != "" {
			stored, err = s.getBy(ctx, q, `c.id = ?`, conv.ID)
		}
		if (conv.ID == "" || errors.Is(err, conversation.ErrNotFound)) && conv.LegacyID != "" {
			stored, err = s.getBy(ctx, q, `c.legacy_id = ?`, conv.LegacyID)
		}
		if err == nil {
			// Fill only empty fields; never clobber live state.
			title, workspace := stored.Title, stored.Workspace
			if title == "" {
				title = conv.Title
			}
			if workspace == "" {
				workspace = conv.Workspace
			}
			if title != stored.Title || workspace != stored.Workspace {
				if _, err := q.ExecContext(ctx,
					`UPDATE conversations SET title = ?, workspace = ? WHERE id = ?`,
					title, workspace, stored.ID); err != nil {
					return fmt.Errorf("conversationstore: fill conversation: %w", err)
				}
				stored.Title, stored.Workspace = title, workspace
			}
			return nil
		}
		if !errors.Is(err, conversation.ErrNotFound) {
			return err
		}
		now := time.Now().UTC()
		if !conv.CreatedAt.IsZero() {
			now = conv.CreatedAt
		}
		updated := conv.UpdatedAt
		if updated.IsZero() {
			updated = now
		}
		id := conv.ID
		if id == "" {
			id = conversation.NewID("conv-")
		}
		if _, err := q.ExecContext(ctx,
			`INSERT INTO conversations (id, title, mode, workspace, legacy_id, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			id, conv.Title, string(mode), conv.Workspace, conv.LegacyID,
			fmtTime(now), fmtTime(updated)); err != nil {
			return fmt.Errorf("conversationstore: create conversation: %w", err)
		}
		created = true
		stored, err = s.getBy(ctx, q, `c.id = ?`, id)
		return err
	})
	return stored, created, err
}

func (s *Store) GetConversation(ctx context.Context, id string) (conversation.Conversation, error) {
	return s.getBy(ctx, s.db, `c.id = ?`, id)
}

func (s *Store) GetByLegacyID(ctx context.Context, legacyID string) (conversation.Conversation, error) {
	if legacyID == "" {
		return conversation.Conversation{}, conversation.ErrNotFound
	}
	return s.getBy(ctx, s.db, `c.legacy_id = ?`, legacyID)
}

func (s *Store) ListConversations(ctx context.Context, limit int) ([]conversation.Conversation, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+convCols+` FROM conversations c ORDER BY c.updated_at DESC, c.id LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("conversationstore: list conversations: %w", err)
	}
	defer rows.Close()
	out := []conversation.Conversation{}
	for rows.Next() {
		c, err := scanConversation(rows)
		if err != nil {
			return nil, fmt.Errorf("conversationstore: list conversations: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// UpdateConversation patches title/mode/workspace. A mode
// switch is exactly this: same row, same history.
func (s *Store) UpdateConversation(ctx context.Context, id string, title *string, mode *conversation.Mode, workspace *string) error {
	var sets []string
	var args []any
	if title != nil {
		sets = append(sets, "title = ?")
		args = append(args, *title)
	}
	if mode != nil {
		sets = append(sets, "mode = ?")
		args = append(args, string(*mode))
	}
	if workspace != nil {
		sets = append(sets, "workspace = ?")
		args = append(args, *workspace)
	}
	if len(sets) == 0 {
		return nil
	}
	sets = append(sets, "updated_at = ?")
	args = append(args, fmtTime(time.Now().UTC()), id)
	res, err := s.db.ExecContext(ctx,
		`UPDATE conversations SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...)
	if err != nil {
		return fmt.Errorf("conversationstore: update conversation: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return conversation.ErrNotFound
	}
	return nil
}

func (s *Store) DeleteConversation(ctx context.Context, id string) (bool, error) {
	// Entries cascade via the FK (foreign_keys=ON posture).
	res, err := s.db.ExecContext(ctx, `DELETE FROM conversations WHERE id = ?`, id)
	if err != nil {
		return false, fmt.Errorf("conversationstore: delete conversation: %w", err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

const entryCols = `id, conversation_id, seq, kind, content, reasoning,
	tool_name, tool_call_id, task_id, mode, pinned,
	attachments_json, meta_json, client_id, idempotency_key, created_at`

func scanEntry(row interface{ Scan(...any) error }) (conversation.Entry, error) {
	var e conversation.Entry
	var kind, mode, attsJSON, metaJSON, created string
	var pinned int
	err := row.Scan(&e.ID, &e.ConversationID, &e.Seq, &kind, &e.Content,
		&e.Reasoning, &e.ToolName, &e.ToolCallID, &e.TaskID, &mode, &pinned,
		&attsJSON, &metaJSON, &e.ClientID, &e.IdempotencyKey, &created)
	if err != nil {
		return e, err
	}
	e.Kind = conversation.EntryKind(kind)
	e.Mode, _ = conversation.NormalizeMode(mode)
	e.Pinned = pinned != 0
	e.CreatedAt = parseTime(created)
	if attsJSON != "" && attsJSON != "[]" {
		_ = json.Unmarshal([]byte(attsJSON), &e.Attachments)
	}
	if metaJSON != "" && metaJSON != "{}" {
		_ = json.Unmarshal([]byte(metaJSON), &e.Meta)
	}
	return e, nil
}

// AppendEntry implements conversation.Store: dedup by
// idempotency key, then client id, inside the same
// BEGIN IMMEDIATE transaction that assigns seq.
func (s *Store) AppendEntry(ctx context.Context, e conversation.Entry) (conversation.Entry, bool, error) {
	if e.ConversationID == "" {
		return e, false, errors.New("conversationstore: conversation_id is required")
	}
	if !conversation.ValidKind(e.Kind) {
		return e, false, fmt.Errorf("conversationstore: unknown entry kind %q", e.Kind)
	}
	if e.ID == "" {
		e.ID = conversation.NewID("entry-")
	}
	attsJSON, err := json.Marshal(e.Attachments)
	if err != nil {
		return e, false, err
	}
	if e.Attachments == nil {
		attsJSON = []byte("[]")
	}
	metaJSON, err := json.Marshal(e.Meta)
	if err != nil {
		return e, false, err
	}
	if e.Meta == nil {
		metaJSON = []byte("{}")
	}
	created := false
	var stored conversation.Entry
	err = s.handle.InTx(func(q database.Querier) error {
		for _, dedup := range []struct{ col, val string }{
			{"idempotency_key", e.IdempotencyKey},
			{"client_id", e.ClientID},
		} {
			if dedup.val == "" {
				continue
			}
			existing, err := scanEntry(q.QueryRowContext(ctx,
				`SELECT `+entryCols+` FROM conversation_entries
				 WHERE conversation_id = ? AND `+dedup.col+` = ?`,
				e.ConversationID, dedup.val))
			if err == nil {
				stored = existing
				return nil // idempotent replay: no duplicate splice
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("conversationstore: dedup check: %w", err)
			}
		}
		var convCount int
		if err := q.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM conversations WHERE id = ?`,
			e.ConversationID).Scan(&convCount); err != nil {
			return fmt.Errorf("conversationstore: check conversation: %w", err)
		}
		if convCount == 0 {
			return conversation.ErrNotFound
		}
		now := e.CreatedAt
		if now.IsZero() {
			now = time.Now().UTC()
		}
		pinned := 0
		if e.Pinned {
			pinned = 1
		}
		if _, err := q.ExecContext(ctx,
			`INSERT INTO conversation_entries
			 (id, conversation_id, seq, kind, content, reasoning, tool_name,
			  tool_call_id, task_id, mode, pinned, attachments_json, meta_json,
			  client_id, idempotency_key, created_at)
			 VALUES (?, ?, (SELECT COALESCE(MAX(seq),0)+1 FROM conversation_entries
			                WHERE conversation_id = ?),
			         ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			e.ID, e.ConversationID, e.ConversationID, string(e.Kind), e.Content,
			e.Reasoning, e.ToolName, e.ToolCallID, e.TaskID, string(e.Mode),
			pinned, string(attsJSON), string(metaJSON), e.ClientID,
			e.IdempotencyKey, fmtTime(now)); err != nil {
			return fmt.Errorf("conversationstore: append entry: %w", err)
		}
		if _, err := q.ExecContext(ctx,
			`UPDATE conversations SET updated_at = ? WHERE id = ?`,
			fmtTime(now), e.ConversationID); err != nil {
			return fmt.Errorf("conversationstore: touch conversation: %w", err)
		}
		created = true
		var err error
		stored, err = scanEntry(q.QueryRowContext(ctx,
			`SELECT `+entryCols+` FROM conversation_entries WHERE id = ?`, e.ID))
		return err
	})
	return stored, created, err
}

func (s *Store) ListEntries(ctx context.Context, conversationID string, afterSeq int64, limit int) ([]conversation.Entry, error) {
	query := `SELECT ` + entryCols + ` FROM conversation_entries
		WHERE conversation_id = ? AND seq > ? ORDER BY seq ASC`
	args := []any{conversationID, afterSeq}
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("conversationstore: list entries: %w", err)
	}
	defer rows.Close()
	out := []conversation.Entry{}
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			return nil, fmt.Errorf("conversationstore: list entries: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
