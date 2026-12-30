package storage

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"lever/internal/infrastructure/state"
	"lever/internal/kernel"
	"lever/internal/workflow/workflow"
)

// M12 step 7: the dead-table writers are deleted, not just
// caller-less — no production code may reference them or write
// the dropped tables. (knowledge/memory writes its own
// separate-file memory_index, unrelated to state.db.)
func TestDeadTableWritersDeleted(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	deadMethods := []string{
		"UpsertWorkflow", "UpsertTemplate", "AddArtifact",
		"UpsertMemoryIndex", "UpsertMCP", "UpsertSkill",
		"UpsertSession", "AddSnapshot", "AddTaskStep",
	}
	deadWrite := regexp.MustCompile(`(?i)\b(INSERT(\s+OR\s+\w+)?\s+INTO|UPDATE|DELETE\s+FROM)\s+` +
		`(task_steps|workflow_templates|artifacts|memory_index|mcp_registry|skill_registry|sessions|snapshots)\b`)
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			switch info.Name() {
			case ".git", "node_modules", "frontend-src":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		src := string(raw)
		for _, m := range deadMethods {
			if strings.Contains(src, m+"(") {
				t.Errorf("%s references deleted dead writer %s (M12 step 7)", rel, m)
			}
		}
		if !strings.HasPrefix(rel, "internal/knowledge/memory/") &&
			!strings.HasPrefix(rel, "internal/infrastructure/database/") &&
			deadWrite.MatchString(src) {
			t.Errorf("%s writes a dropped dead table (M12 step 7)", rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// After migration v5 the dead tables/columns are gone and the
// approvals status CHECK is enforced by the database itself.
func TestDeadTablesAndColumnsDropped(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.CreateTask(&Task{ID: "t1", Objective: "x", Status: "queued"}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateApproval(&Approval{ID: "ap1", TaskID: "t1", Level: 2, Subject: "s"}); err != nil {
		t.Fatal(err)
	}
	names, err := db.TableNames()
	if err != nil {
		t.Fatal(err)
	}
	set := map[string]bool{}
	for _, n := range names {
		set[n] = true
	}
	for _, dead := range []string{
		"task_steps", "workflow_templates", "artifacts", "memory_index",
		"mcp_registry", "skill_registry", "sessions", "snapshots",
	} {
		if set[dead] {
			t.Errorf("dead table %s still present after v5", dead)
		}
	}
	var n int
	if err := db.db.QueryRow(
		`SELECT COUNT(*) FROM pragma_table_info('approvals') WHERE name='expires_at'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Error("approvals.expires_at still present after v5")
	}
	if _, err := db.db.Exec(
		`INSERT INTO approvals (id, status, created_at) VALUES ('bad','bogus','2026-01-01T00:00:00Z')`); err == nil {
		t.Error("approvals status CHECK not enforced: bogus status inserted")
	}
	// DeleteTask still works without task_steps.
	if ok, err := db.DeleteTask("t1"); err != nil || !ok {
		t.Errorf("DeleteTask = %v, %v", ok, err)
	}
}

// Events dual-dimension delete semantics, retained explicitly
// (M12 ownership map §4.3): DeleteWorkflow removes every event
// of the workflow, including task-dimension rows written via
// storage. Changing this is a behaviour change for a separate
// version; this test locks the current semantics.
func TestDeleteWorkflowRemovesTaskDimensionEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	st, err := state.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	wf := &workflow.WorkflowRun{ID: "wf1", Title: "t", Status: kernel.WorkflowStatusReady,
		Nodes: []workflow.Node{{ID: "n1", Type: "start", Preset: "start"}}}
	if err := st.CreateWorkflow(wf); err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent("t1", "wf1", "task_queued", ""); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.DeleteWorkflow("wf1"); err != nil || !ok {
		t.Fatalf("DeleteWorkflow = %v, %v", ok, err)
	}
	var n int
	if err := db.db.QueryRow(
		`SELECT COUNT(*) FROM events WHERE workflow_id='wf1'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("events for wf1 after delete = %d, want 0 (both dimensions)", n)
	}
}
