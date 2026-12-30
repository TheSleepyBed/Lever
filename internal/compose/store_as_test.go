package compose

import (
	"path/filepath"
	"testing"

	"lever/internal/app/canvas"
	apptasks "lever/internal/app/tasks"
	appworkflows "lever/internal/app/workflows"
	"lever/internal/infrastructure/state"
	"lever/internal/task/scheduler"
	"lever/internal/workflow/handlers"
)

// M12 step 4: narrowing the concrete store to consumer
// interfaces must preserve the unwired state — a typed nil
// *state.Store in an interface is non-nil and would defeat
// every consumer's `Store == nil` check (partial assemblies
// rely on it for their 503/unavailable paths).
func TestStoreAsPreservesNil(t *testing.T) {
	var absent *state.Store
	if storeAs[scheduler.Store](absent) != nil {
		t.Error("scheduler.Store from nil store must be nil interface")
	}
	if storeAs[handlers.NodeRunReader](absent) != nil {
		t.Error("handlers.NodeRunReader from nil store must be nil interface")
	}
	if storeAs[canvas.WorkflowReader](absent) != nil {
		t.Error("canvas.WorkflowReader from nil store must be nil interface")
	}
	if storeAs[apptasks.WorkflowStore](absent) != nil {
		t.Error("apptasks.WorkflowStore from nil store must be nil interface")
	}
	if storeAs[appworkflows.WorkflowStore](absent) != nil {
		t.Error("appworkflows.WorkflowStore from nil store must be nil interface")
	}

	real, err := state.Open(filepath.Join(t.TempDir(), "state.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer real.Close()
	if storeAs[scheduler.Store](real) == nil ||
		storeAs[handlers.NodeRunReader](real) == nil ||
		storeAs[canvas.WorkflowReader](real) == nil ||
		storeAs[apptasks.WorkflowStore](real) == nil ||
		storeAs[appworkflows.WorkflowStore](real) == nil {
		t.Error("real store must narrow to non-nil consumer interfaces")
	}
	// The narrowed scheduler interface is the live repository.
	if _, err := storeAs[scheduler.Store](real).NodeRuns("ghost"); err != nil {
		t.Errorf("NodeRuns on empty store: %v", err)
	}
}
