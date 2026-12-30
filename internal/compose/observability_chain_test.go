package compose

// ADR-0010 chain, end to end on the real assembly: a model call, a
// tool call, an approval transition and a bus event sharing one
// workflow/node trace are all retained and returned by the single
// aggregate query, alongside gateway totals and approval audit.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"lever/internal/observability/obs"
	"lever/internal/policy/approval"
	"lever/internal/tools/adapter"
)

func TestObservabilityChainEndToEnd(t *testing.T) {
	e := setupEnv(t)
	app := e.app
	ctx := obs.WithTrace(context.Background(),
		obs.Trace{WorkflowID: "w-obs", NodeID: "n-obs"})

	if _, err := app.gateway.Chat(ctx, "workflow-n-obs", "", "hi", 0); err != nil {
		t.Fatal(err)
	}
	res := app.toolRegistry().Invoke(ctx, adapter.Request{
		Kind: adapter.KindFile, Operation: "file_read",
		Inputs: map[string]any{"path": "hello.txt"}, RejectCode: "file_rejected",
	})
	if !res.OK() {
		t.Fatalf("file_read: %+v", res)
	}
	card, err := app.approvals.Create(approval.Request{
		ID: "ap-w-obs-n-obs", WorkflowID: "w-obs", NodeID: "n-obs",
		Title: "write", Risk: "L2",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.approvals.Decide(card.ID, true, "owner", ""); err != nil {
		t.Fatal(err)
	}
	app.bus.Publish(obs.Event{Type: "node_started", WorkflowID: "w-obs", NodeID: "n-obs"})

	code, body := e.do("GET", "/api/observability?workflow_id=w-obs", nil)
	if code != 200 {
		t.Fatalf("observability = %d %s", code, body)
	}
	var rep obs.Report
	if err := json.Unmarshal([]byte(body), &rep); err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, r := range rep.Records {
		kinds[r.Kind]++
		if r.Trace.WorkflowID != "w-obs" || r.Trace.NodeID != "n-obs" {
			t.Fatalf("record lost correlation: %+v", r)
		}
	}
	for _, want := range []string{obs.KindModel, obs.KindTool, obs.KindEvent} {
		if kinds[want] == 0 {
			t.Fatalf("chain missing %s record: kinds=%v records=%+v", want, kinds, rep.Records)
		}
	}
	if kinds[obs.KindApproval] != 2 { // pending -> approved
		t.Fatalf("approval transitions = %d, want 2: %+v", kinds[obs.KindApproval], rep.Records)
	}
	if rep.Model == nil || rep.Model.Calls < 1 {
		t.Fatalf("model totals = %+v", rep.Model)
	}
	if rep.Approvals.Counts["approved"] < 1 {
		t.Fatalf("approval audit counts = %v", rep.Approvals.Counts)
	}

	// The same chain is persisted to the data dir, so a restart
	// reloads it: a fresh Recorder on the file sees the workflow
	// records without any new activity.
	app.recorder.Flush()
	if fi, err := os.Stat(filepath.Join(e.data, "observability.jsonl")); err != nil || fi.Size() == 0 {
		t.Fatalf("observability.jsonl missing/empty: fi=%v err=%v", fi, err)
	}
	reloaded, err := obs.NewPersistentRecorder(0, obs.PersistOptions{
		Path: filepath.Join(e.data, "observability.jsonl")})
	if err != nil {
		t.Fatal(err)
	}
	defer reloaded.Close()
	// Note: the live app still owns the file; this second handle
	// only reads the loaded ring (no Adds), mirroring what the
	// next process start would query.
	found := map[string]int{}
	for _, r := range reloaded.Query(obs.Query{WorkflowID: "w-obs", Limit: 100}) {
		found[r.Kind]++
	}
	for _, want := range []string{obs.KindModel, obs.KindTool, obs.KindEvent, obs.KindApproval} {
		if found[want] == 0 {
			t.Fatalf("persisted chain missing %s: %v", want, found)
		}
	}
}
