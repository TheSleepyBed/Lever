package nodekit

import (
	"encoding/json"
	"fmt"
	"lever/internal/infrastructure/errcode"
	"lever/internal/kernel"
	"lever/internal/policy/policy"
	"lever/internal/workflow/workflow"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

func ToWorkflowEnv(e *kernel.Envelope) *workflow.Envelope {
	if e == nil {
		return workflow.FailedEnvelope("empty envelope", "")
	}
	e.Normalize()
	summary := e.Summary
	if summary == "" {
		summary = e.Status
	}
	if r := []rune(summary); len(r) > workflow.MaxSummaryRunes {
		summary = string(r[:workflow.MaxSummaryRunes])
	}
	data := e.Data
	if e.Error != nil {
		if data == nil {
			data = map[string]any{}
		}
		data["error_code"] = e.Error.Code
		data["error"] = e.Error.Message
	}
	return &workflow.Envelope{Version: e.Version, Status: e.Status, Summary: summary,
		Artifacts: e.Artifacts, Data: data, NextHint: e.NextHint,
		Body: e.Body, Findings: e.Findings, ChangedFiles: e.ChangedFiles,
		Tests: e.Tests, Unresolved: e.Unresolved, Errors: e.Errors}
}

func ToKernelEnv(e *workflow.Envelope) *kernel.Envelope {
	if e == nil {
		return &kernel.Envelope{Status: kernel.EnvelopeFailed, Summary: "empty envelope",
			Artifacts: []string{}, Data: map[string]any{},
			Error: &kernel.ErrInfo{Code: errcode.EmptyEnvelope, Message: "empty envelope"}}
	}
	out := &kernel.Envelope{Version: e.Version, Status: kernel.NormalizeEnvelopeStatus(e.Status),
		Summary: e.Summary, Artifacts: e.Artifacts, Data: e.Data, NextHint: e.NextHint,
		Body: e.Body, Findings: e.Findings, ChangedFiles: e.ChangedFiles,
		Tests: e.Tests, Unresolved: e.Unresolved, Errors: e.Errors}
	if out.Status == kernel.EnvelopeFailed {
		code, _ := e.Data["error_code"].(string)
		if code == "" {
			code = errcode.NodeFailed
		}
		msg, _ := e.Data["error"].(string)
		if msg == "" {
			msg = e.Summary
		}
		out.Error = &kernel.ErrInfo{Code: code, Message: msg}
		if out.Data == nil {
			out.Data = map[string]any{}
		}
		out.Data["error_code"] = code
		out.Data["error"] = msg
	}
	return out.Normalize()
}

func FailedWF(code, msg, hint string) *workflow.Envelope {
	env := workflow.FailedEnvelope(msg, hint)
	env.Data = map[string]any{"error_code": code, "error": msg}
	return env
}

func StrIn(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func BoolIn(m map[string]any, key string) bool {
	v, _ := m[key].(bool)
	return v
}

func IntIn(m map[string]any, key string) int {
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	case json.Number:
		n, _ := v.Int64()
		return int(n)
	}
	return 0
}

// ResolveBindings substitutes {{node.output}} / {{node.data.key}}
// bindings in string inputs from upstream envelopes. The scheduler
// binds variables; the model never copies data (P1-02).
func ResolveBindings(inputs map[string]any, upstream map[string]*kernel.Envelope) map[string]any {
	out, _ := ResolveBindingsChecked(inputs, upstream)
	return out
}

// ResolveBindingsChecked also reports binding-shaped expressions
// ({{node.output}} / {{node.data.key}} / ...) that could not be
// resolved, so the caller can fail the node instead of silently
// passing the literal placeholder downstream (01-P1-3 residual).
// Single-word placeholders ({{item}}, {{keywords}}) and param
// placeholders are other stages' business and are not reported.
func ResolveBindingsChecked(inputs map[string]any, upstream map[string]*kernel.Envelope) (map[string]any, []string) {
	var unresolved []string
	out := make(map[string]any, len(inputs))
	for k, v := range inputs {
		out[k] = resolveValue(v, upstream, &unresolved)
	}
	return out, unresolved
}

func resolveValue(v any, upstream map[string]*kernel.Envelope, unresolved *[]string) any {
	switch t := v.(type) {
	case string:
		return resolveString(t, upstream, unresolved)
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[k] = resolveValue(e, upstream, unresolved)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = resolveValue(e, upstream, unresolved)
		}
		return out
	default:
		return v
	}
}

func isBindingExpr(expr string) bool {
	parts := strings.Split(expr, ".")
	if len(parts) < 2 || parts[0] == "param" {
		return false
	}
	switch parts[1] {
	case "output", "summary", "data", "artifacts":
		return true
	}
	return false
}

func resolveString(s string, upstream map[string]*kernel.Envelope, unresolved *[]string) any {
	trimmed := strings.TrimSpace(s)
	// Whole-string binding keeps the bound value's type.
	if strings.HasPrefix(trimmed, "{{") && strings.HasSuffix(trimmed, "}}") &&
		strings.Count(trimmed, "{{") == 1 {
		expr := strings.TrimSpace(trimmed[2 : len(trimmed)-2])
		if val, ok := lookupBinding(expr, upstream); ok {
			return val
		}
		if isBindingExpr(expr) {
			*unresolved = append(*unresolved, expr)
		}
		return s
	}
	for {
		start := strings.Index(s, "{{")
		if start < 0 {
			return s
		}
		end := strings.Index(s[start:], "}}")
		if end < 0 {
			return s
		}
		expr := strings.TrimSpace(s[start+2 : start+end])
		val, ok := lookupBinding(expr, upstream)
		if !ok {
			if isBindingExpr(expr) {
				*unresolved = append(*unresolved, expr)
			}
			return s
		}
		s = s[:start] + StringifyBinding(val) + s[start+end+2:]
	}
}

func lookupBinding(expr string, upstream map[string]*kernel.Envelope) (any, bool) {
	parts := strings.Split(expr, ".")
	if len(parts) < 2 {
		return nil, false
	}
	env, ok := upstream[parts[0]]
	if !ok || env == nil {
		return nil, false
	}
	switch parts[1] {
	case "output", "summary":
		if len(parts) == 2 {
			if env.Data != nil {
				if v, ok := env.Data["output"]; ok {
					return v, true
				}
				if v, ok := env.Data["text"]; ok {
					return v, true
				}
			}
			return env.Summary, true
		}
	case "data":
		cur := any(env.Data)
		for _, p := range parts[2:] {
			m, ok := cur.(map[string]any)
			if !ok {
				return nil, false
			}
			cur, ok = m[p]
			if !ok {
				return nil, false
			}
		}
		return cur, true
	case "artifacts":
		return env.Artifacts, true
	case "status":
		return env.Status, true
	}
	return nil, false
}

func StringifyBinding(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case nil:
		return ""
	default:
		raw, err := json.Marshal(t)
		if err != nil {
			return fmt.Sprint(t)
		}
		return TruncateStr(string(raw), 8192)
	}
}

func PublicInputs(inputs map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range inputs {
		if strings.HasPrefix(k, "_") {
			continue
		}
		out[k] = v
	}
	return out
}

// bindingRefPattern mirrors scheduler/workflow binding references:
// {{node.output|summary|artifacts|data.key}}.
var bindingRefPattern = regexp.MustCompile(`\{\{\s*([A-Za-z][A-Za-z0-9_-]*)\.(output|summary|artifacts|data(?:\.[A-Za-z][A-Za-z0-9_]*)?)\s*\}\}`)

// NodeDeps returns a node's effective dependencies: declared
// DependsOn plus binding references in inputs/config (the
// config.subgraph subtree is excluded — inner bindings reference
// inner nodes). Order is deterministic: DependsOn as declared,
// then binding refs in sorted-key walk order.
func NodeDeps(n workflow.Node) []string {
	seen := map[string]bool{}
	var deps []string
	add := func(id string) {
		if id != "" && id != n.ID && !seen[id] {
			seen[id] = true
			deps = append(deps, id)
		}
	}
	for _, d := range n.DependsOn {
		add(d)
	}
	var walk func(v any)
	walk = func(v any) {
		switch t := v.(type) {
		case string:
			for _, m := range bindingRefPattern.FindAllStringSubmatch(t, -1) {
				add(m[1])
			}
		case map[string]any:
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				if k == "subgraph" {
					continue
				}
				walk(t[k])
			}
		case []any:
			for _, vv := range t {
				walk(vv)
			}
		}
	}
	walk(n.Inputs)
	walk(n.Config)
	return deps
}

// AncestorOrder returns n's transitive ancestors in wf (DependsOn +
// binding refs, closed transitively) in topological order,
// dependencies first. Only these nodes' outputs may flow into n
// (P2-2); independent branches are excluded even if they finished
// earlier. n itself need not be present in wf.Nodes.
func AncestorOrder(wf *workflow.WorkflowRun, n workflow.Node) []string {
	byID := map[string]workflow.Node{}
	if wf != nil {
		for _, wn := range wf.Nodes {
			byID[wn.ID] = wn
		}
	}
	byID[n.ID] = n
	var order []string
	visited := map[string]bool{n.ID: true}
	var visit func(node workflow.Node)
	visit = func(node workflow.Node) {
		for _, dep := range NodeDeps(node) {
			if visited[dep] {
				continue
			}
			visited[dep] = true
			if dn, ok := byID[dep]; ok {
				visit(dn)
			}
			order = append(order, dep)
		}
	}
	visit(n)
	return order
}

// AncestorApprovalPaths returns the exact paths an approved
// upstream approval gate listed on its card: plan moves surfaced
// from upstream envelopes (the v0.24 organize flow) plus any paths
// declared on the approval node itself. Only these paths may be
// exempted from the workspace-outside gate downstream; every
// other gate (delete/execute/write_script/secret/...) still
// applies (P0-3). Empty = no approved ancestor gate.
func AncestorApprovalPaths(wf *workflow.WorkflowRun, n workflow.Node, upstream map[string]*kernel.Envelope) []string {
	byID := map[string]workflow.Node{}
	for _, wn := range wf.Nodes {
		byID[wn.ID] = wn
	}
	approvedGate := false
	gateAncestors := map[string]bool{}
	var paths []string
	seen := map[string]bool{}
	add := func(v string) {
		if v != "" && !seen[v] {
			seen[v] = true
			paths = append(paths, v)
		}
	}
	visited := map[string]bool{}
	stack := NodeDeps(n)
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if visited[id] {
			continue
		}
		visited[id] = true
		wn, ok := byID[id]
		if !ok {
			continue
		}
		if wn.Type == kernel.NodeApproval {
			if env := upstream[id]; env != nil && kernel.NormalizeEnvelopeStatus(env.Status) == "ok" {
				approvedGate = true
				for _, pth := range policy.NodePaths(SpecOf(wn)) {
					add(pth)
				}
				// Only plan outputs upstream of THIS gate were
				// listed on its card.
				anc := NodeDeps(wn)
				for len(anc) > 0 {
					aid := anc[len(anc)-1]
					anc = anc[:len(anc)-1]
					if gateAncestors[aid] {
						continue
					}
					gateAncestors[aid] = true
					if awn, ok := byID[aid]; ok {
						anc = append(anc, NodeDeps(awn)...)
					}
				}
			}
		}
		stack = append(stack, NodeDeps(wn)...)
	}
	if !approvedGate {
		return nil
	}
	// Plan moves the approval card listed (plan output upstream
	// of the approved gate only).
	for id, env := range upstream {
		if !gateAncestors[id] {
			continue
		}
		if env == nil || env.Data == nil {
			continue
		}
		moves, ok := env.Data["moves"].([]any)
		if !ok {
			continue
		}
		for _, item := range moves {
			if m, ok := item.(map[string]any); ok {
				if v, ok := m["from"].(string); ok {
					add(v)
				}
				if v, ok := m["to"].(string); ok {
					add(v)
				}
			}
		}
	}
	return paths
}

func FirstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// TruncateStr caps s at max runes (not bytes): byte slicing split
// multi-byte UTF-8 (e.g. Chinese prompt summaries) into U+FFFD
// replacement characters. Invalid byte sequences are dropped first so
// a partial rune at a byte-capped boundary cannot leak through either.
func TruncateStr(s string, max int) string {
	if max < 0 {
		max = 0
	}
	s = strings.ToValidUTF8(s, "")
	if r := []rune(s); len(r) > max {
		return string(r[:max])
	}
	return s
}

func FirstAny(vals ...any) any {
	for _, v := range vals {
		if v != nil {
			return v
		}
	}
	return nil
}

// MaskSecretValues hides credential-looking header values on cards
// (names stay visible so the approver sees auth is being sent).
func MaskSecretValues(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	out := map[string]any{}
	for k, val := range m {
		lk := strings.ToLower(k)
		if strings.Contains(lk, "auth") || strings.Contains(lk, "key") ||
			strings.Contains(lk, "token") || strings.Contains(lk, "secret") ||
			strings.Contains(lk, "cookie") {
			out[k] = "***"
		} else {
			out[k] = val
		}
	}
	return out
}

// ApprovedAttempt reports whether this attempt is the human-approved
// re-run (executor sets inputs._approved; the scheduler sets
// config.approved).
func ApprovedAttempt(node workflow.Node, inputs map[string]any) bool {
	return BoolIn(inputs, "_approved") || BoolIn(node.Config, "approved")
}

func NeedsApprovalEnv(summary, hint string) *workflow.Envelope {
	env := workflow.ApprovalEnvelope(Summary(summary), hint)
	env.Data = map[string]any{"error_code": errcode.NeedsApproval}
	return env
}

// Summary caps a summary well under the envelope limit
// (workflow.MaxSummaryRunes) so a long expression/URL/category can
// never invalidate the envelope.
func Summary(s string) string {
	return TruncRunes(strings.TrimSpace(s), 200)
}

func TruncRunes(s string, max int) string {
	if r := []rune(s); len(r) > max {
		return string(r[:max])
	}
	return s
}

// CfgStr reads a string from config first, then inputs (canvas
// parameters live in config; bound upstream values land in inputs).
func CfgStr(node workflow.Node, inputs map[string]any, keys ...string) string {
	if v := StrIn(node.Config, keys...); v != "" {
		return v
	}
	return StrIn(inputs, keys...)
}

func MapIn(m map[string]any, key string) map[string]any {
	if m == nil {
		return nil
	}
	v, _ := m[key].(map[string]any)
	return v
}

// StrList normalizes the shapes a list parameter arrives in:
// comma/semicolon/、-separated string, []any, or []string.
func StrList(v any) []string {
	var out []string
	switch t := v.(type) {
	case string:
		for _, part := range strings.FieldsFunc(t, func(r rune) bool {
			return r == ',' || r == ';' || r == '，' || r == '、' || r == '\n'
		}) {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
	case []any:
		for _, e := range t {
			if s := strings.TrimSpace(Stringify(e)); s != "" {
				out = append(out, s)
			}
		}
	case []string:
		for _, e := range t {
			if s := strings.TrimSpace(e); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

func Stringify(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		if t {
			return "true"
		}
		return "false"
	default:
		raw, err := json.Marshal(t)
		if err != nil {
			return fmt.Sprint(t)
		}
		return string(raw)
	}
}

// TextIn extracts the working text of a node: the first present
// conventional key, else the JSON of all public inputs.
func TextIn(inputs map[string]any) string {
	for _, k := range []string{"text", "output", "content", "objective",
		"prompt", "question", "query", "input", "value", "result", "summary"} {
		if v, ok := inputs[k]; ok && v != nil {
			if s := Stringify(v); strings.TrimSpace(s) != "" {
				return s
			}
		}
	}
	pub := PublicInputs(inputs)
	if len(pub) == 0 {
		return ""
	}
	raw, _ := json.Marshal(pub)
	return string(raw)
}

func UseModel(node workflow.Node, inputs map[string]any) bool {
	return BoolIn(node.Config, "use_model") || BoolIn(inputs, "use_model")
}

// PromptStackIn extracts the upstream stack from inputs.
func PromptStackIn(inputs map[string]any) []string {
	var out []string
	switch v := inputs["_prompt_stack"].(type) {
	case []string:
		out = append(out, v...)
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

// RenderPromptStack formats the stack for downstream model input.
func RenderPromptStack(stack []string) string {
	if len(stack) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Stacked prompts (prompt nodes stacked in order; later ones take higher priority):\n")
	for i, p := range stack {
		fmt.Fprintf(&b, "[%d] %s\n", i+1, p)
	}
	return strings.TrimSpace(b.String())
}

func NumIn(m map[string]any, keys ...string) (float64, bool) {
	for _, k := range keys {
		switch v := m[k].(type) {
		case float64:
			return v, true
		case int:
			return float64(v), true
		case string:
			if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
				return f, true
			}
		}
	}
	return 0, false
}

func ParseItemsJSON(txt string) []any {
	txt = strings.TrimSpace(txt)
	var arr []any
	if json.Unmarshal([]byte(txt), &arr) == nil && len(arr) > 0 {
		return arr
	}
	var obj map[string]any
	if json.Unmarshal([]byte(txt), &obj) == nil {
		return ItemsFromData(obj)
	}
	return nil
}

func ItemsFromData(d map[string]any) []any {
	if d == nil {
		return nil
	}
	if items, ok := d["items"].([]any); ok && len(items) > 0 {
		return items
	}
	if ed, ok := d["envelope_data"].(map[string]any); ok {
		return ItemsFromData(ed)
	}
	return nil
}

// iterationSummary is the text a loop round is judged and reported
// by: each node's summary PLUS its data.output/text/result/content
// (truncated). Template/code/aggregator nodes put their real output
// in data, not summary — without it, each-round summaries show
// nothing per item and condition_loop contains: can never match
// template/code output. Node ids sorted for deterministic text.
func IterationSummary(res *workflow.RunResult) (string, string) {
	ids := make([]string, 0, len(res.Results))
	for id, env := range res.Results {
		if env != nil {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	var parts []string
	for _, id := range ids {
		env := res.Results[id]
		part := id + ": " + env.Summary
		for _, k := range []string{"output", "text", "result", "content"} {
			v, ok := env.Data[k]
			if !ok || v == nil {
				continue
			}
			out := strings.TrimSpace(Stringify(v))
			if out == "" || strings.Contains(env.Summary, out) {
				break
			}
			part += " | " + TruncateStr(out, 500)
			break
		}
		parts = append(parts, part)
	}
	return string(res.Status), strings.Join(parts, "\n")
}

// difyParseJSONValue parses s as a JSON object/array, else nil.
func ParseJSONValue(s string) any {
	if s == "" || (s[0] != '{' && s[0] != '[') {
		return nil
	}
	var v any
	if json.Unmarshal([]byte(s), &v) != nil {
		return nil
	}
	return v
}
