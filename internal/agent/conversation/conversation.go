// Package conversation is the main-agent conversation domain
// (Phase 1 unified context, docs/architecture/
// CONTEXT_ARCHITECTURE.md): the Conversation entity, the
// canonical-history entry vocabulary, the unified context
// builder, and the sub-agent Task Context Package.
//
// One Conversation is one main-agent session. Discuss mode and
// work (task) mode are capability/permission modes of the same
// conversation — switching mode never creates a new
// conversation and never drops or copies history. The canonical
// history (persisted entries, in seq order) is the single
// source of truth both modes build their model context from;
// the frontend localStorage copy is a cache/migration source
// only.
//
// This package is pure domain: no API, no infrastructure, no
// model-provider types. Persistence is the Store interface
// below, implemented by infrastructure/conversationstore.
package conversation

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

// Mode is the capability mode of a conversation. The wire value
// for work mode stays "task" (the historical API/frontend
// spelling); "work" is accepted as an alias on input.
type Mode string

const (
	ModeDiscuss Mode = "discuss"
	ModeWork    Mode = "task"
)

// NormalizeMode maps any accepted spelling to a Mode. Empty and
// unknown values report ok=false; callers decide the legacy
// default (the chat API's empty mode means task mode).
func NormalizeMode(v string) (Mode, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "discuss", "discussion", "chat":
		return ModeDiscuss, true
	case "task", "work", "workflow":
		return ModeWork, true
	}
	return "", false
}

// EntryKind classifies one canonical-history entry. The builder
// treats each kind differently: internal state events never
// enter the prompt wholesale, tool calls/results stay paired,
// proposals and final reports are labelled assistant turns.
type EntryKind string

const (
	KindUserMessage      EntryKind = "user_message"
	KindAssistantMessage EntryKind = "assistant_message"
	KindToolCall         EntryKind = "tool_call"
	KindToolResult       EntryKind = "tool_result"
	KindProposal         EntryKind = "proposal"
	KindFinalReport      EntryKind = "final_report"
	// KindInternalEvent is bookkeeping state (mode switch, task
	// dispatched/finished markers, recovery notes). It is part
	// of the canonical history for audit/recovery, but the
	// context builder excludes it from the prompt by default.
	KindInternalEvent EntryKind = "internal_event"
)

// ValidKind reports whether k is in the entry vocabulary (the
// same set the schema CHECK enforces).
func ValidKind(k EntryKind) bool {
	switch k {
	case KindUserMessage, KindAssistantMessage, KindToolCall,
		KindToolResult, KindProposal, KindFinalReport, KindInternalEvent:
		return true
	}
	return false
}

// AttachmentRef is the persisted reference to one uploaded
// attachment. The absolute path is deliberately not stored: the
// application layer re-derives it from the id (client-supplied
// paths are never trusted).
type AttachmentRef struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	Mime string `json:"mime,omitempty"`
	Kind string `json:"kind,omitempty"`
	Size int64  `json:"size,omitempty"`
}

// Conversation is the main-agent session entity. Mode is the
// last-used capability mode (a UI/capability hint, not a
// separate session); LegacyID is the pre-Phase-1 frontend
// localStorage session id this conversation was migrated from,
// kept so re-migration is idempotent.
//
// Phase is the main-agent stage state machine (Phase 2,
// state.go), strictly separate from any dispatched task's own
// status: ActiveTaskID/ActiveProposalID are the bindings the
// phase currently tracks, PhaseVersion is the CAS counter
// every transition increments.
type Conversation struct {
	ID               string    `json:"id"`
	Title            string    `json:"title"`
	Mode             Mode      `json:"mode"`
	Workspace        string    `json:"workspace,omitempty"`
	LegacyID         string    `json:"legacy_id,omitempty"`
	Phase            Phase     `json:"phase"`
	PhaseVersion     int64     `json:"phase_version"`
	ActiveProposalID string    `json:"active_proposal_id,omitempty"`
	ActiveTaskID     string    `json:"active_task_id,omitempty"`
	PhaseUpdatedAt   time.Time `json:"phase_updated_at,omitempty"`
	EntryCount       int       `json:"entry_count"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// Entry is one canonical-history record. Seq is the per-
// conversation monotonic order assigned by the store.
// ClientID / IdempotencyKey make appends idempotent: a retry,
// a service restart replay, or a repeated legacy migration
// returns the existing entry instead of splicing a duplicate
// into history. Pinned marks entries the window policy must
// retain (explicit user constraints); the builder also pins
// the first user message (the goal) implicitly.
type Entry struct {
	ID             string            `json:"id"`
	ConversationID string            `json:"conversation_id"`
	Seq            int64             `json:"seq"`
	Kind           EntryKind         `json:"kind"`
	Content        string            `json:"content"`
	Reasoning      string            `json:"reasoning,omitempty"`
	ToolName       string            `json:"tool_name,omitempty"`
	ToolCallID     string            `json:"tool_call_id,omitempty"`
	TaskID         string            `json:"task_id,omitempty"`
	Mode           Mode              `json:"mode,omitempty"`
	Pinned         bool              `json:"pinned,omitempty"`
	Attachments    []AttachmentRef   `json:"attachments,omitempty"`
	Meta           map[string]string `json:"meta,omitempty"`
	ClientID       string            `json:"client_id,omitempty"`
	IdempotencyKey string            `json:"idempotency_key,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
}

// ModelContentMetaKey is the Entry.Meta key carrying the
// English model-facing rendering of a mixed-audience entry
// (proposal / final_report): Content stays the user-facing
// text the chat renders, while context building and the
// sub-agent task package read this English scaffolding
// instead, so system-authored prompt text is never Chinese.
// The user content embedded in it (objective, summary, ...)
// stays verbatim. Entries without the key fall back to
// Content (legacy rows, plain user/assistant/tool entries).
const ModelContentMetaKey = "model_content"

// ModelContent returns the text of e as the model should see
// it (see ModelContentMetaKey).
func ModelContent(e Entry) string {
	if e.Meta != nil {
		if mc := e.Meta[ModelContentMetaKey]; mc != "" {
			return mc
		}
	}
	return e.Content
}

// ErrNotFound is returned for an unknown conversation id.
var ErrNotFound = errors.New("conversation: not found")

// Store is the canonical-history repository. Implementations
// must make EnsureConversation and AppendEntry idempotent (see
// Entry) and assign Seq monotonically per conversation even
// across processes (the daemon and the collaboration MCP
// process share state.db).
type Store interface {
	// EnsureConversation creates the conversation if absent
	// (matched by ID, or by LegacyID when ID is empty/unknown)
	// and returns the stored row; created reports whether this
	// call inserted it. An existing row is returned unchanged
	// except that a non-empty Title/Workspace fills an empty
	// stored value — migration must never clobber live state.
	EnsureConversation(ctx context.Context, conv Conversation) (stored Conversation, created bool, err error)
	GetConversation(ctx context.Context, id string) (Conversation, error)
	// GetByLegacyID resolves a migrated localStorage session id.
	GetByLegacyID(ctx context.Context, legacyID string) (Conversation, error)
	ListConversations(ctx context.Context, limit int) ([]Conversation, error)
	// UpdateConversation patches title/mode/workspace (nil =
	// unchanged). Mode switches go through here: same row, same
	// history, only the capability hint moves.
	UpdateConversation(ctx context.Context, id string, title *string, mode *Mode, workspace *string) error
	DeleteConversation(ctx context.Context, id string) (bool, error)
	// AppendEntry appends one entry, or returns the existing
	// entry (created=false) when IdempotencyKey or ClientID
	// already exists in this conversation.
	AppendEntry(ctx context.Context, e Entry) (stored Entry, created bool, err error)
	// ListEntries returns entries with seq > afterSeq in seq
	// order. limit <= 0 means all.
	ListEntries(ctx context.Context, conversationID string, afterSeq int64, limit int) ([]Entry, error)
}

// NewID returns a prefixed random id (conv-…, entry-…).
func NewID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

// constraintMarkers are the explicit-constraint phrases that pin
// a user message against window truncation/compression. This is
// a deterministic safety net, not an NLP claim: the application
// layer may also pin explicitly, and pinned entries are always
// retained verbatim by the builder.
var constraintMarkers = []string{
	"必须", "不要", "不能", "禁止", "不许", "只许", "只能", "约束",
	"硬性", "底线", "务必", "切记", "记住", "不得", "不允许",
	"must", "never", "do not", "don't", "only use", "constraint",
	"required", "forbidden",
}

// IsConstraintText reports whether a user message states an
// explicit constraint worth pinning.
func IsConstraintText(s string) bool {
	lower := strings.ToLower(s)
	for _, m := range constraintMarkers {
		if strings.Contains(lower, m) {
			return true
		}
	}
	return false
}

// TitleFromEntries derives a display title from the first user
// message (the frontend's historical rule, kept server-side so
// migrated and native conversations title identically).
func TitleFromEntries(entries []Entry) string {
	for _, e := range entries {
		if e.Kind != KindUserMessage {
			continue
		}
		s := strings.Join(strings.Fields(e.Content), " ")
		if s == "" {
			continue
		}
		if r := []rune(s); len(r) > 26 {
			return string(r[:26]) + "…"
		}
		return s
	}
	return "新对话"
}
