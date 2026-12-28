package api

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func makeZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	// Deterministic order is not required; scan sorts by path.
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

const zipRecipeA = `{"name":"甲流程","version":1,"nodes":[{"id":"n1","type":"llm","name":"规划","preset":"planner","config":{"api_key":"sk-zip-secret"}}],"edges":[]}`
const zipRecipeB = `{"name":"乙流程","version":1,"nodes":[{"id":"a","type":"http","name":"请求","config":{"url":"https://example.com","method":"GET"}}],"edges":[]}`

func TestScanRecipeZipClassifies(t *testing.T) {
	raw := makeZip(t, map[string]string{
		"pack/a.json":       zipRecipeA,
		"pack/sub/b.json":   zipRecipeB,
		"pack/broken.json":  `{"name":"坏","version":1,"nodes":[{"id":"x","type":"nope"}]}`,
		"pack/config.json":  `{"theme":"dark"}`,
		"pack/readme.md":    "# hi",
		"pack/inner.zip":    "PK\x03\x04junk",
		"__MACOSX/._a.json": "junk",
		"pack/notjson.json": `hello`,
	})
	pkg, err := scanRecipeZip(raw, "pack.zip")
	if err != nil {
		t.Fatal(err)
	}
	if pkg.OKCount != 2 || pkg.InvalidCnt != 1 || pkg.SkippedCnt != 5 {
		t.Fatalf("counts ok=%d invalid=%d skipped=%d items=%+v",
			pkg.OKCount, pkg.InvalidCnt, pkg.SkippedCnt, pkg.Items)
	}
	byPath := map[string]*recipeZipItem{}
	for _, it := range pkg.Items {
		byPath[it.Path] = it
	}
	if byPath["pack/broken.json"].Status != "invalid" ||
		byPath["pack/config.json"].Code != "not_workflow" ||
		byPath["pack/inner.zip"].Code != "nested_zip" ||
		byPath["pack/readme.md"].Code != "not_json" {
		t.Fatalf("classification wrong: %+v", pkg.Items)
	}
	// Secrets stripped by the shared validateRecipe gate.
	enc, _ := json.Marshal(byPath["pack/a.json"].Preview)
	if strings.Contains(string(enc), "sk-zip-secret") {
		t.Fatalf("secret leaked into preview: %s", enc)
	}
	if byPath["pack/a.json"].NodeCount != 1 || byPath["pack/sub/b.json"].Name != "乙流程" {
		t.Fatalf("ok items wrong: %+v", pkg.Items)
	}
}

func TestScanRecipeZipRejectsUnsafe(t *testing.T) {
	cases := map[string]map[string]string{
		"zip-slip":     {"../evil.json": zipRecipeA},
		"absolute":     {"/etc/evil.json": zipRecipeA},
		"drive":        {`C:\evil.json`: zipRecipeA},
		"backslash-up": {`a\..\..\evil.json`: zipRecipeA},
		"duplicate":    {"a.json": zipRecipeA, "A.JSON": zipRecipeB},
	}
	for name, files := range cases {
		if _, err := scanRecipeZip(makeZip(t, files), "x.zip"); err == nil {
			t.Errorf("%s: expected whole-package rejection", name)
		}
	}
	// Symlink entry.
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	hdr := &zip.FileHeader{Name: "link.json", Method: zip.Deflate}
	hdr.SetMode(fs.ModeSymlink | 0o777)
	w, _ := zw.CreateHeader(hdr)
	_, _ = w.Write([]byte("/etc/passwd"))
	_ = zw.Close()
	if _, err := scanRecipeZip(buf.Bytes(), "x.zip"); err == nil {
		t.Error("symlink: expected rejection")
	}
	// Bomb: >1MB of zeros compresses far past the ratio cap.
	bomb := makeZip(t, map[string]string{"big.json": strings.Repeat("0", 2<<20)})
	if _, err := scanRecipeZip(bomb, "x.zip"); err == nil {
		t.Error("bomb: expected rejection")
	}
	if _, err := scanRecipeZip([]byte("not a zip"), "x.zip"); err == nil {
		t.Error("garbage: expected rejection")
	}
}

func zipJSONBody(raw []byte, extra string) string {
	return `{"filename":"pack.zip","zip_base64":"` +
		base64.StdEncoding.EncodeToString(raw) + `"` + extra + `}`
}

func TestRecipeZipPreviewAndBatchSave(t *testing.T) {
	h, dataDir := newTestServer(t)
	cookie := setupAndLogin(t, h, dataDir)
	raw := makeZip(t, map[string]string{
		"a.json": zipRecipeA, "sub/b.json": zipRecipeB,
		"broken.json": `{"version":1,"nodes":[{"id":"x","type":"nope"}]}`,
		"notes.txt":   "hi",
	})

	// Preview persists nothing.
	rec := doReq(t, h, "POST", "/api/workflows/import-recipe-zip", zipJSONBody(raw, ""), cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview status=%d body=%s", rec.Code, rec.Body.String())
	}
	var prev struct {
		Package map[string]any   `json:"package"`
		Items   []*recipeZipItem `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &prev); err != nil {
		t.Fatal(err)
	}
	if prev.Package["ok_count"] != float64(2) || len(prev.Items) != 4 {
		t.Fatalf("preview = %s", rec.Body.String())
	}
	if got := listRecipes(t, h, cookie); len(got) != 0 {
		t.Fatalf("preview must not save, library=%v", got)
	}

	// Batch save selected only; broken selection reported failed.
	rec = doReq(t, h, "POST", "/api/recipes/import-zip",
		zipJSONBody(raw, `,"select":["a.json","broken.json","ghost.json"]`), cookie)
	if rec.Code != http.StatusCreated {
		t.Fatalf("save status=%d body=%s", rec.Code, rec.Body.String())
	}
	var saved struct {
		Saved  []map[string]any `json:"saved"`
		Failed []*recipeZipItem `json:"failed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &saved); err != nil {
		t.Fatal(err)
	}
	if len(saved.Saved) != 1 || len(saved.Failed) != 2 {
		t.Fatalf("saved/failed = %s", rec.Body.String())
	}
	if got := listRecipes(t, h, cookie); len(got) != 1 || got[0].Name != "甲流程" {
		t.Fatalf("library after select save = %+v", got)
	}

	// No select = all ok; name collision gets a numeric suffix.
	rec = doReq(t, h, "POST", "/api/recipes/import-zip", zipJSONBody(raw, ""), cookie)
	if rec.Code != http.StatusCreated {
		t.Fatalf("save-all status=%d body=%s", rec.Code, rec.Body.String())
	}
	names := map[string]bool{}
	for _, r := range listRecipes(t, h, cookie) {
		names[r.Name] = true
	}
	if !names["甲流程"] || !names["甲流程 2"] || !names["乙流程"] {
		t.Fatalf("library names = %v", names)
	}
	// Secret never reached disk.
	recipes, err := loadRecipes(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	enc, _ := json.Marshal(recipes)
	if strings.Contains(string(enc), "sk-zip-secret") {
		t.Fatal("secret persisted in recipe library")
	}
}

func TestRecipeZipMultipartAndRawAndAuth(t *testing.T) {
	h, dataDir := newTestServer(t)
	cookie := setupAndLogin(t, h, dataDir)
	raw := makeZip(t, map[string]string{"a.json": zipRecipeA})

	// Unauthenticated is rejected.
	if rec := doReq(t, h, "POST", "/api/workflows/import-recipe-zip", zipJSONBody(raw, "")); rec.Code == http.StatusOK {
		t.Fatal("unauthenticated zip preview must not succeed")
	}

	// Multipart upload (browser file picker shape).
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "pack.zip")
	_, _ = fw.Write(raw)
	_ = mw.Close()
	r := httptest.NewRequest("POST", "/api/workflows/import-recipe-zip", &body)
	r.Host = "127.0.0.1:8787"
	r.RemoteAddr = "127.0.0.1:54321"
	r.Header.Set("Content-Type", mw.FormDataContentType())
	r.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok_count":1`) {
		t.Fatalf("multipart preview status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Raw application/zip body.
	r = httptest.NewRequest("POST", "/api/recipes/import-zip", bytes.NewReader(raw))
	r.Host = "127.0.0.1:8787"
	r.RemoteAddr = "127.0.0.1:54321"
	r.Header.Set("Content-Type", "application/zip")
	r.AddCookie(cookie)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusCreated {
		t.Fatalf("raw zip save status=%d body=%s", rec.Code, rec.Body.String())
	}
}
