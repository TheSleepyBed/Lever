package browser

// Strict browser-tool parameter validation (stage-1 fix).
//
// ExecuteToolAs used to read arguments through silent-coercion
// helpers: a string ref became 0, a string clear became false, an
// unknown key was ignored and an illegal wait_until was only
// noticed after the navigation had already happened (or never).
// A small model that mistypes a parameter then got a confusing
// downstream failure (bad ref / stale snapshot) instead of being
// told exactly which parameter was wrong.
//
// Now every known tool's arguments are validated against the
// Tools() spec before any session/process work: unknown keys,
// wrong JSON types (string ref, string clear, non-integral
// numbers), missing required parameters and illegal enum values
// (wait_until) all fail with browser_invalid_params naming the
// parameter and the expected type. Nothing is coerced: JSON
// numbers must be integral for integer parameters, booleans must
// be booleans, strings must be strings. The only accepted
// flexibility is roles as a comma-separated string or a string
// array (both shapes the a11y tool has always documented), and
// integer values arriving as Go int/int64/json.Number from
// in-process callers (workflow nodes), which are exact types,
// not coercions.

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"

	"lever/internal/infrastructure/errcode"
)

// invalidParams builds the structured parameter error. The
// message names the tool, the parameter and what was expected;
// it never echoes the offending value (a mistyped text/password
// parameter must not bounce back into logs or the model context
// beyond what the model itself sent).
func invalidParams(tool, param, want string) *Error {
	return &Error{Code: errcode.BrowserInvalidParams,
		Message: fmt.Sprintf("%s: parameter %q %s", tool, param, want)}
}

// paramKinds is the JSON type of every browser-tool parameter,
// keyed by parameter name (names are unique across tools).
var paramKinds = map[string]string{
	"url": "string", "wait_until": "string", "session_id": "string",
	"snapshot_id": "string", "text": "string", "key": "string",
	"condition": "string", "selector": "string", "url_contains": "string",
	"query": "string", "root_snapshot_id": "string", "action": "string",
	"path": "string", "kind": "string",
	"offset": "integer", "limit": "integer", "ref": "integer",
	"root_ref": "integer", "max_depth": "integer", "dy": "integer", "dx": "integer",
	"timeout_ms": "integer",
	"clear":      "boolean", "interactive_only": "boolean",
	"selector_visible": "boolean",
	"x":                "number", "y": "number", "to_x": "number", "to_y": "number",
	"roles": "string or string array",
}

// requiredParams must be present (and, for strings, non-empty
// unless listed in allowEmptyParams) for the tool to run at all.
var requiredParams = map[string][]string{
	"browser_navigate":      {"url"},
	"browser_click":         {"snapshot_id", "ref"},
	"browser_type":          {"snapshot_id", "ref", "text"},
	"browser_press":         {"key"},
	"browser_scroll":        {"dy"},
	"browser_mouse":         {"action", "x", "y"},
	"browser_upload":        {"snapshot_id", "ref", "path"},
	"browser_session_close": {"session_id"},
}

// allowEmptyParams may be present-but-empty (clearing a field by
// typing "" is a legitimate act).
var allowEmptyParams = map[string]bool{"text": true}

// toolSpec returns the Tools() entry for name, or nil.
func toolSpec(name string) *ToolSpec {
	for _, t := range Tools() {
		if t.Name == name {
			spec := t
			return &spec
		}
	}
	return nil
}

// validateToolParams checks args against the tool spec. Unknown
// tool names return nil here so ExecuteToolAs keeps answering
// browser_unknown_tool for them.
func validateToolParams(name string, args map[string]any) error {
	spec := toolSpec(name)
	if spec == nil {
		return nil
	}
	allowed := make(map[string]bool, len(spec.Args))
	for _, p := range spec.Args {
		allowed[p] = true
	}
	// Unknown keys first, sorted for a deterministic message.
	var unknown []string
	for k := range args {
		if !allowed[k] {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return invalidParams(name, unknown[0],
			fmt.Sprintf("is not a parameter of %s (allowed: %s); unknown parameters are rejected, not ignored",
				name, strings.Join(spec.Args, ", ")))
	}
	for _, p := range spec.Args {
		v, present := args[p]
		if !present || v == nil {
			continue
		}
		if err := checkParamType(name, p, v); err != nil {
			return err
		}
	}
	for _, p := range requiredParams[name] {
		v, present := args[p]
		if !present || v == nil {
			return invalidParams(name, p, "is required")
		}
		if s, ok := v.(string); ok && s == "" && !allowEmptyParams[p] {
			return invalidParams(name, p, "is required (empty string given)")
		}
	}
	// Value-domain checks that are parameter errors, not page
	// errors: they must fail before any navigation/session work.
	if name == "browser_navigate" {
		if w, _ := args["wait_until"].(string); w != "" {
			if _, err := normaliseWaitUntil(w); err != nil {
				return err
			}
		}
	}
	for _, p := range []string{"ref", "root_ref"} {
		if v, present := args[p]; present && v != nil {
			if n, ok := paramInt(v); ok && n < 1 {
				return invalidParams(name, p, "must be a positive integer ref from the current snapshot")
			}
		}
	}
	for _, p := range []string{"offset", "limit", "max_depth", "timeout_ms"} {
		if v, present := args[p]; present && v != nil {
			if n, ok := paramInt(v); ok && n < 0 {
				return invalidParams(name, p, "must not be negative")
			}
		}
	}
	return nil
}

func checkParamType(tool, param string, v any) error {
	kind := paramKinds[param]
	switch kind {
	case "string":
		if _, ok := v.(string); !ok {
			return invalidParams(tool, param, fmt.Sprintf("must be a string, got %s", jsonTypeName(v)))
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			return invalidParams(tool, param, fmt.Sprintf("must be a boolean (true/false), got %s", jsonTypeName(v)))
		}
	case "integer":
		if _, ok := paramInt(v); !ok {
			return invalidParams(tool, param, fmt.Sprintf("must be an integer, got %s", jsonTypeName(v)))
		}
	case "number":
		if _, ok := paramFloat(v); !ok {
			return invalidParams(tool, param, fmt.Sprintf("must be a number, got %s", jsonTypeName(v)))
		}
	case "string or string array":
		switch t := v.(type) {
		case string:
		case []string:
		case []any:
			for _, e := range t {
				if _, ok := e.(string); !ok {
					return invalidParams(tool, param, "must be a string or an array of strings")
				}
			}
		default:
			return invalidParams(tool, param, fmt.Sprintf("must be a string or an array of strings, got %s", jsonTypeName(v)))
		}
	}
	return nil
}

func jsonTypeName(v any) string {
	switch v.(type) {
	case string:
		return "string"
	case bool:
		return "boolean"
	case float64, float32, int, int64, json.Number:
		return "number"
	case []any, []string:
		return "array"
	case map[string]any:
		return "object"
	case nil:
		return "null"
	default:
		return fmt.Sprintf("%T", v)
	}
}

// paramInt extracts an exact integer. A JSON number must be
// integral (2.0 is the integer 2; 2.5 and "2" are errors, never
// truncated/coerced).
func paramInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if n == math.Trunc(n) && !math.IsInf(n, 0) && math.Abs(n) < 1<<53 {
			return int(n), true
		}
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i), true
		}
	}
	return 0, false
}

func paramFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, !math.IsNaN(n) && !math.IsInf(n, 0)
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

// normaliseWaitUntil validates a browser_navigate wait_until
// value: only the three readiness conditions are legal there
// (text/selector/url belong to browser_wait). Aliases match
// normaliseWaitCondition. "" means the default (load).
func normaliseWaitUntil(w string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(w)) {
	case "":
		return "", nil
	case "domcontentloaded", "dom_content_loaded", "interactive":
		return "domcontentloaded", nil
	case "load":
		return "load", nil
	case "networkidle", "network_idle", "network-idle":
		return "networkidle", nil
	default:
		return "", invalidParams("browser_navigate", "wait_until",
			fmt.Sprintf("must be domcontentloaded|load|networkidle, got %q", w))
	}
}
