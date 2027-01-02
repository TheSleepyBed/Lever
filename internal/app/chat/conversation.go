package chat

// Canonical conversation history use cases (Phase 1 unified
// context): conversation CRUD/mode-switch, finished-task
// final_report sync, and idempotent legacy localStorage
// import. The domain types and context builder live in
// internal/agent/conversation; persistence behind its Store
// interface (infrastructure/conversationstore in production).
//
// When Service.Conversations is nil (partial assemblies), the
// legacy stateless behaviour is preserved exactly: discuss
// replays request messages, task mode takes the current text.
// Production compose always wires the store.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"lever/internal/agent/conversation"
	"lever/internal/infrastructure/errcode"
)

// ConversationRequest is the POST /api/chat/conversations body
// (create-or-ensure; legacy_id makes migration idempotent).
type ConversationRequest struct {
	Title     string `json:"title"`
	Mode      string `json:"mode"`
	Workspace string `json:"workspace"`
	LegacyID  string `json:"legacy_id"`
}

// ConversationPatch is the PATCH body; nil fields unchanged.
// Mode switch is a patch on the same conversation — history
// is neither copied nor dropped.
type ConversationPatch struct {
	Title     *string `json:"title"`
	Mode      *string `json:"mode"`
	Workspace *string `json:"workspace"`
}

func (s *Service) conversationsUnavailable() *Error {
	return &Error{503, errcode.Unavailable, "会话历史服务未就绪"}
}

func conversationDTO(c conversation.Conversation) map[string]any {
	return map[string]any{
		"id": c.ID, "title": c.Title, "mode": string(c.Mode),
		"workspace": c.Workspace, "legacy_id": c.LegacyID,
		// Phase 2 main-agent stage, separate from any task's
		// own status (active_task_status, when present, is the
		// task machine's word on the bound task).
		"phase": string(c.Phase), "phase_version": c.PhaseVersion,
		"active_proposal_id": c.ActiveProposalID,
		"active_task_id":     c.ActiveTaskID,
		"phase_updated_at":   c.PhaseUpdatedAt,
		"entry_count":        c.EntryCount,
		"created_at":         c.CreatedAt, "updated_at": c.UpdatedAt,
	}
}

// conversationDTOWithTask adds the bound task's live status so
// progress queries need no model round: phase says what the
// main agent is doing, active_task_status what the task
// machine says about the dispatched task.
func (s *Service) conversationDTOWithTask(c conversation.Conversation) map[string]any {
	dto := conversationDTO(c)
	if c.ActiveTaskID != "" && s.Tasks != nil {
		if status, _, _, _, err := s.Tasks.TaskState(c.ActiveTaskID); err == nil && status != "" {
			dto["active_task_status"] = status
		}
	}
	return dto
}

func entryDTO(e conversation.Entry) map[string]any {
	atts := make([]map[string]any, 0, len(e.Attachments))
	for _, a := range e.Attachments {
		atts = append(atts, map[string]any{
			"id": a.ID, "name": a.Name, "mime": a.Mime,
			"kind": a.Kind, "size": a.Size, "url": "/api/chat/files/" + a.ID,
		})
	}
	// Reasoning is internal: stored on the entry but never
	// serialised into a user-visible response. The English
	// model_content rendering is likewise model-only.
	meta := e.Meta
	if _, ok := meta[conversation.ModelContentMetaKey]; ok {
		meta = make(map[string]string, len(e.Meta))
		for k, v := range e.Meta {
			if k != conversation.ModelContentMetaKey {
				meta[k] = v
			}
		}
	}
	return map[string]any{
		"id": e.ID, "conversation_id": e.ConversationID, "seq": e.Seq,
		"kind": string(e.Kind), "content": e.Content,
		"tool_name":    e.ToolName,
		"tool_call_id": e.ToolCallID, "task_id": e.TaskID,
		"mode": string(e.Mode), "pinned": e.Pinned,
		"attachments": atts, "meta": meta,
		"created_at": e.CreatedAt,
	}
}

// CreateConversation ensures one conversation (idempotent by
// legacy_id) and returns it.
func (s *Service) CreateConversation(ctx context.Context, req ConversationRequest) (map[string]any, *Error) {
	if s.Conversations == nil {
		return nil, s.conversationsUnavailable()
	}
	mode := conversation.ModeDiscuss
	if req.Mode != "" {
		m, ok := conversation.NormalizeMode(req.Mode)
		if !ok {
			return nil, &Error{400, errcode.BadRequest, "mode 只能是 discuss/task"}
		}
		mode = m
	}
	conv, created, err := s.Conversations.EnsureConversation(ctx, conversation.Conversation{
		Title: req.Title, Mode: mode, Workspace: req.Workspace,
		LegacyID: req.LegacyID,
	})
	if err != nil {
		return nil, &Error{500, errcode.StoreError, err.Error()}
	}
	return map[string]any{"conversation": conversationDTO(conv), "created": created}, nil
}

// ListConversations returns conversations newest-updated first.
func (s *Service) ListConversations(ctx context.Context) (map[string]any, *Error) {
	if s.Conversations == nil {
		return nil, s.conversationsUnavailable()
	}
	convs, err := s.Conversations.ListConversations(ctx, 100)
	if err != nil {
		return nil, &Error{500, errcode.StoreError, err.Error()}
	}
	out := make([]map[string]any, 0, len(convs))
	for _, c := range convs {
		out = append(out, conversationDTO(c))
	}
	return map[string]any{"conversations": out}, nil
}

// GetConversation returns one conversation with its canonical
// entries (after syncing finished-task reports, so the UI and
// the next model round see the same history).
func (s *Service) GetConversation(ctx context.Context, id string) (map[string]any, *Error) {
	if s.Conversations == nil {
		return nil, s.conversationsUnavailable()
	}
	conv, err := s.Conversations.GetConversation(ctx, id)
	if errors.Is(err, conversation.ErrNotFound) {
		return nil, &Error{404, errcode.NotFound, "会话不存在"}
	}
	if err != nil {
		return nil, &Error{500, errcode.StoreError, err.Error()}
	}
	s.syncTaskReports(ctx, id)
	s.syncPhaseWithTask(ctx, id)
	s.recoverPhase(ctx, id)
	if fresh, ferr := s.Conversations.GetConversation(ctx, id); ferr == nil {
		conv = fresh
	}
	entries, err := s.Conversations.ListEntries(ctx, id, 0, 0)
	if err != nil {
		return nil, &Error{500, errcode.StoreError, err.Error()}
	}
	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		out = append(out, entryDTO(e))
	}
	conv.EntryCount = len(entries)
	proposals, activeProposal := s.proposalsPayload(ctx, id)
	if fresh, ferr := s.Conversations.GetConversation(ctx, id); ferr == nil {
		conv = fresh
		conv.EntryCount = len(entries)
	}
	return map[string]any{
		"conversation": s.conversationDTOWithTask(conv), "entries": out,
		"proposals": proposals, "active_proposal": activeProposal,
	}, nil
}

// PatchConversation applies a title/mode/workspace patch.
// Switching discuss<->work is this call on the same id.
func (s *Service) PatchConversation(ctx context.Context, id string, patch ConversationPatch) (map[string]any, *Error) {
	if s.Conversations == nil {
		return nil, s.conversationsUnavailable()
	}
	var mode *conversation.Mode
	if patch.Mode != nil {
		m, ok := conversation.NormalizeMode(*patch.Mode)
		if !ok {
			return nil, &Error{400, errcode.BadRequest, "mode 只能是 discuss/task"}
		}
		mode = &m
	}
	if err := s.Conversations.UpdateConversation(ctx, id, patch.Title, mode, patch.Workspace); err != nil {
		if errors.Is(err, conversation.ErrNotFound) {
			return nil, &Error{404, errcode.NotFound, "会话不存在"}
		}
		return nil, &Error{500, errcode.StoreError, err.Error()}
	}
	conv, err := s.Conversations.GetConversation(ctx, id)
	if err != nil {
		return nil, &Error{500, errcode.StoreError, err.Error()}
	}
	return map[string]any{"conversation": conversationDTO(conv)}, nil
}

// DeleteConversation removes a conversation and (cascade) its
// canonical history.
func (s *Service) DeleteConversation(ctx context.Context, id string) (map[string]any, *Error) {
	if s.Conversations == nil {
		return nil, s.conversationsUnavailable()
	}
	ok, err := s.Conversations.DeleteConversation(ctx, id)
	if err != nil {
		return nil, &Error{500, errcode.StoreError, err.Error()}
	}
	if !ok {
		return nil, &Error{404, errcode.NotFound, "会话不存在"}
	}
	return map[string]any{"ok": true, "deleted": id}, nil
}

// resolveConversation loads the request's conversation and
// records a mode switch (internal event, excluded from the
// prompt) when the capability mode actually changed. Returns
// nil conversation for the legacy no-id path.
func (s *Service) resolveConversation(ctx context.Context, id string, mode conversation.Mode) (*conversation.Conversation, *Error) {
	if id == "" || s.Conversations == nil {
		return nil, nil
	}
	conv, err := s.Conversations.GetConversation(ctx, id)
	if errors.Is(err, conversation.ErrNotFound) {
		return nil, &Error{404, errcode.NotFound, "会话不存在（可能已被删除，请刷新后重试）"}
	}
	if err != nil {
		return nil, &Error{500, errcode.StoreError, err.Error()}
	}
	s.syncTaskReports(ctx, id)
	s.syncPhaseWithTask(ctx, id)
	s.recoverPhase(ctx, id)
	if fresh, ferr := s.Conversations.GetConversation(ctx, id); ferr == nil {
		conv = fresh
	}
	if conv.Mode != mode {
		if err := s.Conversations.UpdateConversation(ctx, id, nil, &mode, nil); err == nil {
			_, _, _ = s.Conversations.AppendEntry(ctx, conversation.Entry{
				ConversationID: id, Kind: conversation.KindInternalEvent,
				Content: fmt.Sprintf("mode_switch %s->%s", conv.Mode, mode),
				Mode:    mode,
				Meta:    map[string]string{"event": "mode_switch", "from": string(conv.Mode), "to": string(mode)},
			})
			conv.Mode = mode
		}
	}
	return &conv, nil
}

// syncTaskReports appends a final_report entry for every
// dispatched task that reached a terminal state and has no
// report yet. Phase 4: the report is the main agent's
// audited natural-language summary of the structured result
// (objective + confirmed acceptance criteria + evidence
// gaps, partial success named as partial), not the raw
// summary and never internal JSON. Idempotent via the
// task-report idempotency key: restart/recovery replays
// never splice a second copy.
func (s *Service) syncTaskReports(ctx context.Context, conversationID string) {
	if s.Conversations == nil || s.Tasks == nil {
		return
	}
	entries, err := s.Conversations.ListEntries(ctx, conversationID, 0, 0)
	if err != nil {
		return
	}
	reported := map[string]bool{}
	var dispatched []string
	for _, e := range entries {
		if e.Kind == conversation.KindFinalReport && e.TaskID != "" {
			reported[e.TaskID] = true
		}
		if e.Kind == conversation.KindInternalEvent &&
			e.Meta["event"] == "task_dispatched" && e.TaskID != "" {
			dispatched = append(dispatched, e.TaskID)
		}
	}
	for _, taskID := range dispatched {
		if reported[taskID] {
			continue
		}
		detail, err := s.Tasks.TaskResultDetail(taskID)
		if err != nil || !detail.Terminal {
			continue
		}
		// Review against the confirmed proposal when this
		// task came from one: its acceptance criteria are
		// the contract, not just the objective text.
		objective, acceptance, expected := detail.Objective, []string(nil), ""
		if prop, found := s.proposalForTask(ctx, conversationID, taskID); found {
			objective = prop.Objective
			acceptance = prop.Acceptance
			expected = prop.ExpectedOutput
		}
		review := conversation.ReviewResult(conversation.ReviewInput{
			Objective: objective, Acceptance: acceptance,
			ExpectedOutput: expected, TaskStatus: detail.TaskStatus,
			ErrorCode: detail.ErrorCode, Result: detail.Result,
		})
		_, _, _ = s.Conversations.AppendEntry(ctx, conversation.Entry{
			ConversationID: conversationID, Kind: conversation.KindFinalReport,
			Content: review.Report, TaskID: taskID, Mode: conversation.ModeWork,
			IdempotencyKey: "task-report:" + taskID,
			Meta: map[string]string{
				"event": "task_report", "status": detail.TaskStatus,
				"outcome": review.Outcome, "result_status": detail.EnvelopeStatus,
				conversation.ModelContentMetaKey: review.ReportModel,
			},
		})
	}
	// The report landed; move the phase to its outcome too
	// (running -> reviewing/failed/idle), unless the user is
	// mid-discuss — that round's end restores it.
	s.syncPhaseWithTask(ctx, conversationID)
}

// proposalForTask finds the executed proposal that dispatched
// taskID in this conversation, if any.
func (s *Service) proposalForTask(ctx context.Context, convID, taskID string) (conversation.Proposal, bool) {
	ps, ok := s.proposalStore()
	if !ok {
		return conversation.Proposal{}, false
	}
	list, err := ps.ListProposals(ctx, convID)
	if err != nil {
		return conversation.Proposal{}, false
	}
	for _, prop := range list {
		if prop.ResultID == taskID && prop.ResultKind == "task" {
			return prop, true
		}
	}
	return conversation.Proposal{}, false
}

// ---- legacy localStorage import ----

// LegacyMessage is one pre-Phase-1 frontend message
// (pa-chat-sessions-v1 shape, trimmed to what migration needs).
type LegacyMessage struct {
	Who        string `json:"who"` // user | agent
	Text       string `json:"text"`
	Reasoning  string `json:"reasoning"`
	TaskID     string `json:"taskId"`
	TaskDone   bool   `json:"taskDone"`
	TaskStatus string `json:"taskStatus"`
	Error      bool   `json:"error"`
	// ClientID, when the frontend has a stable id for the
	// message (its send idempotency key), is used verbatim so
	// a later canonical append of the same message dedups
	// against the imported entry instead of duplicating it.
	ClientID    string       `json:"client_id"`
	Attachments []Attachment `json:"attachments"`
}

// LegacySession is one pre-Phase-1 frontend session.
type LegacySession struct {
	LegacyID  string          `json:"legacy_id"`
	Title     string          `json:"title"`
	Mode      string          `json:"mode"`
	Workspace string          `json:"workspace"`
	Messages  []LegacyMessage `json:"messages"`
}

// ImportRequest is the POST /api/chat/conversations/import body.
type ImportRequest struct {
	Sessions []LegacySession `json:"sessions"`
}

// legacyClientID derives a stable dedup id for one legacy
// message from its content plus its occurrence count among
// identical messages in the session. Content-derived (not
// index-derived) so the frontend's last-60 window shifting
// cannot renumber old messages into duplicates on re-import.
func legacyClientID(legacyID string, m LegacyMessage, occurrence int) string {
	sum := sha256.Sum256([]byte(m.Who + "\x00" + m.Text + "\x00" + m.Reasoning + "\x00" + m.TaskID))
	return fmt.Sprintf("legacy:%s:%s:%d", legacyID, hex.EncodeToString(sum[:8]), occurrence)
}

func isLegacyErrorText(text string) bool {
	t := strings.TrimSpace(text)
	return strings.HasPrefix(t, "出错了：") || strings.HasPrefix(t, "出错了:") ||
		strings.HasPrefix(t, "请求失败：") || strings.HasPrefix(t, "请求失败:")
}

// ImportLegacy migrates frontend localStorage sessions into
// canonical conversations. Idempotent: conversations match by
// legacy_id, entries by content-derived client_id (and task
// reports by task-report key), so re-running after a partial
// failure or on every startup imports nothing twice and loses
// nothing. After import the backend history is authoritative;
// the frontend keeps localStorage only as a cache.
func (s *Service) ImportLegacy(ctx context.Context, req ImportRequest) (map[string]any, *Error) {
	if s.Conversations == nil {
		return nil, s.conversationsUnavailable()
	}
	results := make([]map[string]any, 0, len(req.Sessions))
	for _, sess := range req.Sessions {
		if strings.TrimSpace(sess.LegacyID) == "" {
			continue
		}
		mode := conversation.ModeDiscuss
		if m, ok := conversation.NormalizeMode(sess.Mode); ok {
			mode = m
		}
		conv, _, err := s.Conversations.EnsureConversation(ctx, conversation.Conversation{
			Title: sess.Title, Mode: mode, Workspace: sess.Workspace,
			LegacyID: sess.LegacyID,
		})
		if err != nil {
			return nil, &Error{500, errcode.StoreError, err.Error()}
		}
		seen := map[string]int{}
		imported, duplicates, skipped := 0, 0, 0
		for _, m := range sess.Messages {
			if m.Error || isLegacyErrorText(m.Text) ||
				(m.Who != "user" && strings.TrimSpace(m.Text) == "" && m.Reasoning == "") {
				skipped++
				continue
			}
			key := m.Who + "\x00" + m.Text + "\x00" + m.Reasoning + "\x00" + m.TaskID
			occ := seen[key]
			seen[key]++
			clientID := m.ClientID
			if clientID == "" {
				clientID = legacyClientID(sess.LegacyID, m, occ)
			}
			entry := conversation.Entry{
				ConversationID: conv.ID,
				Content:        m.Text,
				Reasoning:      m.Reasoning,
				ClientID:       clientID,
				Mode:           mode,
			}
			for _, a := range s.validAttachments(m.Attachments) {
				entry.Attachments = append(entry.Attachments, conversation.AttachmentRef{
					ID: a.ID, Name: a.Name, Mime: a.Mime, Kind: a.Kind, Size: a.Size,
				})
			}
			switch {
			case m.Who == "user":
				entry.Kind = conversation.KindUserMessage
				entry.Pinned = conversation.IsConstraintText(m.Text)
			case m.TaskID != "" && m.TaskDone:
				entry.Kind = conversation.KindFinalReport
				entry.TaskID = m.TaskID
				entry.IdempotencyKey = "task-report:" + m.TaskID
				entry.Meta = map[string]string{"event": "task_report", "status": m.TaskStatus, "source": "legacy_import"}
			default:
				entry.Kind = conversation.KindAssistantMessage
				if m.TaskID != "" {
					entry.TaskID = m.TaskID
				}
			}
			_, created, err := s.Conversations.AppendEntry(ctx, entry)
			if err != nil {
				return nil, &Error{500, errcode.StoreError, err.Error()}
			}
			if created {
				imported++
			} else {
				duplicates++
			}
		}
		// Title from canonical history when the legacy title was
		// the placeholder.
		if conv.Title == "" || conv.Title == "新对话" {
			if entries, err := s.Conversations.ListEntries(ctx, conv.ID, 0, 0); err == nil {
				if title := conversation.TitleFromEntries(entries); title != "新对话" {
					_ = s.Conversations.UpdateConversation(ctx, conv.ID, &title, nil, nil)
					conv.Title = title
				}
			}
		}
		fresh, _ := s.Conversations.GetConversation(ctx, conv.ID)
		results = append(results, map[string]any{
			"legacy_id": sess.LegacyID, "conversation_id": conv.ID,
			"title": fresh.Title, "imported": imported,
			"duplicates": duplicates, "skipped": skipped,
			"entry_count": fresh.EntryCount,
		})
	}
	return map[string]any{"sessions": results}, nil
}
