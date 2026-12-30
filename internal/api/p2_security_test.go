package api

import (
	"testing"

	"lever/internal/workflow/customnode"
)

// P2-6: agent-created custom nodes are pending until owner approval;
// changing the definition clears approval.
func TestCustomNodeApprovalGate(t *testing.T) {
	dir := t.TempDir()
	def := &customnode.Definition{
		Name: "t", CreatedBy: "agent",
		Outputs:   []customnode.Port{{Name: "out"}},
		Execution: customnode.Execution{Kind: customnode.KindPrompt, Prompt: "hi"},
	}
	created, err := customnode.Create(dir, def)
	if err != nil {
		t.Fatal(err)
	}
	if created.IsApproved() {
		t.Fatal("agent-created node must start pending")
	}
	approved, err := customnode.Approve(dir, created.ID)
	if err != nil || !approved.IsApproved() {
		t.Fatalf("approve failed: %v", err)
	}
	changed := *approved
	changed.Execution.Prompt = "changed"
	updated, err := customnode.Update(dir, created.ID, &changed)
	if err != nil {
		t.Fatal(err)
	}
	if updated.IsApproved() {
		t.Fatal("changed definition must need re-approval")
	}
}
