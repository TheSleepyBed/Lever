package chat

// Proposal generation gate (Phase 3): turns one main-agent
// model reply into (a) the natural-language plan shown to
// the user and (b) at most one validated structured
// Execution Proposal ready to persist. The model output is
// never trusted as a proposal directly: deterministic intent
// classification, block extraction, JSON decode,
// normalisation, step-dependency DAG validation, role/
// permission vocabulary checks and (for workflow creation)
// recipe validation all run here/in the domain before
// anything is stored. Ordinary Q&A, discussion and unclear
// requirements produce no proposal and the conversation
// simply continues.

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"lever/internal/agent/conversation"
	"lever/internal/app/recipes"
	"lever/internal/infrastructure/errcode"
)

// proposalProtocolPrompt is appended to the main-agent
// system prompt in both modes. It teaches the block format;
// the code gate below enforces it (prompt alone never
// decides, and a block emitted during plain discussion is
// stripped, not persisted).
const proposalProtocolPrompt = `

Execution proposal protocol:
- First give the natural-language plan in the reply body: goal, approach, risks, how it will be verified. Never claim anything was executed; execution only starts after the user clicks the green confirm button.
- Append a structured proposal block ONLY when the user explicitly wants execution (or workflow creation) AND the requirement is clear enough to execute. For ordinary questions, discussion, analysis, or unclear requirements, do NOT append a block; discuss or ask clarifying questions instead.
- The block is exactly one fenced block at the very end of the reply:
` + "```" + conversation.ProposalFence + `
{"kind":"execution","title":"...","objective":"...","summary":"...","role":"coder","steps":[{"id":"step-1","title":"...","detail":"...","depends_on":[],"acceptance":"..."}],"acceptance":["..."],"expected_output":"...","risks":["..."],"assumptions":["..."],"open_questions":[],"permissions":["workspace_write"]}
` + "```" + `
- kind is "execution" (dispatch one sub-agent after confirmation) or "workflow_create" (only create/save a workflow, never run it). For workflow_create, include "workflow_name" and "workflow":{"name":"...","nodes":[{"id":"n1","type":"llm","title":"...","params":{}}],"edges":[{"from":"n1","to":"n2"}]} with known node types (llm/tool/skill/mcp/search/fetch/browser/approval/memory/file/timer/schedule/prompt/loop/condition/classifier/code/template/aggregator/assigner/extractor/doc_extract/http/start/end/dispatch) and edges referencing existing node ids.
- role is one of researcher/analyst/coder/reviewer/operator/writer (planner only plans and will be normalised). permissions only from workspace_read/workspace_write/outside_workspace/network/browser/shell/workflow_create; never request admin/unrestricted/bypass_approval.
- steps: 1-12, unique ids, depends_on only references other step ids, no cycles. open_questions must be empty to propose; if anything is unclear, ask in the natural-language reply and omit the block.
Workflow decision (a code gate re-checks this from the user's words; a workflow_create block without reuse evidence is rejected):
- Choose kind="workflow_create" ONLY for a fixed-order process that will run repeatedly, has stable inputs/outputs, will be reused long-term, or that the user wants to view/adjust on the canvas. Confirmation only creates/saves it; it never runs, and the user runs it later from the Workflow page.
- Choose kind="execution" (one sub-agent) for one-off, exploratory, single-file or flexible-reasoning work whose path is not fixed. Never create a Workflow just to look complex.
- Hybrid: a fixed process with one open-ended analysis step is still workflow_create, with that step as an llm or dispatch node inside the workflow.`

// roundIntent resolves the intent gate for one round. Work
// mode is explicit by the user's toggle, except a vague
// request stays unclear (clarify first) and a workflow-
// creation phrasing stays workflow_create in both modes.
func roundIntent(text string, mode conversation.Mode) conversation.Intent {
	intent := conversation.ClassifyIntent(text)
	if mode == conversation.ModeWork {
		if intent == conversation.IntentWorkflowCreate ||
			intent == conversation.IntentUnclear {
			return intent
		}
		return conversation.IntentExecute
	}
	return intent
}

// proposalStreamFilter keeps the structured block out of the
// streamed reply: once the fence starts, nothing after it is
// emitted; a partial fence at a chunk boundary is held back
// until it resolves. The final reply is the natural plan.
type proposalStreamFilter struct {
	held    string
	stopped bool
}

func (f *proposalStreamFilter) feed(delta string) string {
	if f.stopped {
		return ""
	}
	s := f.held + delta
	f.held = ""
	marker := "```" + conversation.ProposalFence
	if idx := strings.Index(s, marker); idx >= 0 {
		f.stopped = true
		return s[:idx]
	}
	// Hold back the longest suffix that could still become
	// the marker with the next chunk.
	for n := len(marker) - 1; n > 0; n-- {
		if len(s) >= n && strings.HasSuffix(s, marker[:n]) {
			f.held = s[len(s)-n:]
			return s[:len(s)-n]
		}
	}
	return s
}

// proposalStore returns the proposal repository when the
// wired conversation store implements it (production always
// does — same store value as history/phase).
func (s *Service) proposalStore() (conversation.ProposalStore, bool) {
	if s.Conversations == nil {
		return nil, false
	}
	ps, ok := s.Conversations.(conversation.ProposalStore)
	return ps, ok
}

func (s *Service) proposalTTL() time.Duration {
	if s.ProposalTTL > 0 {
		return s.ProposalTTL
	}
	return 24 * time.Hour
}

// activeProposal returns the pending/confirmed proposal, if
// the store is wired. Expired pendings are lazily expired
// first so callers never present a dead confirm button.
func (s *Service) activeProposal(ctx context.Context, convID string) (conversation.Proposal, bool) {
	ps, ok := s.proposalStore()
	if !ok {
		return conversation.Proposal{}, false
	}
	_, _ = ps.ExpirePendingProposals(ctx, convID, time.Now().UTC())
	p, found, err := ps.ActiveProposal(ctx, convID)
	if err != nil {
		return conversation.Proposal{}, false
	}
	return p, found
}

func (s *Service) proposalByGenerationKey(ctx context.Context, convID, key string) (conversation.Proposal, bool) {
	ps, ok := s.proposalStore()
	if !ok || key == "" {
		return conversation.Proposal{}, false
	}
	list, err := ps.ListProposals(ctx, convID)
	if err != nil {
		return conversation.Proposal{}, false
	}
	for _, p := range list {
		if p.IdempotencyKey == key {
			return p, true
		}
	}
	return conversation.Proposal{}, false
}

// confirmLabel is the green button's exact wording: creating
// a workflow and executing work are different confirmations.
func confirmLabel(p conversation.Proposal) string {
	if p.Kind == conversation.ProposalWorkflowCreate {
		return "确认创建 Workflow"
	}
	return "确认并开始执行"
}

// processProposalBlock applies the full gate to one model
// reply. It returns the natural plan, a validated proposal
// ready to persist (nil = keep discussing), and a user-facing
// note when an explicit request did not yield a proposal.
func (s *Service) processProposalBlock(ctx context.Context, conv *conversation.Conversation, req Request, mode conversation.Mode, intent conversation.Intent, userText string, atts []Attachment, reply string) (string, *conversation.Proposal, string) {
	natural, raw, found, err := conversation.ExtractProposalBlock(reply)
	if !found {
		if intent.Explicit() {
			return natural, nil, "主 Agent 还没有生成可确认的结构化提案，未建任务、未派发；可以补充目标/验收标准，或让它按方案生成提案。"
		}
		if intent == conversation.IntentUnclear {
			return natural, nil, "需求还不够明确，先继续讨论澄清，未生成提案。"
		}
		return natural, nil, ""
	}
	if err != nil {
		s.inc("chat_proposal_rejected_total", map[string]string{"stage": "extract"})
		if intent.Explicit() {
			return natural, nil, "结构化提案块不完整（" + err.Error() + "），未生成提案、未建任务；请让主 Agent 重新生成完整提案。"
		}
		return natural, nil, ""
	}
	if !intent.Explicit() {
		// The model tried to propose during discussion/Q&A or
		// an unclear request: strip the block, keep talking.
		// The user never sees a confirm button they did not
		// ask for.
		s.inc("chat_proposal_rejected_total", map[string]string{"stage": "intent"})
		if intent == conversation.IntentUnclear {
			return natural, nil, "需求还不够明确，先继续讨论澄清，未生成提案。"
		}
		return natural, nil, ""
	}
	p, err := conversation.ParseProposal(raw)
	if err != nil {
		s.inc("chat_proposal_rejected_total", map[string]string{"stage": "validate"})
		return natural, nil, "提案未通过校验，未建任务、未派发：" + err.Error() +
			"。可以补充信息后让主 Agent 重新生成。"
	}
	// Phase 5 decision gate: kind must match the user's
	// intent AND the workflow-vs-sub-agent decision computed
	// from the user's own words. A workflow creation request
	// must not silently become execution; a workflow_create
	// proposal without reuse evidence (one-off audit, single
	// file, temporary research, …) is refused so the model
	// cannot build a Workflow just to look complex. A
	// modification round ("改方案…") inherits the pending
	// proposal's decision — its own text carries no signals.
	decision := conversation.DecideWorkflowRoute(userText, intent)
	active, hasActive := s.activeProposal(ctx, conv.ID)
	if hasActive && active.Status == conversation.ProposalPending &&
		active.Kind == p.Kind && active.Decision != nil &&
		!decision.Explicit {
		decision = *active.Decision
	}
	if intent == conversation.IntentWorkflowCreate &&
		p.Kind != conversation.ProposalWorkflowCreate {
		s.inc("chat_proposal_rejected_total", map[string]string{"stage": "kind"})
		return natural, nil, "你要求创建 Workflow，但提案类型是执行任务，已拦截未生成；请让主 Agent 按 workflow_create 重新生成。"
	}
	if p.Kind == conversation.ProposalWorkflowCreate &&
		!decision.WorkflowAllowed {
		s.inc("chat_proposal_rejected_total", map[string]string{"stage": "workflow_decision"})
		return natural, nil, "主 Agent 想建 Workflow，但路线判定不通过，未生成提案、未创建、未运行：" +
			decision.Reason + "如确实要保存为 Workflow，请明确说「创建 Workflow」。"
	}
	if p.Kind == conversation.ProposalExecution && decision.WorkflowAllowed {
		// Eligible for a Workflow, but the main agent judged
		// a sub-agent right for this round: allowed, and the
		// recorded reason says so instead of contradicting
		// the proposal kind.
		decision.Reason += "主 Agent 本轮判断先派子 agent，未建 Workflow。"
		decision.ReasonEN += " The main agent judged a sub-agent right for this round, so no Workflow was created."
	}
	p.Decision = &decision
	// A still-running task blocks a new proposal: one active
	// task per conversation, and the confirm button must not
	// promise work that cannot dispatch yet.
	if conv.ActiveTaskID != "" && s.Tasks != nil {
		if _, _, _, terminal, terr := s.Tasks.TaskState(conv.ActiveTaskID); terr == nil && !terminal {
			return natural, nil, "已有任务执行中，本轮未生成新提案；等它完成或取消后再提。"
		}
	}
	// Server-side fields: never trusted from the model.
	p.ConversationID = conv.ID
	p.Attachments = attachmentRefs(atts)
	if req.TimeoutMs > 0 {
		p.TimeoutMs = req.TimeoutMs
	}
	if mode == conversation.ModeWork {
		if strings.TrimSpace(req.Title) != "" {
			p.Title = strings.TrimSpace(req.Title)
		}
		if strings.TrimSpace(req.Role) != "" {
			p.Role = strings.TrimSpace(req.Role)
		}
		if strings.TrimSpace(req.Context) != "" {
			p.Inputs = append(p.Inputs, req.Context)
		}
	}
	ws := strings.TrimSpace(req.Workspace)
	if ws == "" {
		ws = s.WorkspaceDir
	}
	if ws != "" {
		if abs, err := filepath.Abs(ws); err == nil {
			ws = abs
		}
	}
	if p.Workspace == "" {
		p.Workspace = ws
	} else if ws != "" && !pathWithin(p.Workspace, ws) &&
		!hasPermission(p, "outside_workspace") {
		// Permission check: working outside the conversation
		// workspace must be declared in the proposal the user
		// confirms (runtime approval still applies on top).
		s.inc("chat_proposal_rejected_total", map[string]string{"stage": "permission"})
		return natural, nil, "提案工作区在会话工作区之外，但未声明 outside_workspace 权限，已拦截未生成。"
	}
	if p.Kind == conversation.ProposalWorkflowCreate {
		if err := s.validateWorkflowDraft(&p, decision); err != nil {
			s.inc("chat_proposal_rejected_total", map[string]string{"stage": "workflow"})
			return natural, nil, "Workflow 提案未通过校验，未创建、未运行：" + err.Error()
		}
	}
	if err := p.NormalizeValidate(); err != nil {
		s.inc("chat_proposal_rejected_total", map[string]string{"stage": "validate"})
		return natural, nil, "提案未通过校验，未建任务、未派发：" + err.Error()
	}
	// Modification: a still-pending proposal is the same
	// lineage; persisting supersedes it and bumps the
	// version, so its old confirm button goes inert.
	if hasActive {
		if active.Status == conversation.ProposalConfirmed {
			return natural, nil, "上一版提案正在确认/派发中，本轮未生成新版本。"
		}
		p.ID = active.ID
	}
	p.IdempotencyKey = req.IdempotencyKey
	p.ExpiresAt = time.Now().UTC().Add(s.proposalTTL())
	return natural, &p, ""
}

func hasPermission(p conversation.Proposal, want string) bool {
	for _, perm := range p.Permissions {
		if perm == want {
			return true
		}
	}
	return false
}

func pathWithin(path, root string) bool {
	path = filepath.Clean(path)
	root = filepath.Clean(root)
	return path == root || strings.HasPrefix(path, root+string(filepath.Separator))
}

// validateWorkflowDraft runs the recipe validator (node
// types, edges/DAG, secret/reserved-field stripping) over
// the model's workflow definition and replaces it with the
// sanitised preview. Nothing is persisted or run here.
func (s *Service) validateWorkflowDraft(p *conversation.Proposal, decision conversation.WorkflowDecision) error {
	if s.Recipes == nil {
		return errWorkflowUnavailable
	}
	preview, err := recipes.Validate(p.Workflow)
	if err != nil {
		return err
	}
	// A saved Workflow is a fixed process, not a single step
	// in a trench coat: at least two connected nodes. The
	// hybrid route additionally needs its open-analysis step
	// present as an llm/dispatch node, or the saved process
	// silently drops the judgement the user asked for.
	if len(preview.Nodes) < 2 || len(preview.Edges) < 1 {
		return &Error{400, errcode.InvalidWorkflow,
			"Workflow 提案至少需要 2 个节点和 1 条连接边（固定流程）；单步工作直接派子 agent"}
	}
	if decision.Route == conversation.RouteWorkflowHybrid {
		open := false
		for _, n := range preview.Nodes {
			if t, _ := n["type"].(string); t == "llm" || t == "dispatch" {
				open = true
			}
		}
		if !open {
			return &Error{400, errcode.InvalidWorkflow,
				"混合路线（含开放分析环节）的 Workflow 必须有 llm 或 dispatch 节点承担分析判断"}
		}
	}
	if preview.Name == "" {
		preview.Name = p.WorkflowName
	}
	p.WorkflowName = preview.Name
	raw, err := json.Marshal(preview)
	if err != nil {
		return err
	}
	p.Workflow = raw
	if len(preview.Warnings) > 0 {
		p.Warnings = append(p.Warnings, preview.Warnings...)
	}
	if len(preview.Stripped) > 0 {
		p.Warnings = append(p.Warnings,
			"workflow definition stripped: "+strings.Join(preview.Stripped, ", "))
	}
	return nil
}

var errWorkflowUnavailable = &Error{503, errcode.Unavailable, "Workflow 创建服务未就绪"}
