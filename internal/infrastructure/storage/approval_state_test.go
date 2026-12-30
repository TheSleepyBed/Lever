package storage

import (
	"path/filepath"
	"testing"

	"lever/internal/policy/approval"
)

// ADR-0008: task approval rows are the storage projection of the
// approval state machine. Decide* must accept exactly the legal
// pending -> terminal targets from approval's table (no more, no
// fewer) and only ever move a still-pending row (CAS), so a
// decided row can never transition again.
func TestDecideApprovalMatchesStateTable(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	targets := []approval.Status{approval.StatusPending, approval.StatusApproved,
		approval.StatusRejected, approval.StatusExpired, approval.StatusCancelled,
		approval.Status("bogus")}
	for _, to := range targets {
		id := "apr-" + string(to)
		if err := db.CreateApproval(&Approval{ID: id, TaskID: "t1", Subject: "s"}); err != nil {
			t.Fatal(err)
		}
		ok, err := db.DecideApproval(id, string(to), "ui")
		legal := approval.ValidTransition(approval.StatusPending, to) &&
			to != approval.StatusPending
		if legal && (!ok || err != nil) {
			t.Errorf("pending->%s: ok=%v err=%v, want decided", to, ok, err)
		}
		if !legal && (ok || err == nil) {
			t.Errorf("pending->%s: ok=%v err=%v, want refused", to, ok, err)
		}
		if legal {
			// Decided rows are terminal: a second decision, even
			// to another legal target, moves nothing.
			ok2, err2 := db.DecideApproval(id, "rejected", "ui")
			if ok2 || err2 != nil {
				t.Errorf("re-decide %s: ok=%v err=%v, want CAS no-op", to, ok2, err2)
			}
		}
	}
	// By-task variant shares the same target set.
	if _, err := db.DecideApprovalsByTask("t1", "pending", "ui"); err == nil {
		t.Error("DecideApprovalsByTask accepted pending target")
	}
	if _, err := db.DecideApprovalsByTask("t1", "bogus", "ui"); err == nil {
		t.Error("DecideApprovalsByTask accepted bogus target")
	}
}
