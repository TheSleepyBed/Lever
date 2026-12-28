package workflow

import (
	"os"
	"path/filepath"
	"testing"
)

func codes(probs []ParamProblem) map[string]string {
	out := map[string]string{}
	for _, p := range probs {
		out[p.Code] = p.Severity
	}
	return out
}

func TestParamValidationNaturalLanguagePath(t *testing.T) {
	for _, p := range []string{
		"请帮我读取那个报告文件",
		"帮我找一下昨天的日志在哪里",
		"这个文件应该怎么处理？",
		"please read the report file for me",
	} {
		n := Node{ID: "r", Type: NodeFile, Preset: "file_read",
			Inputs: map[string]any{"path": p}}
		if codes(ValidateNodeParams(n))["path_looks_like_sentence"] != "error" {
			t.Errorf("path %q: want sentence error, got %v", p, ValidateNodeParams(n))
		}
		if err := ValidateNode(Node{ID: "r", Type: NodeFile, Preset: "file_read",
			SideEffect: SideEffectReadOnly,
			Inputs:     map[string]any{"path": p}}); err == nil {
			t.Errorf("path %q: ValidateNode must reject", p)
		}
	}
	// Real paths, incl. Chinese filenames and spaces, pass.
	for _, p := range []string{"docs/report.md", "报告/我的报告.md", "my report.md", `C:\Users\me\a.txt`, "/tmp/a b.txt"} {
		n := Node{ID: "r", Type: NodeFile, Preset: "file_read",
			Inputs: map[string]any{"path": p}}
		for _, prob := range ValidateNodeParams(n) {
			if prob.Blocking() {
				t.Errorf("path %q: unexpected blocking problem %v", p, prob)
			}
		}
	}
}

func TestParamValidationPlaceholdersSkipped(t *testing.T) {
	for _, p := range []string{"{{param.folder}}/a.md", "{{list.output}}", "{{_item}}", "{{iteration}}.md"} {
		n := Node{ID: "r", Type: NodeFile, Preset: "file_read",
			Inputs: map[string]any{"path": p}}
		if probs := ValidateNodeParamsInWorkspace(n, t.TempDir()); len(probs) != 0 {
			t.Errorf("placeholder path %q: want no problems, got %v", p, probs)
		}
	}
	u := Node{ID: "f", Type: NodeFetch, Preset: "fetch_url",
		Inputs: map[string]any{"url": "{{param.url}}"}}
	if probs := ValidateNodeParams(u); len(probs) != 0 {
		t.Errorf("placeholder url: %v", probs)
	}
}

func TestParamValidationExistence(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "docs", "a.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	read := func(p string) []ParamProblem {
		return ValidateNodeParamsInWorkspace(Node{ID: "r", Type: NodeFile,
			Preset: "file_read", Inputs: map[string]any{"path": p}}, ws)
	}
	if probs := read("docs/a.md"); len(probs) != 0 {
		t.Errorf("existing relative path: %v", probs)
	}
	if codes(read("docs/missing.md"))["path_not_found"] != "error" {
		t.Errorf("missing input path must be hard error: %v", read("docs/missing.md"))
	}
	if codes(read("docs"))["path_not_found"] != "error" {
		t.Errorf("dir as file_read path must error: %v", read("docs"))
	}
	list := ValidateNodeParamsInWorkspace(Node{ID: "l", Type: NodeFile,
		Preset: "file_list", Inputs: map[string]any{"path": "docs/a.md"}}, ws)
	if codes(list)["path_not_found"] != "error" {
		t.Errorf("file as file_list path must error: %v", list)
	}
	// Output: missing parent is a warning (auto-created), existing
	// target without overwrite is a warning, neither blocks.
	write := ValidateNodeParamsInWorkspace(Node{ID: "w", Type: NodeFile,
		Preset: "file_write", Inputs: map[string]any{"path": "new/dir/out.md", "content": "x"}}, ws)
	if codes(write)["path_parent_missing"] != "warning" {
		t.Errorf("output parent missing: %v", write)
	}
	for _, p := range write {
		if p.Blocking() {
			t.Errorf("output parent warning must not block: %v", p)
		}
	}
	over := ValidateNodeParamsInWorkspace(Node{ID: "w", Type: NodeFile,
		Preset: "file_write", Inputs: map[string]any{"path": "docs/a.md", "content": "x"}}, ws)
	if codes(over)["path_exists"] != "warning" {
		t.Errorf("existing output without overwrite: %v", over)
	}
	// Absolute path outside workspace is stat'ed as-is.
	abs := filepath.Join(ws, "docs", "a.md")
	if probs := read(abs); len(probs) != 0 {
		t.Errorf("existing absolute path: %v", probs)
	}
}

func TestParamValidationURLNumericEnum(t *testing.T) {
	bad := []Node{
		{ID: "f", Type: NodeFetch, Preset: "fetch_url", Inputs: map[string]any{"url": "帮我打开这个网站看看"}},
		{ID: "h", Type: NodeHTTP, Preset: "request", Config: map[string]any{"url": "ftp://x.com", "method": "FETCH"}},
		{ID: "l", Type: NodeLoop, Preset: "count", Config: map[string]any{"count": 0}},
		{ID: "l", Type: NodeLoop, Preset: "count", Config: map[string]any{"count": "很多"}},
		{ID: "k", Type: NodeKnowledge, Preset: "search", Config: map[string]any{"top_k": 999}},
		{ID: "s", Type: NodeSearch, Preset: "web_search", Config: map[string]any{"time_range": "last_year"}},
		{ID: "c", Type: NodeCondition, Preset: "if_else", Config: map[string]any{"op": "gt", "arg": "abc"}},
		{ID: "t", Type: NodeTimer, Preset: "delay", Config: map[string]any{"delay_seconds": -5}},
		{ID: "d", Type: NodeDocExtract, Preset: "extract", Config: map[string]any{"path": "a.docx"}},
	}
	for _, n := range bad {
		found := false
		for _, p := range ValidateNodeParams(n) {
			if p.Blocking() {
				found = true
			}
		}
		if !found {
			t.Errorf("node %s/%s config=%v inputs=%v: want blocking problem", n.Type, n.Preset, n.Config, n.Inputs)
		}
	}
	good := Node{ID: "h", Type: NodeHTTP, Preset: "request",
		Config: map[string]any{"url": "https://example.com/x", "method": "POST", "timeout_ms": 5000}}
	if probs := ValidateNodeParams(good); len(probs) != 0 {
		t.Errorf("good http node: %v", probs)
	}
}

func TestParamValidationSubgraphRecursion(t *testing.T) {
	n := Node{ID: "loop", Type: NodeLoop, Preset: "each",
		Config: map[string]any{"subgraph": map[string]any{"nodes": []any{
			map[string]any{"id": "inner", "type": "file", "preset": "file_read",
				"config": map[string]any{"path": "请读取这个文件的内容"}},
			map[string]any{"id": "inner2", "type": "file", "preset": "file_read",
				"config": map[string]any{"path": "{{_item}}"}},
		}}}}
	probs := ValidateNodeParams(n)
	if len(probs) != 1 || probs[0].NodeID != "inner" {
		t.Errorf("subgraph problems = %v, want one for inner", probs)
	}
}
