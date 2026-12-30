package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"lever/internal/app/recipes"
	"lever/internal/infrastructure/config"
	"lever/internal/observability/obs"
)

// goodRecipe is the shared import fixture (same literal as the
// application-layer test in internal/app/recipes).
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

// libRecipe carries secrets in a node config, a header line and a
// dependency entry; none of the values may ever reach disk.
const libRecipe = `{
  "name": "库配方", "version": 1,
  "nodes": [
    {"id":"n1","type":"llm","name":"规划","x":40,"y":160,"objective":"拆任务","preset":"planner",
     "config":{"api_key":"sk-node-secret","approved":true},"exposed":true},
    {"id":"n2","type":"http","name":"请求","x":340,"y":160,"objective":"https://example.com",
     "config":{"url":"https://example.com","method":"GET","headers":"Authorization: Bearer header-secret"},
     "permissions":["write"],"side_effect":"read_only"}
  ],
  "edges": [{"from":"n1","to":"n2","kind":"text"}],
  "models": ["qwen"],
  "dependencies": [{"name":"demo-skill","api_key":"dep-secret-value","nested":{"token":"dep-token-value"}}]
}`

type recipeMetaJSON struct {
	ID        string           `json:"id"`
	Name      string           `json:"name"`
	NodeCount int              `json:"node_count"`
	EdgeCount int              `json:"edge_count"`
	CreatedAt string           `json:"created_at"`
	UpdatedAt string           `json:"updated_at"`
	Preview   *recipes.Preview `json:"preview"`
}

func recipesServer(t *testing.T) (http.Handler, string, *http.Cookie) {
	t.Helper()
	h, dataDir := newTestServer(t)
	return h, dataDir, setupAndLogin(t, h, dataDir)
}

func decodeRecipe(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int) recipeMetaJSON {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d, body=%s", rec.Code, wantStatus, rec.Body.String())
	}
	var body struct {
		OK     bool           `json:"ok"`
		Recipe recipeMetaJSON `json:"recipe"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || !body.OK {
		t.Fatalf("bad recipe response: err=%v body=%s", err, rec.Body.String())
	}
	return body.Recipe
}

func listRecipes(t *testing.T, h http.Handler, c *http.Cookie) []recipeMetaJSON {
	t.Helper()
	rec := doReq(t, h, "GET", "/api/recipes", "", c)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		OK      bool             `json:"ok"`
		Recipes []recipeMetaJSON `json:"recipes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || !body.OK {
		t.Fatalf("bad list response: err=%v body=%s", err, rec.Body.String())
	}
	if body.Recipes == nil {
		t.Fatalf("recipes must be [] not null: %s", rec.Body.String())
	}
	return body.Recipes
}

func createRecipe(t *testing.T, h http.Handler, c *http.Cookie, body string) recipeMetaJSON {
	t.Helper()
	return decodeRecipe(t, doReq(t, h, "POST", "/api/recipes", body, c), http.StatusCreated)
}

func TestRecipesCRUDRenameUpdateDelete(t *testing.T) {
	h, _, cookie := recipesServer(t)

	// Auth required.
	if rec := doReq(t, h, "GET", "/api/recipes", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth list status = %d, want 401", rec.Code)
	}
	if got := listRecipes(t, h, cookie); len(got) != 0 {
		t.Fatalf("empty library = %v", got)
	}

	// Create with explicit name (recipe object form).
	a := createRecipe(t, h, cookie, `{"name":"配方甲","recipe":`+libRecipe+`}`)
	if !strings.HasPrefix(a.ID, "rcp_") || len(a.ID) < 20 {
		t.Errorf("id not random-looking: %q", a.ID)
	}
	if a.Name != "配方甲" || a.NodeCount != 2 || a.EdgeCount != 1 ||
		a.CreatedAt == "" || a.UpdatedAt == "" {
		t.Errorf("meta = %+v", a)
	}
	if a.Preview == nil || a.Preview.Name != "配方甲" || len(a.Preview.Nodes) != 2 ||
		len(a.Preview.Edges) != 1 || a.Preview.Version != 1 {
		t.Errorf("preview = %+v", a.Preview)
	}

	// Create via text form with empty name -> preview.name wins.
	textBody, _ := json.Marshal(map[string]any{"name": "", "text": libRecipe})
	b := createRecipe(t, h, cookie, string(textBody))
	if b.Name != "库配方" {
		t.Errorf("name fallback = %q, want 库配方", b.Name)
	}
	if b.ID == a.ID {
		t.Error("ids must differ")
	}

	// List is updated_at descending: b created after a.
	list := listRecipes(t, h, cookie)
	if len(list) != 2 || list[0].ID != b.ID || list[1].ID != a.ID {
		t.Fatalf("list order = %+v", list)
	}
	if list[0].Preview != nil {
		t.Error("list entries must be meta only, no preview")
	}

	// Rename a: returns meta only, bumps it to the top, and the
	// stored preview.name follows.
	rec := doReq(t, h, "PATCH", "/api/recipes/"+a.ID, `{"name":"甲改名"}`, cookie)
	renamed := decodeRecipe(t, rec, http.StatusOK)
	if renamed.Name != "甲改名" || renamed.Preview != nil {
		t.Errorf("rename response = %+v", renamed)
	}
	if strings.Contains(rec.Body.String(), `"preview"`) {
		t.Errorf("rename must return meta only: %s", rec.Body.String())
	}
	list = listRecipes(t, h, cookie)
	if list[0].ID != a.ID || list[0].Name != "甲改名" {
		t.Fatalf("after rename list = %+v", list)
	}
	got := decodeRecipe(t, doReq(t, h, "GET", "/api/recipes/"+a.ID, "", cookie), http.StatusOK)
	if got.Preview == nil || got.Preview.Name != "甲改名" {
		t.Errorf("preview.name not synced: %+v", got.Preview)
	}

	// PUT overwrite b without a name: name/created_at kept,
	// content replaced (2 nodes -> 1 node, 0 edges).
	oneNode := `{"name":"别的","version":1,"nodes":[{"id":"x","type":"llm","preset":"planner"}],"edges":[]}`
	updated := decodeRecipe(t, doReq(t, h, "PUT", "/api/recipes/"+b.ID,
		`{"recipe":`+oneNode+`}`, cookie), http.StatusOK)
	if updated.ID != b.ID || updated.Name != "库配方" || updated.CreatedAt != b.CreatedAt ||
		updated.NodeCount != 1 || updated.EdgeCount != 0 {
		t.Errorf("put result = %+v (was %+v)", updated, b)
	}
	if updated.Preview == nil || updated.Preview.Name != "库配方" {
		t.Errorf("put preview.name = %+v", updated.Preview)
	}
	// PUT with a name renames too.
	updated = decodeRecipe(t, doReq(t, h, "PUT", "/api/recipes/"+b.ID,
		`{"name":"乙","recipe":`+oneNode+`}`, cookie), http.StatusOK)
	if updated.Name != "乙" {
		t.Errorf("put rename = %q", updated.Name)
	}

	// Missing id -> 404 not_found on every verb.
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/api/recipes/rcp_missing", ""},
		{"PATCH", "/api/recipes/rcp_missing", `{"name":"x"}`},
		{"PUT", "/api/recipes/rcp_missing", `{"recipe":` + oneNode + `}`},
		{"DELETE", "/api/recipes/rcp_missing", ""},
		{"POST", "/api/recipes/rcp_missing/duplicate", ""},
	} {
		rec := doReq(t, h, tc.method, tc.path, tc.body, cookie)
		if rec.Code != http.StatusNotFound || errCode(t, rec) != "not_found" {
			t.Errorf("%s %s = %d %s, want 404 not_found", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// Delete a; it is gone, b remains.
	rec = doReq(t, h, "DELETE", "/api/recipes/"+a.ID, "", cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, "GET", "/api/recipes/"+a.ID, "", cookie); rec.Code != http.StatusNotFound {
		t.Errorf("get deleted = %d, want 404", rec.Code)
	}
	if list = listRecipes(t, h, cookie); len(list) != 1 || list[0].ID != b.ID {
		t.Fatalf("after delete list = %+v", list)
	}
}

func TestRecipesDuplicateNaming(t *testing.T) {
	h, _, cookie := recipesServer(t)
	src := createRecipe(t, h, cookie, `{"name":"周报","recipe":`+libRecipe+`}`)

	dup := func(id string) recipeMetaJSON {
		return decodeRecipe(t, doReq(t, h, "POST", "/api/recipes/"+id+"/duplicate", "", cookie),
			http.StatusCreated)
	}
	d1 := dup(src.ID)
	if d1.Name != "周报 副本" || d1.ID == src.ID || d1.NodeCount != 2 ||
		d1.Preview == nil || d1.Preview.Name != "周报 副本" {
		t.Errorf("first duplicate = %+v", d1)
	}
	if d2 := dup(src.ID); d2.Name != "周报 副本 2" {
		t.Errorf("second duplicate name = %q, want 周报 副本 2", d2.Name)
	}
	if d3 := dup(src.ID); d3.Name != "周报 副本 3" {
		t.Errorf("third duplicate name = %q, want 周报 副本 3", d3.Name)
	}
	// Duplicating the copy appends another 副本.
	if d4 := dup(d1.ID); d4.Name != "周报 副本 副本" {
		t.Errorf("duplicate of copy name = %q", d4.Name)
	}
	// Deep copy: renaming the copy leaves the original untouched.
	decodeRecipe(t, doReq(t, h, "PATCH", "/api/recipes/"+d1.ID, `{"name":"改过的副本"}`, cookie),
		http.StatusOK)
	orig := decodeRecipe(t, doReq(t, h, "GET", "/api/recipes/"+src.ID, "", cookie), http.StatusOK)
	if orig.Name != "周报" || orig.Preview.Name != "周报" {
		t.Errorf("original mutated by copy rename: %+v", orig)
	}
	if got := listRecipes(t, h, cookie); len(got) != 5 {
		t.Errorf("library size = %d, want 5", len(got))
	}
}

func TestRecipesSecretsNeverStored(t *testing.T) {
	h, dataDir, cookie := recipesServer(t)
	created := createRecipe(t, h, cookie, `{"name":"带密钥","recipe":`+libRecipe+`}`)

	raw, err := os.ReadFile(filepath.Join(dataDir, recipes.FileName))
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(dataDir, recipes.FileName)); err != nil {
		t.Fatal(err)
	} else if fi.Mode().Perm() != 0o600 {
		t.Errorf("recipes.json perm = %o, want 600", fi.Mode().Perm())
	}
	got := doReq(t, h, "GET", "/api/recipes/"+created.ID, "", cookie)
	for _, banned := range []string{
		"sk-node-secret", "header-secret", "dep-secret-value", "dep-token-value",
		`"api_key":`, `"approved":`, `"permissions":`, `"side_effect":`, `"token":`,
	} {
		if strings.Contains(string(raw), banned) {
			t.Errorf("recipes.json still contains %q", banned)
		}
		if strings.Contains(got.Body.String(), banned) {
			t.Errorf("GET response still contains %q", banned)
		}
	}
	// Stripped paths (names only, never values) are recorded,
	// including the dependencies entry validateRecipe leaves raw.
	joined := strings.Join(created.Preview.Stripped, ",")
	for _, want := range []string{"api_key", "approved", "permissions", "dependencies[0].api_key"} {
		if !strings.Contains(joined, want) {
			t.Errorf("stripped %q missing %q", joined, want)
		}
	}
}

func TestRecipesPersistenceReread(t *testing.T) {
	h, dataDir, cookie := recipesServer(t)
	created := createRecipe(t, h, cookie, `{"name":"持久化","recipe":`+libRecipe+`}`)

	// A fresh Server on the same dataDir (restart) sees the recipe.
	cfg := &config.Config{}
	cfg.UI.Mode = "local"
	cfg.UI.Listen = "127.0.0.1:8787"
	srv2 := New(Options{CFOrigin: cfg.UI.CFOrigin, WorkspaceDir: cfg.WorkspaceDir, HasWorkspace: true, Log: stubLogger{}, Metrics: obs.NewMetrics(), Bus: obs.NewBus(), DataDir: dataDir})
	h2 := srv2.Handler()
	rec := doReq(t, h2, "POST", "/api/login", `{"password":"correct-horse-1"}`)
	cookie2 := sessionCookieFrom(t, rec)

	list := listRecipes(t, h2, cookie2)
	if len(list) != 1 || list[0].ID != created.ID || list[0].Name != "持久化" {
		t.Fatalf("reread list = %+v", list)
	}
	got := decodeRecipe(t, doReq(t, h2, "GET", "/api/recipes/"+created.ID, "", cookie2),
		http.StatusOK)
	if got.Preview == nil || len(got.Preview.Nodes) != 2 || len(got.Preview.Edges) != 1 {
		t.Errorf("reread preview = %+v", got.Preview)
	}
}

func TestRecipesCorruptFileNotCleared(t *testing.T) {
	h, dataDir, cookie := recipesServer(t)
	path := filepath.Join(dataDir, recipes.FileName)
	if err := os.WriteFile(path, []byte("{not json!!"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/api/recipes", ""},
		{"POST", "/api/recipes", `{"name":"x","recipe":` + libRecipe + `}`},
	} {
		rec := doReq(t, h, tc.method, tc.path, tc.body, cookie)
		if rec.Code != http.StatusInternalServerError || errCode(t, rec) != "recipe_store_error" {
			t.Errorf("%s corrupt = %d %s, want 500 recipe_store_error",
				tc.method, rec.Code, rec.Body.String())
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "{not json!!" {
		t.Errorf("corrupt file must be left untouched, got %q err=%v", raw, err)
	}
}

func TestRecipesValidationAndLimits(t *testing.T) {
	h, dataDir, cookie := recipesServer(t)

	// Invalid recipe surfaces the validateRecipe code.
	rec := doReq(t, h, "POST", "/api/recipes",
		`{"name":"x","recipe":{"version":1,"nodes":[{"id":"a","type":"nope"}]}}`, cookie)
	if rec.Code != http.StatusBadRequest || errCode(t, rec) != "recipe_unknown_node_type" {
		t.Errorf("invalid recipe = %d %s", rec.Code, rec.Body.String())
	}
	// No recipe at all.
	rec = doReq(t, h, "POST", "/api/recipes", `{"name":"x"}`, cookie)
	if rec.Code != http.StatusBadRequest || errCode(t, rec) != "recipe_empty" {
		t.Errorf("empty recipe = %d %s", rec.Code, rec.Body.String())
	}
	// Whitespace-only recipe name: explicit library name fills in;
	// without one it falls back to the import default 导入的配方.
	blankName := `{"name":"  ","version":1,"nodes":[{"id":"a","type":"llm","preset":"planner"}]}`
	if got := createRecipe(t, h, cookie, `{"name":"显式名","recipe":`+blankName+`}`); got.Name != "显式名" {
		t.Errorf("blank recipe name + explicit name = %q", got.Name)
	}
	if got := createRecipe(t, h, cookie, `{"name":"","recipe":`+blankName+`}`); got.Name != "导入的配方" {
		t.Errorf("blank recipe name fallback = %q, want 导入的配方", got.Name)
	}
	// resolveRecipeName itself still rejects a truly empty name.
	if _, err := recipes.ResolveName("", &recipes.Preview{}); err == nil {
		t.Error("resolveRecipeName with no name anywhere must reject")
	} else if re, ok := err.(*recipes.Error); !ok || re.Code != "recipe_name_required" {
		t.Errorf("resolveRecipeName err = %v", err)
	}
	// Name length cap (runes): 121 rejected, 120 accepted.
	long := strings.Repeat("名", recipes.MaxNameRunes+1)
	body, _ := json.Marshal(map[string]any{"name": long, "recipe": json.RawMessage(libRecipe)})
	rec = doReq(t, h, "POST", "/api/recipes", string(body), cookie)
	if rec.Code != http.StatusBadRequest || errCode(t, rec) != "recipe_name_too_long" {
		t.Errorf("long name = %d %s", rec.Code, rec.Body.String())
	}
	body, _ = json.Marshal(map[string]any{
		"name": strings.Repeat("名", recipes.MaxNameRunes), "recipe": json.RawMessage(libRecipe)})
	okRecipe := createRecipe(t, h, cookie, string(body))
	// Rename to empty / too long rejected the same way.
	rec = doReq(t, h, "PATCH", "/api/recipes/"+okRecipe.ID, `{"name":"  "}`, cookie)
	if rec.Code != http.StatusBadRequest || errCode(t, rec) != "recipe_name_required" {
		t.Errorf("rename blank = %d %s", rec.Code, rec.Body.String())
	}

	// Library cap: seed a full library directly, then create and
	// duplicate must both refuse with 409.
	seed := make([]*recipes.Saved, 0, recipes.MaxSaved)
	now := time.Now().UTC()
	for i := 0; i < recipes.MaxSaved; i++ {
		seed = append(seed, &recipes.Saved{
			ID: fmt.Sprintf("rcp_seed%03d", i), Name: fmt.Sprintf("种子%d", i),
			CreatedAt: now, UpdatedAt: now,
			Preview: &recipes.Preview{Name: "种子", Version: 1,
				Nodes: []map[string]any{}, Edges: []map[string]any{}},
		})
	}
	if err := recipes.Save(dataDir, seed); err != nil {
		t.Fatal(err)
	}
	rec = doReq(t, h, "POST", "/api/recipes", `{"name":"x","recipe":`+libRecipe+`}`, cookie)
	if rec.Code != http.StatusConflict || errCode(t, rec) != "recipe_library_full" {
		t.Errorf("create when full = %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, h, "POST", "/api/recipes/rcp_seed000/duplicate", "", cookie)
	if rec.Code != http.StatusConflict || errCode(t, rec) != "recipe_library_full" {
		t.Errorf("duplicate when full = %d %s", rec.Code, rec.Body.String())
	}
	// Overwriting an existing entry still works when full.
	updated := decodeRecipe(t, doReq(t, h, "PUT", "/api/recipes/rcp_seed000",
		`{"recipe":`+libRecipe+`}`, cookie), http.StatusOK)
	if updated.NodeCount != 2 {
		t.Errorf("put when full = %+v", updated)
	}
}

func TestRecipesConcurrentCreates(t *testing.T) {
	h, _, cookie := recipesServer(t)
	const n = 20
	codes := make(chan int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := fmt.Sprintf(`{"name":"并发%d","recipe":%s}`, i, libRecipe)
			r := httptest.NewRequest("POST", "/api/recipes", strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			r.Host = "127.0.0.1:8787"
			r.RemoteAddr = "127.0.0.1:54321"
			r.AddCookie(cookie)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			codes <- rec.Code
		}(i)
	}
	wg.Wait()
	close(codes)
	for code := range codes {
		if code != http.StatusCreated {
			t.Errorf("concurrent create status = %d, want 201", code)
		}
	}
	list := listRecipes(t, h, cookie)
	if len(list) != n {
		t.Fatalf("library size = %d, want %d (lost update?)", len(list), n)
	}
	ids := map[string]bool{}
	for _, e := range list {
		if ids[e.ID] {
			t.Errorf("duplicate id %s", e.ID)
		}
		ids[e.ID] = true
	}
}
