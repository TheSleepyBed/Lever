package api

// v0.31 second batch: an external package (subgraph) definition
// registers for review together with every definition nested
// inside it (execution.workflow.custom_nodes and inner snapshots),
// and recipe import extracts them recursively too.

import (
	"strings"
	"testing"

	"lever/internal/app/recipes"
	"lever/internal/workflow/customnode"
)

const innerTplJSON = `{"id":"inner-tpl","name":"内层模板","created_by":"user",
 "inputs":[{"name":"text","required":true}],"outputs":[{"name":"echo"}],
 "execution":{"kind":"template","prompt":"echo {{text}}"}}`

const snapTplJSON = `{"id":"snap-tpl","name":"快照模板","created_by":"user",
 "inputs":[{"name":"text","required":true}],"outputs":[{"name":"echo"}],
 "execution":{"kind":"template","prompt":"snap {{text}}"}}`

const packageDefJSON = `{"id":"greet-pkg","name":"问候包","created_by":"user",
 "category":"execution","icon":"📦",
 "inputs":[{"name":"text","required":true,"kind":"text"}],
 "outputs":[{"name":"echo","kind":"text"}],
 "params":[{"name":"style","type":"select","options":["formal","casual"],"default":"casual"}],
 "timeout_ms":30000,"retries":1,
 "execution":{"kind":"subgraph","workflow":{
   "nodes":[
     {"id":"a","type":"custom","preset":"inner-tpl",
      "config":{"custom_node_id":"inner-tpl","inputs":{}}},
     {"id":"b","type":"custom","preset":"snap-tpl",
      "config":{"custom_node_id":"snap-tpl","custom_definition":` + snapTplJSON + `}},
     {"id":"end1","type":"end","preset":"end"}],
   "edges":[{"from":"a","to":"end1"},{"from":"b","to":"end1"}],
   "custom_nodes":[` + innerTplJSON + `]}}}`

func TestImportPackageRegistersNestedPendingReview(t *testing.T) {
	h, dataDir := newTestServer(t)
	cookie := setupAndLogin(t, h, dataDir)
	rec := doReq(t, h, "POST", "/api/custom-nodes/import",
		`{"custom_nodes":[`+packageDefJSON+`]}`, cookie)
	if rec.Code != 200 {
		t.Fatalf("import package = %d %s", rec.Code, rec.Body.String())
	}
	// Outer package + workflow.custom_nodes entry + inner snapshot
	// all land in the library pending review, despite the file
	// claiming created_by=user.
	for _, id := range []string{"greet-pkg", "inner-tpl", "snap-tpl"} {
		def, err := customnode.Get(dataDir, id)
		if err != nil {
			t.Fatalf("nested %s not registered: %v (body %s)", id, err, rec.Body.String())
		}
		if def.CreatedBy != "import" || !def.NeedsReview() {
			t.Fatalf("%s provenance/review = %q needsReview=%v", id, def.CreatedBy, def.NeedsReview())
		}
	}
	if !strings.Contains(rec.Body.String(), `"pending_review":3`) {
		t.Fatalf("pending count = %s", rec.Body.String())
	}
	// Instantiate blocked until the package itself is reviewed.
	if rec := doReq(t, h, "POST", "/api/custom-nodes/greet-pkg/instantiate", "", cookie); rec.Code != 403 {
		t.Fatalf("pending package instantiate = %d %s", rec.Code, rec.Body.String())
	}
	for _, id := range []string{"greet-pkg", "inner-tpl", "snap-tpl"} {
		if rec := doReq(t, h, "POST", "/api/custom-nodes/"+id+"/approve", "", cookie); rec.Code != 200 {
			t.Fatalf("approve %s = %d %s", id, rec.Code, rec.Body.String())
		}
	}
	if rec := doReq(t, h, "POST", "/api/custom-nodes/greet-pkg/instantiate", "", cookie); rec.Code != 200 {
		t.Fatalf("approved package instantiate = %d %s", rec.Code, rec.Body.String())
	}
	// Re-import: exact hashes already known, nothing duplicated.
	rec = doReq(t, h, "POST", "/api/custom-nodes/import",
		`{"custom_nodes":[`+packageDefJSON+`]}`, cookie)
	if defs, _ := customnode.List(dataDir); len(defs) != 3 {
		t.Fatalf("library size after re-import = %d body=%s", len(defs), rec.Body.String())
	}
}

// Recipe import extracts package contents and loop-subgraph custom
// snapshots recursively into preview.custom_nodes.
func TestRecipeExtractsPackageAndLoopCustomNodes(t *testing.T) {
	recipe := `{"name":"带包","version":1,
	 "custom_nodes":[` + packageDefJSON + `],
	 "nodes":[
	   {"id":"n1","type":"custom","name":"问候包","preset":"greet-pkg",
	    "config":{"custom_node_id":"greet-pkg","custom_definition":` + packageDefJSON + `}},
	   {"id":"loop1","type":"loop","name":"循环","preset":"count",
	    "config":{"count":2,"subgraph":{"nodes":[
	      {"id":"in1","type":"custom","preset":"snap-tpl",
	       "config":{"custom_node_id":"snap-tpl","custom_definition":` + snapTplJSON + `}}],
	      "edges":[]}}}],
	 "edges":[]}`
	preview, err := recipes.Validate([]byte(recipe))
	if err != nil {
		t.Fatalf("recipes.Validate: %v", err)
	}
	ids := map[string]bool{}
	for _, d := range preview.CustomNodes {
		ids[d.ID] = true
	}
	for _, id := range []string{"greet-pkg", "inner-tpl", "snap-tpl"} {
		if !ids[id] {
			t.Fatalf("preview custom_nodes missing %s: %+v", id, preview.CustomNodes)
		}
	}
	if len(preview.CustomNodes) != 3 {
		t.Fatalf("preview custom_nodes = %d, want 3 deduped", len(preview.CustomNodes))
	}
}
