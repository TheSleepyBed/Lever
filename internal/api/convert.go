package api

// Canvas/template -> persisted workflow conversion. The frontend
// canvas node shape ({id,type,name,x,y,objective,preset}) and the
// contract node shape ({id,type,preset,role,goal,inputs,...}) are
// both accepted and normalized to state.Node; policy validation is
// the final gate (fail-closed, structured errors).

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"private-agent/internal/policy"
	"private-agent/internal/state"
	"private-agent/internal/workflow"
)

var defaultPresets = map[string]string{
	"llm": "accurate", "tool": "file_list", "file": "file_list",
	"search": "web_search", "fetch": "fetch_url", "browser": "open_page",
	"approval": "approve", "memory": "memory_read",
	"timer": "delay", "schedule": "cron", "prompt": "prompt",
	"loop": "count", "condition_loop": "until", "knowledge": "search",
	"condition": "if_else", "classifier": "classify", "code": "python",
	"template": "render", "aggregator": "aggregate", "assigner": "assign",
	"extractor": "extract", "doc_extract": "extract", "http": "request",
	"start": "start", "end": "end", "dispatch": "dispatch",
}

// stripReserved removes fields only the runtime may set (approval
// state, loop depth, prompt stack) so imported recipes / model-made
// workflows cannot pre-forge approval.
func stripReserved(m map[string]any) {
	if m == nil {
		return
	}
	delete(m, "approved")
	delete(m, "_approved")
	delete(m, "_loop_depth")
	delete(m, "_prompt_stack")
	delete(m, "_workflow_id")
}

func defaultSideEffect(typ, preset string) string {
	switch typ {
	case "browser", "mcp", "skill", "code", "http":
		return "external"
	case "file", "tool":
		switch preset {
		case "file_list", "file_read", "file_walk":
			return "read_only"
		case "shell":
			return "external"
		default:
			return "write"
		}
	case "memory":
		if preset == "memory_propose" {
			return "write"
		}
		return "read_only"
	default:
		return "read_only"
	}
}

// normalizeNode converts one raw node (either shape) to state.Node.
func normalizeNode(raw json.RawMessage, idx int) (state.Node, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return state.Node{}, fmt.Errorf("node %d: %w", idx+1, err)
	}
	nm := normalizeKeys(m)
	var id, typ, preset, role, goal, name, objective, sideEffect, idem string
	var inputs, config map[string]any
	var permissions, outputs, criteria, depends []string
	var timeoutMs int
	var x, y float64
	getField(nm, "id", &id)
	getField(nm, "type", &typ)
	getField(nm, "preset", &preset)
	getField(nm, "role", &role)
	getField(nm, "goal", &goal)
	getField(nm, "name", &name)
	getField(nm, "objective", &objective)
	getField(nm, "sideeffect", &sideEffect)
	getField(nm, "idempotencykey", &idem)
	getField(nm, "inputs", &inputs)
	getField(nm, "config", &config)
	getField(nm, "permissions", &permissions)
	getField(nm, "outputs", &outputs)
	getField(nm, "successcriteria", &criteria)
	getField(nm, "dependson", &depends)
	getField(nm, "timeoutms", &timeoutMs)
	getField(nm, "x", &x)
	getField(nm, "y", &y)
	if typ == "" {
		return state.Node{}, fmt.Errorf("node %d: type is required", idx+1)
	}
	if id == "" {
		id = fmt.Sprintf("n%d", idx+1)
	}
	if inputs == nil {
		inputs = map[string]any{}
	}
	if config == nil {
		config = map[string]any{}
	}
	if name != "" {
		config["name"] = name
	}
	if x != 0 || y != 0 {
		config["x"] = x
		config["y"] = y
	}
	if typ == "prompt" && objective != "" {
		// Prompt text may exceed the 500-rune goal limit; keep the
		// full text in config.prompt, goal carries a short label.
		if _, ok := config["prompt"]; !ok {
			config["prompt"] = objective
		}
		if goal == "" {
			goal = name
		}
	}
	if goal == "" {
		goal = objective
	}
	if r := []rune(goal); len(r) > 500 {
		goal = string(r[:500])
	}
	if objective != "" {
		if _, ok := inputs["objective"]; !ok {
			inputs["objective"] = objective
		}
	}
	// Canvas convenience fields lifted into inputs.
	for _, k := range []string{"url", "query", "path", "content", "tool", "program", "script"} {
		var v string
		getField(nm, k, &v)
		if v != "" {
			if _, ok := inputs[k]; !ok {
				inputs[k] = v
			}
		}
	}
	// Preset normalization: canvas uses role names as preset for
	// llm/search/browser/etc. Move role-like presets to Role and
	// fill the type's default preset.
	if policy.Roles[preset] {
		if role == "" {
			role = preset
		}
		preset = ""
	}
	if preset == "" {
		preset = defaultPresets[typ]
	}
	if (typ == "skill" || typ == "mcp") && preset == "" {
		// Name may carry the registry id (canvas label).
		if slug := slugify(name); slug != "" {
			preset = slug
		}
	}
	if (typ == "llm" || typ == "dispatch") && role == "" {
		role = "researcher"
	}
	if sideEffect == "" {
		sideEffect = defaultSideEffect(typ, preset)
	}
	if timeoutMs <= 0 {
		if typ == "timer" || typ == "schedule" || typ == "llm" ||
			typ == "classifier" || typ == "extractor" || typ == "dispatch" ||
			typ == "loop" || typ == "condition_loop" { // containers: rounds of sub-agents exceed any fixed cap
			timeoutMs = 0 // model nodes: no deadline, run to completion
		} else if typ == "skill" {
			timeoutMs = 600_000
		} else {
			timeoutMs = 120_000
		}
	}
	stripReserved(inputs)
	stripReserved(config)
	node := state.Node{
		ID: id, Type: state.NodeType(typ), Preset: preset, Role: role,
		Goal: goal, Inputs: inputs, Outputs: outputs, Config: config,
		Permissions: permissions, SuccessCriteria: criteria,
		TimeoutMs: timeoutMs, IdempotencyKey: idem,
		SideEffect: state.SideEffect(sideEffect), DependsOn: depends,
	}
	if err := policy.ValidateNode(node); err != nil {
		return state.Node{}, err
	}
	return node, nil
}

func slugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == ' ' || r == '_' || r == '.' || r == '-':
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 64 {
		out = out[:64]
	}
	return out
}

// buildWorkflow validates nodes+edges into a persisted workflow.
func buildWorkflow(title, templateID string, rawNodes []json.RawMessage,
	edges []struct {
		From string `json:"from"`
		To   string `json:"to"`
	}) (*state.Workflow, error) {
	if strings.TrimSpace(title) == "" {
		return nil, fmt.Errorf("title 不能为空")
	}
	if len(rawNodes) == 0 || len(rawNodes) > workflow.MaxNodesPerWorkflow {
		return nil, fmt.Errorf("nodes 数量须在 1..%d 之间", workflow.MaxNodesPerWorkflow)
	}
	nodes := make([]state.Node, 0, len(rawNodes))
	ids := map[string]bool{}
	for i, rn := range rawNodes {
		n, err := normalizeNode(rn, i)
		if err != nil {
			return nil, err
		}
		if ids[n.ID] {
			return nil, fmt.Errorf("duplicate node id %q", n.ID)
		}
		ids[n.ID] = true
		nodes = append(nodes, n)
	}
	byID := map[string]int{}
	for i, n := range nodes {
		byID[n.ID] = i
	}
	for _, e := range edges {
		to, ok := byID[e.To]
		if !ok || !ids[e.From] || e.From == e.To {
			continue
		}
		found := false
		for _, d := range nodes[to].DependsOn {
			if d == e.From {
				found = true
			}
		}
		if !found {
			nodes[to].DependsOn = append(nodes[to].DependsOn, e.From)
		}
	}
	// DAG check via workflow conversion.
	wfw := stateToWorkflow(&state.Workflow{ID: "validate", Title: title, Nodes: nodes})
	if err := wfw.Validate(); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	return &state.Workflow{
		ID: newID("wf_"), Title: title, Template: templateID,
		Status: state.WorkflowStatusDraft, Nodes: nodes,
		CreatedAt: now, UpdatedAt: now,
	}, nil
}

func stateToWorkflow(w *state.Workflow) *workflow.Workflow {
	nodes := make([]workflow.Node, 0, len(w.Nodes))
	for _, n := range w.Nodes {
		nodes = append(nodes, workflow.Node{
			ID: n.ID, Type: workflow.NodeType(n.Type), Preset: n.Preset,
			Role: workflow.Role(n.Role), Goal: n.Goal, Inputs: n.Inputs,
			Outputs: n.Outputs, Config: n.Config, Permissions: n.Permissions,
			SuccessCriteria: n.SuccessCriteria, TimeoutMs: n.TimeoutMs,
			IdempotencyKey: n.IdempotencyKey,
			SideEffect:     workflow.SideEffect(n.SideEffect), DependsOn: n.DependsOn,
		})
	}
	return &workflow.Workflow{ID: w.ID, Title: w.Title, Template: w.Template, Nodes: nodes}
}

func workflowToState(w *workflow.Workflow) *state.Workflow {
	nodes := make([]state.Node, 0, len(w.Nodes))
	for _, n := range w.Nodes {
		nodes = append(nodes, state.Node{
			ID: n.ID, Type: state.NodeType(n.Type), Preset: n.Preset,
			Role: string(n.Role), Goal: n.Goal, Inputs: n.Inputs, Outputs: n.Outputs,
			Config: n.Config, Permissions: n.Permissions,
			SuccessCriteria: n.SuccessCriteria, TimeoutMs: n.TimeoutMs,
			IdempotencyKey: n.IdempotencyKey,
			SideEffect:     state.SideEffect(n.EffectiveSideEffect()),
			DependsOn:      n.DependsOn,
		})
	}
	now := time.Now().UTC()
	return &state.Workflow{ID: w.ID, Title: w.Title, Template: w.Template,
		Status: state.WorkflowStatusDraft, Nodes: nodes, CreatedAt: now, UpdatedAt: now}
}
