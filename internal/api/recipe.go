package api

// Recipe import (配方导入), the symmetric counterpart of the canvas
// "导出配方" download: file / pasted JSON is validated here —
// version, node types, edges/DAG, preset policy — secrets and
// runtime-reserved fields (approved, _approved, _loop_depth,
// permissions, side_effect, ...) are stripped recursively, and a
// preview is returned. Nothing is persisted or executed; the user
// confirms in the UI and the nodes land on the canvas as a draft.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"

	"lever/internal/workflow"
)

// RecipeVersion is the only recipe format version this build reads
// (and the version export writes).
const RecipeVersion = 1

type recipePreview struct {
	Name         string           `json:"name"`
	Version      int              `json:"version"`
	Nodes        []map[string]any `json:"nodes"`
	Edges        []map[string]any `json:"edges"`
	Models       []string         `json:"models,omitempty"`
	Dependencies []any            `json:"dependencies,omitempty"`
	// Params preserves template parameter definitions on import so
	// the canvas can fill defaults / red-frame required params
	// instead of running literal {{param.x}} placeholders.
	Params   []workflow.Param `json:"params,omitempty"`
	Warnings []string         `json:"warnings,omitempty"`
	Stripped []string         `json:"stripped,omitempty"`
}

type recipeError struct{ code, msg string }

func (e *recipeError) Error() string { return e.msg }

var secretKeyRE = regexp.MustCompile(`(?i)(api[_-]?key|password|passwd|secret|token|authorization|cookie|private[_-]?key|access[_-]?key|credential)`)

var reservedKeys = map[string]bool{
	"approved": true, "_approved": true, "_loop_depth": true,
	"_prompt_stack": true, "_workflow_id": true,
	"permissions": true, "side_effect": true, "sideeffect": true,
	"status": true,
}

// stripRecipeValue recursively deletes secret/reserved keys,
// recording their paths (never values) for the preview.
func stripRecipeValue(v any, path string, stripped *[]string) any {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			lk := strings.ToLower(k)
			if reservedKeys[lk] || secretKeyRE.MatchString(k) {
				*stripped = append(*stripped, path+"."+k)
				delete(t, k)
				continue
			}
			if lk == "headers" {
				if hs, ok := val.(string); ok {
					var kept []string
					for _, line := range strings.Split(hs, "\n") {
						if secretKeyRE.MatchString(line) {
							*stripped = append(*stripped, path+"."+k+" (secret header line)")
							continue
						}
						kept = append(kept, line)
					}
					t[k] = strings.Join(kept, "\n")
					continue
				}
			}
			t[k] = stripRecipeValue(val, path+"."+k, stripped)
		}
		return t
	case []any:
		for i, val := range t {
			t[i] = stripRecipeValue(val, fmt.Sprintf("%s[%d]", path, i), stripped)
		}
		return t
	default:
		return v
	}
}

func validateRecipe(raw []byte) (*recipePreview, error) {
	if len(raw) == 0 {
		return nil, &recipeError{"recipe_empty", "配方为空：请选择导出的 recipe.json 文件，或粘贴配方 JSON"}
	}
	if len(raw) > 1<<20 {
		return nil, &recipeError{"recipe_too_large", "配方超过 1MB 上限，已拒绝"}
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, &recipeError{"recipe_bad_json", "不是合法的配方 JSON：" + err.Error()}
	}
	// Accept {recipe:{...}} / {workflow:{...}} wrappers and the
	// bare export shape alike.
	for _, key := range []string{"recipe", "workflow"} {
		if _, hasNodes := root["nodes"]; !hasNodes {
			if inner, ok := root[key].(map[string]any); ok {
				root = inner
			}
		}
	}
	preview := &recipePreview{Version: RecipeVersion}
	if name, ok := root["name"].(string); ok {
		preview.Name = name
	}
	if preview.Name == "" {
		if title, ok := root["title"].(string); ok {
			preview.Name = title
		}
	}
	if preview.Name == "" {
		preview.Name = "导入的配方"
	}
	switch v := root["version"].(type) {
	case nil:
		preview.Warnings = append(preview.Warnings, "配方未标注 version，按 v1 导入")
	case float64:
		if int(v) != RecipeVersion {
			return nil, &recipeError{"recipe_version_unsupported",
				fmt.Sprintf("配方 version=%v 不受支持（本机支持 v%d，请用对应版本重新导出）", v, RecipeVersion)}
		}
	case string:
		if strings.TrimSpace(v) != fmt.Sprint(RecipeVersion) {
			return nil, &recipeError{"recipe_version_unsupported",
				fmt.Sprintf("配方 version=%q 不受支持（本机支持 v%d）", v, RecipeVersion)}
		}
	default:
		return nil, &recipeError{"recipe_version_unsupported", "配方 version 字段类型无效"}
	}
	rawNodes, ok := root["nodes"].([]any)
	if !ok || len(rawNodes) == 0 {
		return nil, &recipeError{"recipe_no_nodes", "配方没有 nodes：请确认这是「导出配方」生成的 JSON（需含 nodes 数组）"}
	}
	if len(rawNodes) > workflow.MaxNodesPerWorkflow {
		return nil, &recipeError{"recipe_too_many_nodes",
			fmt.Sprintf("配方有 %d 个节点，超过上限 %d", len(rawNodes), workflow.MaxNodesPerWorkflow)}
	}
	ids := map[string]bool{}
	nodeTypes := map[string]string{}
	var stripped []string
	cleanRaw := make([]json.RawMessage, 0, len(rawNodes))
	for i, rn := range rawNodes {
		node, ok := rn.(map[string]any)
		if !ok {
			return nil, &recipeError{"recipe_bad_node", fmt.Sprintf("第 %d 个节点不是对象", i+1)}
		}
		node = stripRecipeValue(node, fmt.Sprintf("nodes[%d]", i), &stripped).(map[string]any)
		typ, _ := node["type"].(string)
		if !workflow.NodeType(typ).Valid() {
			return nil, &recipeError{"recipe_unknown_node_type",
				fmt.Sprintf("第 %d 个节点 type=%q 不是已知节点类型（共 %d 类），已拒绝导入", i+1, typ, len(workflow.NodeTypes()))}
		}
		if err := validateSubgraphTypes(node, i); err != nil {
			return nil, err
		}
		id, _ := node["id"].(string)
		if strings.TrimSpace(id) == "" {
			id = fmt.Sprintf("n%d", i+1)
			node["id"] = id
			preview.Warnings = append(preview.Warnings, fmt.Sprintf("第 %d 个节点缺 id，已自动编号 %s", i+1, id))
		}
		if ids[id] {
			return nil, &recipeError{"recipe_duplicate_node", fmt.Sprintf("节点 id %q 重复，已拒绝导入", id)}
		}
		ids[id] = true
		nodeTypes[id] = typ
		// Canvas shape for the preview/import.
		name, _ := node["name"].(string)
		if name == "" {
			name, _ = node["title"].(string)
		}
		if name == "" {
			name = id
		}
		objective, _ := node["objective"].(string)
		if objective == "" {
			objective, _ = node["goal"].(string)
		}
		preset, _ := node["preset"].(string)
		config, _ := node["config"].(map[string]any)
		if config == nil {
			config = map[string]any{}
		}
		if objective == "" {
			if p, ok := config["prompt"].(string); ok {
				objective = p
			}
		}
		x, _ := node["x"].(float64)
		y, _ := node["y"].(float64)
		if x == 0 && y == 0 {
			x, y = 40+float64(i)*300, 160
		}
		// exposed: missing means true (canvas default); only an
		// explicit false hides the node. A plain bool read cannot
		// tell missing from false, so check presence first.
		exposed := true
		if v, ok := node["exposed"].(bool); ok {
			exposed = v
		}
		previewNode := map[string]any{
			"id": id, "type": typ, "name": name, "x": x, "y": y,
			"status": "queued", "objective": objective, "preset": preset,
			"config": config, "exposed": exposed, "meta": "",
		}
		// Declared output ports (custom nodes) ride along so the
		// canvas re-renders every source handle after import.
		if outputs, ok := node["outputs"].([]any); ok && len(outputs) > 0 {
			previewNode["outputs"] = outputs
		}
		// Template-style nodes carry their parameters in inputs
		// (canvas exports use config/objective instead). Dropping
		// inputs silently rewired imported templates to run on
		// their goal text alone — preserve inputs/role/timeout
		// (already secret/reserved-stripped above) so an imported
		// workflow runs with the parameters it was exported with.
		if inputs, ok := node["inputs"].(map[string]any); ok && len(inputs) > 0 {
			previewNode["inputs"] = inputs
		}
		if role, ok := node["role"].(string); ok && role != "" {
			previewNode["role"] = role
		}
		if timeout, ok := node["timeout_ms"].(float64); ok && timeout != 0 {
			previewNode["timeout_ms"] = timeout
		}
		preview.Nodes = append(preview.Nodes, previewNode)
		// Cleaned original for the policy gate below.
		enc, _ := json.Marshal(node)
		cleanRaw = append(cleanRaw, enc)
	}
	// Edges: from/to (source/target aliases), must reference real
	// nodes, no self-loops, duplicates dropped with a warning.
	seenEdge := map[string]bool{}
	var gateEdges []struct {
		From         string `json:"from"`
		To           string `json:"to"`
		Branch       string `json:"branch"`
		SourcePort   string `json:"source_port"`
		SourceHandle string `json:"sourceHandle"`
	}
	// Template files carry depends_on instead of edges: derive links
	// so importing a template keeps its wiring.
	rawEdgeList, _ := root["edges"].([]any)
	if len(rawEdgeList) == 0 {
		for _, rn := range rawNodes {
			node, _ := rn.(map[string]any)
			to, _ := node["id"].(string)
			if deps, ok := node["depends_on"].([]any); ok {
				for _, d := range deps {
					if from, ok := d.(string); ok {
						rawEdgeList = append(rawEdgeList, map[string]any{"from": from, "to": to})
					}
				}
			}
		}
	}
	if rawEdges, ok := rawEdgeList, true; ok {
		for i, re := range rawEdges {
			edge, ok := re.(map[string]any)
			if !ok {
				return nil, &recipeError{"recipe_bad_edge", fmt.Sprintf("第 %d 条连线不是对象", i+1)}
			}
			from, _ := edge["from"].(string)
			if from == "" {
				from, _ = edge["source"].(string)
			}
			to, _ := edge["to"].(string)
			if to == "" {
				to, _ = edge["target"].(string)
			}
			if !ids[from] || !ids[to] {
				return nil, &recipeError{"recipe_dangling_edge",
					fmt.Sprintf("连线 %q → %q 指向不存在的节点，已拒绝导入", from, to)}
			}
			if from == to {
				return nil, &recipeError{"recipe_bad_edge", fmt.Sprintf("节点 %q 不能连自己", from)}
			}
			branch, _ := edge["branch"].(string)
			if branch == "" {
				branch, _ = edge["source_port"].(string)
			}
			sourceHandle, _ := edge["sourceHandle"].(string)
			if branch == "" && sourceHandle != "" && sourceHandle != "out" {
				branch = sourceHandle
			}
			// Typed ports are not routing branches (see convert.go).
			if nodeTypes[from] != "condition" && nodeTypes[from] != "classifier" {
				branch = ""
			}
			key := from + "→" + to + "→" + branch
			if seenEdge[key] {
				preview.Warnings = append(preview.Warnings, "重复连线 "+key+" 已忽略")
				continue
			}
			seenEdge[key] = true
			kind, _ := edge["kind"].(string)
			previewEdge := map[string]any{"from": from, "to": to, "kind": kind}
			if th, _ := edge["targetHandle"].(string); th != "" {
				previewEdge["targetHandle"] = th
			}
			if branch != "" {
				previewEdge["branch"] = branch
				previewEdge["source_port"] = branch
			}
			if sourceHandle != "" {
				previewEdge["sourceHandle"] = sourceHandle
			} else if branch != "" {
				previewEdge["sourceHandle"] = branch
			}
			preview.Edges = append(preview.Edges, previewEdge)
			gateEdges = append(gateEdges, struct {
				From         string `json:"from"`
				To           string `json:"to"`
				Branch       string `json:"branch"`
				SourcePort   string `json:"source_port"`
				SourceHandle string `json:"sourceHandle"`
			}{from, to, branch, branch, sourceHandle})
		}
	}
	if preview.Edges == nil {
		preview.Edges = []map[string]any{}
	}
	// Final gate: the same normalization + policy + DAG validation a
	// run would apply (presets, roles, cycles). Preview only — the
	// built workflow is discarded, nothing is persisted.
	if _, err := buildWorkflow(preview.Name, "", cleanRaw, gateEdges); err != nil {
		return nil, &recipeError{"recipe_invalid", "配方未通过校验：" + err.Error()}
	}
	if rawParams, ok := root["params"].([]any); ok {
		for _, rp := range rawParams {
			pm, ok := rp.(map[string]any)
			if !ok {
				continue
			}
			name, _ := pm["name"].(string)
			if strings.TrimSpace(name) == "" {
				continue
			}
			param := workflow.Param{Name: name}
			param.Label, _ = pm["label"].(string)
			param.Type, _ = pm["type"].(string)
			param.Required, _ = pm["required"].(bool)
			param.Description, _ = pm["description"].(string)
			if d, has := pm["default"]; has {
				param.Default = stripRecipeValue(d, "params."+name+".default", &stripped)
			}
			if enums, ok := pm["enum"].([]any); ok {
				for _, e := range enums {
					if es, ok := e.(string); ok {
						param.Enum = append(param.Enum, es)
					}
				}
			}
			preview.Params = append(preview.Params, param)
		}
	}
	if models, ok := root["models"].([]any); ok {
		for _, m := range models {
			if s, ok := m.(string); ok {
				preview.Models = append(preview.Models, s)
			}
		}
	}
	if deps, ok := root["dependencies"].([]any); ok {
		// Dependencies are echoed in the preview (and persisted by
		// the saved-recipe library), so strip secrets here too.
		preview.Dependencies = stripRecipeValue(deps, "dependencies", &stripped).([]any)
	}
	sort.Strings(stripped)
	if len(stripped) > 50 {
		stripped = append(stripped[:50], fmt.Sprintf("…等共 %d 处", len(stripped)))
	}
	preview.Stripped = stripped
	return preview, nil
}

// validateSubgraphTypes checks nested loop-container nodes too.
func validateSubgraphTypes(node map[string]any, idx int) error {
	config, _ := node["config"].(map[string]any)
	sg, _ := config["subgraph"].(map[string]any)
	inner, _ := sg["nodes"].([]any)
	for j, rn := range inner {
		in, ok := rn.(map[string]any)
		if !ok {
			return &recipeError{"recipe_bad_node", fmt.Sprintf("第 %d 个节点的子图第 %d 个节点不是对象", idx+1, j+1)}
		}
		typ, _ := in["type"].(string)
		if !workflow.NodeType(typ).Valid() {
			return &recipeError{"recipe_unknown_node_type",
				fmt.Sprintf("第 %d 个节点的子图节点 type=%q 不是已知节点类型，已拒绝导入", idx+1, typ)}
		}
		if err := validateSubgraphTypes(in, idx); err != nil {
			return err
		}
	}
	return nil
}

// handleImportRecipe validates a recipe and returns a preview.
// Body: the recipe JSON itself, {"recipe": {...}}, or
// {"text": "<pasted JSON>"}.
func (s *Server) handleImportRecipe(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "recipe_too_large", "配方超过 1MB 上限，已拒绝")
		return
	}
	raw := body
	var wrapper struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(body, &wrapper) == nil && wrapper.Text != "" {
		raw = []byte(wrapper.Text)
	}
	preview, err := validateRecipe(raw)
	if err != nil {
		code := "recipe_invalid"
		var re *recipeError
		if errors.As(err, &re) {
			code = re.code
		}
		writeErr(w, http.StatusBadRequest, code, err.Error())
		return
	}
	s.inc("recipe_import_previews_total", nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "preview": preview})
}
