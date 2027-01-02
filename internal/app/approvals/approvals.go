// Package approvals is the application layer for the approval
// centre (migration M7): the merged card list, history, the
// four-way decision resolution, card withdrawal on cancel, and
// the observability audit feed.
//
// The two approval aggregates stay distinct (NodeApproval
// cards in approval_cards vs TaskApproval rows in approvals;
// docs/decisions/0015-data-ownership.md, M12 design) — this
// package is the single merge/decision point the api
// handlers used to be. Node decisions commit the card and
// the suspended node's persisted transition in one
// transaction when a DecisionCommitter is wired (production);
// the scheduler's in-memory half applies after commit.
package approvals

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"lever/internal/observability/obs"
	"lever/internal/policy/approval"
	"lever/internal/task/scheduler"
	"lever/internal/task/task"
)

// TaskApproval is one storage task-approval row (the fields the
// merge reads; compose adapts storage.DB).
type TaskApproval struct {
	ID         string
	TaskID     string
	WorkflowID string
	Level      int
	Subject    string
	Detail     string
	Status     string
	DecidedBy  string
	CreatedAt  time.Time
	DecidedAt  *time.Time
}

// TaskApprovals is the consumer-side interface over the storage
// task-approval rows; nil = that source is unwired.
type TaskApprovals interface {
	ListTaskApprovals(status string, limit int) ([]TaskApproval, error)
	DecideTaskApproval(id, status, by string) (bool, error)
}

// DecisionCommitter commits a node-approval decision
// atomically: card CAS + node_runs/workflows transition in
// one BEGIN IMMEDIATE transaction (M12 step 5). Compose
// adapts infrastructure/approvalstore. create, when
// non-nil, is the history card for a scheduler-only
// suspension, inserted and decided in the same transaction.
// won=false means another decision landed first and nothing
// was written.
type DecisionCommitter interface {
	CommitNodeDecision(plan *scheduler.DecisionPlan, cardID string,
		create *approval.Request, ok bool, by, reason string) (card *approval.Request, won bool, err error)
	// CancelNodeCard withdraws a pending card and, only if
	// it won, the node's suspended run/workflow.
	CancelNodeCard(cardID string) (card *approval.Request, won bool, err error)
}

// Service is the approval-centre use-case set. Any subsystem
// may be nil in partial assemblies.
type Service struct {
	Engine *approval.Engine
	Rows   TaskApprovals
	Tasks  *task.Service
	Sched  *scheduler.Scheduler
	// Committer, when wired, makes node decisions
	// transactional. Nil keeps the legacy sequential
	// engine-then-scheduler path for partial assemblies
	// without a database.
	Committer DecisionCommitter

	// decideMu serializes approval decisions end-to-end
	// (engine + scheduler + task) so concurrent approve/reject
	// cannot both succeed (P2-10).
	decideMu sync.Mutex
}

// PendingApprovals is the scheduler's pending summary list
// (empty when unwired).
func (s *Service) PendingApprovals() []map[string]any {
	if s.Sched == nil {
		return []map[string]any{}
	}
	if p := s.Sched.PendingApprovals(); p != nil {
		return p
	}
	return []map[string]any{}
}

// approvalDTO is the full card: what/where/how risky, the exact
// files and commands, the hash being approved, and when it
// expires. Empty slices (not null) so the UI can render lists
// unconditionally; "未声明" is shown client-side when empty.
// approvalEN renders the English twin of a generated approval
// title/detail/scope/budget (English UI mode). User/model-written
// text has no twin and passes through unchanged in both modes.
func approvalEN(s string) string {
	switch s {
	case "需要人工审批":
		return "Human approval required"
	case "挂起不占模型租约、不堵队列":
		return "Suspended: holds no model lease, does not block the queue"
	case "批准后继续执行该节点及其后续动作；拒绝则该动作不执行。挂起不占模型租约。":
		return "Approving continues this node and what follows; rejecting skips the action. Suspension holds no model lease."
	case "服务停止时该节点正在运行，结果未知，未自动重跑。批准=确认后重新执行该节点；拒绝=标记失败。下游节点的审批（如有）需等此处确认后再生效。":
		return "This node was running when the service stopped; its outcome is unknown and it was not re-run automatically. Approve = re-execute after confirming; reject = mark failed. Downstream approvals take effect only after this is resolved."
	case "风险等级 L2 · 批准后继续后续节点":
		return "Risk level L2 · approving continues to the next nodes"
	}
	if rest, ok := strings.CutPrefix(s, "工作流审批 "); ok {
		return "Workflow approval " + rest
	}
	if rest, ok := strings.CutPrefix(s, "风险等级 "); ok {
		return "Risk level " + rest
	}
	if strings.HasPrefix(s, "按计划移动 ") && strings.HasSuffix(s, " 个文件（含 workspace 外路径）") {
		n := strings.TrimSuffix(strings.TrimPrefix(s, "按计划移动 "), " 个文件（含 workspace 外路径）")
		return "Move " + n + " file(s) as planned (including paths outside the workspace)"
	}
	if i := strings.Index(s, " · 节点 "); i >= 0 {
		head, tail := s[:i], s[i+len(" · 节点 "):]
		if node, ok := strings.CutSuffix(tail, " 等待审批"); ok {
			return head + " · node " + node + " awaiting approval"
		}
		if node, ok := strings.CutSuffix(tail, " 结果待确认"); ok {
			return head + " · node " + node + " outcome unconfirmed"
		}
	}
	if strings.HasPrefix(s, "批准后继续后续节点。批准只豁免下方列明路径的 workspace 外一项；删除/执行/写脚本等动作仍需各自审批。") {
		return strings.Replace(s,
			"批准后继续后续节点。批准只豁免下方列明路径的 workspace 外一项；删除/执行/写脚本等动作仍需各自审批。",
			"Approving continues to the next nodes. Approval only waives the outside-workspace item for the paths listed below; delete/execute/script-writing actions still need their own approval.", 1)
	}
	return s
}

func approvalDTO(id, title, detail, risk, wfID, nodeID, taskID, kind string) map[string]any {
	if risk == "" {
		risk = "L2"
	}
	return map[string]any{
		"id": id, "title": title, "title_en": approvalEN(title),
		"detail": detail, "detail_en": approvalEN(detail),
		"scope": "风险等级 " + risk, "scope_en": "Risk level " + risk, "risk": risk,
		"budget":      "挂起不占模型租约、不堵队列",
		"budget_en":   approvalEN("挂起不占模型租约、不堵队列"),
		"workflow_id": wfID, "node_id": nodeID,
		"task": taskID, "task_id": taskID, "kind": kind, "status": "pending",
		"files": []string{}, "commands": []string{}, "hash": "", "content_hash": "",
		"role": "", "reversible": true,
		"created_at": "", "expires_at": "", "decided_at": "",
		"decided_by": "", "reason": "",
	}
}

// enrichApprovalDTO copies the concrete blast radius from an
// engine request onto a card DTO.
func enrichApprovalDTO(dto map[string]any, req *approval.Request) {
	if req == nil {
		return
	}
	if req.Scope != "" {
		dto["scope"] = req.Scope
		dto["scope_en"] = approvalEN(req.Scope)
	}
	if len(req.Files) > 0 {
		dto["files"] = req.Files
	}
	if len(req.Commands) > 0 {
		dto["commands"] = req.Commands
	}
	dto["hash"] = req.Hash
	dto["content_hash"] = req.ContentHash
	if dto["content_hash"] == "" {
		dto["content_hash"] = req.Hash
	}
	if req.Detail != "" {
		dto["detail"] = req.Detail
		dto["detail_en"] = approvalEN(req.Detail)
	}
	dto["role"] = req.Role
	dto["reversible"] = req.Reversible
	if req.Budget != "" {
		dto["budget"] = req.Budget
		dto["budget_en"] = approvalEN(req.Budget)
	}
	if !req.CreatedAt.IsZero() {
		dto["created_at"] = req.CreatedAt.Format(time.RFC3339)
	}
	if !req.ExpiresAt.IsZero() {
		dto["expires_at"] = req.ExpiresAt.Format(time.RFC3339)
		dto["expired"] = time.Now().After(req.ExpiresAt)
	}
	if !req.DecidedAt.IsZero() {
		dto["decided_at"] = req.DecidedAt.Format(time.RFC3339)
	}
	dto["action"] = req.Action
	dto["path"] = req.Path
	dto["decided_by"] = req.DecidedBy
	dto["reason"] = req.Reason
	dto["status"] = string(req.Status)
}

// Merged is the approval-centre pending list: scheduler summary
// + engine cards + storage task rows, deduped by
// workflow/node/task.
func (s *Service) Merged() []map[string]any {
	out := []map[string]any{}
	seen := map[string]bool{}
	add := func(dto map[string]any) {
		key := fmt.Sprint(dto["workflow_id"]) + "/" + fmt.Sprint(dto["node_id"]) + "/" + fmt.Sprint(dto["task_id"])
		if dto["node_id"] == "" && dto["task_id"] == "" {
			key = fmt.Sprint(dto["id"])
		}
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, dto)
	}
	for _, p := range s.PendingApprovals() {
		wfID, _ := p["workflow_id"].(string)
		nodeID, _ := p["node_id"].(string)
		summary, _ := p["summary"].(string)
		kind, _ := p["kind"].(string)
		title := summary
		// The approval node's declared title (config.title via
		// the canvas form) wins; scheduler summary is only the
		// preset for approval nodes, so fall back to a human
		// workflow-title + node label, never a blind prompt.
		if declared, _ := p["title"].(string); declared != "" {
			title = declared
		} else if title == "" || title == fmt.Sprint(p["preset"]) {
			title = fmt.Sprint(p["workflow_title"]) + " · 节点 " + nodeID + " 等待审批"
		}
		detail := summary
		if declared, _ := p["detail"].(string); declared != "" {
			detail = declared
		} else if detail == "" || detail == title || detail == fmt.Sprint(p["preset"]) {
			detail = "批准后继续执行该节点及其后续动作；拒绝则该动作不执行。挂起不占模型租约。"
		}
		if kind == "unknown_review" {
			// Not a fresh approval request: the node was running when
			// the service stopped, so its outcome is unconfirmed.
			// Say what approve/reject mean here, and that downstream
			// approvals only take effect after this is resolved.
			title = fmt.Sprint(p["workflow_title"]) + " · 节点 " + nodeID + " 结果待确认"
			detail = "服务停止时该节点正在运行，结果未知，未自动重跑。批准=确认后重新执行该节点；拒绝=标记失败。下游节点的审批（如有）需等此处确认后再生效。"
			if summary != "" {
				detail += "节点摘要：" + summary
			}
		}
		dto := approvalDTO(approval.NodeApprovalID(wfID, nodeID), title, detail,
			fmt.Sprint(p["side_effect"]), wfID, nodeID, "", kind)
		dto["workflow_title"] = p["workflow_title"]
		if files, ok := p["files"].([]string); ok && len(files) > 0 {
			dto["files"] = files
			dto["scope"] = fmt.Sprintf("按计划移动 %d 个文件（含 workspace 外路径）", len(files))
			dto["scope_en"] = approvalEN(dto["scope"].(string))
		}
		dto["node_type"] = p["node_type"]
		dto["since"] = p["since"]
		if dto["created_at"] == "" {
			dto["created_at"] = p["since"]
		}
		// The engine request for the same node carries files/
		// commands/hash/expiry the scheduler summary lacks.
		if s.Engine != nil {
			if req, found, _ := s.Engine.Get(approval.NodeApprovalID(wfID, nodeID)); found {
				if req.Status != approval.StatusPending {
					// Expired/decided cards never reappear as
					// pending (P1-6); they live in history.
					continue
				}
				enrichApprovalDTO(dto, req)
				dto["status"] = "pending"
			}
		}
		// Pending plan files win over a stale empty engine card.
		if files, ok := p["files"].([]string); ok && len(files) > 0 {
			dto["files"] = files
			dto["scope"] = fmt.Sprintf("按计划移动 %d 个文件（含 workspace 外路径）", len(files))
		}
		add(dto)
	}
	if s.Engine != nil {
		if pending, err := s.Engine.Pending(); err == nil {
			for _, req := range pending {
				dto := approvalDTO(req.ID, req.Title, req.Detail, req.Risk,
					req.WorkflowID, req.NodeID, "", "engine")
				enrichApprovalDTO(dto, req)
				add(dto)
			}
		}
	}
	if s.Rows != nil {
		if rows, err := s.Rows.ListTaskApprovals("pending", 100); err == nil {
			for _, a := range rows {
				dto := approvalDTO(a.ID, a.Subject, a.Detail,
					fmt.Sprintf("L%d", a.Level), a.WorkflowID, "", a.TaskID, "task")
				dto["created_at"] = a.CreatedAt.Format(time.RFC3339)
				add(dto)
			}
		}
	}
	return out
}

// History merges decided engine requests and storage task
// approvals, newest first (approval center history section).
func (s *Service) History() []map[string]any {
	out := []map[string]any{}
	if s.Engine != nil {
		if hist, err := s.Engine.History(50); err == nil {
			for _, req := range hist {
				dto := approvalDTO(req.ID, req.Title, req.Detail, req.Risk,
					req.WorkflowID, req.NodeID, "", "engine")
				enrichApprovalDTO(dto, req)
				out = append(out, dto)
			}
		}
	}
	if s.Rows != nil {
		for _, st := range []string{"approved", "rejected", "expired", "cancelled"} {
			rows, err := s.Rows.ListTaskApprovals(st, 50)
			if err != nil {
				continue
			}
			for _, a := range rows {
				dto := approvalDTO(a.ID, a.Subject, a.Detail,
					fmt.Sprintf("L%d", a.Level), a.WorkflowID, "", a.TaskID, "task")
				dto["status"] = a.Status
				dto["decided_by"] = a.DecidedBy
				dto["created_at"] = a.CreatedAt.Format(time.RFC3339)
				if a.DecidedAt != nil {
					dto["decided_at"] = a.DecidedAt.Format(time.RFC3339)
				}
				out = append(out, dto)
			}
		}
	}
	// Newest decided first (RFC3339 sorts lexicographically).
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if fmt.Sprint(out[j]["decided_at"]) > fmt.Sprint(out[i]["decided_at"]) {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	if len(out) > 50 {
		out = out[:50]
	}
	return out
}

// CardActionPath returns the recorded action/path of an engine
// card (the always_allow whitelist binds to these, never to
// request-body values — P1-7).
func (s *Service) CardActionPath(id string) (action, path string) {
	if s.Engine != nil {
		if req, found, _ := s.Engine.Get(id); found {
			return req.Action, req.Path
		}
	}
	return "", ""
}

// Decide resolves an approval by any of its ids: engine id,
// storage (task) id, scheduler ap_<wf>_<node>, or wf+node pair.
// An engine card that exists and is not pending (decided/expired/
// cancelled) is final: no fallback path may resurrect it (P1-6).
//
// Node decisions are transactional when a Committer is wired
// (M12 step 5): the scheduler plans the persisted transition,
// the committer commits card CAS + node_runs/workflows in one
// BEGIN IMMEDIATE, and only then does the scheduler apply its
// in-memory half. A commit failure leaves the card pending
// and retryable; a lost CAS reports the winning decision.
// Without a committer (partial assembly, no database) the
// legacy sequential path runs unchanged.
func (s *Service) Decide(id, wfID, nodeID string, ok bool, reason string) error {
	s.decideMu.Lock()
	defer s.decideMu.Unlock()

	decideEngine := func(req *approval.Request) error {
		if req.Status != approval.StatusPending {
			return fmt.Errorf("approval %q already %s", req.ID, req.Status)
		}
		// Expiry is fail-closed and never reaches the
		// scheduler: Engine.Decide CAS-expires the card.
		if !req.ExpiresAt.IsZero() && time.Now().After(req.ExpiresAt) {
			_, err := s.Engine.Decide(req.ID, ok, "ui", reason)
			return err
		}
		if s.Committer != nil && s.Sched != nil &&
			req.WorkflowID != "" && req.NodeID != "" {
			plan, err := s.Sched.PlanApprove(req.WorkflowID, req.NodeID, ok)
			if err != nil {
				// Node not suspended (already resolved,
				// workflow unknown): nothing is written,
				// the card stays pending for CancelFor
				// cleanup instead of stranding decided.
				return err
			}
			card, won, err := s.Committer.CommitNodeDecision(
				plan, req.ID, nil, ok, "ui", reason)
			if err != nil {
				return err
			}
			if !won {
				return fmt.Errorf("approval %q already %s", req.ID, card.Status)
			}
			s.Engine.NotifyDecided(card)
			if err := s.Sched.Approve(req.WorkflowID, req.NodeID, ok); err != nil {
				// Committed state is authoritative; the
				// in-memory apply failing means another
				// path already resolved the node in
				// memory. Surface it, never roll back.
				return fmt.Errorf("approval recorded but scheduler sync failed: %w", err)
			}
			return nil
		}
		if _, err := s.Engine.Decide(req.ID, ok, "ui", reason); err != nil {
			return err
		}
		if req.WorkflowID != "" && req.NodeID != "" && s.Sched != nil {
			if err := s.Sched.Approve(req.WorkflowID, req.NodeID, ok); err != nil {
				return fmt.Errorf("approval recorded but scheduler sync failed: %w", err)
			}
		}
		return nil
	}

	// Engine request by exact id.
	if s.Engine != nil && id != "" {
		if req, found, _ := s.Engine.Get(id); found {
			return decideEngine(req)
		}
	}
	// Derive wf/node from ap_<wf>_<node> (node ids may contain
	// underscores: match the pending list first).
	if wfID == "" && strings.HasPrefix(id, "ap_") {
		for _, p := range s.PendingApprovals() {
			pwf, _ := p["workflow_id"].(string)
			pnode, _ := p["node_id"].(string)
			if approval.NodeApprovalID(pwf, pnode) == id {
				wfID, nodeID = pwf, pnode
				break
			}
		}
		if wfID == "" {
			rest := strings.TrimPrefix(id, "ap_")
			if i := strings.LastIndex(rest, "_"); i > 0 {
				wfID, nodeID = rest[:i], rest[i+1:]
			}
		}
	}
	// Engine card for the derived/explicit pair: the
	// deterministic id first, then any pending card for the
	// node (a -r re-ask card), so a scheduler summary never
	// bypasses a live card into the scheduler-only path.
	if s.Engine != nil && wfID != "" && nodeID != "" {
		if req, found, _ := s.Engine.Get(approval.NodeApprovalID(wfID, nodeID)); found {
			return decideEngine(req)
		}
		if pending, err := s.Engine.Pending(); err == nil {
			for _, req := range pending {
				if req.WorkflowID == wfID && req.NodeID == nodeID {
					return decideEngine(req)
				}
			}
		}
	}
	// Storage task approval (pending rows only).
	if s.Rows != nil && id != "" {
		if rows, err := s.Rows.ListTaskApprovals("pending", 200); err == nil {
			for _, a := range rows {
				if a.ID == id {
					if s.Tasks == nil {
						return fmt.Errorf("task service unavailable")
					}
					return s.Tasks.Approve(a.TaskID, ok, "ui")
				}
			}
		}
		if s.Tasks != nil {
			if t, err := s.Tasks.Get(id); err == nil && t != nil &&
				t.Status == string(task.StatusWaitingApproval) {
				return s.Tasks.Approve(id, ok, "ui")
			}
		}
	}
	// Scheduler-only approval (no engine card, e.g.
	// unknown_review): the history card is created and
	// decided in the same transaction as the node
	// transition — no approve-first-record-maybe window.
	if wfID != "" && nodeID != "" && s.Sched != nil {
		if s.Committer != nil && s.Engine != nil {
			plan, err := s.Sched.PlanApprove(wfID, nodeID, ok)
			if err != nil {
				return err
			}
			aid := approval.NodeApprovalID(wfID, nodeID)
			create := &approval.Request{
				ID: aid, WorkflowID: wfID, NodeID: nodeID,
				Title: "工作流审批 " + nodeID, Risk: "L2", Reversible: true,
				CreatedAt: time.Now(),
			}
			card, won, err := s.Committer.CommitNodeDecision(
				plan, aid, create, ok, "ui", reason)
			if err != nil {
				return err
			}
			if !won {
				return fmt.Errorf("approval %q already %s", aid, card.Status)
			}
			s.Engine.NotifyDecided(card)
			if err := s.Sched.Approve(wfID, nodeID, ok); err != nil {
				return fmt.Errorf("approval recorded but scheduler sync failed: %w", err)
			}
			return nil
		}
		if err := s.Sched.Approve(wfID, nodeID, ok); err != nil {
			return err
		}
		if s.Engine != nil {
			aid := approval.NodeApprovalID(wfID, nodeID)
			if _, err := s.Engine.Create(approval.Request{
				ID: aid, WorkflowID: wfID, NodeID: nodeID,
				Title: "工作流审批 " + nodeID, Risk: "L2", Reversible: true,
			}); err == nil {
				_, _ = s.Engine.Decide(aid, ok, "ui", reason)
			}
		}
		return nil
	}
	return fmt.Errorf("approval %q not found or already decided", id)
}

// CancelFor withdraws every pending approval card tied to a
// task/workflow id (storage task rows + engine cards), so
// cancelling or deleting from the task centre never leaves an
// actionable card behind in the approval centre. It runs
// under the same decideMu as Decide and through the same CAS
// primitives, so Cancel vs Decide has exactly one winner in
// this process and across processes.
func (s *Service) CancelFor(id string) {
	s.decideMu.Lock()
	defer s.decideMu.Unlock()
	if s.Rows != nil {
		if rows, err := s.Rows.ListTaskApprovals("pending", 500); err == nil {
			for _, a := range rows {
				if a.TaskID != id && a.WorkflowID != id {
					continue
				}
				// A waiting task is cancelled as a whole
				// (row + task state in one transaction,
				// M12 step 6); the row-only CAS is cleanup
				// for rows whose task already resolved.
				if s.Tasks != nil {
					if t, err := s.Tasks.Get(a.TaskID); err == nil && t != nil &&
						t.Status == string(task.StatusWaitingApproval) {
						if err := s.Tasks.Cancel(a.TaskID); err == nil {
							continue
						}
					}
				}
				_, _ = s.Rows.DecideTaskApproval(a.ID, "cancelled", "task-cancelled")
			}
		}
	}
	if s.Engine != nil {
		if pending, err := s.Engine.Pending(); err == nil {
			for _, req := range pending {
				if req.WorkflowID == id || strings.HasPrefix(req.ID, "ap_"+id+"_") {
					if s.Committer != nil {
						if card, won, err := s.Committer.CancelNodeCard(req.ID); err == nil && won {
							s.Engine.NotifyDecided(card)
							continue
						} else if err == nil {
							continue // decision won; leave its state alone
						}
					}
					_, _ = s.Engine.Cancel(req.ID)
				}
			}
		}
	}
}

// AuditEntries merges the two approval sources into audit lines
// for /api/observability, minus detail/reason. Storage rows are
// capped at 100 per status (the existing call shape).
func (s *Service) AuditEntries() []obs.ApprovalAuditEntry {
	out := []obs.ApprovalAuditEntry{}
	if s.Engine != nil {
		add := func(reqs []*approval.Request) {
			for _, req := range reqs {
				e := obs.ApprovalAuditEntry{
					ID: req.ID, WorkflowID: req.WorkflowID, NodeID: req.NodeID,
					Status: string(req.Status), Risk: req.Risk, DecidedBy: req.DecidedBy,
					CreatedAt: req.CreatedAt.Format(time.RFC3339),
				}
				if !req.DecidedAt.IsZero() {
					e.DecidedAt = req.DecidedAt.Format(time.RFC3339)
				}
				out = append(out, e)
			}
		}
		if pending, err := s.Engine.Pending(); err == nil {
			add(pending)
		}
		if hist, err := s.Engine.History(0); err == nil { // 0 = all decided
			add(hist)
		}
	}
	if s.Rows != nil {
		for _, st := range []string{"pending", "approved", "rejected", "expired", "cancelled"} {
			rows, err := s.Rows.ListTaskApprovals(st, 100)
			if err != nil {
				continue
			}
			for _, a := range rows {
				e := obs.ApprovalAuditEntry{
					ID: a.ID, WorkflowID: a.WorkflowID, TaskID: a.TaskID,
					Status: a.Status, DecidedBy: a.DecidedBy,
					CreatedAt: a.CreatedAt.Format(time.RFC3339),
				}
				if a.DecidedAt != nil {
					e.DecidedAt = a.DecidedAt.Format(time.RFC3339)
				}
				out = append(out, e)
			}
		}
	}
	return out
}
