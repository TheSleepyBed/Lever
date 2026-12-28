package policy_test

import (
	"strings"
	"testing"

	"lever/internal/policy"
	"lever/internal/state"
)

func TestDecideLevels(t *testing.T) {
	cases := []struct {
		name string
		node state.Node
		want policy.Level
		// allow / needApproval expectations
		allow, approval bool
	}{
		{"file_list read_only", state.Node{Type: state.NodeTool, Preset: "file_list", SideEffect: state.SideEffectReadOnly}, policy.L0, true, false},
		{"file_read inferred", state.Node{Type: state.NodeTool, Preset: "file_read"}, policy.L0, true, false},
		{"llm inferred", state.Node{Type: state.NodeLLM, Preset: "fast"}, policy.L0, true, false},
		{"memory read", state.Node{Type: state.NodeMemory, SideEffect: state.SideEffectReadOnly}, policy.L0, true, false},
		{"search read", state.Node{Type: state.NodeSearch, SideEffect: state.SideEffectReadOnly}, policy.L1, true, false},
		{"write", state.Node{Type: state.NodeMemory, SideEffect: state.SideEffectWrite}, policy.L2, false, true},
		{"external", state.Node{Type: state.NodeTool, Preset: "file_read", SideEffect: state.SideEffectExternal}, policy.L3, false, true},
		{"destructive forbidden", state.Node{Type: state.NodeTool, Preset: "file_read", SideEffect: state.SideEffectDestructive}, policy.L4, false, true},
		{"approval node is the gate", state.Node{Type: state.NodeApproval}, policy.L0, true, false},
		{"unknown side effect fails closed", state.Node{Type: state.NodeTool, Preset: "file_read", SideEffect: "yolo"}, policy.L3, false, true},
		{"unknown type fails closed", state.Node{Type: "shell"}, policy.L3, false, true},
		{"permission escalates read_only to write", state.Node{Type: state.NodeTool, Preset: "file_read", SideEffect: state.SideEffectReadOnly, Permissions: []string{"write"}}, policy.L2, false, true},
		{"permission escalates to destructive", state.Node{Type: state.NodeLLM, Preset: "fast", Permissions: []string{"destructive"}}, policy.L4, false, true},
		{"memory_write permission is L2", state.Node{Type: state.NodeMemory, Permissions: []string{"memory_write"}}, policy.L2, false, true},
	}
	for _, tc := range cases {
		d := policy.Decide(tc.node)
		if d.Level != tc.want || d.Allow != tc.allow || d.NeedApproval != tc.approval {
			t.Errorf("%s: Decide = %+v, want level=%s allow=%v approval=%v",
				tc.name, d, tc.want, tc.allow, tc.approval)
		}
		if d.Reason == "" || !strings.Contains(d.Reason, tc.want.String()) {
			t.Errorf("%s: Reason %q must name the level", tc.name, d.Reason)
		}
	}
	// L4 contract: Reason mentions L4 and Allow is false.
	d := policy.Decide(state.Node{Type: state.NodeTool, SideEffect: state.SideEffectDestructive})
	if d.Allow || !strings.Contains(d.Reason, "L4") {
		t.Fatalf("L4 decision = %+v", d)
	}
}

func TestValidateNode(t *testing.T) {
	valid := []state.Node{
		{ID: "a", Type: state.NodeLLM, Preset: "fast"},
		{ID: "a", Type: state.NodeLLM, Preset: "accurate", SideEffect: state.SideEffectReadOnly, TimeoutMs: 1000},
		{ID: "a", Type: state.NodeLLM, Preset: "long"},
		{ID: "a", Type: state.NodeTool, Preset: "file_list", Permissions: []string{"file_list"}},
		{ID: "a", Type: state.NodeTool, Preset: "file_read"},
		{ID: "a", Type: state.NodeApproval},
		{ID: "a", Type: state.NodeApproval, Preset: "approve"},
		{ID: "a", Type: state.NodeMemory, Preset: "memory_read"},
		{ID: "a", Type: state.NodeMemory, Preset: "memory_propose", Permissions: []string{"memory_write"}},
		{ID: "a", Type: state.NodeSearch, Preset: "web_search"},
		{ID: "a", Type: state.NodeBrowser, Preset: "open_page"},
		{ID: "a", Type: state.NodeFile, Preset: "file_write"},
		{ID: "a", Type: state.NodeSkill, Preset: "video-understanding"},
		{ID: "a", Type: state.NodeLLM, Preset: "fast", DependsOn: []string{"b", "c"}},
	}
	for _, n := range valid {
		if err := policy.ValidateNode(n); err != nil {
			t.Errorf("ValidateNode(%+v) = %v, want nil", n, err)
		}
	}

	invalid := []struct {
		node    state.Node
		wantSub string
	}{
		{state.Node{Type: state.NodeLLM, Preset: "fast"}, "id"},
		{state.Node{ID: "a", Type: state.NodeLLM, Preset: "turbo"}, "preset"},
		{state.Node{ID: "a", Type: state.NodeLLM}, "preset"},
		{state.Node{ID: "a", Type: state.NodeTool, Preset: "file_delete"}, "preset"},
		{state.Node{ID: "a", Type: state.NodeSearch, Preset: "web"}, "preset"},
		{state.Node{ID: "a", Type: state.NodeFetch}, "preset"},
		{state.Node{ID: "a", Type: state.NodeBrowser}, "preset"},
		{state.Node{ID: "a", Type: state.NodeMCP}, "preset"},
		{state.Node{ID: "a", Type: "shell", Preset: "rm"}, "unknown node type"},
		{state.Node{ID: "a", Type: state.NodeLLM, Preset: "fast", SideEffect: "yolo"}, "side_effect"},
		{state.Node{ID: "a", Type: state.NodeLLM, Preset: "fast", TimeoutMs: -1}, "timeout_ms"},
		{state.Node{ID: "a", Type: state.NodeLLM, Preset: "fast", DependsOn: []string{"a"}}, "itself"},
		{state.Node{ID: "a", Type: state.NodeLLM, Preset: "fast", DependsOn: []string{"b", "b"}}, "twice"},
		{state.Node{ID: "a", Type: state.NodeTool, Preset: "file_read", Permissions: []string{"root"}}, "unregistered permission"},
	}
	for _, tc := range invalid {
		err := policy.ValidateNode(tc.node)
		if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
			t.Errorf("ValidateNode(%+v) = %v, want error containing %q", tc.node, err, tc.wantSub)
		}
	}
}

func TestCapabilities(t *testing.T) {
	caps := policy.Capabilities()
	byName := map[string]map[string]any{}
	for _, c := range caps {
		name, _ := c["name"].(string)
		if name == "" {
			t.Fatalf("capability without name: %v", c)
		}
		byName[name] = c
	}
	for _, name := range []string{"llm", "tool", "file", "search", "fetch", "browser", "approval", "memory", "skill", "mcp"} {
		c, ok := byName[name]
		if !ok || c["available"] != true || c["reserved"] != false {
			t.Errorf("capability %s = %v, want available (all node types wired)", name, c)
		}
	}
}

func TestParseEnvelopeClean(t *testing.T) {
	env, err := policy.ParseEnvelope(
		`{"status":"ok","summary":"提取了 8 条","artifacts":["a.md"],"data":{"n":8},"error":null,"next_hint":"继续"}`)
	if err != nil {
		t.Fatal(err)
	}
	if env.Status != "ok" || env.Summary != "提取了 8 条" || len(env.Artifacts) != 1 ||
		env.Data["n"] != float64(8) || env.Error != nil || env.NextHint != "继续" {
		t.Fatalf("env = %+v", env)
	}
}

func TestParseEnvelopeTolerance(t *testing.T) {
	cases := []struct {
		name       string
		raw        string
		wantStatus string
		check      func(t *testing.T, env *state.Envelope)
	}{
		{
			name:       "prose and code fence around JSON",
			raw:        "好的，结果如下：\n```json\n{\"status\":\"ok\",\"summary\":\"done\"}\n```\n以上。",
			wantStatus: "ok",
			check: func(t *testing.T, env *state.Envelope) {
				if env.Artifacts == nil || env.Data == nil {
					t.Fatalf("missing optional fields not filled: %+v", env)
				}
			},
		},
		{
			name:       "status alias success",
			raw:        `{"status":"Success","summary":"x"}`,
			wantStatus: "ok",
		},
		{
			name:       "status alias failed with string error",
			raw:        `{"status":"failed","summary":"boom","error":"disk full"}`,
			wantStatus: "failed",
			check: func(t *testing.T, env *state.Envelope) {
				if env.Error == nil || env.Error.Message != "disk full" {
					t.Fatalf("error not normalized: %+v", env.Error)
				}
			},
		},
		{
			name:       "missing status inferred ok",
			raw:        `{"summary":"just a summary"}`,
			wantStatus: "ok",
		},
		{
			name:       "missing status inferred error",
			raw:        `{"summary":"bad","error":{"code":"io","message":"nope"}}`,
			wantStatus: "failed",
			check: func(t *testing.T, env *state.Envelope) {
				if env.Error.Code != "io" {
					t.Fatalf("error code = %+v", env.Error)
				}
			},
		},
		{
			name:       "error status without error object gets one filled",
			raw:        `{"status":"error","summary":"it broke"}`,
			wantStatus: "failed",
			check: func(t *testing.T, env *state.Envelope) {
				if env.Error == nil || env.Error.Message != "it broke" {
					t.Fatalf("error not filled: %+v", env)
				}
			},
		},
		{
			name:       "awaiting approval alias",
			raw:        `{"status":"need_approval","summary":"需要确认"}`,
			wantStatus: "needs_approval",
		},
		{
			name:       "partial",
			raw:        `{"status":"partial","summary":"一半"}`,
			wantStatus: "partial",
		},
		{
			name:       "case-insensitive keys, bare-string artifacts, non-object data",
			raw:        `{"Status":"OK","Summary":"x","Artifacts":"out.md","Data":[1,2]}`,
			wantStatus: "ok",
			check: func(t *testing.T, env *state.Envelope) {
				if len(env.Artifacts) != 1 || env.Artifacts[0] != "out.md" {
					t.Fatalf("artifacts = %v", env.Artifacts)
				}
				if _, ok := env.Data["value"]; !ok {
					t.Fatalf("data not wrapped: %v", env.Data)
				}
			},
		},
		{
			name:       "trailing commas repaired",
			raw:        `{"status":"ok","summary":"x","data":{"a":1,},}`,
			wantStatus: "ok",
		},
		{
			name:       "truncated object closed",
			raw:        `{"status":"ok","summary":"half written","data":{"n":3}`,
			wantStatus: "ok",
			check: func(t *testing.T, env *state.Envelope) {
				if env.Summary != "half written" {
					t.Fatalf("summary = %q", env.Summary)
				}
			},
		},
		{
			name:       "braces inside strings do not end the object",
			raw:        `prefix {"status":"ok","summary":"a } brace { here"} suffix`,
			wantStatus: "ok",
			check: func(t *testing.T, env *state.Envelope) {
				if env.Summary != "a } brace { here" {
					t.Fatalf("summary = %q", env.Summary)
				}
			},
		},
		{
			name:       "ok status drops stale error",
			raw:        `{"status":"ok","summary":"x","error":{"code":"old","message":"stale"}}`,
			wantStatus: "ok",
			check: func(t *testing.T, env *state.Envelope) {
				if env.Error != nil {
					t.Fatalf("stale error kept: %+v", env.Error)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env, err := policy.ParseEnvelope(tc.raw)
			if err != nil {
				t.Fatalf("ParseEnvelope: %v", err)
			}
			if env.Status != tc.wantStatus {
				t.Fatalf("status = %q, want %q", env.Status, tc.wantStatus)
			}
			if tc.check != nil {
				tc.check(t, env)
			}
		})
	}
}

func TestParseEnvelopeSummaryTruncation(t *testing.T) {
	long := strings.Repeat("字", 250)
	env, err := policy.ParseEnvelope(`{"status":"ok","summary":"` + long + `"}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := len([]rune(env.Summary)); got != 200 {
		t.Fatalf("summary runes = %d, want 200", got)
	}
}

func TestParseEnvelopeErrors(t *testing.T) {
	for _, raw := range []string{
		"",
		"no json here at all",
		`{"status":"banana","summary":"x"}`,
		`{"status":}`, // unrecoverable syntax
	} {
		if _, err := policy.ParseEnvelope(raw); err == nil {
			t.Errorf("ParseEnvelope(%q) must error", raw)
		}
	}
}

func TestParseEnvelopeFoldsTopLevelMoves(t *testing.T) {
	env, err := policy.ParseEnvelope(`{"status":"ok","summary":"plan","moves":[{"from":"/a/x.txt","to":"/a/docs/x.txt"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	moves, ok := env.Data["moves"].([]any)
	if !ok || len(moves) != 1 {
		t.Fatalf("moves not folded into data: %+v", env.Data)
	}
}

func TestParseEnvelopeExtractsMovesFromSummary(t *testing.T) {
	raw := "```json\n{\"status\":\"ok\",\"summary\":\"done data.moves=[{\\\"from\\\":\\\"/a/x.txt\\\",\\\"to\\\":\\\"/a/docs/x.txt\\\"}]\",\"artifacts\":[]}\n```"
	env, err := policy.ParseEnvelope(raw)
	if err != nil {
		t.Fatal(err)
	}
	moves, ok := env.Data["moves"].([]any)
	if !ok || len(moves) != 1 {
		t.Fatalf("moves not extracted: %+v", env.Data)
	}
}
