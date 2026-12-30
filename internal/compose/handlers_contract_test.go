package compose

// P1-1 contract: every node type has a registered handler and
// therefore runs the unified RunHandler lifecycle on both
// driving paths (outer scheduler, inner subgraph executor).

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"lever/internal/workflow/workflow"
)

func TestRegisterHandlersCoversAllNodeTypes(t *testing.T) {
	a := &App{}
	handlers := a.registerHandlers()
	for _, nt := range workflow.NodeTypes() {
		if handlers[nt] == nil {
			t.Fatalf("node type %s has no handler", nt)
		}
	}
	if len(handlers) != len(workflow.NodeTypes()) {
		t.Fatalf("handlers %d, node types %d", len(handlers), len(workflow.NodeTypes()))
	}
	// Non-custom policy is the workflow default; an unresolvable
	// custom definition gets no retry/timeout policy (the handler
	// returns its deterministic refusal, never retried).
	if p := a.nodePolicy(workflow.Node{Type: workflow.NodeHTTP}); p.Retries != 0 {
		t.Fatalf("http policy %+v", p)
	}
	p := a.nodePolicy(workflow.Node{Type: workflow.NodeCustom, Preset: "missing-def"})
	if p.Retries != 0 || p.AttemptTimeoutMs != 0 {
		t.Fatalf("unresolvable custom policy %+v", p)
	}
}

// P1-2 contract (ADR-0007): workflow node handlers must not know
// tool internals. The handler files (internal/workflow/handlers)
// may import the uniform adapter interface only — never a concrete
// tool package (browser/fetch/search/skill/mcp/tools). Concrete
// tools are wired in the composition root (compose.go toolRegistry)
// and the management plane (api/capability sync), which are not
// node handlers. The workflow package itself must not import any
// tool package at all.
func TestHandlersDoNotImportToolInternals(t *testing.T) {
	// M14: handlers split into category subpackages under
	// internal/workflow/handlers/; scan the whole subtree.
	forbidden := []string{
		`"lever/internal/tools/browser"`, `"lever/internal/tools/fetch"`,
		`"lever/internal/tools/search"`, `"lever/internal/tools/skill"`,
		`"lever/internal/tools/mcp"`, `"lever/internal/tools/tools"`,
	}
	err := filepath.Walk("../workflow/handlers", func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || !strings.HasSuffix(path, ".go") ||
			strings.HasSuffix(path, "_test.go") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, imp := range forbidden {
			if strings.Contains(string(raw), imp) {
				t.Errorf("%s imports tool internal %s; go through internal/tools/adapter", path, imp)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir("../workflow/workflow")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("../workflow/workflow", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), `"lever/internal/tools/`) {
			t.Errorf("workflow/%s imports a tool package; workflow must not know tools", e.Name())
		}
	}
}
