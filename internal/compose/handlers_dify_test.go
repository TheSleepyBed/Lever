package compose

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"lever/internal/knowledge"
	"lever/internal/workflow"
)

func difyNode(id string, typ workflow.NodeType, preset string,
	config, inputs map[string]any, deps ...string) workflow.Node {
	return workflow.Node{ID: id, Type: typ, Preset: preset,
		Config: config, Inputs: inputs, DependsOn: deps}
}

// Condition branch gating + aggregator/end tolerance, run through
// the real workflow.Executor with the real handler table.
func TestConditionBranchSkipAndAggregator(t *testing.T) {
	app := &App{}
	ex := &workflow.Executor{Handlers: app.registerHandlers()}
	wf := &workflow.Workflow{ID: "w-branch", Title: "branch", Nodes: []workflow.Node{
		difyNode("cond", workflow.NodeCondition, "if_else",
			map[string]any{"expression": "contains:yes"},
			map[string]any{"text": "yes please"}),
		difyNode("a", workflow.NodeTemplate, "render",
			map[string]any{"template": "A:{{x}}", "branch": "true"},
			map[string]any{"x": "hello"}, "cond"),
		difyNode("b", workflow.NodeTemplate, "render",
			map[string]any{"template": "B:{{x}}", "branch": "false"},
			map[string]any{"x": "hello"}, "cond"),
		difyNode("agg", workflow.NodeAggregator, "aggregate", nil,
			map[string]any{"a": "{{a.output}}", "b": "{{b.output}}"}, "a", "b"),
		difyNode("fin", workflow.NodeEnd, "end", nil,
			map[string]any{"result": "{{agg.output}}"}, "agg"),
	}}
	res, err := ex.Run(context.Background(), wf, workflow.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != workflow.RunCompleted {
		t.Fatalf("status=%s states=%v", res.Status, res.States)
	}
	if res.States["b"] != workflow.StateSkipped {
		t.Fatalf("branch=false node must be skipped: %v", res.States)
	}
	for _, id := range []string{"cond", "a", "agg", "fin"} {
		if res.States[id] != workflow.StateSucceeded {
			t.Fatalf("node %s state=%s, want succeeded (%v)", id, res.States[id], res.States)
		}
	}
	if got := res.Results["cond"].Data["branch"]; got != "true" {
		t.Fatalf("cond branch=%v", got)
	}
	merged, _ := res.Results["agg"].Data["merged"].(map[string]any)
	if merged["a"] != "A:hello" {
		t.Fatalf("agg merged=%v", merged)
	}
	if _, ok := merged["b"]; ok {
		t.Fatalf("skipped branch leaked into aggregator: %v", merged)
	}
	if out, _ := res.Results["fin"].Data["output"].(string); !strings.Contains(out, "A:hello") {
		t.Fatalf("end output=%q", out)
	}

	// All branches skipped: aggregator has nothing to collect and
	// is itself skipped; the run still completes.
	wf2 := &workflow.Workflow{ID: "w-branch2", Title: "branch2", Nodes: []workflow.Node{
		difyNode("cond", workflow.NodeCondition, "if_else",
			map[string]any{"expression": "contains:yes"},
			map[string]any{"text": "nope"}),
		difyNode("a", workflow.NodeTemplate, "render",
			map[string]any{"template": "A", "branches": []any{"true"}},
			nil, "cond"),
		difyNode("agg", workflow.NodeAggregator, "aggregate", nil,
			map[string]any{"a": "{{a.output}}"}, "a"),
	}}
	res2, err := ex.Run(context.Background(), wf2, workflow.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Status != workflow.RunCompleted ||
		res2.States["a"] != workflow.StateSkipped ||
		res2.States["agg"] != workflow.StateSkipped {
		t.Fatalf("all-skipped aggregator: status=%s states=%v", res2.Status, res2.States)
	}
}

func TestConditionExpressions(t *testing.T) {
	h := &handlers{app: &App{}}
	cases := []struct {
		expr   string
		inputs map[string]any
		want   string
	}{
		{"contains:cat", map[string]any{"text": "a cat sat"}, "true"},
		{"not_contains:dog", map[string]any{"text": "a cat sat"}, "true"},
		{"not_contains:cat", map[string]any{"text": "a cat sat"}, "false"},
		{"equals:done", map[string]any{"text": " done "}, "true"},
		{"gt:10", map[string]any{"text": "score is 42"}, "true"},
		{"lt:10", map[string]any{"value": float64(3)}, "true"},
		{"gt:10", map[string]any{"value": float64(3)}, "false"},
		{"status_ok", map[string]any{"status": "ok"}, "true"},
		{"status_ok", map[string]any{"status": "failed"}, "false"},
		{"hello", map[string]any{"text": "say hello world"}, "true"}, // bare = contains
	}
	for _, c := range cases {
		env, err := h.condition(context.Background(),
			difyNode("c", workflow.NodeCondition, "if_else",
				map[string]any{"expression": c.expr}, nil), c.inputs)
		if err != nil || env.Status != "ok" || env.Data["branch"] != c.want {
			t.Errorf("expr %q inputs %v: env=%+v err=%v, want branch %s",
				c.expr, c.inputs, env, err, c.want)
		}
	}
}

func TestTemplateAndAssigner(t *testing.T) {
	h := &handlers{app: &App{}}
	env, err := h.template(context.Background(),
		difyNode("t", workflow.NodeTemplate, "render",
			map[string]any{"template": "你好 {{name}}，订单 {{order.id}}，备注 {{note}}"},
			nil),
		map[string]any{"name": "东东", "order": map[string]any{"id": "A1"}})
	if err != nil || env.Status != "ok" {
		t.Fatalf("template: %+v err=%v", env, err)
	}
	if env.Data["output"] != "你好 东东，订单 A1，备注 {{note}}" {
		t.Fatalf("template output=%v", env.Data["output"])
	}
	missing, _ := env.Data["missing"].([]any)
	if len(missing) != 1 || missing[0] != "note" {
		t.Fatalf("template missing=%v", env.Data["missing"])
	}

	env, err = h.assigner(context.Background(),
		difyNode("as", workflow.NodeAssigner, "assign",
			map[string]any{"assignments": map[string]any{
				"greeting": "hi {{name}}",
				"count":    "{{n}}",
				"fixed":    float64(7),
			}}, nil),
		map[string]any{"name": "东东", "n": float64(3)})
	if err != nil || env.Status != "ok" {
		t.Fatalf("assigner: %+v err=%v", env, err)
	}
	if env.Data["greeting"] != "hi 东东" || env.Data["count"] != float64(3) ||
		env.Data["fixed"] != float64(7) {
		t.Fatalf("assigner data=%v", env.Data)
	}
	vars, _ := env.Data["variables"].(map[string]any)
	if vars["greeting"] != "hi 东东" {
		t.Fatalf("assigner variables=%v", vars)
	}
}

func TestExtractorRegexAndJSON(t *testing.T) {
	h := &handlers{app: &App{}}
	env, err := h.extractor(context.Background(),
		difyNode("e", workflow.NodeExtractor, "extract",
			map[string]any{
				"fields": []any{"email", "order_id", "missing_field"},
				"patterns": map[string]any{
					"email":    `[\w.]+@[\w.]+`,
					"order_id": `订单号[:：]\s*(\w+)`,
				},
			}, nil),
		map[string]any{"text": "联系 a@b.com，订单号：X123 已发货"})
	if err != nil || env.Status != "ok" {
		t.Fatalf("extractor: %+v err=%v", env, err)
	}
	if env.Data["email"] != "a@b.com" || env.Data["order_id"] != "X123" {
		t.Fatalf("extractor data=%v", env.Data)
	}
	missing, _ := env.Data["missing"].([]any)
	if len(missing) != 1 || missing[0] != "missing_field" {
		t.Fatalf("extractor missing=%v", env.Data["missing"])
	}

	env, err = h.extractor(context.Background(),
		difyNode("e2", workflow.NodeExtractor, "extract",
			map[string]any{"fields": "name,age"}, nil),
		map[string]any{"text": `结果如下 {"name":"东东","age":30} 完毕`})
	if err != nil || env.Status != "ok" || env.Data["name"] != "东东" ||
		env.Data["age"] != float64(30) {
		t.Fatalf("extractor json: %+v err=%v", env, err)
	}
}

func TestClassifierRules(t *testing.T) {
	h := &handlers{app: &App{}}
	node := difyNode("cl", workflow.NodeClassifier, "classify",
		map[string]any{
			"categories": "退款,物流,其他",
			"rules": map[string]any{
				"退款": []any{"退钱", "refund"},
				"物流": []any{"快递", "包裹"},
			},
		}, nil)
	env, err := h.classifier(context.Background(), node,
		map[string]any{"text": "我的包裹到哪了"})
	if err != nil || env.Status != "ok" || env.Data["category"] != "物流" ||
		env.Data["branch"] != "物流" {
		t.Fatalf("classifier: %+v err=%v", env, err)
	}
	// No rule hit and no model: honest failure, not a guess.
	env, err = h.classifier(context.Background(), node,
		map[string]any{"text": "今天天气不错"})
	if err != nil || env.Status != "failed" {
		t.Fatalf("classifier no-match must fail: %+v err=%v", env, err)
	}
}

func TestCodeApprovalAndPython(t *testing.T) {
	h := &handlers{app: &App{}}
	node := difyNode("code", workflow.NodeCode, "python",
		map[string]any{"code": "import sys, json\n" +
			"data = json.load(sys.stdin)\nprint(data['x'] + 1)"}, nil)
	env, err := h.code(context.Background(), node, map[string]any{"x": float64(41)})
	if err != nil || env.Status != "needs_approval" {
		t.Fatalf("unapproved code must need approval: %+v err=%v", env, err)
	}
	if _, err := exec.LookPath("python3"); err != nil {
		if _, err := exec.LookPath("python"); err != nil {
			t.Skip("no python interpreter on this machine")
		}
	}
	node.Config["approved"] = true
	env, err = h.code(context.Background(), node, map[string]any{"x": float64(41)})
	if err != nil || env.Status != "ok" || env.Data["output"] != "42" ||
		env.Data["exit_code"] != 0 {
		t.Fatalf("approved python: %+v err=%v", env, err)
	}
	// Non-zero exit is a failed envelope carrying stderr/exit_code.
	bad := difyNode("code2", workflow.NodeCode, "python",
		map[string]any{"code": "raise SystemExit(3)", "approved": true}, nil)
	env, err = h.code(context.Background(), bad, map[string]any{})
	if err != nil || env.Status != "failed" || env.Data["exit_code"] != 3 {
		t.Fatalf("python exit 3: %+v err=%v", env, err)
	}
	if _, err := exec.LookPath("node"); err == nil {
		js := difyNode("code3", workflow.NodeCode, "javascript",
			map[string]any{"code": "console.log('js-ok')", "approved": true}, nil)
		env, err = h.code(context.Background(), js, map[string]any{})
		if err != nil || env.Status != "ok" || env.Data["output"] != "js-ok" {
			t.Fatalf("approved javascript: %+v err=%v", env, err)
		}
	}
}

func TestHTTPApprovalAndPrivate(t *testing.T) {
	h := &handlers{app: &App{}}
	node := difyNode("http", workflow.NodeHTTP, "request",
		map[string]any{"url": "https://example.com/"}, nil)
	env, err := h.httpNode(context.Background(), node, nil)
	if err != nil || env.Status != "needs_approval" {
		t.Fatalf("unapproved http must need approval: %+v err=%v", env, err)
	}
	// Approved but private/loopback/credentialed: SSRF refusal.
	for _, u := range []string{
		"http://127.0.0.1:9/", "http://10.0.0.1/", "http://192.168.1.1/",
		"http://[::1]/", "http://localhost:8080/",
		"https://user:pass@example.com/", "file:///etc/passwd",
	} {
		n := difyNode("http", workflow.NodeHTTP, "request",
			map[string]any{"url": u, "approved": true}, nil)
		env, err = h.httpNode(context.Background(), n, nil)
		if err != nil || env.Status != "failed" {
			t.Errorf("approved http %s must be refused: %+v err=%v", u, env, err)
		}
	}
	// allow_private + approved reaches a local test server.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Test", "1")
		_, _ = w.Write([]byte("hello-http"))
	}))
	defer srv.Close()
	n := difyNode("http", workflow.NodeHTTP, "request",
		map[string]any{"url": srv.URL, "approved": true, "allow_private": true}, nil)
	env, err = h.httpNode(context.Background(), n, nil)
	if err != nil || env.Status != "ok" || env.Data["status"] != 200 ||
		env.Data["body"] != "hello-http" {
		t.Fatalf("allow_private http: %+v err=%v", env, err)
	}
}

func TestKnowledgeSearchReadWrite(t *testing.T) {
	store, err := knowledge.Open(t.TempDir(), knowledge.EmbedConfig{})
	if err != nil {
		t.Fatal(err)
	}
	entry, err := store.WikiPut(&knowledge.WikiEntry{
		Title: "打印机维护", Category: "设备", Tags: []string{"P1S"},
		Content: "Bambu Lab P1S 喷嘴堵塞时先加热到 250 度再冷拔。",
	})
	if err != nil {
		t.Fatal(err)
	}
	h := &handlers{app: &App{knowledge: store}}

	env, err := h.knowledgeNode(context.Background(),
		difyNode("k", workflow.NodeKnowledge, "search", nil, nil),
		map[string]any{"query": "P1S 喷嘴堵塞"})
	if err != nil || env.Status != "ok" {
		t.Fatalf("knowledge search: %+v err=%v", env, err)
	}
	hits, _ := env.Data["hits"].([]any)
	if len(hits) == 0 {
		t.Fatalf("knowledge search no hits: %v", env.Data)
	}
	if ctxText, _ := env.Data["context"].(string); !strings.Contains(ctxText, "打印机维护") ||
		!strings.Contains(ctxText, "冷拔") {
		t.Fatalf("knowledge context=%q", ctxText)
	}

	env, err = h.knowledgeNode(context.Background(),
		difyNode("k", workflow.NodeKnowledge, "read", nil, nil),
		map[string]any{"id": entry.ID})
	if err != nil || env.Status != "ok" || env.Data["title"] != "打印机维护" {
		t.Fatalf("knowledge read: %+v err=%v", env, err)
	}

	write := difyNode("k", workflow.NodeKnowledge, "write_candidate", nil, nil)
	inputs := map[string]any{"title": "新知识", "content": "候选内容", "category": "设备"}
	env, err = h.knowledgeNode(context.Background(), write, inputs)
	if err != nil || env.Status != "needs_approval" {
		t.Fatalf("unapproved write_candidate: %+v err=%v", env, err)
	}
	write.Config = map[string]any{"approved": true}
	env, err = h.knowledgeNode(context.Background(), write, inputs)
	if err != nil || env.Status != "ok" || env.Data["candidate_id"] == "" {
		t.Fatalf("approved write_candidate: %+v err=%v", env, err)
	}
	if got := len(store.Candidates()); got != 1 {
		t.Fatalf("candidates=%d, want 1", got)
	}

	// Nil store fails honestly instead of panicking.
	hNil := &handlers{app: &App{}}
	env, err = hNil.knowledgeNode(context.Background(),
		difyNode("k", workflow.NodeKnowledge, "search", nil, nil),
		map[string]any{"query": "x"})
	if err != nil || env.Status != "failed" {
		t.Fatalf("nil knowledge store: %+v err=%v", env, err)
	}
}

func TestStartEndAndDocExtract(t *testing.T) {
	h := &handlers{app: &App{}}
	env, err := h.start(context.Background(),
		difyNode("s", workflow.NodeStart, "start",
			map[string]any{"variables": map[string]any{"lang": "zh"}}, nil),
		map[string]any{"question": "你好", "_workflow_id": "w1"})
	if err != nil || env.Status != "ok" || env.Data["lang"] != "zh" ||
		env.Data["question"] != "你好" {
		t.Fatalf("start: %+v err=%v", env, err)
	}
	vars, _ := env.Data["variables"].(map[string]any)
	if vars["lang"] != "zh" || vars["question"] != "你好" {
		t.Fatalf("start variables=%v", vars)
	}
	if _, leaked := vars["_workflow_id"]; leaked {
		t.Fatalf("start leaked internal key: %v", vars)
	}

	env, err = h.end(context.Background(),
		difyNode("e", workflow.NodeEnd, "end",
			map[string]any{"output_keys": []any{"answer"}}, nil),
		map[string]any{"answer": "42", "debug": "drop me"})
	if err != nil || env.Status != "ok" || env.Data["output"] != "42" {
		t.Fatalf("end: %+v err=%v", env, err)
	}
	collected, _ := env.Data["collected"].(map[string]any)
	if _, ok := collected["debug"]; ok {
		t.Fatalf("end collected unlisted key: %v", collected)
	}

	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "note.md"),
		[]byte("# 标题\n正文内容"), 0o600); err != nil {
		t.Fatal(err)
	}
	hDoc := &handlers{app: &App{workspace: ws}}
	env, err = hDoc.docExtract(context.Background(),
		difyNode("d", workflow.NodeDocExtract, "extract",
			map[string]any{"path": "note.md"}, nil), nil)
	if err != nil || env.Status != "ok" || env.Data["kind"] != "md" ||
		!strings.Contains(env.Data["text"].(string), "正文内容") {
		t.Fatalf("doc_extract: %+v err=%v", env, err)
	}
	for _, p := range []string{"../outside.md", "/etc/passwd", `C:\windows\win.ini`} {
		env, err = hDoc.docExtract(context.Background(),
			difyNode("d", workflow.NodeDocExtract, "extract",
				map[string]any{"path": p}, nil), nil)
		if err != nil || env.Status != "failed" {
			t.Errorf("doc_extract path %q must be refused: %+v err=%v", p, env, err)
		}
	}
}

func TestAggregatorConcatItems(t *testing.T) {
	h := &handlers{}
	node := workflow.Node{ID: "merge", Type: workflow.NodeAggregator, Config: map[string]any{"mode": "concat_items"}}
	env, err := h.aggregator(context.Background(), node, map[string]any{"items": []any{
		map[string]any{"file": "a.mp4", "tags": []any{"x"}, "description": "甲"},
		[]any{map[string]any{"file": "b.mp4", "tags": []any{"y"}, "description": "乙"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if env.Data["count"] != 2 {
		t.Fatalf("count=%v", env.Data["count"])
	}
	var arr []map[string]any
	if err := json.Unmarshal([]byte(env.Data["output"].(string)), &arr); err != nil || len(arr) != 2 || arr[1]["file"] != "b.mp4" {
		t.Fatalf("output=%v err=%v", env.Data["output"], err)
	}
	// collectRoundItems: envelope_data.items + raw JSON fallback
	res := &workflow.RunResult{Results: map[string]*workflow.Envelope{
		"d1": {Data: map[string]any{"envelope_data": map[string]any{"items": []any{map[string]any{"file": "a.mp4"}}}}},
		"d2": {Data: map[string]any{"raw": `{"items":[{"file":"b.mp4"}]}`}},
	}}
	if got := collectRoundItems(res); len(got) != 2 {
		t.Fatalf("collect=%v", got)
	}
}
