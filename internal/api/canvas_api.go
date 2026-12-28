package api

// Canvas API (v0.25): the small-model-friendly way to see and edit
// the workflow canvas. Before this, canvas nodes lived only in the
// browser, so an agent could load/run but never read what is on the
// canvas, patch one node's data, or ask "what is missing / broken".
//
// The server keeps one canvas draft (dataDir/canvas.json). The web
// UI syncs its canvas here (debounced PUT, source="ui"); API edits
// dispatch a ui_command so an open page redraws. Every response
// carries problems[] with a fix hint, so a small model can repair
// the canvas in a loop: GET -> fix -> PATCH -> GET problems -> run.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"lever/internal/policy"
	"lever/internal/workflow"
)

const canvasFileName = "canvas.json"

var canvasMu sync.Mutex

type canvasDraft struct {
	Name      string           `json:"name"`
	Nodes     []map[string]any `json:"nodes"`
	Edges     []map[string]any `json:"edges"`
	Params    []map[string]any `json:"params,omitempty"`
	Rev       int64            `json:"rev"`
	Source    string           `json:"source,omitempty"` // ui | api
	UpdatedAt time.Time        `json:"updated_at"`
}

func loadCanvas(dataDir string) (*canvasDraft, error) {
	raw, err := os.ReadFile(filepath.Join(dataDir, canvasFileName))
	if os.IsNotExist(err) {
		return &canvasDraft{Name: "未命名工作流", Nodes: []map[string]any{}, Edges: []map[string]any{}}, nil
	}
	if err != nil {
		return nil, err
	}
	var d canvasDraft
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, fmt.Errorf("画布草稿文件损坏：%v", err)
	}
	if d.Nodes == nil {
		d.Nodes = []map[string]any{}
	}
	if d.Edges == nil {
		d.Edges = []map[string]any{}
	}
	return &d, nil
}

func saveCanvas(dataDir string, d *canvasDraft) error {
	d.Rev++
	d.UpdatedAt = time.Now().UTC()
	raw, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dataDir, canvasFileName+".tmp")
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dataDir, canvasFileName))
}

// canvasProblems is the deterministic repair list. Each problem:
// {code, node_id?, field?, severity, message, fix} — fix is a
// copy-pasteable hint. severity "error" blocks running;
// "warning" is shown but does not block.
func canvasProblems(d *canvasDraft) []map[string]any {
	return canvasProblemsInWorkspace(d, "")
}

// canvasProblems is the Server-bound form: parameter values are
// also checked against the real workspace (input paths must
// exist), so a bad path is reported at fill-in time, not when
// the node fails in the task centre.
func (s *Server) canvasProblems(d *canvasDraft) []map[string]any {
	return canvasProblemsInWorkspace(d, s.dep().Workspace)
}

func canvasProblemsInWorkspace(d *canvasDraft, workspace string) []map[string]any {
	problems := []map[string]any{}
	add := func(code, nodeID, msg, fix string) {
		p := map[string]any{"code": code, "severity": "error", "message": msg, "fix": fix}
		if nodeID != "" {
			p["node_id"] = nodeID
		}
		problems = append(problems, p)
	}
	if len(d.Nodes) == 0 {
		add("empty_canvas", "", "画布上没有节点",
			`POST /api/canvas/nodes {"type":"start"} 或 PUT /api/canvas 整体载入`)
		return problems
	}
	paramValues := map[string]any{}
	for _, p := range d.Params {
		if name, _ := p["name"].(string); name != "" {
			if v, ok := p["value"]; ok && v != nil && fmt.Sprint(v) != "" {
				paramValues[name] = v
			} else if dv, ok := p["default"]; ok && dv != nil && fmt.Sprint(dv) != "" {
				paramValues[name] = dv
			}
		}
	}
	ids := map[string]bool{}
	for _, n := range d.Nodes {
		id, _ := n["id"].(string)
		typ, _ := n["type"].(string)
		if id == "" {
			add("node_missing_id", "", "有节点没有 id", "PATCH 时带 id，或删掉重加")
			continue
		}
		if ids[id] {
			add("duplicate_node_id", id, "节点 id 重复："+id, "改其中一个 id")
		}
		ids[id] = true
		if !workflow.NodeType(typ).Valid() {
			add("unknown_node_type", id, "节点 "+id+" 类型未知："+typ,
				"GET /api/node-types 看合法 type，再 PATCH /api/canvas/nodes/"+id)
		}
		raw, _ := json.Marshal(n)
		for _, m := range paramPlaceholderRE.FindAllSubmatch(raw, -1) {
			name := string(m[1])
			if _, ok := paramValues[name]; !ok {
				add("missing_param", id, "节点 "+id+" 缺参数 {{param."+name+"}}",
					`POST /api/canvas/params {"`+name+`":"值"}`)
			}
		}
		if mp, ok := n["missingParams"].([]any); ok && len(mp) > 0 {
			for _, e := range mp {
				if em, ok := e.(map[string]any); ok {
					name, _ := em["name"].(string)
					if name != "" {
						if _, filled := paramValues[name]; !filled {
							add("missing_param", id, "节点 "+id+" 缺参数 "+name,
								`POST /api/canvas/params {"`+name+`":"值"}`)
						}
					}
				}
			}
		}
		if (typ == "llm" || typ == "dispatch") &&
			strings.TrimSpace(fmt.Sprint(n["objective"])) == "" &&
			strings.TrimSpace(fmt.Sprint(n["goal"])) == "" {
			// objective may live in inputs; only flag when truly empty.
			inputs, _ := n["inputs"].(map[string]any)
			if inputs == nil || (fmt.Sprint(inputs["objective"]) == "<nil>" && fmt.Sprint(inputs["prompt"]) == "<nil>") {
				add("empty_objective", id, "节点 "+id+" 没有 objective/goal",
					`PATCH /api/canvas/nodes/`+id+` {"objective":"要做什么"}`)
			}
		}
		// Parameter VALUES: path/URL/numeric/enum checks (v0.30).
		for _, prob := range nodeParamProblems(n, paramValues, workspace) {
			p := map[string]any{
				"code": prob.Code, "severity": prob.Severity,
				"message": prob.Message, "fix": prob.Fix,
			}
			if prob.NodeID != "" {
				p["node_id"] = prob.NodeID
			} else {
				p["node_id"] = id
			}
			if prob.Field != "" {
				p["field"] = prob.Field
			}
			problems = append(problems, p)
		}
		if ec, _ := n["error_code"].(string); ec != "" {
			em, _ := n["error_message"].(string)
			add("node_error", id, "节点 "+id+" 上次运行报错 ["+ec+"] "+em,
				"改节点数据后 POST /api/canvas/run 重跑")
		}
	}
	for _, e := range d.Edges {
		from, _ := e["from"].(string)
		if from == "" {
			from, _ = e["source"].(string)
		}
		to, _ := e["to"].(string)
		if to == "" {
			to, _ = e["target"].(string)
		}
		if !ids[from] || !ids[to] {
			add("dangling_edge", "", "连线指向不存在的节点："+from+" -> "+to,
				"DELETE /api/canvas/edges 或补上节点")
		}
	}
	// Dedupe identical problems (same param on many nodes is one fix
	// per node, but exact duplicates are noise).
	seen := map[string]bool{}
	out := problems[:0]
	for _, p := range problems {
		k := fmt.Sprint(p["code"], "|", p["node_id"], "|", p["message"])
		if !seen[k] {
			seen[k] = true
			out = append(out, p)
		}
	}
	return out
}

// problemsRunnable: warnings never block; errors do.
func problemsRunnable(problems []map[string]any) bool {
	for _, p := range problems {
		if p["severity"] != "warning" {
			return false
		}
	}
	return true
}

func (s *Server) canvasView(d *canvasDraft) map[string]any {
	problems := s.canvasProblems(d)
	return map[string]any{
		"ok": true, "name": d.Name, "rev": d.Rev, "source": d.Source,
		"updated_at": d.UpdatedAt.Format(time.RFC3339),
		"nodes":      d.Nodes, "edges": d.Edges, "params": d.Params,
		"problems": problems, "runnable": problemsRunnable(problems),
		"canvas_path": "frontend-src/src/components/Canvas.vue（画布组件）+ frontend-src/src/App.vue（状态 S.nodes/S.edges）",
	}
}

// pushCanvasToUI tells an open page to redraw from the draft.
func (s *Server) pushCanvasToUI(d *canvasDraft) {
	s.dispatchAgentUICommand("load_canvas", map[string]any{
		"name": d.Name, "nodes": d.Nodes, "edges": d.Edges, "params": d.Params,
	}, nil, 0)
}

func (s *Server) registerCanvasRoutes(mux *http.ServeMux) {
	auth := s.requireAuth
	mux.HandleFunc("GET /api/canvas", auth(s.handleGetCanvas))
	mux.HandleFunc("PUT /api/canvas", auth(s.handlePutCanvas))
	mux.HandleFunc("GET /api/canvas/problems", auth(s.handleCanvasProblems))
	mux.HandleFunc("POST /api/canvas/nodes", auth(s.handleAddCanvasNode))
	mux.HandleFunc("PATCH /api/canvas/nodes/{id}", auth(s.handlePatchCanvasNode))
	mux.HandleFunc("DELETE /api/canvas/nodes/{id}", auth(s.handleDeleteCanvasNode))
	mux.HandleFunc("POST /api/canvas/edges", auth(s.handleAddCanvasEdge))
	mux.HandleFunc("DELETE /api/canvas/edges", auth(s.handleDeleteCanvasEdge))
	mux.HandleFunc("POST /api/canvas/params", auth(s.handleCanvasParams))
	mux.HandleFunc("POST /api/canvas/run", auth(s.handleRunCanvas))
	mux.HandleFunc("GET /api/node-types", auth(s.handleNodeTypes))
	mux.HandleFunc("GET /api/workflows/{id}/nodes", auth(s.handleWorkflowNodes))
}

func (s *Server) handleGetCanvas(w http.ResponseWriter, r *http.Request) {
	canvasMu.Lock()
	defer canvasMu.Unlock()
	d, err := loadCanvas(s.dataDir)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "canvas_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.canvasView(d))
}

func (s *Server) handlePutCanvas(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name   string           `json:"name"`
		Nodes  []map[string]any `json:"nodes"`
		Edges  []map[string]any `json:"edges"`
		Params []map[string]any `json:"params"`
		Source string           `json:"source"`
		Rev    *int64           `json:"rev"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	canvasMu.Lock()
	defer canvasMu.Unlock()
	d, err := loadCanvas(s.dataDir)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "canvas_error", err.Error())
		return
	}
	// Optimistic concurrency: a PUT carrying a stale rev must not
	// silently overwrite a newer draft (409 + current rev). PUTs
	// without rev keep the old last-writer-wins behaviour.
	if body.Rev != nil && *body.Rev != d.Rev {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": map[string]any{"code": "canvas_rev_conflict",
				"message": "画布已被更新（rev 不一致），请重新 GET /api/canvas 后再改"},
			"rev": d.Rev,
		})
		return
	}
	if body.Name != "" {
		d.Name = body.Name
	}
	if body.Nodes != nil {
		d.Nodes = body.Nodes
	}
	if body.Edges != nil {
		d.Edges = body.Edges
	}
	if body.Params != nil {
		d.Params = body.Params
	}
	d.Source = body.Source
	if d.Source == "" {
		d.Source = "api"
	}
	if err := saveCanvas(s.dataDir, d); err != nil {
		writeErr(w, http.StatusInternalServerError, "canvas_error", err.Error())
		return
	}
	if d.Source != "ui" {
		s.pushCanvasToUI(d)
	}
	writeJSON(w, http.StatusOK, s.canvasView(d))
}

func (s *Server) handleCanvasProblems(w http.ResponseWriter, r *http.Request) {
	canvasMu.Lock()
	defer canvasMu.Unlock()
	d, err := loadCanvas(s.dataDir)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "canvas_error", err.Error())
		return
	}
	problems := s.canvasProblems(d)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "problems": problems, "runnable": problemsRunnable(problems),
		"node_count": len(d.Nodes),
	})
}

func (s *Server) handleAddCanvasNode(w http.ResponseWriter, r *http.Request) {
	var node map[string]any
	if !decodeBody(w, r, &node) {
		return
	}
	typ, _ := node["type"].(string)
	if !workflow.NodeType(typ).Valid() {
		writeErr(w, http.StatusBadRequest, "unknown_node_type",
			"type 不合法："+typ+"（GET /api/node-types 看全部）")
		return
	}
	canvasMu.Lock()
	defer canvasMu.Unlock()
	d, err := loadCanvas(s.dataDir)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "canvas_error", err.Error())
		return
	}
	id, _ := node["id"].(string)
	if id == "" {
		id = newID("n_")
		node["id"] = id
	}
	for _, n := range d.Nodes {
		if n["id"] == id {
			writeErr(w, http.StatusConflict, "duplicate_node_id", "节点 id 已存在："+id)
			return
		}
	}
	if _, ok := node["name"]; !ok {
		node["name"] = id
	}
	if _, ok := node["exposed"]; !ok {
		node["exposed"] = true
	}
	if _, ok := node["x"]; !ok {
		node["x"] = 120 + (len(d.Nodes)%4)*300
		node["y"] = 160 + (len(d.Nodes)/4)*220
	}
	d.Nodes = append(d.Nodes, node)
	d.Source = "api"
	if err := saveCanvas(s.dataDir, d); err != nil {
		writeErr(w, http.StatusInternalServerError, "canvas_error", err.Error())
		return
	}
	s.pushCanvasToUI(d)
	view := s.canvasView(d)
	view["node"] = node
	writeJSON(w, http.StatusCreated, view)
}

func (s *Server) handlePatchCanvasNode(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var patch map[string]any
	if !decodeBody(w, r, &patch) {
		return
	}
	canvasMu.Lock()
	defer canvasMu.Unlock()
	d, err := loadCanvas(s.dataDir)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "canvas_error", err.Error())
		return
	}
	for _, n := range d.Nodes {
		if n["id"] != id {
			continue
		}
		for k, v := range patch {
			if k == "id" {
				continue // id is identity, never patched
			}
			// inputs/config merge one level so a small model can
			// set one field without resending the whole map.
			if k == "inputs" || k == "config" {
				if vm, ok := v.(map[string]any); ok {
					cur, _ := n[k].(map[string]any)
					if cur == nil {
						cur = map[string]any{}
					}
					for kk, vv := range vm {
						cur[kk] = vv
					}
					n[k] = cur
					continue
				}
			}
			n[k] = v
		}
		d.Source = "api"
		if err := saveCanvas(s.dataDir, d); err != nil {
			writeErr(w, http.StatusInternalServerError, "canvas_error", err.Error())
			return
		}
		s.pushCanvasToUI(d)
		view := s.canvasView(d)
		view["node"] = n
		writeJSON(w, http.StatusOK, view)
		return
	}
	writeErr(w, http.StatusNotFound, "node_not_found",
		"画布上没有节点 "+id+"（GET /api/canvas 看现有节点）")
}

func (s *Server) handleDeleteCanvasNode(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	canvasMu.Lock()
	defer canvasMu.Unlock()
	d, err := loadCanvas(s.dataDir)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "canvas_error", err.Error())
		return
	}
	kept := d.Nodes[:0]
	found := false
	for _, n := range d.Nodes {
		if n["id"] == id {
			found = true
			continue
		}
		kept = append(kept, n)
	}
	if !found {
		writeErr(w, http.StatusNotFound, "node_not_found", "画布上没有节点 "+id)
		return
	}
	d.Nodes = kept
	edges := d.Edges[:0]
	for _, e := range d.Edges {
		if e["from"] == id || e["to"] == id || e["source"] == id || e["target"] == id {
			continue
		}
		edges = append(edges, e)
	}
	d.Edges = edges
	d.Source = "api"
	if err := saveCanvas(s.dataDir, d); err != nil {
		writeErr(w, http.StatusInternalServerError, "canvas_error", err.Error())
		return
	}
	s.pushCanvasToUI(d)
	writeJSON(w, http.StatusOK, s.canvasView(d))
}

func (s *Server) handleAddCanvasEdge(w http.ResponseWriter, r *http.Request) {
	var body struct {
		From string `json:"from"`
		To   string `json:"to"`
		Kind string `json:"kind"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	canvasMu.Lock()
	defer canvasMu.Unlock()
	d, err := loadCanvas(s.dataDir)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "canvas_error", err.Error())
		return
	}
	ids := map[string]bool{}
	for _, n := range d.Nodes {
		if id, _ := n["id"].(string); id != "" {
			ids[id] = true
		}
	}
	if !ids[body.From] || !ids[body.To] {
		writeErr(w, http.StatusBadRequest, "dangling_edge",
			"连线两端必须是现有节点："+body.From+" -> "+body.To)
		return
	}
	kind := body.Kind
	if kind == "" {
		kind = "envelope"
	}
	d.Edges = append(d.Edges, map[string]any{"from": body.From, "to": body.To, "kind": kind})
	d.Source = "api"
	if err := saveCanvas(s.dataDir, d); err != nil {
		writeErr(w, http.StatusInternalServerError, "canvas_error", err.Error())
		return
	}
	s.pushCanvasToUI(d)
	writeJSON(w, http.StatusCreated, s.canvasView(d))
}

func (s *Server) handleDeleteCanvasEdge(w http.ResponseWriter, r *http.Request) {
	from, to := r.URL.Query().Get("from"), r.URL.Query().Get("to")
	canvasMu.Lock()
	defer canvasMu.Unlock()
	d, err := loadCanvas(s.dataDir)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "canvas_error", err.Error())
		return
	}
	kept := d.Edges[:0]
	for _, e := range d.Edges {
		ef, _ := e["from"].(string)
		if ef == "" {
			ef, _ = e["source"].(string)
		}
		et, _ := e["to"].(string)
		if et == "" {
			et, _ = e["target"].(string)
		}
		if ef == from && et == to {
			continue
		}
		kept = append(kept, e)
	}
	d.Edges = kept
	d.Source = "api"
	if err := saveCanvas(s.dataDir, d); err != nil {
		writeErr(w, http.StatusInternalServerError, "canvas_error", err.Error())
		return
	}
	s.pushCanvasToUI(d)
	writeJSON(w, http.StatusOK, s.canvasView(d))
}

// handleCanvasParams fills template params by name: {"folder":"/x"}.
// Values land in params[].value and substitute {{param.folder}} at run.
func (s *Server) handleCanvasParams(w http.ResponseWriter, r *http.Request) {
	var values map[string]any
	if !decodeBody(w, r, &values) {
		return
	}
	canvasMu.Lock()
	defer canvasMu.Unlock()
	d, err := loadCanvas(s.dataDir)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "canvas_error", err.Error())
		return
	}
	byName := map[string]int{}
	for i, p := range d.Params {
		if name, _ := p["name"].(string); name != "" {
			byName[name] = i
		}
	}
	names := make([]string, 0, len(values))
	for k := range values {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, name := range names {
		if i, ok := byName[name]; ok {
			d.Params[i]["value"] = values[name]
		} else {
			d.Params = append(d.Params, map[string]any{"name": name, "value": values[name]})
		}
	}
	d.Source = "api"
	if err := saveCanvas(s.dataDir, d); err != nil {
		writeErr(w, http.StatusInternalServerError, "canvas_error", err.Error())
		return
	}
	s.pushCanvasToUI(d)
	writeJSON(w, http.StatusOK, s.canvasView(d))
}

// handleRunCanvas submits the current draft. Params substitute into
// {{param.x}} placeholders; unresolved ones return problems, not a
// bare error, so the model knows exactly what to fill.
func (s *Server) handleRunCanvas(w http.ResponseWriter, r *http.Request) {
	canvasMu.Lock()
	d, err := loadCanvas(s.dataDir)
	canvasMu.Unlock()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "canvas_error", err.Error())
		return
	}
	if problems := s.canvasProblems(d); len(problems) > 0 {
		// node_error from a previous run and warnings do not
		// block re-run; hard parameter errors do, with the full
		// problems list returned instead of a mid-run failure.
		blocking := []map[string]any{}
		for _, p := range problems {
			if p["code"] != "node_error" && p["severity"] != "warning" {
				blocking = append(blocking, p)
			}
		}
		if len(blocking) > 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"ok": false, "problems": blocking,
				"error": map[string]any{"code": "canvas_not_runnable",
					"message": "画布还不能运行，先按 problems[].fix 修"},
			})
			return
		}
	}
	values := map[string]string{}
	for _, p := range d.Params {
		name, _ := p["name"].(string)
		if v, ok := p["value"]; ok && v != nil {
			values[name] = fmt.Sprint(v)
		} else if v, ok := p["default"]; ok && v != nil {
			values[name] = fmt.Sprint(v)
		}
	}
	rawNodes := make([]json.RawMessage, 0, len(d.Nodes))
	for _, n := range d.Nodes {
		raw, _ := json.Marshal(n)
		text := paramPlaceholderRE.ReplaceAllStringFunc(string(raw), func(m string) string {
			name := paramPlaceholderRE.FindStringSubmatch(m)[1]
			if v, ok := values[name]; ok {
				esc, _ := json.Marshal(v)
				return strings.Trim(string(esc), `"`)
			}
			return m
		})
		rawNodes = append(rawNodes, json.RawMessage(text))
	}
	type edge struct {
		From         string `json:"from"`
		To           string `json:"to"`
		Branch       string `json:"branch"`
		SourcePort   string `json:"source_port"`
		SourceHandle string `json:"sourceHandle"`
	}
	edges := []struct {
		From         string `json:"from"`
		To           string `json:"to"`
		Branch       string `json:"branch"`
		SourcePort   string `json:"source_port"`
		SourceHandle string `json:"sourceHandle"`
	}{}
	for _, e := range d.Edges {
		from, _ := e["from"].(string)
		if from == "" {
			from, _ = e["source"].(string)
		}
		to, _ := e["to"].(string)
		if to == "" {
			to, _ = e["target"].(string)
		}
		branch, _ := e["branch"].(string)
		sh, _ := e["sourceHandle"].(string)
		edges = append(edges, edge{From: from, To: to, Branch: branch, SourceHandle: sh})
	}
	if s.sched == nil {
		unavailable(w, "调度器")
		return
	}
	title := d.Name
	if title == "" {
		title = "未命名工作流"
	}
	wf, err := buildWorkflow(title, "", rawNodes, edges)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_workflow", err.Error())
		return
	}
	if err := s.sched.Submit(wf); err != nil {
		writeErr(w, http.StatusBadRequest, "submit_failed", err.Error())
		return
	}
	s.inc("workflows_submitted_total", nil)
	writeJSON(w, http.StatusCreated, map[string]any{
		"ok": true, "workflow_id": wf.ID, "id": wf.ID,
		"check": "GET /api/workflows/" + wf.ID + "/nodes",
	})
}

// handleNodeTypes: every node type with presets + ports, one call.
func (s *Server) handleNodeTypes(w http.ResponseWriter, r *http.Request) {
	ports := map[string][2][]string{
		"llm":        {{"text", "image", "file", "json"}, {"text", "json", "envelope"}},
		"dispatch":   {{"text", "file", "json", "approval"}, {"text", "json", "envelope"}},
		"approval":   {{"envelope", "text", "file"}, {"approval", "envelope"}},
		"file":       {{"text", "file", "json", "envelope", "approval"}, {"file", "text"}},
		"start":      {{"envelope"}, {"envelope"}},
		"end":        {{"envelope"}, {"envelope"}},
		"condition":  {{"envelope"}, {"envelope"}},
		"classifier": {{"text", "json"}, {"text", "json", "envelope"}},
	}
	types := []map[string]any{}
	for _, c := range policy.Capabilities() {
		name, _ := c["name"].(string)
		entry := map[string]any{
			"type": name, "presets": c["presets"], "level": c["level"],
			"side_effect": c["side_effect"], "description": c["description"],
		}
		if p, ok := ports[name]; ok {
			entry["inputs"] = p[0]
			entry["outputs"] = p[1]
		}
		types = append(types, entry)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node_types": types})
}

// handleWorkflowNodes: compact per-node status/error/output for a run.
func (s *Server) handleWorkflowNodes(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeErr(w, http.StatusServiceUnavailable, "store_unavailable", "存储未就绪")
		return
	}
	id := r.PathValue("id")
	wf, err := s.store.GetWorkflow(id)
	if err != nil || wf == nil {
		writeErr(w, http.StatusNotFound, "not_found", "工作流不存在："+id)
		return
	}
	runs, _ := s.store.NodeRuns(id)
	dto := workflowDTOWithRuns(wf, runs)
	nodes := []map[string]any{}
	if raw, ok := dto["nodes"].([]any); ok {
		for _, e := range raw {
			n, _ := e.(map[string]any)
			nodes = append(nodes, map[string]any{
				"id": n["id"], "name": n["name"], "type": n["type"],
				"status": n["status"], "error_code": n["error_code"],
				"error_message": n["error_message"], "next_hint": n["next_hint"],
				"duration_ms": n["duration_ms"], "output": n["output"],
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "workflow_id": id, "status": string(wf.Status),
		"progress": dto["progress"], "nodes": nodes,
		"approvals": s.pendingApprovals(),
	})
}

// nodeParamProblems adapts one raw canvas node to the workflow
// parameter validator. Precedence mirrors convert.go: inputs win,
// then top-level convenience fields, then config. Known
// {{param.x}} values are substituted before checking (unknown
// ones already report missing_param and are skipped by the
// validator's placeholder rule, as are {{binding}} references).
func nodeParamProblems(n map[string]any, paramValues map[string]any, workspace string) []workflow.ParamProblem {
	typ, _ := n["type"].(string)
	if !workflow.NodeType(typ).Valid() {
		return nil // unknown_node_type already reported
	}
	preset, _ := n["preset"].(string)
	if preset == "" {
		preset = defaultPresets[typ]
	}
	config, _ := n["config"].(map[string]any)
	inputs, _ := n["inputs"].(map[string]any)
	mergedInputs := map[string]any{}
	for k, v := range inputs {
		mergedInputs[k] = v
	}
	for _, k := range []string{"url", "query", "path", "content", "tool", "program", "script"} {
		if _, ok := mergedInputs[k]; !ok {
			if v, ok := n[k]; ok {
				mergedInputs[k] = v
			}
		}
	}
	mergedConfig := map[string]any{}
	for k, v := range config {
		mergedConfig[k] = v
	}
	if _, ok := mergedConfig["path"]; !ok {
		if src, ok := mergedConfig["source"].(string); ok && src != "" {
			mergedConfig["path"] = src
		}
	}
	node := workflow.Node{
		ID:     fmt.Sprint(n["id"]),
		Type:   workflow.NodeType(typ),
		Preset: preset,
		Inputs: substituteParamValues(mergedInputs, paramValues).(map[string]any),
		Config: substituteParamValues(mergedConfig, paramValues).(map[string]any),
	}
	return workflow.ValidateNodeParamsInWorkspace(node, workspace)
}

// substituteParamValues deep-copies maps/slices, replacing known
// {{param.x}} placeholders in strings with their filled values so
// existence/format checks judge the real value.
func substituteParamValues(v any, paramValues map[string]any) any {
	switch t := v.(type) {
	case string:
		return paramPlaceholderRE.ReplaceAllStringFunc(t, func(m string) string {
			name := paramPlaceholderRE.FindStringSubmatch(m)[1]
			if val, ok := paramValues[name]; ok {
				return fmt.Sprint(val)
			}
			return m
		})
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[k] = substituteParamValues(e, paramValues)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = substituteParamValues(e, paramValues)
		}
		return out
	default:
		return v
	}
}
