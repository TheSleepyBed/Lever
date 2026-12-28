package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func llmNode(id string, deps ...string) Node {
	return Node{ID: id, Type: NodeLLM, Preset: "fast", Role: RoleAnalyst,
		Goal: "do " + id, DependsOn: deps}
}

func TestValidateNodeRejectsInventedTypeAndPreset(t *testing.T) {
	bad := []Node{
		{ID: "a", Type: "teleport", Goal: "x"},
		{ID: "a", Type: NodeLLM, Preset: "turbo", Role: RoleCoder, Goal: "x"},
		{ID: "a", Type: NodeLLM, Preset: "fast", Role: "superuser", Goal: "x"},
		{ID: "a", Type: NodeLLM, Preset: "fast", Goal: "x"}, // no role
		{ID: "a", Type: NodeTool, Preset: "rm_rf", Goal: "x"},
		{ID: "a", Type: NodeSkill, Preset: "Bad Skill!", Goal: "x"},
		{ID: "1bad", Type: NodeTool, Preset: "file_read"},
		{ID: "a", Type: NodeTool, Preset: "file_read", TimeoutMs: -1},
		{ID: "a", Type: NodeTool, Preset: "file_read", SideEffect: "yolo"},
		{ID: "a", Type: NodeTool, Preset: "file_read", DependsOn: []string{"a"}},
	}
	for i, n := range bad {
		if err := ValidateNode(n); err == nil {
			t.Errorf("case %d: expected rejection, got nil (%+v)", i, n)
		}
	}
	good := []Node{
		llmNode("a"),
		{ID: "b", Type: NodeFile, Preset: "file_write", SideEffect: SideEffectWrite},
		{ID: "c", Type: NodeSkill, Preset: "video-understanding"},
		{ID: "d", Type: NodeMCP, Preset: "playwright"},
		{ID: "e", Type: NodeApproval, Preset: "approve"},
		{ID: "f", Type: NodeSearch, Preset: "web_search"},
		{ID: "g", Type: NodeBrowser, Preset: "snapshot"},
		{ID: "h", Type: NodeMemory, Preset: "memory_read"},
		{ID: "i", Type: NodeFetch, Preset: "fetch_url"},
	}
	for _, n := range good {
		if err := ValidateNode(n); err != nil {
			t.Errorf("valid node %+v rejected: %v", n, err)
		}
	}
}

func TestParseWorkflowStrict(t *testing.T) {
	if _, err := ParseWorkflow([]byte(`{"id":"w","title":"t","nodes":[{"id":"a","type":"llm","preset":"fast","role":"coder","goal":"x","evil":1}]}`)); err == nil {
		t.Fatal("unknown field must be rejected")
	}
	if _, err := ParseWorkflow([]byte(`{"id":"w","title":"t","nodes":[]}`)); err == nil {
		t.Fatal("empty workflow must be rejected")
	}
	wf, err := ParseWorkflow([]byte(`{"id":"w","title":"t","nodes":[{"id":"a","type":"llm","preset":"fast","role":"coder","goal":"x"}]}`))
	if err != nil || wf.ID != "w" {
		t.Fatalf("valid workflow rejected: %v", err)
	}
}

func TestTopoSortAndCycle(t *testing.T) {
	nodes := []Node{llmNode("c", "b"), llmNode("a"), llmNode("b", "a")}
	order, err := TopoSort(nodes)
	if err != nil {
		t.Fatal(err)
	}
	if order[0].ID != "a" || order[1].ID != "b" || order[2].ID != "c" {
		t.Fatalf("bad order: %v", order)
	}
	cyclic := []Node{llmNode("a", "c"), llmNode("b", "a"), llmNode("c", "b")}
	_, err = TopoSort(cyclic)
	var cyc *CycleError
	if !errors.As(err, &cyc) {
		t.Fatalf("expected CycleError, got %v", err)
	}
	// Binding-only cycle must also be caught.
	bindCycle := []Node{
		{ID: "a", Type: NodeLLM, Preset: "fast", Role: RoleCoder, Goal: "x",
			Inputs: map[string]any{"v": "{{b.output}}"}},
		{ID: "b", Type: NodeLLM, Preset: "fast", Role: RoleCoder, Goal: "x",
			Inputs: map[string]any{"v": "{{a.output}}"}},
	}
	if _, err := TopoSort(bindCycle); err == nil {
		t.Fatal("binding cycle not detected")
	}
	wf := &Workflow{ID: "w", Nodes: []Node{llmNode("a", "ghost")}}
	if err := wf.Validate(); err == nil {
		t.Fatal("unknown dependency must be rejected")
	}
}

func TestExecutorBindingsAndOrder(t *testing.T) {
	var mu sync.Mutex
	var order []string
	handler := func(ctx context.Context, n Node, inputs map[string]any) (*Envelope, error) {
		mu.Lock()
		order = append(order, n.ID)
		mu.Unlock()
		if n.ID == "b" && inputs["from_a"] != "A-OUT" {
			t.Errorf("binding not resolved: %v", inputs)
		}
		return OKEnvelope("done "+n.ID, map[string]any{"output": strings.ToUpper(n.ID) + "-OUT"}, nil), nil
	}
	ex := &Executor{Handlers: map[NodeType]NodeHandler{NodeLLM: handler}}
	wf := &Workflow{ID: "w1", Title: "t", Nodes: []Node{
		llmNode("a"),
		{ID: "b", Type: NodeLLM, Preset: "fast", Role: RoleWriter, Goal: "use a",
			Inputs: map[string]any{"from_a": "{{a.output}}", "note": "saw {{a.summary}}"}},
		llmNode("c", "b"),
		llmNode("d", "c"),
		llmNode("e", "d"),
	}}
	res, err := ex.Run(context.Background(), wf, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != RunCompleted {
		t.Fatalf("status=%s states=%v", res.Status, res.States)
	}
	if strings.Join(order, ",") != "a,b,c,d,e" {
		t.Fatalf("order=%v", order)
	}
}

func TestExecutorModelSerialNonModelParallel(t *testing.T) {
	var inFlight, maxModel, maxTool atomic.Int32
	var modelInFlight, toolInFlight atomic.Int32
	mk := func(counter, max *atomic.Int32) NodeHandler {
		return func(ctx context.Context, n Node, inputs map[string]any) (*Envelope, error) {
			cur := counter.Add(1)
			for {
				old := max.Load()
				if cur <= old || max.CompareAndSwap(old, cur) {
					break
				}
			}
			_ = inFlight.Add(1)
			time.Sleep(30 * time.Millisecond)
			counter.Add(-1)
			return OKEnvelope("ok", nil, nil), nil
		}
	}
	ex := &Executor{
		Handlers: map[NodeType]NodeHandler{
			NodeLLM:  mk(&modelInFlight, &maxModel),
			NodeTool: mk(&toolInFlight, &maxTool),
		},
		MaxParallel: 3,
	}
	var nodes []Node
	for _, id := range []string{"m1", "m2", "m3"} {
		nodes = append(nodes, llmNode(id))
	}
	for _, id := range []string{"t1", "t2", "t3", "t4", "t5", "t6"} {
		nodes = append(nodes, Node{ID: id, Type: NodeTool, Preset: "file_list", Goal: "list"})
	}
	res, err := ex.Run(context.Background(), &Workflow{ID: "w", Nodes: nodes}, RunOptions{})
	if err != nil || res.Status != RunCompleted {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if maxModel.Load() != 1 {
		t.Fatalf("model nodes overlapped: max=%d", maxModel.Load())
	}
	if maxTool.Load() < 2 || maxTool.Load() > 3 {
		t.Fatalf("non-model parallelism max=%d, want 2..3", maxTool.Load())
	}
}

func TestExecutorFailureSkipsDependents(t *testing.T) {
	handler := func(ctx context.Context, n Node, inputs map[string]any) (*Envelope, error) {
		if n.ID == "a" {
			return FailedEnvelope("boom", ""), nil
		}
		return OKEnvelope("ok", nil, nil), nil
	}
	ex := &Executor{Handlers: map[NodeType]NodeHandler{NodeLLM: handler}}
	wf := &Workflow{ID: "w", Nodes: []Node{llmNode("a"), llmNode("b", "a"), llmNode("c")}}
	res, err := ex.Run(context.Background(), wf, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != RunFailed || res.States["b"] != StateSkipped || res.States["c"] != StateSucceeded {
		t.Fatalf("res=%+v", res)
	}
}

func TestExecutorApprovalSuspendResume(t *testing.T) {
	ran := map[string]int{}
	var mu sync.Mutex
	handler := func(ctx context.Context, n Node, inputs map[string]any) (*Envelope, error) {
		mu.Lock()
		ran[n.ID]++
		mu.Unlock()
		return OKEnvelope("ok "+n.ID, nil, nil), nil
	}
	ex := &Executor{Handlers: map[NodeType]NodeHandler{
		NodeLLM: handler, NodeFile: handler,
	}}
	wf := &Workflow{ID: "w", Nodes: []Node{
		llmNode("draft"),
		{ID: "gate", Type: NodeApproval, Preset: "approve", Goal: "confirm", DependsOn: []string{"draft"}},
		{ID: "save", Type: NodeFile, Preset: "file_write", Goal: "save",
			SideEffect: SideEffectWrite, DependsOn: []string{"gate"}},
		llmNode("independent"),
	}}
	res, err := ex.Run(context.Background(), wf, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != RunWaitingApproval || res.WaitingNode != "gate" {
		t.Fatalf("expected suspension at gate: %+v", res)
	}
	if res.States["independent"] != StateSucceeded {
		t.Fatalf("independent branch blocked by approval: %v", res.States)
	}
	if ran["save"] != 0 {
		t.Fatal("save ran before approval")
	}
	// Resume with prior results + approval: draft must not re-run.
	res2, err := ex.Run(context.Background(), wf, RunOptions{
		PriorResults:  res.Results,
		ApprovedNodes: map[string]bool{"gate": true},
	})
	if err != nil || res2.Status != RunCompleted {
		t.Fatalf("resume: %+v %v", res2, err)
	}
	if ran["draft"] != 1 || ran["save"] != 1 {
		t.Fatalf("ran=%v", ran)
	}
	// Rejection fails closed.
	res3, _ := ex.Run(context.Background(), wf, RunOptions{
		RejectedNodes: map[string]bool{"gate": true},
	})
	if res3.Status != RunFailed || res3.States["save"] != StateSkipped {
		t.Fatalf("rejection: %+v", res3)
	}
}

func TestExecutorIdempotencyDedupAndUnknown(t *testing.T) {
	effects := NewMemorySideEffectStore()
	calls := 0
	handler := func(ctx context.Context, n Node, inputs map[string]any) (*Envelope, error) {
		calls++
		return OKEnvelope("written", nil, []string{"out.txt"}), nil
	}
	ex := &Executor{
		Handlers: map[NodeType]NodeHandler{NodeFile: handler},
		Effects:  effects,
	}
	wf := &Workflow{ID: "w", Nodes: []Node{
		{ID: "save", Type: NodeFile, Preset: "file_write", Goal: "save",
			SideEffect: SideEffectWrite, IdempotencyKey: "save-1",
			Inputs: map[string]any{"path": "out.txt", "content": "x"}},
	}}
	for i := 0; i < 2; i++ {
		res, err := ex.Run(context.Background(), wf, RunOptions{})
		if err != nil || res.Status != RunCompleted {
			t.Fatalf("run %d: %+v %v", i, res, err)
		}
	}
	if calls != 1 {
		t.Fatalf("side effect executed %d times, want 1 (dedup)", calls)
	}

	// A record left "started" (crash) -> unknown, human required.
	_ = effects.Put(&SideEffectRecord{Key: "save-2", WorkflowID: "w", NodeID: "save",
		InputHash: InputHash(map[string]any{"path": "out.txt", "content": "x"}), State: EffectStarted})
	wf2 := &Workflow{ID: "w", Nodes: []Node{
		{ID: "save", Type: NodeFile, Preset: "file_write", Goal: "save",
			SideEffect: SideEffectWrite, IdempotencyKey: "save-2",
			Inputs: map[string]any{"path": "out.txt", "content": "x"}},
	}}
	res, _ := ex.Run(context.Background(), wf2, RunOptions{})
	if res.Status != RunUnknown || calls != 1 {
		t.Fatalf("uncertain effect must not re-run: %+v calls=%d", res, calls)
	}
	// RecoverUnknown demotes started -> unknown (save-2 and k3).
	_ = effects.Put(&SideEffectRecord{Key: "k3", WorkflowID: "w", State: EffectStarted})
	demoted, err := RecoverUnknown(effects, "w")
	if err != nil || len(demoted) != 2 {
		t.Fatalf("demoted=%v err=%v", demoted, err)
	}
	for _, d := range demoted {
		if d.State != EffectUnknown {
			t.Fatalf("demoted record not unknown: %+v", d)
		}
	}
	// Destructive never auto-runs.
	wf3 := &Workflow{ID: "w", Nodes: []Node{
		{ID: "save", Type: NodeFile, Preset: "file_write", Goal: "wipe",
			SideEffect: SideEffectDestructive, IdempotencyKey: "save-3"},
	}}
	res, _ = ex.Run(context.Background(), wf3, RunOptions{})
	if res.Status != RunFailed || calls != 1 {
		t.Fatalf("destructive ran: %+v calls=%d", res, calls)
	}
}

func TestDecideRetryMatrix(t *testing.T) {
	write := Node{ID: "a", Type: NodeFile, Preset: "file_write", SideEffect: SideEffectWrite}
	ro := Node{ID: "a", Type: NodeTool, Preset: "file_read", SideEffect: SideEffectReadOnly}
	cases := []struct {
		node Node
		rec  *SideEffectRecord
		hash string
		want RetryDecision
	}{
		{ro, &SideEffectRecord{State: EffectStarted}, "h", RetrySafe},
		{write, nil, "h", RetrySafe},
		{write, &SideEffectRecord{State: EffectFailed}, "h", RetrySafe},
		{write, &SideEffectRecord{State: EffectCommitted, InputHash: "h"}, "h", RetryDedup},
		{write, &SideEffectRecord{State: EffectCommitted, InputHash: "other"}, "h", RetryNeedsHuman},
		{write, &SideEffectRecord{State: EffectStarted}, "h", RetryNeedsHuman},
		{write, &SideEffectRecord{State: EffectUnknown}, "h", RetryNeedsHuman},
	}
	for i, c := range cases {
		if got := DecideRetry(c.node, c.rec, c.hash); got != c.want {
			t.Errorf("case %d: got %s want %s", i, got, c.want)
		}
	}
	// Duplicate submission dedup.
	reg := NewMemorySubmissionRegistry()
	if _, claimed, _ := reg.Claim("k", "run-1"); !claimed {
		t.Fatal("first claim should succeed")
	}
	if existing, claimed, _ := reg.Claim("k", "run-2"); claimed || existing != "run-1" {
		t.Fatalf("duplicate claim: existing=%s claimed=%v", existing, claimed)
	}
}

func TestDisciplineThreeLayers(t *testing.T) {
	// Layer 1: structured tool_calls.
	p, layer, err := ParseProposal(ModelOutput{
		ToolCalls: []byte(`[{"function":{"name":"propose_node","arguments":"{\"type\":\"search\",\"preset\":\"web_search\",\"goal\":\"find docs\"}"}}]`),
	})
	if err != nil || layer != "tool_calls" || p.Type != NodeSearch {
		t.Fatalf("layer1: %+v %s %v", p, layer, err)
	}
	// Layer 2: bare JSON in body.
	p, layer, err = ParseProposal(ModelOutput{
		Content: `Sure! {"type":"llm","preset":"fast","role":"coder","goal":"review it"} done`,
	})
	if err != nil || layer != "body_json" || p.Role != RoleCoder {
		t.Fatalf("layer2: %+v %s %v", p, layer, err)
	}
	// Layer 3: fenced JSON.
	p, layer, err = ParseProposal(ModelOutput{
		Content: "```json\n{\"type\":\"file\",\"preset\":\"file_read\",\"goal\":\"read it\"}\n```",
	})
	if err != nil || layer != "fenced_json" || p.Type != NodeFile {
		t.Fatalf("layer3: %+v %s %v", p, layer, err)
	}
}

func TestDisciplineRejectsBadOutput(t *testing.T) {
	bad := []ModelOutput{
		{Content: `{"type":"teleport","goal":"x"}`},                                              // invented type
		{Content: `{"type":"llm","preset":"fast","goal":"x"}`},                                   // missing role
		{Content: `{"type":"llm","preset":"fast","role":"coder","goal":"`},                       // truncated
		{Content: `no json here`},                                                                // no object
		{Content: `{"type":"tool","preset":"file_read","goal":"x","extra":1}`},                   // unknown field
		{ToolCalls: []byte(`[{"function":{"arguments":"{}"}},{"function":{"arguments":"{}"}}]`)}, // fan-out
	}
	for i, out := range bad {
		if _, _, err := ParseProposal(out); err == nil {
			t.Errorf("case %d: expected rejection", i)
		}
	}
	if _, _, err := ParseProposal(ModelOutput{Content: `{"type":"llm"`, FinishReason: "length"}); !errors.Is(err, ErrTruncated) {
		t.Fatalf("finish_reason=length must be ErrTruncated, got %v", err)
	}
	if _, _, err := ParseProposal(ModelOutput{Content: `{"type":"llm","preset":"fast","role":"coder","goal":"unterminated`}); !errors.Is(err, ErrTruncated) {
		t.Fatalf("unterminated JSON must be ErrTruncated, got %v", err)
	}
}

func TestDisciplineCorrectionLoop(t *testing.T) {
	// Bad, bad, good: succeeds within 2 corrections.
	attempts := 0
	gen := func(ctx context.Context, attempt int, correction string) (ModelOutput, error) {
		attempts++
		if attempt < 2 {
			if attempt > 0 && correction == "" {
				t.Error("correction text must be fed back")
			}
			return ModelOutput{Content: `{"type":"nope","goal":"x"}`}, nil
		}
		return ModelOutput{Content: `{"type":"search","preset":"web_search","goal":"find"}`}, nil
	}
	p, used, err := ProposeWithCorrection(context.Background(), gen)
	if err != nil || p.Type != NodeSearch || used != 2 {
		t.Fatalf("p=%+v used=%d err=%v", p, used, err)
	}
	// Always bad: human after <=2 corrections (3 attempts total).
	attempts = 0
	genBad := func(ctx context.Context, attempt int, correction string) (ModelOutput, error) {
		attempts++
		return ModelOutput{Content: `garbage`}, nil
	}
	if _, _, err := ProposeWithCorrection(context.Background(), genBad); !errors.Is(err, ErrNeedsHuman) {
		t.Fatalf("expected ErrNeedsHuman, got %v", err)
	}
	if attempts != MaxCorrections+1 {
		t.Fatalf("attempts=%d want %d", attempts, MaxCorrections+1)
	}
}

func TestEnvelopeStrict(t *testing.T) {
	if err := ValidateEnvelope(&Envelope{Status: "success", Summary: "x"}); err == nil {
		t.Fatal("alias status must be rejected by strict validation")
	}
	env, _, err := ParseEnvelopeStrict(ModelOutput{Content: "```json\n{\"status\":\"ok\",\"summary\":\"done\",\"artifacts\":[\"a.md\"]}\n```"})
	if err != nil || env.Status != StatusOK {
		t.Fatalf("env=%+v err=%v", env, err)
	}
	if _, _, err := ParseEnvelopeStrict(ModelOutput{Content: `{"status":"ok","summary":"cut off`}); !errors.Is(err, ErrTruncated) {
		t.Fatalf("truncated envelope: %v", err)
	}
}

func loadRepoTemplates(t *testing.T) *TemplateStore {
	t.Helper()
	dir := filepath.Join("..", "..", "templates")
	store, err := LoadTemplatesDir(dir)
	if err != nil {
		t.Fatalf("load templates: %v", err)
	}
	return store
}

func TestBuiltinTemplatesInstantiate(t *testing.T) {
	store := loadRepoTemplates(t)
	want := []string{"research", "folder-organize", "code-review", "web-monitor",
		"video-analysis", "data-extract", "multi-review", "scheduled-patrol",
		"daily-memory-digest", "knowledge-search", "loop-dispatch-demo",
		"folder-video-summary", "folder-video-tag"}
	if len(store.List()) != len(want) {
		t.Fatalf("templates=%d want %d", len(store.List()), len(want))
	}
	samples := map[string]map[string]any{
		"research":             {"topic": "本地模型工具调用"},
		"folder-organize":      {"folder": "downloads"},
		"code-review":          {"path": "src"},
		"web-monitor":          {"url": "https://example.com/page"},
		"video-analysis":       {"path": "videos/a.mp4"},
		"data-extract":         {"source": "data.txt", "fields": "name,price"},
		"multi-review":         {"topic": "发布计划"},
		"scheduled-patrol":     {"url": "https://example.com/health"},
		"daily-memory-digest":  {"time": "23:30"},
		"knowledge-search":     {"question": "PowerShell 脚本为什么乱码"},
		"loop-dispatch-demo":   {},
		"folder-video-summary": {"folder": "videos"},
		"folder-video-tag":     {"folder": "videos"},
	}
	for _, id := range want {
		tpl, ok := store.Get(id)
		if !ok {
			t.Fatalf("missing template %s", id)
		}
		wf, err := tpl.Instantiate("run-"+id, samples[id])
		if err != nil {
			t.Fatalf("instantiate %s: %v", id, err)
		}
		if err := wf.Validate(); err != nil {
			t.Fatalf("validate %s: %v", id, err)
		}
		if preview := HumanPreview(wf); !strings.Contains(preview, tpl.Name) {
			t.Fatalf("preview for %s lacks name: %s", id, preview)
		}
	}
	// Missing required / bad enum / unknown param rejected.
	tpl, _ := store.Get("research")
	if _, err := tpl.Instantiate("x", map[string]any{}); err == nil {
		t.Fatal("missing required param accepted")
	}
	if _, err := tpl.Instantiate("x", map[string]any{"topic": "t", "depth": "infinite"}); err == nil {
		t.Fatal("bad enum accepted")
	}
	if _, err := tpl.Instantiate("x", map[string]any{"topic": "t", "bogus": 1}); err == nil {
		t.Fatal("unknown param accepted")
	}
	// int param keeps JSON type through whole-string placeholder.
	kb, _ := store.Get("knowledge-search")
	wf, err := kb.Instantiate("x", map[string]any{"question": "q", "top_k": 15})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, n := range wf.Nodes {
		if got, ok := n.Config["top_k"]; ok {
			found = true
			if got != float64(15) {
				t.Fatalf("top_k type lost: %T %v", got, got)
			}
		}
	}
	if !found {
		t.Fatal("top_k config not found after instantiate")
	}
}

func TestTextToWorkflow(t *testing.T) {
	store := loadRepoTemplates(t)
	draft, err := DraftFromText(store, "帮我研究一下「本地小模型工具调用」", nil)
	if err != nil {
		t.Fatal(err)
	}
	if draft.TemplateID != "research" || draft.Workflow == nil || !draft.NeedsConfirmation {
		t.Fatalf("draft=%+v", draft)
	}
	if draft.Params["topic"] != "本地小模型工具调用" {
		t.Fatalf("slot extraction: %v", draft.Params)
	}
	// URL extraction + missing slot reporting.
	draft, err = DraftFromText(store, "监控网页 https://example.com/status 的变化", nil)
	if err != nil || draft.TemplateID != "web-monitor" || draft.Workflow == nil {
		t.Fatalf("draft=%+v err=%v", draft, err)
	}
	draft, err = DraftFromText(store, "帮我整理文件夹", nil)
	if err != nil || len(draft.Missing) == 0 || draft.Workflow != nil {
		t.Fatalf("missing-slot draft=%+v err=%v", draft, err)
	}
	// No match: empty draft with guidance, no invented workflow.
	draft, err = DraftFromText(store, "今天天气怎么样", nil)
	if err != nil || draft.Workflow != nil || draft.TemplateID != "" {
		t.Fatalf("no-match draft=%+v err=%v", draft, err)
	}
	// Restricted model draft: destructive refused.
	raw := []byte(`{"id":"d","title":"x","nodes":[{"id":"a","type":"file","preset":"file_write","goal":"wipe","side_effect":"destructive"}]}`)
	if _, err := ParseRestrictedDraft(raw); err == nil {
		t.Fatal("destructive restricted draft accepted")
	}
	raw = []byte(`{"id":"d","title":"x","nodes":[{"id":"a","type":"search","preset":"web_search","goal":"find"}]}`)
	draft, err = ParseRestrictedDraft(raw)
	if err != nil || draft.Workflow == nil || !draft.NeedsConfirmation {
		t.Fatalf("restricted draft=%+v err=%v", draft, err)
	}
}

func TestArtifactIndex(t *testing.T) {
	ix := NewMemoryArtifactIndex()
	dir := t.TempDir()
	path := filepath.Join(dir, "out.txt")
	if err := os.WriteFile(path, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	a, err := IndexFile(ix, "wf1", "save", "out.txt", path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if a.Size != 5 || len(a.SHA256) != 64 || a.ID == "" {
		t.Fatalf("artifact=%+v", a)
	}
	list, _ := ix.List("wf1")
	if len(list) != 1 {
		t.Fatalf("list=%v", list)
	}
	if err := ix.Register(&Artifact{Path: ""}); err == nil {
		t.Fatal("empty path accepted")
	}
}

// Folder-video template: the dispatch objective inside the loop
// subgraph must carry the instantiated question while keeping
// {{_item}}/{{iteration}} for per-round rendering, and the loop
// must filter file_walk entries by video extensions.
func TestFolderVideoSummaryTemplateShape(t *testing.T) {
	store := loadRepoTemplates(t)
	tpl, ok := store.Get("folder-video-summary")
	if !ok {
		t.Fatal("missing folder-video-summary template")
	}
	wf, err := tpl.Instantiate("run-videos", map[string]any{
		"folder": "clips", "question": "这个视频的结论是什么？",
	})
	if err != nil {
		t.Fatal(err)
	}
	var loop *Node
	for i := range wf.Nodes {
		if wf.Nodes[i].ID == "each_video" {
			loop = &wf.Nodes[i]
		}
	}
	if loop == nil || loop.Type != NodeLoop || loop.Preset != "each" {
		t.Fatalf("each_video loop node missing: %+v", wf.Nodes)
	}
	if got := loop.Inputs["items"]; got != "{{list_videos.data.entries}}" {
		t.Errorf("loop items binding = %v, want file_walk entries", got)
	}
	exts, _ := loop.Config["extensions"].([]any)
	if len(exts) == 0 {
		t.Fatalf("loop extensions missing: %+v", loop.Config)
	}
	raw, _ := json.Marshal(loop.Config["subgraph"])
	if !strings.Contains(string(raw), "{{_item}}") ||
		!strings.Contains(string(raw), "这个视频的结论是什么？") ||
		strings.Contains(string(raw), "{{param.") {
		t.Errorf("subgraph objective not instantiated per template: %s", raw)
	}
}
