package api

// v0.31 node update: owner-created definitions need no approval;
// external ones (file/zip/workflow/agent) review once; exact-hash
// duplicates are not re-reviewed; zip batch import; workflow
// recipes bundle custom_nodes.

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"lever/internal/app/recipes"
	"lever/internal/workflow/customnode"
)

const importDefJSON = `{"id":"fmt-price","name":"价格格式化","created_by":"user",
 "inputs":[{"name":"text","type":"text","required":true}],
 "outputs":[{"name":"result"}],
 "execution":{"kind":"prompt","role":"writer","prompt":"格式化 {{text}}"}}`

func TestCustomImportOwnerFileStillPendingReview(t *testing.T) {
	h, dataDir := newTestServer(t)
	cookie := setupAndLogin(t, h, dataDir)
	rec := doReq(t, h, "POST", "/api/custom-nodes/import",
		`{"custom_nodes":[`+importDefJSON+`]}`, cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"pending_review"`) {
		t.Fatalf("import = %d %s", rec.Code, rec.Body.String())
	}
	def, err := customnode.Get(dataDir, "fmt-price")
	if err != nil || def.CreatedBy != "import" || !def.NeedsReview() {
		t.Fatalf("imported def = %+v err=%v", def, err)
	}
	// Instantiate blocked until review, allowed after.
	if rec := doReq(t, h, "POST", "/api/custom-nodes/fmt-price/instantiate", "", cookie); rec.Code != http.StatusForbidden {
		t.Fatalf("pending instantiate = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, "POST", "/api/custom-nodes/fmt-price/approve", "", cookie); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, "POST", "/api/custom-nodes/fmt-price/instantiate", "", cookie); rec.Code != http.StatusOK {
		t.Fatalf("approved instantiate = %d %s", rec.Code, rec.Body.String())
	}
	// Re-import same definition: existing_approved, no duplicate.
	rec = doReq(t, h, "POST", "/api/custom-nodes/import",
		`{"custom_nodes":[`+importDefJSON+`]}`, cookie)
	if !strings.Contains(rec.Body.String(), `"existing_approved"`) {
		t.Fatalf("re-import = %s", rec.Body.String())
	}
	if defs, _ := customnode.List(dataDir); len(defs) != 1 {
		t.Fatalf("library size = %d, want 1", len(defs))
	}
}

func TestCustomImportZipBatch(t *testing.T) {
	h, dataDir := newTestServer(t)
	cookie := setupAndLogin(t, h, dataDir)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range map[string]string{
		"a.json":     importDefJSON,
		"sub/b.json": `{"custom_nodes":[{"id":"upper","name":"大写","inputs":["text"],"outputs":["result"],"execution":{"kind":"prompt","prompt":"大写 {{text}}"}}]}`,
		"readme.txt": "hello",
	} {
		fw, _ := zw.Create(name)
		_, _ = fw.Write([]byte(body))
	}
	_ = zw.Close()
	req := httptest.NewRequest("POST", "/api/custom-nodes/import", bytes.NewReader(buf.Bytes()))
	req.Header.Set("Content-Type", "application/zip")
	req.Host = "127.0.0.1:8787"
	req.RemoteAddr = "127.0.0.1:54321"
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("zip import = %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Imported      int `json:"imported"`
		PendingReview int `json:"pending_review"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Imported != 2 || out.PendingReview != 2 {
		t.Fatalf("zip import counts = %+v body=%s", out, rec.Body.String())
	}
	if defs, _ := customnode.List(dataDir); len(defs) != 2 {
		t.Fatalf("library size = %d, want 2", len(defs))
	}
}

func TestRecipeBundlesCustomNodes(t *testing.T) {
	recipe := `{"name":"带自定义节点","version":1,
	 "custom_nodes":[` + importDefJSON + `],
	 "nodes":[{"id":"n1","type":"custom","name":"格式化","preset":"fmt-price",
	   "config":{"custom_node_id":"fmt-price","custom_definition":` + importDefJSON + `}}],
	 "edges":[]}`
	preview, err := recipes.Validate([]byte(recipe))
	if err != nil {
		t.Fatalf("recipes.Validate: %v", err)
	}
	if len(preview.CustomNodes) != 1 || preview.CustomNodes[0].ID != "fmt-price" {
		t.Fatalf("preview custom_nodes = %+v", preview.CustomNodes)
	}
	// Hash is provenance-independent: owner copy == imported copy.
	own := *preview.CustomNodes[0]
	own.CreatedBy = "user"
	imp := *preview.CustomNodes[0]
	imp.CreatedBy = "import"
	if own.ComputeHash() != imp.ComputeHash() {
		t.Fatal("hash must not depend on created_by")
	}
	if !own.IsApproved() || !imp.NeedsReview() {
		t.Fatal("own def must be approval-free, imported must need review")
	}
}

// Regression: saving a recipe that bundles custom_nodes via
// POST /api/recipes must register them pending review — before
// this, only zip batch import did, so GET /api/custom-nodes stayed
// empty after a single-recipe import.
func TestSaveRecipeRegistersBundledCustomNodesPending(t *testing.T) {
	h, dataDir := newTestServer(t)
	cookie := setupAndLogin(t, h, dataDir)
	recipe := `{"name":"导入图片工作流","recipe":{"name":"导入图片工作流","version":1,` +
		`"custom_nodes":[` + importDefJSON + `],` +
		`"nodes":[{"id":"n1","type":"custom","name":"格式化","preset":"fmt-price",` +
		`"config":{"custom_node_id":"fmt-price","custom_definition":` + importDefJSON + `}}],` +
		`"edges":[]}}`
	rec := doReq(t, h, "POST", "/api/recipes", recipe, cookie)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"pending_review"`) {
		t.Fatalf("save recipe = %d %s", rec.Code, rec.Body.String())
	}
	def, err := customnode.Get(dataDir, "fmt-price")
	if err != nil || def.CreatedBy != "import" || !def.NeedsReview() {
		t.Fatalf("bundled def after save = %+v err=%v", def, err)
	}
	rec = doReq(t, h, "GET", "/api/custom-nodes", "", cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"fmt-price"`) {
		t.Fatalf("custom-nodes list = %d %s", rec.Code, rec.Body.String())
	}
	// Saving the same recipe again must not duplicate or re-review.
	rec = doReq(t, h, "POST", "/api/recipes", recipe, cookie)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"existing_pending"`) {
		t.Fatalf("re-save recipe = %d %s", rec.Code, rec.Body.String())
	}
	if defs, _ := customnode.List(dataDir); len(defs) != 1 {
		t.Fatalf("library size = %d, want 1", len(defs))
	}
}
