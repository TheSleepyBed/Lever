package state_test

// v0.27 (review 01 P1-7): concurrent starters racing for the
// instance lock — exactly one may win.

import (
	"sync"
	"sync/atomic"
	"testing"

	"lever/internal/infrastructure/instancelock"
)

func TestInstanceLockConcurrentExactlyOneWinner(t *testing.T) {
	dir := t.TempDir()
	var wins atomic.Int32
	var mu sync.Mutex
	var releases []func()
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := instancelock.Acquire(dir)
			if err == nil {
				wins.Add(1)
				mu.Lock()
				releases = append(releases, release)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("winners = %d, want exactly 1", wins.Load())
	}
	for _, r := range releases {
		r()
	}
	// After the winner releases, the lock is free again even
	// though the file (with the old pid) still exists.
	release, err := instancelock.Acquire(dir)
	if err != nil {
		t.Fatalf("re-acquire after release: %v", err)
	}
	release()
}
