package infrastructure_test

// ADR-0011 boundary lock: the infrastructure leaf packages
// (atomicfile, env, errcode, sqlite, jsonstore, instancelock)
// are technical
// capabilities with no business dependency, so every module —
// including the workflow engine — may depend on them without a
// cycle. jsonstore may depend on atomicfile only. The moved
// packages (storage/state/config/backup/resource) must not
// reappear at their pre-module paths.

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

func TestLeafPackagesHaveNoBusinessDeps(t *testing.T) {
	allowed := map[string][]string{
		"atomicfile":   {},
		"env":          {},
		"errcode":      {},
		"sqlite":       {},
		"instancelock": {},
		"jsonstore":    {`"lever/internal/infrastructure/atomicfile"`},
	}
	for dir, ok := range allowed {
		for _, f := range goFiles(t, dir) {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			raw, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range strings.Split(string(raw), "\n") {
				if !strings.Contains(line, `"lever/internal/`) {
					continue
				}
				good := false
				for _, a := range ok {
					if strings.Contains(line, a) {
						good = true
					}
				}
				if !good {
					t.Errorf("%s imports a non-leaf package; infrastructure leaves must stay dependency-free: %s", f, line)
				}
			}
		}
	}
}

func TestNoOldInfrastructurePaths(t *testing.T) {
	for _, f := range goFiles(t, "..") {
		if strings.HasSuffix(f, "_test.go") {
			continue // this file names the old paths to forbid them
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src := string(raw)
		for _, old := range []string{
			`"lever/internal/storage"`, `"lever/internal/state"`,
			`"lever/internal/config"`, `"lever/internal/backup"`,
			`"lever/internal/resource"`,
		} {
			if strings.Contains(src, old) {
				t.Errorf("%s imports old path %s; use internal/infrastructure/*", f, old)
			}
		}
	}
	// The SQLite driver is imported in exactly one place.
	for _, f := range goFiles(t, "..") {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), `"modernc.org/sqlite"`) &&
			!strings.HasSuffix(filepath.ToSlash(f), "infrastructure/sqlite/sqlite.go") {
			t.Errorf("%s imports the sqlite driver directly; use infrastructure/sqlite", f)
		}
	}
	// Configuration env reads live in infrastructure/env only.
	for _, dir := range []string{"..", "../../cmd", "../../prompt", "../../skills", "../../server"} {
		for _, f := range goFiles(t, dir) {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			raw, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			src := string(raw)
			if (strings.Contains(src, "os.Getenv(") || strings.Contains(src, "os.LookupEnv(")) &&
				!strings.HasSuffix(filepath.ToSlash(f), "infrastructure/env/env.go") {
				t.Errorf("%s reads env directly; use infrastructure/env", f)
			}
		}
	}
}
