package nodekit

import (
	"encoding/json"
	"fmt"
	"lever/internal/kernel"
	"lever/internal/policy/approval"
	"lever/internal/policy/policy"
	"lever/internal/workflow/customnode"
	"lever/internal/workflow/workflow"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ApprovalBlastRadius extracts the concrete files/commands/hash
// a card must show from node config + resolved inputs, so approval
// is never a blind yes. Unknown shapes yield empty lists, which
// the UI renders as 未声明 rather than inventing scope.
func ApprovalBlastRadius(config, inputs map[string]any) (files, commands []string, hash, scope string) {
	collect := func(dst []string, m map[string]any, keys ...string) []string {
		for _, k := range keys {
			switch v := m[k].(type) {
			case string:
				if strings.TrimSpace(v) != "" {
					dst = append(dst, v)
				}
			case []string:
				dst = append(dst, v...)
			case []any:
				for _, e := range v {
					if str, ok := e.(string); ok && strings.TrimSpace(str) != "" {
						dst = append(dst, str)
					}
				}
			}
		}
		return dst
	}
	for _, m := range []map[string]any{config, inputs} {
		if m == nil {
			continue
		}
		files = collect(files, m, "files", "file", "path", "paths", "target", "targets", "from", "to", "dest", "source")
		commands = collect(commands, m, "commands", "command", "cmd", "program")
		// hash is never taken from config/inputs: a model could
		// forge it. Callers set the server-computed content hash.
		if scope == "" {
			scope = StrIn(m, "scope")
		}
	}
	// program + args reads as one command line.
	if len(commands) > 0 {
		for _, m := range []map[string]any{config, inputs} {
			if m == nil {
				continue
			}
			if args := collect(nil, m, "args"); len(args) > 0 {
				commands[len(commands)-1] += " " + strings.Join(args, " ")
				break
			}
		}
	}
	dedupe := func(in []string) []string {
		seen := map[string]bool{}
		out := in[:0]
		for _, v := range in {
			if !seen[v] {
				seen[v] = true
				out = append(out, v)
			}
		}
		return out
	}
	return dedupe(files), dedupe(commands), hash, scope
}

// ApprovalContentHash is the card hash of this node attempt,
// computed server-side over the normalized resolved inputs +
// config (approval.NodeContentHash, ADR-0008). Model-supplied hash
// fields are stripped before hashing and never trusted. The same
// hash is recomputed on the approved re-run and must match the
// approved card's pin, or the node is carded again.
func ApprovalContentHash(n workflow.Node, resolved map[string]any) string {
	return approval.NodeContentHash(string(n.Type), n.Preset, string(n.Role),
		string(n.SideEffect), n.Config, resolved)
}

func ApprovalJSON(v any, maxRunes int) string {
	if v == nil {
		return ""
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return TruncateStr(fmt.Sprint(v), maxRunes)
	}
	return TruncateStr(string(raw), maxRunes)
}

// ApprovalDetail renders, per node type, exactly what will happen:
// script/code text, method+URL+allow_private, browser action+args,
// MCP tool+args, move from->to, write target + overwrite state.
// Human-readable plain text for the card's detail field.
func ApprovalDetail(n workflow.Node, resolved map[string]any, workspace string) string {
	get := func(keys ...string) string {
		if v := StrIn(resolved, keys...); v != "" {
			return v
		}
		return StrIn(n.Config, keys...)
	}
	getBool := func(key string) bool {
		return BoolIn(resolved, key) || BoolIn(n.Config, key)
	}
	existsNote := func(p string) string {
		if p == "" {
			return ""
		}
		abs := p
		if !filepath.IsAbs(abs) && workspace != "" {
			abs = filepath.Join(workspace, filepath.FromSlash(p))
		}
		if _, err := filepath.Abs(abs); err == nil {
			if _, err := os.Stat(abs); err == nil {
				return "（目标已存在，将覆盖）"
			}
		}
		return "（目标不存在，新建）"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "节点 %s（%s", n.ID, n.Type)
	if n.Preset != "" {
		fmt.Fprintf(&b, "/%s", n.Preset)
	}
	fmt.Fprintf(&b, "）· 权限动作 %s\n", policy.ActionOf(policy.NodeSpec{
		Type: n.Type, Preset: n.Preset, Config: n.Config, Inputs: resolved}))

	switch {
	case n.Preset == "shell":
		fmt.Fprintf(&b, "执行 shell 脚本（目录 %s）：\n%s\n",
			FirstNonEmpty(get("dir"), "workspace"), get("script", "command"))
	case n.Preset == "run_command":
		args := ApprovalJSON(FirstAny(resolved["args"], n.Config["args"]), 2000)
		fmt.Fprintf(&b, "执行命令：%s %s（目录 %s）\n",
			get("program", "command"), args, FirstNonEmpty(get("dir"), "workspace"))
	case n.Type == kernel.NodeCode:
		fmt.Fprintf(&b, "执行 %s 代码：\n%s\n",
			FirstNonEmpty(n.Preset, get("language", "lang")), get("code", "script"))
	case n.Type == kernel.NodeHTTP:
		method := strings.ToUpper(FirstNonEmpty(get("method"), "GET"))
		fmt.Fprintf(&b, "HTTP 请求：%s %s\nallow_private=%v（true=允许访问本机/内网地址）\n",
			method, get("url"), getBool("allow_private"))
		if h := FirstAny(resolved["headers"], n.Config["headers"]); h != nil {
			fmt.Fprintf(&b, "headers：%s\n", ApprovalJSON(MaskSecretValues(h), 2000))
		}
		if body := get("body"); body != "" {
			fmt.Fprintf(&b, "body（%d 字节）：\n%s\n", len(body), TruncateStr(body, 2000))
		}
	case n.Type == kernel.NodeBrowser:
		if n.Preset == "act" {
			fmt.Fprintf(&b, "浏览器动作：%s\n参数：%s\n",
				get("action", "tool"), ApprovalJSON(FirstAny(resolved["args"], resolved), 3000))
		} else {
			fmt.Fprintf(&b, "浏览器 %s：%s\n", n.Preset, get("url"))
		}
	case n.Type == kernel.NodeMCP:
		fmt.Fprintf(&b, "MCP 服务 %s 调用工具 %s\n参数：%s\n",
			n.Preset, get("tool", "tool_name"), ApprovalJSON(resolved["args"], 3000))
	case n.Type == kernel.NodeSkill:
		fmt.Fprintf(&b, "Skill %s\n目标：%s\n", n.Preset,
			TruncateStr(get("objective", "prompt", "task", "text"), 2000))
	case n.Type == kernel.NodeCustom:
		if def, err := customnode.FromSnapshot(n.Config["custom_definition"]); err == nil {
			fmt.Fprintf(&b, "自定义节点「%s」（%s）\n", def.Name, def.Execution.Kind)
			switch def.Execution.Kind {
			case customnode.KindCode:
				fmt.Fprintf(&b, "语言 %s，代码：\n%s\n", def.Execution.Language, def.Execution.Code)
			case customnode.KindHTTP:
				fmt.Fprintf(&b, "HTTP：%s %s\nallow_private=%v\nbody：%s\n",
					FirstNonEmpty(def.Execution.Method, "GET"), def.Execution.URL,
					getBool("allow_private"), TruncateStr(def.Execution.Body, 2000))
			case customnode.KindSubgraph:
				if w := def.Execution.Workflow; w != nil {
					fmt.Fprintf(&b, "package 内层工作流：%d 个节点、%d 条边、%d 个内嵌自定义节点定义\n",
						len(w.Nodes), len(w.Edges), len(w.CustomNodes))
					for _, n := range w.Nodes {
						fmt.Fprintf(&b, "- %v（%v）\n", n["id"], n["type"])
					}
				}
			default:
				fmt.Fprintf(&b, "prompt：%s\n", TruncateStr(def.Execution.Prompt, 2000))
			}
		}
		fmt.Fprintf(&b, "输入：%s\n", ApprovalJSON(PublicInputs(resolved), 3000))
	case n.Preset == "file_write":
		dest := get("path", "file", "filepath", "to", "dest")
		content := get("content")
		fmt.Fprintf(&b, "写入文件：%s%s，overwrite=%v\n内容（%d 字节）：\n%s\n",
			dest, existsNote(dest), getBool("overwrite"), len(content),
			TruncateStr(content, 2000))
	case n.Preset == "file_move" || n.Preset == "file_copy":
		verb := "移动"
		if n.Preset == "file_copy" {
			verb = "复制"
		}
		if plan := PlanEntries(resolved, n.Config); len(plan) > 0 {
			fmt.Fprintf(&b, "%s %d 个文件（overwrite=%v）：\n", verb, len(plan), getBool("overwrite"))
			for _, m := range plan {
				fmt.Fprintf(&b, "- %s → %s%s\n", m[0], m[1], existsNote(m[1]))
			}
		} else {
			fmt.Fprintf(&b, "%s：%s → %s%s，overwrite=%v\n", verb,
				get("from", "source"), get("to", "dest", "destination"),
				existsNote(get("to", "dest", "destination")), getBool("overwrite"))
		}
	case n.Preset == "file_trash":
		fmt.Fprintf(&b, "移入回收站（删除）：%s\n", get("path", "file"))
	case strings.HasPrefix(n.Preset, "file_"):
		fmt.Fprintf(&b, "文件操作 %s：%s\n", n.Preset, get("path", "file", "dir"))
	case n.Type == kernel.NodeFetch:
		fmt.Fprintf(&b, "抓取 URL：%s %s\n", get("url"), ApprovalJSON(resolved["urls"], 1000))
	case n.Type == kernel.NodeSearch:
		fmt.Fprintf(&b, "搜索：%s\n", get("query", "q", "topic"))
	case n.Type == kernel.NodeLLM || n.Type == kernel.NodeDispatch:
		fmt.Fprintf(&b, "子 agent 角色 %s\n目标：%s\n", FirstNonEmpty(string(n.Role), n.Preset),
			TruncateStr(FirstNonEmpty(get("objective", "prompt", "task", "text"), n.Goal), 3000))
	default:
		if goal := FirstNonEmpty(n.Goal, get("objective", "prompt", "text")); goal != "" {
			fmt.Fprintf(&b, "目标：%s\n", TruncateStr(goal, 2000))
		}
		if in := PublicInputs(resolved); len(in) > 0 {
			fmt.Fprintf(&b, "输入：%s\n", ApprovalJSON(in, 3000))
		}
	}
	probe := policy.NodeSpec{Type: n.Type, Preset: n.Preset, Config: n.Config, Inputs: resolved}
	for _, pth := range policy.NodePaths(probe) {
		switch {
		case policy.IsSecretPath(pth):
			fmt.Fprintf(&b, "⚠ 密钥/凭据路径：%s\n", pth)
		case policy.IsSensitivePath(pth):
			fmt.Fprintf(&b, "⚠ 敏感目标路径：%s\n", pth)
		}
	}
	return TruncateStr(strings.TrimSpace(b.String()), 12000)
}

func PlanEntries(resolved, config map[string]any) [][2]string {
	var out [][2]string
	for _, src := range []map[string]any{resolved, config} {
		switch plan := src["plan"].(type) {
		case []any:
			for _, item := range plan {
				if m, ok := item.(map[string]any); ok {
					from, _ := m["from"].(string)
					to, _ := m["to"].(string)
					if to == "" {
						to, _ = m["dest"].(string)
					}
					out = append(out, [2]string{from, to})
				}
			}
		case []map[string]any:
			for _, m := range plan {
				from, _ := m["from"].(string)
				to, _ := m["to"].(string)
				out = append(out, [2]string{from, to})
			}
		}
		if len(out) > 0 {
			break
		}
	}
	return out
}

// createApprovalCard registers a card, refreshing an existing
// pending card for the same node, and minting a fresh id when the
// deterministic id was already decided/expired (decided cards are
// never resurrected; a genuine re-run asks again on a new card).
func (a *Deps) CreateApprovalCard(req approval.Request) {
	if a == nil || a.Approvals == nil {
		return
	}
	if pending, err := a.Approvals.Pending(); err == nil {
		for _, p := range pending {
			if p.WorkflowID == req.WorkflowID && p.NodeID == req.NodeID {
				req.ID = p.ID
				break
			}
		}
	}
	if _, err := a.Approvals.Create(req); err != nil {
		req.ID = req.ID + "-r" + fmt.Sprint(time.Now().UnixNano())
		if _, err2 := a.Approvals.Create(req); err2 != nil && a.Log != nil {
			a.Log.Warn("approval_create_failed", "workflow_id", req.WorkflowID,
				"node_id", req.NodeID, "error", err2.Error())
		}
	}
}

// approvedCardHash returns the content hash pinned by the most
// recent approved card for this workflow node, or "" when no such
// card exists (scheduler-only approval, unknown-review re-run).
func (a *Deps) ApprovedCardHash(wfID, nodeID string) string {
	if a == nil || a.Approvals == nil {
		return ""
	}
	hist, err := a.Approvals.History(0) // decided, newest first
	if err != nil {
		return ""
	}
	for _, r := range hist {
		if r.WorkflowID == wfID && r.NodeID == nodeID &&
			r.Status == approval.StatusApproved {
			return r.ContentHash
		}
	}
	return ""
}
