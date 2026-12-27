package workflow

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// bindingPattern matches {{node_id.output}}, {{node_id.summary}},
// {{node_id.artifacts}} and {{node_id.data.some_key}} references inside
// string inputs. The scheduler resolves them (P1-02); a model only
// writes the reference, never copies upstream data into its context.
var bindingPattern = regexp.MustCompile(`\{\{\s*([A-Za-z][A-Za-z0-9_-]*)\.(output|summary|artifacts|data(?:\.[A-Za-z][A-Za-z0-9_]*)?)\s*\}\}`)

// BindingRefs returns the distinct upstream node ids referenced by a
// node's inputs/config string values.
func BindingRefs(n Node) []string {
	seen := map[string]bool{}
	var refs []string
	var walk func(v any)
	walk = func(v any) {
		switch t := v.(type) {
		case string:
			for _, m := range bindingPattern.FindAllStringSubmatch(t, -1) {
				if !seen[m[1]] {
					seen[m[1]] = true
					refs = append(refs, m[1])
				}
			}
		case map[string]any:
			for _, vv := range t {
				walk(vv)
			}
		case []any:
			for _, vv := range t {
				walk(vv)
			}
		}
	}
	walk(n.Inputs)
	walk(n.Config)
	sort.Strings(refs)
	return refs
}

// Dependencies returns the effective dependency set of a node:
// declared DependsOn plus nodes referenced by input bindings.
func Dependencies(n Node) []string {
	seen := map[string]bool{}
	var deps []string
	for _, d := range append(append([]string{}, n.DependsOn...), BindingRefs(n)...) {
		if !seen[d] {
			seen[d] = true
			deps = append(deps, d)
		}
	}
	sort.Strings(deps)
	return deps
}

// CycleError reports a dependency cycle with the offending path.
type CycleError struct{ Path []string }

func (e *CycleError) Error() string {
	return "workflow: dependency cycle: " + strings.Join(e.Path, " -> ")
}

// TopoSort returns nodes in dependency order (dependencies first).
// Ties break by node id so execution order is deterministic. A cycle
// yields *CycleError naming the loop.
func TopoSort(nodes []Node) ([]Node, error) {
	byID := map[string]Node{}
	for _, n := range nodes {
		byID[n.ID] = n
	}
	const (
		white = 0
		gray  = 1
		black = 2
	)
	color := map[string]int{}
	var order []Node
	var stack []string
	var visit func(id string) error
	visit = func(id string) error {
		switch color[id] {
		case black:
			return nil
		case gray:
			// Extract the cycle from the DFS stack.
			start := 0
			for i, s := range stack {
				if s == id {
					start = i
					break
				}
			}
			return &CycleError{Path: append(append([]string{}, stack[start:]...), id)}
		}
		n, ok := byID[id]
		if !ok {
			return fmt.Errorf("workflow: unknown node %q in dependency graph", id)
		}
		color[id] = gray
		stack = append(stack, id)
		for _, dep := range Dependencies(n) {
			if err := visit(dep); err != nil {
				return err
			}
		}
		stack = stack[:len(stack)-1]
		color[id] = black
		order = append(order, n)
		return nil
	}
	ids := make([]string, 0, len(nodes))
	for _, n := range nodes {
		ids = append(ids, n.ID)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if err := visit(id); err != nil {
			return nil, err
		}
	}
	return order, nil
}

// resolveBindings substitutes {{node.output}} style references in a
// deep copy of inputs using completed node envelopes. A whole-string
// binding keeps the referenced value's type; an embedded binding is
// stringified. Missing data is an error, never an empty guess.
func resolveBindings(inputs map[string]any, results map[string]*Envelope) (map[string]any, error) {
	if inputs == nil {
		return map[string]any{}, nil
	}
	out := make(map[string]any, len(inputs))
	for k, v := range inputs {
		rv, err := resolveValue(v, results)
		if err != nil {
			return nil, fmt.Errorf("input %q: %w", k, err)
		}
		out[k] = rv
	}
	return out, nil
}

func resolveValue(v any, results map[string]*Envelope) (any, error) {
	switch t := v.(type) {
	case string:
		matches := bindingPattern.FindAllStringSubmatchIndex(t, -1)
		if len(matches) == 0 {
			return t, nil
		}
		if len(matches) == 1 && matches[0][0] == 0 && matches[0][1] == len(t) {
			return bindingValue(t[matches[0][2]:matches[0][3]], t[matches[0][4]:matches[0][5]], results)
		}
		var b strings.Builder
		last := 0
		for _, m := range matches {
			b.WriteString(t[last:m[0]])
			val, err := bindingValue(t[m[2]:m[3]], t[m[4]:m[5]], results)
			if err != nil {
				return nil, err
			}
			b.WriteString(stringify(val))
			last = m[1]
		}
		b.WriteString(t[last:])
		return b.String(), nil
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, vv := range t {
			rv, err := resolveValue(vv, results)
			if err != nil {
				return nil, err
			}
			out[k] = rv
		}
		return out, nil
	case []any:
		out := make([]any, len(t))
		for i, vv := range t {
			rv, err := resolveValue(vv, results)
			if err != nil {
				return nil, err
			}
			out[i] = rv
		}
		return out, nil
	default:
		return v, nil
	}
}

func bindingValue(nodeID, field string, results map[string]*Envelope) (any, error) {
	env, ok := results[nodeID]
	if !ok || env == nil {
		return nil, fmt.Errorf("binding {{%s.%s}}: node has no completed output", nodeID, field)
	}
	switch {
	case field == "output":
		if env.Data != nil {
			if v, ok := env.Data["output"]; ok {
				return v, nil
			}
		}
		return env.Summary, nil
	case field == "summary":
		return env.Summary, nil
	case field == "artifacts":
		out := make([]any, len(env.Artifacts))
		for i, a := range env.Artifacts {
			out[i] = a
		}
		return out, nil
	case field == "data":
		return env.Data, nil
	case strings.HasPrefix(field, "data."):
		key := strings.TrimPrefix(field, "data.")
		if env.Data == nil {
			return nil, fmt.Errorf("binding {{%s.%s}}: upstream data is empty", nodeID, field)
		}
		v, ok := env.Data[key]
		if !ok {
			return nil, fmt.Errorf("binding {{%s.%s}}: key not present in upstream data", nodeID, field)
		}
		return v, nil
	}
	return nil, fmt.Errorf("binding {{%s.%s}}: unknown field", nodeID, field)
}

func stringify(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case nil:
		return ""
	default:
		return fmt.Sprint(v)
	}
}
