// Package customnodes holds the custom node handler, delegating to the llm/code/http/dispatch categories.
package customnodes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"lever/internal/infrastructure/errcode"
	"lever/internal/workflow/customnode"
	"lever/internal/workflow/handlers/datanodes"
	"lever/internal/workflow/handlers/dispatchnodes"
	"lever/internal/workflow/handlers/modelnodes"
	"lever/internal/workflow/handlers/nodekit"
	"lever/internal/workflow/workflow"
)

// Handlers is the custom category's handler set; the delegate
// categories are built over the same shared Deps.
type Handlers struct {
	deps     *nodekit.Deps
	llm      *modelnodes.Handlers
	data     *datanodes.Handlers
	dispatch *dispatchnodes.Handlers
}

// New builds the custom handler set over deps, wiring the
// delegate categories (prompt->llm, code, http, agent->dispatch).
func New(deps *nodekit.Deps) *Handlers {
	return &Handlers{deps: deps, llm: modelnodes.New(deps),
		data: datanodes.New(deps), dispatch: dispatchnodes.New(deps)}
}

// collectCustomInputs merges declared-field values from, in order
// of precedence: bound node inputs, canvas-filled config.inputs,
// definition defaults. Required fields must end up non-empty;
// values are coerced to their declared types.
func collectCustomInputs(def *customnode.Definition, node workflow.Node,
	inputs map[string]any) (map[string]any, *workflow.Envelope) {
	filled, _ := node.Config["inputs"].(map[string]any)
	out := map[string]any{}
	for _, f := range def.Inputs {
		v, present := inputs[f.Name]
		if !present || v == nil || v == "" {
			if fv, ok := filled[f.Name]; ok && fv != nil && fv != "" {
				v, present = fv, true
			}
		}
		if !present || v == nil || v == "" {
			if f.Default != nil {
				v, present = f.Default, true
			}
		}
		if !present || v == nil || v == "" {
			if f.Required {
				return nil, nodekit.FailedWF(errcode.CustomNodeMissingInput,
					fmt.Sprintf("Custom node \"%s\" is missing required input %q", def.Name, f.Name),
					"Fill it in the node parameters, or wire an upstream node and bind {{"+"node.data."+f.Name+"}}")
			}
			continue
		}
		coerced, err := customnode.CoerceValue(f, v)
		if err != nil {
			return nil, nodekit.FailedWF(errcode.CustomNodeBadInput, err.Error(), "")
		}
		out[f.Name] = coerced
	}
	return out, nil
}

// collectCustomParams merges declared-parameter values with the
// same precedence shape as inputs: bound inputs (inputs.params map
// first, then a flat inputs.<name> binding), canvas-filled
// config.params, definition defaults. Required params must end up
// non-empty; values are coerced (select membership included).
func collectCustomParams(def *customnode.Definition, node workflow.Node,
	inputs map[string]any) (map[string]any, *workflow.Envelope) {
	filled, _ := node.Config["params"].(map[string]any)
	bound, _ := inputs["params"].(map[string]any)
	out := map[string]any{}
	for _, p := range def.Params {
		v, present := bound[p.Name]
		if !present || v == nil || v == "" {
			v, present = inputs[p.Name]
		}
		if !present || v == nil || v == "" {
			if fv, ok := filled[p.Name]; ok && fv != nil && fv != "" {
				v, present = fv, true
			}
		}
		if !present || v == nil || v == "" {
			if p.Default != nil {
				v, present = p.Default, true
			}
		}
		if !present || v == nil || v == "" {
			if p.Required {
				return nil, nodekit.FailedWF(errcode.CustomNodeMissingParam,
					fmt.Sprintf("Custom node \"%s\" is missing required parameter %q", def.Name, p.Name),
					"Fill in this parameter in the node parameter panel")
			}
			continue
		}
		coerced, err := customnode.CoerceParamValue(p, v)
		if err != nil {
			return nil, nodekit.FailedWF(errcode.CustomNodeBadParam, err.Error(), "")
		}
		out[p.Name] = coerced
	}
	return out, nil
}

var customPlaceholderRE = regexp.MustCompile(
	`\{\{\s*([A-Za-z][A-Za-z0-9_]*(?:\.[A-Za-z][A-Za-z0-9_]*)?)\s*\}\}`)

// renderCustomTemplate substitutes {{field}} placeholders with the
// collected input values and {{param.x}} with parameter values.
// Unknown placeholders are left verbatim (they may be workflow
// bindings resolved elsewhere, e.g. {{_item}} in a loop) and
// reported.
func renderCustomTemplate(tpl string, values, params map[string]any) (string, []string) {
	var unknown []string
	out := customPlaceholderRE.ReplaceAllStringFunc(tpl, func(m string) string {
		name := customPlaceholderRE.FindStringSubmatch(m)[1]
		if strings.HasPrefix(name, "param.") {
			if v, ok := params[strings.TrimPrefix(name, "param.")]; ok {
				return nodekit.Stringify(v)
			}
			unknown = append(unknown, name)
			return m
		}
		if v, ok := values[name]; ok {
			return nodekit.Stringify(v)
		}
		unknown = append(unknown, name)
		return m
	})
	return out, unknown
}

// custom is one attempt of a custom node via its delegate
// handler: pure execution only. The definition's timeout_ms /
// retries are executor policy now (workflow.RunHandler, resolved
// by nodePolicy below), same lifecycle as every builtin node;
// deterministic refusals and approval waits are never retried
// (workflow.RetryableCode). The attempt index arrives via
// inputs[workflow.AttemptInputKey] for the agent delegate's
// fresh-task-per-retry identity.
func (h *Handlers) Custom(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	def, fail := nodekit.ResolveCustomDefinition(h.deps, node)
	if fail != nil {
		return fail, nil
	}
	values, fail := collectCustomInputs(def, node, inputs)
	if fail != nil {
		return fail, nil
	}
	params, fail := collectCustomParams(def, node, inputs)
	if fail != nil {
		return fail, nil
	}
	// Approval re-check for the id-only path: the policy gate saw
	// no snapshot and already required L3, but if AutoMaxLevel let
	// it through, code/http delegates still demand nodekit.ApprovedAttempt —
	// which reads config.approved, set only by a real approval.
	// Nothing to add here; the delegates enforce it.
	attempt := 0
	if v, ok := inputs[workflow.AttemptInputKey].(int); ok {
		attempt = v
	}
	env, err := h.executeCustomOnce(ctx, def, node, inputs, values, params, attempt)
	if env == nil {
		return nil, err
	}
	return mapCustomOutputs(def, env), err
}

// executeCustomOnce is one attempt of the delegate dispatch.
func (h *Handlers) executeCustomOnce(ctx context.Context, def *customnode.Definition,
	node workflow.Node, inputs, values, params map[string]any,
	attempt int) (*workflow.Envelope, error) {
	switch def.Execution.Kind {
	case customnode.KindPrompt:
		objective, _ := renderCustomTemplate(def.Execution.Prompt, values, params)
		sub := node
		sub.Type = workflow.NodeLLM
		sub.Preset = "accurate"
		sub.Role = workflow.Role(def.Execution.Role)
		if node.Role != "" {
			sub.Role = node.Role
		}
		if sub.Goal == "" {
			sub.Goal = def.Name
		}
		subInputs := map[string]any{"objective": objective}
		for _, k := range []string{"_upstream", "_prompt_stack", "_workflow_id"} {
			if v, ok := inputs[k]; ok {
				subInputs[k] = v
			}
		}
		for k, v := range values {
			subInputs[k] = v
		}
		for k, v := range params {
			subInputs[k] = v
		}
		subInputs["params"] = params
		subInputs["param"] = params // {{param.x}} lookup alias
		return h.llm.LLM(ctx, sub, subInputs)
	case customnode.KindAgent:
		return h.customAgent(ctx, def, node, inputs, values, params, attempt)
	case customnode.KindTemplate:
		rendered, unknown := renderCustomTemplate(def.Execution.Prompt, values, params)
		data := map[string]any{"output": rendered, "text": rendered}
		if len(unknown) > 0 {
			data["_custom_missing_placeholders"] = unknown
		}
		return workflow.OKEnvelope(nodekit.Summary("Template rendered"), data, nil), nil
	case customnode.KindCode:
		sub := node
		sub.Type = workflow.NodeCode
		sub.Preset = def.Execution.Language
		sub.Config = cloneConfig(node.Config)
		sub.Config["code"] = def.Execution.Code
		sub.Config["language"] = def.Execution.Language
		// stdin JSON = declared inputs + params (flat, plus the
		// params map; names cannot collide by validation).
		subInputs := map[string]any{}
		for k, v := range values {
			subInputs[k] = v
		}
		for k, v := range params {
			subInputs[k] = v
		}
		if len(def.Params) > 0 {
			subInputs["params"] = params
			subInputs["param"] = params
		}
		if v, ok := inputs["_upstream"]; ok {
			subInputs["upstream"] = v
		}
		if v, ok := inputs["_approved"]; ok {
			subInputs["_approved"] = v
		}
		return h.data.Code(ctx, sub, subInputs)
	case customnode.KindHTTP:
		urlText, _ := renderCustomTemplate(def.Execution.URL, values, params)
		bodyText, _ := renderCustomTemplate(def.Execution.Body, values, params)
		sub := node
		sub.Type = workflow.NodeHTTP
		sub.Preset = "request"
		sub.Config = cloneConfig(node.Config)
		sub.Config["url"] = urlText
		sub.Config["method"] = def.Execution.Method
		sub.Config["body"] = bodyText
		if len(def.Execution.Headers) > 0 {
			headers := map[string]any{}
			for k, v := range def.Execution.Headers {
				rendered, _ := renderCustomTemplate(v, values, params)
				headers[k] = rendered
			}
			sub.Config["headers"] = headers
		} else {
			delete(sub.Config, "headers")
		}
		// allow_private must come from an approved node config,
		// never from the definition; cloneConfig already carries
		// the node's own flag and the approval gate covered it.
		subInputs := map[string]any{}
		if v, ok := inputs["_approved"]; ok {
			subInputs["_approved"] = v
		}
		return h.data.HTTP(ctx, sub, subInputs)
	case customnode.KindSubgraph:
		return h.customSubgraph(ctx, def, node, inputs, values, params)
	default:
		return nodekit.FailedWF(errcode.CustomNodeBadKind, "Custom node execution kind not supported: "+def.Execution.Kind, ""), nil
	}
}

// customAgent delegates to the dispatch handler: one disposable
// sub-agent whose objective is the rendered task template. Role
// comes from the definition (node role overrides, as with prompt).
func (h *Handlers) customAgent(ctx context.Context, def *customnode.Definition,
	node workflow.Node, inputs, values, params map[string]any,
	attempt int) (*workflow.Envelope, error) {
	objective, _ := renderCustomTemplate(def.Execution.Prompt, values, params)
	role := def.Execution.Role
	if node.Role != "" {
		role = string(node.Role)
	}
	sub := node
	sub.Type = workflow.NodeDispatch
	sub.Preset = "dispatch"
	sub.Role = workflow.Role(role)
	sub.Goal = def.Name
	if attempt > 0 {
		// Fresh dispatch task per retry: the idempotency key
		// includes the node id, so a retry must not reuse the
		// failed task.
		sub.ID = fmt.Sprintf("%s#retry%d", node.ID, attempt)
	}
	sub.Config = map[string]any{
		"objective": objective,
		"role":      role,
		"title":     def.Name,
	}
	if nodekit.BoolIn(node.Config, "approved") {
		sub.Config["approved"] = true
	}
	if def.TimeoutMs > 0 {
		sub.Config["timeout_ms"] = def.TimeoutMs
	}
	if v, ok := inputs["_parent_task_id"]; ok {
		sub.Config["parent_id"] = v
	}
	subInputs := map[string]any{"objective": objective, "role": role}
	for k, v := range values {
		subInputs[k] = v
	}
	for k, v := range params {
		subInputs[k] = v
	}
	subInputs["params"] = params
	subInputs["param"] = params // {{param.x}} lookup alias
	for _, k := range []string{"_upstream", "_workflow_id", "_parent_task_id",
		"_approved", "_item", "item", "_iteration", "iteration", "_prompt_stack"} {
		if v, ok := inputs[k]; ok {
			subInputs[k] = v
		}
	}
	return h.dispatch.Dispatch(ctx, sub, subInputs)
}

// customSubgraph runs a package node's inner workflow through the
// same path as a loop container round: nodekit.SubgraphWorkflow conversion,
// scanInnerPolicy pre-judgement (denied fails, approval needs
// suspend with a needs_approval envelope, L4/readonly never
// overridden by the container approval), nodekit.CloneSubgraph injection,
// executor.Run. Collected inputs+params are injected into inner
// node inputs (absent keys only, so explicit inner bindings win;
// end/aggregator keep their collection semantics and receive only
// internal keys).
func (h *Handlers) customSubgraph(ctx context.Context, def *customnode.Definition,
	node workflow.Node, inputs, values, params map[string]any) (*workflow.Envelope, error) {
	depth := 0
	if v, ok := nodekit.NumIn(inputs, "_loop_depth"); ok {
		depth = int(v)
	}
	if depth >= nodekit.MaxLoopDepth {
		return nodekit.FailedWF(errcode.SubgraphTooDeep,
			fmt.Sprintf("Package/loop nesting exceeds %d levels", nodekit.MaxLoopDepth), ""), nil
	}
	if h.deps == nil || h.deps.InnerExecutor() == nil {
		return nodekit.FailedWF(errcode.ExecutorUnavailable, "Executor is not ready", ""), nil
	}
	w := def.Execution.Workflow
	nodesAny := make([]any, 0, len(w.Nodes))
	for _, n := range w.Nodes {
		nodesAny = append(nodesAny, nodekit.DeepCopyValue(n))
	}
	edgesAny := make([]any, 0, len(w.Edges))
	for _, e := range w.Edges {
		edgesAny = append(edgesAny, nodekit.DeepCopyValue(e))
	}
	pseudo := node
	pseudo.Config = map[string]any{
		"subgraph": map[string]any{"nodes": nodesAny, "edges": edgesAny},
	}
	sub, err := nodekit.SubgraphWorkflow(pseudo)
	if err != nil {
		return nodekit.FailedWF(errcode.BadSubgraph, "Package inner workflow is invalid: "+err.Error(),
			"Open this package definition in the node library and check the inner canvas"), nil
	}
	// Inject collected inputs+params (absent-fill) before the
	// policy scan so inner decisions see the real values.
	inject := map[string]any{}
	for k, v := range values {
		inject[k] = v
	}
	for k, v := range params {
		inject[k] = v
	}
	if len(def.Params) > 0 {
		inject["params"] = params
		inject["param"] = params // {{param.x}} lookup alias
	}
	for i := range sub.Nodes {
		if sub.Nodes[i].Inputs == nil {
			sub.Nodes[i].Inputs = map[string]any{}
		}
		if sub.Nodes[i].Type == workflow.NodeEnd ||
			sub.Nodes[i].Type == workflow.NodeAggregator {
			continue // collection semantics: no public injection
		}
		for k, v := range inject {
			if _, present := sub.Nodes[i].Inputs[k]; !present {
				sub.Nodes[i].Inputs[k] = v
			}
		}
	}
	approved := nodekit.BoolIn(node.Config, "approved") || nodekit.BoolIn(inputs, "_approved")
	scanInputs := map[string]any{}
	for _, k := range []string{"objective", "_workflow_id", "_parent_task_id", "_prompt_stack"} {
		if v, ok := inputs[k]; ok {
			scanInputs[k] = v
		}
	}
	if denied, needs := h.deps.ScanInnerPolicy(sub, 1, nil, scanInputs, depth, 0, approved); denied != nil {
		return denied, nil
	} else if len(needs) > 0 && !approved {
		var lines []string
		for _, nd := range needs {
			lines = append(lines, fmt.Sprintf("Node %s: %s", nd.NodeID, innerReasonEN(nd)))
		}
		env := workflow.ApprovalEnvelope(
			nodekit.Summary(fmt.Sprintf("Package \"%s\" has %d inner actions needing approval: %s",
				def.Name, len(needs), strings.Join(lines, "; "))),
			"Approve this package node in the approval centre and re-run (approval covers the listed inner actions)")
		env.Data = map[string]any{
			"error_code": errcode.NeedsApproval, "inner_needs": needs,
		}
		return env, nil
	}
	forced := map[string]any{"_loop_depth": depth + 1}
	for _, k := range []string{"_workflow_id", "_parent_task_id", "_prompt_stack"} {
		if v, ok := inputs[k]; ok {
			forced[k] = v
		}
	}
	cloned := nodekit.CloneSubgraph(sub, forced)
	// Deterministic inner workflow id: same package + same
	// inputs/params dedups committed inner side effects on an
	// approval re-run; different inputs never collide.
	raw, _ := json.Marshal(map[string]any{
		"hash": def.Hash, "values": values, "params": params,
	})
	sum := sha256.Sum256(raw)
	cloned.ID = fmt.Sprintf("pkg_%s_%s", node.ID, hex.EncodeToString(sum[:])[:16])
	cloned.Title = def.Name
	opts := workflow.RunOptions{}
	if approved {
		opts.ApprovedNodes = map[string]bool{}
		for j := range cloned.Nodes {
			if cloned.Nodes[j].Config == nil {
				cloned.Nodes[j].Config = map[string]any{}
			}
			cloned.Nodes[j].Config["approved"] = true
			if cloned.Nodes[j].Type == workflow.NodeApproval {
				opts.ApprovedNodes[cloned.Nodes[j].ID] = true
			}
		}
	} else {
		for j := range cloned.Nodes {
			delete(cloned.Nodes[j].Config, "approved")
		}
	}
	res, err := h.deps.InnerExecutor().Run(ctx, cloned, opts)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nodekit.FailedWF(errcode.SubgraphFailed, "Package inner workflow failed: "+err.Error(), ""), nil
	}
	innerSummaries := map[string]any{}
	for id, env := range res.Results {
		if env != nil {
			innerSummaries[id] = env.Summary
		}
	}
	switch res.Status {
	case workflow.RunWaitingApproval:
		env := workflow.ApprovalEnvelope(
			nodekit.Summary(fmt.Sprintf("Package \"%s\" inner workflow is waiting for approval (node %s)", def.Name, res.WaitingNode)),
			"Approve this package node in the approval centre and re-run")
		env.Data = map[string]any{
			"error_code": errcode.NeedsApproval, "inner_node": res.WaitingNode,
			"inner_summaries": innerSummaries,
		}
		return env, nil
	case workflow.RunCompleted:
		// fall through to output mapping below
	default:
		code := errcode.SubgraphFailed
		if res.Status == workflow.RunCancelled {
			code = errcode.SubgraphCancelled
		} else if res.Status == workflow.RunUnknown {
			code = errcode.SubgraphUnknown
		}
		_, text := nodekit.IterationSummary(res)
		env := nodekit.FailedWF(code,
			nodekit.Summary(fmt.Sprintf("Package \"%s\" inner workflow %s", def.Name, res.Status)),
			"See the failed node's reason in inner_summaries / detail")
		env.Data["inner_summaries"] = innerSummaries
		env.Data["detail"] = nodekit.TruncateStr(text, 4000)
		// Surface the first inner failure's identity.
		ids := make([]string, 0, len(res.Results))
		for id := range res.Results {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			if e := res.Results[id]; e != nil && e.Status == workflow.StatusFailed {
				env.Data["inner_node"] = id
				if c, ok := e.Data["error_code"].(string); ok && c != "" {
					env.Data["inner_error_code"] = c
				}
				break
			}
		}
		return env, nil
	}
	// Output mapping: sink-node data first, end-node collected data
	// overrides (the end node is the package's declared exit), then
	// mapCustomOutputs fills any remaining declared ports.
	depended := map[string]bool{}
	for _, n := range cloned.Nodes {
		for _, d := range n.DependsOn {
			depended[d] = true
		}
	}
	data := map[string]any{}
	merge := func(m map[string]any) {
		for k, v := range m {
			if v != nil && !strings.HasPrefix(k, "_") {
				data[k] = v
			}
		}
	}
	summary := ""
	for _, n := range cloned.Nodes {
		if depended[n.ID] || n.Type == workflow.NodeEnd {
			continue
		}
		if e := res.Results[n.ID]; e != nil && e.Status == workflow.StatusOK {
			merge(e.Data)
			if summary == "" {
				summary = e.Summary
			}
		}
	}
	for _, n := range cloned.Nodes {
		if n.Type != workflow.NodeEnd {
			continue
		}
		e := res.Results[n.ID]
		if e == nil || e.Status != workflow.StatusOK {
			continue
		}
		if collected, ok := e.Data["collected"].(map[string]any); ok {
			merge(collected)
		}
		merge(e.Data)
		summary = e.Summary
	}
	data["inner_summaries"] = innerSummaries
	if _, ok := data["output"]; !ok {
		if s, ok := data["text"].(string); ok && s != "" {
			data["output"] = s
		} else {
			_, text := nodekit.IterationSummary(res)
			data["output"] = text
		}
	}
	if summary == "" {
		summary = "Package inner workflow complete"
	}
	return workflow.OKEnvelope(nodekit.Summary(summary), data, nil), nil
}

func cloneConfig(config map[string]any) map[string]any {
	out := make(map[string]any, len(config))
	for k, v := range config {
		out[k] = v
	}
	return out
}

// mapCustomOutputs projects the delegate envelope onto the declared
// output ports. Sources, in order: envelope data keys of the same
// name; a JSON object parsed from the delegate's main text
// (summary/stdout/body); for a single port, that main text itself.
// Unfilled ports (multi-port only) are listed in
// data._custom_missing_outputs instead of being silently invented.
func mapCustomOutputs(def *customnode.Definition, env *workflow.Envelope) *workflow.Envelope {
	if env.Data == nil {
		env.Data = map[string]any{}
	}
	env.Data["custom_node_id"] = def.ID
	env.Data["custom_node_name"] = def.Name
	env.Data["custom_hash"] = def.Hash
	if env.Status != workflow.StatusOK {
		return env
	}
	mainText := ""
	for _, k := range []string{"output", "body", "stdout", "text"} {
		if s, ok := env.Data[k].(string); ok && strings.TrimSpace(s) != "" {
			mainText = s
			break
		}
	}
	if mainText == "" {
		mainText = env.Summary
	}
	var parsed map[string]any
	if p := nodekit.ParseJSONValue(strings.TrimSpace(mainText)); p != nil {
		parsed, _ = p.(map[string]any)
	}
	if parsed == nil {
		// Prompt delegates return data as the model's object.
		parsed = env.Data
	}
	var missing []string
	for _, port := range def.Outputs {
		if v, ok := env.Data[port.Name]; ok && v != nil {
			continue // delegate already produced this port
		}
		if v, ok := parsed[port.Name]; ok && v != nil {
			env.Data[port.Name] = v
			continue
		}
		if len(def.Outputs) == 1 {
			if p := nodekit.ParseJSONValue(strings.TrimSpace(mainText)); p != nil {
				env.Data[port.Name] = p
			} else {
				env.Data[port.Name] = mainText
			}
			continue
		}
		missing = append(missing, port.Name)
	}
	if len(missing) > 0 {
		env.Data["_custom_missing_outputs"] = missing
	}
	if first := def.Outputs[0].Name; env.Data[first] != nil {
		env.Data["output"] = env.Data[first]
	}
	// Keep the summary human and bounded; prefix the node name so
	// the task timeline shows which custom node produced it.
	if !strings.Contains(env.Summary, def.Name) {
		env.Summary = nodekit.Summary("「" + def.Name + "」" + env.Summary)
	}
	return env
}

// Register returns this category's handler table entries.
func (h *Handlers) Register() map[workflow.NodeType]workflow.NodeHandler {
	return map[workflow.NodeType]workflow.NodeHandler{
		workflow.NodeCustom: h.Custom,
	}
}

// innerReasonEN is the English model-facing reason of one
// inner-policy need (Reason stays the user-facing wording).
func innerReasonEN(nd nodekit.InnerPolicyNeed) string {
	if nd.ReasonEN != "" {
		return nd.ReasonEN
	}
	return nd.Reason
}
