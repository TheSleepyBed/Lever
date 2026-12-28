package api

import (
	"os"
	"path/filepath"
	"testing"
)

func problemCodes(probs []map[string]any) map[string]string {
	out := map[string]string{}
	for _, p := range probs {
		code, _ := p["code"].(string)
		sev, _ := p["severity"].(string)
		out[code] = sev
	}
	return out
}

func TestCanvasProblemsParamValidation(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "real.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	d := &canvasDraft{
		Name: "t",
		Nodes: []map[string]any{
			{"id": "a", "type": "file", "preset": "file_read",
				"config": map[string]any{"path": "请帮我读一下那个文件"}},
			{"id": "b", "type": "file", "preset": "file_read",
				"config": map[string]any{"path": "missing.md"}},
			{"id": "c", "type": "file", "preset": "file_read",
				"config": map[string]any{"path": "{{param.file}}"}},
			{"id": "d", "type": "file", "preset": "file_write",
				"config": map[string]any{"path": "new/out.md", "content": "x"}},
			{"id": "e", "type": "fetch", "preset": "fetch_url",
				"config": map[string]any{"url": "{{upstream.output}}"}},
		},
		Params: []map[string]any{{"name": "file", "value": "real.md"}},
	}
	probs := canvasProblemsInWorkspace(d, ws)
	codes := problemCodes(probs)
	if codes["path_looks_like_sentence"] != "error" {
		t.Errorf("natural-language path not hard error: %v", probs)
	}
	if codes["path_not_found"] != "error" {
		t.Errorf("missing input path not hard error: %v", probs)
	}
	if codes["path_parent_missing"] != "warning" {
		t.Errorf("output parent missing not warning: %v", probs)
	}
	if problemsRunnable(probs) {
		t.Errorf("draft with hard errors must not be runnable")
	}
	// Every problem carries node/field/severity/fix for the UI.
	for _, p := range probs {
		if p["node_id"] == nil || p["fix"] == "" || p["severity"] == "" {
			t.Errorf("problem missing定位/fix/severity: %v", p)
		}
	}
	// Warnings alone stay runnable.
	d2 := &canvasDraft{Nodes: []map[string]any{
		{"id": "d", "type": "file", "preset": "file_write",
			"config": map[string]any{"path": "new/out.md", "content": "x"}},
	}}
	if probs := canvasProblemsInWorkspace(d2, ws); !problemsRunnable(probs) {
		t.Errorf("warning-only draft must be runnable: %v", probs)
	}
	// Param value itself is judged after substitution.
	d3 := &canvasDraft{
		Nodes: []map[string]any{
			{"id": "c", "type": "file", "preset": "file_read",
				"config": map[string]any{"path": "{{param.file}}"}},
		},
		Params: []map[string]any{{"name": "file", "value": "不存在的文件.md"}},
	}
	if codes := problemCodes(canvasProblemsInWorkspace(d3, ws)); codes["path_not_found"] != "error" {
		t.Errorf("substituted param path existence: %v", codes)
	}
}
