package approval

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestApprovalWaitApproveReject(t *testing.T) {
	e := NewEngine(nil)
	req, err := e.Create(Request{WorkflowID: "w1", NodeID: "gate", Title: "save file?"})
	if err != nil {
		t.Fatal(err)
	}
	var leaseReleased atomic.Bool
	done := make(chan bool, 1)
	go func() {
		ok, err := e.Wait(context.Background(), req.ID, func() { leaseReleased.Store(true) })
		if err != nil {
			t.Error(err)
		}
		done <- ok
	}()
	time.Sleep(50 * time.Millisecond)
	if !leaseReleased.Load() {
		t.Fatal("lease must be released before waiting")
	}
	if _, err := e.Decide(req.ID, true, "user", ""); err != nil {
		t.Fatal(err)
	}
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("approved wait returned false")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("wait did not wake")
	}
	// Second decision is an error; first stands.
	if _, err := e.Decide(req.ID, false, "user", ""); err == nil {
		t.Fatal("double decision accepted")
	}
	// Rejection is fail-closed.
	req2, _ := e.Create(Request{WorkflowID: "w1", NodeID: "gate2", Title: "x"})
	if _, err := e.Decide(req2.ID, false, "user", "no"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := e.Wait(context.Background(), req2.ID, nil); ok {
		t.Fatal("rejected wait returned true")
	}
}

func TestApprovalTimeoutFailClosed(t *testing.T) {
	e := NewEngine(nil)
	e.DefaultTimeout = 80 * time.Millisecond
	req, err := e.Create(Request{WorkflowID: "w", NodeID: "n", Title: "x"})
	if err != nil {
		t.Fatal(err)
	}
	ok, err := e.Wait(context.Background(), req.ID, nil)
	if err != nil || ok {
		t.Fatalf("timeout: ok=%v err=%v", ok, err)
	}
	got, _, _ := e.Get(req.ID)
	if got.Status != StatusExpired {
		t.Fatalf("status=%s want expired", got.Status)
	}
}

func TestApprovalDoesNotBlockUnrelated(t *testing.T) {
	e := NewEngine(nil)
	reqA, _ := e.Create(Request{WorkflowID: "wA", NodeID: "gate", Title: "A"})
	reqB, _ := e.Create(Request{WorkflowID: "wB", NodeID: "gate", Title: "B"})
	var wg sync.WaitGroup
	results := map[string]bool{}
	var mu sync.Mutex
	for _, req := range []*Request{reqA, reqB} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			ok, _ := e.Wait(context.Background(), id, nil)
			mu.Lock()
			results[id] = ok
			mu.Unlock()
		}(req.ID)
	}
	// Decide B while A still pending: B must complete.
	if _, err := e.Decide(reqB.ID, true, "user", ""); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		_, bDone := results[reqB.ID]
		mu.Unlock()
		if bDone {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	if !results[reqB.ID] {
		t.Fatal("unrelated approval B blocked by pending A")
	}
	mu.Unlock()
	pending, _ := e.Pending()
	if len(pending) != 1 || pending[0].ID != reqA.ID {
		t.Fatalf("pending=%v", pending)
	}
	if _, err := e.Cancel(reqA.ID); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if results[reqA.ID] {
		t.Fatal("cancelled approval returned true")
	}
}

func TestApprovalValidation(t *testing.T) {
	e := NewEngine(nil)
	if _, err := e.Create(Request{Title: "x"}); err == nil {
		t.Fatal("missing workflow/node accepted")
	}
	if _, err := e.Wait(context.Background(), "nope", nil); err == nil {
		t.Fatal("wait on unknown request accepted")
	}
}

func TestApprovalHistoryAndExpiredDecide(t *testing.T) {
	e := NewEngine(nil)
	r1, _ := e.Create(Request{WorkflowID: "w", NodeID: "a", Title: "x",
		Files: []string{"a.go"}, Commands: []string{"go test"}, Hash: "sha256:1"})
	if _, err := e.Decide(r1.ID, false, "ui", "范围太大"); err != nil {
		t.Fatal(err)
	}
	r2, _ := e.Create(Request{WorkflowID: "w", NodeID: "b", Title: "y",
		ExpiresAt: time.Now().Add(-time.Minute)})
	if _, err := e.Decide(r2.ID, true, "ui", ""); err == nil {
		t.Fatal("deciding an expired request must fail closed")
	}
	hist, err := e.History(10)
	if err != nil || len(hist) != 2 {
		t.Fatalf("history=%v err=%v", hist, err)
	}
	var rejected *Request
	for _, h := range hist {
		if h.Status == StatusRejected {
			rejected = h
		}
	}
	if rejected == nil || rejected.Reason != "范围太大" ||
		len(rejected.Files) != 1 || rejected.Hash != "sha256:1" {
		t.Fatalf("history lost card detail: %+v", rejected)
	}
}

// P2-10/P1-6: concurrent decisions — exactly one wins; a decided
// card cannot be resurrected by Create with the same id.
func TestApprovalConcurrentDecideAndNoResurrect(t *testing.T) {
	e := NewEngine(nil)
	req, err := e.Create(Request{ID: "ap_w_n", WorkflowID: "w", NodeID: "n", Title: "t"})
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	go func() { _, err := e.Decide(req.ID, true, "a", ""); results <- err }()
	go func() { _, err := e.Decide(req.ID, false, "b", "no"); results <- err }()
	err1, err2 := <-results, <-results
	if (err1 == nil) == (err2 == nil) {
		t.Fatalf("exactly one decision must succeed, got %v / %v", err1, err2)
	}
	if _, err := e.Create(Request{ID: "ap_w_n", WorkflowID: "w", NodeID: "n", Title: "t2"}); err == nil {
		t.Fatal("Create must not resurrect a decided card")
	}
	got, found, _ := e.Get("ap_w_n")
	if !found || got.Status == StatusPending {
		t.Fatalf("decided card must stay decided: %+v", got)
	}
	if _, err := e.Decide("ap_w_n", true, "c", ""); err == nil {
		t.Fatal("deciding a decided card must fail")
	}
}
