// Package canvas is the application layer for the workflow canvas
// draft (v0.25): the small-model-friendly way to see and edit the
// workflow canvas. The server keeps one canvas draft
// (dataDir/canvas.json). The web UI syncs its canvas here
// (debounced PUT, source="ui"); API edits dispatch a ui_command
// (via the Push hook the api layer wires) so an open page redraws.
// Every view carries problems[] with a fix hint, so a small model
// can repair the canvas in a loop: GET -> fix -> PATCH -> GET
// problems -> run.
//
// The api layer only decodes requests, registers routes, and maps
// the typed Error codes below to status codes.
package canvas

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"lever/internal/app/convert"
	"lever/internal/infrastructure/errcode"
	"lever/internal/infrastructure/jsonstore"
	"lever/internal/observability/obs"
	"lever/internal/task/scheduler"
	"lever/internal/workflow/workflow"
)

// WorkflowReader is the canvas service's consumer-side
// repository interface (M12 step 4): the workflow-run reads it
// actually performs. Nil = unwired; pass a true nil interface,
// not a typed nil pointer.
type WorkflowReader interface {
	GetWorkflow(id string) (*workflow.WorkflowRun, error)
	NodeRuns(workflowID string) ([]*workflow.NodeRun, error)
}

// Service is the canvas use-case set. Sched/Store/Metrics may be
// nil in partial assemblies (Run/WorkflowRun report that the same
// way the handlers did). Push tells an open page to redraw from
// the draft after an API-side edit; nil = no page wiring.
type Service struct {
	DataDir   string
	Workspace string
	Sched     *scheduler.Scheduler
	Store     WorkflowReader
	Metrics   *obs.Metrics
	Push      func(d *Draft)
}

func (s *Service) inc(name string, labels map[string]string) {
	if s.Metrics != nil {
		s.Metrics.Inc(name, labels)
	}
}

func (s *Service) push(d *Draft) {
	if s.Push != nil {
		s.Push(d)
	}
}

// Error is a canvas use-case failure carrying the stable errcode
// the api layer maps to a status code. Msg is the English
// agent-facing text; UserMsg is the Chinese UI wording.
type Error struct{ Code, Msg, UserMsg string }

func (e *Error) Error() string { return e.Msg }

// ErrSchedulerUnavailable: Run with no scheduler wired (api
// reports the structured 503, after the problems gate).
var ErrSchedulerUnavailable = errors.New("scheduler not ready")

const canvasFileName = "canvas.json"

// Lock serializes load-modify-save of the draft via the
// jsonstore per-path lock (same posture as recipes.Lock).
func Lock(dataDir string) func() {
	return jsonstore.Lock(filepath.Join(dataDir, canvasFileName))
}

type Draft struct {
	Name      string           `json:"name"`
	Nodes     []map[string]any `json:"nodes"`
	Edges     []map[string]any `json:"edges"`
	Params    []map[string]any `json:"params,omitempty"`
	Rev       int64            `json:"rev"`
	Source    string           `json:"source,omitempty"` // ui | api
	UpdatedAt time.Time        `json:"updated_at"`
}

func load(dataDir string) (*Draft, error) {
	var d Draft
	if err := jsonstore.Read(filepath.Join(dataDir, canvasFileName), &d); err != nil {
		if os.IsNotExist(err) {
			return &Draft{Name: "未命名工作流", Nodes: []map[string]any{}, Edges: []map[string]any{}}, nil
		}
		var de *jsonstore.DecodeError
		if errors.As(err, &de) {
			return nil, fmt.Errorf("画布草稿文件损坏：%v", de.Err)
		}
		return nil, err
	}
	if d.Nodes == nil {
		d.Nodes = []map[string]any{}
	}
	if d.Edges == nil {
		d.Edges = []map[string]any{}
	}
	return &d, nil
}

func save(dataDir string, d *Draft) error {
	d.Rev++
	d.UpdatedAt = time.Now().UTC()
	return jsonstore.Write(filepath.Join(dataDir, canvasFileName), d, jsonstore.Indented)
}

// userMessageForProblem is the human-audience text for one
// problem (Bug3 audience split): the canvas banner renders
// user_message only. message/fix stay on the agent channel
// (English) — fix is a copy-pasteable internal-API instruction
// for the small-model self-repair loop and must never reach the
// banner. Callers pass the Chinese user wording explicitly;
// NodeError's message embeds the raw last-run error, which may
// itself carry internal API text, so it gets a generic line
// instead of the passed wording.
func userMessageForProblem(code, nodeID, userMsg string) string {
	if code == errcode.NodeError {
		if nodeID != "" {
			return "节点 " + nodeID + " 上次运行出错，请检查该节点配置后重试"
		}
		return "节点上次运行出错，请检查节点配置后重试"
	}
	if userMsg == "" {
		if nodeID != "" {
			return "节点 " + nodeID + " 存在问题，请检查该节点配置"
		}
		return "画布存在问题，请检查节点配置"
	}
	return userMsg
}

// ProblemsInWorkspace is the deterministic repair list.
// Each problem: {code, node_id?, field?, severity, message,
// user_message, fix} — code is the stable machine code,
// user_message is the only field the UI banner renders, fix is
// the agent-only copy-pasteable repair hint (do not delete:
// the self-repair loop depends on it). severity "error" blocks
// running; "warning" is shown but does not block. Parameter
// values are also checked against the real workspace (input
// paths must exist), so a bad path is reported at fill-in
// time, not when the node fails in the task centre.
//
// (Service-bound form: s.problems uses s.Workspace.)
func (s *Service) problems(d *Draft) []map[string]any {
	return ProblemsInWorkspace(d, s.Workspace)
}

func ProblemsInWorkspace(d *Draft, workspace string) []map[string]any {
	problems := []map[string]any{}
	// msg/fix are the English agent channel; userMsg is the
	// Chinese banner wording.
	add := func(code, nodeID, msg, userMsg, fix string) {
		p := map[string]any{"code": code, "severity": "error", "message": msg,
			"user_message": userMessageForProblem(code, nodeID, userMsg), "fix": fix}
		if nodeID != "" {
			p["node_id"] = nodeID
		}
		problems = append(problems, p)
	}
	if len(d.Nodes) == 0 {
		add(errcode.EmptyCanvas, "", "the canvas has no nodes", "画布上没有节点",
			`POST /api/canvas/nodes {"type":"start"} or PUT /api/canvas to load a whole draft`)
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
			add(errcode.NodeMissingID, "", "a node has no id", "有节点没有 id", "include id when PATCHing, or delete and re-add it")
			continue
		}
		if ids[id] {
			add(errcode.DuplicateNodeID, id, "duplicate node id: "+id, "节点 id 重复："+id, "rename one of them")
		}
		ids[id] = true
		if !workflow.NodeType(typ).Valid() {
			add(errcode.UnknownNodeType, id, "node "+id+" has unknown type: "+typ,
				"节点 "+id+" 类型未知："+typ,
				"GET /api/node-types for valid types, then PATCH /api/canvas/nodes/"+id)
		}
		raw, _ := json.Marshal(n)
		for _, m := range convert.ParamPlaceholderRE.FindAllSubmatch(raw, -1) {
			name := string(m[1])
			if _, ok := paramValues[name]; !ok {
				add(errcode.MissingParam, id, "node "+id+" is missing parameter {{param."+name+"}}",
					"节点 "+id+" 缺参数 {{param."+name+"}}",
					`POST /api/canvas/params {"`+name+`":"<value>"}`)
			}
		}
		if mp, ok := n["missingParams"].([]any); ok && len(mp) > 0 {
			for _, e := range mp {
				if em, ok := e.(map[string]any); ok {
					name, _ := em["name"].(string)
					if name != "" {
						if _, filled := paramValues[name]; !filled {
							add(errcode.MissingParam, id, "node "+id+" is missing parameter "+name,
								"节点 "+id+" 缺参数 "+name,
								`POST /api/canvas/params {"`+name+`":"<value>"}`)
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
				add(errcode.EmptyObjective, id, "node "+id+" has no objective/goal",
					"节点 "+id+" 没有 objective/goal",
					`PATCH /api/canvas/nodes/`+id+` {"objective":"what to do"}`)
			}
		}
		// Parameter VALUES: path/URL/numeric/enum checks (v0.30).
		for _, prob := range nodeParamProblems(n, paramValues, workspace) {
			p := map[string]any{
				"code": prob.Code, "severity": prob.Severity,
				"message": prob.Message, "fix": prob.Fix,
				"user_message": userMessageForProblem(prob.Code, id, prob.UserMessage),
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
			add(errcode.NodeError, id, "node "+id+" failed last run ["+ec+"] "+em, "",
				"fix the node data, then POST /api/canvas/run to re-run")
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
			add(errcode.DanglingEdge, "", "edge points at a non-existent node: "+from+" -> "+to,
				"连线指向不存在的节点："+from+" -> "+to,
				"DELETE /api/canvas/edges or add the missing node")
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

// ProblemsRunnable: warnings never block; errors do.
func ProblemsRunnable(problems []map[string]any) bool {
	for _, p := range problems {
		if p["severity"] != "warning" {
			return false
		}
	}
	return true
}

func (s *Service) View(d *Draft) map[string]any {
	problems := s.problems(d)
	return map[string]any{
		"ok": true, "name": d.Name, "rev": d.Rev, "source": d.Source,
		"updated_at": d.UpdatedAt.Format(time.RFC3339),
		"nodes":      d.Nodes, "edges": d.Edges, "params": d.Params,
		"problems": problems, "runnable": ProblemsRunnable(problems),
		"canvas_path": "frontend-src/src/components/Canvas.vue (canvas component) + frontend-src/src/App.vue (state S.nodes/S.edges)",
	}
}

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
		preset = convert.DefaultPresets[typ]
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
		return convert.ParamPlaceholderRE.ReplaceAllStringFunc(t, func(m string) string {
			name := convert.ParamPlaceholderRE.FindStringSubmatch(m)[1]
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
