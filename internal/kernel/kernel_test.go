package kernel_test

import (
	"encoding/json"
	"testing"

	"lever/internal/kernel"
)

// The kernel values are wire/persisted strings (nodes_json,
// node_runs output_json, API payloads): the M12 move must not
// change a single spelling.
func TestWireValuesUnchanged(t *testing.T) {
	types := map[kernel.NodeType]string{
		kernel.NodeLLM: "llm", kernel.NodeTool: "tool", kernel.NodeSkill: "skill",
		kernel.NodeMCP: "mcp", kernel.NodeSearch: "search", kernel.NodeFetch: "fetch",
		kernel.NodeBrowser: "browser", kernel.NodeApproval: "approval",
		kernel.NodeMemory: "memory", kernel.NodeFile: "file", kernel.NodeTimer: "timer",
		kernel.NodeSchedule: "schedule", kernel.NodePrompt: "prompt",
		kernel.NodeLoop: "loop", kernel.NodeCondLoop: "condition_loop",
		kernel.NodeKnowledge: "knowledge", kernel.NodeCondition: "condition",
		kernel.NodeClassifier: "classifier", kernel.NodeCode: "code",
		kernel.NodeTemplate: "template", kernel.NodeAggregator: "aggregator",
		kernel.NodeAssigner: "assigner", kernel.NodeExtractor: "extractor",
		kernel.NodeDocExtract: "doc_extract", kernel.NodeHTTP: "http",
		kernel.NodeStart: "start", kernel.NodeEnd: "end",
		kernel.NodeDispatch: "dispatch", kernel.NodeCustom: "custom",
	}
	if len(types) != 29 || len(kernel.NodeTypes()) != 29 {
		t.Fatalf("node type count = %d/%d, want 29", len(types), len(kernel.NodeTypes()))
	}
	for got, want := range types {
		if string(got) != want || !got.Valid() {
			t.Errorf("node type %q, want %q (valid)", got, want)
		}
	}
	if kernel.NodeType("bogus").Valid() {
		t.Error("bogus node type must be invalid")
	}
	for got, want := range map[kernel.SideEffect]string{
		kernel.SideEffectReadOnly: "read_only", kernel.SideEffectWrite: "write",
		kernel.SideEffectExternal: "external", kernel.SideEffectDestructive: "destructive",
	} {
		if string(got) != want || !got.Valid() {
			t.Errorf("side effect %q, want %q", got, want)
		}
	}
	for got, want := range map[kernel.NodeStatus]string{
		kernel.NodeStatusPending: "pending", kernel.NodeStatusReady: "ready",
		kernel.NodeStatusRunning: "running", kernel.NodeStatusAwaitingApproval: "awaiting_approval",
		kernel.NodeStatusSucceeded: "succeeded", kernel.NodeStatusFailed: "failed",
		kernel.NodeStatusSkipped: "skipped", kernel.NodeStatusCancelled: "cancelled",
		kernel.NodeStatusUnknown: "unknown",
	} {
		if string(got) != want {
			t.Errorf("node status %q, want %q", got, want)
		}
	}
	for got, want := range map[kernel.WorkflowStatus]string{
		kernel.WorkflowStatusDraft: "draft", kernel.WorkflowStatusAwaitingApproval: "awaiting_approval",
		kernel.WorkflowStatusReady: "ready", kernel.WorkflowStatusRunning: "running",
		kernel.WorkflowStatusPaused: "paused", kernel.WorkflowStatusFailed: "failed",
		kernel.WorkflowStatusCompleted: "completed", kernel.WorkflowStatusCancelled: "cancelled",
	} {
		if string(got) != want {
			t.Errorf("workflow status %q, want %q", got, want)
		}
	}
	if kernel.EnvelopeOK != "ok" || kernel.EnvelopeFailed != "failed" ||
		kernel.EnvelopeNeedsApproval != "needs_approval" {
		t.Errorf("envelope statuses = %q/%q/%q", kernel.EnvelopeOK,
			kernel.EnvelopeFailed, kernel.EnvelopeNeedsApproval)
	}
}

func TestNormalizeEnvelopeStatus(t *testing.T) {
	for in, want := range map[string]string{
		"ok": "ok", "success": "ok", "succeeded": "ok", "done": "ok",
		"completed": "ok", "complete": "ok", "pass": "ok", "passed": "ok",
		"failed": "failed", "error": "failed", "fail": "failed",
		"failure": "failed", "err": "failed",
		"needs_approval": "needs_approval", "awaiting_approval": "needs_approval",
		"need_approval": "needs_approval", "pending_approval": "needs_approval",
		"approval_required": "needs_approval",
		"whatever":          "whatever", "": "",
	} {
		if got := kernel.NormalizeEnvelopeStatus(in); got != want {
			t.Errorf("NormalizeEnvelopeStatus(%q) = %q, want %q", in, got, want)
		}
	}
	e := (&kernel.Envelope{Status: "error"}).Normalize()
	if e.Status != "failed" || e.Artifacts == nil || e.Data == nil {
		t.Errorf("Normalize = %+v", e)
	}
	var nilEnv *kernel.Envelope
	if nilEnv.Normalize() != nil {
		t.Error("nil envelope Normalize must stay nil")
	}
}

// Persisted envelope JSON shape (node_runs.output_json): field
// order and nullability are part of the stored format.
func TestEnvelopeJSONShape(t *testing.T) {
	raw, err := json.Marshal(&kernel.Envelope{Status: "ok", Summary: "s"})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"status":"ok","summary":"s","artifacts":null,"data":null,"error":null}`
	if string(raw) != want {
		t.Errorf("envelope JSON = %s, want %s", raw, want)
	}
}
