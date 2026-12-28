package compose

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"lever/internal/policy"
	"lever/internal/state"
	"lever/internal/workflow"
)

// Loop container nodes: a whole subgraph packaged as one node.
// Outside it is a normal DAG node (inputs in, envelope out); inside
// the subgraph runs once per iteration, strictly serially (the
// executor's model gate + task queue keep the single-model lease
// discipline per round). Canvas double-click edits the subgraph;
// config.subgraph = {nodes:[...], edges:[{from,to}]} in canvas or
// contract shape, so it round-trips through recipes/templates.
//
//   - loop/count: config.count rounds (cap 100).
//   - loop/each: one round per config.items / inputs.items entry
//     (or objective lines); each round sees _item and _iteration.
//     inputs.items may be file_walk entries; config.extensions
//     filters them to matching files (path strings).
//   - condition_loop/until|while: repeat until (or while) the
//     condition over the last round's output holds; max_iterations
//     (default 10, cap 100) prevents infinite loops.
//
// Subgraph nodes are policy-checked before running: if any inner
// node needs approval and the container was not approved, the
// container returns needs_approval instead of bypassing the gate.

const (
	maxLoopIterations = 100
	maxLoopDepth      = 3
)

var loopDefaultPresets = map[string]string{
	"llm": "accurate", "tool": "file_list", "file": "file_list",
	"search": "web_search", "fetch": "fetch_url", "browser": "open_page",
	"approval": "approve", "memory": "memory_read", "timer": "delay",
	"schedule": "cron", "prompt": "prompt", "loop": "count",
	"condition_loop": "until", "knowledge": "search",
	"condition": "if_else", "classifier": "classify", "code": "python",
	"template": "render", "aggregator": "aggregate", "assigner": "assign",
	"extractor": "extract", "doc_extract": "extract", "http": "request",
	"start": "start", "end": "end", "dispatch": "dispatch",
}

// subgraphWorkflow converts config.subgraph (canvas or contract
// shape) into a validated workflow.
func subgraphWorkflow(node workflow.Node) (*workflow.Workflow, error) {
	raw, ok := node.Config["subgraph"]
	if !ok || raw == nil {
		return nil, fmt.Errorf("容器节点 %s 没有子图（双击节点进子图编辑）", node.ID)
	}
	blob, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var sg struct {
		Nodes []map[string]any `json:"nodes"`
		Edges []struct {
			From         string `json:"from"`
			To           string `json:"to"`
			Branch       string `json:"branch"`
			SourcePort   string `json:"source_port"`
			SourceHandle string `json:"sourceHandle"`
		} `json:"edges"`
	}
	if err := json.Unmarshal(blob, &sg); err != nil {
		return nil, fmt.Errorf("子图格式无效: %w", err)
	}
	if len(sg.Nodes) == 0 {
		return nil, fmt.Errorf("容器节点 %s 的子图是空的", node.ID)
	}
	nodes := make([]workflow.Node, 0, len(sg.Nodes))
	byID := map[string]int{}
	for i, m := range sg.Nodes {
		str := func(k string) string { s, _ := m[k].(string); return s }
		typ := str("type")
		preset := str("preset")
		role := str("role")
		if policy.Roles[preset] {
			if role == "" {
				role = preset
			}
			preset = ""
		}
		if preset == "" {
			preset = loopDefaultPresets[typ]
		}
		if (typ == "llm" || typ == "dispatch") && role == "" {
			role = "researcher"
		}
		inputs, _ := m["inputs"].(map[string]any)
		if inputs == nil {
			inputs = map[string]any{}
		}
		config, _ := m["config"].(map[string]any)
		if config == nil {
			config = map[string]any{}
		}
		objective := firstNonEmpty(str("objective"), str("prompt"))
		goal := str("goal")
		if typ == "prompt" && objective != "" {
			if _, ok := config["prompt"]; !ok {
				config["prompt"] = objective
			}
			if goal == "" {
				goal = str("name")
			}
		}
		if goal == "" {
			goal = objective
		}
		if r := []rune(goal); len(r) > 500 {
			goal = string(r[:500])
		}
		if objective != "" {
			if _, ok := inputs["objective"]; !ok {
				inputs["objective"] = objective
			}
			if typ == "dispatch" {
				if _, ok := config["objective"]; !ok {
					config["objective"] = objective
				}
				if role != "" {
					if _, ok := config["role"]; !ok {
						config["role"] = role
					}
				}
			}
		}
		// Same hand-authored parameter contract as the top level:
		// config is canonical, handlers read inputs.
		workflow.LiftConfigInputs(config, inputs)
		if role == "" {
			if r, ok := config["role"].(string); ok && policy.Roles[r] {
				role = r
			}
		}
		id := str("id")
		if id == "" {
			id = fmt.Sprintf("n%d", i+1)
		}
		var depends []string
		if arr, ok := m["depends_on"].([]any); ok {
			for _, d := range arr {
				if s, ok := d.(string); ok {
					depends = append(depends, s)
				}
			}
		}
		sideEffect := str("side_effect")
		if sideEffect == "" {
			sideEffect = "read_only"
			switch typ {
			case "browser", "mcp", "skill", "code", "http":
				sideEffect = "external"
			case "file", "tool":
				if preset != "file_list" && preset != "file_read" && preset != "file_walk" {
					sideEffect = "write"
				}
			}
		}
		timeout := 0
		if v, ok := m["timeout_ms"].(float64); ok {
			timeout = int(v)
		}
		byID[id] = len(nodes)
		nodes = append(nodes, workflow.Node{
			ID: id, Type: workflow.NodeType(typ), Preset: preset,
			Role: workflow.Role(role), Goal: goal, Inputs: inputs,
			Config: config, TimeoutMs: timeout,
			SideEffect: workflow.SideEffect(sideEffect), DependsOn: depends,
		})
	}
	for _, e := range sg.Edges {
		to, ok := byID[e.To]
		if !ok || e.From == e.To {
			continue
		}
		if _, ok := byID[e.From]; !ok {
			continue
		}
		found := false
		for _, d := range nodes[to].DependsOn {
			if d == e.From {
				found = true
			}
		}
		if !found {
			nodes[to].DependsOn = append(nodes[to].DependsOn, e.From)
		}
		branch := e.Branch
		if branch == "" {
			branch = e.SourcePort
		}
		if branch == "" && e.SourceHandle != "" && e.SourceHandle != "out" {
			if src := nodes[byID[e.From]]; src.Type == workflow.NodeCondition || src.Type == workflow.NodeClassifier {
				branch = e.SourceHandle
			}
		}
		if branch != "" {
			if nodes[to].Config == nil {
				nodes[to].Config = map[string]any{}
			}
			workflow.ApplyBranchGate(nodes[to].Config, branch)
		}
	}
	wf := &workflow.Workflow{ID: "subgraph_" + node.ID, Title: node.ID, Nodes: nodes}
	if err := wf.Validate(); err != nil {
		return nil, err
	}
	return wf, nil
}

// checkSubgraphPolicy refuses to run inner nodes that need approval
// unless the container itself was approved.
func checkSubgraphPolicy(wf *workflow.Workflow, approved bool) *workflow.Envelope {
	for _, n := range wf.Nodes {
		dec := policy.Decide(state.Node{
			ID: n.ID, Type: state.NodeType(n.Type), Preset: n.Preset,
			Role: string(n.Role), Goal: n.Goal, Inputs: n.Inputs,
			Config: n.Config, SideEffect: state.SideEffect(n.EffectiveSideEffect()),
		})
		if dec.Level >= policy.L4 {
			return failedWF("policy_denied", "子图节点 "+n.ID+" 是 L4 破坏性操作，禁止执行", "")
		}
		if dec.NeedApproval && !approved {
			env := workflow.ApprovalEnvelope(
				"子图节点 "+n.ID+" 需要审批："+dec.Reason, "在审批中心批准容器节点后重跑")
			env.Data = map[string]any{"error_code": "needs_approval", "inner_node": n.ID}
			return env
		}
	}
	return nil
}

func cloneSubgraph(wf *workflow.Workflow, inject map[string]any) *workflow.Workflow {
	nodes := make([]workflow.Node, len(wf.Nodes))
	for i, n := range wf.Nodes {
		inputs := map[string]any{}
		for k, v := range n.Inputs {
			inputs[k] = v
		}
		delete(inputs, "_approved")
		delete(inputs, "_loop_depth")
		for k, v := range inject {
			inputs[k] = v // runtime injection always wins
		}
		n.Inputs = inputs
		nodes[i] = n
	}
	return &workflow.Workflow{ID: wf.ID, Title: wf.Title, Nodes: nodes}
}

// iterationSummary is the text a loop round is judged and reported
// by: each node's summary PLUS its data.output/text/result/content
// (truncated). Template/code/aggregator nodes put their real output
// in data, not summary — without it, each-round summaries show
// nothing per item and condition_loop contains: can never match
// template/code output. Node ids sorted for deterministic text.
func iterationSummary(res *workflow.RunResult) (string, string) {
	ids := make([]string, 0, len(res.Results))
	for id, env := range res.Results {
		if env != nil {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	var parts []string
	for _, id := range ids {
		env := res.Results[id]
		part := id + ": " + env.Summary
		for _, k := range []string{"output", "text", "result", "content"} {
			v, ok := env.Data[k]
			if !ok || v == nil {
				continue
			}
			out := strings.TrimSpace(difyStringify(v))
			if out == "" || strings.Contains(env.Summary, out) {
				break
			}
			part += " | " + truncateStr(out, 500)
			break
		}
		parts = append(parts, part)
	}
	return string(res.Status), strings.Join(parts, "\n")
}

// collectRoundItems extracts structured data.items from a round:
// dispatch puts sub-agent envelope data under envelope_data, other
// nodes may emit data.items directly; raw/output JSON is parsed as
// fallback ({"items":[...]} or bare array). Deterministic merge
// downstream needs the real items, not truncated summary text.
func collectRoundItems(res *workflow.RunResult) []any {
	ids := make([]string, 0, len(res.Results))
	for id, env := range res.Results {
		if env != nil {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	var out []any
	for _, id := range ids {
		env := res.Results[id]
		if items := itemsFromData(env.Data); len(items) > 0 {
			out = append(out, items...)
			continue
		}
		for _, k := range []string{"raw", "output"} {
			if txt, ok := env.Data[k].(string); ok {
				if items := parseItemsJSON(txt); len(items) > 0 {
					out = append(out, items...)
					break
				}
			}
		}
	}
	return out
}
func itemsFromData(d map[string]any) []any {
	if d == nil {
		return nil
	}
	if items, ok := d["items"].([]any); ok && len(items) > 0 {
		return items
	}
	if ed, ok := d["envelope_data"].(map[string]any); ok {
		return itemsFromData(ed)
	}
	return nil
}
func parseItemsJSON(txt string) []any {
	txt = strings.TrimSpace(txt)
	var arr []any
	if json.Unmarshal([]byte(txt), &arr) == nil && len(arr) > 0 {
		return arr
	}
	var obj map[string]any
	if json.Unmarshal([]byte(txt), &obj) == nil {
		return itemsFromData(obj)
	}
	return nil
}

// evalLoopCondition: forms "contains:X", "not_contains:X",
// "status_ok", "status_failed". Bare text means contains.
func evalLoopCondition(cond, status, text string) bool {
	cond = strings.TrimSpace(cond)
	switch {
	case cond == "":
		return false
	case cond == "status_ok":
		return status == string(workflow.RunCompleted)
	case cond == "status_failed":
		return status == string(workflow.RunFailed)
	case strings.HasPrefix(cond, "contains:"):
		return strings.Contains(text, strings.TrimSpace(cond[len("contains:"):]))
	case strings.HasPrefix(cond, "not_contains:"):
		return !strings.Contains(text, strings.TrimSpace(cond[len("not_contains:"):]))
	default:
		return strings.Contains(text, cond)
	}
}

func (h *handlers) runLoop(ctx context.Context, node workflow.Node, inputs map[string]any,
	rounds int, items []any, condMode, cond string) (*workflow.Envelope, error) {
	a := h.app
	depth := 0
	if v, ok := numIn(inputs, "_loop_depth"); ok {
		depth = int(v)
	}
	if depth >= maxLoopDepth {
		return failedWF("loop_too_deep", fmt.Sprintf("循环嵌套超过 %d 层", maxLoopDepth), ""), nil
	}
	sub, err := subgraphWorkflow(node)
	if err != nil {
		return failedWF("bad_subgraph", err.Error(), "双击容器节点编辑子图"), nil
	}
	approved := boolIn(node.Config, "approved") || boolIn(inputs, "_approved")
	if env := checkSubgraphPolicy(sub, approved); env != nil {
		return env, nil
	}
	if a == nil || a.executor == nil {
		return failedWF("executor_unavailable", "执行器未就绪", ""), nil
	}
	var summaries []string
	var collectedItems []any
	stopped := "rounds_done"
	ran := 0
	for i := 0; i < rounds; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		inject := map[string]any{
			"_iteration":  i + 1,
			"iteration":   i + 1, // plain alias: template {{iteration}}
			"_loop_depth": depth + 1,
			"_loop_input": inputs["objective"],
		}
		if items != nil && i < len(items) {
			inject["_item"] = items[i]
			inject["item"] = items[i]
		}
		if stack := promptStackIn(inputs); len(stack) > 0 {
			inject["_prompt_stack"] = stack
		}
		for _, k := range []string{"_workflow_id", "_parent_task_id"} {
			if v, ok := inputs[k]; ok {
				inject[k] = v // dispatch/llm inside attribute tasks to the workflow
			}
		}
		cloned := cloneSubgraph(sub, inject)
		opts := workflow.RunOptions{}
		if approved {
			opts.ApprovedNodes = map[string]bool{}
			for i := range cloned.Nodes {
				if cloned.Nodes[i].Config == nil {
					cloned.Nodes[i].Config = map[string]any{}
				}
				cloned.Nodes[i].Config["approved"] = true
				if cloned.Nodes[i].Type == workflow.NodeApproval {
					opts.ApprovedNodes[cloned.Nodes[i].ID] = true
				}
			}
		} else {
			for i := range cloned.Nodes {
				delete(cloned.Nodes[i].Config, "approved")
			}
		}
		res, err := a.executor.Run(ctx, cloned, opts)
		if err != nil {
			return failedWF("loop_failed", fmt.Sprintf("第 %d 轮子图失败：%s", i+1, err), ""), nil
		}
		ran++
		collectedItems = append(collectedItems, collectRoundItems(res)...)
		status, text := iterationSummary(res)
		summaries = append(summaries, fmt.Sprintf("第%d轮[%s] %s", i+1, status, truncateStr(text, 8000)))
		if res.Status == workflow.RunWaitingApproval {
			env := workflow.ApprovalEnvelope(
				fmt.Sprintf("循环第 %d 轮子图等待审批（节点 %s）", i+1, res.WaitingNode),
				"在审批中心处理后重跑容器")
			env.Data = map[string]any{"iterations": ran, "summaries": summaries, "items": collectedItems}
			return env, nil
		}
		if condMode != "" {
			hit := evalLoopCondition(cond, status, text)
			if condMode == "until" && hit {
				stopped = "condition_met"
				break
			}
			if condMode == "while" && !hit {
				stopped = "condition_lost"
				break
			}
		}
		if res.Status == workflow.RunFailed && condMode == "" {
			stopped = "subgraph_failed"
			break
		}
	}
	if ran == rounds && condMode != "" {
		stopped = "max_iterations"
	}
	summary := fmt.Sprintf("循环容器完成 %d 轮（%s）", ran, stopped)
	if len(summaries) > 0 {
		summary += "：" + truncateStr(summaries[len(summaries)-1], 200)
	}
	data := map[string]any{
		"iterations": ran, "stopped_reason": stopped, "summaries": summaries, "items": collectedItems,
		"prompt_stack": promptStackIn(inputs),
	}
	if stopped == "subgraph_failed" {
		// A failed round must not read as a completed workflow
		// (dispatch trial: model 530 -> task failed -> loop ok).
		data["error_code"] = "subgraph_failed"
		env := workflow.FailedEnvelope(summary, "看 summaries 里失败轮次的原因，修复后重跑容器")
		env.Data = data
		return env, nil
	}
	return workflow.OKEnvelope(summary, data, nil), nil
}

// loopItems normalizes a loop/each item source. Besides plain
// []any lists it accepts file_walk's []map[string]any entries
// ({{walk.data.entries}} keeps its type through whole-string
// bindings) and []string. When config.extensions is set
// (e.g. [".mp4", ".mkv"]), only matching files survive:
// directories and other extensions are dropped and map entries
// collapse to their path string, so {{_item}} is the file path.
// Without extensions, items pass through untouched.
func loopItems(raw any, extensions []string) []any {
	var list []any
	switch t := raw.(type) {
	case []any:
		list = t
	case []map[string]any:
		for _, m := range t {
			list = append(list, m)
		}
	case []string:
		for _, v := range t {
			list = append(list, v)
		}
	default:
		return nil
	}
	if len(extensions) == 0 {
		return list
	}
	want := map[string]bool{}
	for _, e := range extensions {
		e = strings.ToLower(strings.TrimSpace(e))
		if e == "" {
			continue
		}
		if !strings.HasPrefix(e, ".") {
			e = "." + e
		}
		want[e] = true
	}
	var out []any
	for _, item := range list {
		path := ""
		switch t := item.(type) {
		case string:
			path = t
		case map[string]any:
			if isDir, _ := t["is_dir"].(bool); isDir {
				continue
			}
			path, _ = t["path"].(string)
		}
		if path == "" || !want[strings.ToLower(filepath.Ext(path))] {
			continue
		}
		out = append(out, path)
	}
	return out
}

// loopExtensions reads config.extensions (list of ".mp4"-style
// suffixes, dot optional) for loop/each filtering.
func loopExtensions(node workflow.Node, inputs map[string]any) []string {
	for _, raw := range []any{node.Config["extensions"], inputs["extensions"]} {
		var out []string
		switch t := raw.(type) {
		case []any:
			for _, v := range t {
				if s, ok := v.(string); ok {
					out = append(out, s)
				}
			}
		case []string:
			out = t
		case string:
			for _, part := range strings.FieldsFunc(t, func(r rune) bool {
				return r == ',' || r == ' ' || r == ';'
			}) {
				out = append(out, part)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return nil
}

func (h *handlers) loop(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	if node.Preset == "each" {
		extensions := loopExtensions(node, inputs)
		var items []any
		// Presence decides the source, not non-emptiness: an
		// items list that filters to zero must report empty,
		// never fall through to objective lines (the goal text
		// would become a bogus item).
		if _, present := node.Config["items"]; present {
			items = loopItems(node.Config["items"], extensions)
		} else if _, present := inputs["items"]; present {
			items = loopItems(inputs["items"], extensions)
		} else {
			obj := firstNonEmpty(strIn(node.Config, "items"), strIn(inputs, "objective"), node.Goal)
			for _, line := range strings.Split(obj, "\n") {
				if line = strings.TrimSpace(line); line != "" {
					items = append(items, line)
				}
			}
			if len(extensions) > 0 {
				items = loopItems(items, extensions)
			}
		}
		if len(items) == 0 {
			if len(extensions) > 0 {
				return failedWF("empty_items",
					"遍历循环没有匹配扩展名（"+strings.Join(extensions, " ")+"）的文件",
					"确认文件夹路径与文件扩展名"), nil
			}
			return failedWF("empty_items", "遍历循环没有列表（config.items 或每行一项）", ""), nil
		}
		if len(items) > maxLoopIterations {
			return failedWF("too_many_items", fmt.Sprintf("列表 %d 项超过上限 %d", len(items), maxLoopIterations), ""), nil
		}
		// batch_size>1 groups items into chunks of at most
		// batch_size per round (e.g. one disposable sub-agent
		// per 4 videos); _item renders as a JSON array.
		if bs := intIn(node.Config, "batch_size"); bs > 1 {
			var chunks []any
			for i := 0; i < len(items); i += bs {
				end := i + bs
				if end > len(items) {
					end = len(items)
				}
				chunks = append(chunks, items[i:end])
			}
			items = chunks
		}
		return h.runLoop(ctx, node, inputs, len(items), items, "", "")
	}
	count := 0
	if v, ok := numIn(node.Config, "count", "iterations"); ok {
		count = int(v)
	} else if v, ok := numIn(inputs, "count", "iterations"); ok {
		count = int(v)
	} else if v, err := strconv.Atoi(strings.TrimSpace(firstNonEmpty(strIn(inputs, "objective"), node.Goal))); err == nil {
		count = v
	}
	if count <= 0 || count > maxLoopIterations {
		return failedWF("bad_count", fmt.Sprintf("循环次数 %d 超出范围 [1,%d]", count, maxLoopIterations), "在节点参数里填次数"), nil
	}
	return h.runLoop(ctx, node, inputs, count, nil, "", "")
}

func (h *handlers) conditionLoop(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	mode := node.Preset
	if mode != "while" {
		mode = "until"
	}
	cond := firstNonEmpty(strIn(node.Config, "condition"), strIn(inputs, "condition"))
	if cond == "" {
		if v := strIn(node.Config, "until_contains"); v != "" {
			cond, mode = "contains:"+v, "until"
		} else if v := strIn(node.Config, "while_contains"); v != "" {
			cond, mode = "contains:"+v, "while"
		} else {
			cond = strings.TrimSpace(firstNonEmpty(strIn(inputs, "objective"), node.Goal))
		}
	}
	if cond == "" {
		return failedWF("missing_condition", "条件循环缺条件（contains:文本 / status_ok 等）", ""), nil
	}
	maxRounds := 10
	if v, ok := numIn(node.Config, "max_iterations", "max_rounds"); ok {
		maxRounds = int(v)
	} else if v, ok := numIn(inputs, "max_iterations", "max_rounds"); ok {
		maxRounds = int(v)
	}
	if maxRounds <= 0 || maxRounds > maxLoopIterations {
		return failedWF("bad_max_iterations", fmt.Sprintf("最大轮次 %d 超出范围 [1,%d]", maxRounds, maxLoopIterations), ""), nil
	}
	return h.runLoop(ctx, node, inputs, maxRounds, nil, mode, cond)
}
