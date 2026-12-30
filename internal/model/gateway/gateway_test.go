package gateway

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"lever/internal/model/provider"
)

type fakeClient struct {
	mu      sync.Mutex
	active  int
	maxSeen int
	delay   time.Duration
}

func (f *fakeClient) enter() func() {
	f.mu.Lock()
	f.active++
	if f.active > f.maxSeen {
		f.maxSeen = f.active
	}
	f.mu.Unlock()
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	return func() { f.mu.Lock(); f.active--; f.mu.Unlock() }
}
func (f *fakeClient) Chat(ctx context.Context, s, u string, m int) (string, error) {
	defer f.enter()()
	return "ok", nil
}
func (f *fakeClient) ChatConversation(ctx context.Context, s string, msgs []provider.ConvMessage, o provider.ConvOptions) (provider.ConvResult, error) {
	defer f.enter()()
	return provider.ConvResult{Text: "ok", PromptTokens: 10, CompletionTokens: 5}, nil
}
func (f *fakeClient) Probe(ctx context.Context) map[string]any { return map[string]any{"ok": true} }
func (f *fakeClient) TestConnection(ctx context.Context) provider.TestResult {
	return provider.TestResult{OK: true}
}
func (f *fakeClient) Settings() provider.Settings { return provider.Settings{} }

// mutexLease is a stand-in single-model lease.
func mutexLease() LeaseAcquirer {
	var mu sync.Mutex
	return func(ctx context.Context, holder string) (func(), error) {
		mu.Lock()
		var once sync.Once
		return func() { once.Do(mu.Unlock) }, nil
	}
}

func TestGatewaySerializesLeasedCalls(t *testing.T) {
	fc := &fakeClient{delay: 20 * time.Millisecond}
	g := New(fc, mutexLease())
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := g.Chat(context.Background(), "test", "", "hi", 0); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if fc.maxSeen != 1 {
		t.Fatalf("max concurrent model calls = %d, want 1", fc.maxSeen)
	}
	if st := g.Stats(); st.Calls != 5 || st.Errors != 0 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestProbeDoesNotTakeLease(t *testing.T) {
	fc := &fakeClient{}
	acquired := false
	g := New(fc, func(ctx context.Context, holder string) (func(), error) {
		acquired = true
		return func() {}, nil
	})
	g.Probe(context.Background())
	g.TestConnection(context.Background())
	if acquired {
		t.Fatal("probe took the lease")
	}
	if st := g.Stats(); st.Probes != 2 {
		t.Fatalf("probes = %d, want 2", st.Probes)
	}
}

func TestStatsAccountingAndExternalNote(t *testing.T) {
	g := New(&fakeClient{}, mutexLease())
	if _, err := g.ChatConversation(context.Background(), "chat", "", nil, provider.ConvOptions{}, nil); err != nil {
		t.Fatal(err)
	}
	g.NoteExternal("dsh-task-1", 2*time.Second)
	st := g.Stats()
	if st.PromptTokens != 10 || st.CompletionTokens != 5 || st.ExternalNotes != 1 || st.LastHolder != "dsh-task-1" {
		t.Fatalf("stats = %+v", st)
	}
}

func TestClassify(t *testing.T) {
	if Classify(nil) != ClassNone || Classify(context.DeadlineExceeded) != ClassTimeout ||
		Classify(errors.New("boom")) != ClassUpstream {
		t.Fatal("classify mismatch")
	}
}

// blockingClient blocks in Chat until released, to prove overlap.
type blockingClient struct {
	fakeClient
	entered chan struct{}
	release chan struct{}
}

func (b *blockingClient) Chat(ctx context.Context, s, u string, m int) (string, error) {
	b.entered <- struct{}{}
	<-b.release
	return "ok", nil
}

func TestTwoModelsRunConcurrently(t *testing.T) {
	local := &blockingClient{entered: make(chan struct{}, 1), release: make(chan struct{})}
	cloud := &blockingClient{entered: make(chan struct{}, 1), release: make(chan struct{})}
	g := New(&local.fakeClient, mutexLease())
	// Re-register default with the blocking client, add a cloud model.
	if err := g.RegisterModel(Model{ID: DefaultModelID, Client: local}); err != nil {
		t.Fatal(err)
	}
	if err := g.RegisterModel(Model{ID: "cloud", Client: cloud}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 2)
	go func() { _, err := g.Chat(context.Background(), "a", "", "hi", 0); done <- err }()
	<-local.entered // default model in flight, holding its lease
	go func() {
		_, err := g.ChatModel(context.Background(), Selection{ModelID: "cloud"}, "b", "", "hi", 0)
		done <- err
	}()
	select {
	case <-cloud.entered: // different domain: runs concurrently
	case <-time.After(2 * time.Second):
		t.Fatal("cloud model blocked behind default model's lease")
	}
	close(local.release)
	close(cloud.release)
	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	st := g.Stats()
	if st.Models[DefaultModelID].Calls != 1 || st.Models["cloud"].Calls != 1 || st.Calls != 2 {
		t.Fatalf("per-model stats = %+v", st)
	}
}

func TestSameModelSerializesAndRouterHook(t *testing.T) {
	fc := &fakeClient{delay: 20 * time.Millisecond}
	g := New(&fakeClient{}, mutexLease())
	if err := g.RegisterModel(Model{ID: "cloud", Client: fc}); err != nil {
		t.Fatal(err)
	}
	// Router hook: llm nodes go to cloud, everything else default.
	g.SetRouter(routerFunc(func(sel Selection) string {
		if sel.NodeType == "llm" {
			return "cloud"
		}
		return ""
	}))
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := g.ChatModel(context.Background(), Selection{NodeType: "llm"}, "n", "", "hi", 0); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if fc.maxSeen != 1 {
		t.Fatalf("same-model max concurrent = %d, want 1", fc.maxSeen)
	}
	if st := g.Stats(); st.Models["cloud"].Calls != 5 {
		t.Fatalf("cloud stats = %+v", st.Models["cloud"])
	}
	if _, err := g.ChatModel(context.Background(), Selection{ModelID: "nope"}, "x", "", "hi", 0); err == nil {
		t.Fatal("unknown model must error")
	}
}

type routerFunc func(Selection) string

func (f routerFunc) Route(sel Selection) string { return f(sel) }

func TestDefaultBehaviorUnchanged(t *testing.T) {
	g := New(&fakeClient{}, mutexLease())
	models := g.Models()
	if len(models) != 1 || !models[0].Default || models[0].MaxConcurrent != 1 {
		t.Fatalf("registry = %+v", models)
	}
	if _, err := g.Chat(context.Background(), "chat", "", "hi", 0); err != nil {
		t.Fatal(err)
	}
	st := g.Stats()
	if st.Calls != 1 || st.Models[DefaultModelID].Calls != 1 {
		t.Fatalf("stats = %+v", st)
	}
}
