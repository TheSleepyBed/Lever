package approvals_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	appapprovals "lever/internal/app/approvals"
	"lever/internal/infrastructure/approvalstore"
	"lever/internal/infrastructure/database"
	"lever/internal/infrastructure/state"
	"lever/internal/kernel"
	"lever/internal/policy/approval"
	"lever/internal/task/scheduler"
	"lever/internal/workflow/workflow"
)

// committer mirrors compose's adapter (the production wiring
// is covered by compose tests; here the app service is
// exercised against the real repository).
type committer struct{ cards *approvalstore.Store }

func (c committer) CommitNodeDecision(plan *scheduler.DecisionPlan, cardID string,
	create *approval.Request, ok bool, by, reason string) (*approval.Request, bool, error) {
	to := approval.StatusRejected
	if ok {
		to = approval.StatusApproved
	}
	return c.cards.DecideWithNodeRun(cardID, create, to, by, reason, time.Now(),
		approvalstore.NodeRunTransition{
			WorkflowID: plan.WorkflowID, NodeID: plan.NodeID,
			From: plan.From, To: plan.RunTo, Output: plan.RunOutput,
			ErrorCode: plan.RunErrorCode, WorkflowTo: plan.WorkflowTo,
			CancelOtherRuns: plan.CancelOtherRuns})
}

func (c committer) CancelNodeCard(cardID string) (*approval.Request, bool, error) {
	return c.cards.CancelCardWithNodeRun(cardID, time.Now())
}

type executor struct{ approvedRuns int }

func (e *executor) Execute(ctx context.Context, wf *workflow.WorkflowRun,
	n workflow.Node, upstream map[string]*kernel.Envelope) (*kernel.Envelope, error) {
	if n.Config["approved"] == true {
		e.approvedRuns++
		return &kernel.Envelope{Status: "ok", Summary: "done"}, nil
	}
	return &kernel.Envelope{Status: "needs_approval", Summary: "write?"}, nil
}

type fixture struct {
	handle *database.DB
	store  *state.Store
	engine *approval.Engine
	sched  *scheduler.Scheduler
	svc    *appapprovals.Service
	exec   *executor
	cancel context.CancelFunc
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir, err := os.MkdirTemp("", "lever-approvals-test-*")
	if err != nil {
		t.Fatal(err)
	}
	// Retry removal: scheduler goroutines may write the WAL
	// briefly after cancel; stdlib TempDir cleanup then fails
	// the test with "directory not empty" under load.
	t.Cleanup(func() {
		deadline := time.Now().Add(5 * time.Second)
		for {
			if err := os.RemoveAll(dir); err == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Errorf("cleanup %s: %v", dir, err)
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	})
	handle, err := database.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { handle.Close() })
	store := state.New(handle, nil)
	cards := approvalstore.New(handle, nil)
	engine := approval.NewEngine(cards)
	exec := &executor{}
	sched := scheduler.New(store, exec, nil, nil, nil)
	svc := &appapprovals.Service{
		Engine: engine, Sched: sched, Committer: committer{cards: cards},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); sched.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return &fixture{handle: handle, store: store, engine: engine,
		sched: sched, svc: svc, exec: exec, cancel: cancel}
}

func (f *fixture) submitAwaiting(t *testing.T, wfID string) {
	t.Helper()
	wf := &workflow.WorkflowRun{ID: wfID, Title: "t", Nodes: []workflow.Node{
		{ID: "w", Type: kernel.NodeTool, Preset: "file_write",
			SideEffect: kernel.SideEffectWrite},
	}}
	if err := f.sched.Submit(wf); err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.Create(approval.Request{
		ID: approval.NodeApprovalID(wfID, "w"), WorkflowID: wfID, NodeID: "w",
		Title: "写入", Risk: "L3", Reversible: true,
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(f.sched.PendingApprovals()) == 1 })
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met")
}

func (f *fixture) dbStatus(t *testing.T, query string, args ...any) string {
	t.Helper()
	var s string
	if err := f.handle.SQL().QueryRow(query, args...).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// Approve through the approval centre commits card + run +
// workflow together, then the node re-executes approved
// exactly once. A second decision is refused as already
// decided (first decision stands).
func TestDecideTransactionalApprove(t *testing.T) {
	f := newFixture(t)
	f.submitAwaiting(t, "wf1")
	if err := f.svc.Decide("ap_wf1_w", "", "", true, "好"); err != nil {
		t.Fatal(err)
	}
	if got := f.dbStatus(t,
		`SELECT status FROM approval_cards WHERE id='ap_wf1_w'`); got != "approved" {
		t.Errorf("card = %q, want approved", got)
	}
	waitFor(t, func() bool {
		return f.dbStatus(t, `SELECT status FROM workflows WHERE id='wf1'`) == "completed"
	})
	if f.exec.approvedRuns != 1 {
		t.Errorf("approved executions = %d, want 1", f.exec.approvedRuns)
	}
	if err := f.svc.Decide("ap_wf1_w", "", "", false, ""); err == nil {
		t.Fatal("second decision accepted")
	}
}

// Reject commits card + run + workflow cancelled together;
// the node never executes.
func TestDecideTransactionalReject(t *testing.T) {
	f := newFixture(t)
	f.submitAwaiting(t, "wf1")
	if err := f.svc.Decide("ap_wf1_w", "", "", false, "不"); err != nil {
		t.Fatal(err)
	}
	if got := f.dbStatus(t,
		`SELECT status FROM approval_cards WHERE id='ap_wf1_w'`); got != "rejected" {
		t.Errorf("card = %q", got)
	}
	if got := f.dbStatus(t, `SELECT status FROM node_runs
		WHERE workflow_id='wf1' ORDER BY attempt DESC LIMIT 1`); got != "cancelled" {
		t.Errorf("run = %q, want cancelled", got)
	}
	if got := f.dbStatus(t,
		`SELECT status FROM workflows WHERE id='wf1'`); got != "cancelled" {
		t.Errorf("workflow = %q, want cancelled", got)
	}
	if f.exec.approvedRuns != 0 {
		t.Errorf("rejected node executed %d times", f.exec.approvedRuns)
	}
}

// Expired pending card: Decide fail-closed expires the card
// and never touches the suspended node.
func TestDecideExpiredCardFailClosed(t *testing.T) {
	f := newFixture(t)
	wf := &workflow.WorkflowRun{ID: "wf1", Nodes: []workflow.Node{
		{ID: "w", Type: kernel.NodeTool, Preset: "file_write"},
	}}
	if err := f.sched.Submit(wf); err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.Create(approval.Request{
		ID: "ap_wf1_w", WorkflowID: "wf1", NodeID: "w", Title: "t",
		ExpiresAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(f.sched.PendingApprovals()) == 1 })
	if err := f.svc.Decide("ap_wf1_w", "", "", true, ""); err == nil {
		t.Fatal("expired card decision accepted")
	}
	if got := f.dbStatus(t,
		`SELECT status FROM approval_cards WHERE id='ap_wf1_w'`); got != "expired" {
		t.Errorf("card = %q, want expired", got)
	}
	if got := f.dbStatus(t, `SELECT status FROM node_runs
		WHERE workflow_id='wf1' ORDER BY attempt DESC LIMIT 1`); got != "awaiting_approval" {
		t.Errorf("run = %q, want still awaiting_approval", got)
	}
}

// CancelFor withdraws the card and cancels run+workflow in
// the same transaction; a later Decide cannot resurrect it.
func TestCancelForTransactional(t *testing.T) {
	f := newFixture(t)
	f.submitAwaiting(t, "wf1")
	f.svc.CancelFor("wf1")
	if got := f.dbStatus(t,
		`SELECT status FROM approval_cards WHERE id='ap_wf1_w'`); got != "cancelled" {
		t.Errorf("card = %q, want cancelled", got)
	}
	if got := f.dbStatus(t, `SELECT status FROM node_runs
		WHERE workflow_id='wf1' ORDER BY attempt DESC LIMIT 1`); got != "cancelled" {
		t.Errorf("run = %q, want cancelled", got)
	}
	if err := f.svc.Decide("ap_wf1_w", "", "", true, ""); err == nil {
		t.Fatal("decide after cancel accepted")
	}
}

// Scheduler-only suspension (no card): the history card is
// created and decided in the decision transaction.
func TestDecideSchedulerOnlyCreatesHistoryCard(t *testing.T) {
	f := newFixture(t)
	wf := &workflow.WorkflowRun{ID: "wf1", Nodes: []workflow.Node{
		{ID: "w", Type: kernel.NodeTool, Preset: "file_write"},
	}}
	if err := f.sched.Submit(wf); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(f.sched.PendingApprovals()) == 1 })
	if err := f.svc.Decide("ap_wf1_w", "", "", true, ""); err != nil {
		t.Fatal(err)
	}
	if got := f.dbStatus(t,
		`SELECT status FROM approval_cards WHERE id='ap_wf1_w'`); got != "approved" {
		t.Errorf("history card = %q, want approved", got)
	}
	waitFor(t, func() bool {
		return f.dbStatus(t, `SELECT status FROM workflows WHERE id='wf1'`) == "completed"
	})
}

// Crash after the decision transaction commits but before
// the scheduler applies it in memory: a fresh scheduler on
// the same database recovers the approved node from the
// ready run row and executes it exactly once — decision not
// lost, not duplicated, card not re-asked.
func TestCrashAfterApproveCommitRecovery(t *testing.T) {
	f := newFixture(t)
	f.submitAwaiting(t, "wf1")
	plan, err := f.sched.PlanApprove("wf1", "w", true)
	if err != nil {
		t.Fatal(err)
	}
	cards := approvalstore.New(f.handle, nil)
	if _, won, err := cards.DecideWithNodeRun("ap_wf1_w", nil,
		approval.StatusApproved, "ui", "", time.Now(),
		approvalstore.NodeRunTransition{
			WorkflowID: plan.WorkflowID, NodeID: plan.NodeID,
			From: plan.From, To: plan.RunTo, Output: plan.RunOutput,
			ErrorCode: plan.RunErrorCode, WorkflowTo: plan.WorkflowTo,
			CancelOtherRuns: plan.CancelOtherRuns}); err != nil || !won {
		t.Fatalf("commit: won=%v err=%v", won, err)
	}
	// "Crash": stop the old scheduler without Approve ever
	// running, start a fresh one over the same database.
	f.cancel()
	time.Sleep(50 * time.Millisecond)
	exec2 := &executor{}
	sched2 := scheduler.New(f.store, exec2, nil, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go sched2.Run(ctx)
	waitFor(t, func() bool {
		return f.dbStatus(t, `SELECT status FROM workflows WHERE id='wf1'`) == "completed"
	})
	if exec2.approvedRuns != 1 {
		t.Errorf("approved executions after recovery = %d, want exactly 1", exec2.approvedRuns)
	}
	if got := f.dbStatus(t,
		`SELECT status FROM approval_cards WHERE id='ap_wf1_w'`); got != "approved" {
		t.Errorf("card = %q, want approved", got)
	}
	if len(sched2.PendingApprovals()) != 0 {
		t.Errorf("approval re-asked after recovery: %v", sched2.PendingApprovals())
	}
}
