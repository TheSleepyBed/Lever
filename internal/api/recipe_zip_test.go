package api

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"lever/internal/app/recipes"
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
		Package map[string]any     `json:"package"`
		Items   []*recipes.ZipItem `json:"items"`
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
		Saved  []map[string]any   `json:"saved"`
		Failed []*recipes.ZipItem `json:"failed"`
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
	lib, err := recipes.Load(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	enc, _ := json.Marshal(lib)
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
