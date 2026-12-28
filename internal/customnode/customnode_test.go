package customnode

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func promptDef() *Definition {
	return &Definition{
		Name: "一句话总结", Description: "总结文本", CreatedBy: "agent",
		Inputs:  []Field{{Name: "text", Type: "text", Required: true}},
		Outputs: []Port{{Name: "summary"}},
		Execution: Execution{Kind: KindPrompt, Role: "writer",
			Prompt: "总结：{{text}}"},
	}
}

func TestCreateGetListUpdateDeletePersist(t *testing.T) {
	dir := t.TempDir()
	created, err := Create(dir, promptDef())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(created.ID, "cn_") || created.Version != 1 ||
		!strings.HasPrefix(created.Hash, "sha256:") {
		t.Fatalf("created = %+v", created)
	}
	// Persisted 0600 and readable by a fresh load.
	fi, err := os.Stat(filepath.Join(dir, FileName))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("file perm = %v, err = %v", fi.Mode().Perm(), err)
	}
	got, err := Get(dir, created.ID)
	if err != nil || got.Name != "一句话总结" || got.Hash != created.Hash {
		t.Fatalf("get = %+v, err = %v", got, err)
	}
	list, err := List(dir)
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %v, err = %v", list, err)
	}
	// Duplicate name (case-insensitive) and duplicate id conflict.
	dup := promptDef()
	if _, err := Create(dir, dup); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate name err = %v", err)
	}
	// Update bumps version + hash, keeps id/created_at.
	upd := promptDef()
	upd.Execution.Prompt = "用两句话总结：{{text}}"
	updated, err := Update(dir, created.ID, upd)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Version != 2 || updated.Hash == created.Hash ||
		!updated.CreatedAt.Equal(created.CreatedAt) {
		t.Fatalf("updated = %+v", updated)
	}
	// Caller-chosen slug id (agent-defined).
	slug := promptDef()
	slug.ID, slug.Name = "price-format", "价格格式化"
	if _, err := Create(dir, slug); err != nil {
		t.Fatal(err)
	}
	if err := Delete(dir, created.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := Get(dir, created.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get after delete err = %v", err)
	}
	if err := Delete(dir, created.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete err = %v", err)
	}
}

func TestValidationRejectsBadDefinitions(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Definition)
		code   string
	}{
		{"no name", func(d *Definition) { d.Name = " " }, "custom_node_name_required"},
		{"bad id", func(d *Definition) { d.ID = "Bad ID" }, "custom_node_bad_id"},
		{"no outputs", func(d *Definition) { d.Outputs = nil }, "custom_node_no_outputs"},
		{"dup output", func(d *Definition) { d.Outputs = []Port{{Name: "a"}, {Name: "a"}} }, "custom_node_duplicate_output"},
		{"bad input name", func(d *Definition) { d.Inputs[0].Name = "1text" }, "custom_node_bad_input"},
		{"reserved input", func(d *Definition) { d.Inputs[0].Name = "objective" }, "custom_node_reserved_input"},
		{"bad kind", func(d *Definition) { d.Execution.Kind = "shell" }, "custom_node_bad_kind"},
		{"missing prompt", func(d *Definition) { d.Execution.Prompt = "" }, "custom_node_missing_prompt"},
		{"mixed payload", func(d *Definition) { d.Execution.Code = "print(1)" }, "custom_node_mixed_execution"},
		{"bad role", func(d *Definition) { d.Execution.Role = "boss" }, "custom_node_bad_role"},
		{"code bad lang", func(d *Definition) {
			d.Execution = Execution{Kind: KindCode, Language: "ruby", Code: "puts 1"}
		}, "custom_node_bad_language"},
		{"http secret header", func(d *Definition) {
			d.Execution = Execution{Kind: KindHTTP, Method: "GET", URL: "https://example.com",
				Headers: map[string]string{"Authorization": "Bearer x"}}
		}, "custom_node_secret_header"},
		{"http url credentials", func(d *Definition) {
			d.Execution = Execution{Kind: KindHTTP, URL: "https://u:p@example.com"}
		}, "custom_node_url_credentials"},
		{"http bad method", func(d *Definition) {
			d.Execution = Execution{Kind: KindHTTP, Method: "FETCH", URL: "https://example.com"}
		}, "custom_node_bad_method"},
	}
	for _, tc := range cases {
		d := promptDef()
		tc.mutate(d)
		d.Normalize()
		err := d.Validate()
		var ve *ValidationError
		if !errors.As(err, &ve) || ve.Code != tc.code {
			t.Errorf("%s: err = %v, want code %s", tc.name, err, tc.code)
		}
	}
}

func TestShorthandInputsOutputsAndInstantiate(t *testing.T) {
	var d Definition
	raw := `{"name":"回声","inputs":["text"],"outputs":["echo","len"],
		"execution":{"kind":"code","language":"python","code":"print(1)"}}`
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		t.Fatal(err)
	}
	d.Normalize()
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	if d.Inputs[0].Name != "text" || d.Outputs[1].Name != "len" {
		t.Fatalf("shorthand not normalized: %+v", d)
	}
	d.ID = "echo-node"
	d.Hash = d.ComputeHash()
	node := d.Instantiate()
	if node["type"] != "custom" || node["preset"] != "echo-node" {
		t.Fatalf("instantiate = %v", node)
	}
	outs, _ := node["outputs"].([]string)
	if len(outs) != 2 || outs[0] != "echo" {
		t.Fatalf("outputs = %v", node["outputs"])
	}
	cfg := node["config"].(map[string]any)
	snap, err := FromSnapshot(cfg["custom_definition"])
	if err != nil || snap.ComputeHash() != d.Hash {
		t.Fatalf("snapshot roundtrip: %v %v", snap, err)
	}
	if KindOfSnapshot(cfg["custom_definition"]) != KindCode {
		t.Fatal("KindOfSnapshot != code")
	}
	if d.SideEffect() != "external" || promptDef().SideEffect() != "read_only" {
		t.Fatal("SideEffect mapping wrong")
	}
}

func TestCorruptLibraryIsNotCleared(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte("{nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := List(dir); err == nil {
		t.Fatal("corrupt library must error")
	}
	raw, _ := os.ReadFile(filepath.Join(dir, FileName))
	if string(raw) != "{nope" {
		t.Fatal("corrupt library was overwritten")
	}
}

func TestCoerceValue(t *testing.T) {
	if v, err := CoerceValue(Field{Name: "n", Type: "number"}, "3.5"); err != nil || v != 3.5 {
		t.Fatalf("number coerce = %v %v", v, err)
	}
	if _, err := CoerceValue(Field{Name: "n", Type: "number"}, "abc"); err == nil {
		t.Fatal("bad number accepted")
	}
	if v, err := CoerceValue(Field{Name: "b", Type: "boolean"}, "true"); err != nil || v != true {
		t.Fatalf("bool coerce = %v %v", v, err)
	}
	if v, err := CoerceValue(Field{Name: "j", Type: "json"}, `{"a":1}`); err != nil || v == nil {
		t.Fatalf("json coerce = %v %v", v, err)
	}
}
