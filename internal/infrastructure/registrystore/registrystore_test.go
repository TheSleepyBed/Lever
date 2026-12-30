package registrystore_test

// Registry-store regression tests, moved from internal/compose
// when the stores moved here.

import (
	"os"
	"path/filepath"
	"testing"

	"lever/internal/infrastructure/registrystore"
	"lever/internal/observability/obs"
	"lever/internal/task/cron"
)

// P2-5: corrupt skills/mcp/cron JSON is preserved as
// .corrupt-<ts> instead of being silently cleared and overwritten.
func TestCorruptRegistryJSONPreserved(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"skills.json", "mcp.json", "cron.json"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("{not json"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	skills := registrystore.OpenSkillStore(dir)
	mcps := registrystore.OpenMCPStore(dir)
	cronStore := cron.Open(dir, cron.Deps{Log: obs.NopLogger{}})
	if list, _ := skills.List(); len(list) != 0 {
		t.Fatalf("corrupt skills must start empty: %v", list)
	}
	if list, _ := mcps.List(); len(list) != 0 {
		t.Fatalf("corrupt mcp must start empty: %v", list)
	}
	if list := cronStore.List(); len(list) != 0 {
		t.Fatalf("corrupt cron must start empty: %v", list)
	}
	for _, name := range []string{"skills.json", "mcp.json", "cron.json"} {
		matches, _ := filepath.Glob(filepath.Join(dir, name+".corrupt-*"))
		if len(matches) != 1 {
			t.Fatalf("%s: want 1 corrupt backup, got %v", name, matches)
		}
		raw, err := os.ReadFile(matches[0])
		if err != nil || string(raw) != "{not json" {
			t.Fatalf("%s backup content = %q err=%v", name, raw, err)
		}
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s original must be moved aside, stat err=%v", name, err)
		}
	}
	// A later save writes a fresh file and leaves the backup alone.
	skills.SetEnabled("x", true)
	if matches, _ := filepath.Glob(filepath.Join(dir, "skills.json.corrupt-*")); len(matches) != 1 {
		t.Fatalf("corrupt backup must survive later saves: %v", matches)
	}
}
