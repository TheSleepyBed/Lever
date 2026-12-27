package storage

import (
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Concurrent Close + use must error, never race/panic.
func TestCloseConcurrentUse(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_, _ = db.LeaseCurrent()
				_ = db.SQL().Ping()
			}
		}()
		wg.Add(1)
		go func() { defer wg.Done(); _ = db.Close() }()
	}
	wg.Wait()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.LeaseTryAcquire("x", time.Minute); err == nil {
		t.Fatal("expected error after close")
	}
}
