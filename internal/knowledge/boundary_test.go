package knowledge_test

// ADR-0009 boundary lock: Memory / Wiki / Retrieval are separate
// interfaces over shared storage. Callers (api/compose) must not
// import the old combined package, hold concrete stores, or reach
// into storage (Dir()); the three packages must not depend on
// other business modules (no cycles, no model/task/policy calls).

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func goFiles(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && strings.HasSuffix(p, ".go") {
			out = append(out, p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestCallersDependOnInterfacesOnly(t *testing.T) {
	for _, dir := range []string{"../api", "../compose"} {
		for _, f := range goFiles(t, dir) {
			raw, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			src := string(raw)
			if strings.Contains(src, `"lever/internal/knowledge/knowledge"`) {
				t.Errorf("%s imports the old combined knowledge package", f)
			}
			if strings.Contains(src, ".Dir()") && strings.Contains(src, "Memory") {
				t.Errorf("%s reaches into memory storage via Dir()", f)
			}
			// Concrete stores only at assembly/test construction,
			// never as a held field type outside compose.go.
			if filepath.Base(f) != "compose.go" && !strings.HasSuffix(f, "_test.go") {
				for _, concrete := range []string{"*memory.Store", "*retrieval.Store", "*wiki.Store"} {
					if strings.Contains(src, concrete) {
						t.Errorf("%s holds concrete %s; depend on the Service interface", f, concrete)
					}
				}
			}
		}
	}
}

func TestKnowledgePackagesHaveNoBusinessDeps(t *testing.T) {
	forbidden := []string{
		"lever/internal/api", "lever/internal/compose",
		"lever/internal/task", "lever/internal/workflow",
		"lever/internal/policy", "lever/internal/model",
		"lever/internal/agent", "lever/internal/tools",
	}
	for _, dir := range []string{"memory", "wiki", "retrieval"} {
		for _, f := range goFiles(t, dir) {
			if strings.HasSuffix(f, "_test.go") {
				continue // wiki tests wire a real retrieval index
			}
			raw, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			for _, dep := range forbidden {
				if strings.Contains(string(raw), `"`+dep) {
					t.Errorf("%s imports %s (boundary/cycle violation)", f, dep)
				}
			}
		}
	}
	// Memory and Knowledge sides do not import each other; wiki
	// reaches retrieval only through its Indexer interface.
	for _, f := range goFiles(t, "memory") {
		raw, _ := os.ReadFile(f)
		if strings.Contains(string(raw), `"lever/internal/knowledge/wiki"`) ||
			strings.Contains(string(raw), `"lever/internal/knowledge/retrieval"`) {
			t.Errorf("%s: memory must not import wiki/retrieval", f)
		}
	}
	for _, f := range goFiles(t, "wiki") {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		raw, _ := os.ReadFile(f)
		if strings.Contains(string(raw), `"lever/internal/knowledge/retrieval"`) ||
			strings.Contains(string(raw), `"lever/internal/knowledge/memory"`) {
			t.Errorf("%s: wiki must use the Indexer interface, not import retrieval/memory", f)
		}
	}
}
