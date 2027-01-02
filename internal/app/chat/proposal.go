package chat

// Proposal confirmation use cases (Phase 3). This is the
// ONLY path from a main-agent proposal to real work:
// unconfirmed proposals create no task, dispatch no
// sub-agent and create no workflow. Confirmation validates
// proposal id + conversation id + version + status + expiry
// + phase binding in the store claim transaction (owner
// session only at the API layer — agent tokens cannot call
// chat endpoints), is idempotent on repeat clicks, and has
// exactly one winner under concurrency. After the claim,
// execution reuses the existing Task Engine boundary
// (app/tasks.Create with a Task Context Package) and
// workflow creation reuses the recipe library (create/save
// only — running stays a separate user action).

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"lever/internal/agent/conversation"
	apptasks "lever/internal/app/tasks"
	"lever/internal/infrastructure/errcode"
)

// ConfirmProposalRequest is the confirm/reject/cancel body.
// Version is required: the button confirms the exact version
// it was rendered for, never "whatever is latest now".
type ConfirmProposalRequest struct {
	Version        int    `json:"version"`
	IdempotencyKey string `json:"idempotency_key"`
	Reason         string `json:"reason"`
}

func decisionDTO(d *conversation.WorkflowDecision) any {
	if d == nil {
		return nil
	}
	return map[string]any{
		"route": string(d.Route), "workflow_allowed": d.WorkflowAllowed,
		"explicit": d.Explicit, "signals": d.Signals,
		"anti_signals": d.AntiSignals, "reason": d.Reason,
	}
}

func proposalDTO(p conversation.Proposal) map[string]any {
	return map[string]any{
		"id": p.ID, "conversation_id": p.ConversationID,
		"version": p.Version, "kind": string(p.Kind),
		"status": string(p.Status), "title": p.Title,
		"objective": p.Objective, "summary": p.Summary,
		"role": p.Role, "workspace": p.Workspace,
		"steps": p.Steps, "acceptance": p.Acceptance,
		"expected_output": p.ExpectedOutput, "risks": p.Risks,
		"assumptions": p.Assumptions, "permissions": p.Permissions,
		"inputs": p.Inputs, "warnings": p.Warnings,
		"workflow_name": p.WorkflowName, "decision": decisionDTO(p.Decision),
		"entry_id":    p.EntryID,
		"result_kind": p.ResultKind, "result_id": p.ResultID,
		"confirm_label": confirmLabel(p),
		"confirmable":   p.Confirmable(time.Now().UTC()),
		"expires_at":    p.ExpiresAt, "created_at": p.CreatedAt,
		"updated_at": p.UpdatedAt, "decided_at": p.DecidedAt,
	}
}

func proposalError(err error) *Error {
	switch {
	case errors.Is(err, conversation.ErrProposalNotFound),
		errors.Is(err, conversation.ErrNotFound):
		return &Error{404, errcode.NotFound, "提案不存在（可能已被删除或不属于这个会话）"}
	case errors.Is(err, conversation.ErrProposalExpired):
		return &Error{409, errcode.ProposalExpired, err.Error()}
	case errors.Is(err, conversation.ErrProposalConflict),
		errors.Is(err, conversation.ErrPhaseConflict),
		errors.Is(err, conversation.ErrPhaseBinding),
		errors.Is(err, conversation.ErrIllegalPhaseTransition):
		return &Error{409, errcode.ProposalConflict, err.Error()}
	default:
		return &Error{500, errcode.StoreError, err.Error()}
	}
}

// proposalsPayload is the GetConversation proposal surface:
// every version (for history bubbles) plus the active
// pending one the confirm button binds to.
func (s *Service) proposalsPayload(ctx context.Context, convID string) (list []map[string]any, active any) {
	ps, ok := s.proposalStore()
	if !ok {
		return nil, nil
	}
	_, _ = ps.ExpirePendingProposals(ctx, convID, time.Now().UTC())
	all, err := ps.ListProposals(ctx, convID)
	if err != nil {
		return nil, nil
	}
	list = make([]map[string]any, 0, len(all))
	for _, p := range all {
		dto := proposalDTO(p)
		list = append(list, dto)
		if p.Status == conversation.ProposalPending ||
			p.Status == conversation.ProposalConfirmed {
			active = dto
		}
	}
	return list, active
}

// ConfirmProposal executes the user's confirmation click.
func (s *Service) ConfirmProposal(ctx context.Context, convID, proposalID string, req ConfirmProposalRequest) (map[string]any, *Error) {
	if s.Conversations == nil {
		return nil, s.conversationsUnavailable()
	}
	ps, ok := s.proposalStore()
	if !ok {
		return nil, &Error{503, errcode.Unavailable, "提案服务未就绪"}
	}
	if req.Version <= 0 {
		return nil, &Error{400, errcode.BadRequest, "version 必填：确认必须绑定提案版本"}
	}
	if strings.TrimSpace(proposalID) == "" {
		return nil, &Error{400, errcode.BadRequest, "proposal_id 必填"}
	}
	s.syncTaskReports(ctx, convID)
	s.recoverPhase(ctx, convID)
	// Register a live round so a concurrent read's recovery
	// never reclaims the dispatching phase mid-confirm.
	defer s.beginRound(convID)()
	p, claimed, err := ps.ClaimProposal(ctx, convID, proposalID, req.Version,
		req.IdempotencyKey, time.Now().UTC())
	if err != nil {
		return nil, proposalError(err)
	}
	conv, _ := s.Conversations.GetConversation(ctx, convID)
	if !claimed {
		// Repeat click after execution/creation: return the
		// recorded result, create nothing again.
		return map[string]any{
			"proposal": proposalDTO(p), "conversation": s.conversationDTOWithTask(conv),
			"id": p.ResultID, "result_kind": p.ResultKind,
			"phase": string(conv.Phase), "replayed": true,
		}, nil
	}
	s.inc("chat_proposal_confirmed_total", map[string]string{"kind": string(p.Kind)})
	if p.Kind == conversation.ProposalWorkflowCreate {
		return s.confirmWorkflowCreate(ctx, ps, p)
	}
	return s.confirmExecution(ctx, ps, p)
}

// confirmExecution dispatches the confirmed proposal through
// the existing Task Engine boundary. The task idempotency
// key is proposal id+version, so a resumed claim returns the
// same task instead of dispatching a second sub-agent.
func (s *Service) confirmExecution(ctx context.Context, ps conversation.ProposalStore, p conversation.Proposal) (map[string]any, *Error) {
	if s.Tasks == nil {
		_, _ = ps.ReleaseProposalClaim(ctx, p.ConversationID, p.ID, p.Version)
		return nil, &Error{503, errcode.Unavailable, "任务服务未就绪，提案已恢复待确认"}
	}
	entries, err := s.Conversations.ListEntries(ctx, p.ConversationID, 0, 0)
	if err != nil {
		_, _ = ps.ReleaseProposalClaim(ctx, p.ConversationID, p.ID, p.Version)
		return nil, &Error{500, errcode.StoreError, err.Error()}
	}
	var inputs []string
	rawAtts := make([]Attachment, 0, len(p.Attachments))
	for _, a := range p.Attachments {
		rawAtts = append(rawAtts, Attachment{ID: a.ID, Mime: a.Mime})
	}
	if digest := attachmentDigest(s.validAttachments(rawAtts)); digest != "" {
		inputs = append(inputs, digest)
	}
	inputs = append(inputs, p.Inputs...)
	var deps []string
	for _, step := range p.Steps {
		if len(step.DependsOn) > 0 {
			deps = append(deps, fmt.Sprintf("%s depends on %s",
				step.ID, strings.Join(step.DependsOn, ", ")))
		}
	}
	prohibitions := []string{
		"Execute only the scope of confirmed proposal v" + fmt.Sprint(p.Version) + "; report work beyond the proposal objective/permissions instead of expanding scope yourself",
	}
	if len(p.Permissions) > 0 {
		prohibitions = append(prohibitions,
			"Confirmed permission scope: "+strings.Join(p.Permissions, ", ")+
				"; operations outside this scope still go through runtime approval — do not bypass it")
	}
	pkg := conversation.BuildTaskPackage(entries, p.Objective, conversation.PackageOptions{
		Workspace: p.Workspace, Inputs: inputs, Dependencies: deps,
		ExpectedOutput: p.ExpectedOutput, Acceptance: p.Acceptance,
		Prohibitions: prohibitions,
	})
	// The confirmed plan is THIS version, verbatim — not
	// whatever proposal entry happens to be latest in
	// history after later discussion.
	pkg.ConfirmedPlan = p.RenderPlan()
	out, terr := s.Tasks.Create(apptasks.CreateRequest{
		Title: p.Title, Objective: p.Objective, Role: p.Role,
		Context: pkg.Render(), Source: "chat-proposal",
		TimeoutMs:      p.TimeoutMs,
		IdempotencyKey: fmt.Sprintf("proposal:%s:v%d", p.ID, p.Version),
		ConversationID: p.ConversationID,
	})
	if terr != nil {
		// Nothing was created: back to pending so the user
		// can retry or cancel; never stuck in dispatching.
		_, _ = ps.ReleaseProposalClaim(ctx, p.ConversationID, p.ID, p.Version)
		return nil, &Error{terr.Status, terr.Code, terr.Msg}
	}
	taskID, _ := out["id"].(string)
	if taskID != "" {
		_, _, _ = s.Conversations.AppendEntry(ctx, conversation.Entry{
			ConversationID: p.ConversationID, Kind: conversation.KindInternalEvent,
			Content: "task_dispatched " + taskID + " role=" + p.Role +
				" proposal=" + p.ID + " v" + fmt.Sprint(p.Version),
			TaskID: taskID, Mode: conversation.ModeWork,
			IdempotencyKey: "task-dispatch:" + taskID,
			Meta: map[string]string{
				"event": "task_dispatched", "role": p.Role,
				"proposal_id": p.ID, "version": fmt.Sprint(p.Version),
			},
		})
	}
	final, ferr := ps.FinalizeProposal(ctx, p.ConversationID, p.ID, p.Version,
		conversation.ProposalExecuted, "task", taskID)
	if ferr != nil {
		// The task exists and is idempotency-keyed; a repeat
		// confirm finalises. Report the dispatch truthfully.
		final = p
		out["finalize_error"] = ferr.Error()
	}
	conv, _ := s.Conversations.GetConversation(ctx, p.ConversationID)
	out["proposal"] = proposalDTO(final)
	out["conversation"] = s.conversationDTOWithTask(conv)
	out["conversation_id"] = p.ConversationID
	out["phase"] = string(conv.Phase)
	out["result_kind"] = "task"
	out["context_package"] = map[string]any{
		"objective": pkg.Objective, "background": pkg.Background,
		"constraints": pkg.Constraints, "confirmed_plan": pkg.ConfirmedPlan,
		"inputs": pkg.Inputs, "resources": pkg.Resources,
		"dependencies": pkg.Dependencies, "expected_output": pkg.ExpectedOutput,
		"acceptance": pkg.Acceptance, "prohibitions": pkg.Prohibitions,
	}
	return out, nil
}

// confirmWorkflowCreate saves the workflow definition to the
// recipe library. It deliberately does NOT submit/run it:
// creation and running are separate user actions (Phase 5
// decides when running is offered).
func (s *Service) confirmWorkflowCreate(ctx context.Context, ps conversation.ProposalStore, p conversation.Proposal) (map[string]any, *Error) {
	if s.Recipes == nil {
		_, _ = ps.ReleaseProposalClaim(ctx, p.ConversationID, p.ID, p.Version)
		return nil, &Error{503, errcode.Unavailable, "Workflow 创建服务未就绪，提案已恢复待确认"}
	}
	saved, _, err := s.Recipes.Create(p.WorkflowName, p.Workflow)
	if err != nil {
		_, _ = ps.ReleaseProposalClaim(ctx, p.ConversationID, p.ID, p.Version)
		return nil, &Error{400, errcode.InvalidWorkflow, "创建 Workflow 失败，提案已恢复待确认：" + err.Error()}
	}
	reply := fmt.Sprintf("Workflow「%s」已创建并保存到配方库（%s），尚未运行。需要运行时去画布/配方库自行运行。",
		saved.Name, saved.ID)
	_, _, _ = s.Conversations.AppendEntry(ctx, conversation.Entry{
		ConversationID: p.ConversationID, Kind: conversation.KindAssistantMessage,
		Content: reply, Mode: conversation.ModeDiscuss,
		IdempotencyKey: fmt.Sprintf("workflow-created:%s:v%d", p.ID, p.Version),
		Meta: map[string]string{
			"event": "workflow_created", "proposal_id": p.ID,
			"version": fmt.Sprint(p.Version), "recipe_id": saved.ID,
		},
	})
	final, ferr := ps.FinalizeProposal(ctx, p.ConversationID, p.ID, p.Version,
		conversation.ProposalCreated, "workflow_recipe", saved.ID)
	if ferr != nil {
		final = p
	}
	conv, _ := s.Conversations.GetConversation(ctx, p.ConversationID)
	out := map[string]any{
		"proposal": proposalDTO(final), "conversation": s.conversationDTOWithTask(conv),
		"conversation_id": p.ConversationID, "phase": string(conv.Phase),
		"id": saved.ID, "result_kind": "workflow_recipe",
		"workflow_recipe": map[string]any{"id": saved.ID, "name": saved.Name},
		"reply":           reply, "created": true, "running": false,
		"run_hint": "已保存到配方库，未运行；去 Workflow 页载入画布后自行运行。",
	}
	if ferr != nil {
		out["finalize_error"] = ferr.Error()
	}
	return out, nil
}

// RejectProposal rejects the pending version: no task, no
// dispatch, no workflow; the conversation continues.
func (s *Service) RejectProposal(ctx context.Context, convID, proposalID string, req ConfirmProposalRequest) (map[string]any, *Error) {
	return s.decideProposal(ctx, convID, proposalID, req, conversation.ProposalRejected)
}

// CancelProposalVersion cancels the pending version (same
// guarantees as reject; different recorded outcome).
func (s *Service) CancelProposalVersion(ctx context.Context, convID, proposalID string, req ConfirmProposalRequest) (map[string]any, *Error) {
	return s.decideProposal(ctx, convID, proposalID, req, conversation.ProposalCancelled)
}

func (s *Service) decideProposal(ctx context.Context, convID, proposalID string, req ConfirmProposalRequest, status conversation.ProposalStatus) (map[string]any, *Error) {
	if s.Conversations == nil {
		return nil, s.conversationsUnavailable()
	}
	ps, ok := s.proposalStore()
	if !ok {
		return nil, &Error{503, errcode.Unavailable, "提案服务未就绪"}
	}
	if req.Version <= 0 {
		return nil, &Error{400, errcode.BadRequest, "version 必填"}
	}
	p, err := ps.DecideProposal(ctx, convID, proposalID, req.Version, status)
	if err != nil {
		return nil, proposalError(err)
	}
	if strings.TrimSpace(req.Reason) != "" {
		_, _, _ = s.Conversations.AppendEntry(ctx, conversation.Entry{
			ConversationID: convID, Kind: conversation.KindInternalEvent,
			Content: "proposal_" + string(status) + " " + p.ID +
				" v" + fmt.Sprint(p.Version) + ": " + strings.TrimSpace(req.Reason),
			Meta: map[string]string{
				"event": "proposal_" + string(status), "proposal_id": p.ID,
				"version": fmt.Sprint(p.Version),
			},
		})
	}
	s.inc("chat_proposal_decided_total", map[string]string{"status": string(status)})
	conv, _ := s.Conversations.GetConversation(ctx, convID)
	return map[string]any{
		"proposal": proposalDTO(p), "conversation": s.conversationDTOWithTask(conv),
		"phase": string(conv.Phase),
	}, nil
}
