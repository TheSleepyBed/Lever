package compose

// Custom node handler: a node of type "custom" executes its
// registered definition (internal/customnode) by delegating to the
// existing prompt->llm, code and http handlers, so the model
// lease, L3 approval, SSRF guard and controlled-code rules are
// inherited exactly. This file only resolves the definition,
// validates/coerces the declared inputs, substitutes {{field}}
// placeholders, and maps the delegate's envelope onto the declared
// output ports (data.<port>, plus data.output = first port).

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"lever/internal/customnode"
	"lever/internal/workflow"
)

// resolveCustomDefinition returns the definition to execute: the
// hash-pinned snapshot in config when present (tamper = failure),
// otherwise the current library entry named by preset/custom_node_id.
func (h *handlers) resolveCustomDefinition(node workflow.Node) (*customnode.Definition, *workflow.Envelope) {
	if snap, present := node.Config["custom_definition"]; present && snap != nil {
		def, err := customnode.FromSnapshot(snap)
		if err != nil {
			return nil, failedWF("custom_node_bad_snapshot", "自定义节点定义快照不合法："+err.Error(), "")
		}
		if node.Preset != "" && node.Preset != def.ID {
			return nil, failedWF("custom_node_id_mismatch",
				fmt.Sprintf("自定义节点 preset %q 与定义快照 id %q 不一致", node.Preset, def.ID), "")
		}
		if claimed, ok := node.Config["custom_hash"].(string); ok && claimed != "" &&
			claimed != def.ComputeHash() {
			return nil, failedWF("custom_node_hash_mismatch",
				"自定义节点快照哈希不匹配，已拒绝执行（定义可能被篡改，请从节点库重新拖入）", "")
		}
		def.Hash = def.ComputeHash()
		return def, nil
	}
	id := node.Preset
	if id == "" {
		id, _ = node.Config["custom_node_id"].(string)
	}
	if id == "" {
		return nil, failedWF("custom_node_missing_id", "自定义节点缺少 preset/custom_node_id", "")
	}
	def, err := customnode.Get(h.app.dataDir, id)
	if err != nil {
		return nil, failedWF("custom_node_not_found",
			"自定义节点定义 "+id+" 不在节点库中（可能已被删除）："+err.Error(),
			"重新注册该定义，或从节点库重新拖入带快照的节点")
	}
	return def, nil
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
				return nil, failedWF("custom_node_missing_input",
					fmt.Sprintf("自定义节点「%s」缺少必填输入 %q", def.Name, f.Name),
					"在节点参数里填写，或连线上游并绑定 {{"+"node.data."+f.Name+"}}")
			}
			continue
		}
		coerced, err := customnode.CoerceValue(f, v)
		if err != nil {
			return nil, failedWF("custom_node_bad_input", err.Error(), "")
		}
		out[f.Name] = coerced
	}
	return out, nil
}

var customPlaceholderRE = regexp.MustCompile(`\{\{\s*([A-Za-z][A-Za-z0-9_]*)\s*\}\}`)

// renderCustomTemplate substitutes {{field}} placeholders with the
// collected input values. Unknown placeholders are left verbatim
// (they may be workflow bindings resolved elsewhere, e.g.
// {{_item}} in a loop) and reported.
func renderCustomTemplate(tpl string, values map[string]any) (string, []string) {
	var unknown []string
	out := customPlaceholderRE.ReplaceAllStringFunc(tpl, func(m string) string {
		name := customPlaceholderRE.FindStringSubmatch(m)[1]
		if v, ok := values[name]; ok {
			return difyStringify(v)
		}
		unknown = append(unknown, name)
		return m
	})
	return out, unknown
}

// custom runs one custom node via its delegate handler.
func (h *handlers) custom(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	def, fail := h.resolveCustomDefinition(node)
	if fail != nil {
		return fail, nil
	}
	values, fail := collectCustomInputs(def, node, inputs)
	if fail != nil {
		return fail, nil
	}
	// Approval re-check for the id-only path: the policy gate saw
	// no snapshot and already required L3, but if AutoMaxLevel let
	// it through, code/http delegates still demand difyApproved —
	// which reads config.approved, set only by a real approval.
	// Nothing to add here; the delegates enforce it.

	var env *workflow.Envelope
	var err error
	switch def.Execution.Kind {
	case customnode.KindPrompt:
		objective, _ := renderCustomTemplate(def.Execution.Prompt, values)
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
		env, err = h.llm(ctx, sub, subInputs)
	case customnode.KindCode:
		sub := node
		sub.Type = workflow.NodeCode
		sub.Preset = def.Execution.Language
		sub.Config = cloneConfig(node.Config)
		sub.Config["code"] = def.Execution.Code
		sub.Config["language"] = def.Execution.Language
		// stdin JSON = declared inputs only (plus upstream text
		// under _upstream for context, stripped as private by the
		// code handler's public-inputs filter... it keeps keys
		// not starting with "_", so pass upstream explicitly).
		subInputs := map[string]any{}
		for k, v := range values {
			subInputs[k] = v
		}
		if v, ok := inputs["_upstream"]; ok {
			subInputs["upstream"] = v
		}
		if v, ok := inputs["_approved"]; ok {
			subInputs["_approved"] = v
		}
		env, err = h.code(ctx, sub, subInputs)
	case customnode.KindHTTP:
		urlText, _ := renderCustomTemplate(def.Execution.URL, values)
		bodyText, _ := renderCustomTemplate(def.Execution.Body, values)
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
				rendered, _ := renderCustomTemplate(v, values)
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
		env, err = h.httpNode(ctx, sub, subInputs)
	default:
		return failedWF("custom_node_bad_kind", "自定义节点执行方式不支持："+def.Execution.Kind, ""), nil
	}
	if err != nil || env == nil {
		return env, err
	}
	return mapCustomOutputs(def, env), nil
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
	if p := difyParseJSONValue(strings.TrimSpace(mainText)); p != nil {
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
			if p := difyParseJSONValue(strings.TrimSpace(mainText)); p != nil {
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
		env.Summary = difySummary("「" + def.Name + "」" + env.Summary)
	}
	return env
}
