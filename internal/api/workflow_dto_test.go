package api

import (
	"testing"
	"time"

	"lever/internal/state"
)

// Node run timing must reach the canvas DTO so the params panel can
// show elapsed time (the node card itself never shows it).
func TestWorkflowDTOCarriesNodeTiming(t *testing.T) {
	start := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	finish := start.Add(65 * time.Second)
	wf := &state.Workflow{ID: "wf1", Title: "t",
		Nodes: []state.Node{{ID: "n1", Type: "llm", Goal: "g"}}}
	runs := []*state.NodeRun{{NodeID: "n1", Status: state.NodeStatusSucceeded,
		StartedAt: &start, FinishedAt: &finish}}
	dto := workflowDTOWithRuns(wf, runs)
	nodes, ok := dto["nodes"].([]any)
	if !ok || len(nodes) != 1 {
		t.Fatalf("nodes = %#v", dto["nodes"])
	}
	node, ok := nodes[0].(map[string]any)
	if !ok {
		t.Fatalf("node = %#v", nodes[0])
	}
	if node["started_at"] != start.Format(time.RFC3339) {
		t.Errorf("started_at = %v", node["started_at"])
	}
	if node["finished_at"] != finish.Format(time.RFC3339) {
		t.Errorf("finished_at = %v", node["finished_at"])
	}
	if node["duration_ms"] != int64(65000) {
		t.Errorf("duration_ms = %v (%T)", node["duration_ms"], node["duration_ms"])
	}
}
