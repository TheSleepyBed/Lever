package api

// Agent UI control (给 agent 的图形界面操控接口): a structured,
// whitelist-only command channel so a model can drive the Lever
// web UI without pixel coordinates or arbitrary JS:
//
//   GET  /api/agent-ui           capability manifest (views/actions)
//   GET  /api/agent-ui/state     structured UI + server snapshot
//   POST /api/agent-ui/commands  {action, ...params, wait_ms?}
//   POST /api/agent-ui/report    browser bridge presence/ack/snapshot
//
// Commands are published on the existing SSE bus (/api/events,
// type "ui_command"); the frontend bridge (frontend-src/src/
// agentUi.js) executes them in the open page and reports back.
// Server-side actions (run/cancel a workflow) go through the same
// validation + scheduler policy/approval gates as the UI buttons —
// this channel grants no new privilege: every route requires the
// normal session auth, load_* never runs anything, and there is
// deliberately no eval / arbitrary-click / arbitrary-selector
// action. "Screenshot" here is a structured snapshot (view, title,
// visible headings/buttons, canvas node count, viewport) reported
// by the bridge, not a pixel image; see docs/agent-ui-api.md.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"lever/internal/obs"
	"lever/internal/workflow"
)

// agentUIViews mirrors App.vue NAV order (bridge clicks by index,
// so order matters; keep in sync when adding a page).
var agentUIViews = []string{
	"chat", "canvas", "tasks", "approvals", "memory", "knowledge",
	"diag", "settings", "skills", "browser", "env", "system",
}

var agentUIActions = map[string]string{
	"open_view":       "打开页面 {view}",
	"load_recipe":     "把配方库配方载入画布（不运行）{recipe_id}",
	"load_workflow":   "把已有工作流载入画布查看（不运行）{workflow_id}",
	"load_template":   "把模板载入画布预览（不运行）{template_id}",
	"run_workflow":    "运行：{recipe_id} 或 {workflow_id}(重跑其节点) 或 {title,nodes,edges}；经调度器策略/审批门",
	"run_current":     "运行画布上当前工作流（等同点运行按钮，需有打开的页面）",
	"cancel_workflow": "取消工作流 {workflow_id}",
	"select_node":     "在画布选中节点 {node_id}",
	"load_canvas":     "按服务端画布草稿重绘画布（GET /api/canvas）",
	"toast":           "在页面弹一条提示 {message}",
	"refresh":         "让页面重新拉取数据",
	"snapshot":        "让页面回报结构化界面快照（截图状态），结果在 state.ui.snapshot",
}

type agentUICommand struct {
	ID        string         `json:"id"`
	Action    string         `json:"action"`
	Params    map[string]any `json:"params,omitempty"`
	Status    string         `json:"status"` // dispatched | acknowledged | failed | no_client
	Detail    string         `json:"detail,omitempty"`
	Result    map[string]any `json:"result,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
	AckAt     *time.Time     `json:"ack_at,omitempty"`
}

type agentUIClient struct {
	ID       string         `json:"client_id"`
	LastSeen time.Time      `json:"last_seen"`
	View     string         `json:"view,omitempty"`
	Snapshot map[string]any `json:"snapshot,omitempty"`
}

// agentUIState is process-wide (one daemon owns the UI). Guarded by
// agentUIMu; command history and client table are capped.
var (
	agentUIMu       sync.Mutex
	agentUICommands []*agentUICommand
	agentUIClients  = map[string]*agentUIClient{}
	agentUIDesired  = map[string]any{} // last load/open intent, for late-joining pages
)

const (
	agentUIMaxCommands   = 50
	agentUIMaxClients    = 16
	agentUIClientFreshIn = 30 * time.Second
)

func agentUIConnectedClients() int {
	cutoff := time.Now().Add(-agentUIClientFreshIn)
	n := 0
	for _, c := range agentUIClients {
		if c.LastSeen.After(cutoff) {
			n++
		}
	}
	return n
}

func (s *Server) registerAgentUIRoutes(mux *http.ServeMux) {
	auth := s.requireAuth
	mux.HandleFunc("POST /api/workflows/import-recipe-zip", auth(s.handleImportRecipeZipPreview))
	mux.HandleFunc("POST /api/recipes/import-zip", auth(s.handleImportRecipeZipSave))
	mux.HandleFunc("GET /api/agent-ui", auth(s.handleAgentUIManifest))
	mux.HandleFunc("GET /api/agent-ui/state", auth(s.handleAgentUIState))
	mux.HandleFunc("POST /api/agent-ui/commands", auth(s.handleAgentUICommand))
	mux.HandleFunc("POST /api/agent-ui/report", auth(s.handleAgentUIReport))
}

func (s *Server) handleAgentUIManifest(w http.ResponseWriter, r *http.Request) {
	actions := make([]map[string]any, 0, len(agentUIActions))
	for name, desc := range agentUIActions {
		actions = append(actions, map[string]any{"action": name, "description": desc})
	}
	sort.Slice(actions, func(i, j int) bool {
		return fmt.Sprint(actions[i]["action"]) < fmt.Sprint(actions[j]["action"])
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "views": agentUIViews, "actions": actions,
		"endpoints": map[string]string{
			"manifest":    "GET /api/agent-ui",
			"state":       "GET /api/agent-ui/state",
			"command":     "POST /api/agent-ui/commands {action, ...params, wait_ms}",
			"zip_preview": "POST /api/workflows/import-recipe-zip (multipart file | application/zip | {zip_base64})",
			"zip_save":    "POST /api/recipes/import-zip (同上 + select:[path], names:{path:name})",
		},
		"safety": []string{
			"全部接口需登录会话；无 eval/任意点击/任意选择器动作",
			"load_* 只载入画布不运行；run_* 经与界面按钮相同的校验与审批门",
			"snapshot 是结构化界面状态（非像素截图）",
			"无打开的页面时 open/load/run_current 返回 no_client，意图记在 state.ui.desired，页面打开后由桥接执行最近一次 load/open",
		},
		"docs": "docs/agent-ui-api.md",
	})
}

// agentUISnapshotLocked builds the state payload; caller holds mu
// for the UI part, server facts are gathered outside where noted.
func (s *Server) handleAgentUIState(w http.ResponseWriter, r *http.Request) {
	agentUIMu.Lock()
	clients := make([]map[string]any, 0, len(agentUIClients))
	var latestSnapshot map[string]any
	var latestAt time.Time
	for _, c := range agentUIClients {
		clients = append(clients, map[string]any{
			"client_id": c.ID, "view": c.View,
			"last_seen": c.LastSeen.UTC().Format(time.RFC3339),
			"connected": time.Since(c.LastSeen) < agentUIClientFreshIn,
		})
		if c.Snapshot != nil && c.LastSeen.After(latestAt) {
			latestAt, latestSnapshot = c.LastSeen, c.Snapshot
		}
	}
	commands := make([]*agentUICommand, 0, len(agentUICommands))
	commands = append(commands, agentUICommands...)
	desired := map[string]any{}
	for k, v := range agentUIDesired {
		desired[k] = v
	}
	connected := agentUIConnectedClients()
	agentUIMu.Unlock()

	server := map[string]any{
		"queue_depth":       s.queueDepth(),
		"pending_approvals": len(s.pendingApprovals()),
	}
	recipesMu.Lock()
	if recipes, err := loadRecipes(s.dataDir); err == nil {
		server["recipe_count"] = len(recipes)
	}
	recipesMu.Unlock()
	if s.store != nil {
		if wfs, err := s.store.ListWorkflows(10); err == nil {
			recent := make([]map[string]any, 0, len(wfs))
			for _, wf := range wfs {
				recent = append(recent, map[string]any{
					"id": wf.ID, "title": wf.Title, "status": string(wf.Status),
					"node_count": len(wf.Nodes),
				})
			}
			server["recent_workflows"] = recent
		}
	}
	if server["recent_workflows"] == nil {
		server["recent_workflows"] = []any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"ui": map[string]any{
			"connected_clients": connected,
			"clients":           clients,
			"desired":           desired,
			"snapshot":          latestSnapshot,
			"recent_commands":   commands,
		},
		"server": server,
	})
}

type agentUICommandRequest struct {
	Action string `json:"action"`
	View   string `json:"view"`

	RecipeID   string `json:"recipe_id"`
	WorkflowID string `json:"workflow_id"`
	TemplateID string `json:"template_id"`
	NodeID     string `json:"node_id"`
	Message    string `json:"message"`
	Title      string `json:"title"`

	Nodes []json.RawMessage `json:"nodes"`
	Edges []struct {
		From         string `json:"from"`
		To           string `json:"to"`
		Branch       string `json:"branch"`
		SourcePort   string `json:"source_port"`
		SourceHandle string `json:"sourceHandle"`
	} `json:"edges"`

	WaitMs int `json:"wait_ms"`
}

// dispatchAgentUICommand records + publishes one UI command and
// optionally waits for the bridge ack.
func (s *Server) dispatchAgentUICommand(action string, params map[string]any, result map[string]any, waitMs int) *agentUICommand {
	cmd := &agentUICommand{
		ID: newID("uic_"), Action: action, Params: params,
		Status: "dispatched", Result: result, CreatedAt: time.Now().UTC(),
	}
	agentUIMu.Lock()
	if agentUIConnectedClients() == 0 {
		cmd.Status = "no_client"
		cmd.Detail = "当前没有打开的 Lever 页面；意图已记录，页面打开后执行最近一次 open/load（run_current/toast 不补执行）"
	}
	agentUICommands = append(agentUICommands, cmd)
	if len(agentUICommands) > agentUIMaxCommands {
		agentUICommands = agentUICommands[len(agentUICommands)-agentUIMaxCommands:]
	}
	// Remember replayable intent for a page that opens later.
	switch action {
	case "open_view", "load_recipe", "load_workflow", "load_template", "load_canvas":
		agentUIDesired = map[string]any{
			"action": action, "params": params, "command_id": cmd.ID,
			"at": cmd.CreatedAt.Format(time.RFC3339),
		}
	}
	agentUIMu.Unlock()

	if s.bus != nil {
		s.bus.Publish(obs.Event{
			Type: "ui_command", At: time.Now(),
			Data: map[string]any{"command": map[string]any{
				"id": cmd.ID, "action": action, "params": params,
			}},
		})
	}
	if waitMs > 0 {
		if waitMs > 10000 {
			waitMs = 10000
		}
		deadline := time.Now().Add(time.Duration(waitMs) * time.Millisecond)
		for time.Now().Before(deadline) {
			agentUIMu.Lock()
			done := cmd.Status == "acknowledged" || cmd.Status == "failed"
			agentUIMu.Unlock()
			if done {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	// Return a copy so JSON encoding cannot race a late ack.
	agentUIMu.Lock()
	defer agentUIMu.Unlock()
	cp := *cmd
	return &cp
}

func (s *Server) handleAgentUICommand(w http.ResponseWriter, r *http.Request) {
	var req agentUICommandRequest
	if !decodeBody(w, r, &req) {
		return
	}
	action := strings.TrimSpace(req.Action)
	if _, known := agentUIActions[action]; !known {
		writeErr(w, http.StatusBadRequest, "agent_ui_unknown_action",
			"未知 action "+action+"；可用动作见 GET /api/agent-ui（无 eval/任意点击）")
		return
	}
	params := map[string]any{}
	result := map[string]any{}

	switch action {
	case "open_view":
		valid := false
		for _, v := range agentUIViews {
			if v == req.View {
				valid = true
			}
		}
		if !valid {
			writeErr(w, http.StatusBadRequest, "agent_ui_bad_view",
				"view 须为 "+strings.Join(agentUIViews, "|"))
			return
		}
		params["view"] = req.View

	case "load_recipe":
		recipesMu.Lock()
		recipes, err := loadRecipes(s.dataDir)
		recipesMu.Unlock()
		if err != nil {
			writeRecipeStoreErr(w, err)
			return
		}
		_, entry := findRecipe(recipes, req.RecipeID)
		if entry == nil {
			writeRecipeNotFound(w)
			return
		}
		params["recipe_id"] = entry.ID
		params["name"] = entry.Name
		params["preview"] = entry.Preview
		result["recipe"] = entry.meta()

	case "load_workflow":
		if s.store == nil {
			unavailable(w, "存储")
			return
		}
		wf, err := s.store.GetWorkflow(req.WorkflowID)
		if err != nil || wf == nil {
			writeErr(w, http.StatusNotFound, "not_found", "工作流不存在")
			return
		}
		dto := workflowDTO(wf)
		params["workflow_id"] = wf.ID
		params["name"] = wf.Title
		params["nodes"] = dto["nodes"]
		params["edges"] = dto["edges"]
		result["workflow_id"] = wf.ID

	case "load_template":
		d := s.dep()
		if d.Templates == nil {
			unavailable(w, "模板库")
			return
		}
		tpl, ok := d.Templates.Get(req.TemplateID)
		if !ok {
			writeErr(w, http.StatusNotFound, "not_found", "模板不存在")
			return
		}
		wfw, err := tpl.Instantiate("preview", nil)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "template_params",
				"模板需参数才能载入，请改用 POST /api/templates/{id}/run 或先补参："+err.Error())
			return
		}
		dto := workflowDTO(workflowToState(wfw))
		params["template_id"] = tpl.ID
		params["name"] = tpl.Name
		params["nodes"] = dto["nodes"]
		params["edges"] = dto["edges"]
		result["template_id"] = tpl.ID
		result["preview"] = workflow.HumanPreview(wfw)

	case "run_workflow":
		if req.RecipeID == "" && req.WorkflowID == "" && len(req.Nodes) == 0 {
			writeErr(w, http.StatusBadRequest, "agent_ui_no_workflow",
				"run_workflow 需 recipe_id / workflow_id / nodes 之一（画布当前内容用 run_current）")
			return
		}
		if s.sched == nil {
			unavailable(w, "调度器")
			return
		}
		title := req.Title
		nodes, edges := req.Nodes, req.Edges
		if req.RecipeID != "" {
			recipesMu.Lock()
			recipes, err := loadRecipes(s.dataDir)
			recipesMu.Unlock()
			if err != nil {
				writeRecipeStoreErr(w, err)
				return
			}
			_, entry := findRecipe(recipes, req.RecipeID)
			if entry == nil {
				writeRecipeNotFound(w)
				return
			}
			if title == "" {
				title = entry.Name
			}
			nodes, edges = previewToRunInput(entry.Preview)
			params["recipe_id"] = entry.ID
			params["name"] = entry.Name
			params["preview"] = entry.Preview
		} else if req.WorkflowID != "" {
			if s.store == nil {
				unavailable(w, "存储")
				return
			}
			wf, err := s.store.GetWorkflow(req.WorkflowID)
			if err != nil || wf == nil {
				writeErr(w, http.StatusNotFound, "not_found", "工作流不存在")
				return
			}
			if title == "" {
				title = wf.Title
			}
			dto := workflowDTO(wf)
			rawNodes, _ := json.Marshal(dto["nodes"])
			_ = json.Unmarshal(rawNodes, &nodes)
			rawEdges, _ := json.Marshal(dto["edges"])
			_ = json.Unmarshal(rawEdges, &edges)
			params["workflow_id"] = wf.ID
			params["name"] = wf.Title
			params["nodes"] = dto["nodes"]
			params["edges"] = dto["edges"]
		}
		if len(nodes) == 0 {
			writeErr(w, http.StatusBadRequest, "agent_ui_no_workflow",
				"run_workflow 需 recipe_id / workflow_id / nodes 之一（画布当前内容用 run_current）")
			return
		}
		if title == "" {
			title = "未命名工作流"
		}
		if missing := unresolvedParamPlaceholders(nodes); len(missing) > 0 {
			writeErr(w, http.StatusBadRequest, "missing_params",
				"还不能运行，缺失参数："+strings.Join(missing, "、")+"（先 load_recipe 载入画布填参，或用模板 run 接口带 params）")
			return
		}
		wf, err := buildWorkflow(title, "", nodes, edges)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid_workflow", err.Error())
			return
		}
		if err := s.sched.Submit(wf); err != nil {
			writeErr(w, http.StatusBadRequest, "submit_failed", err.Error())
			return
		}
		s.inc("workflows_submitted_total", nil)
		result["workflow_id"] = wf.ID
		result["workflow"] = workflowDTO(wf)
		params["view"] = "canvas"
		params["workflow_id"] = wf.ID
		// The page shows the canvas; execution already submitted
		// server-side, so this is display-only (bridge must not
		// re-run it).
		action = "open_view"

	case "cancel_workflow":
		if s.sched == nil {
			unavailable(w, "调度器")
			return
		}
		if err := s.sched.CancelWorkflow(req.WorkflowID); err != nil {
			writeErr(w, http.StatusBadRequest, "cancel_failed", err.Error())
			return
		}
		result["workflow_id"] = req.WorkflowID
		params["workflow_id"] = req.WorkflowID
		action = "refresh"

	case "select_node":
		if strings.TrimSpace(req.NodeID) == "" {
			writeErr(w, http.StatusBadRequest, "agent_ui_bad_params", "node_id 不能为空")
			return
		}
		params["node_id"] = req.NodeID

	case "toast":
		msg := strings.TrimSpace(req.Message)
		if msg == "" {
			writeErr(w, http.StatusBadRequest, "agent_ui_bad_params", "message 不能为空")
			return
		}
		if r := []rune(msg); len(r) > 200 {
			msg = string(r[:200]) + "…"
		}
		params["message"] = msg
	}

	cmd := s.dispatchAgentUICommand(action, params, result, req.WaitMs)
	s.inc("agent_ui_commands_total", map[string]string{"action": action})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "command": cmd,
		"hint": "status=acknowledged 表示页面已执行；no_client/dispatched 时轮询 GET /api/agent-ui/state",
	})
}

// previewToRunInput converts a stored recipe preview into the
// nodes/edges shape buildWorkflow accepts (same as canvas run).
func previewToRunInput(p *recipePreview) ([]json.RawMessage, []struct {
	From         string `json:"from"`
	To           string `json:"to"`
	Branch       string `json:"branch"`
	SourcePort   string `json:"source_port"`
	SourceHandle string `json:"sourceHandle"`
}) {
	nodes := make([]json.RawMessage, 0, len(p.Nodes))
	for _, n := range p.Nodes {
		raw, _ := json.Marshal(n)
		nodes = append(nodes, raw)
	}
	var edges []struct {
		From         string `json:"from"`
		To           string `json:"to"`
		Branch       string `json:"branch"`
		SourcePort   string `json:"source_port"`
		SourceHandle string `json:"sourceHandle"`
	}
	raw, _ := json.Marshal(p.Edges)
	_ = json.Unmarshal(raw, &edges)
	return nodes, edges
}

type agentUIReport struct {
	Hello     bool           `json:"hello"` // first report after page load: return desired intent
	ClientID  string         `json:"client_id"`
	CommandID string         `json:"command_id"`
	OK        *bool          `json:"ok"`
	Detail    string         `json:"detail"`
	View      string         `json:"view"`
	Snapshot  map[string]any `json:"snapshot"`
}

// capSnapshot bounds bridge-reported state: known scalar/list
// fields only, strings and lists truncated. Anything else the page
// sends is dropped, never stored or echoed.
func capSnapshot(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := map[string]any{}
	for _, k := range []string{"view", "title", "url_path", "theme", "workflow_name", "selected_node"} {
		if v, ok := in[k].(string); ok {
			if r := []rune(v); len(r) > 200 {
				v = string(r[:200])
			}
			out[k] = v
		}
	}
	for _, k := range []string{"node_count", "edge_count", "viewport_w", "viewport_h", "approval_count", "task_count"} {
		if v, ok := in[k].(float64); ok {
			out[k] = int(v)
		}
	}
	for _, k := range []string{"headings", "buttons", "nav"} {
		if list, ok := in[k].([]any); ok {
			items := []string{}
			for _, v := range list {
				if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
					if r := []rune(s); len(r) > 80 {
						s = string(r[:80])
					}
					items = append(items, s)
				}
				if len(items) >= 40 {
					break
				}
			}
			out[k] = items
		}
	}
	out["reported_at"] = time.Now().UTC().Format(time.RFC3339)
	return out
}

// POST /api/agent-ui/report — bridge presence heartbeat, command
// ack, and structured snapshot. Authenticated like everything else.
func (s *Server) handleAgentUIReport(w http.ResponseWriter, r *http.Request) {
	var req agentUIReport
	if !decodeBody(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.ClientID) == "" || len(req.ClientID) > 80 {
		writeErr(w, http.StatusBadRequest, "agent_ui_bad_client", "client_id 必填且不超过 80 字")
		return
	}
	agentUIMu.Lock()
	defer agentUIMu.Unlock()
	client, known := agentUIClients[req.ClientID]
	if !known {
		if len(agentUIClients) >= agentUIMaxClients {
			// Evict the stalest client rather than growing forever.
			var staleID string
			var staleAt time.Time
			for id, c := range agentUIClients {
				if staleID == "" || c.LastSeen.Before(staleAt) {
					staleID, staleAt = id, c.LastSeen
				}
			}
			delete(agentUIClients, staleID)
		}
		client = &agentUIClient{ID: req.ClientID}
		agentUIClients[req.ClientID] = client
	}
	client.LastSeen = time.Now()
	if req.View != "" {
		client.View = req.View
	}
	if snap := capSnapshot(req.Snapshot); snap != nil {
		client.Snapshot = snap
		if v, ok := snap["view"].(string); ok && v != "" {
			client.View = v
		}
	}
	if req.CommandID != "" {
		for _, cmd := range agentUICommands {
			if cmd.ID == req.CommandID {
				now := time.Now().UTC()
				cmd.AckAt = &now
				if req.OK != nil && !*req.OK {
					cmd.Status = "failed"
				} else {
					cmd.Status = "acknowledged"
				}
				if d := strings.TrimSpace(req.Detail); d != "" {
					if r := []rune(d); len(r) > 300 {
						d = string(r[:300])
					}
					cmd.Detail = d
				}
				break
			}
		}
	}
	out := map[string]any{"ok": true}
	if req.Hello {
		out["desired"] = agentUIDesired
	}
	writeJSON(w, http.StatusOK, out)
}
