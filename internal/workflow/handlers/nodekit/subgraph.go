package nodekit

import (
	"encoding/json"
	"fmt"
	"lever/internal/infrastructure/errcode"
	"lever/internal/infrastructure/jsonstore"
	"lever/internal/kernel"
	"lever/internal/policy/policy"
	"lever/internal/workflow/customnode"
	"lever/internal/workflow/workflow"
	"path/filepath"
	"strings"
)

const (
	maxLoopIterations = 100
	MaxLoopDepth      = 3
)

// DefaultPresets maps node type -> default preset for subgraph
// nodes that declare none.
var DefaultPresets = map[string]string{
	"llm": "accurate", "tool": "file_list", "file": "file_list",
	"search": "web_search", "fetch": "fetch_url", "browser": "open_page",
	"approval": "approve", "memory": "memory_read", "timer": "delay",
	"schedule": "cron", "prompt": "prompt", "loop": "count",
	"condition_loop": "until", "knowledge": "search",
	"condition": "if_else", "classifier": "classify", "code": "python",
	"template": "render", "aggregator": "aggregate", "assigner": "assign",
	"extractor": "extract", "doc_extract": "extract", "http": "request",
	"start": "start", "end": "end", "dispatch": "dispatch",
}

// SubgraphWorkflow converts config.subgraph (canvas or contract
// shape) into a validated workflow.
func SubgraphWorkflow(node workflow.Node) (*workflow.Workflow, error) {
	raw, ok := node.Config["subgraph"]
	if !ok || raw == nil {
		return nil, fmt.Errorf("container node %s has no subgraph (double-click the node to edit the subgraph)", node.ID)
	}
	blob, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var sg struct {
		Nodes []map[string]any `json:"nodes"`
		Edges []struct {
			From         string `json:"from"`
			To           string `json:"to"`
			Source       string `json:"source"`
			Target       string `json:"target"`
			Branch       string `json:"branch"`
			SourcePort   string `json:"source_port"`
			SourceHandle string `json:"sourceHandle"`
		} `json:"edges"`
	}
	if err := json.Unmarshal(blob, &sg); err != nil {
		return nil, fmt.Errorf("invalid subgraph format: %w", err)
	}
	if len(sg.Nodes) == 0 {
		return nil, fmt.Errorf("container node %s has an empty subgraph", node.ID)
	}
	nodes := make([]workflow.Node, 0, len(sg.Nodes))
	byID := map[string]int{}
	for i, m := range sg.Nodes {
		str := func(k string) string { s, _ := m[k].(string); return s }
		typ := str("type")
		preset := str("preset")
		role := str("role")
		if typ != "custom" && policy.Roles[preset] {
			if role == "" {
				role = preset
			}
			preset = ""
		}
		if preset == "" {
			preset = DefaultPresets[typ]
		}
		if (typ == "llm" || typ == "dispatch") && role == "" {
			role = "researcher"
		}
		inputs, _ := m["inputs"].(map[string]any)
		if inputs == nil {
			inputs = map[string]any{}
		}
		config, _ := m["config"].(map[string]any)
		if config == nil {
			config = map[string]any{}
		}
		objective := FirstNonEmpty(str("objective"), str("prompt"))
		goal := str("goal")
		if typ == "prompt" && objective != "" {
			if _, ok := config["prompt"]; !ok {
				config["prompt"] = objective
			}
			if goal == "" {
				goal = str("name")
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
			if typ == "dispatch" {
				if _, ok := config["objective"]; !ok {
					config["objective"] = objective
				}
				if role != "" {
					if _, ok := config["role"]; !ok {
						config["role"] = role
					}
				}
			}
		}
		// Same hand-authored parameter contract as the top level:
		// config is canonical, handlers read inputs.
		workflow.LiftConfigInputs(config, inputs)
		if role == "" {
			if r, ok := config["role"].(string); ok && policy.Roles[r] {
				role = r
			}
		}
		id := str("id")
		if id == "" {
			id = fmt.Sprintf("n%d", i+1)
		}
		var depends []string
		if arr, ok := m["depends_on"].([]any); ok {
			for _, d := range arr {
				if s, ok := d.(string); ok {
					depends = append(depends, s)
				}
			}
		}
		sideEffect := str("side_effect")
		if typ == "custom" {
			// The definition kind decides, never the declared
			// side_effect (mirrors policy): prompt/template/agent
			// read-only, code/http/subgraph/unknown external.
			switch customnode.KindOfSnapshot(config["custom_definition"]) {
			case customnode.KindPrompt, customnode.KindTemplate, customnode.KindAgent:
				sideEffect = "read_only"
			default:
				sideEffect = "external"
			}
		}
		if sideEffect == "" {
			sideEffect = "read_only"
			switch typ {
			case "browser", "mcp", "skill", "code", "http":
				sideEffect = "external"
			case "file", "tool":
				if preset != "file_list" && preset != "file_read" && preset != "file_walk" {
					sideEffect = "write"
				}
			}
		}
		timeout := 0
		if v, ok := m["timeout_ms"].(float64); ok {
			timeout = int(v)
		}
		byID[id] = len(nodes)
		nodes = append(nodes, workflow.Node{
			ID: id, Type: workflow.NodeType(typ), Preset: preset,
			Role: workflow.Role(role), Goal: goal, Inputs: inputs,
			Config: config, TimeoutMs: timeout,
			SideEffect: workflow.SideEffect(sideEffect), DependsOn: depends,
		})
	}
	for _, e := range sg.Edges {
		if e.From == "" {
			e.From = e.Source
		}
		if e.To == "" {
			e.To = e.Target
		}
		to, ok := byID[e.To]
		if !ok {
			return nil, fmt.Errorf("subgraph edge points to unknown node %q", e.To)
		}
		if _, ok := byID[e.From]; !ok {
			return nil, fmt.Errorf("subgraph edge comes from unknown node %q", e.From)
		}
		if e.From == e.To {
			return nil, fmt.Errorf("subgraph node %q cannot self-loop", e.From)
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
		branch := e.Branch
		if branch == "" {
			branch = e.SourcePort
		}
		if branch == "" && e.SourceHandle != "" && e.SourceHandle != "out" {
			if src := nodes[byID[e.From]]; src.Type == workflow.NodeCondition || src.Type == workflow.NodeClassifier {
				branch = e.SourceHandle
			}
		}
		if branch != "" {
			if nodes[to].Config == nil {
				nodes[to].Config = map[string]any{}
			}
			workflow.ApplyBranchGate(nodes[to].Config, branch)
		}
	}
	wf := &workflow.Workflow{ID: "subgraph_" + node.ID, Title: node.ID, Nodes: nodes}
	if err := wf.Validate(); err != nil {
		return nil, err
	}
	return wf, nil
}

// InnerPolicyNeed is one inner node/round that needs a human.
type InnerPolicyNeed struct {
	Round    int    `json:"round"`
	NodeID   string `json:"node_id"`
	Reason   string `json:"reason"`
	ReasonEN string `json:"reason_en,omitempty"`
}

// innerNodeDecision judges one inner node for one round with the
// full permission-mode policy (mode + whitelist + workspace-outside
// + secret paths), not the legacy level-only Decide. Batch
// strictness on top: in approval mode a write/external inner node
// needs the batch card even where a single top-level node would be
// exempt (write code / move), because one approval here covers
// every round. Readonly denies write operations outright — a
// container approval can never override it. L4 stays forbidden.
func (a *Deps) InnerNodeDecision(n workflow.Node, inject map[string]any) policy.Decision {
	inputs := map[string]any{}
	for k, v := range n.Inputs {
		inputs[k] = v
	}
	for k, v := range inject {
		inputs[k] = v
	}
	cfg := map[string]any{}
	for k, v := range n.Config {
		if k != "approved" {
			cfg[k] = v
		}
	}
	sn := workflow.Node{
		ID: n.ID, Type: kernel.NodeType(n.Type), Preset: n.Preset,
		Role: n.Role, Goal: n.Goal, Inputs: inputs,
		Config: cfg, SideEffect: kernel.SideEffect(n.EffectiveSideEffect()),
		Permissions: n.Permissions,
	}
	dataDir, workspace := "", ""
	if a != nil {
		dataDir, workspace = a.DataDir, a.Workspace
	}
	perms := policy.LoadPermissions(dataDir)
	if legacy := policy.Decide(SpecOf(sn)); legacy.Level >= policy.L4 {
		return policy.Decision{Allow: false, NeedApproval: false, Level: policy.L4,
			Reason:   "denied: 子图节点 " + n.ID + " 是 L4 破坏性操作，禁止执行",
			ReasonEN: "denied: subgraph node " + n.ID + " is an L4 destructive action and must not execute"}
	}
	dec := policy.DecideWithPermissionsInWorkspace(SpecOf(sn), perms, workspace)

	// Write-capable sub-agent roles inside the loop.
	role := string(n.Role)
	if role == "" {
		role, _ = cfg["role"].(string)
	}
	writeRole := (n.Type == workflow.NodeDispatch || n.Type == workflow.NodeLLM) &&
		(role == "writer" || role == "coder" || role == "operator")
	if writeRole {
		switch perms.Mode {
		case policy.ModeReadonly:
			return policy.Decision{Allow: false, Level: policy.L4,
				Reason:   "denied: 只读模式禁止写角色 " + role + "（子图节点 " + n.ID + "）",
				ReasonEN: "denied: read-only mode forbids write role " + role + " (subgraph node " + n.ID + ")"}
		case policy.ModeFull:
			// full access: allowed below
		default:
			if dec.Allow {
				dec = policy.Decision{Allow: false, NeedApproval: true, Level: policy.L2,
					Reason:   "子图写角色 " + role + " 需批量审批（节点 " + n.ID + "）",
					ReasonEN: "Subgraph write role " + role + " needs batch approval (node " + n.ID + ")"}
			}
		}
		return dec
	}

	if dec.Allow && perms.Mode == policy.ModeApproval &&
		n.EffectiveSideEffect() != workflow.SideEffectReadOnly {
		action := policy.ActionOf(SpecOf(sn))
		if action != "read" && action != "search" && action != "web_read" &&
			!perms.WhitelistedPath(action, policy.NodePath(SpecOf(sn))) &&
			!strings.Contains(dec.Reason, "白名单") {
			return policy.Decision{Allow: false, NeedApproval: true, Level: policy.L2,
				Reason:   "循环内层" + action + "操作需批量审批（节点 " + n.ID + "）",
				ReasonEN: "Loop inner " + action + " action needs batch approval (node " + n.ID + ")"}
		}
	}
	return dec
}

// scanInnerPolicy judges every remaining round's inner nodes.
// Returns a terminal envelope for denied nodes, or the list of
// approval needs (empty = may run / batch-approved).
func (a *Deps) ScanInnerPolicy(sub *workflow.Workflow, rounds int, items []any,
	inputs map[string]any, depth, fromRound int, approved bool) (*workflow.Envelope, []InnerPolicyNeed) {
	var needs []InnerPolicyNeed
	for i := fromRound; i < rounds; i++ {
		inject := LoopInject(i, items, inputs, depth)
		for _, n := range sub.Nodes {
			dec := a.InnerNodeDecision(n, inject)
			// Same Gate as the outer node chain (ADR-0008), with
			// no auto-approve ceiling: one batch approval covers
			// every round, so nothing inside auto-approves. The
			// container approval is the covering pin (batch hash
			// + scheduler content hash); a deny (L4/readonly)
			// stands even when the container was approved.
			verdict, reason := policy.Gate(dec, policy.GateOptions{
				AutoMaxLevel: -1, Approved: approved})
			_, reasonModel := policy.GateModel(dec, policy.GateOptions{
				AutoMaxLevel: -1, Approved: approved})
			switch verdict {
			case policy.VerdictDeny:
				return FailedWF(errcode.PolicyDenied, reasonModel, ""), nil
			case policy.VerdictNeedApproval:
				needs = append(needs, InnerPolicyNeed{
					Round: i + 1, NodeID: n.ID, Reason: reason, ReasonEN: reasonModel})
			}
		}
	}
	return nil, needs
}

func LoopInject(i int, items []any, inputs map[string]any, depth int) map[string]any {
	inject := map[string]any{
		"_iteration":  i + 1,
		"iteration":   i + 1,
		"_loop_depth": depth + 1,
		"_loop_input": inputs["objective"],
	}
	if items != nil && i < len(items) {
		inject["_item"] = items[i]
		inject["item"] = items[i]
	}
	if stack := PromptStackIn(inputs); len(stack) > 0 {
		inject["_prompt_stack"] = stack
	}
	for _, k := range []string{"_workflow_id", "_parent_task_id"} {
		if v, ok := inputs[k]; ok {
			inject[k] = v
		}
	}
	return inject
}

type LoopProgressRecord struct {
	Completed int      `json:"completed"`
	Summaries []string `json:"summaries,omitempty"`
	Items     []any    `json:"items,omitempty"`
}

func (a *Deps) LoadLoopProgress(key string) *LoopProgressRecord {
	if a == nil {
		return nil
	}
	a.loopMu.Lock()
	defer a.loopMu.Unlock()
	if a.loopProgress == nil {
		a.loopProgress = map[string]*LoopProgressRecord{}
		if a.DataDir != "" {
			_ = jsonstore.Read(filepath.Join(a.DataDir, "loop-progress.json"), &a.loopProgress)
			if a.loopProgress == nil {
				a.loopProgress = map[string]*LoopProgressRecord{}
			}
		}
	}
	if rec, ok := a.loopProgress[key]; ok {
		cp := *rec
		cp.Summaries = append([]string(nil), rec.Summaries...)
		cp.Items = append([]any(nil), rec.Items...)
		return &cp
	}
	return nil
}

func (a *Deps) SaveLoopProgress(key string, rec *LoopProgressRecord) {
	if a == nil {
		return
	}
	a.loopMu.Lock()
	defer a.loopMu.Unlock()
	if a.loopProgress == nil {
		a.loopProgress = map[string]*LoopProgressRecord{}
	}
	if rec == nil {
		delete(a.loopProgress, key)
	} else {
		cp := *rec
		a.loopProgress[key] = &cp
	}
	if a.DataDir == "" {
		return
	}
	path := filepath.Join(a.DataDir, "loop-progress.json")
	defer jsonstore.Lock(path)()
	_ = jsonstore.Write(path, a.loopProgress, jsonstore.Compact)
}

func CloneSubgraph(wf *workflow.Workflow, inject map[string]any) *workflow.Workflow {
	nodes := make([]workflow.Node, len(wf.Nodes))
	for i, n := range wf.Nodes {
		inputs := map[string]any{}
		for k, v := range n.Inputs {
			inputs[k] = DeepCopyValue(v)
		}
		delete(inputs, "_approved")
		delete(inputs, "_loop_depth")
		for k, v := range inject {
			inputs[k] = v // runtime injection always wins
		}
		n.Inputs = inputs
		// Deep-copy Config too: writing approved into a shared
		// map polluted the original subgraph for later rounds.
		if n.Config != nil {
			cfg := make(map[string]any, len(n.Config))
			for k, v := range n.Config {
				cfg[k] = DeepCopyValue(v)
			}
			n.Config = cfg
		}
		n.DependsOn = append([]string(nil), n.DependsOn...)
		nodes[i] = n
	}
	return &workflow.Workflow{ID: wf.ID, Title: wf.Title, Nodes: nodes}
}

func DeepCopyValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, vv := range t {
			out[k] = DeepCopyValue(vv)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, vv := range t {
			out[i] = DeepCopyValue(vv)
		}
		return out
	case []string:
		return append([]string(nil), t...)
	case []map[string]any:
		out := make([]map[string]any, len(t))
		for i, m := range t {
			out[i] = DeepCopyValue(m).(map[string]any)
		}
		return out
	default:
		return v
	}
}

// ResolveCustomDefinition returns the definition to execute: the
// hash-pinned snapshot in config when present (tamper = failure),
// otherwise the current library entry named by preset/custom_node_id.
func ResolveCustomDefinition(deps *Deps, node workflow.Node) (*customnode.Definition, *workflow.Envelope) {
	if snap, present := node.Config["custom_definition"]; present && snap != nil {
		def, err := customnode.FromSnapshot(snap)
		if err != nil {
			return nil, FailedWF(errcode.CustomNodeBadSnapshot, "Custom node definition snapshot is invalid: "+err.Error(), "")
		}
		if node.Preset != "" && node.Preset != def.ID {
			return nil, FailedWF(errcode.CustomNodeIDMismatch,
				fmt.Sprintf("Custom node preset %q does not match definition snapshot id %q", node.Preset, def.ID), "")
		}
		// Hash pin is mandatory (R04-17): a snapshot without
		// custom_hash was never pinned by the library/import path,
		// so executing it would run an unverified definition.
		claimed, ok := node.Config["custom_hash"].(string)
		if !ok || claimed == "" {
			return nil, FailedWF(errcode.CustomNodeHashMissing,
				"Custom node snapshot lacks the custom_hash pin and was refused (drag it in again from the node library)", "")
		}
		if !def.HashMatches(claimed) {
			return nil, FailedWF(errcode.CustomNodeHashMismatch,
				"Custom node snapshot hash mismatch; execution refused (the definition may have been tampered with — drag it in again from the node library)", "")
		}
		def.Hash = def.ComputeHash()
		// Review gate (v0.31): the owner's own definitions run
		// freely; an external definition (agent/imported) runs
		// only after one owner review of this exact hash, which
		// the library entry records.
		if lib, err := customnode.Get(deps.DataDir, def.ID); err == nil &&
			lib.ComputeHash() == def.Hash {
			if lib.NeedsReview() {
				return nil, FailedWF(errcode.CustomNodePendingReview,
					"External custom node \""+def.Name+"\" must pass one owner review before it can run",
					"Review and approve the definition in the canvas node library custom-node pending list, or delete it")
			}
			return def, nil
		}
		if def.CreatedBy == "agent" || def.CreatedBy == "import" {
			return nil, FailedWF(errcode.CustomNodePendingReview,
				"External custom node \""+def.Name+"\" is not reviewed yet; running it was refused",
				"Import it into the node library and approve it in the pending list first, or delete the node")
		}
		return def, nil
	}
	id := node.Preset
	if id == "" {
		id, _ = node.Config["custom_node_id"].(string)
	}
	if id == "" {
		return nil, FailedWF(errcode.CustomNodeMissingID, "Custom node is missing preset/custom_node_id", "")
	}
	def, err := customnode.Get(deps.DataDir, id)
	if err != nil {
		return nil, FailedWF(errcode.CustomNodeNotFound,
			"Custom node definition "+id+" is not in the node library (it may have been deleted): "+err.Error(),
			"Re-register the definition, or drag in a snapshotted node from the node library again")
	}
	if def.NeedsReview() {
		return nil, FailedWF(errcode.CustomNodePendingReview,
			"External custom node \""+def.Name+"\" must pass one owner review before it can run",
			"Review and approve the definition in the canvas node library custom-node pending list, or delete it")
	}
	return def, nil
}

// nodePolicy resolves the executor policy of one node for both
// driving executors (outer scheduler path and inner subgraph
// Executor.PolicyFor). Custom nodes take timeout/retries from
// their definition — snapshot or library entry alike; a
// definition that fails to resolve gets no policy and the
// handler returns its deterministic refusal envelope. Every
// other type uses the workflow default (config.retries).
func (a *Deps) NodePolicy(node workflow.Node) workflow.ExecutionPolicy {
	if node.Type != workflow.NodeCustom {
		return workflow.PolicyForNode(node)
	}
	def, fail := ResolveCustomDefinition(a, node)
	if fail != nil {
		return workflow.ExecutionPolicy{}
	}
	p := workflow.ExecutionPolicy{Retries: def.Retries}
	if def.Retries > 0 {
		p.AttemptsKey = "custom_attempts"
	}
	if def.TimeoutMs > 0 {
		p.AttemptTimeoutMs = def.TimeoutMs
		p.TimeoutCode = workflow.ErrCodeCustomNodeTimeout
		p.TimeoutSummary = fmt.Sprintf(
			"Custom node \"%s\" exceeded timeout_ms=%d", def.Name, def.TimeoutMs)
		p.TimeoutHint = "Raise timeout_ms in the definition, or optimise the inner execution"
		p.TimeoutData = map[string]any{
			"custom_node_id":   def.ID,
			"custom_node_name": def.Name,
			"custom_hash":      def.Hash,
		}
	}
	return p
}
