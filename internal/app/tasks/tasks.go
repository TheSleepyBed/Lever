// Package tasks is the application layer for the task centre
// (migration M7): dispatch-task CRUD, the merged task+workflow
// list/detail, cancel/retry/delete, and the DTO shaping in
// dto.go. The api handlers decode and write only; availability
// checks keep the handlers' original order and messages.
//
// The collaboration MCP adapter also dispatches through this
// package (SubmitID/WaitEnvelope/ResultEnvelope/CancelTask), so
// no adapter layer touches the Task module or storage directly.
package tasks

import (
	"context"
	"fmt"
	"strings"
	"time"

	"lever/internal/infrastructure/errcode"
	"lever/internal/kernel"
	"lever/internal/observability/obs"
	"lever/internal/task/scheduler"
	"lever/internal/task/task"
	"lever/internal/workflow/workflow"
)

// Envelope / SubmitRequest are the Task module's dispatch types,
// re-exported so adapter layers (collaboration MCP) depend on
// the application layer only.
type Envelope = task.Envelope
type SubmitRequest = task.SubmitRequest

// Roles is the sub-agent preset list (dispatch tool schema).
var Roles = task.Roles

// Envelope status vocabulary for adapters.
const (
	EnvelopeOK      = task.EnvelopeOK
	EnvelopePartial = task.EnvelopePartial
	EnvelopeFailed  = task.EnvelopeFailed
)

// Failed / OK build dispatch envelopes (adapter error shaping).
func Failed(summary, hint string) Envelope { return task.Failed(summary, hint) }
func OK(summary string) Envelope           { return task.OK(summary) }

// Event is one durable task event row (storage.ListEvents shape,
// JSON tags preserved verbatim for the task-detail payload).
type Event struct {
	ID         int64     `json:"id"`
	TaskID     string    `json:"task_id,omitempty"`
	WorkflowID string    `json:"workflow_id,omitempty"`
	Kind       string    `json:"kind"`
	Type       string    `json:"type"`
	Detail     string    `json:"detail,omitempty"`
	At         time.Time `json:"at"`
	Level      string    `json:"level"`
	Code       string    `json:"code"`
	Source     string    `json:"source"`
}

// EventStore is the consumer-side interface over the task-event
// rows (compose adapts storage.DB; nil = events unavailable,
// which also gates the queued-task edit exactly as a nil
// storage handle did).
type EventStore interface {
	ListEvents(taskID string, limit int) ([]Event, error)
}

// WorkflowStore is the task centre's consumer-side repository
// interface (M12 step 4): exactly the workflow-run store
// methods it calls (DeleteWorkflow removes the workflow, its
// node runs and ALL its events, including task-dimension rows —
// retained semantics, see the repository). Nil = unwired; pass
// a true nil interface, not a typed nil pointer.
type WorkflowStore interface {
	ListWorkflows(limit int) ([]*workflow.WorkflowRun, error)
	GetWorkflow(id string) (*workflow.WorkflowRun, error)
	NodeRuns(workflowID string) ([]*workflow.NodeRun, error)
	Events(workflowID string, limit int) ([]map[string]any, error)
	DeleteWorkflow(id string) (bool, error)
}

// Service is the task-centre use-case set. Any subsystem may be
// nil in partial assemblies.
type Service struct {
	Tasks   *task.Service
	Events  EventStore
	Store   WorkflowStore
	Sched   *scheduler.Scheduler
	Metrics *obs.Metrics
	// CancelApprovals withdraws pending approval cards tied to a
	// task/workflow id (app/approvals.CancelFor, wired by
	// compose); nil = no withdrawal, as with unwired approvals.
	CancelApprovals func(id string)
}

// Error carries the exact HTTP status, error code and message
// the handlers always returned.
type Error struct {
	Status int
	Code   string
	Msg    string
}

func (e *Error) Error() string { return e.Msg }

func unavailableErr(what string) *Error {
	return &Error{503, errcode.Unavailable, what + " 未就绪"}
}

func (s *Service) inc(name string, labels map[string]string) {
	if s.Metrics != nil {
		s.Metrics.Inc(name, labels)
	}
}

func (s *Service) cancelApprovals(id string) {
	if s.CancelApprovals != nil {
		s.CancelApprovals(id)
	}
}

// UpdateTitleContext applies a queued task's title/context
// edit. A nil field is left unchanged. Order and failure
// semantics are the former handler's: title first, a title
// failure stops the edit, no updated_at touch.
func (s *Service) UpdateTitleContext(id string, title, context *string) error {
	return s.Tasks.UpdateTitleContext(id, title, context)
}

// List is the task-centre payload: dispatch tasks merged with
// submitted workflows (kind=workflow), newest first.
func (s *Service) List(statusFilter string, limit int) (map[string]any, *Error) {
	if s.Tasks == nil && s.Store == nil {
		return nil, unavailableErr("任务服务")
	}
	var queue []string
	pos := map[string]int{}
	items := []map[string]any{}
	if s.Tasks != nil {
		tasks, err := s.Tasks.List(statusFilter, limit)
		if err != nil {
			return nil, &Error{500, errcode.StoreError, err.Error()}
		}
		queue = s.Tasks.QueueSnapshot()
		for i, id := range queue {
			pos[id] = i + 1
		}
		for _, t := range tasks {
			items = append(items, TaskDTO(t, pos[t.ID]))
		}
	}
	if queue == nil {
		queue = []string{}
	}
	// Submitted workflows belong in the task center too
	// (kind=workflow): progress/output/failure derive from node
	// runs, so a workflow is visible from submit to terminal.
	if s.Store != nil {
		if wfs, werr := s.Store.ListWorkflows(limit); werr == nil {
			for _, wf := range wfs {
				if statusFilter != "" && workflowTaskStatus(wf.Status) != statusFilter {
					continue
				}
				runs, _ := s.Store.NodeRuns(wf.ID)
				items = append(items, WorkflowTaskDTO(wf, runs))
			}
		}
	}
	// List rows carry thought_chars + folded summary only;
	// the full reasoning text is detail-only (Bug5 audience
	// split — the list is also polled from the chat view).
	for _, it := range items {
		full := asString(it["reasoning"])
		it["reasoning"] = ""
		it["thought_chars"] = len([]rune(full))
		it["thought_summary"] = thoughtSummary(full)
	}
	sortTaskCenterItems(items)
	if len(items) > limit {
		items = items[:limit]
	}
	out := make([]any, 0, len(items))
	for _, it := range items {
		out = append(out, it)
	}
	var leaseSnap any
	if s.Tasks != nil {
		leaseSnap = s.Tasks.Lease()
	}
	return map[string]any{
		"tasks": out, "queue": queue, "lease": leaseSnap,
	}, nil
}

// CreateRequest is the POST /api/tasks body.
type CreateRequest struct {
	Title          string `json:"title"`
	Objective      string `json:"objective"`
	Text           string `json:"text"`
	Role           string `json:"role"`
	Context        string `json:"context"`
	Source         string `json:"source"`
	TimeoutMs      int    `json:"timeout_ms"`
	IdempotencyKey string `json:"idempotency_key"`
	// ConversationID binds the task to its main-agent
	// conversation (Phase 1 canonical history).
	ConversationID string `json:"conversation_id,omitempty"`
}

// Create submits one dispatch task (also the chat task-mode
// entry). Returns the 201 payload.
func (s *Service) Create(req CreateRequest) (map[string]any, *Error) {
	if s.Tasks == nil {
		return nil, unavailableErr("任务服务")
	}
	objective := req.Objective
	if objective == "" {
		objective = req.Text
	}
	if strings.TrimSpace(objective) == "" {
		return nil, &Error{400, errcode.BadRequest, "objective 不能为空"}
	}
	title := req.Title
	if title == "" {
		title = truncateRunes(objective, 60)
	}
	t, err := s.Tasks.Submit(task.SubmitRequest{
		Role: req.Role, Title: title, Objective: objective,
		Context: req.Context, TimeoutMs: req.TimeoutMs,
		IdempotencyKey: req.IdempotencyKey,
		ConversationID: req.ConversationID,
	})
	if err != nil {
		return nil, &Error{400, errcode.SubmitFailed, err.Error()}
	}
	s.inc("tasks_submitted_total", nil)
	return map[string]any{"task": TaskDTO(t, 0), "id": t.ID}, nil
}

// Get is the task-detail payload for the task centre (full
// thought stream); workflow ids resolve here too (the task
// center lists workflows, so their detail must be reachable
// the same way).
func (s *Service) Get(id string) (map[string]any, *Error) {
	return s.GetForAudience(id, AudienceFull, false)
}

// GetForAudience is Get with an audience split (Bug5):
// AudienceChat strips the sub-agent thought full text down to
// thought_chars + a folded thought_summary (hideThought, the
// thinking switch off, drops even those). Any other audience
// value is the full task-centre payload.
func (s *Service) GetForAudience(id, audience string, hideThought bool) (map[string]any, *Error) {
	out, aerr := s.get(id)
	if aerr != nil || audience != AudienceChat {
		return out, aerr
	}
	scrubThoughtForChat(out, hideThought)
	return out, nil
}

func (s *Service) get(id string) (map[string]any, *Error) {
	if s.Tasks == nil {
		return nil, unavailableErr("任务服务")
	}
	env, t, err := s.Tasks.Result(id)
	if err != nil || t == nil {
		if s.Store != nil {
			if wf, werr := s.Store.GetWorkflow(id); werr == nil && wf != nil {
				runs, _ := s.Store.NodeRuns(id)
				dto := WorkflowTaskDTO(wf, runs)
				events, _ := s.Store.Events(id, 200)
				if events == nil {
					events = []map[string]any{}
				}
				runDTOs := make([]any, 0, len(runs))
				for _, run := range runs {
					runDTOs = append(runDTOs, NodeRunDTO(run))
				}
				result := map[string]any{
					"status":  map[string]string{"completed": "ok", "failed": "failed", "cancelled": "failed", "waiting_approval": "needs_approval"}[fmt.Sprint(dto["status"])],
					"summary": dto["summary"], "artifacts": []string{},
					"data": map[string]any{
						"reasoning": dto["reasoning"], "content": dto["content"],
						"output": dto["output"], "error": dto["error"],
						"error_code": dto["error_code"],
					},
					"next_hint": dto["next_hint"],
				}
				if result["status"] == "" {
					result["status"] = "failed"
					result["summary"] = dto["progress_label"]
				}
				return map[string]any{
					"task": dto, "workflow": WorkflowDTOWithRuns(wf, runs),
					"result": result, "runs": runDTOs, "events": events,
					"reasoning": dto["reasoning"], "content": dto["content"],
					"output": dto["output"], "error": dto["error"],
					"error_code": dto["error_code"],
				}, nil
			}
		}
		return nil, &Error{404, errcode.NotFound, "任务不存在"}
	}
	var events []Event
	if s.Events != nil {
		events, _ = s.Events.ListEvents(id, 200)
	}
	if events == nil {
		events = []Event{}
	}
	dto := TaskDTO(t, 0)
	// Chronological sub-agent stream (message/thought/tool) for
	// the task-centre live output box; events stay newest-first.
	stream := map[string]string{"message": "", "thought": "", "tool": ""}
	for i := len(events) - 1; i >= 0; i-- {
		kind := strings.TrimPrefix(events[i].Kind, "agent_")
		if _, ok := stream[kind]; ok {
			stream[kind] += events[i].Detail
		}
	}
	for k, v := range stream {
		if len(v) > 120000 {
			v = v[len(v)-120000:]
		}
		stream[k] = kernel.RedactSecrets(v)
	}
	return map[string]any{
		"task": dto, "result": env.Normalize(), "events": events,
		"stream": stream,
		// Thinking/body/output at top level for the detail view;
		// empty string when the executor exposed none.
		"reasoning": dto["reasoning"], "content": dto["content"],
		"output": dto["output"], "error": dto["error"],
		"error_code": dto["error_code"],
		// Phase 4 structured detail for the task centre.
		"body": dto["body"], "findings": dto["findings"],
		"changed_files": dto["changed_files"], "tests": dto["tests"],
		"unresolved": dto["unresolved"], "errors": dto["errors"],
		"artifacts": dto["artifacts"], "result_status": dto["result_status"],
		"outcome": dto["outcome"], "report": dto["report"],
	}, nil
}

// Patch edits a queued task's title/context. The Events nil
// check preserves the former storage-handle gate: partial
// assemblies without storage keep returning the same 503.
// Body decoding stays in the handler between the existence
// checks and the edit, as before: call CheckPatch, decode,
// then ApplyPatch.
func (s *Service) CheckPatch(id string) *Error {
	if s.Tasks == nil || s.Events == nil {
		return unavailableErr("任务服务")
	}
	t, err := s.Tasks.Get(id)
	if err != nil || t == nil {
		return &Error{404, errcode.NotFound, "任务不存在"}
	}
	if t.Status != string(task.StatusQueued) {
		return &Error{409, errcode.NotEditable, "只有排队中的任务可改标题/上下文"}
	}
	return nil
}

// ApplyPatch performs the edit CheckPatch approved.
func (s *Service) ApplyPatch(id string, title, context *string) (map[string]any, *Error) {
	if err := s.UpdateTitleContext(id, title, context); err != nil {
		return nil, &Error{500, errcode.StoreError, err.Error()}
	}
	t, _ := s.Tasks.Get(id)
	return map[string]any{"task": TaskDTO(t, 0)}, nil
}

// Cancel cancels a dispatch task, or the workflow behind a
// task-centre workflow row.
func (s *Service) Cancel(id string) *Error {
	if s.Tasks == nil {
		return unavailableErr("任务服务")
	}
	if err := s.Tasks.Cancel(id); err != nil {
		if s.Sched != nil && s.Store != nil {
			if wf, werr := s.Store.GetWorkflow(id); werr == nil && wf != nil {
				if cerr := s.Sched.CancelWorkflow(wf.ID); cerr == nil {
					s.cancelApprovals(wf.ID)
					return nil
				} else {
					return &Error{400, errcode.CancelFailed, cerr.Error()}
				}
			}
		}
		return &Error{400, errcode.CancelFailed, err.Error()}
	}
	s.cancelApprovals(id)
	return nil
}

// Retry resubmits a task as a new attempt (parent = original).
func (s *Service) Retry(id string) (map[string]any, *Error) {
	if s.Tasks == nil {
		return nil, unavailableErr("任务服务")
	}
	old, err := s.Tasks.Get(id)
	if err != nil || old == nil {
		return nil, &Error{404, errcode.NotFound, "任务不存在"}
	}
	t, err := s.Tasks.Submit(task.SubmitRequest{
		Role: old.Role, Title: old.Title, Objective: old.Objective,
		Context: old.Context, ParentID: old.ID, TimeoutMs: old.TimeoutMs,
		ConversationID: old.ConversationID,
	})
	if err != nil {
		return nil, &Error{400, errcode.SubmitFailed, err.Error()}
	}
	return map[string]any{"task": TaskDTO(t, 0), "id": t.ID}, nil
}

// Delete removes a terminal task-centre card (dispatch task or
// workflow). Non-terminal items must be cancelled first.
func (s *Service) Delete(id string) (map[string]any, *Error) {
	if s.Tasks != nil {
		if t, err := s.Tasks.Get(id); err == nil && t != nil {
			if err := s.Tasks.Delete(id); err != nil {
				return nil, &Error{409, errcode.NotDeletable, err.Error()}
			}
			s.cancelApprovals(id)
			return map[string]any{"ok": true, "deleted": id, "kind": "task"}, nil
		}
	}
	if s.Store != nil {
		if wf, err := s.Store.GetWorkflow(id); err == nil && wf != nil {
			switch wf.Status {
			case kernel.WorkflowStatusCompleted, kernel.WorkflowStatusFailed, kernel.WorkflowStatusCancelled:
			default:
				return nil, &Error{409, errcode.NotDeletable,
					"工作流还在进行中（" + string(wf.Status) + "），先取消再删除"}
			}
			if s.Sched != nil && !s.Sched.ForgetWorkflow(id) {
				return nil, &Error{409, errcode.NotDeletable, "工作流尚未完全结束，先取消再删除"}
			}
			s.cancelApprovals(id)
			ok, err := s.Store.DeleteWorkflow(id)
			if err != nil {
				return nil, &Error{500, errcode.StoreError, err.Error()}
			}
			if !ok {
				return nil, &Error{404, errcode.NotFound, "任务不存在"}
			}
			return map[string]any{"ok": true, "deleted": id, "kind": "workflow"}, nil
		}
	}
	return nil, &Error{404, errcode.NotFound, "任务不存在"}
}

// LeaseSnapshot / QueueSnapshot feed /api/metrics; ok=false
// when the task service is unwired.
func (s *Service) LeaseSnapshot() (any, bool) {
	if s.Tasks == nil {
		return nil, false
	}
	return s.Tasks.Lease(), true
}

func (s *Service) QueueSnapshot() ([]string, bool) {
	if s.Tasks == nil {
		return nil, false
	}
	return s.Tasks.QueueSnapshot(), true
}

// LeaseHeld reports the current lease holder for /api/system.
func (s *Service) LeaseHeld() (holder string, snap any, ok bool) {
	if s.Tasks == nil {
		return "", nil, false
	}
	ls := s.Tasks.Lease()
	if ls.Held && ls.Holder != "" {
		holder = ls.Holder
	}
	return holder, ls, true
}

// ---------- collaboration dispatch surface ----------

// SubmitID submits one dispatch task and returns its id.
func (s *Service) SubmitID(req SubmitRequest) (string, error) {
	t, err := s.Tasks.Submit(req)
	if err != nil {
		return "", err
	}
	return t.ID, nil
}

// WaitEnvelope blocks until the task finishes or needs approval.
func (s *Service) WaitEnvelope(ctx context.Context, id string) (Envelope, error) {
	env, _, err := s.Tasks.Wait(ctx, id)
	return env, err
}

// ResultEnvelope returns the current envelope and task status.
func (s *Service) ResultEnvelope(id string) (Envelope, string, error) {
	env, t, err := s.Tasks.Result(id)
	if err != nil {
		return env, "", err
	}
	return env, t.Status, nil
}

// CancelTask cancels one dispatch task.
func (s *Service) CancelTask(id string) error { return s.Tasks.Cancel(id) }

// TaskOutcome reports a dispatch task's terminal state and
// conclusion summary for the conversation canonical history
// (Phase 1): the chat service syncs finished tasks back as
// final_report entries so later discuss/work rounds see the
// conclusion. terminal=false means still queued/running/
// waiting — nothing to sync yet.
func (s *Service) TaskOutcome(id string) (status, summary string, terminal bool, err error) {
	if s.Tasks == nil {
		return "", "", false, nil
	}
	env, t, err := s.Tasks.Result(id)
	if err != nil || t == nil {
		return "", "", false, err
	}
	switch t.Status {
	case "completed", "succeeded", "failed", "cancelled", "unknown":
		terminal = true
	}
	summary = env.Summary
	if summary == "" {
		summary = env.NextHint
	}
	return t.Status, summary, terminal, nil
}

// TaskState is TaskOutcome plus the task's error_code, for the
// conversation phase machine (Phase 2): timeout/cancel outcomes
// map to different conversation phases than a plain failure.
// terminal includes unknown (interrupted, resolves via
// reviewing), matching TaskOutcome.
func (s *Service) TaskState(id string) (status, summary, errorCode string, terminal bool, err error) {
	if s.Tasks == nil {
		return "", "", "", false, nil
	}
	env, t, err := s.Tasks.Result(id)
	if err != nil || t == nil {
		return "", "", "", false, err
	}
	switch t.Status {
	case "completed", "succeeded", "failed", "cancelled", "unknown":
		terminal = true
	}
	summary = env.Summary
	if summary == "" {
		summary = env.NextHint
	}
	return t.Status, summary, t.ErrorCode, terminal, nil
}

// ResultDetail is the Phase 4 structured view of one task's
// outcome: task-machine status, envelope status, the
// structured result the main agent reviews, and the task
// objective to review against.
type ResultDetail struct {
	TaskStatus     string
	EnvelopeStatus string
	ErrorCode      string
	Objective      string
	Title          string
	Terminal       bool
	Result         kernel.StructuredResult
}

// TaskResultDetail returns the structured outcome for the
// conversation final-report sync and the task centre.
// Legacy result_json (raw JSON parked in data.content by the
// pre-Phase-4 executor) is recovered into body/summary here
// so no consumer ever renders the raw envelope.
func (s *Service) TaskResultDetail(id string) (ResultDetail, error) {
	if s.Tasks == nil {
		return ResultDetail{}, nil
	}
	env, t, err := s.Tasks.Result(id)
	if err != nil || t == nil {
		return ResultDetail{}, err
	}
	d := ResultDetail{
		TaskStatus: t.Status, EnvelopeStatus: env.Status,
		ErrorCode: t.ErrorCode, Objective: t.Objective, Title: t.Title,
		Result: recoverLegacyResult(env),
	}
	switch t.Status {
	case "completed", "succeeded", "failed", "cancelled", "unknown":
		d.Terminal = true
	}
	return d, nil
}

// recoverLegacyResult lifts a legacy raw-JSON data.content
// into structured fields when the typed fields are empty.
func recoverLegacyResult(env Envelope) kernel.StructuredResult {
	r := env.Structured()
	if r.Body != "" || len(r.Findings)+len(r.Tests)+len(r.Unresolved) > 0 {
		return r
	}
	for _, key := range []string{"content", "output", "raw"} {
		text, _ := env.Data[key].(string)
		if text == "" {
			continue
		}
		if parsed, ok := kernel.LooksLikeResultEnvelope(text); ok {
			if r.Summary == "" {
				r.Summary = parsed.Summary
			}
			r.Body = parsed.Body
			r.Findings = parsed.Findings
			r.ChangedFiles = parsed.ChangedFiles
			r.Tests = parsed.Tests
			r.Unresolved = parsed.Unresolved
			r.Errors = parsed.Errors
			if len(r.Artifacts) == 0 {
				r.Artifacts = parsed.Artifacts
			}
			return r.Normalize()
		}
	}
	return r
}
