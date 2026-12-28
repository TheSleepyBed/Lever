package api

// Canvas/template -> persisted workflow conversion. The frontend
// canvas node shape ({id,type,name,x,y,objective,preset}) and the
// contract node shape ({id,type,preset,role,goal,inputs,...}) are
// both accepted and normalized to state.Node; policy validation is
// the final gate (fail-closed, structured errors).

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"lever/internal/customnode"
	"lever/internal/policy"
	"lever/internal/state"
	"lever/internal/workflow"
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
	var exposed *bool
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
	getField(nm, "exposed", &exposed)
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
	// exposed rides in config (state.Node has no field): missing
	// defaults true, explicit false is preserved. Config may
	// already carry it from a recipe round-trip; that wins when
	// the top-level field is absent.
	if exposed != nil {
		config["exposed"] = *exposed
	} else if _, ok := config["exposed"].(bool); !ok {
		config["exposed"] = true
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
	// Hand-authored parameters live in config (what the canvas form
	// edits and recipes round-trip); lift the ones handlers read
	// from inputs, and take role from config when the form set it
	// there (llm/dispatch/skill role select).
	workflow.LiftConfigInputs(config, inputs)
	if role == "" {
		if r, ok := config["role"].(string); ok && policy.Roles[r] {
			role = r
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
	customKind := ""
	if typ == "custom" {
		kind, err := normalizeCustomNode(config, inputs, &preset, &role, &outputs)
		if err != nil {
			return state.Node{}, err
		}
		customKind = kind
		// The definition kind decides the side effect, never the
		// caller's declaration: code/http (or an id-only reference
		// whose kind is not in the snapshot) is external/L3;
		// prompt is read-only. A declared destructive stays L4.
		if sideEffect != "destructive" {
			if customKind == customnode.KindPrompt {
				sideEffect = "read_only"
			} else {
				sideEffect = "external"
			}
		}
	}
	if sideEffect == "" {
		sideEffect = defaultSideEffect(typ, preset)
	}
	if timeoutMs <= 0 {
		if typ == "timer" || typ == "schedule" || typ == "llm" ||
			(typ == "custom" && customKind == customnode.KindPrompt) ||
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

// normalizeCustomNode validates a custom node's definition
// snapshot (if present), pins its hash into config, fills preset /
// role / outputs from the definition, and merges canvas-filled
// config.inputs values into node inputs. It returns the execution
// kind ("" for an id-only reference without a snapshot, which the
// policy gate treats as external until the executor loads the
// library entry). A snapshot whose hash does not match
// config.custom_hash is rejected: what runs must be what was
// registered/approved.
func normalizeCustomNode(config, inputs map[string]any, preset, role *string, outputs *[]string) (string, error) {
	if *preset == "" {
		if id, ok := config["custom_node_id"].(string); ok {
			*preset = id
		}
	}
	if snap, present := config["custom_definition"]; present && snap != nil {
		def, err := customnode.FromSnapshot(snap)
		if err != nil {
			return "", fmt.Errorf("custom node: %w", err)
		}
		if *preset != "" && *preset != def.ID {
			return "", fmt.Errorf("custom node: preset %q 与定义快照 id %q 不一致", *preset, def.ID)
		}
		*preset = def.ID
		computed := def.ComputeHash()
		if claimed, ok := config["custom_hash"].(string); ok && claimed != "" && claimed != computed {
			return "", fmt.Errorf("custom node %s: 快照哈希不匹配（声明 %s，实际 %s），已拒绝", def.ID, claimed, computed)
		}
		// Re-emit the normalized snapshot so unknown/secret fields
		// smuggled into the raw map never reach persistence.
		def.Hash = computed
		config["custom_definition"] = def.Snapshot()
		config["custom_node_id"] = def.ID
		config["custom_hash"] = computed
		if len(*outputs) == 0 {
			*outputs = def.OutputNames()
		}
		if def.Execution.Kind == customnode.KindPrompt && *role == "" {
			*role = def.Execution.Role
		}
		if filled, ok := config["inputs"].(map[string]any); ok {
			for k, v := range filled {
				if _, exists := inputs[k]; !exists {
					inputs[k] = v
				}
			}
		}
		return def.Execution.Kind, nil
	}
	if *preset == "" {
		return "", fmt.Errorf("custom node: preset/custom_node_id 须指向已注册的自定义节点定义")
	}
	config["custom_node_id"] = *preset
	return "", nil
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
		From         string `json:"from"`
		To           string `json:"to"`
		Branch       string `json:"branch"`
		SourcePort   string `json:"source_port"`
		SourceHandle string `json:"sourceHandle"`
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
		// Branch port wiring: an edge leaving a condition true/false
		// or classifier category handle gates the downstream node
		// on that branch value (config.branches). The canvas also
		// syncs the gate for display; this is the authoritative copy.
		branch := e.Branch
		if branch == "" {
			branch = e.SourcePort
		}
		if branch == "" && e.SourceHandle != "" && e.SourceHandle != "out" {
			if src := nodes[byID[e.From]]; src.Type == "condition" || src.Type == "classifier" {
				branch = e.SourceHandle
			}
		}
		// Only condition/classifier handles route; typed ports
		// (text/envelope/...) arriving as branch would gate the
		// downstream node on a branch value that never comes.
		if src := nodes[byID[e.From]]; src.Type != "condition" && src.Type != "classifier" {
			branch = ""
		}
		if branch != "" {
			if nodes[to].Config == nil {
				nodes[to].Config = map[string]any{}
			}
			workflow.ApplyBranchGate(nodes[to].Config, branch)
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

var paramPlaceholderRE = regexp.MustCompile(`\{\{param\.([\w-]+)\}\}`)

// unresolvedParamPlaceholders lists {{param.x}} placeholders still
// present in submitted nodes. Imported templates carry them until
// the user fills parameters on the canvas; submitting them raw
// would send the literal placeholder to the model, so run paths
// reject with the missing names instead.
func unresolvedParamPlaceholders(rawNodes []json.RawMessage) []string {
	seen := map[string]bool{}
	var out []string
	for _, rn := range rawNodes {
		for _, m := range paramPlaceholderRE.FindAllSubmatch(rn, -1) {
			name := string(m[1])
			if !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
	}
	sort.Strings(out)
	return out
}
