package prompt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmbeddedAndDiskOverride(t *testing.T) {
	if got := Get("main-agent.md"); !strings.Contains(got, "主 agent") {
		t.Fatalf("embedded main-agent missing: %q", got[:min(80, len(got))])
	}
	if got := Get("subagent-coder.md"); !strings.Contains(got, "编码子 agent") {
		t.Fatalf("embedded role prompt missing: %q", got)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main-chat.md"),
		[]byte("custom chat prompt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LEVER_PROMPT_DIR", dir)
	if got := Get("main-chat.md"); got != "custom chat prompt" {
		t.Fatalf("disk override = %q", got)
	}
	if got := Render("subagent-task.md", map[string]string{
		"role_prompt": "ROLE", "tools": "file_read",
		"objective": "OBJ", "context_block": "",
	}); !strings.Contains(got, "ROLE") || !strings.Contains(got, "OBJ") ||
		!strings.Contains(got, "/api/workflows/{id}/nodes") {
		t.Fatalf("render missing parts: %q", got[:min(200, len(got))])
	}
	if got := Get("nope.md"); got != "" {
		t.Fatalf("unknown prompt = %q, want empty", got)
	}
}
