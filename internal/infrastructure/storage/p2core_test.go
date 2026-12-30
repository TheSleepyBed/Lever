package storage

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

// P2-10: two DB handles on the same file (daemon + collab-mcp)
// racing CreateTask with the same idempotency key: exactly one
// creates, every caller gets that same task, nobody gets a raw
// unique-index error.
func TestCreateTaskSameIdempotencyKeyAcrossHandles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.db")
	dbs := make([]*DB, 2)
	for i := range dbs {
		db, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		dbs[i] = db
	}
	const callers = 16
	created := make([]bool, callers)
	ids := make([]string, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			task := &Task{ID: fmt.Sprintf("t-%d", i), Objective: "x",
				Status: "queued", IdempotencyKey: "same-key"}
			created[i], errs[i] = dbs[i%2].CreateTask(task)
			ids[i] = task.ID
		}(i)
	}
	close(start)
	wg.Wait()
	creators := 0
	for i := 0; i < callers; i++ {
		if errs[i] != nil {
			t.Fatalf("caller %d err = %v, want existing task not raw conflict", i, errs[i])
		}
		if created[i] {
			creators++
		}
		if ids[i] != ids[0] {
			t.Fatalf("caller %d got task %s, want the winner %s", i, ids[i], ids[0])
		}
	}
	if creators != 1 {
		t.Fatalf("creators = %d, want exactly 1", creators)
	}
	// Same id, no idempotency key: a genuine collision errors.
	dup := &Task{ID: ids[0], Objective: "y", Status: "queued"}
	if _, err := dbs[0].CreateTask(dup); err == nil {
		t.Fatal("duplicate task id without idempotency key must error")
	}
}

// P2-4: deciding approvals by task_id must reach the target card
// no matter how many other approvals are pending.
func TestDecideApprovalsByTaskBeyond200Pending(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for i := 0; i < 205; i++ {
		if err := db.CreateApproval(&Approval{
			ID: fmt.Sprintf("ap-other-%03d", i), TaskID: fmt.Sprintf("other-%03d", i),
			Level: 2, Subject: "s",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.CreateApproval(&Approval{ID: "ap-target", TaskID: "target",
		Level: 2, Subject: "s"}); err != nil {
		t.Fatal(err)
	}
	n, err := db.DecideApprovalsByTask("target", "approved", "user")
	if err != nil || n != 1 {
		t.Fatalf("DecideApprovalsByTask = %d, %v; want 1 decided", n, err)
	}
	pending, err := db.ListApprovals("pending", 300)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 205 {
		t.Fatalf("pending = %d, want the 205 others untouched", len(pending))
	}
	for _, a := range pending {
		if a.TaskID == "target" {
			t.Fatal("target approval still pending")
		}
	}
	if _, err := db.DecideApprovalsByTask("target", "bogus", "user"); err == nil {
		t.Fatal("bad approval status must error")
	}
}
