package approvalstore_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"lever/internal/infrastructure/approvalstore"
	"lever/internal/infrastructure/database"
	"lever/internal/policy/approval"
)

// Read-only downgrade export: approval_cards -> legacy
// approvals.json shape an old build reads; refuses overwrite;
// the exported file re-imports into a fresh database (the
// shape is exactly what database.Open's import consumes).
func TestExportLegacyJSON(t *testing.T) {
	dir := t.TempDir()
	handle, store := openStore(t, dir)
	card := pendingCard("ap_wf1_n1", "wf1", "n1")
	if err := store.Put(card); err != nil {
		t.Fatal(err)
	}
	decided := pendingCard("ap_wf1_n2", "wf1", "n2")
	decided.Status = approval.StatusApproved
	decided.DecidedBy = "owner"
	if err := store.Put(decided); err != nil {
		t.Fatal(err)
	}
	handle.Close()

	out := filepath.Join(dir, "approvals.json")
	n, err := approvalstore.ExportLegacyJSON(filepath.Join(dir, "state.db"), out)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("exported %d cards, want 2", n)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var cards []*approval.Request
	if err := json.Unmarshal(raw, &cards); err != nil {
		t.Fatalf("export is not the legacy bare-array shape: %v", err)
	}
	if len(cards) != 2 || cards[0].ID != "ap_wf1_n1" ||
		cards[0].Status != approval.StatusPending ||
		cards[0].ContentHash != "sha256:x" ||
		len(cards[0].Files) != 1 || cards[1].DecidedBy != "owner" {
		t.Fatalf("exported cards = %+v", cards)
	}
	// Refuses to overwrite an existing file.
	if _, err := approvalstore.ExportLegacyJSON(filepath.Join(dir, "state.db"), out); err == nil {
		t.Fatal("export overwrote existing approvals.json")
	}
	// Round-trip: a fresh data dir with only the exported file
	// imports both cards on open (old-build shape is readable
	// by the current import path).
	dir2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir2, "approvals.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	handle2, err := database.Open(filepath.Join(dir2, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer handle2.Close()
	store2 := approvalstore.New(handle2, nil)
	list, err := store2.List("")
	if err != nil || len(list) != 2 {
		t.Fatalf("re-imported %d cards, err=%v", len(list), err)
	}
}
