package lease

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"lever/internal/infrastructure/storage"
)

func TestSingleHolderAndExpiry(t *testing.T) {
	m := New(nil, 60*time.Millisecond)
	ok, _ := m.TryAcquire("one")
	if !ok {
		t.Fatal("first acquire")
	}
	ok, _ = m.TryAcquire("two")
	if ok {
		t.Fatal("second holder while lease live")
	}
	if hb, _ := m.Heartbeat("two"); hb {
		t.Fatal("heartbeat by non-holder")
	}
	time.Sleep(80 * time.Millisecond)
	if prev := m.ExpireStale(); prev != "one" {
		t.Fatalf("ExpireStale = %q", prev)
	}
	ok, _ = m.TryAcquire("two")
	if !ok {
		t.Fatal("acquire after expiry")
	}
	_ = m.Release("one") // not the holder: must not steal
	if m.Current().Holder != "two" {
		t.Fatal("release by non-holder stole the lease")
	}
	_ = m.Release("two")
	if m.Current().Holder != "" {
		t.Fatal("release failed")
	}
}

func TestAcquireBlocksUntilRelease(t *testing.T) {
	m := New(nil, time.Minute)
	m.TryAcquire("one")
	done := make(chan error, 1)
	go func() { done <- m.Acquire(context.Background(), "two") }()
	select {
	case <-done:
		t.Fatal("Acquire returned while lease held")
	case <-time.After(80 * time.Millisecond):
	}
	m.Release("one")
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Acquire never granted after release")
	}
}

func TestConcurrentAcquireAtMostOne(t *testing.T) {
	m := New(nil, time.Minute)
	var mu sync.Mutex
	holders := 0
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ok, _ := m.TryAcquire(string(rune('a' + i)))
			if ok {
				mu.Lock()
				holders++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if holders != 1 {
		t.Fatalf("holders = %d, want exactly 1", holders)
	}
}

func TestBackendCrossManager(t *testing.T) {
	db, err := storage.Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a := New(db, time.Minute)
	b := New(db, time.Minute) // second process, same row
	ok, _ := a.TryAcquire("task-a")
	if !ok {
		t.Fatal("a acquire")
	}
	ok, _ = b.TryAcquire("task-b")
	if ok {
		t.Fatal("b acquired while a holds (cross-process lease broken)")
	}
	if err := a.Release("task-a"); err != nil {
		t.Fatal(err)
	}
	ok, _ = b.TryAcquire("task-b")
	if !ok {
		t.Fatal("b acquire after a release")
	}
}
