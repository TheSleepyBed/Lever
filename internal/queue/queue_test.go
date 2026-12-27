package queue

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestFIFOAndDedupAndRemove(t *testing.T) {
	q := New(0)
	for _, id := range []string{"a", "b", "c"} {
		if ok, err := q.Enqueue(id); !ok || err != nil {
			t.Fatalf("enqueue %s: %v %v", id, ok, err)
		}
	}
	if ok, _ := q.Enqueue("b"); ok {
		t.Fatal("duplicate enqueue accepted")
	}
	if q.Position("c") != 2 {
		t.Fatalf("position c = %d", q.Position("c"))
	}
	if !q.Remove("b") || q.Len() != 2 {
		t.Fatal("remove b")
	}
	ctx := context.Background()
	for _, want := range []string{"a", "c"} {
		got, err := q.Dequeue(ctx)
		if err != nil || got != want {
			t.Fatalf("dequeue = %q %v, want %q", got, err, want)
		}
	}
}

func TestDequeueBlocksAndCancels(t *testing.T) {
	q := New(2)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := q.Dequeue(ctx); err == nil {
		t.Fatal("dequeue on empty queue should block until ctx")
	}
	q.Enqueue("x")
	q.Enqueue("y")
	if _, err := q.Enqueue("z"); err != ErrFull {
		t.Fatalf("full queue err = %v", err)
	}
	q.Close()
	if _, err := q.Enqueue("w"); err != ErrClosed {
		t.Fatalf("closed enqueue err = %v", err)
	}
}

func TestConcurrentProducersKeepAll(t *testing.T) {
	q := New(0)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			q.Enqueue(fmt.Sprintf("t%02d", i))
		}(i)
	}
	wg.Wait()
	if q.Len() != 50 {
		t.Fatalf("len = %d", q.Len())
	}
	seen := map[string]bool{}
	for q.Len() > 0 {
		id, _ := q.Dequeue(context.Background())
		if seen[id] {
			t.Fatalf("duplicate dequeue %s", id)
		}
		seen[id] = true
	}
}
