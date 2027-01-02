package conversation

// Execution Proposal domain (Phase 3, docs/architecture/
// EXECUTION_PROPOSAL_PROTOCOL.md). The main agent first gives
// a natural-language plan in the chat centre, then emits one
// structured proposal block. That raw model output is NEVER a
// proposal by itself: it is extracted, decoded, normalised and
// validated here (shape, step-dependency DAG, role and
// permission vocabulary, clarity) and only then persisted by
// the application layer. Execution happens exclusively after
// the user confirms the persisted proposal (id + version);
// an unconfirmed proposal creates no task and dispatches no
// sub-agent.
//
// This file is pure domain: no API, no infrastructure, no
// model-provider types. Persistence is the ProposalStore
// interface below, implemented by
// infrastructure/conversationstore in the same state.db (and
// the same transactions) as the phase state machine.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ProposalKind is what confirmation would do. Execution
// dispatches one sub-agent task; workflow_create only creates
// (saves) a workflow definition — creating and running stay
// separate, confirmation never runs the workflow.
type ProposalKind string

const (
	ProposalExecution      ProposalKind = "execution"
	ProposalWorkflowCreate ProposalKind = "workflow_create"
)

// ProposalStatus is the proposal's own lifecycle, separate
// from both the conversation phase and any task status.
// Terminal: superseded/rejected/cancelled/expired/executed/
// created. Confirmed is the single-winner claim between the
// user's click and the task/workflow actually existing.
type ProposalStatus string

const (
	ProposalPending    ProposalStatus = "pending"
	ProposalSuperseded ProposalStatus = "superseded"
	ProposalRejected   ProposalStatus = "rejected"
	ProposalCancelled  ProposalStatus = "cancelled"
	ProposalExpired    ProposalStatus = "expired"
	ProposalConfirmed  ProposalStatus = "confirmed"
	ProposalExecuted   ProposalStatus = "executed"
	ProposalCreated    ProposalStatus = "created"
)

// Terminal reports whether the status can never execute.
func (s ProposalStatus) Terminal() bool {
	switch s {
	case ProposalSuperseded, ProposalRejected, ProposalCancelled,
		ProposalExpired, ProposalExecuted, ProposalCreated:
		return true
	}
	return false
}

// ProposalStep is one planned step. DependsOn names earlier
// step ids; the set must form a DAG (validated, cycles and
// dangling references rejected — the sub-agent executes the
// steps serially in dependency order under the single-model
// lease).
type ProposalStep struct {
	ID         string   `json:"id"`
	Title      string   `json:"title"`
	Detail     string   `json:"detail,omitempty"`
	DependsOn  []string `json:"depends_on,omitempty"`
	Acceptance string   `json:"acceptance,omitempty"`
}

// Proposal is one version of a structured execution proposal.
// ID is the stable lineage id across modifications; Version
// increments on every modification and supersedes the previous
// pending version, so a stale confirm button (old version)
// can never execute an old plan. EntryID is the canonical
// proposal entry this version is bound to (the phase machine's
// active_proposal_id). ResultKind/ResultID record what
// confirmation produced ("task"/"workflow_recipe").
type Proposal struct {
	ID             string          `json:"id"`
	ConversationID string          `json:"conversation_id"`
	Version        int             `json:"version"`
	Kind           ProposalKind    `json:"kind"`
	Status         ProposalStatus  `json:"status"`
	Title          string          `json:"title"`
	Objective      string          `json:"objective"`
	Summary        string          `json:"summary,omitempty"`
	Role           string          `json:"role,omitempty"`
	Workspace      string          `json:"workspace,omitempty"`
	Steps          []ProposalStep  `json:"steps,omitempty"`
	Acceptance     []string        `json:"acceptance,omitempty"`
	ExpectedOutput string          `json:"expected_output,omitempty"`
	Risks          []string        `json:"risks,omitempty"`
	Assumptions    []string        `json:"assumptions,omitempty"`
	OpenQuestions  []string        `json:"open_questions,omitempty"`
	Permissions    []string        `json:"permissions,omitempty"`
	Inputs         []string        `json:"inputs,omitempty"`
	Attachments    []AttachmentRef `json:"attachments,omitempty"`
	TimeoutMs      int             `json:"timeout_ms,omitempty"`
	// Workflow is the raw workflow definition for
	// workflow_create proposals ({name,nodes,edges}); the
	// application layer validates/sanitises it through the
	// recipe validator before persistence and replaces this
	// with the sanitised preview. Domain only checks presence.
	WorkflowName string          `json:"workflow_name,omitempty"`
	Workflow     json.RawMessage `json:"workflow,omitempty"`
	// Decision is the Phase 5 workflow-vs-sub-agent gate
	// outcome for this proposal, assigned by the application
	// layer from the user's own words. A model-supplied value
	// is stripped in ParseProposal — the model cannot record
	// a fake justification for its own proposal kind.
	Decision *WorkflowDecision `json:"decision,omitempty"`
	// Warnings records deterministic normalisations applied
	// to the model output (role/permission aliases, planner
	// upgraded to an executing role, …) so nothing is silently
	// rewritten.
	Warnings       []string  `json:"warnings,omitempty"`
	EntryID        string    `json:"entry_id,omitempty"`
	IdempotencyKey string    `json:"-"`
	ConfirmKey     string    `json:"-"`
	ResultKind     string    `json:"result_kind,omitempty"`
	ResultID       string    `json:"result_id,omitempty"`
	ExpiresAt      time.Time `json:"expires_at"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	DecidedAt      time.Time `json:"decided_at,omitempty"`
}

// Confirmable reports whether this version may still be
// confirmed at now (pending and unexpired). Every other state
// — superseded, rejected, cancelled, expired, already
// executed/created — must not create work.
func (p Proposal) Confirmable(now time.Time) bool {
	return p.Status == ProposalPending &&
		(p.ExpiresAt.IsZero() || now.Before(p.ExpiresAt))
}

// ProposalFence is the marker the main agent wraps the
// structured block in, after the natural-language plan. A
// strict marker (not "any JSON in the reply") is what keeps
// ordinary discussion containing JSON from becoming a
// proposal.
const ProposalFence = "lever-proposal"

var (
	// ErrProposalNotFound: no such proposal id in this
	// conversation.
	ErrProposalNotFound = errors.New("conversation: proposal not found")
	// ErrProposalConflict: wrong version/status/binding, a
	// concurrent confirm won, or the proposal is no longer
	// the active pending one.
	ErrProposalConflict = errors.New("conversation: proposal conflict")
	// ErrProposalExpired: the pending proposal passed its
	// expiry; it is marked expired and creates nothing.
	ErrProposalExpired = errors.New("conversation: proposal expired")
	// ErrProposalInvalid: model output failed validation.
	ErrProposalInvalid = errors.New("conversation: proposal invalid")
)

// ProposalValidationError lists every problem found, so the
// chat can tell the user/model exactly what to fix instead of
// failing on the first field.
type ProposalValidationError struct{ Problems []string }

func (e *ProposalValidationError) Error() string {
	return ErrProposalInvalid.Error() + ": " + strings.Join(e.Problems, "; ")
}
func (e *ProposalValidationError) Is(target error) bool {
	return target == ErrProposalInvalid
}

// ExtractProposalBlock splits one model reply into the
// natural-language plan and the raw structured block. found
// is false when the reply carries no block (ordinary
// discussion). A malformed/unterminated/duplicated block is
// an error, and the natural text is still returned with the
// block stripped so raw JSON never reaches the user or the
// canonical history.
func ExtractProposalBlock(text string) (natural string, raw []byte, found bool, err error) {
	open := "```" + ProposalFence
	idx := strings.Index(text, open)
	if idx < 0 {
		return strings.TrimSpace(text), nil, false, nil
	}
	rest := text[idx+len(open):]
	// The fence line may carry trailing spaces; the JSON
	// starts on the next line.
	nl := strings.IndexByte(rest, '\n')
	if nl < 0 {
		return strings.TrimSpace(text[:idx]), nil, true,
			fmt.Errorf("%w: unterminated proposal block", ErrProposalInvalid)
	}
	body := rest[nl+1:]
	end := strings.Index(body, "```")
	if end < 0 {
		return strings.TrimSpace(text[:idx]), nil, true,
			fmt.Errorf("%w: unterminated proposal block", ErrProposalInvalid)
	}
	raw = []byte(strings.TrimSpace(body[:end]))
	tail := body[end+3:]
	natural = strings.TrimSpace(text[:idx] + "\n" + tail)
	if strings.Contains(tail, open) {
		return natural, nil, true,
			fmt.Errorf("%w: multiple proposal blocks", ErrProposalInvalid)
	}
	if len(raw) == 0 {
		return natural, nil, true,
			fmt.Errorf("%w: empty proposal block", ErrProposalInvalid)
	}
	return natural, raw, true, nil
}

// proposalRoles is the sub-agent role vocabulary a proposal
// may dispatch (mirrors task.Roles; the domain does not
// import the task package). planner only plans, so an
// execution proposal naming it is normalised to operator.
var proposalRoles = map[string]string{
	"researcher": "researcher", "research": "researcher",
	"analyst": "analyst", "analysis": "analyst",
	"coder": "coder", "code": "coder", "developer": "coder",
	"reviewer": "reviewer", "review": "reviewer",
	"operator": "operator", "execute": "operator",
	"writer": "writer", "writing": "writer",
	"planner": "planner", "plan": "planner",
}

// proposalPermissions is the closed permission vocabulary.
// The model can only REQUEST these; confirmation is the user
// granting this scope, and execution still passes the
// existing runtime permission/approval system. Anything
// outside the vocabulary (admin, unrestricted,
// bypass_approval, …) rejects the whole proposal — the model
// can never grant itself more.
var proposalPermissions = map[string]string{
	"workspace_read": "workspace_read", "read": "workspace_read",
	"workspace_write": "workspace_write", "write": "workspace_write",
	"file_write":        "workspace_write",
	"outside_workspace": "outside_workspace",
	"network":           "network", "web": "network",
	"browser": "browser", "shell": "shell", "command": "shell",
	"workflow_create": "workflow_create",
}

func clipRunes(s string, max int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > max {
		return string(r[:max])
	}
	return s
}

func cleanList(in []string, maxItems, maxLen int) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, v := range in {
		v = clipRunes(v, maxLen)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
		if len(out) >= maxItems {
			break
		}
	}
	return out
}

// ParseProposal decodes and validates one raw model block.
// The result is normalised (aliases folded, ids assigned,
// lists cleaned, warnings recorded) or a
// ProposalValidationError listing every problem. Identity
// fields (id/version/status/expiry) are assigned by the
// application/store, never trusted from the model.
func ParseProposal(raw []byte) (Proposal, error) {
	var p Proposal
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	if err := dec.Decode(&p); err != nil {
		return Proposal{}, &ProposalValidationError{
			Problems: []string{"structured block is not valid JSON: " + err.Error()}}
	}
	// Identity/lifecycle fields are server-assigned.
	p.ID, p.ConversationID, p.Version, p.Status = "", "", 0, ""
	p.EntryID, p.ResultKind, p.ResultID = "", "", ""
	p.IdempotencyKey, p.ConfirmKey = "", ""
	p.ExpiresAt, p.CreatedAt, p.UpdatedAt, p.DecidedAt =
		time.Time{}, time.Time{}, time.Time{}, time.Time{}
	p.Attachments = nil // attachments come from the user turn
	p.Decision = nil    // decision is server-assigned (Phase 5 gate)
	if err := p.NormalizeValidate(); err != nil {
		return Proposal{}, err
	}
	return p, nil
}

// NormalizeValidate folds aliases and enforces the proposal
// contract in place. It is also re-run by the application
// layer after it fills server-side fields (workspace,
// attachments, timeout) so what persists is always valid.
func (p *Proposal) NormalizeValidate() error {
	var problems []string
	add := func(format string, args ...any) {
		problems = append(problems, fmt.Sprintf(format, args...))
	}
	switch strings.ToLower(strings.TrimSpace(string(p.Kind))) {
	case "", "execution", "execute", "task":
		p.Kind = ProposalExecution
	case "workflow_create", "create_workflow", "workflow":
		p.Kind = ProposalWorkflowCreate
	default:
		add("unknown kind %q", p.Kind)
	}
	p.Title = clipRunes(p.Title, 120)
	p.Objective = clipRunes(p.Objective, 2000)
	p.Summary = clipRunes(p.Summary, 4000)
	p.ExpectedOutput = clipRunes(p.ExpectedOutput, 1000)
	if p.Title == "" {
		add("title is required")
	}
	if p.Objective == "" {
		add("objective is required")
	}
	p.OpenQuestions = cleanList(p.OpenQuestions, 8, 300)
	if len(p.OpenQuestions) > 0 {
		// Requirements are not clear enough to execute: the
		// conversation continues instead of proposing.
		add("open_questions not empty (requirements unclear): %s",
			strings.Join(p.OpenQuestions, "；"))
	}
	p.Acceptance = cleanList(p.Acceptance, 12, 500)
	p.Risks = cleanList(p.Risks, 8, 500)
	p.Assumptions = cleanList(p.Assumptions, 8, 500)
	p.Inputs = cleanList(p.Inputs, 12, 1000)
	if p.Workspace != "" && !filepath.IsAbs(p.Workspace) &&
		!(len(p.Workspace) > 2 && p.Workspace[1] == ':') {
		add("workspace must be an absolute path")
	}
	if p.TimeoutMs < 0 || p.TimeoutMs > 24*60*60*1000 {
		add("timeout_ms out of range")
	}

	// Permissions: closed vocabulary, fail-closed.
	perms := make([]string, 0, len(p.Permissions))
	seenPerm := map[string]bool{}
	for _, raw := range p.Permissions {
		key := strings.ToLower(strings.TrimSpace(raw))
		norm, ok := proposalPermissions[key]
		if !ok {
			add("permission %q is not allowed", raw)
			continue
		}
		if norm != key {
			p.Warnings = append(p.Warnings,
				fmt.Sprintf("permission %q normalised to %q", raw, norm))
		}
		if !seenPerm[norm] {
			seenPerm[norm] = true
			perms = append(perms, norm)
		}
	}
	sort.Strings(perms)
	p.Permissions = perms

	// Steps + dependency DAG.
	if p.Kind == ProposalExecution && len(p.Steps) == 0 {
		add("execution proposal needs at least one step")
	}
	if len(p.Steps) > 12 {
		add("too many steps (%d > 12)", len(p.Steps))
	}
	ids := map[string]bool{}
	for i := range p.Steps {
		s := &p.Steps[i]
		s.ID = strings.TrimSpace(s.ID)
		if s.ID == "" {
			s.ID = fmt.Sprintf("step-%d", i+1)
		}
		if ids[s.ID] {
			add("duplicate step id %q", s.ID)
		}
		ids[s.ID] = true
		s.Title = clipRunes(s.Title, 200)
		s.Detail = clipRunes(s.Detail, 2000)
		s.Acceptance = clipRunes(s.Acceptance, 500)
		if s.Title == "" && s.Detail == "" {
			add("step %s needs a title or detail", s.ID)
		}
		s.DependsOn = cleanList(s.DependsOn, 12, 64)
	}
	for _, s := range p.Steps {
		for _, dep := range s.DependsOn {
			if dep == s.ID {
				add("step %s depends on itself", s.ID)
			} else if !ids[dep] {
				add("step %s depends on unknown step %q", s.ID, dep)
			}
		}
	}
	if cycle := stepCycle(p.Steps); cycle != "" {
		add("step dependencies form a cycle at %s", cycle)
	}
	// Acceptance may be derived from per-step acceptance.
	if len(p.Acceptance) == 0 {
		for _, s := range p.Steps {
			if s.Acceptance != "" {
				p.Acceptance = append(p.Acceptance, s.Acceptance)
			}
		}
	}
	if p.Kind == ProposalExecution && len(p.Acceptance) == 0 &&
		p.ExpectedOutput == "" {
		add("acceptance or expected_output is required")
	}

	switch p.Kind {
	case ProposalExecution:
		role := strings.ToLower(strings.TrimSpace(p.Role))
		if role == "" {
			role = "operator"
			p.Warnings = append(p.Warnings, "role defaulted to operator")
		}
		norm, ok := proposalRoles[role]
		if !ok {
			add("unknown role %q", p.Role)
		} else if norm == "planner" {
			// planner only plans; a confirmed execution must
			// dispatch a role that can actually execute.
			norm = "operator"
			p.Warnings = append(p.Warnings,
				"role planner normalised to operator (planner does not execute)")
		}
		p.Role = norm
		if seenPerm["workflow_create"] {
			add("execution proposal must not request workflow_create")
		}
		p.Workflow, p.WorkflowName = nil, ""
	case ProposalWorkflowCreate:
		if len(p.Workflow) == 0 {
			add("workflow_create proposal needs a workflow definition")
		}
		p.WorkflowName = clipRunes(p.WorkflowName, 120)
		if p.WorkflowName == "" {
			p.WorkflowName = p.Title
		}
		if !seenPerm["workflow_create"] {
			p.Permissions = append(p.Permissions, "workflow_create")
			sort.Strings(p.Permissions)
		}
		// Creating is not running: no execution permissions
		// may ride along on a create-only confirmation.
		for _, perm := range p.Permissions {
			if perm != "workflow_create" && perm != "workspace_read" {
				add("workflow_create proposal must not request %q (create only, not run)", perm)
			}
		}
		p.Role = ""
	}
	p.Warnings = cleanList(p.Warnings, 12, 300)
	if len(problems) > 0 {
		return &ProposalValidationError{Problems: problems}
	}
	return nil
}

// stepCycle returns one step id on a dependency cycle, or "".
func stepCycle(steps []ProposalStep) string {
	deps := map[string][]string{}
	for _, s := range steps {
		deps[s.ID] = s.DependsOn
	}
	const (
		white = 0
		grey  = 1
		black = 2
	)
	color := map[string]int{}
	var visit func(id string) string
	visit = func(id string) string {
		color[id] = grey
		for _, dep := range deps[id] {
			if _, ok := deps[dep]; !ok {
				continue
			}
			if color[dep] == grey {
				return dep
			}
			if color[dep] == white {
				if hit := visit(dep); hit != "" {
					return hit
				}
			}
		}
		color[id] = black
		return ""
	}
	for _, s := range steps {
		if color[s.ID] == white {
			if hit := visit(s.ID); hit != "" {
				return hit
			}
		}
	}
	return ""
}

// RenderPlan is the model-facing rendering of the plan: what
// later context building and the sub-agent Task Package cite
// as the confirmed plan. System-authored labels are English
// (model prompt text is never Chinese); the proposal's own
// fields stay verbatim. It is persisted in the proposal
// entry's Meta[ModelContentMetaKey], NOT as the entry
// Content — the chat renders Content, which is RenderPlanUser.
func (p Proposal) RenderPlan() string { return p.renderPlan(false) }

// RenderPlanUser is the user-facing rendering persisted as
// the canonical proposal entry Content (what the chat shows).
func (p Proposal) RenderPlanUser() string { return p.renderPlan(true) }

func (p Proposal) renderPlan(user bool) string {
	// Label set per audience; the structure is identical.
	kindExec, kindWF := "Execution proposal", "Workflow creation proposal (create only, never run)"
	objective, plan, steps := "Objective", "Plan", "Steps"
	depends, acceptance := "depends on %s", "acceptance: %s"
	criteria, expected := "Acceptance criteria", "Expected output"
	permissions, route := "Requested permissions", "Route decision"
	wfNote := "Workflow: %s (confirmation only creates/saves it, never runs it)"
	sep := "; "
	if user {
		kindExec, kindWF = "执行提案", "Workflow 创建提案（只创建，不运行）"
		objective, plan, steps = "目标", "方案", "步骤"
		depends, acceptance = "依赖 %s", "验收：%s"
		criteria, expected = "验收标准", "预期输出"
		permissions, route = "请求权限", "路线判定"
		wfNote = "Workflow：%s（确认后只创建保存，不运行）"
		sep = "；"
	}
	var b strings.Builder
	kind := kindExec
	if p.Kind == ProposalWorkflowCreate {
		kind = kindWF
	}
	if user {
		fmt.Fprintf(&b, "【%s v%d】%s\n%s：%s", kind, p.Version, p.Title, objective, p.Objective)
	} else {
		fmt.Fprintf(&b, "[%s v%d] %s\n%s: %s", kind, p.Version, p.Title, objective, p.Objective)
	}
	colon := ": "
	if user {
		colon = "："
	}
	if p.Summary != "" {
		fmt.Fprintf(&b, "\n%s%s%s", plan, colon, p.Summary)
	}
	if len(p.Steps) > 0 {
		b.WriteString("\n" + steps + colon)
		for i, s := range p.Steps {
			fmt.Fprintf(&b, "\n%d. [%s] %s", i+1, s.ID, s.Title)
			if s.Detail != "" {
				fmt.Fprintf(&b, " — %s", s.Detail)
			}
			if len(s.DependsOn) > 0 {
				if user {
					fmt.Fprintf(&b, "（"+depends+"）", strings.Join(s.DependsOn, ", "))
				} else {
					fmt.Fprintf(&b, " ("+depends+")", strings.Join(s.DependsOn, ", "))
				}
			}
			if s.Acceptance != "" {
				if user {
					fmt.Fprintf(&b, "（"+acceptance+"）", s.Acceptance)
				} else {
					fmt.Fprintf(&b, " ("+acceptance+")", s.Acceptance)
				}
			}
		}
	}
	if len(p.Acceptance) > 0 {
		fmt.Fprintf(&b, "\n%s%s%s", criteria, colon, strings.Join(p.Acceptance, sep))
	}
	if p.ExpectedOutput != "" {
		fmt.Fprintf(&b, "\n%s%s%s", expected, colon, p.ExpectedOutput)
	}
	if len(p.Permissions) > 0 {
		fmt.Fprintf(&b, "\n%s%s%s", permissions, colon, strings.Join(p.Permissions, ", "))
	}
	if p.Kind == ProposalWorkflowCreate && p.WorkflowName != "" {
		fmt.Fprintf(&b, "\n"+wfNote, p.WorkflowName)
	}
	if p.Decision != nil {
		reason := p.Decision.ReasonEN
		if user {
			reason = p.Decision.Reason
		} else if reason == "" {
			// Legacy decision without an English rendering:
			// omit the route line from the model text rather
			// than feeding it Chinese scaffolding.
			reason = ""
		}
		if reason != "" {
			fmt.Fprintf(&b, "\n%s%s%s", route, colon, reason)
		}
	}
	return b.String()
}

// ProposalStore is the proposal repository surface,
// implemented by infrastructure/conversationstore alongside
// Store/PhaseStore (same state.db, so proposal + canonical
// entry + phase transitions commit in one transaction).
// Kept separate so partial assemblies/fakes that only carry
// history keep compiling; production wires all three (the
// same store value).
type ProposalStore interface {
	// CreateProposalVersion persists one validated proposal
	// as the conversation's pending version: a still-pending
	// previous version of the same lineage is superseded,
	// the canonical proposal entry is appended, and the
	// phase moves to waiting_for_approval bound to the new
	// entry — atomically. p.ID empty starts a new lineage
	// (version 1); p.ID set with a pending version modifies
	// it (version+1). IdempotencyKey replays return the
	// already-created version unchanged.
	CreateProposalVersion(ctx context.Context, p Proposal) (stored Proposal, created bool, err error)
	// GetProposal returns one version (version<=0 = latest).
	GetProposal(ctx context.Context, conversationID, proposalID string, version int) (Proposal, error)
	// ListProposals returns every version, oldest first.
	ListProposals(ctx context.Context, conversationID string) ([]Proposal, error)
	// ActiveProposal returns the pending (or confirmed-claim)
	// proposal bound to the conversation phase, if any.
	ActiveProposal(ctx context.Context, conversationID string) (Proposal, bool, error)
	// ClaimProposal is the confirm claim: exactly one caller
	// moves pending -> confirmed (version/status/expiry/
	// binding checked in the transaction) and the phase to
	// dispatching. Losers get ErrProposalConflict; an
	// already-executed/created version returns as-is with
	// claimed=false so repeat clicks are idempotent.
	ClaimProposal(ctx context.Context, conversationID, proposalID string, version int, confirmKey string, now time.Time) (stored Proposal, claimed bool, err error)
	// FinalizeProposal records what confirmation produced
	// (executed+task / created+recipe) and moves the phase
	// (running bound to the task / idle after create).
	FinalizeProposal(ctx context.Context, conversationID, proposalID string, version int, status ProposalStatus, resultKind, resultID string) (Proposal, error)
	// ReleaseProposalClaim undoes a claim whose dispatch
	// failed before anything was created: back to pending +
	// waiting_for_approval, so the user can retry/cancel.
	ReleaseProposalClaim(ctx context.Context, conversationID, proposalID string, version int) (Proposal, error)
	// DecideProposal rejects/cancels the pending version and
	// returns the conversation to idle. Nothing is created.
	DecideProposal(ctx context.Context, conversationID, proposalID string, version int, status ProposalStatus) (Proposal, error)
	// ExpirePendingProposals lazily expires pending versions
	// past expiry (phase back to idle when bound). Returns
	// how many expired.
	ExpirePendingProposals(ctx context.Context, conversationID string, now time.Time) (int, error)
}
