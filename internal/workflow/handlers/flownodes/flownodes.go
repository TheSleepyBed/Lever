// Package flownodes holds the flow/data-shaping node handlers (start/end/condition/classifier/template/aggregator/assigner).
package flownodes

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"lever/internal/infrastructure/errcode"
	"lever/internal/workflow/handlers/nodekit"
	"lever/internal/workflow/workflow"
	"lever/prompt"
)

// Handlers is this category's node-handler set over the shared
// nodekit.Deps.
type Handlers struct {
	deps *nodekit.Deps
}

// New builds the category handler set over deps.
func New(deps *nodekit.Deps) *Handlers { return &Handlers{deps: deps} }

// start emits the workflow's entry variables: config.variables,
// inputs.variables and plain public inputs (later wins), as
// data.variables plus each variable flattened into data so
// {{start.data.<var>}} bindings work.
func (h *Handlers) Start(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	vars := map[string]any{}
	for _, src := range []map[string]any{
		nodekit.MapIn(node.Config, "variables"), nodekit.MapIn(node.Config, "values"),
		nodekit.MapIn(inputs, "variables"), nodekit.MapIn(inputs, "values"),
	} {
		for k, v := range src {
			vars[k] = v
		}
	}
	for k, v := range nodekit.PublicInputs(inputs) {
		if k == "variables" || k == "values" {
			continue
		}
		vars[k] = v
	}
	data := map[string]any{}
	for k, v := range vars {
		data[k] = v
	}
	data["variables"] = vars
	if _, ok := data["output"]; !ok {
		if s := nodekit.TextIn(vars); s != "" {
			data["output"] = s
		} else {
			raw, _ := json.Marshal(vars)
			data["output"] = string(raw)
		}
	}
	return workflow.OKEnvelope(
		nodekit.Summary(fmt.Sprintf("Start node: %d variables", len(vars))), data, nil), nil
}

// end collects inputs into data.output/text. config.output_keys
// (array or comma string) restricts collection to those keys, looked
// up in inputs and in nested variables/merged/extracted/collected
// maps; without it every public input is collected.
func (h *Handlers) End(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	keys := nodekit.StrList(node.Config["output_keys"])
	if len(keys) == 0 {
		keys = nodekit.StrList(inputs["output_keys"])
	}
	// Edge-only wiring (no bindings): collect dependency outputs
	// by node id, same as the subgraph executor (P2-6).
	source := nodekit.PublicInputs(inputs)
	if len(source) == 0 || (len(source) == 1 && source["output_keys"] != nil) {
		if deps := h.deps.DependencyInputs(node, inputs); len(deps) > 0 {
			source = deps
		}
	}
	collected := map[string]any{}
	if len(keys) > 0 {
		for _, k := range keys {
			if v, ok := source[k]; ok {
				collected[k] = v
				continue
			}
			for _, nest := range []string{"variables", "merged", "extracted", "collected"} {
				if m := nodekit.MapIn(source, nest); m != nil {
					if v, ok := m[k]; ok {
						collected[k] = v
						break
					}
				}
			}
		}
	} else {
		collected = source
	}
	text := ""
	if s, ok := collected["output"].(string); ok && s != "" {
		text = s
	} else if s, ok := collected["text"].(string); ok && s != "" {
		text = s
	} else if len(collected) == 1 {
		for _, v := range collected {
			text = nodekit.Stringify(v)
		}
	} else {
		raw, _ := json.Marshal(collected)
		text = string(raw)
	}
	data := map[string]any{
		"output": text, "text": text,
		"collected": collected, "variables": collected,
	}
	return workflow.OKEnvelope(
		nodekit.Summary(fmt.Sprintf("End node: collected %d items", len(collected))), data, nil), nil
}

var difyNumberRe = regexp.MustCompile(`-?\d+(?:\.\d+)?`)

// condition evaluates config.expression against the input text:
// contains:<text> / not_contains:<text> / equals:<text> /
// gt:<number> / lt:<number> / status_ok; a bare expression means
// contains. Emits data.branch="true"|"false" for downstream gating
// and passes the input text through as data.output/text.
func (h *Handlers) Condition(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	expr := strings.TrimSpace(nodekit.CfgStr(node, inputs, "expression", "condition"))
	if expr == "" {
		expr = strings.TrimSpace(node.Goal)
	}
	if expr == "" {
		return nodekit.FailedWF(errcode.MissingExpression,
			"Condition node is missing expression (contains:text / equals:text / gt:number / status_ok)",
			"Fill in expression in the node parameters"), nil
	}
	text := nodekit.TextIn(inputs)
	op, arg := "contains", expr
	if i := strings.Index(expr, ":"); i > 0 {
		switch strings.ToLower(strings.TrimSpace(expr[:i])) {
		case "contains", "not_contains", "equals", "gt", "lt", "gte", "lte", "status":
			op = strings.ToLower(strings.TrimSpace(expr[:i]))
			arg = expr[i+1:]
		}
	}
	var result bool
	if expr == "status_ok" {
		result = difyStatusOK(inputs, text)
		op = "status_ok"
	}
	switch op {
	case "status_ok":
		// handled above
	case "contains":
		result = strings.Contains(text, arg)
	case "not_contains":
		result = !strings.Contains(text, arg)
	case "equals":
		result = strings.TrimSpace(text) == strings.TrimSpace(arg)
	case "status":
		result = difyStatusOK(inputs, text) && strings.TrimSpace(arg) == "ok"
	case "gt", "lt", "gte", "lte":
		threshold, err := strconv.ParseFloat(strings.TrimSpace(arg), 64)
		if err != nil {
			return nodekit.FailedWF(errcode.BadExpression,
				"Condition expression threshold is not a number: "+expr, "Use the form gt:10 / lt:0.5"), nil
		}
		value, ok := difyNumericValue(inputs, text)
		if !ok {
			return nodekit.FailedWF(errcode.ConditionNoNumber,
				"Condition evaluation failed: no number can be extracted from the input to compare with "+expr,
				"The upstream output must contain a number, or use a contains condition instead"), nil
		}
		switch op {
		case "gt":
			result = value > threshold
		case "lt":
			result = value < threshold
		case "gte":
			result = value >= threshold
		case "lte":
			result = value <= threshold
		}
	default:
		result = strings.Contains(text, expr)
	}
	branch := "false"
	if result {
		branch = "true"
	}
	data := map[string]any{
		"branch": branch, "result": result, "expression": expr,
		"output": text, "text": text,
	}
	verdict := "false"
	if result {
		verdict = "true"
	}
	return workflow.OKEnvelope(
		nodekit.Summary("Condition "+verdict+" (branch="+branch+"): "+expr), data, nil), nil
}

func difyStatusOK(inputs map[string]any, text string) bool {
	if s, ok := inputs["status"].(string); ok {
		return strings.EqualFold(strings.TrimSpace(s), "ok")
	}
	if b, ok := inputs["ok"].(bool); ok {
		return b
	}
	trimmed := strings.TrimSpace(text)
	if strings.EqualFold(trimmed, "ok") {
		return true
	}
	// Upstream envelope JSON passed through as text.
	var probe struct {
		Status string `json:"status"`
	}
	if json.Unmarshal([]byte(trimmed), &probe) == nil && probe.Status != "" {
		return strings.EqualFold(probe.Status, "ok")
	}
	return false
}

func difyNumericValue(inputs map[string]any, text string) (float64, bool) {
	for _, k := range []string{"value", "number", "score", "result", "output", "text"} {
		switch v := inputs[k].(type) {
		case float64:
			return v, true
		case int:
			return float64(v), true
		case int64:
			return float64(v), true
		case json.Number:
			if f, err := v.Float64(); err == nil {
				return f, true
			}
		}
	}
	if m := difyNumberRe.FindString(text); m != "" {
		if f, err := strconv.ParseFloat(m, 64); err == nil {
			return f, true
		}
	}
	return 0, false
}

// classifier assigns the input text to one of config.categories
// (comma string or array). Keyword rules (config.rules:
// {category: [keywords]}) win first, in category order; with no
// rules configured the category name itself is the keyword. Only
// when rules miss and config.use_model=true does it call the model,
// and the reply is validated against the category set. Emits
// data.category and data.branch=<category> for downstream gating.
func (h *Handlers) Classifier(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	categories := nodekit.StrList(node.Config["categories"])
	if len(categories) == 0 {
		categories = nodekit.StrList(inputs["categories"])
	}
	if len(categories) == 0 {
		return nodekit.FailedWF(errcode.MissingCategories,
			"Classifier node is missing categories (comma-separated or array)", "Fill in categories in the node parameters"), nil
	}
	text := nodekit.TextIn(inputs)
	if strings.TrimSpace(text) == "" {
		return nodekit.FailedWF(errcode.EmptyInput, "Classifier node input text is empty", "Bind the upstream output to text"), nil
	}
	rules := nodekit.MapIn(node.Config, "rules")
	if rules == nil {
		rules = nodekit.MapIn(inputs, "rules")
	}
	lower := strings.ToLower(text)
	for _, cat := range categories {
		keywords := nodekit.StrList(rules[cat])
		if len(keywords) == 0 && len(rules) == 0 {
			keywords = []string{cat}
		}
		for _, kw := range keywords {
			if kw != "" && strings.Contains(lower, strings.ToLower(kw)) {
				return difyClassified(cat, "rule", kw, text), nil
			}
		}
	}
	if !nodekit.UseModel(node, inputs) {
		return nodekit.FailedWF(errcode.ClassifierNoMatch,
			"Classification rules matched no category ("+strings.Join(categories, ", ")+") and model classification is not enabled",
			"Add config.rules keywords, or set config.use_model=true to classify with the model"), nil
	}
	if !h.deps.ModelReady() {
		return nodekit.FailedWF(errcode.ModelNotConfigured,
			"Classification rules matched nothing and the model is not fully configured (base_url/model_name), so model classification is unavailable",
			"Configure the model on the settings page, or add config.rules keywords"), nil
	}
	system := prompt.Get("node-classifier.md")
	user := "Categories: " + strings.Join(categories, ", ") + "\n\nText:\n" +
		nodekit.TruncRunes(text, 8000) + "\n\nOutput only one category name."
	raw, err := h.deps.ChatWithLease(ctx, "workflow-"+node.ID, system, user, h.deps.LLM.Settings().MaxOutputTokens)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nodekit.FailedWF(errcode.ProviderError, "Model classification call failed: "+err.Error(), ""), nil
	}
	if cat, ok := difyMatchCategory(raw, categories); ok {
		return difyClassified(cat, "model", "", text), nil
	}
	out := nodekit.FailedWF(errcode.ClassifierModelOutput,
		"Model classification output is not in the category set: "+nodekit.TruncRunes(strings.TrimSpace(raw), 80),
		"Check categories against the model output, or add keyword rules")
	out.Data["raw_output"] = nodekit.TruncateStr(raw, 2048)
	return out, nil
}

func difyClassified(category, via, keyword, text string) *workflow.Envelope {
	data := map[string]any{
		"category": category, "branch": category,
		"output": category, "text": text, "via": via,
	}
	if keyword != "" {
		data["matched_keyword"] = keyword
	}
	return workflow.OKEnvelope(
		nodekit.Summary("Classified as \""+category+"\" ("+via+")"), data, nil)
}

// difyMatchCategory accepts an exact reply, else the longest
// category name contained in the reply (models love adding prose).
func difyMatchCategory(raw string, categories []string) (string, bool) {
	reply := strings.Trim(strings.TrimSpace(raw), "\"'“”‘’`。．.：: \t\r\n")
	for _, cat := range categories {
		if reply == cat {
			return cat, true
		}
	}
	best := ""
	for _, cat := range categories {
		if strings.Contains(reply, cat) && len([]rune(cat)) > len([]rune(best)) {
			best = cat
		}
	}
	return best, best != ""
}

var difyTemplateVarRe = regexp.MustCompile(`\{\{\s*([A-Za-z_][A-Za-z0-9_.]*)\s*\}\}`)

// template renders config.template, substituting {{var}} (dotted
// paths traverse nested maps) from config.variables (defaults) and
// inputs (bound upstream values win). Missing variables stay
// verbatim in the output and are listed in data.missing.
func (h *Handlers) Template(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	tpl := nodekit.CfgStr(node, inputs, "template")
	if tpl == "" {
		tpl = strings.TrimSpace(node.Goal)
	}
	if tpl == "" {
		return nodekit.FailedWF(errcode.MissingTemplate,
			"Template node is missing config.template (use {{variable}} placeholders)", "Write the template in the node parameters"), nil
	}
	vars := map[string]any{}
	for k, v := range nodekit.MapIn(node.Config, "variables") {
		vars[k] = v
	}
	for k, v := range nodekit.PublicInputs(inputs) {
		if k != "template" && k != "variables" {
			vars[k] = v
		}
	}
	// Loop-injected variables are user-facing in templates even
	// though they carry the internal underscore prefix:
	// {{_iteration}} / {{_item}} (plain {{iteration}} / {{item}}
	// are injected alongside). Other _ keys stay hidden.
	for _, k := range []string{"_iteration", "_item"} {
		if v, ok := inputs[k]; ok {
			vars[k] = v
		}
	}
	for k, v := range nodekit.MapIn(inputs, "variables") {
		vars[k] = v
	}
	rendered, missing := difyRenderTemplate(tpl, vars)
	missingList := make([]any, 0, len(missing))
	for _, m := range missing {
		missingList = append(missingList, m)
	}
	data := map[string]any{
		"output": rendered, "text": rendered, "missing": missingList,
	}
	summary := "Template rendered"
	if len(missing) > 0 {
		summary += ", missing variables: " + strings.Join(missing, ", ")
	}
	return workflow.OKEnvelope(nodekit.Summary(summary), data, nil), nil
}

func difyRenderTemplate(tpl string, vars map[string]any) (string, []string) {
	var missing []string
	seen := map[string]bool{}
	out := difyTemplateVarRe.ReplaceAllStringFunc(tpl, func(match string) string {
		sub := difyTemplateVarRe.FindStringSubmatch(match)
		name := sub[1]
		if v, ok := difyLookupVar(vars, name); ok {
			return nodekit.Stringify(v)
		}
		if !seen[name] {
			seen[name] = true
			missing = append(missing, name)
		}
		return match
	})
	return out, missing
}

func difyLookupVar(vars map[string]any, dotted string) (any, bool) {
	parts := strings.Split(dotted, ".")
	cur, ok := vars[parts[0]]
	if !ok {
		return nil, false
	}
	for _, p := range parts[1:] {
		m, ok := cur.(map[string]any)
		if !ok {
			// {{a.output}} / {{a.text}} where inputs carry the bound
			// value itself under "a" (not a nested envelope map).
			if p == "output" || p == "text" {
				return cur, true
			}
			return nil, false
		}
		cur, ok = m[p]
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

// aggregator merges every public input key (nested variables/merged
// maps are flattened in) into data.merged, with data.output as its
// JSON text. Branch-skipped dependencies never reach inputs — the
// executor prunes their bindings — so this simply merges what ran.
func (h *Handlers) Aggregator(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	// Deterministic concat mode: config.mode="concat_items" flattens
	// inputs.items (already-collected structured items, e.g. loop
	// data.items from dispatch batches) into one JSON array.
	// No LLM involved — merging JSON must not burn model time.
	if nodekit.CfgStr(node, inputs, "mode") == "concat_items" {
		var items []any
		switch v := inputs["items"].(type) {
		case []any:
			for _, it := range v {
				if nested, ok := it.([]any); ok {
					items = append(items, nested...)
				} else {
					items = append(items, it)
				}
			}
		case string:
			items = nodekit.ParseItemsJSON(v)
		}
		if items == nil {
			items = []any{}
		}
		raw, _ := json.MarshalIndent(items, "", "  ")
		data := map[string]any{"items": items, "output": string(raw), "text": string(raw), "count": len(items)}
		return workflow.OKEnvelope(nodekit.Summary(fmt.Sprintf("Deterministic merge complete: %d items", len(items))), data, nil), nil
	}
	merged := map[string]any{}
	pub := nodekit.PublicInputs(inputs)
	if len(pub) == 0 {
		// Edge-only wiring: collect dependency outputs by node
		// id instead of merging nothing and reporting ok (P2-6).
		pub = h.deps.DependencyInputs(node, inputs)
	}
	keys := make([]string, 0, len(pub))
	for k := range pub {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if k == "variables" || k == "merged" {
			if m, ok := pub[k].(map[string]any); ok {
				for mk, mv := range m {
					merged[mk] = mv
				}
				continue
			}
		}
		merged[k] = pub[k]
	}
	raw, _ := json.Marshal(merged)
	data := map[string]any{
		"merged": merged, "output": string(raw), "text": string(raw),
		"count": len(merged),
	}
	return workflow.OKEnvelope(
		nodekit.Summary(fmt.Sprintf("Aggregation complete: merged %d items", len(merged))), data, nil), nil
}

// assigner sets variables from config.assignments (or
// inputs.assignments): values may be literals or {{var}} references
// resolved against inputs and earlier assignments (sorted key order
// for determinism). Emits data.variables plus each variable
// flattened into data.
func (h *Handlers) Assigner(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	assignments := nodekit.MapIn(node.Config, "assignments")
	if assignments == nil {
		assignments = nodekit.MapIn(inputs, "assignments")
	}
	if len(assignments) == 0 {
		assignments = nodekit.MapIn(node.Config, "variables")
	}
	if len(assignments) == 0 {
		return nodekit.FailedWF(errcode.MissingAssignments,
			"Assigner node is missing config.assignments ({variable: value or {{reference}}})",
			"Fill in assignments in the node parameters"), nil
	}
	vars := map[string]any{}
	for k, v := range nodekit.PublicInputs(inputs) {
		if k != "assignments" {
			vars[k] = v
		}
	}
	keys := make([]string, 0, len(assignments))
	for k := range assignments {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	assigned := map[string]any{}
	var missing []string
	for _, k := range keys {
		v, miss := difyResolveRefs(assignments[k], vars)
		assigned[k] = v
		vars[k] = v
		missing = append(missing, miss...)
	}
	data := map[string]any{}
	for k, v := range assigned {
		data[k] = v
	}
	data["variables"] = assigned
	raw, _ := json.Marshal(assigned)
	data["output"] = string(raw)
	if len(missing) > 0 {
		list := make([]any, 0, len(missing))
		for _, m := range missing {
			list = append(list, m)
		}
		data["missing"] = list
	}
	summary := fmt.Sprintf("Variable assignment complete: %d variables", len(assigned))
	if len(missing) > 0 {
		summary += ", unresolved references: " + strings.Join(missing, ", ")
	}
	return workflow.OKEnvelope(nodekit.Summary(summary), data, nil), nil
}

// difyResolveRefs resolves {{var}} references inside a value. A
// whole-string reference keeps the referenced value's type; embedded
// references are stringified; unknown references stay verbatim and
// are reported.
func difyResolveRefs(v any, vars map[string]any) (any, []string) {
	switch t := v.(type) {
	case string:
		matches := difyTemplateVarRe.FindAllStringSubmatchIndex(t, -1)
		if len(matches) == 0 {
			return t, nil
		}
		if len(matches) == 1 && matches[0][0] == 0 && matches[0][1] == len(t) {
			name := t[matches[0][2]:matches[0][3]]
			if val, ok := difyLookupVar(vars, name); ok {
				return val, nil
			}
			return t, []string{name}
		}
		var missing []string
		out := difyTemplateVarRe.ReplaceAllStringFunc(t, func(match string) string {
			name := difyTemplateVarRe.FindStringSubmatch(match)[1]
			if val, ok := difyLookupVar(vars, name); ok {
				return nodekit.Stringify(val)
			}
			missing = append(missing, name)
			return match
		})
		return out, missing
	case map[string]any:
		out := make(map[string]any, len(t))
		var missing []string
		for k, vv := range t {
			rv, miss := difyResolveRefs(vv, vars)
			out[k] = rv
			missing = append(missing, miss...)
		}
		return out, missing
	case []any:
		out := make([]any, len(t))
		var missing []string
		for i, vv := range t {
			rv, miss := difyResolveRefs(vv, vars)
			out[i] = rv
			missing = append(missing, miss...)
		}
		return out, missing
	default:
		return v, nil
	}
}

// Register returns this category's handler table entries.
func (h *Handlers) Register() map[workflow.NodeType]workflow.NodeHandler {
	return map[workflow.NodeType]workflow.NodeHandler{
		workflow.NodeStart:      h.Start,
		workflow.NodeEnd:        h.End,
		workflow.NodeCondition:  h.Condition,
		workflow.NodeClassifier: h.Classifier,
		workflow.NodeTemplate:   h.Template,
		workflow.NodeAggregator: h.Aggregator,
		workflow.NodeAssigner:   h.Assigner,
	}
}
