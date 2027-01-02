package convert

// Package convert is the shared application-layer kernel that
// turns canvas/template/recipe node shapes into a persisted
// workflow (used by the recipes and canvas use cases and by the
// remaining api workflow handlers). It does no HTTP work.
//
// Canvas/template -> persisted workflow conversion. The frontend
// canvas node shape ({id,type,name,x,y,objective,preset}) and the
// contract node shape ({id,type,preset,role,goal,inputs,...}) are
// both accepted and normalized to workflow.Node; policy validation is
// the final gate (fail-closed, structured errors).

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"lever/internal/kernel"
	"lever/internal/policy/policy"
	"lever/internal/workflow/customnode"
	"lever/internal/workflow/workflow"
)

var DefaultPresets = map[string]string{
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

// NormalizeNode converts one raw node (either shape) to workflow.Node.
func NormalizeNode(raw json.RawMessage, idx int) (workflow.Node, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return workflow.Node{}, fmt.Errorf("node %d: %w", idx+1, err)
	}
	nm := NormalizeKeys(m)
	var id, typ, preset, role, goal, name, objective, sideEffect, idem string
	var inputs, config map[string]any
	var permissions, outputs, criteria, depends []string
	var timeoutMs int
	var x, y float64
	var exposed *bool
	GetField(nm, "id", &id)
	GetField(nm, "type", &typ)
	GetField(nm, "preset", &preset)
	GetField(nm, "role", &role)
	GetField(nm, "goal", &goal)
	GetField(nm, "name", &name)
	GetField(nm, "objective", &objective)
	GetField(nm, "sideeffect", &sideEffect)
	GetField(nm, "idempotencykey", &idem)
	GetField(nm, "inputs", &inputs)
	GetField(nm, "config", &config)
	GetField(nm, "permissions", &permissions)
	GetField(nm, "outputs", &outputs)
	GetField(nm, "successcriteria", &criteria)
	GetField(nm, "dependson", &depends)
	GetField(nm, "timeoutms", &timeoutMs)
	GetField(nm, "x", &x)
	GetField(nm, "y", &y)
	GetField(nm, "exposed", &exposed)
	if typ == "" {
		return workflow.Node{}, fmt.Errorf("node %d: type is required", idx+1)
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
	// exposed rides in config (workflow.Node has no field): missing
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
		GetField(nm, k, &v)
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
		preset = DefaultPresets[typ]
	}
	if (typ == "skill" || typ == "mcp") && preset == "" {
		// Name may carry the registry id (canvas label).
		if slug := Slugify(name); slug != "" {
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
			return workflow.Node{}, err
		}
		customKind = kind
		// The definition kind decides the side effect, never the
		// caller's declaration: code/http/subgraph (or an id-only
		// reference whose kind is not in the snapshot) is
		// external/L3; prompt/template/agent are read-only. A
		// declared destructive stays L4.
		if sideEffect != "destructive" {
			switch customKind {
			case customnode.KindPrompt, customnode.KindTemplate, customnode.KindAgent:
				sideEffect = "read_only"
			default:
				sideEffect = "external"
			}
		}
	}
	if sideEffect == "" {
		sideEffect = defaultSideEffect(typ, preset)
	}
	if timeoutMs <= 0 {
		if typ == "timer" || typ == "schedule" || typ == "llm" ||
			(typ == "custom" && (customKind == customnode.KindPrompt ||
				customKind == customnode.KindAgent || customKind == customnode.KindSubgraph)) ||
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
	node := workflow.Node{
		ID: id, Type: kernel.NodeType(typ), Preset: preset, Role: workflow.Role(role),
		Goal: goal, Inputs: inputs, Outputs: outputs, Config: config,
		Permissions: permissions, SuccessCriteria: criteria,
		TimeoutMs: timeoutMs, IdempotencyKey: idem,
		SideEffect: kernel.SideEffect(sideEffect), DependsOn: depends,
	}
	if err := policy.ValidateNode(policy.NodeSpec{
		ID: node.ID, Type: node.Type, Preset: node.Preset, Role: string(node.Role),
		Inputs: node.Inputs, Config: node.Config, Permissions: node.Permissions,
		TimeoutMs: node.TimeoutMs, SideEffect: node.SideEffect, DependsOn: node.DependsOn,
	}); err != nil {
		return workflow.Node{}, err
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
			return "", fmt.Errorf("custom node: preset %q does not match definition snapshot id %q", *preset, def.ID)
		}
		*preset = def.ID
		computed := def.ComputeHash()
		if claimed, ok := config["custom_hash"].(string); ok && claimed != "" && !def.HashMatches(claimed) {
			return "", fmt.Errorf("custom node %s: snapshot hash mismatch (declared %s, actual %s); refused", def.ID, claimed, computed)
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
		if (def.Execution.Kind == customnode.KindPrompt ||
			def.Execution.Kind == customnode.KindAgent) && *role == "" {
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
		return "", fmt.Errorf("custom node: preset/custom_node_id must point at a registered custom node definition")
	}
	config["custom_node_id"] = *preset
	return "", nil
}

func Slugify(s string) string {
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

// Edge is one workflow edge as submitted by canvas/recipe/agent
// callers (branch/source_port/sourceHandle carry condition
// routing). One named type for every BuildWorkflow caller.
type Edge struct {
	From         string `json:"from"`
	To           string `json:"to"`
	Branch       string `json:"branch"`
	SourcePort   string `json:"source_port"`
	SourceHandle string `json:"sourceHandle"`
}

// BuildWorkflow validates nodes+edges into a persisted workflow.
func BuildWorkflow(title, templateID string, rawNodes []json.RawMessage,
	edges []Edge) (*workflow.WorkflowRun, error) {
	if strings.TrimSpace(title) == "" {
		return nil, fmt.Errorf("title must not be empty")
	}
	if len(rawNodes) == 0 || len(rawNodes) > workflow.MaxNodesPerWorkflow {
		return nil, fmt.Errorf("nodes count must be within 1..%d", workflow.MaxNodesPerWorkflow)
	}
	nodes := make([]workflow.Node, 0, len(rawNodes))
	ids := map[string]bool{}
	for i, rn := range rawNodes {
		n, err := NormalizeNode(rn, i)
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
	wfw := RunToDefinition(&workflow.WorkflowRun{ID: "validate", Title: title, Nodes: nodes})
	if err := wfw.Validate(); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	return &workflow.WorkflowRun{
		ID: NewID("wf_"), Title: title, Template: templateID,
		Status: kernel.WorkflowStatusDraft, Nodes: nodes,
		CreatedAt: now, UpdatedAt: now,
	}, nil
}

// RunToDefinition projects a runtime workflow back to its
// definition (status/timestamps dropped). Nodes are the merged
// workflow.Node type, so this is a plain copy (M12 step 3).
func RunToDefinition(w *workflow.WorkflowRun) *workflow.Workflow {
	nodes := make([]workflow.Node, len(w.Nodes))
	copy(nodes, w.Nodes)
	return &workflow.Workflow{ID: w.ID, Title: w.Title, Template: w.Template, Nodes: nodes}
}

// DefinitionToRun instantiates a definition as a draft runtime
// workflow, filling each node's effective side effect exactly as
// the former WorkflowToState conversion did.
func DefinitionToRun(w *workflow.Workflow) *workflow.WorkflowRun {
	nodes := make([]workflow.Node, 0, len(w.Nodes))
	for _, n := range w.Nodes {
		n.SideEffect = n.EffectiveSideEffect()
		nodes = append(nodes, n)
	}
	now := time.Now().UTC()
	return &workflow.WorkflowRun{ID: w.ID, Title: w.Title, Template: w.Template,
		Status: kernel.WorkflowStatusDraft, Nodes: nodes, CreatedAt: now, UpdatedAt: now}
}

var ParamPlaceholderRE = regexp.MustCompile(`\{\{param\.([\w-]+)\}\}`)

// UnresolvedParamPlaceholders lists {{param.x}} placeholders still
// present in submitted nodes. Imported templates carry them until
// the user fills parameters on the canvas; submitting them raw
// would send the literal placeholder to the model, so run paths
// reject with the missing names instead.
func UnresolvedParamPlaceholders(rawNodes []json.RawMessage) []string {
	seen := map[string]bool{}
	var out []string
	for _, rn := range rawNodes {
		for _, m := range ParamPlaceholderRE.FindAllSubmatch(rn, -1) {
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

// NewID returns a prefix + 64-bit random hex id (workflow, node,
// command and cron ids). Moved here from api/auth.go: conversion
// mints workflow ids, and the canvas/recipes use cases mint node
// ids, so the generator sits below both layers.
func NewID(prefix string) string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%s%d", prefix, time.Now().UnixNano())
	}
	return prefix + fmt.Sprintf("%x", buf)
}

// NormalizeKeys lowercases keys and drops underscores so canvas
// (snake_case) and contract (camelCase) node shapes read alike.
func NormalizeKeys(raw map[string]json.RawMessage) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(raw))
	for k, v := range raw {
		nk := strings.ToLower(strings.ReplaceAll(k, "_", ""))
		out[nk] = v
	}
	return out
}

// GetField unmarshals m[key] into dst when present (absent or
// ill-typed fields leave dst untouched).
func GetField[T any](m map[string]json.RawMessage, key string, dst *T) {
	if raw, ok := m[key]; ok {
		_ = json.Unmarshal(raw, dst)
	}
}
