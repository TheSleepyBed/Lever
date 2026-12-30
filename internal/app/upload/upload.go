// Package upload is the shared application-layer normalization
// for zip import requests (migration M3): the three request
// shapes every zip endpoint accepts —
//
//	multipart/form-data   file=<zip> [, select=<json array|comma list>]
//	application/zip       raw zip bytes (?select=a.json,b.json)
//	application/json      {filename, zip_base64|content_base64,
//	                       select:[paths], names:{path:name}}
//
// The multipart/raw byte reading itself is HTTP decoding and stays
// in the api layer; the envelope decoding, select parsing and
// size verdicts live here so recipes and customnodes share one
// implementation. It cannot live in app/recipes: recipes already
// depends on app/customnodes (bundled registration), so
// customnodes calling back into recipes would be an import cycle.
package upload

import (
	"encoding/base64"
	"encoding/json"
	"strings"

	"lever/internal/infrastructure/errcode"
	"lever/internal/infrastructure/zipguard"
)

// ZipRequest is the JSON-envelope shape (also the normalized
// result of the multipart/raw shapes: Filename/Select/Names).
type ZipRequest struct {
	Filename      string            `json:"filename"`
	ZipBase64     string            `json:"zip_base64"`
	ContentBase64 string            `json:"content_base64"`
	Select        []string          `json:"select"`
	Names         map[string]string `json:"names"`
}

// Error is a normalization failure carrying the exact HTTP
// status, error code and message the handlers always returned;
// the api layer only writes it out.
type Error struct {
	Status int
	Code   string
	Msg    string
}

func (e *Error) Error() string { return e.Msg }

// HasBase64 reports whether a JSON body carries a base64 zip
// payload (untrimmed, exactly as the custom-node import dispatch
// always probed it before normalizing).
func HasBase64(body []byte) bool {
	var env ZipRequest
	return json.Unmarshal(body, &env) == nil &&
		(env.ZipBase64 != "" || env.ContentBase64 != "")
}

// DecodeEnvelope decodes the JSON {zip_base64} envelope into zip
// bytes plus the request fields. A data-URL prefix is tolerated;
// the decoded zip must be non-empty and within zipguard.MaxBytes.
func DecodeEnvelope(body []byte) ([]byte, *ZipRequest, *Error) {
	req := &ZipRequest{}
	if err := json.Unmarshal(body, req); err != nil {
		return nil, nil, &Error{Status: 400, Code: errcode.BadJSON,
			Msg: "请求体须为 JSON {zip_base64}, multipart file, 或 application/zip 原始字节"}
	}
	b64 := strings.TrimSpace(req.ZipBase64)
	if b64 == "" {
		b64 = strings.TrimSpace(req.ContentBase64)
	}
	if i := strings.Index(b64, ";base64,"); i >= 0 { // data URL
		b64 = b64[i+len(";base64,"):]
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(raw) == 0 {
		return nil, nil, &Error{Status: 400, Code: errcode.RecipeZipBadBase64,
			Msg: "zip_base64 不是合法 base64 或为空"}
	}
	if len(raw) > zipguard.MaxBytes {
		return nil, nil, &Error{Status: 400, Code: errcode.RecipeZipTooLarge,
			Msg: "zip 包超过 20MB 上限，已拒绝"}
	}
	return raw, req, nil
}

// ParseSelectField parses a select form/query value: a JSON array
// or a comma-separated list.
func ParseSelectField(v string) []string {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	var arr []string
	if json.Unmarshal([]byte(v), &arr) == nil {
		return arr
	}
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
