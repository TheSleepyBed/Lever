package upload

import (
	"encoding/base64"
	"testing"
)

func TestDecodeEnvelope(t *testing.T) {
	raw := []byte("PK\x03\x04zip-bytes")
	b64 := base64.StdEncoding.EncodeToString(raw)
	for _, body := range []string{
		`{"filename":"a.zip","zip_base64":"` + b64 + `","select":["x.json"]}`,
		`{"content_base64":"data:application/zip;base64,` + b64 + `"}`,
	} {
		got, req, uerr := DecodeEnvelope([]byte(body))
		if uerr != nil {
			t.Fatalf("DecodeEnvelope(%s): %v", body, uerr)
		}
		if string(got) != string(raw) || req == nil {
			t.Fatalf("DecodeEnvelope(%s) = %q, %+v", body, got, req)
		}
	}
	if _, _, uerr := DecodeEnvelope([]byte(`{"zip_base64":"!!!"}`)); uerr == nil ||
		uerr.Code != "recipe_zip_bad_base64" || uerr.Status != 400 {
		t.Fatalf("bad base64: %+v", uerr)
	}
	if _, _, uerr := DecodeEnvelope([]byte(`not json`)); uerr == nil || uerr.Code != "bad_json" {
		t.Fatalf("bad json: %+v", uerr)
	}
	if !HasBase64([]byte(`{"zip_base64":"x"}`)) || HasBase64([]byte(`{"custom_nodes":[]}`)) {
		t.Fatal("HasBase64 probe mismatch")
	}
}

func TestParseSelectField(t *testing.T) {
	if got := ParseSelectField(`["a.json","b.json"]`); len(got) != 2 || got[0] != "a.json" {
		t.Fatalf("json array: %v", got)
	}
	if got := ParseSelectField(" a.json, b.json ,,"); len(got) != 2 || got[1] != "b.json" {
		t.Fatalf("comma list: %v", got)
	}
	if got := ParseSelectField("  "); got != nil {
		t.Fatalf("empty: %v", got)
	}
}
