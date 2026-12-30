// Package workflows is the application layer for workflow and
// template use cases (migration M7): create/cancel/list/detail,
// text-to-workflow, template list/detail/run, and the agent-ui
// server-side workflow actions (load/run/cancel/recent). The
// api handlers decode and write only; availability checks keep
// the handlers' original order and messages.
package workflows

import (
	"encoding/json"
	"strings"
	"time"

	"lever/internal/app/convert"
	apptasks "lever/internal/app/tasks"
	"lever/internal/infrastructure/errcode"
	"lever/internal/observability/obs"
	"lever/internal/task/scheduler"
	"lever/internal/workflow/workflow"
)

// WorkflowStore is the workflows service's consumer-side
// repository interface (M12 step 4): exactly the store methods
// it calls. Nil = unwired; pass a true nil interface, not a
// typed nil pointer.
type WorkflowStore interface {
	ListWorkflows(limit int) ([]*workflow.WorkflowRun, error)
	GetWorkflow(id string) (*workflow.WorkflowRun, error)
	NodeRuns(workflowID string) ([]*workflow.NodeRun, error)
	Events(workflowID string, limit int) ([]map[string]any, error)
}

// Service is the workflow/template use-case set. Any subsystem
// may be nil in partial assemblies.
type Service struct {
	Store     WorkflowStore
	Sched     *scheduler.Scheduler
	Templates *workflow.TemplateStore
	Metrics   *obs.Metrics
	Log       obs.Logger
	// CancelApprovals withdraws pending approval cards for a
	// cancelled workflow (app/approvals.CancelFor).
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

// QueueDepth is the scheduler queue depth (0 when unwired).
func (s *Service) QueueDepth() int {
	if s.Sched == nil {
		return 0
	}
	return s.Sched.QueueDepth()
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

// List is the GET /api/workflows payload.
func (s *Service) List() (map[string]any, *Error) {
	if s.Store == nil {
		return nil, &Error{503, errcode.StoreUnavailable, "存储未就绪"}
	}
	wfs, err := s.Store.ListWorkflows(50)
	if err != nil {
		if s.Log != nil {
			s.Log.Warn("list_workflows_failed", "err", err.Error())
		}
		return nil, &Error{500, errcode.StoreError, "读取任务列表失败"}
	}
	out := make([]any, 0, len(wfs))
	for i, wf := range wfs {
		if i < 10 { // node statuses for the recent ones (canvas)
			runs, _ := s.Store.NodeRuns(wf.ID)
			out = append(out, apptasks.WorkflowDTOWithRuns(wf, runs))
		} else {
			out = append(out, apptasks.WorkflowDTO(wf))
		}
	}
	return map[string]any{
		"workflows": out, "approvals": s.PendingApprovals(), "queue_depth": s.QueueDepth(),
	}, nil
}

// Get is the GET /api/workflows/{id} payload.
func (s *Service) Get(id string) (map[string]any, *Error) {
	if s.Store == nil {
		return nil, &Error{503, errcode.StoreUnavailable, "存储未就绪"}
	}
	wf, err := s.Store.GetWorkflow(id)
	if err != nil || wf == nil {
		return nil, &Error{404, errcode.NotFound, "任务不存在"}
	}
	runs, _ := s.Store.NodeRuns(id)
	events, _ := s.Store.Events(id, 200)
	runDTOs := make([]any, 0, len(runs))
	for _, run := range runs {
		runDTOs = append(runDTOs, apptasks.NodeRunDTO(run))
	}
	if events == nil {
		events = []map[string]any{}
	}
	return map[string]any{
		"workflow": apptasks.WorkflowDTOWithRuns(wf, runs), "runs": runDTOs, "events": events,
		"approvals": s.PendingApprovals(),
	}, nil
}

// CreateRequest is the POST /api/workflows body.
type CreateRequest struct {
	Title    string            `json:"title"`
	Name     string            `json:"name"`
	Template string            `json:"template"`
	Params   map[string]any    `json:"params"`
	Nodes    []json.RawMessage `json:"nodes"`
	Edges    []convert.Edge    `json:"edges"`
}

// Create builds (from template or raw nodes) and submits one
// workflow. The scheduler check precedes body validation in the
// handler, so it is exposed as CheckCreate for the decode
// sandwich; Create itself re-checks nothing.
func (s *Service) CheckCreate() *Error {
	if s.Sched == nil {
		return unavailableErr("调度器")
	}
	return nil
}

func (s *Service) Create(raw CreateRequest) (map[string]any, *Error) {
	title := raw.Title
	if title == "" {
		title = raw.Name
	}
	var wf *workflow.WorkflowRun
	var err error
	if raw.Template != "" && len(raw.Nodes) == 0 {
		if s.Templates == nil {
			return nil, unavailableErr("模板库")
		}
		tpl, ok := s.Templates.Get(raw.Template)
		if !ok {
			return nil, &Error{404, errcode.TemplateNotFound, "模板不存在：" + raw.Template}
		}
		wfw, ierr := tpl.Instantiate(convert.NewID("wf_"), raw.Params)
		if ierr != nil {
			return nil, &Error{400, errcode.TemplateParams, ierr.Error()}
		}
		if title != "" {
			wfw.Title = title
		}
		wf = convert.DefinitionToRun(wfw)
	} else {
		if title == "" {
			title = "未命名工作流"
		}
		if missing := convert.UnresolvedParamPlaceholders(raw.Nodes); len(missing) > 0 {
			return nil, &Error{400, errcode.MissingParams,
				"还不能运行，缺失参数：" + strings.Join(missing, "、") + "（点红框节点在参数里填）"}
		}
		wf, err = convert.BuildWorkflow(title, raw.Template, raw.Nodes, raw.Edges)
		if err != nil {
			return nil, &Error{400, errcode.InvalidWorkflow, err.Error()}
		}
	}
	if err := s.Sched.Submit(wf); err != nil {
		return nil, &Error{400, errcode.SubmitFailed, err.Error()}
	}
	s.inc("workflows_submitted_total", nil)
	if s.Log != nil {
		s.Log.Info("workflow_submitted", "workflow_id", wf.ID, "nodes", len(wf.Nodes))
	}
	return map[string]any{
		"workflow": apptasks.WorkflowDTO(wf), "id": wf.ID,
		"preview": workflow.HumanPreview(convert.RunToDefinition(wf)),
	}, nil
}

// Cancel cancels one workflow and withdraws its approval cards.
func (s *Service) Cancel(id string) *Error {
	if s.Sched == nil {
		return unavailableErr("调度器")
	}
	if err := s.Sched.CancelWorkflow(id); err != nil {
		return &Error{400, errcode.CancelFailed, err.Error()}
	}
	s.cancelApprovals(id)
	return nil
}

// Text2WorkflowRequest is the text-to-workflow body.
type Text2WorkflowRequest struct {
	Text    string         `json:"text"`
	Slots   map[string]any `json:"slots"`
	Confirm bool           `json:"confirm"`
}

// CheckText2Workflow is the pre-decode template-store gate.
func (s *Service) CheckText2Workflow() *Error {
	if s.Templates == nil {
		return unavailableErr("模板库")
	}
	return nil
}

// Text2Workflow drafts a workflow from text; confirm submits it.
func (s *Service) Text2Workflow(body Text2WorkflowRequest) (map[string]any, *Error) {
	draft, err := workflow.DraftFromText(s.Templates, body.Text, body.Slots)
	if err != nil {
		return nil, &Error{400, errcode.DraftFailed, err.Error()}
	}
	out := map[string]any{
		"template_id": draft.TemplateID, "params": draft.Params,
		"missing": draft.Missing, "preview": draft.Preview,
		"needs_confirmation": true, "alternatives": draft.Alternatives,
	}
	if draft.Workflow != nil {
		out["workflow"] = draft.Workflow
	}
	if body.Confirm {
		if draft.Workflow == nil {
			return nil, &Error{400, errcode.MissingSlots,
				"槽位未填齐，不能运行；先补 missing 参数"}
		}
		if s.Sched == nil {
			return nil, unavailableErr("调度器")
		}
		wf := convert.DefinitionToRun(draft.Workflow)
		wf.ID = convert.NewID("wf_")
		if err := s.Sched.Submit(wf); err != nil {
			return nil, &Error{400, errcode.SubmitFailed, err.Error()}
		}
		out["id"] = wf.ID
		out["workflow"] = apptasks.WorkflowDTO(wf)
		out["needs_confirmation"] = false
	}
	return out, nil
}

// ---------- templates ----------

func templateDTO(t *workflow.Template) map[string]any {
	return map[string]any{
		"id": t.ID, "name": t.Name, "description": t.Description,
		"keywords": t.Keywords, "params": t.Params, "nodes": t.Nodes, "edges": t.Edges,
	}
}

// ListTemplates is the GET /api/templates payload.
func (s *Service) ListTemplates() (map[string]any, *Error) {
	if s.Templates == nil {
		return nil, unavailableErr("模板库")
	}
	out := []any{}
	for _, t := range s.Templates.List() {
		out = append(out, templateDTO(t))
	}
	return map[string]any{"templates": out}, nil
}

// GetTemplate is the GET /api/templates/{id} payload (preview
// with defaults where possible).
func (s *Service) GetTemplate(id string) (map[string]any, *Error) {
	if s.Templates == nil {
		return nil, unavailableErr("模板库")
	}
	t, ok := s.Templates.Get(id)
	if !ok {
		return nil, &Error{404, errcode.NotFound, "模板不存在"}
	}
	dto := templateDTO(t)
	if wfw, err := t.Instantiate("preview", nil); err == nil {
		dto["preview"] = workflow.HumanPreview(wfw)
	}
	return map[string]any{"template": dto}, nil
}

// RunTemplateRequest is the template-run body.
type RunTemplateRequest struct {
	Params map[string]any `json:"params"`
	Title  string         `json:"title"`
}

// CheckRunTemplate is the pre-decode availability + existence
// gate (the handler decoded the body only after these).
func (s *Service) CheckRunTemplate(id string) *Error {
	if s.Templates == nil || s.Sched == nil {
		return unavailableErr("模板库/调度器")
	}
	if _, ok := s.Templates.Get(id); !ok {
		return &Error{404, errcode.NotFound, "模板不存在"}
	}
	return nil
}

// RunTemplate instantiates and submits one template.
func (s *Service) RunTemplate(id string, body RunTemplateRequest) (map[string]any, *Error) {
	t, _ := s.Templates.Get(id)
	wfw, err := t.Instantiate(convert.NewID("wf_"), body.Params)
	if err != nil {
		return nil, &Error{400, errcode.TemplateParams, err.Error()}
	}
	if body.Title != "" {
		wfw.Title = body.Title
	}
	wf := convert.DefinitionToRun(wfw)
	if err := s.Sched.Submit(wf); err != nil {
		return nil, &Error{400, errcode.SubmitFailed, err.Error()}
	}
	return map[string]any{
		"workflow": apptasks.WorkflowDTO(wf), "id": wf.ID,
		"preview": workflow.HumanPreview(wfw),
	}, nil
}

// ---------- agent-ui server-side actions ----------

// RecentWorkflows is the agent-ui state recent list (empty when
// the store is unwired or the read fails, as before).
func (s *Service) RecentWorkflows() []map[string]any {
	if s.Store != nil {
		if wfs, err := s.Store.ListWorkflows(10); err == nil {
			recent := make([]map[string]any, 0, len(wfs))
			for _, wf := range wfs {
				recent = append(recent, map[string]any{
					"id": wf.ID, "title": wf.Title, "status": string(wf.Status),
					"node_count": len(wf.Nodes),
				})
			}
			return recent
		}
	}
	return nil
}

// LoadWorkflow resolves one workflow for agent-ui load/run:
// returns its id, title and DTO.
func (s *Service) LoadWorkflow(id string) (wfID, title string, dto map[string]any, aerr *Error) {
	if s.Store == nil {
		return "", "", nil, unavailableErr("存储")
	}
	wf, err := s.Store.GetWorkflow(id)
	if err != nil || wf == nil {
		return "", "", nil, &Error{404, errcode.NotFound, "工作流不存在"}
	}
	return wf.ID, wf.Title, apptasks.WorkflowDTO(wf), nil
}

// LoadTemplatePreview instantiates a template with defaults for
// agent-ui load_template.
func (s *Service) LoadTemplatePreview(id string) (tplID, name string, dto map[string]any, preview string, aerr *Error) {
	if s.Templates == nil {
		return "", "", nil, "", unavailableErr("模板库")
	}
	tpl, ok := s.Templates.Get(id)
	if !ok {
		return "", "", nil, "", &Error{404, errcode.NotFound, "模板不存在"}
	}
	wfw, err := tpl.Instantiate("preview", nil)
	if err != nil {
		return "", "", nil, "", &Error{400, errcode.TemplateParams,
			"模板需参数才能载入，请改用 POST /api/templates/{id}/run 或先补参：" + err.Error()}
	}
	return tpl.ID, tpl.Name, apptasks.WorkflowDTO(convert.DefinitionToRun(wfw)),
		workflow.HumanPreview(wfw), nil
}

// CheckRunNodes is the agent-ui run_workflow scheduler gate.
func (s *Service) CheckRunNodes() *Error {
	if s.Sched == nil {
		return unavailableErr("调度器")
	}
	return nil
}

// RunNodes builds and submits a workflow from raw nodes/edges
// (agent-ui run_workflow tail). Returns the new workflow id and
// its DTO.
func (s *Service) RunNodes(title string, nodes []json.RawMessage, edges []convert.Edge) (string, map[string]any, *Error) {
	if missing := convert.UnresolvedParamPlaceholders(nodes); len(missing) > 0 {
		return "", nil, &Error{400, errcode.MissingParams,
			"还不能运行，缺失参数：" + strings.Join(missing, "、") + "（先 load_recipe 载入画布填参，或用模板 run 接口带 params）"}
	}
	wf, err := convert.BuildWorkflow(title, "", nodes, edges)
	if err != nil {
		return "", nil, &Error{400, errcode.InvalidWorkflow, err.Error()}
	}
	if err := s.Sched.Submit(wf); err != nil {
		return "", nil, &Error{400, errcode.SubmitFailed, err.Error()}
	}
	s.inc("workflows_submitted_total", nil)
	return wf.ID, apptasks.WorkflowDTO(wf), nil
}

// CancelForAgentUI cancels without withdrawing approval cards
// (the agent-ui cancel path never did).
func (s *Service) CancelForAgentUI(id string) *Error {
	if s.Sched == nil {
		return unavailableErr("调度器")
	}
	if err := s.Sched.CancelWorkflow(id); err != nil {
		return &Error{400, errcode.CancelFailed, err.Error()}
	}
	return nil
}

// Summaries is the diagnostics workflow summary list (nil when
// the store is unwired or the read fails, as before).
func (s *Service) Summaries() []any {
	if s.Store == nil {
		return nil
	}
	wfs, err := s.Store.ListWorkflows(50)
	if err != nil {
		return nil
	}
	summaries := make([]any, 0, len(wfs))
	for _, wf := range wfs {
		summaries = append(summaries, map[string]any{
			"id": wf.ID, "title": wf.Title, "status": string(wf.Status),
			"nodes":      len(wf.Nodes),
			"created_at": wf.CreatedAt.Format(time.RFC3339),
			"updated_at": wf.UpdatedAt.Format(time.RFC3339),
		})
	}
	return summaries
}

// HasStore reports whether the workflow store is wired (canvas
// workflow-nodes gate).
func (s *Service) HasStore() bool { return s.Store != nil }
