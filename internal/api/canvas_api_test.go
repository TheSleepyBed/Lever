package api

import (
	"net/http"
	"strings"
	"testing"
)

func TestCanvasAPIFlow(t *testing.T) {
	resetAgentUI()
	h, dataDir := newTestServer(t)
	cookie := setupAndLogin(t, h, dataDir)

	// Empty canvas reports a fixable problem.
	rec := doReq(t, h, "GET", "/api/canvas", "", cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "empty_canvas") {
		t.Fatalf("empty canvas status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Add nodes + edge; missing param surfaces, then params fill it.
	rec = doReq(t, h, "POST", "/api/canvas/nodes",
		`{"id":"a","type":"start","name":"开始"}`, cookie)
	if rec.Code != http.StatusCreated {
		t.Fatalf("add node status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, "POST", "/api/canvas/nodes",
		`{"id":"b","type":"llm","name":"问答","objective":"回答 {{param.question}}"}`, cookie)
	if !strings.Contains(rec.Body.String(), "missing_param") {
		t.Fatalf("missing param not reported: %s", rec.Body.String())
	}
	rec = doReq(t, h, "POST", "/api/canvas/edges", `{"from":"a","to":"b"}`, cookie)
	if rec.Code != http.StatusCreated {
		t.Fatalf("add edge status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Run blocked with problems, not a bare error.
	rec = doReq(t, h, "POST", "/api/canvas/run", `{}`, cookie)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "missing_param") {
		t.Fatalf("run blocked status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, "POST", "/api/canvas/params", `{"question":"你好"}`, cookie)
	if !strings.Contains(rec.Body.String(), `"runnable":true`) {
		t.Fatalf("after params not runnable: %s", rec.Body.String())
	}
	// Patch merges inputs one level.
	rec = doReq(t, h, "PATCH", "/api/canvas/nodes/b",
		`{"inputs":{"top_k":5}}`, cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "top_k") {
		t.Fatalf("patch status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Unknown type / missing node are explicit.
	if rec = doReq(t, h, "POST", "/api/canvas/nodes", `{"type":"nope"}`, cookie); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown type status=%d", rec.Code)
	}
	if rec = doReq(t, h, "PATCH", "/api/canvas/nodes/zzz", `{"name":"x"}`, cookie); rec.Code != http.StatusNotFound {
		t.Fatalf("patch missing status=%d", rec.Code)
	}
	// Node types list.
	rec = doReq(t, h, "GET", "/api/node-types", "", cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "dispatch") {
		t.Fatalf("node-types status=%d", rec.Code)
	}
	// Delete node clears its edges.
	rec = doReq(t, h, "DELETE", "/api/canvas/nodes/b", "", cookie)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "dangling_edge") {
		t.Fatalf("delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Unauthenticated rejected.
	if rec = doReq(t, h, "GET", "/api/canvas", ""); rec.Code == http.StatusOK {
		t.Fatal("unauthenticated canvas must not succeed")
	}
}
