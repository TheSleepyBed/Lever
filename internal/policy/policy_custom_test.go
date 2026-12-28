package policy

import (
	"testing"

	"lever/internal/customnode"
	"lever/internal/state"
)

func customNode(kind string, side state.SideEffect, withSnapshot bool) state.Node {
	n := state.Node{ID: "n1", Type: state.NodeCustom, Preset: "my-def",
		SideEffect: side, Config: map[string]any{}}
	if withSnapshot {
		def := &customnode.Definition{ID: "my-def", Name: "x",
			Outputs:   []customnode.Port{{Name: "out"}},
			Execution: customnode.Execution{Kind: kind}}
		switch kind {
		case customnode.KindPrompt:
			def.Execution.Prompt = "hi"
		case customnode.KindCode:
			def.Execution.Language, def.Execution.Code = "python", "print(1)"
		case customnode.KindHTTP:
			def.Execution.Method, def.Execution.URL = "GET", "https://example.com"
		}
		def.Normalize()
		n.Config["custom_definition"] = def.Snapshot()
	}
	return n
}

// Declared read_only must never downgrade a code/http custom node;
// prompt is L0; no snapshot fails closed at L3.
func TestDecideCustomNode(t *testing.T) {
	cases := []struct {
		node  state.Node
		level Level
		allow bool
	}{
		{customNode("prompt", state.SideEffectReadOnly, true), L0, true},
		{customNode("code", state.SideEffectReadOnly, true), L3, false},
		{customNode("http", state.SideEffectReadOnly, true), L3, false},
		{customNode("code", "", false), L3, false},
		{customNode("prompt", state.SideEffectDestructive, true), L4, false},
	}
	for _, tc := range cases {
		if err := ValidateNode(tc.node); err != nil {
			t.Fatalf("ValidateNode(%v): %v", tc.node.Config, err)
		}
		dec := Decide(tc.node)
		if dec.Level != tc.level || dec.Allow != tc.allow {
			t.Errorf("Decide(kind snapshot=%v side=%q) = %+v, want level %v allow %v",
				tc.node.Config["custom_definition"] != nil, tc.node.SideEffect, dec, tc.level, tc.allow)
		}
	}
	bad := customNode("prompt", "", true)
	bad.Preset = "Bad Preset"
	if err := ValidateNode(bad); err == nil {
		t.Fatal("malformed custom preset accepted")
	}
}
