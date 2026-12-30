package database

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// M12 step 2 schema ownership: state and storage are
// repositories only — no DDL may creep back into them. All
// CREATE/ALTER for state.db lives in this package.
func TestStateAndStorageContainNoDDL(t *testing.T) {
	ddl := regexp.MustCompile(`(?i)\b(CREATE\s+(TABLE|INDEX|UNIQUE\s+INDEX)|ALTER\s+TABLE|DROP\s+TABLE)\b`)
	for _, dir := range []string{"../state", "../storage"} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") ||
				strings.HasSuffix(e.Name(), "_test.go") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			if loc := ddl.FindIndex(raw); loc != nil {
				t.Errorf("%s/%s contains DDL %q: schema belongs to infrastructure/database",
					dir, e.Name(), raw[loc[0]:loc[1]])
			}
		}
	}
}

// M12 step 7: every dropped dead table is absent from a fresh
// (fully migrated) database.
func TestDeadTablesDroppedFromSchema(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	names, err := db.TableNames()
	if err != nil {
		t.Fatal(err)
	}
	set := map[string]bool{}
	for _, n := range names {
		set[n] = true
	}
	for _, dead := range DroppedDeadTables {
		if set[dead] {
			t.Errorf("dead table %s still in schema after v5", dead)
		}
	}
}
