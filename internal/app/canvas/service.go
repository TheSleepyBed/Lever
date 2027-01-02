package canvas

// Canvas use cases: the business half of the former api handlers,
// same order of operations (lock -> load -> mutate -> save ->
// push to UI). The api handler decodes, calls one method, and
// writes the view / maps the typed Error to a status code.

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"lever/internal/app/convert"
	"lever/internal/infrastructure/errcode"

	"lever/internal/policy/policy"
	"lever/internal/workflow/workflow"
)

func canvasErr(err error) error {
	return &Error{Code: errcode.CanvasError, Msg: err.Error()}
}

// Get loads the current draft.
func (s *Service) Get() (*Draft, error) {
	defer Lock(s.DataDir)()
	d, err := load(s.DataDir)
	if err != nil {
		return nil, canvasErr(err)
	}
	return d, nil
}

// Problems returns the repair list, whether the draft is
// runnable, and the node count.
func (s *Service) Problems() ([]map[string]any, bool, int, error) {
	defer Lock(s.DataDir)()
	d, err := load(s.DataDir)
	if err != nil {
		return nil, false, 0, canvasErr(err)
	}
	problems := s.problems(d)
	return problems, ProblemsRunnable(problems), len(d.Nodes), nil
}

// CompactWorkflowNodes extracts the per-node status rows the
// workflow-nodes endpoint reports from a workflow DTO.
func CompactWorkflowNodes(dto map[string]any) []map[string]any {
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
	return nodes
}

// PutInput is a whole-draft replacement (PUT /api/canvas body).
type PutInput struct {
	Name   string           `json:"name"`
	Nodes  []map[string]any `json:"nodes"`
	Edges  []map[string]any `json:"edges"`
	Params []map[string]any `json:"params"`
	Source string           `json:"source"`
	Rev    *int64           `json:"rev"`
}

// Put replaces the draft fields present in the input. Optimistic
// concurrency: a PUT carrying a stale rev must not silently
// overwrite a newer draft — it returns the current rev with a
// CanvasRevConflict error. PUTs without rev keep the old
// last-writer-wins behaviour.
func (s *Service) Put(in PutInput) (*Draft, int64, error) {
	defer Lock(s.DataDir)()
	d, err := load(s.DataDir)
	if err != nil {
		return nil, 0, canvasErr(err)
	}
	if in.Rev != nil && *in.Rev != d.Rev {
		return nil, d.Rev, &Error{Code: errcode.CanvasRevConflict,
			Msg:     "canvas was updated (rev mismatch); GET /api/canvas again before editing",
			UserMsg: "画布已被更新（rev 不一致），请重新 GET /api/canvas 后再改"}
	}
	if in.Name != "" {
		d.Name = in.Name
	}
	if in.Nodes != nil {
		d.Nodes = in.Nodes
	}
	if in.Edges != nil {
		d.Edges = in.Edges
	}
	if in.Params != nil {
		d.Params = in.Params
	}
	d.Source = in.Source
	if d.Source == "" {
		d.Source = "api"
	}
	if err := save(s.DataDir, d); err != nil {
		return nil, 0, canvasErr(err)
	}
	if d.Source != "ui" {
		s.push(d)
	}
	return d, d.Rev, nil
}

// AddNode appends one node (id/name/exposed/position defaulted).
func (s *Service) AddNode(node map[string]any) (*Draft, map[string]any, error) {
	typ, _ := node["type"].(string)
	if !workflow.NodeType(typ).Valid() {
		return nil, nil, &Error{Code: errcode.UnknownNodeType,
			Msg:     "invalid type: " + typ + " (GET /api/node-types for all types)",
			UserMsg: "type 不合法：" + typ + "（GET /api/node-types 看全部）"}
	}
	defer Lock(s.DataDir)()
	d, err := load(s.DataDir)
	if err != nil {
		return nil, nil, canvasErr(err)
	}
	id, _ := node["id"].(string)
	if id == "" {
		id = convert.NewID("n_")
		node["id"] = id
	}
	for _, n := range d.Nodes {
		if n["id"] == id {
			return nil, nil, &Error{Code: errcode.DuplicateNodeID, Msg: "node id already exists: " + id, UserMsg: "节点 id 已存在：" + id}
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
	if err := save(s.DataDir, d); err != nil {
		return nil, nil, canvasErr(err)
	}
	s.push(d)
	return d, node, nil
}

// PatchNode merges a patch into one node (id is identity, never
// patched; inputs/config merge one level).
func (s *Service) PatchNode(id string, patch map[string]any) (*Draft, map[string]any, error) {
	defer Lock(s.DataDir)()
	d, err := load(s.DataDir)
	if err != nil {
		return nil, nil, canvasErr(err)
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
		if err := save(s.DataDir, d); err != nil {
			return nil, nil, canvasErr(err)
		}
		s.push(d)
		return d, n, nil
	}
	return nil, nil, &Error{Code: errcode.NodeNotFound,
		Msg:     "no node " + id + " on the canvas (GET /api/canvas for existing nodes)",
		UserMsg: "画布上没有节点 " + id + "（GET /api/canvas 看现有节点）"}
}

// DeleteNode removes one node and its edges.
func (s *Service) DeleteNode(id string) (*Draft, error) {
	defer Lock(s.DataDir)()
	d, err := load(s.DataDir)
	if err != nil {
		return nil, canvasErr(err)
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
		return nil, &Error{Code: errcode.NodeNotFound, Msg: "no node " + id + " on the canvas", UserMsg: "画布上没有节点 " + id}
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
	if err := save(s.DataDir, d); err != nil {
		return nil, canvasErr(err)
	}
	s.push(d)
	return d, nil
}

// AddEdge links two existing nodes.
func (s *Service) AddEdge(from, to, kind string) (*Draft, error) {
	defer Lock(s.DataDir)()
	d, err := load(s.DataDir)
	if err != nil {
		return nil, canvasErr(err)
	}
	ids := map[string]bool{}
	for _, n := range d.Nodes {
		if id, _ := n["id"].(string); id != "" {
			ids[id] = true
		}
	}
	if !ids[from] || !ids[to] {
		return nil, &Error{Code: errcode.DanglingEdge,
			Msg:     "both edge ends must be existing nodes: " + from + " -> " + to,
			UserMsg: "连线两端必须是现有节点：" + from + " -> " + to}
	}
	if kind == "" {
		kind = "envelope"
	}
	d.Edges = append(d.Edges, map[string]any{"from": from, "to": to, "kind": kind})
	d.Source = "api"
	if err := save(s.DataDir, d); err != nil {
		return nil, canvasErr(err)
	}
	s.push(d)
	return d, nil
}

// DeleteEdge removes every edge from->to (source/target aliases
// honoured).
func (s *Service) DeleteEdge(from, to string) (*Draft, error) {
	defer Lock(s.DataDir)()
	d, err := load(s.DataDir)
	if err != nil {
		return nil, canvasErr(err)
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
	if err := save(s.DataDir, d); err != nil {
		return nil, canvasErr(err)
	}
	s.push(d)
	return d, nil
}

// SetParams fills template params by name: {"folder":"/x"}.
// Values land in params[].value and substitute {{param.folder}}
// at run.
func (s *Service) SetParams(values map[string]any) (*Draft, error) {
	defer Lock(s.DataDir)()
	d, err := load(s.DataDir)
	if err != nil {
		return nil, canvasErr(err)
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
	if err := save(s.DataDir, d); err != nil {
		return nil, canvasErr(err)
	}
	s.push(d)
	return d, nil
}

// Run submits the current draft. Params substitute into
// {{param.x}} placeholders; unresolved ones return the blocking
// problems list (not an error), so the model knows exactly what
// to fill. On success it returns the workflow id.
func (s *Service) Run() (string, []map[string]any, error) {
	unlockCanvas := Lock(s.DataDir)
	d, err := load(s.DataDir)
	unlockCanvas()
	if err != nil {
		return "", nil, canvasErr(err)
	}
	if problems := s.problems(d); len(problems) > 0 {
		// node_error from a previous run and warnings do not
		// block re-run; hard parameter errors do, with the full
		// problems list returned instead of a mid-run failure.
		blocking := []map[string]any{}
		for _, p := range problems {
			if p["code"] != errcode.NodeError && p["severity"] != "warning" {
				blocking = append(blocking, p)
			}
		}
		if len(blocking) > 0 {
			return "", blocking, nil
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
		text := convert.ParamPlaceholderRE.ReplaceAllStringFunc(string(raw), func(m string) string {
			name := convert.ParamPlaceholderRE.FindStringSubmatch(m)[1]
			if v, ok := values[name]; ok {
				esc, _ := json.Marshal(v)
				return strings.Trim(string(esc), `"`)
			}
			return m
		})
		rawNodes = append(rawNodes, json.RawMessage(text))
	}
	edges := []convert.Edge{}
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
		edges = append(edges, convert.Edge{From: from, To: to, Branch: branch, SourceHandle: sh})
	}
	if s.Sched == nil {
		return "", nil, ErrSchedulerUnavailable
	}
	title := d.Name
	if title == "" {
		title = "未命名工作流"
	}
	wf, err := convert.BuildWorkflow(title, "", rawNodes, edges)
	if err != nil {
		return "", nil, &Error{Code: errcode.InvalidWorkflow, Msg: err.Error()}
	}
	if err := s.Sched.Submit(wf); err != nil {
		return "", nil, &Error{Code: errcode.SubmitFailed, Msg: err.Error()}
	}
	s.inc("workflows_submitted_total", nil)
	return wf.ID, nil, nil
}

// NodeTypes lists every node type with presets + ports, one call.
func NodeTypes() []map[string]any {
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
	return types
}

// WorkflowRun fetches a submitted workflow and its node runs for
// the compact per-node status view. The caller checks Store
// readiness (503) before calling; a missing workflow is a
// NotFound Error.
func (s *Service) WorkflowRun(id string) (*workflow.WorkflowRun, []*workflow.NodeRun, error) {
	wf, err := s.Store.GetWorkflow(id)
	if err != nil || wf == nil {
		return nil, nil, &Error{Code: errcode.NotFound, Msg: "workflow not found: " + id, UserMsg: "工作流不存在：" + id}
	}
	runs, _ := s.Store.NodeRuns(id)
	return wf, runs, nil
}
