package database_test

import (
	"path/filepath"
	"testing"

	"lever/internal/infrastructure/database"
	"lever/internal/infrastructure/state"
	"lever/internal/infrastructure/storage"
	"lever/internal/kernel"
	"lever/internal/workflow/workflow"
)

// M12 step 2: one handle per process. The state and storage
// repositories borrow the same database handle; writes through
// one are immediately visible through the other, borrowing
// Close calls do not close the handle, and only the owner's
// Close ends its lifetime.
func TestSharedHandleBetweenStateAndStorage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	handle, err := database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	st := state.New(handle, nil)
	db := storage.New(handle)

	wf := &workflow.WorkflowRun{ID: "wf1", Title: "t", Status: kernel.WorkflowStatusReady,
		Nodes: []workflow.Node{{ID: "n1", Type: "start", Preset: "start"}}}
	if err := st.CreateWorkflow(wf); err != nil {
		t.Fatal(err)
	}
	// Storage side sees the workflow_created event on the same
	// handle (no second connection, no reopen).
	evs, err := db.ListEvents("", 10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range evs {
		if e.WorkflowID == "wf1" && e.Kind == "workflow_created" {
			found = true
		}
	}
	if !found {
		t.Fatalf("storage did not see state write on shared handle: %+v", evs)
	}
	if _, err := db.CreateTask(&storage.Task{
		ID: "t1", WorkflowID: "wf1", Objective: "x", Status: "queued",
	}); err != nil {
		t.Fatal(err)
	}

	// Borrowing Close is a no-op for the handle: both
	// repositories keep working (daemon shutdown closes core
	// and store before the owner closes the handle).
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := st.SetWorkflowStatus("wf1", kernel.WorkflowStatusRunning); err != nil {
		t.Fatalf("state write after borrowing Close: %v", err)
	}
	if _, err := db.GetTask("t1"); err != nil {
		t.Fatalf("storage read after borrowing Close: %v", err)
	}

	// Owner Close ends it for everyone; reopening preserves data.
	if err := handle.Close(); err != nil {
		t.Fatal(err)
	}
	if err := handle.Close(); err != nil {
		t.Fatalf("second owner Close: %v", err)
	}
	if _, err := db.GetTask("t1"); err == nil {
		t.Fatal("storage read succeeded after owner Close")
	}
	handle2, err := database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer handle2.Close()
	got, err := state.New(handle2, nil).GetWorkflow("wf1")
	if err != nil || got.Status != kernel.WorkflowStatusRunning {
		t.Fatalf("after reopen: %v %+v", err, got)
	}
}
