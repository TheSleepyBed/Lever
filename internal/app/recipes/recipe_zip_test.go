package recipes

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io/fs"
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
	pkg, err := ScanZip(raw, "pack.zip")
	if err != nil {
		t.Fatal(err)
	}
	if pkg.OKCount != 2 || pkg.InvalidCnt != 1 || pkg.SkippedCnt != 5 {
		t.Fatalf("counts ok=%d invalid=%d skipped=%d items=%+v",
			pkg.OKCount, pkg.InvalidCnt, pkg.SkippedCnt, pkg.Items)
	}
	byPath := map[string]*ZipItem{}
	for _, it := range pkg.Items {
		byPath[it.Path] = it
	}
	if byPath["pack/broken.json"].Status != "invalid" ||
		byPath["pack/config.json"].Code != "not_workflow" ||
		byPath["pack/inner.zip"].Code != "nested_zip" ||
		byPath["pack/readme.md"].Code != "not_json" {
		t.Fatalf("classification wrong: %+v", pkg.Items)
	}
	// Secrets stripped by the shared Validate gate.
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
		if _, err := ScanZip(makeZip(t, files), "x.zip"); err == nil {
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
	if _, err := ScanZip(buf.Bytes(), "x.zip"); err == nil {
		t.Error("symlink: expected rejection")
	}
	// Bomb: >1MB of zeros compresses far past the ratio cap.
	bomb := makeZip(t, map[string]string{"big.json": strings.Repeat("0", 2<<20)})
	if _, err := ScanZip(bomb, "x.zip"); err == nil {
		t.Error("bomb: expected rejection")
	}
	if _, err := ScanZip([]byte("not a zip"), "x.zip"); err == nil {
		t.Error("garbage: expected rejection")
	}
}
