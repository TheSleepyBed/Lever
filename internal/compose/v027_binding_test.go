package compose

import (
	"testing"

	"lever/internal/state"
)

func TestResolveBindingsCheckedReportsUnresolved(t *testing.T) {
	up := map[string]*state.Envelope{
		"a": {Status: state.EnvelopeOK, Summary: "done", Data: map[string]any{"output": "hello"}},
	}
	out, unresolved := resolveBindingsChecked(map[string]any{
		"ok":      "{{a.output}}",
		"missing": "value={{b.output}}",
		"field":   "{{a.data.nope}}",
		"param":   "{{param.topic}}",
		"single":  "{{item}}",
	}, up)
	if out["ok"] != "hello" {
		t.Fatalf("resolved binding lost: %v", out["ok"])
	}
	if len(unresolved) != 2 {
		t.Fatalf("unresolved=%v want b.output and a.data.nope", unresolved)
	}
}
