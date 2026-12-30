package customnodes

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

const importDef = `{
  "name": "价格格式化", "description": "把金额格式化成带千分位的文本",
  "inputs": [{"name": "amount", "label": "金额", "type": "number", "required": true}],
  "outputs": [{"name": "formatted"}],
  "execution": {"kind": "code", "language": "python",
    "code": "import sys, json\nprint(json.dumps({'formatted': 'x'}))"}
}`

func TestDecodeDefinitionStripsServerOwned(t *testing.T) {
	body := `{"custom_node":` + strings.Replace(importDef, `"name"`,
		`"version": 9, "hash": "sha256:x", "approved_hash": "sha256:x", "name"`, 1) + `}`
	def, err := DecodeDefinition([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if def.Version != 0 || def.Hash != "" || def.ApprovedHash != "" {
		t.Fatalf("server-owned fields survived: %+v", def)
	}
	if Actor(true) != "agent" || Actor(false) != "user" ||
		ImportSource(true) != "agent" || ImportSource(false) != "import" {
		t.Fatal("provenance mapping mismatch")
	}
}

func TestImportPayloadDispatch(t *testing.T) {
	svc := &Service{DataDir: t.TempDir()}

	// Plain definition JSON: pending review, counted.
	out, ierr := svc.ImportPayload([]byte(importDef), "import", false)
	if ierr != nil || out.Imported != 1 || out.Pending != 1 ||
		len(out.Results) != 1 || out.Results[0].Status != "pending_review" {
		t.Fatalf("plain json: %+v %v", out, ierr)
	}
	// Same definition again: not re-imported (the library reports
	// the name conflict per item; counts stay zero).
	out, ierr = svc.ImportPayload([]byte(importDef), "import", false)
	if ierr != nil || out.Imported != 0 || out.Pending != 0 ||
		out.Results[0].Status != "error" {
		t.Fatalf("duplicate: %+v %v", out, ierr)
	}
	// Bad JSON keeps its code/message shape.
	if _, ierr = svc.ImportPayload([]byte(`{nope`), "import", false); ierr == nil ||
		ierr.Code != "bad_json" || !strings.HasPrefix(ierr.Msg, "请求体不是合法的自定义节点 JSON：") {
		t.Fatalf("bad json: %+v", ierr)
	}
	// Over the 100 cap (plain JSON branch only).
	many := "[" + strings.Repeat(importDef+",", 100) + importDef + "]"
	if _, ierr = svc.ImportPayload([]byte(many), "import", false); ierr == nil ||
		ierr.Code != "custom_node_too_many" {
		t.Fatalf("too many: %+v", ierr)
	}
	// Multipart single JSON file (zipShape, not PK).
	svc2 := &Service{DataDir: t.TempDir()}
	out, ierr = svc2.ImportPayload([]byte(importDef), "agent", true)
	if ierr != nil || out.Imported != 1 {
		t.Fatalf("multipart json: %+v %v", out, ierr)
	}
	// Base64 zip envelope.
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	fw, _ := zw.Create("node.json")
	_, _ = fw.Write([]byte(importDef))
	_ = zw.Close()
	env, _ := json.Marshal(map[string]string{
		"zip_base64": base64.StdEncoding.EncodeToString(buf.Bytes())})
	svc3 := &Service{DataDir: t.TempDir()}
	out, ierr = svc3.ImportPayload(env, "import", false)
	if ierr != nil || out.Imported != 1 || out.Results[0].Path != "node.json" {
		t.Fatalf("base64 zip: %+v %v", out, ierr)
	}
	// Corrupt zip keeps the zip-invalid code.
	if _, ierr = svc3.ImportPayload([]byte("PKgarbage"), "import", true); ierr == nil ||
		ierr.Code != "custom_node_zip_invalid" {
		t.Fatalf("corrupt zip: %+v", ierr)
	}
}
