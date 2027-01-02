package conversation

import (
	"fmt"
	"strings"
)

// WindowPolicy bounds the model-facing context built from the
// canonical history. Zero fields take the defaults (the
// historical discuss limits: 40 turns / 120k chars).
type WindowPolicy struct {
	MaxTurns int // max rendered messages (tool pair counts as 2)
	MaxChars int // max total rendered content chars
}

func (p WindowPolicy) withDefaults() WindowPolicy {
	if p.MaxTurns <= 0 {
		p.MaxTurns = 40
	}
	if p.MaxChars <= 0 {
		p.MaxChars = 120_000
	}
	return p
}

// BuiltMessage is one model-facing turn rendered from canonical
// entries. EntryIDs traces it back to the history (a tool pair
// renders as two messages sharing the call id in their text).
type BuiltMessage struct {
	Role     string
	Content  string
	EntryIDs []string
	Kind     EntryKind
}

// BuildResult is the unified context for one model call, plus
// what the window policy did — callers log/metric it instead of
// silently truncating.
type BuildResult struct {
	Messages         []BuiltMessage
	ExcludedInternal int // internal_event entries kept out of the prompt
	Dropped          int // entries omitted by the window policy
	PinnedKept       int // goal/constraint entries retained past the window
	ToolPairs        int // tool call/result pairs rendered (incl. orphans)
	Chars            int
}

// unit is the atomic window-selection item: one entry, or a
// tool call+result pair that must be kept/dropped together so
// the model never sees a result without its call (or a call
// whose result was truncated away).
type unit struct {
	msgs   []BuiltMessage
	chars  int
	pinned bool
	seq    int64
}

// BuildMainContext renders the canonical history into the main
// agent's model context. It is the ONE builder both modes use:
// mode changes capability/permission (system prompt, tools,
// approval), never which history the main agent sees — the
// same entries build byte-identical messages in discuss and
// work mode (locked by test).
//
// Rules:
//   - internal_event entries never enter the prompt;
//   - reasoning is never replayed as history content;
//   - tool_call/tool_result stay paired by ToolCallID (orphans
//     are labelled, not dropped silently);
//   - proposal/final_report render as labelled assistant turns;
//   - window overflow drops the oldest non-pinned units and
//     leaves one explicit compression marker; the first user
//     message (goal) and pinned explicit constraints are always
//     retained verbatim, even if they alone exceed the budget.
func BuildMainContext(entries []Entry, mode Mode, pol WindowPolicy) BuildResult {
	_ = mode // capability only; history selection is mode-invariant
	pol = pol.withDefaults()
	var res BuildResult
	units := renderUnits(entries, &res)
	if len(units) == 0 {
		return res
	}
	kept, dropped := selectWindow(units, pol)
	res.Dropped = dropped
	for _, u := range kept {
		if u.pinned {
			res.PinnedKept++
		}
		for _, m := range u.msgs {
			res.Messages = append(res.Messages, m)
			res.Chars += len(m.Content)
		}
	}
	// Insert the compression marker where the dropped span was:
	// after the retained pinned head, before the retained tail.
	if dropped > 0 {
		marker := BuiltMessage{
			Role: "user",
			Content: fmt.Sprintf("[Context compressed: %d history entries in the middle were omitted to fit the window; "+
				"the original goal and the user's explicit constraints are kept above, and the un-omitted part follows. "+
				"Do not guess the omitted content; ask the user when you need it.]", dropped),
			Kind: KindInternalEvent,
		}
		at := 0
		for at < len(kept) && kept[at].pinned && kept[at].seq < lastDroppedSeq(units, kept) {
			at += len(kept[at].msgs)
		}
		res.Messages = append(res.Messages, BuiltMessage{})
		copy(res.Messages[at+1:], res.Messages[at:])
		res.Messages[at] = marker
		res.Chars += len(marker.Content)
	}
	return res
}

func lastDroppedSeq(all, kept []unit) int64 {
	keptSeq := map[int64]bool{}
	for _, u := range kept {
		keptSeq[u.seq] = true
	}
	var last int64
	for _, u := range all {
		if !keptSeq[u.seq] && u.seq > last {
			last = u.seq
		}
	}
	return last
}

// renderUnits converts entries to window units in seq order,
// pairing tool calls with their results.
func renderUnits(entries []Entry, res *BuildResult) []unit {
	// Index results by call id for pairing; a result whose call
	// is absent (or already consumed) renders as a labelled
	// orphan instead of vanishing.
	resultByCall := map[string]int{}
	for i, e := range entries {
		if e.Kind == KindToolResult && e.ToolCallID != "" {
			if _, dup := resultByCall[e.ToolCallID]; !dup {
				resultByCall[e.ToolCallID] = i
			}
		}
	}
	consumed := map[int]bool{}
	goalPinned := false
	var units []unit
	for i, e := range entries {
		if consumed[i] {
			continue
		}
		switch e.Kind {
		case KindInternalEvent:
			res.ExcludedInternal++
		case KindUserMessage:
			pinned := e.Pinned || IsConstraintText(e.Content)
			if !goalPinned {
				pinned = true // the goal anchors every later mode
				goalPinned = true
			}
			units = append(units, makeUnit(e, "user", e.Content, pinned))
		case KindAssistantMessage:
			units = append(units, makeUnit(e, "assistant", e.Content, e.Pinned))
		case KindProposal:
			units = append(units, makeUnit(e, "assistant",
				"[Execution proposal]\n"+ModelContent(e), e.Pinned))
		case KindFinalReport:
			units = append(units, makeUnit(e, "assistant",
				"[Final report]\n"+ModelContent(e), e.Pinned))
		case KindToolCall:
			res.ToolPairs++
			call := BuiltMessage{Role: "assistant", Kind: KindToolCall,
				EntryIDs: []string{e.ID},
				Content:  toolCallText(e, true)}
			msgs := []BuiltMessage{call}
			if j, ok := resultByCall[e.ToolCallID]; ok && e.ToolCallID != "" && !consumed[j] {
				consumed[j] = true
				r := entries[j]
				msgs = append(msgs, BuiltMessage{Role: "user", Kind: KindToolResult,
					EntryIDs: []string{r.ID}, Content: toolResultText(r, true)})
			} else {
				msgs = append(msgs, BuiltMessage{Role: "user", Kind: KindToolResult,
					Content: fmt.Sprintf("[Tool result %s id=%s] (no result returned or recorded; do not guess its content)",
						toolLabel(e), callIDLabel(e))})
			}
			units = append(units, unit{msgs: msgs, chars: msgsChars(msgs),
				pinned: e.Pinned, seq: e.Seq})
		case KindToolResult:
			// Orphan result (call entry missing/truncated in the
			// source): keep it, labelled, with its call id.
			res.ToolPairs++
			msgs := []BuiltMessage{
				{Role: "assistant", Kind: KindToolCall,
					Content: fmt.Sprintf("[Tool call %s id=%s] (call record missing; only the result is kept)",
						toolLabel(e), callIDLabel(e))},
				{Role: "user", Kind: KindToolResult, EntryIDs: []string{e.ID},
					Content: toolResultText(e, true)},
			}
			units = append(units, unit{msgs: msgs, chars: msgsChars(msgs),
				pinned: e.Pinned, seq: e.Seq})
		default:
			// Unknown kind: fail closed — never leak an
			// unclassified record into the prompt.
			res.ExcludedInternal++
		}
	}
	return units
}

func makeUnit(e Entry, role, content string, pinned bool) unit {
	if strings.TrimSpace(content) == "" {
		content = "(empty message)"
	}
	m := BuiltMessage{Role: role, Content: content, EntryIDs: []string{e.ID}, Kind: e.Kind}
	return unit{msgs: []BuiltMessage{m}, chars: len(content), pinned: pinned, seq: e.Seq}
}

func msgsChars(msgs []BuiltMessage) int {
	n := 0
	for _, m := range msgs {
		n += len(m.Content)
	}
	return n
}

func toolLabel(e Entry) string {
	if e.ToolName != "" {
		return e.ToolName
	}
	return "tool"
}

func callIDLabel(e Entry) string {
	if e.ToolCallID != "" {
		return e.ToolCallID
	}
	return e.ID
}

func toolCallText(e Entry, paired bool) string {
	return fmt.Sprintf("[Tool call %s id=%s]\n%s", toolLabel(e), callIDLabel(e), ModelContent(e))
}

func toolResultText(e Entry, paired bool) string {
	return fmt.Sprintf("[Tool result %s id=%s]\n%s", toolLabel(e), callIDLabel(e), ModelContent(e))
}

// selectWindow keeps every pinned unit plus the newest
// non-pinned units that fit the policy, in original order.
// The newest unit is always kept (it is usually the current
// user turn); if it alone busts the char budget it is kept
// whole here and the caller's context-overflow retry shrinks
// further — truncating the current instruction silently would
// be worse.
func selectWindow(units []unit, pol WindowPolicy) (kept []unit, dropped int) {
	turns, chars := 0, 0
	for _, u := range units {
		if u.pinned {
			turns += len(u.msgs)
			chars += u.chars
		}
	}
	keep := make([]bool, len(units))
	for i, u := range units {
		if u.pinned {
			keep[i] = true
		}
	}
	// Newest-first fill with the remaining budget.
	for i := len(units) - 1; i >= 0; i-- {
		u := units[i]
		if u.pinned {
			continue
		}
		isNewest := i == len(units)-1
		if !isNewest && (turns+len(u.msgs) > pol.MaxTurns || chars+u.chars > pol.MaxChars) {
			continue
		}
		keep[i] = true
		turns += len(u.msgs)
		chars += u.chars
	}
	for i, u := range units {
		if keep[i] {
			kept = append(kept, u)
		} else {
			dropped += len(u.msgs)
		}
	}
	return kept, dropped
}
