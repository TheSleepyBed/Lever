package gateway

// ADR-0010: every gateway path emits one correlated obs.Record
// (chat/conversation/probe/external), Stats accounting unchanged.

import (
	"context"
	"testing"
	"time"

	"lever/internal/model/provider"
	"lever/internal/observability/obs"
)

func TestObserverRecordsModelChain(t *testing.T) {
	g := New(&fakeClient{}, mutexLease())
	rec := obs.NewRecorder(0)
	g.SetObserver(rec.Add)

	ctx := obs.WithTrace(context.Background(),
		obs.Trace{WorkflowID: "w1", NodeID: "n1"})
	if _, err := g.Chat(ctx, "workflow-n1", "", "hi", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := g.ChatConversation(ctx, "workflow-n1", "", nil, provider.ConvOptions{}, nil); err != nil {
		t.Fatal(err)
	}
	g.Probe(ctx)
	g.NoteExternal("task-9", time.Second)

	got := rec.Query(obs.Query{WorkflowID: "w1"})
	if len(got) != 3 {
		t.Fatalf("workflow-correlated model records = %d, want 3: %+v", len(got), got)
	}
	for _, r := range got {
		if r.Kind != obs.KindModel || r.Trace.NodeID != "n1" || r.TraceID != "w1" {
			t.Fatalf("record not correlated by existing ids: %+v", r)
		}
	}
	if got[1].PromptTokens != 10 || got[1].CompletionTokens != 5 {
		t.Fatalf("conversation tokens not recorded: %+v", got[1])
	}
	// External occupancy joins by holder = owning task id.
	ext := rec.Query(obs.Query{TraceID: "task-9"})
	if len(ext) != 1 || ext[0].Name != "external" || ext[0].DurationMs != 1000 {
		t.Fatalf("external record = %+v", ext)
	}
	// Stats are still the authoritative totals.
	if st := g.Stats(); st.Calls != 2 || st.Probes != 1 || st.ExternalNotes != 1 {
		t.Fatalf("stats changed: %+v", st)
	}
}
