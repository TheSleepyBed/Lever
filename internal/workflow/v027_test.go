package workflow

// v0.27 regression tests (review 01 P1-4/P1-5, P3-6 effects side).

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

type failingEffects struct {
	inner    *MemorySideEffectStore
	failOn   SideEffectState
	failOnce atomic.Bool
}

func (f *failingEffects) Get(key string) (*SideEffectRecord, bool, error) {
	return f.inner.Get(key)
}
func (f *failingEffects) List(wf string) ([]*SideEffectRecord, error) {
	return f.inner.List(wf)
}
func (f *failingEffects) Put(rec *SideEffectRecord) error {
	if rec.State == f.failOn && f.failOnce.CompareAndSwap(false, true) {
		return errors.New("disk full (injected)")
	}
	return f.inner.Put(rec)
}

func writeNode(id string) Node {
	return Node{ID: id, Type: NodeFile, Preset: "file_write",
		SideEffect: SideEffectWrite, Inputs: map[string]any{"path": "x.txt"}}
}

// P1-5: Run must not return while a handler goroutine is still
// running (it would keep mutating the result / side effects).
func TestExecutorCancelWaitsForHandlerExit(t *testing.T) {
	started := make(chan struct{}, 1)
	var exited atomic.Bool
	ex := &Executor{MaxParallel: 1, Handlers: map[NodeType]NodeHandler{
		NodeTimer: func(ctx context.Context, n Node, inputs map[string]any) (*Envelope, error) {
			started <- struct{}{}
			<-ctx.Done()
			time.Sleep(150 * time.Millisecond) // slow abort confirmation
			exited.Store(true)
			return nil, ctx.Err()
		},
	}}
	wf := &Workflow{ID: "wf-cancel", Nodes: []Node{
		{ID: "t1", Type: NodeTimer, Preset: "delay", SideEffect: SideEffectReadOnly},
	}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan *RunResult, 1)
	go func() {
		res, _ := ex.Run(ctx, wf, RunOptions{})
		done <- res
	}()
	<-started
	cancel()
	select {
	case res := <-done:
		if !exited.Load() {
			t.Fatal("Run returned before handler goroutine exited")
		}
		if res.Status != RunCancelled {
			t.Fatalf("status = %s, want cancelled", res.Status)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return after handler exited")
	}
}

// P1-5: waiting for the model gate honours ctx (second model node
// cancelled while queued behind the first never runs).
func TestExecutorModelGateHonoursCancel(t *testing.T) {
	release := make(chan struct{})
	var calls atomic.Int32
	ex := &Executor{MaxParallel: 2, Handlers: map[NodeType]NodeHandler{
		NodeLLM: func(ctx context.Context, n Node, inputs map[string]any) (*Envelope, error) {
			if calls.Add(1) == 1 {
				<-release // whoever wins the gate blocks; the other queues
			}
			return OKEnvelope("done", nil, nil), nil
		},
	}}
	wf := &Workflow{ID: "wf-gate", Nodes: []Node{
		{ID: "first", Type: NodeLLM, Preset: "fast", Role: RoleResearcher, SideEffect: SideEffectReadOnly},
		{ID: "second", Type: NodeLLM, Preset: "fast", Role: RoleResearcher, SideEffect: SideEffectReadOnly},
	}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan *RunResult, 1)
	go func() {
		res, _ := ex.Run(ctx, wf, RunOptions{})
		done <- res
	}()
	deadline := time.Now().Add(2 * time.Second)
	for calls.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // second is queued on the gate
	cancel()
	close(release)
	select {
	case res := <-done:
		if calls.Load() != 1 {
			t.Fatalf("handler calls = %d, want 1 (second cancelled at gate)", calls.Load())
		}
		cancelled := 0
		for _, st := range res.States {
			if st == StateCancelled {
				cancelled++
			}
		}
		if cancelled != 1 {
			t.Fatalf("states = %v, want exactly one cancelled at the gate", res.States)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run stuck")
	}
}

// P3-6/P1-4: started-record Put failure => handler never runs;
// committed-record Put failure => unknown, not success.
func TestExecutorEffectsPutFailures(t *testing.T) {
	var calls atomic.Int32
	mk := func(failOn SideEffectState) *Executor {
		return &Executor{MaxParallel: 1,
			Effects: &failingEffects{inner: NewMemorySideEffectStore(), failOn: failOn},
			Handlers: map[NodeType]NodeHandler{
				NodeFile: func(ctx context.Context, n Node, inputs map[string]any) (*Envelope, error) {
					calls.Add(1)
					return OKEnvelope("wrote", nil, nil), nil
				},
			}}
	}
	wf := &Workflow{ID: "wf-fx", Nodes: []Node{writeNode("w1")}}
	res, err := mk(EffectStarted).Run(context.Background(), wf, RunOptions{})
	if err != nil || calls.Load() != 0 || res.States["w1"] != StateFailed {
		t.Fatalf("started Put fail: calls=%d res=%+v err=%v", calls.Load(), res, err)
	}
	res, err = mk(EffectCommitted).Run(context.Background(), wf, RunOptions{})
	if err != nil || calls.Load() != 1 || res.States["w1"] != StateUnknown {
		t.Fatalf("committed Put fail: calls=%d res=%+v err=%v", calls.Load(), res, err)
	}
}

// P1-4: file-backed effects survive a new store instance (restart)
// and dedup a committed node; declared keys are namespaced.
func TestFileSideEffectStorePersistsAndDedups(t *testing.T) {
	path := filepath.Join(t.TempDir(), "side-effects.json")
	var calls atomic.Int32
	handler := map[NodeType]NodeHandler{
		NodeFile: func(ctx context.Context, n Node, inputs map[string]any) (*Envelope, error) {
			calls.Add(1)
			return OKEnvelope("wrote", map[string]any{"output": "ok"}, nil), nil
		},
	}
	wf := &Workflow{ID: "wf-persist", Nodes: []Node{writeNode("w1")}}
	store1, err := NewFileSideEffectStore(path)
	if err != nil {
		t.Fatal(err)
	}
	ex1 := &Executor{MaxParallel: 1, Effects: store1, Handlers: handler}
	if res, _ := ex1.Run(context.Background(), wf, RunOptions{}); res.States["w1"] != StateSucceeded {
		t.Fatalf("first run %+v", res)
	}
	// "Restart": new store + executor over the same file.
	store2, err := NewFileSideEffectStore(path)
	if err != nil {
		t.Fatal(err)
	}
	ex2 := &Executor{MaxParallel: 1, Effects: store2, Handlers: handler}
	res, _ := ex2.Run(context.Background(), wf, RunOptions{})
	if res.States["w1"] != StateSucceeded || calls.Load() != 1 {
		t.Fatalf("dedup after restart: calls=%d res=%+v", calls.Load(), res)
	}
	// Declared keys do not collide across workflows.
	n := writeNode("w1")
	n.IdempotencyKey = "same-key"
	if IdempotencyKeyFor("wf-a", n, "h") == IdempotencyKeyFor("wf-b", n, "h") {
		t.Fatal("declared idempotency key must be namespaced by workflow")
	}
	if len(InputHash(map[string]any{"a": 1})) != 64 {
		t.Fatal("input hash must be full sha256 hex")
	}
}
