package lease

import (
	"path/filepath"
	"testing"
	"time"

	"lever/internal/infrastructure/storage"
)

func TestCurrentReflectsBackendAndExpiry(t *testing.T) {
	db, err := storage.Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a := New(db, time.Minute)
	b := New(db, time.Minute) // second manager/process, same row
	if ok, _ := a.TryAcquire("task-a"); !ok {
		t.Fatal("a acquire")
	}
	// b never acquired locally, but Current must tell the truth.
	if snap := b.Current(); !snap.Held || snap.Holder != "task-a" {
		t.Fatalf("b.Current = %+v, want held by task-a", snap)
	}
	if err := a.Release("task-a"); err != nil {
		t.Fatal(err)
	}
	if snap := b.Current(); snap.Held || snap.Holder != "" {
		t.Fatalf("b.Current after release = %+v, want free", snap)
	}
	if snap := a.Current(); snap.Held || snap.Holder != "" {
		t.Fatalf("a.Current after release = %+v, want free", snap)
	}
}

func TestCurrentExpiredHolderNotHeld(t *testing.T) {
	m := New(nil, 30*time.Millisecond)
	if ok, _ := m.TryAcquire("one"); !ok {
		t.Fatal("acquire")
	}
	time.Sleep(50 * time.Millisecond)
	snap := m.Current()
	if snap.Held || snap.Holder != "" || !snap.Expired {
		t.Fatalf("expired Current = %+v, want not held, holder cleared, expired", snap)
	}
	if ok, _ := m.TryAcquire("two"); !ok {
		t.Fatal("acquire after expiry")
	}
	if snap := m.Current(); !snap.Held || snap.Holder != "two" {
		t.Fatalf("Current = %+v, want held by two", snap)
	}
}
