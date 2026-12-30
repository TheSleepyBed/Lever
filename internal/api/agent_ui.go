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
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"lever/internal/app/convert"
	"lever/internal/app/recipes"
	"lever/internal/infrastructure/errcode"
	"lever/internal/observability/obs"
)

// agentUIViews mirrors App.vue NAV order (bridge clicks by index,
// so order matters; keep in sync when adding a page).
var agentUIViews = []string{
	"chat", "canvas", "tasks", "approvals", "memory", "knowledge",
	"diag", "settings", "skills", "browser", "env", "system",
}

var agentUIActions = map[string]string{
	"open_view":       "Open page {view}",
	"load_recipe":     "Load a recipe-library recipe onto the canvas (does not run it) {recipe_id}",
	"load_workflow":   "Load an existing workflow onto the canvas to view (does not run it) {workflow_id}",
	"load_template":   "Load a template onto the canvas to preview (does not run it) {template_id}",
	"run_workflow":    "Run: {recipe_id} or {workflow_id} (re-runs its nodes) or {title,nodes,edges}; goes through the scheduler policy/approval gate",
	"run_current":     "Run the workflow currently on the canvas (same as clicking Run; needs an open page)",
	"cancel_workflow": "Cancel workflow {workflow_id}",
	"select_node":     "Select node {node_id} on the canvas",
	"load_canvas":     "Redraw the canvas from the server-side canvas draft (GET /api/canvas)",
	"toast":           "Show a toast on the page {message}",
	"refresh":         "Make the page re-fetch its data",
	"snapshot":        "Make the page report a structured UI snapshot (screenshot state); the result is in state.ui.snapshot",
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
			"zip_save":    "POST /api/recipes/import-zip (as above + select:[path], names:{path:name})",
		},
		"safety": []string{
			"All endpoints need a login session; no eval / arbitrary-click / arbitrary-selector actions",
			"load_* only loads onto the canvas and does not run; run_* goes through the same validation and approval gate as the UI buttons",
			"snapshot is structured UI state (not a pixel screenshot)",
			"With no open page, open/load/run_current return no_client and the intent is recorded in state.ui.desired; once a page opens, the bridge executes the most recent load/open",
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
	if n, err := s.recipesSvc().Count(); err == nil {
		server["recipe_count"] = n
	}
	if recent := s.workflowsSvc().RecentWorkflows(); recent != nil {
		server["recent_workflows"] = recent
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
	Edges []recipes.RunEdge `json:"edges"`

	WaitMs int `json:"wait_ms"`
}

// dispatchAgentUICommand records + publishes one UI command and
// optionally waits for the bridge ack.
func (s *Server) dispatchAgentUICommand(action string, params map[string]any, result map[string]any, waitMs int) *agentUICommand {
	cmd := &agentUICommand{
		ID: convert.NewID("uic_"), Action: action, Params: params,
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
		writeErr(w, http.StatusBadRequest, errcode.AgentUIUnknownAction,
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
			writeErr(w, http.StatusBadRequest, errcode.AgentUIBadView,
				"view 须为 "+strings.Join(agentUIViews, "|"))
			return
		}
		params["view"] = req.View

	case "load_recipe":
		entry, err := s.recipesSvc().Lookup(req.RecipeID)
		if err != nil {
			if errors.Is(err, recipes.ErrNotFound) {
				writeErr(w, http.StatusNotFound, errcode.NotFound, "配方不存在")
			} else {
				writeErr(w, http.StatusInternalServerError, errcode.RecipeStoreError, err.Error())
			}
			return
		}
		params["recipe_id"] = entry.ID
		params["name"] = entry.Name
		params["preview"] = entry.Preview
		result["recipe"] = entry.Meta()

	case "load_workflow":
		wfID, title, dto, aerr := s.workflowsSvc().LoadWorkflow(req.WorkflowID)
		if aerr != nil {
			writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
			return
		}
		params["workflow_id"] = wfID
		params["name"] = title
		params["nodes"] = dto["nodes"]
		params["edges"] = dto["edges"]
		result["workflow_id"] = wfID

	case "load_template":
		tplID, name, dto, preview, aerr := s.workflowsSvc().LoadTemplatePreview(req.TemplateID)
		if aerr != nil {
			writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
			return
		}
		params["template_id"] = tplID
		params["name"] = name
		params["nodes"] = dto["nodes"]
		params["edges"] = dto["edges"]
		result["template_id"] = tplID
		result["preview"] = preview

	case "run_workflow":
		if req.RecipeID == "" && req.WorkflowID == "" && len(req.Nodes) == 0 {
			writeErr(w, http.StatusBadRequest, errcode.AgentUINoWorkflow,
				"run_workflow 需 recipe_id / workflow_id / nodes 之一（画布当前内容用 run_current）")
			return
		}
		if aerr := s.workflowsSvc().CheckRunNodes(); aerr != nil {
			writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
			return
		}
		title := req.Title
		nodes, edges := req.Nodes, req.Edges
		if req.RecipeID != "" {
			entry, err := s.recipesSvc().Lookup(req.RecipeID)
			if err != nil {
				if errors.Is(err, recipes.ErrNotFound) {
					writeErr(w, http.StatusNotFound, errcode.NotFound, "配方不存在")
				} else {
					writeErr(w, http.StatusInternalServerError, errcode.RecipeStoreError, err.Error())
				}
				return
			}
			if title == "" {
				title = entry.Name
			}
			nodes, edges = entry.Preview.RunInput()
			params["recipe_id"] = entry.ID
			params["name"] = entry.Name
			params["preview"] = entry.Preview
		} else if req.WorkflowID != "" {
			wfID, wfTitle, dto, aerr := s.workflowsSvc().LoadWorkflow(req.WorkflowID)
			if aerr != nil {
				writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
				return
			}
			if title == "" {
				title = wfTitle
			}
			rawNodes, _ := json.Marshal(dto["nodes"])
			_ = json.Unmarshal(rawNodes, &nodes)
			rawEdges, _ := json.Marshal(dto["edges"])
			_ = json.Unmarshal(rawEdges, &edges)
			params["workflow_id"] = wfID
			params["name"] = wfTitle
			params["nodes"] = dto["nodes"]
			params["edges"] = dto["edges"]
		}
		if len(nodes) == 0 {
			writeErr(w, http.StatusBadRequest, errcode.AgentUINoWorkflow,
				"run_workflow 需 recipe_id / workflow_id / nodes 之一（画布当前内容用 run_current）")
			return
		}
		if title == "" {
			title = "未命名工作流"
		}
		wfID, wfDTO, aerr := s.workflowsSvc().RunNodes(title, nodes, edges)
		if aerr != nil {
			writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
			return
		}
		result["workflow_id"] = wfID
		result["workflow"] = wfDTO
		params["view"] = "canvas"
		params["workflow_id"] = wfID
		// The page shows the canvas; execution already submitted
		// server-side, so this is display-only (bridge must not
		// re-run it).
		action = "open_view"

	case "cancel_workflow":
		if aerr := s.workflowsSvc().CancelForAgentUI(req.WorkflowID); aerr != nil {
			writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
			return
		}
		result["workflow_id"] = req.WorkflowID
		params["workflow_id"] = req.WorkflowID
		action = "refresh"

	case "select_node":
		if strings.TrimSpace(req.NodeID) == "" {
			writeErr(w, http.StatusBadRequest, errcode.AgentUIBadParams, "node_id 不能为空")
			return
		}
		params["node_id"] = req.NodeID

	case "toast":
		msg := strings.TrimSpace(req.Message)
		if msg == "" {
			writeErr(w, http.StatusBadRequest, errcode.AgentUIBadParams, "message 不能为空")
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
		writeErr(w, http.StatusBadRequest, errcode.AgentUIBadClient, "client_id 必填且不超过 80 字")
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
				// An acknowledged intent is done: clear the
				// replayable desired slot, or every later page
				// (new tab = new sessionStorage) re-executes it
				// and yanks the user back to that view forever.
				if cmd.Status == "acknowledged" &&
					agentUIDesired["command_id"] == cmd.ID {
					agentUIDesired = map[string]any{}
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
