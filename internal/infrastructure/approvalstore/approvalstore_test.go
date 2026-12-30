package approvalstore_test

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"lever/internal/infrastructure/approvalstore"
	"lever/internal/infrastructure/database"
	"lever/internal/kernel"
	"lever/internal/policy/approval"
)

func openStore(t *testing.T, dir string) (*database.DB, *approvalstore.Store) {
	t.Helper()
	handle, err := database.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { handle.Close() })
	return handle, approvalstore.New(handle, nil)
}

func pendingCard(id, wf, node string) *approval.Request {
	return &approval.Request{
		ID: id, WorkflowID: wf, NodeID: node, Title: "审批 " + node,
		Detail: "细节", Risk: "L3", Scope: "范围", Files: []string{"a.txt"},
		Commands: []string{"cp a b"}, Hash: "sha256:x", ContentHash: "sha256:x",
		Role: "executor", Action: "file_write", Path: "a.txt",
		Reversible: false, Status: approval.StatusPending,
		CreatedAt: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
		ExpiresAt: time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC),
	}
}

func seedWorkflow(t *testing.T, handle *database.DB, wfID, wfStatus string,
	runs ...[3]string) { // node, run status, attempt
	t.Helper()
	if _, err := handle.SQL().Exec(`INSERT INTO workflows
		(id, title, status, nodes_json, created_at, updated_at)
		VALUES (?, 'wf', ?, '[]', '2026-12-01T10:00:00Z', '2026-12-01T10:00:00Z')`,
		wfID, wfStatus); err != nil {
		t.Fatal(err)
	}
	for i, r := range runs {
		if _, err := handle.SQL().Exec(`INSERT INTO node_runs
			(run_id, workflow_id, node_id, attempt, status, started_at,
			 input_hash, output_json, side_effect_state)
			VALUES (?, ?, ?, ?, ?, '2026-12-01T10:00:00Z', 'h',
			 '{"status":"needs_approval","summary":"s","artifacts":[]}', 'started')`,
			fmt.Sprintf("%s-%s-%s", wfID, r[0], r[2]), wfID, r[0], r[2], r[1]); err != nil {
			t.Fatalf("seed run %d: %v", i, err)
		}
	}
}

func runStatus(t *testing.T, handle *database.DB, wf, node string) string {
	t.Helper()
	var status string
	err := handle.SQL().QueryRow(`SELECT status FROM node_runs
		WHERE workflow_id=? AND node_id=? ORDER BY attempt DESC LIMIT 1`,
		wf, node).Scan(&status)
	if err != nil {
		t.Fatal(err)
	}
	return status
}

func wfStatus(t *testing.T, handle *database.DB, wf string) string {
	t.Helper()
	var status string
	if err := handle.SQL().QueryRow(
		`SELECT status FROM workflows WHERE id=?`, wf).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

// Round-trip: every Request field survives the DB repository,
// refresh keeps creation/expiry, terminal cards refuse
// resurrection, one pending per node is enforced.
func TestCardRepositoryRoundTripAndRefresh(t *testing.T) {
	_, store := openStore(t, t.TempDir())
	card := pendingCard("ap_w_gate", "w", "gate")
	stored, err := store.CreateOrRefresh(card)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Files[0] != "a.txt" || stored.Commands[0] != "cp a b" ||
		stored.Reversible || stored.Action != "file_write" ||
		!stored.ExpiresAt.Equal(card.ExpiresAt) {
		t.Fatalf("round-trip lost fields: %+v", stored)
	}
	// Refresh: new blast radius, original created/expires kept.
	refresh := pendingCard("ap_w_gate", "w", "gate")
	refresh.Title = "新标题"
	refresh.CreatedAt = refresh.CreatedAt.Add(time.Hour)
	refresh.ExpiresAt = time.Time{}
	stored, err = store.CreateOrRefresh(refresh)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Title != "新标题" || !stored.CreatedAt.Equal(card.CreatedAt) ||
		!stored.ExpiresAt.Equal(card.ExpiresAt) {
		t.Fatalf("refresh semantics wrong: %+v", stored)
	}
	// Second pending card for the same node is refused.
	if _, err := store.CreateOrRefresh(pendingCard("ap_w_gate-r1", "w", "gate")); err == nil {
		t.Fatal("second pending card for same node accepted")
	}
	// Decide, then Create must not resurrect.
	if _, won, err := store.TransitionCAS("ap_w_gate",
		approval.StatusApproved, "ui", "好", time.Now()); err != nil || !won {
		t.Fatalf("decide: won=%v err=%v", won, err)
	}
	existing, err := store.CreateOrRefresh(pendingCard("ap_w_gate", "w", "gate"))
	if !errors.Is(err, approval.ErrIllegalTransition) ||
		existing == nil || existing.Status != approval.StatusApproved {
		t.Fatalf("resurrect: card=%+v err=%v", existing, err)
	}
	// Put cannot overwrite the terminal card either.
	overwrite := pendingCard("ap_w_gate", "w", "gate")
	overwrite.Status = approval.StatusRejected
	if err := store.Put(overwrite); err == nil {
		t.Fatal("Put overwrote terminal card")
	}
	got, found, err := store.Get("ap_w_gate")
	if err != nil || !found || got.Status != approval.StatusApproved || got.Reason != "好" {
		t.Fatalf("final card = %+v found=%v err=%v", got, found, err)
	}
}

// Two handles (two processes' worth of connections) deciding
// the same card: exactly one CAS wins.
func TestTransitionCASConcurrentHandlesSingleWinner(t *testing.T) {
	dir := t.TempDir()
	_, storeA := openStore(t, dir)
	_, storeB := openStore(t, dir)
	if _, err := storeA.CreateOrRefresh(pendingCard("ap_w_n", "w", "n")); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wins := make(chan bool, 2)
	for _, tc := range []struct {
		store *approvalstore.Store
		to    approval.Status
	}{{storeA, approval.StatusApproved}, {storeB, approval.StatusRejected}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, won, err := tc.store.TransitionCAS("ap_w_n", tc.to, "ui", "", time.Now())
			if err != nil {
				t.Error(err)
			}
			wins <- won
		}()
	}
	wg.Wait()
	close(wins)
	wonCount := 0
	for won := range wins {
		if won {
			wonCount++
		}
	}
	if wonCount != 1 {
		t.Fatalf("winners = %d, want exactly 1", wonCount)
	}
}

// TestHelperDecideCard is the child half of the cross-process
// decision test: exit 0 = won the CAS, 4 = lost, 1 = error.
func TestHelperDecideCard(t *testing.T) {
	if os.Getenv("LEVER_CARD_HELPER") != "1" {
		t.Skip("helper only")
	}
	handle, err := database.Open(os.Getenv("LEVER_CARD_HELPER_DB"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer handle.Close()
	store := approvalstore.New(handle, nil)
	to := approval.StatusApproved
	if os.Getenv("LEVER_CARD_HELPER_TO") == "rejected" {
		to = approval.StatusRejected
	}
	_, won, err := store.TransitionCAS(os.Getenv("LEVER_CARD_HELPER_ID"),
		to, "helper", "", time.Now())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if !won {
		os.Exit(4)
	}
	os.Exit(0)
}

// Double-process same-card decision: exactly one winner, the
// loser observes the winning terminal state.
func TestCrossProcessDecideSingleWinner(t *testing.T) {
	dir := t.TempDir()
	handle, store := openStore(t, dir)
	if _, err := store.CreateOrRefresh(pendingCard("ap_w_n", "w", "n")); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "state.db")
	var wg sync.WaitGroup
	codes := make(chan int, 2)
	for _, to := range []string{"approved", "rejected"} {
		wg.Add(1)
		go func(to string) {
			defer wg.Done()
			cmd := exec.Command(os.Args[0], "-test.run=TestHelperDecideCard")
			cmd.Env = append(os.Environ(),
				"LEVER_CARD_HELPER=1", "LEVER_CARD_HELPER_DB="+dbPath,
				"LEVER_CARD_HELPER_ID=ap_w_n", "LEVER_CARD_HELPER_TO="+to)
			out, err := cmd.CombinedOutput()
			if err == nil {
				codes <- 0
				return
			}
			if exit, ok := err.(*exec.ExitError); ok {
				codes <- exit.ExitCode()
				return
			}
			t.Errorf("helper %s: %v\n%s", to, err, out)
			codes <- 1
		}(to)
	}
	wg.Wait()
	close(codes)
	wins, losses := 0, 0
	for code := range codes {
		switch code {
		case 0:
			wins++
		case 4:
			losses++
		default:
			t.Errorf("helper exit code %d", code)
		}
	}
	if wins != 1 || losses != 1 {
		t.Fatalf("wins=%d losses=%d, want 1/1", wins, losses)
	}
	card, _, err := store.Get("ap_w_n")
	if err != nil || card.Status == approval.StatusPending {
		t.Fatalf("card after cross-process decide = %+v err=%v", card, err)
	}
	_ = handle
}

// Decision transaction: card + node_runs + workflows commit
// together for approve (executor -> ready), approval-type
// (succeeded with output) and reject (whole workflow
// cancelled, other suspended runs cancelled).
func TestDecideWithNodeRunCommitsTogether(t *testing.T) {
	handle, store := openStore(t, t.TempDir())

	// Executor node approved: run ready for re-execution.
	seedWorkflow(t, handle, "wf1", "awaiting_approval",
		[3]string{"gate", "awaiting_approval", "1"})
	if _, err := store.CreateOrRefresh(pendingCard("ap_wf1_gate", "wf1", "gate")); err != nil {
		t.Fatal(err)
	}
	card, won, err := store.DecideWithNodeRun("ap_wf1_gate", nil,
		approval.StatusApproved, "ui", "", time.Now(),
		approvalstore.NodeRunTransition{
			WorkflowID: "wf1", NodeID: "gate",
			From: kernel.NodeStatusAwaitingApproval, To: kernel.NodeStatusReady,
			WorkflowTo: kernel.WorkflowStatusRunning})
	if err != nil || !won || card.Status != approval.StatusApproved {
		t.Fatalf("approve tx: card=%+v won=%v err=%v", card, won, err)
	}
	if got := runStatus(t, handle, "wf1", "gate"); got != "ready" {
		t.Errorf("run status = %q, want ready", got)
	}
	if got := wfStatus(t, handle, "wf1"); got != "running" {
		t.Errorf("workflow status = %q, want running", got)
	}

	// Rejection finalises: card rejected, this run and the
	// other suspended run cancelled, workflow cancelled.
	seedWorkflow(t, handle, "wf2", "awaiting_approval",
		[3]string{"gate", "awaiting_approval", "1"},
		[3]string{"other", "awaiting_approval", "1"},
		[3]string{"done", "succeeded", "1"})
	if _, err := store.CreateOrRefresh(pendingCard("ap_wf2_gate", "wf2", "gate")); err != nil {
		t.Fatal(err)
	}
	if _, won, err := store.DecideWithNodeRun("ap_wf2_gate", nil,
		approval.StatusRejected, "ui", "不", time.Now(),
		approvalstore.NodeRunTransition{
			WorkflowID: "wf2", NodeID: "gate",
			From: kernel.NodeStatusAwaitingApproval, To: kernel.NodeStatusCancelled,
			Output:     &kernel.Envelope{Status: "failed", Summary: "rejected by user"},
			ErrorCode:  "approval_rejected",
			WorkflowTo: kernel.WorkflowStatusCancelled, CancelOtherRuns: true}); err != nil || !won {
		t.Fatalf("reject tx: won=%v err=%v", won, err)
	}
	if got := runStatus(t, handle, "wf2", "gate"); got != "cancelled" {
		t.Errorf("rejected run = %q", got)
	}
	if got := runStatus(t, handle, "wf2", "other"); got != "cancelled" {
		t.Errorf("other suspended run = %q, want cancelled", got)
	}
	if got := runStatus(t, handle, "wf2", "done"); got != "succeeded" {
		t.Errorf("succeeded history run = %q, must stay", got)
	}
	if got := wfStatus(t, handle, "wf2"); got != "cancelled" {
		t.Errorf("workflow = %q, want cancelled", got)
	}

	// Scheduler-only: history card created + decided in the
	// same transaction as the unknown node's transition.
	seedWorkflow(t, handle, "wf3", "paused",
		[3]string{"gate", "unknown", "1"})
	create := pendingCard("ap_wf3_gate", "wf3", "gate")
	card, won, err = store.DecideWithNodeRun("ap_wf3_gate", create,
		approval.StatusApproved, "ui", "", time.Now(),
		approvalstore.NodeRunTransition{
			WorkflowID: "wf3", NodeID: "gate",
			From: kernel.NodeStatusUnknown, To: kernel.NodeStatusReady,
			WorkflowTo: kernel.WorkflowStatusRunning})
	if err != nil || !won || card.Status != approval.StatusApproved {
		t.Fatalf("scheduler-only tx: card=%+v won=%v err=%v", card, won, err)
	}
	if got := runStatus(t, handle, "wf3", "gate"); got != "ready" {
		t.Errorf("unknown run after approve = %q, want ready", got)
	}
}

// Failure injection: when the node transition cannot apply
// (run already resolved elsewhere), the whole transaction
// rolls back — card stays pending and retryable, no partial
// writes. Same for a terminal workflow.
func TestDecideWithNodeRunFailureRollsBack(t *testing.T) {
	handle, store := openStore(t, t.TempDir())
	seedWorkflow(t, handle, "wf1", "awaiting_approval",
		[3]string{"gate", "succeeded", "1"}) // already resolved
	if _, err := store.CreateOrRefresh(pendingCard("ap_wf1_gate", "wf1", "gate")); err != nil {
		t.Fatal(err)
	}
	tr := approvalstore.NodeRunTransition{
		WorkflowID: "wf1", NodeID: "gate",
		From: kernel.NodeStatusAwaitingApproval, To: kernel.NodeStatusReady,
		WorkflowTo: kernel.WorkflowStatusRunning}
	if _, _, err := store.DecideWithNodeRun("ap_wf1_gate", nil,
		approval.StatusApproved, "ui", "", time.Now(), tr); err == nil {
		t.Fatal("decision against resolved run succeeded")
	}
	card, _, err := store.Get("ap_wf1_gate")
	if err != nil || card.Status != approval.StatusPending {
		t.Fatalf("card after rollback = %+v err=%v, want pending", card, err)
	}
	if got := wfStatus(t, handle, "wf1"); got != "awaiting_approval" {
		t.Errorf("workflow moved despite rollback: %q", got)
	}
	// Retryable: fix the run state, the same decision lands.
	if _, err := handle.SQL().Exec(
		`UPDATE node_runs SET status='awaiting_approval' WHERE workflow_id='wf1'`); err != nil {
		t.Fatal(err)
	}
	if _, won, err := store.DecideWithNodeRun("ap_wf1_gate", nil,
		approval.StatusApproved, "ui", "", time.Now(), tr); err != nil || !won {
		t.Fatalf("retry after rollback: won=%v err=%v", won, err)
	}
}

// Cancel vs Decide race: exactly one wins; if cancel wins
// the run/workflow are cancelled, if decide wins they carry
// the decision — never a cancelled card in front of an
// approved-ready run or vice versa.
func TestCancelVsDecideRaceConsistent(t *testing.T) {
	for round := 0; round < 10; round++ {
		dir := t.TempDir()
		handle, storeA := openStore(t, dir)
		_, storeB := openStore(t, dir)
		seedWorkflow(t, handle, "wf1", "awaiting_approval",
			[3]string{"gate", "awaiting_approval", "1"})
		if _, err := storeA.CreateOrRefresh(pendingCard("ap_wf1_gate", "wf1", "gate")); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		results := make(chan bool, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, won, err := storeA.DecideWithNodeRun("ap_wf1_gate", nil,
				approval.StatusApproved, "ui", "", time.Now(),
				approvalstore.NodeRunTransition{
					WorkflowID: "wf1", NodeID: "gate",
					From: kernel.NodeStatusAwaitingApproval, To: kernel.NodeStatusReady,
					WorkflowTo: kernel.WorkflowStatusRunning})
			if err != nil {
				t.Error(err)
			}
			results <- won
		}()
		go func() {
			defer wg.Done()
			_, won, err := storeB.CancelCardWithNodeRun("ap_wf1_gate", time.Now())
			if err != nil {
				t.Error(err)
			}
			results <- won
		}()
		wg.Wait()
		close(results)
		wins := 0
		for won := range results {
			if won {
				wins++
			}
		}
		if wins != 1 {
			t.Fatalf("round %d: winners=%d, want 1", round, wins)
		}
		card, _, _ := storeA.Get("ap_wf1_gate")
		run := runStatus(t, handle, "wf1", "gate")
		wf := wfStatus(t, handle, "wf1")
		switch card.Status {
		case approval.StatusApproved:
			if run != "ready" || wf != "running" {
				t.Fatalf("round %d: approved card but run=%q wf=%q", round, run, wf)
			}
		case approval.StatusCancelled:
			if run != "cancelled" || wf != "cancelled" {
				t.Fatalf("round %d: cancelled card but run=%q wf=%q", round, run, wf)
			}
		default:
			t.Fatalf("round %d: card status %q", round, card.Status)
		}
	}
}

// Retention: decided history bounded at 500 total like the
// legacy JSON store; pending never pruned.
func TestCardRetentionBoundedPendingKept(t *testing.T) {
	handle, store := openStore(t, t.TempDir())
	for i := 0; i < 505; i++ {
		card := pendingCard(fmt.Sprintf("ap_w%d_n", i), fmt.Sprintf("w%d", i), "n")
		card.CreatedAt = card.CreatedAt.Add(time.Duration(i) * time.Second)
		if _, err := store.CreateOrRefresh(card); err != nil {
			t.Fatal(err)
		}
		if i < 504 {
			if _, _, err := store.TransitionCAS(card.ID,
				approval.StatusApproved, "ui", "", time.Now()); err != nil {
				t.Fatal(err)
			}
		}
	}
	var total, pending int
	if err := handle.SQL().QueryRow(
		`SELECT COUNT(*), SUM(status='pending') FROM approval_cards`).Scan(&total, &pending); err != nil {
		t.Fatal(err)
	}
	if total > 500 || pending != 1 {
		t.Errorf("total=%d pending=%d, want <=500 and pending kept", total, pending)
	}
}
