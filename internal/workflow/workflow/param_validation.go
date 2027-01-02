package workflow

// Node parameter value validation (v0.30): catch bad parameter
// VALUES at fill-in / submit time instead of at execution time in
// the task centre. The canvas form (nodeSchema.js) declares the
// fields; handlers read them from inputs (config lifted). This
// file is the backend mirror: path-like fields must look like
// paths (not natural-language sentences) and, when a workspace is
// known, input paths must exist; URL fields must parse; numeric
// and enum fields must be in range.
//
// Severity: "error" blocks running, "warning" is shown but does
// not block (e.g. an output parent directory that file_write
// would auto-create, or a path with spaces that may be a real
// filename). Values containing {{...}} placeholders (bindings,
// {{param.x}}, loop {{_item}}/{{iteration}}) are skipped: their
// real value only exists at run time.

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"unicode"
)

// ParamProblem is one parameter-value problem, shaped like the
// canvas problems[] entries ({code,node_id,message,fix}) plus
// field/severity for precise UI highlighting.
type ParamProblem struct {
	NodeID   string `json:"node_id,omitempty"`
	Field    string `json:"field,omitempty"`
	Code     string `json:"code"`
	Severity string `json:"severity"` // error | warning
	// Message/Fix are model-facing (English); UserMessage is the
	// Chinese wording the canvas banner renders.
	Message     string `json:"message"`
	UserMessage string `json:"user_message,omitempty"`
	Fix         string `json:"fix"`
}

// Blocking reports whether the problem must stop a run.
func (p ParamProblem) Blocking() bool { return p.Severity != "warning" }

// schemaRange returns the declared numeric range of a field from
// the declarative schema (schema.go); backendMax > 0 tightens the
// upper bound beyond the canvas declaration (safety caps the form
// does not show, e.g. timer delay <= 24h).
func schemaRange(t NodeType, key string, backendMax float64) (float64, float64) {
	min, max := 0.0, backendMax
	if schema, ok := SchemaFor(t); ok {
		if f, ok := schema.Field(key); ok {
			if f.Min != nil {
				min = *f.Min
			}
			if f.Max != nil && (max == 0 || *f.Max < max) {
				max = *f.Max
			}
		}
	}
	return min, max
}

type paramValidator struct {
	node      Node
	workspace string
	out       []ParamProblem
}

// add records one problem: msg is the English model-facing text,
// userMsg its Chinese banner wording, fix the English repair hint.
func (v *paramValidator) add(field, code, severity, msg, userMsg, fix string) {
	v.out = append(v.out, ParamProblem{
		NodeID: v.node.ID, Field: field, Code: code,
		Severity: severity, Message: msg, UserMessage: userMsg, Fix: fix,
	})
}

// value resolves a parameter the way handlers see it: inputs win,
// config is the fallback (convert lifts config into inputs only
// when inputs lacks the key).
func (v *paramValidator) value(key string) (any, bool) {
	if val, ok := v.node.Inputs[key]; ok && val != nil {
		if s, isStr := val.(string); !isStr || strings.TrimSpace(s) != "" {
			return val, true
		}
	}
	val, ok := v.node.Config[key]
	return val, ok && val != nil
}

func (v *paramValidator) str(key string) string {
	val, _ := v.value(key)
	s, _ := val.(string)
	return strings.TrimSpace(s)
}

// hasPlaceholder: {{binding}}, {{param.x}}, {{_item}} etc. are
// resolved at run time; never judge their literal text.
func hasPlaceholder(s string) bool { return strings.Contains(s, "{{") }

// ValidateNodeParams checks parameter values syntactically (no
// filesystem access). ValidateNodeParamsInWorkspace additionally
// checks input-path existence against workspace (relative paths
// resolve inside it, exactly like the file handlers; absolute
// paths are checked as-is). Empty workspace skips existence.
func ValidateNodeParams(n Node) []ParamProblem {
	return ValidateNodeParamsInWorkspace(n, "")
}

func ValidateNodeParamsInWorkspace(n Node, workspace string) []ParamProblem {
	v := &paramValidator{node: n, workspace: workspace}
	v.check()
	// Loop containers carry a subgraph in config; its nodes get
	// the same checks (their {{_item}} values are skipped above).
	if sg, ok := n.Config["subgraph"].(map[string]any); ok {
		if nodes, ok := sg["nodes"].([]any); ok {
			for _, raw := range nodes {
				m, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				inner := Node{
					ID:     strOf(m["id"]),
					Type:   NodeType(strOf(m["type"])),
					Preset: strOf(m["preset"]),
				}
				inner.Config, _ = m["config"].(map[string]any)
				inner.Inputs, _ = m["inputs"].(map[string]any)
				if obj := strOf(m["objective"]); obj != "" {
					if inner.Inputs == nil {
						inner.Inputs = map[string]any{}
					}
					if _, exists := inner.Inputs["objective"]; !exists {
						inner.Inputs["objective"] = obj
					}
				}
				v.out = append(v.out, ValidateNodeParamsInWorkspace(inner, workspace)...)
			}
		}
	}
	return v.out
}

func strOf(v any) string {
	s, _ := v.(string)
	return s
}

func (v *paramValidator) check() {
	n := v.node
	// Role enum (config.role from the canvas form).
	if role := v.str("role"); role != "" && !hasPlaceholder(role) && !Role(role).Valid() {
		v.add("role", "invalid_enum", "error",
			fmt.Sprintf("node %s role=%q is not a valid role", n.ID, role),
			fmt.Sprintf("节点 %s 的 role=%q 不是合法角色", n.ID, role),
			"role must be one of researcher/analyst/coder/reviewer/planner/operator/writer")
	}
	switch n.Type {
	case NodeFile:
		switch n.Preset {
		case "file_list", "file_walk":
			v.pathField("path", pathInputDir, true)
		case "file_read", "file_trash":
			v.pathField("path", pathInputFile, true)
		case "file_write":
			v.pathField("path", pathOutput, true)
		case "file_move", "file_copy":
			v.pathField("from", pathInput, true)
			v.pathField("to", pathOutput, true)
			if plan, ok := v.value("plan"); ok {
				if list, ok := plan.([]any); ok {
					for i, e := range list {
						m, _ := e.(map[string]any)
						v.pathValue(fmt.Sprintf("plan[%d].from", i), strOf(m["from"]), pathInput, true)
						v.pathValue(fmt.Sprintf("plan[%d].to", i), strOf(m["to"]), pathOutput, true)
					}
				}
			}
		}
		v.numFieldRange("max_bytes", 0)
		v.numFieldRange("max_entries", 2000)
	case NodeTool:
		switch n.Preset {
		case "file_list":
			v.pathField("path", pathInputDir, true)
		case "file_read":
			v.pathField("path", pathInputFile, true)
			v.numFieldRange("max_bytes", 0)
		case "run_command":
			if v.str("program") == "" {
				v.add("program", "missing_param_value", "error",
					"node "+n.ID+" has no program (the program to run)",
					"节点 "+n.ID+" 没填 program（要运行的程序）",
					"set program in the node parameters, e.g. go / git / python3 (must be allowlisted)")
			} else {
				v.naturalLanguage("program", v.str("program"))
			}
			v.pathField("dir", pathInputDir, false)
		case "shell":
			if v.str("script") == "" {
				v.add("script", "missing_param_value", "error",
					"node "+n.ID+" has no script (script content)",
					"节点 "+n.ID+" 没填 script（脚本内容）",
					"set the script in the node parameters")
			}
			v.pathField("dir", pathInputDir, false)
		}
	case NodeDocExtract:
		p := v.pathField("path", pathInputFile, true)
		if p != "" && !hasPlaceholder(p) {
			ext := strings.ToLower(filepath.Ext(p))
			if ext != ".txt" && ext != ".md" && ext != ".pdf" {
				v.add("path", "invalid_param_value", "error",
					fmt.Sprintf("node %s path=%q is not txt/md/pdf; doc_extract cannot extract it", n.ID, p),
					fmt.Sprintf("节点 %s 的 path=%q 不是 txt/md/pdf，doc_extract 无法提取", n.ID, p),
					"use a .txt / .md / .pdf file path")
			}
		}
	case NodeMemory:
		if n.Preset == "memory_read" {
			v.pathField("path", pathInputFile, false)
		}
	case NodeApproval:
		if files, ok := v.value("files"); ok {
			for i, f := range stringList(files) {
				v.pathValue(fmt.Sprintf("files[%d]", i), f, pathAny, false)
			}
		}
	case NodeFetch:
		urls := []string{}
		if u := v.str("url"); u != "" {
			urls = append(urls, u)
		}
		if raw, ok := v.value("urls"); ok {
			urls = append(urls, stringList(raw)...)
		}
		if len(urls) == 0 {
			v.add("url", "missing_param_value", "error",
				"node "+n.ID+" has no url (the URL to fetch)",
				"节点 "+n.ID+" 没填 url（要抓取的网址）",
				"set a URL starting with https:// in the node parameters")
		}
		for _, u := range urls {
			v.urlValue("url", u)
		}
		if len(urls) > 3 {
			v.add("urls", "invalid_param_value", "warning",
				fmt.Sprintf("node %s has %d URLs; fetch fetches at most the first 3", n.ID, len(urls)),
				fmt.Sprintf("节点 %s 填了 %d 个 URL，fetch 最多抓前 3 个", n.ID, len(urls)),
				"cut to 3 or fewer, or split into several fetch nodes")
		}
	case NodeHTTP:
		if m := strings.ToUpper(v.str("method")); m != "" && !hasPlaceholder(m) {
			if !containsStr(FieldOptions(NodeHTTP, "method"), m) {
				v.add("method", "invalid_enum", "error",
					fmt.Sprintf("node %s method=%q is not a valid HTTP method", n.ID, m),
					fmt.Sprintf("节点 %s 的 method=%q 不是合法 HTTP 方法", n.ID, m),
					"method must be one of GET/POST/PUT/PATCH/DELETE/HEAD")
			}
		}
		v.urlField("url", true)
		v.numFieldRange("timeout_ms", 0)
	case NodeBrowser:
		switch n.Preset {
		case "open_page":
			v.urlField("url", true)
		case "snapshot":
			v.numFieldRange("offset", 0)
			v.numFieldRange("limit", 0)
		case "act":
			action := v.str("action")
			if action != "" && !hasPlaceholder(action) {
				if !containsStr(FieldOptions(NodeBrowser, "action"), action) {
					v.add("action", "invalid_enum", "error",
						fmt.Sprintf("node %s action=%q is not a valid browser action", n.ID, action),
						fmt.Sprintf("节点 %s 的 action=%q 不是合法浏览器动作", n.ID, action),
						"action must be one of navigate/snapshot/click/type/press/scroll/wait/screenshot/source/mouse/screenshot_grid")
				}
			}
			if args, ok := v.value("args"); ok {
				if m, ok := args.(map[string]any); ok {
					if action == "navigate" {
						v.urlValue("args.url", strOf(m["url"]))
					}
					if ref, ok := m["ref"]; ok {
						v.numValue("args.ref", ref, 0, 0)
					}
				}
			}
		}
	case NodeSearch:
		v.enumField("language", FieldOptions(NodeSearch, "language")...)
		v.enumField("time_range", FieldOptions(NodeSearch, "time_range")...)
	case NodeTimer:
		if _, ok := v.value("delay_seconds"); ok {
			v.numFieldRange("delay_seconds", 24*3600)
		}
		if _, ok := v.value("delay_ms"); ok {
			v.numField("delay_ms", 0, 24*3600*1000)
		}
	case NodeSchedule:
		if n.Preset == "cron" {
			if cron := v.str("cron"); cron != "" && !hasPlaceholder(cron) &&
				len(strings.Fields(cron)) != 5 {
				v.add("cron", "invalid_param_value", "error",
					fmt.Sprintf("node %s cron=%q is not a 5-field expression", n.ID, cron),
					fmt.Sprintf("节点 %s 的 cron=%q 不是 5 段表达式", n.ID, cron),
					"cron takes 5 fields, e.g. 0 9 * * * (daily at 9:00)")
			}
		}
	case NodeLoop:
		if n.Preset == "count" {
			v.numFieldRange("count", 0)
		}
		v.numFieldRange("batch_size", 0)
	case NodeCondLoop:
		v.numFieldRange("max_iterations", 0)
		v.conditionOp()
	case NodeCondition:
		v.conditionOp()
	case NodeKnowledge:
		v.numFieldRange("top_k", 0)
	case NodeAggregator:
		// "merge" is the legacy spelling of the canvas "" option.
		v.enumField("mode", append(FieldOptions(NodeAggregator, "mode"), "merge")...)
	case NodeCode:
		v.numFieldRange("timeout_ms", 0)
	case NodeDispatch:
		v.numFieldRange("timeout_ms", 0)
	}
}

func (v *paramValidator) conditionOp() {
	op := v.str("op")
	if op == "" {
		// Legacy expression form "contains:完成".
		expr := v.str("expression")
		if expr == "" {
			expr = v.str("condition")
		}
		if i := strings.Index(expr, ":"); i > 0 {
			op = expr[:i]
		} else if expr == "status_ok" {
			op = expr
		}
	}
	if op == "" || hasPlaceholder(op) {
		return
	}
	if !containsStr(FieldOptions(NodeCondition, "op"), op) {
		v.add("op", "invalid_enum", "error",
			fmt.Sprintf("node %s condition operator op=%q is invalid", v.node.ID, op),
			fmt.Sprintf("节点 %s 的条件运算符 op=%q 不合法", v.node.ID, op),
			"op must be one of contains/not_contains/equals/gt/lt/gte/lte/status_ok")
		return
	}
	if op == "gt" || op == "lt" || op == "gte" || op == "lte" {
		if arg := v.str("arg"); arg != "" && !hasPlaceholder(arg) {
			if _, err := strconv.ParseFloat(arg, 64); err != nil {
				v.add("arg", "invalid_param_value", "error",
					fmt.Sprintf("node %s is a numeric condition (%s) but arg=%q is not a number", v.node.ID, op, arg),
					fmt.Sprintf("节点 %s 是数值条件（%s），但 arg=%q 不是数字", v.node.ID, op, arg),
					"arg takes a number, e.g. 100")
			}
		}
	}
}

func (v *paramValidator) enumField(field string, allowed ...string) {
	val := v.str(field)
	if val == "" || hasPlaceholder(val) {
		return
	}
	for _, a := range allowed {
		if val == a {
			return
		}
	}
	v.add(field, "invalid_enum", "error",
		fmt.Sprintf("node %s %s=%q is not among the allowed values", v.node.ID, field, val),
		fmt.Sprintf("节点 %s 的 %s=%q 不在可选值内", v.node.ID, field, val),
		field+" must be one of: "+strings.Join(allowed, " / "))
}

// numField checks a numeric parameter: present-but-non-numeric and
// out-of-range are hard errors. max<=0 means no upper bound.
// Absent/empty is fine (handler defaults apply).
func containsStr(list []string, s string) bool {
	for _, e := range list {
		if e == s {
			return true
		}
	}
	return false
}

// numFieldRange checks a numeric parameter against its declared
// schema range (backendMax tightens the cap; see schemaRange).
func (v *paramValidator) numFieldRange(field string, backendMax float64) {
	min, max := schemaRange(v.node.Type, field, backendMax)
	v.numField(field, min, max)
}

func (v *paramValidator) numField(field string, min, max float64) {
	val, ok := v.value(field)
	if !ok {
		return
	}
	v.numValue(field, val, min, max)
}

func (v *paramValidator) numValue(field string, val any, min, max float64) {
	if s, isStr := val.(string); isStr {
		s = strings.TrimSpace(s)
		if s == "" || hasPlaceholder(s) {
			return
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			v.add(field, "invalid_param_value", "error",
				fmt.Sprintf("node %s %s=%q is not a number", v.node.ID, field, s),
				fmt.Sprintf("节点 %s 的 %s=%q 不是数字", v.node.ID, field, s),
				field+" takes a number")
			return
		}
		val = f
	}
	f, ok := toFloat(val)
	if !ok {
		v.add(field, "invalid_param_value", "error",
			fmt.Sprintf("node %s %s is not a number", v.node.ID, field),
			fmt.Sprintf("节点 %s 的 %s 不是数字", v.node.ID, field),
			field+" takes a number")
		return
	}
	if f < min || (max > 0 && f > max) {
		rng := fmt.Sprintf(">= %g", min)
		if max > 0 {
			rng = fmt.Sprintf("[%g, %g]", min, max)
		}
		v.add(field, "invalid_param_value", "error",
			fmt.Sprintf("node %s %s=%g is out of range %s", v.node.ID, field, f, rng),
			fmt.Sprintf("节点 %s 的 %s=%g 超出范围 %s", v.node.ID, field, f, rng),
			"bring "+field+" into range "+rng)
	}
}

func toFloat(val any) (float64, bool) {
	switch t := val.(type) {
	case float64:
		return t, true
	case float32:
		return float64(t), true
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	case json.Number:
		f, err := t.Float64()
		return f, err == nil
	}
	return 0, false
}

func stringList(val any) []string {
	switch t := val.(type) {
	case []any:
		out := []string{}
		for _, e := range t {
			if s, ok := e.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	case []string:
		return t
	case string:
		out := []string{}
		for _, line := range strings.FieldsFunc(t, func(r rune) bool {
			return r == '\n' || r == ','
		}) {
			if s := strings.TrimSpace(line); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func (v *paramValidator) urlField(field string, required bool) {
	u := v.str(field)
	if u == "" {
		if required {
			v.add(field, "missing_param_value", "error",
				"node "+v.node.ID+" has no "+field+" (URL)",
				"节点 "+v.node.ID+" 没填 "+field+"（网址）",
				"set a URL starting with https:// in the node parameters")
		}
		return
	}
	v.urlValue(field, u)
}

func (v *paramValidator) urlValue(field, u string) {
	u = strings.TrimSpace(u)
	if u == "" || hasPlaceholder(u) {
		return
	}
	parsed, err := url.Parse(u)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Host == "" || strings.ContainsAny(u, " \t\r\n") {
		v.add(field, "invalid_url", "error",
			fmt.Sprintf("node %s %s=%q is not a valid http(s) URL", v.node.ID, field, u),
			fmt.Sprintf("节点 %s 的 %s=%q 不是合法 http(s) URL", v.node.ID, field, u),
			field+" takes a full URL, e.g. https://example.com/page (not a natural-language description)")
	}
}

type pathKind int

const (
	pathAny       pathKind = iota // syntax only (approval file list)
	pathInput                     // must exist (file or dir)
	pathInputFile                 // must exist, not a directory
	pathInputDir                  // must exist, a directory
	pathOutput                    // may not exist; parent checked
)

func (v *paramValidator) pathField(field string, kind pathKind, required bool) string {
	p := v.str(field)
	v.pathValue(field, p, kind, required)
	return p
}

func (v *paramValidator) pathValue(field, p string, kind pathKind, required bool) {
	p = strings.TrimSpace(p)
	if p == "" {
		if required {
			v.add(field, "missing_param_value", "error",
				"node "+v.node.ID+" has no "+field+" (path)",
				"节点 "+v.node.ID+" 没填 "+field+"（路径）",
				"set a path in the node parameters, e.g. docs/report.md (workspace-relative)")
		}
		return
	}
	if hasPlaceholder(p) {
		return
	}
	if v.naturalLanguage(field, p) {
		return // already reported; existence would only add noise
	}
	if strings.ContainsRune(p, '\x00') {
		v.add(field, "invalid_path", "error",
			"node "+v.node.ID+" "+field+" contains illegal characters",
			"节点 "+v.node.ID+" 的 "+field+" 含非法字符",
			field+" takes a real file path")
		return
	}
	// Windows-invalid filename characters (drive colon allowed).
	rest := p
	if len(rest) >= 2 && rest[1] == ':' {
		rest = rest[2:]
	}
	if strings.ContainsAny(rest, `<>:"|?*`) {
		v.add(field, "invalid_path", "error",
			fmt.Sprintf("node %s %s=%q contains illegal path characters < > : \" | ? *", v.node.ID, field, p),
			fmt.Sprintf("节点 %s 的 %s=%q 含路径非法字符 < > : \" | ? *", v.node.ID, field, p),
			field+" takes a real file path, not descriptive text")
		return
	}
	if v.workspace == "" || kind == pathAny {
		return
	}
	abs, ok := v.resolveForCheck(p)
	if !ok {
		return // e.g. Windows path checked on Linux: cannot stat
	}
	switch kind {
	case pathInput, pathInputFile, pathInputDir:
		st, err := os.Stat(abs)
		if err != nil {
			v.add(field, "path_not_found", "error",
				fmt.Sprintf("node %s %s=%q does not exist (resolved to %s)", v.node.ID, field, p, abs),
				fmt.Sprintf("节点 %s 的 %s=%q 不存在（解析为 %s）", v.node.ID, field, p, abs),
				"use an existing path (relative paths root at the workspace), or generate it with an upstream node first")
			return
		}
		if kind == pathInputDir && !st.IsDir() {
			v.add(field, "path_not_found", "error",
				fmt.Sprintf("node %s %s=%q is a file, not a directory", v.node.ID, field, p),
				fmt.Sprintf("节点 %s 的 %s=%q 是文件不是目录", v.node.ID, field, p),
				field+" takes a directory path")
		}
		if kind == pathInputFile && st.IsDir() {
			v.add(field, "path_not_found", "error",
				fmt.Sprintf("node %s %s=%q is a directory, not a file", v.node.ID, field, p),
				fmt.Sprintf("节点 %s 的 %s=%q 是目录不是文件", v.node.ID, field, p),
				field+" takes a file path")
		}
	case pathOutput:
		parent := filepath.Dir(abs)
		if st, err := os.Stat(parent); err != nil {
			// file_write/move/copy MkdirAll the parent, so this
			// is a heads-up, not a blocker.
			v.add(field, "path_parent_missing", "warning",
				fmt.Sprintf("node %s %s=%q parent directory does not exist; it will be created at run time", v.node.ID, field, p),
				fmt.Sprintf("节点 %s 的 %s=%q 父目录不存在，运行时会自动创建", v.node.ID, field, p),
				"check the path is right; no need to create the directory first")
		} else if !st.IsDir() {
			v.add(field, "invalid_path", "error",
				fmt.Sprintf("node %s %s=%q parent path is not a directory; cannot write", v.node.ID, field, p),
				fmt.Sprintf("节点 %s 的 %s=%q 父路径不是目录，无法写入", v.node.ID, field, p),
				"change the target path; the parent must be a directory")
		}
		if _, err := os.Stat(abs); err == nil {
			if ow, _ := v.value("overwrite"); ow != true {
				v.add(field, "path_exists", "warning",
					fmt.Sprintf("node %s %s=%q already exists and overwrite is off; the run will fail", v.node.ID, field, p),
					fmt.Sprintf("节点 %s 的 %s=%q 已存在且未开 overwrite，运行时会失败", v.node.ID, field, p),
					"enable overwrite, or pick another target path")
			}
		}
	}
}

// resolveForCheck mirrors handler resolution: relative paths join
// the workspace, absolute paths are taken as-is. Returns ok=false
// when the path form cannot be stat'ed on this OS.
func (v *paramValidator) resolveForCheck(p string) (string, bool) {
	if isWindowsAbsPath(p) {
		if runtime.GOOS != "windows" {
			return "", false
		}
		return filepath.Clean(p), true
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p), true
	}
	ws, err := filepath.Abs(v.workspace)
	if err != nil {
		return "", false
	}
	return filepath.Join(ws, filepath.Clean(p)), true
}

func isWindowsAbsPath(p string) bool {
	if strings.HasPrefix(p, `\\`) {
		return true
	}
	return len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') &&
		((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z'))
}

var naturalMarkers = []string{
	"请", "帮我", "帮忙", "麻烦", "怎么", "如何", "为什么", "什么",
	"哪个", "哪些", "是否", "能不能", "可以吗", "谢谢", "我想",
	"需要你", "告诉我", "查一下", "看一下", "找一下", "处理一下",
	"please ", "help me", "how do", "how to", "what is", "can you",
}

// naturalLanguage reports (and records) when a path-like value is
// really a sentence. Strong signals are hard errors; weak signals
// (spaces, a long unbroken CJK run) are warnings, since real
// filenames can contain both. Returns true when a hard error was
// recorded.
func (v *paramValidator) naturalLanguage(field, p string) bool {
	hard := func() bool {
		v.add(field, "path_looks_like_sentence", "error",
			fmt.Sprintf("node %s %s=%q looks like a natural-language description, not a path", v.node.ID, field, p),
			fmt.Sprintf("节点 %s 的 %s=%q 看起来是自然语言描述，不是路径", v.node.ID, field, p),
			field+" takes only the path itself, e.g. docs/report.md; put the task in objective/goal")
		return true
	}
	if strings.ContainsAny(p, "\r\n") || strings.ContainsAny(p, "。！？；") {
		return hard()
	}
	lower := strings.ToLower(p)
	for _, m := range naturalMarkers {
		if strings.Contains(lower, m) {
			// A marker inside a real path segment with separators
			// and an extension is plausibly a filename; a bare
			// phrase is not.
			if !strings.ContainsAny(p, `/\`) {
				return hard()
			}
		}
	}
	words := strings.Fields(p)
	if len(words) >= 4 && !strings.ContainsAny(p, `/\`) {
		return hard()
	}
	if strings.HasSuffix(p, "吗") || strings.HasSuffix(p, "呢") ||
		strings.HasSuffix(p, "吧") || strings.HasSuffix(p, "?") {
		if !strings.ContainsAny(p, `/\`) {
			return hard()
		}
	}
	// Weak signals -> warning only.
	cjk := 0
	for _, r := range p {
		if unicode.Is(unicode.Han, r) {
			cjk++
		}
	}
	if len(words) >= 2 && cjk >= 4 && !strings.ContainsAny(p, `/\`) {
		v.add(field, "path_looks_like_sentence", "warning",
			fmt.Sprintf("node %s %s=%q looks like a sentence rather than a path; please confirm", v.node.ID, field, p),
			fmt.Sprintf("节点 %s 的 %s=%q 像一句话而不是路径，请确认", v.node.ID, field, p),
			"ignore if it is a real file name; otherwise use a real path")
	} else if cjk > 16 && !strings.ContainsAny(p, `/\.`) {
		v.add(field, "path_looks_like_sentence", "warning",
			fmt.Sprintf("node %s %s=%q is a long Chinese string with no extension/separator; confirm it is a path", v.node.ID, field, p),
			fmt.Sprintf("节点 %s 的 %s=%q 是长中文串且无扩展名/分隔符，请确认是路径", v.node.ID, field, p),
			"ignore if it is a real file name; otherwise use a real path")
	}
	return false
}
