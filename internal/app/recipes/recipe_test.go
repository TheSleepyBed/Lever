package recipes

import (
	"encoding/json"
	"strings"
	"testing"
)

const goodRecipe = `{
  "name": "workflow", "version": 1,
  "nodes": [
    {"id":"n1","type":"llm","name":"规划","x":40,"y":160,"objective":"拆任务","preset":"planner",
     "config":{"api_key":"sk-should-not-survive","approved":true,"nested":{"token":"x","keep":1}},"exposed":true},
    {"id":"n2","type":"http","name":"请求","x":340,"y":160,"objective":"https://example.com",
     "config":{"url":"https://example.com","method":"GET","headers":"Authorization: Bearer abc"},
     "permissions":["write"],"side_effect":"read_only","status":"succeeded"}
  ],
  "edges": [{"from":"n1","to":"n2","kind":"text"}],
  "models": ["qwen"], "dependencies": [{"name":"demo-skill","version":"v1"}]
}`

func TestValidateRecipeStripsSecretsAndReserved(t *testing.T) {
	p, err := Validate([]byte(goodRecipe))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Nodes) != 2 || len(p.Edges) != 1 || p.Version != 1 {
		t.Fatalf("preview = %+v", p)
	}
	raw, _ := json.Marshal(p.Nodes) // stripped paths legitimately name the keys
	for _, banned := range []string{"sk-should-not-survive", "Bearer abc", "approved", "api_key", "permissions", "side_effect", "succeeded"} {
		if strings.Contains(string(raw), banned) {
			t.Errorf("preview still contains %q: %s", banned, raw)
		}
	}
	// Authorization header value is inside a string, not a key: the
	// headers field itself is not a secret key name, but the whole
	// point is key-based stripping; assert stripped paths recorded.
	joined := strings.Join(p.Stripped, ",")
	for _, want := range []string{"api_key", "approved", "nested.token", "permissions"} {
		if !strings.Contains(joined, want) {
			t.Errorf("stripped %q missing %q", joined, want)
		}
	}
	if p.Nodes[0]["status"] != "queued" {
		t.Errorf("status not reset: %v", p.Nodes[0]["status"])
	}
}

func TestValidateRecipeRejects(t *testing.T) {
	cases := map[string]string{
		`{"version":2,"nodes":[{"id":"a","type":"llm"}]}`:                                   "recipe_version_unsupported",
		`{"version":1,"nodes":[{"id":"a","type":"nope"}]}`:                                  "recipe_unknown_node_type",
		`{"version":1,"nodes":[{"id":"a","type":"llm"},{"id":"a","type":"llm"}]}`:           "recipe_duplicate_node",
		`{"version":1,"nodes":[{"id":"a","type":"llm"}],"edges":[{"from":"a","to":"zzz"}]}`: "recipe_dangling_edge",
		`{"version":1,"nodes":[{"id":"a","type":"llm"}],"edges":[{"from":"a","to":"a"}]}`:   "recipe_bad_edge",
		`{"version":1,"nodes":[]}`: "recipe_no_nodes",
		`not json`:                 "recipe_bad_json",
		``:                         "recipe_empty",
		// cycle a->b->a fails the DAG gate
		`{"version":1,"nodes":[{"id":"a","type":"llm","preset":"planner"},{"id":"b","type":"llm","preset":"planner"}],
		  "edges":[{"from":"a","to":"b"},{"from":"b","to":"a"}]}`: "recipe_invalid",
		// unknown preset fails policy gate
		`{"version":1,"nodes":[{"id":"a","type":"tool","preset":"rm_rf_everything"}]}`: "recipe_invalid",
		// subgraph unknown type
		`{"version":1,"nodes":[{"id":"l","type":"loop","preset":"count","config":{"count":2,
		  "subgraph":{"nodes":[{"id":"i","type":"nope"}],"edges":[]}}}]}`: "recipe_unknown_node_type",
	}
	for raw, code := range cases {
		_, err := Validate([]byte(raw))
		re, ok := err.(*Error)
		if !ok || re.Code != code {
			t.Errorf("Validate(%s) err = %v; want code %s", raw, err, code)
		}
	}
}

func TestValidateRecipeWrappersAndDefaults(t *testing.T) {
	for _, raw := range []string{
		`{"recipe":{"version":1,"nodes":[{"type":"llm","preset":"planner"}]}}`,
		`{"workflow":{"nodes":[{"type":"llm","preset":"planner"}]}}`, // no version -> warning
	} {
		p, err := Validate([]byte(raw))
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		if p.Nodes[0]["id"] != "n1" {
			t.Errorf("auto id = %v", p.Nodes[0]["id"])
		}
		if len(p.Warnings) == 0 {
			t.Error("expected warnings for missing version/id")
		}
	}
}

func TestValidateRecipeTemplateDependsOnEdges(t *testing.T) {
	raw := `{"name":"tpl","nodes":[
		{"id":"a","type":"file","goal":"in"},
		{"id":"b","type":"aggregator","goal":"merge","depends_on":["a"]}]}`
	p, err := Validate([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Edges) != 1 || p.Edges[0]["from"] != "a" || p.Edges[0]["to"] != "b" {
		t.Errorf("depends_on edges = %v", p.Edges)
	}
	if p.Nodes[1]["name"] != "b" {
		t.Errorf("name fallback = %v", p.Nodes[1]["name"])
	}
}

func TestValidateRecipePreservesTemplateParams(t *testing.T) {
	raw := `{"name":"tpl","params":[
	  {"name":"question","label":"要查的问题","type":"string","required":true},
	  {"name":"top_k","label":"召回条数","type":"int","default":5}],
	 "nodes":[{"id":"s","type":"start","preset":"start","inputs":{"question":"{{param.question}}"}},
	          {"id":"e","type":"end","preset":"end","depends_on":["s"]}],
	 "edges":[{"from":"s","to":"e","kind":"text","sourceHandle":"text","targetHandle":"text"}]}`
	p, err := Validate([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Params) != 2 || !p.Params[0].Required || p.Params[0].Label != "要查的问题" {
		t.Fatalf("params not preserved: %+v", p.Params)
	}
	if p.Edges[0]["targetHandle"] != "text" || p.Edges[0]["sourceHandle"] != "text" {
		t.Fatalf("edge handles dropped: %+v", p.Edges[0])
	}
}

func TestValidateRecipeTypedPortsAreNotBranches(t *testing.T) {
	raw := `{"name":"t","nodes":[
	  {"id":"a","type":"llm","preset":"fast","objective":"x"},
	  {"id":"b","type":"end","preset":"end"}],
	 "edges":[{"from":"a","to":"b","kind":"envelope","sourceHandle":"envelope","targetHandle":"envelope"}]}`
	p, err := Validate([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if _, has := p.Edges[0]["branch"]; has {
		t.Fatalf("typed port became branch gate: %+v", p.Edges[0])
	}
	if p.Edges[0]["sourceHandle"] != "envelope" {
		t.Fatalf("sourceHandle lost: %+v", p.Edges[0])
	}
}

// P2-7: secrets inside string values are scrubbed, not just secret keys.
func TestStripRecipeSecretValues(t *testing.T) {
	var stripped []string
	v := stripRecipeValue(map[string]any{
		"code":   "h={'Authorization':'Bearer abcdefgh12345678'}; k='sk-1234567890abcdefghij'",
		"url":    "https://user:pass123@example.com/x?api_key=zzz123&ok=1",
		"author": "someone",
		"auth":   "x",
	}, "nodes[0]", &stripped).(map[string]any)
	joined := v["code"].(string) + v["url"].(string)
	for _, leak := range []string{"abcdefgh12345678", "sk-1234567890", "pass123", "zzz123"} {
		if strings.Contains(joined, leak) {
			t.Fatalf("secret value leaked: %q in %q", leak, joined)
		}
	}
	if v["author"] != "someone" {
		t.Fatal("author field must not be stripped")
	}
	if _, ok := v["auth"]; ok {
		t.Fatal("auth key must be stripped")
	}
}
