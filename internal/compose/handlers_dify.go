package compose

// Dify-style node handlers: knowledge / condition / classifier /
// code / template / aggregator / assigner / extractor / doc_extract /
// http / start / end.
//
// Branch contract with the executor: condition emits
// data.branch="true"|"false", classifier emits data.branch=<category>;
// a downstream node gates on it via config.branch / config.branches
// and is skipped on mismatch, while aggregator/end tolerate skipped
// branches (see workflow.Executor).
//
// Approval contract: code (L3), http (L3) and knowledge
// write_candidate (L2) refuse to act until approved — either the
// scheduler policy gate suspended the node and this is the approved
// re-run (config.approved / inputs._approved), or they return a
// needs_approval envelope themselves (direct Executor path).
//
// Honest sandbox note for code nodes: execution is controlled, not
// a strong sandbox. Approved code runs as the current OS user in a
// temp working directory with a PATH-only environment (no secrets),
// a hard timeout and capped output — but there is no filesystem or
// network isolation guarantee. The approval gate is the security
// boundary; only approve code you would run yourself.

import (
	"lever/prompt"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"lever/internal/knowledge"
	"lever/internal/tools"
	"lever/internal/workflow"
)

// ---- shared helpers ----

// difyApproved reports whether this attempt is the human-approved
// re-run (executor sets inputs._approved; the scheduler sets
// config.approved).
func difyApproved(node workflow.Node, inputs map[string]any) bool {
	return boolIn(inputs, "_approved") || boolIn(node.Config, "approved")
}

func difyNeedsApproval(summary, hint string) *workflow.Envelope {
	env := workflow.ApprovalEnvelope(difySummary(summary), hint)
	env.Data = map[string]any{"error_code": "needs_approval"}
	return env
}

// difySummary caps a summary well under the envelope limit
// (workflow.MaxSummaryRunes) so a long expression/URL/category can
// never invalidate the envelope.
func difySummary(s string) string {
	return difyTruncRunes(strings.TrimSpace(s), 200)
}

func difyTruncRunes(s string, max int) string {
	if r := []rune(s); len(r) > max {
		return string(r[:max])
	}
	return s
}

// difyCfgStr reads a string from config first, then inputs (canvas
// parameters live in config; bound upstream values land in inputs).
func difyCfgStr(node workflow.Node, inputs map[string]any, keys ...string) string {
	if v := strIn(node.Config, keys...); v != "" {
		return v
	}
	return strIn(inputs, keys...)
}

func difyMap(m map[string]any, key string) map[string]any {
	if m == nil {
		return nil
	}
	v, _ := m[key].(map[string]any)
	return v
}

// difyStrList normalizes the shapes a list parameter arrives in:
// comma/semicolon/、-separated string, []any, or []string.
func difyStrList(v any) []string {
	var out []string
	switch t := v.(type) {
	case string:
		for _, part := range strings.FieldsFunc(t, func(r rune) bool {
			return r == ',' || r == ';' || r == '，' || r == '、' || r == '\n'
		}) {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
	case []any:
		for _, e := range t {
			if s := strings.TrimSpace(difyStringify(e)); s != "" {
				out = append(out, s)
			}
		}
	case []string:
		for _, e := range t {
			if s := strings.TrimSpace(e); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

func difyStringify(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		if t {
			return "true"
		}
		return "false"
	default:
		raw, err := json.Marshal(t)
		if err != nil {
			return fmt.Sprint(t)
		}
		return string(raw)
	}
}

// difyPublicInputs drops internal underscore keys (_approved,
// _upstream, _prompt_stack, _workflow_id, ...).
func difyPublicInputs(inputs map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range inputs {
		if !strings.HasPrefix(k, "_") {
			out[k] = v
		}
	}
	return out
}

// difyText extracts the working text of a node: the first present
// conventional key, else the JSON of all public inputs.
func difyText(inputs map[string]any) string {
	for _, k := range []string{"text", "output", "content", "objective",
		"prompt", "question", "query", "input", "value", "result", "summary"} {
		if v, ok := inputs[k]; ok && v != nil {
			if s := difyStringify(v); strings.TrimSpace(s) != "" {
				return s
			}
		}
	}
	pub := difyPublicInputs(inputs)
	if len(pub) == 0 {
		return ""
	}
	raw, _ := json.Marshal(pub)
	return string(raw)
}

// difyModelReady reports whether a model call is actually possible
// (client wired and base_url/model configured).
func (h *handlers) difyModelReady() bool {
	if h.app == nil || h.app.llm == nil {
		return false
	}
	cur := h.app.llm.Settings()
	return cur.BaseURL != "" && cur.Model != ""
}

func difyUseModel(node workflow.Node, inputs map[string]any) bool {
	return boolIn(node.Config, "use_model") || boolIn(inputs, "use_model")
}

// ---- start / end ----

// start emits the workflow's entry variables: config.variables,
// inputs.variables and plain public inputs (later wins), as
// data.variables plus each variable flattened into data so
// {{start.data.<var>}} bindings work.
func (h *handlers) start(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	vars := map[string]any{}
	for _, src := range []map[string]any{
		difyMap(node.Config, "variables"), difyMap(node.Config, "values"),
		difyMap(inputs, "variables"), difyMap(inputs, "values"),
	} {
		for k, v := range src {
			vars[k] = v
		}
	}
	for k, v := range difyPublicInputs(inputs) {
		if k == "variables" || k == "values" {
			continue
		}
		vars[k] = v
	}
	data := map[string]any{}
	for k, v := range vars {
		data[k] = v
	}
	data["variables"] = vars
	if _, ok := data["output"]; !ok {
		if s := difyText(vars); s != "" {
			data["output"] = s
		} else {
			raw, _ := json.Marshal(vars)
			data["output"] = string(raw)
		}
	}
	return workflow.OKEnvelope(
		difySummary(fmt.Sprintf("开始节点：%d 个变量", len(vars))), data, nil), nil
}

// end collects inputs into data.output/text. config.output_keys
// (array or comma string) restricts collection to those keys, looked
// up in inputs and in nested variables/merged/extracted/collected
// maps; without it every public input is collected.
func (h *handlers) end(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	keys := difyStrList(node.Config["output_keys"])
	if len(keys) == 0 {
		keys = difyStrList(inputs["output_keys"])
	}
	collected := map[string]any{}
	if len(keys) > 0 {
		for _, k := range keys {
			if v, ok := inputs[k]; ok {
				collected[k] = v
				continue
			}
			for _, nest := range []string{"variables", "merged", "extracted", "collected"} {
				if m := difyMap(inputs, nest); m != nil {
					if v, ok := m[k]; ok {
						collected[k] = v
						break
					}
				}
			}
		}
	} else {
		collected = difyPublicInputs(inputs)
	}
	text := ""
	if s, ok := collected["output"].(string); ok && s != "" {
		text = s
	} else if s, ok := collected["text"].(string); ok && s != "" {
		text = s
	} else if len(collected) == 1 {
		for _, v := range collected {
			text = difyStringify(v)
		}
	} else {
		raw, _ := json.Marshal(collected)
		text = string(raw)
	}
	data := map[string]any{
		"output": text, "text": text,
		"collected": collected, "variables": collected,
	}
	return workflow.OKEnvelope(
		difySummary(fmt.Sprintf("结束节点：汇总 %d 项", len(collected))), data, nil), nil
}

// ---- condition (if_else) ----

var difyNumberRe = regexp.MustCompile(`-?\d+(?:\.\d+)?`)

// condition evaluates config.expression against the input text:
// contains:<text> / not_contains:<text> / equals:<text> /
// gt:<number> / lt:<number> / status_ok; a bare expression means
// contains. Emits data.branch="true"|"false" for downstream gating
// and passes the input text through as data.output/text.
func (h *handlers) condition(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	expr := strings.TrimSpace(difyCfgStr(node, inputs, "expression", "condition"))
	if expr == "" {
		expr = strings.TrimSpace(node.Goal)
	}
	if expr == "" {
		return failedWF("missing_expression",
			"条件节点缺少 expression（contains:文本 / equals:文本 / gt:数字 / status_ok）",
			"在节点参数里填 expression"), nil
	}
	text := difyText(inputs)
	op, arg := "contains", expr
	if i := strings.Index(expr, ":"); i > 0 {
		switch strings.ToLower(strings.TrimSpace(expr[:i])) {
		case "contains", "not_contains", "equals", "gt", "lt", "gte", "lte", "status":
			op = strings.ToLower(strings.TrimSpace(expr[:i]))
			arg = expr[i+1:]
		}
	}
	var result bool
	if expr == "status_ok" {
		result = difyStatusOK(inputs, text)
		op = "status_ok"
	}
	switch op {
	case "status_ok":
		// handled above
	case "contains":
		result = strings.Contains(text, arg)
	case "not_contains":
		result = !strings.Contains(text, arg)
	case "equals":
		result = strings.TrimSpace(text) == strings.TrimSpace(arg)
	case "status":
		result = difyStatusOK(inputs, text) && strings.TrimSpace(arg) == "ok"
	case "gt", "lt", "gte", "lte":
		threshold, err := strconv.ParseFloat(strings.TrimSpace(arg), 64)
		if err != nil {
			return failedWF("bad_expression",
				"条件表达式阈值不是数字："+expr, "形如 gt:10 / lt:0.5"), nil
		}
		value, ok := difyNumericValue(inputs, text)
		if !ok {
			return failedWF("condition_no_number",
				"条件求值失败：输入中提取不到数字，无法与 "+expr+" 比较",
				"上游输出需包含数字，或改用 contains 条件"), nil
		}
		switch op {
		case "gt":
			result = value > threshold
		case "lt":
			result = value < threshold
		case "gte":
			result = value >= threshold
		case "lte":
			result = value <= threshold
		}
	default:
		result = strings.Contains(text, expr)
	}
	branch := "false"
	if result {
		branch = "true"
	}
	data := map[string]any{
		"branch": branch, "result": result, "expression": expr,
		"output": text, "text": text,
	}
	verdict := "不成立"
	if result {
		verdict = "成立"
	}
	return workflow.OKEnvelope(
		difySummary("条件"+verdict+"（branch="+branch+"）："+expr), data, nil), nil
}

func difyStatusOK(inputs map[string]any, text string) bool {
	if s, ok := inputs["status"].(string); ok {
		return strings.EqualFold(strings.TrimSpace(s), "ok")
	}
	if b, ok := inputs["ok"].(bool); ok {
		return b
	}
	trimmed := strings.TrimSpace(text)
	if strings.EqualFold(trimmed, "ok") {
		return true
	}
	// Upstream envelope JSON passed through as text.
	var probe struct {
		Status string `json:"status"`
	}
	if json.Unmarshal([]byte(trimmed), &probe) == nil && probe.Status != "" {
		return strings.EqualFold(probe.Status, "ok")
	}
	return false
}

func difyNumericValue(inputs map[string]any, text string) (float64, bool) {
	for _, k := range []string{"value", "number", "score", "result", "output", "text"} {
		switch v := inputs[k].(type) {
		case float64:
			return v, true
		case int:
			return float64(v), true
		case int64:
			return float64(v), true
		case json.Number:
			if f, err := v.Float64(); err == nil {
				return f, true
			}
		}
	}
	if m := difyNumberRe.FindString(text); m != "" {
		if f, err := strconv.ParseFloat(m, 64); err == nil {
			return f, true
		}
	}
	return 0, false
}

// ---- classifier ----

// classifier assigns the input text to one of config.categories
// (comma string or array). Keyword rules (config.rules:
// {category: [keywords]}) win first, in category order; with no
// rules configured the category name itself is the keyword. Only
// when rules miss and config.use_model=true does it call the model,
// and the reply is validated against the category set. Emits
// data.category and data.branch=<category> for downstream gating.
func (h *handlers) classifier(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	categories := difyStrList(node.Config["categories"])
	if len(categories) == 0 {
		categories = difyStrList(inputs["categories"])
	}
	if len(categories) == 0 {
		return failedWF("missing_categories",
			"分类节点缺少 categories（逗号分隔或数组）", "在节点参数里填 categories"), nil
	}
	text := difyText(inputs)
	if strings.TrimSpace(text) == "" {
		return failedWF("empty_input", "分类节点输入文本为空", "把上游输出绑定到 text"), nil
	}
	rules := difyMap(node.Config, "rules")
	if rules == nil {
		rules = difyMap(inputs, "rules")
	}
	lower := strings.ToLower(text)
	for _, cat := range categories {
		keywords := difyStrList(rules[cat])
		if len(keywords) == 0 && len(rules) == 0 {
			keywords = []string{cat}
		}
		for _, kw := range keywords {
			if kw != "" && strings.Contains(lower, strings.ToLower(kw)) {
				return difyClassified(cat, "rule", kw, text), nil
			}
		}
	}
	if !difyUseModel(node, inputs) {
		return failedWF("classifier_no_match",
			"分类规则未命中任何分类（"+strings.Join(categories, "、")+"），且未启用模型分类",
			"补充 config.rules 关键词，或设 config.use_model=true 用模型分类"), nil
	}
	if !h.difyModelReady() {
		return failedWF("model_not_configured",
			"分类规则未命中且模型未配置完整（base_url/model_name），无法用模型分类",
			"在设置页配置模型，或补充 config.rules 关键词"), nil
	}
	system := prompt.Get("node-classifier.md")
	user := "分类：" + strings.Join(categories, "、") + "\n\n文本：\n" +
		difyTruncRunes(text, 8000) + "\n\n只输出一个分类名。"
	raw, err := h.chatWithLease(ctx, "workflow-"+node.ID, system, user, h.app.llm.Settings().MaxOutputTokens)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return failedWF("provider_error", "模型分类调用失败："+err.Error(), ""), nil
	}
	if cat, ok := difyMatchCategory(raw, categories); ok {
		return difyClassified(cat, "model", "", text), nil
	}
	out := failedWF("classifier_model_output",
		"模型分类输出不在分类集合内："+difyTruncRunes(strings.TrimSpace(raw), 80),
		"检查 categories 与模型输出，或补充关键词规则")
	out.Data["raw_output"] = truncateStr(raw, 2048)
	return out, nil
}

func difyClassified(category, via, keyword, text string) *workflow.Envelope {
	data := map[string]any{
		"category": category, "branch": category,
		"output": category, "text": text, "via": via,
	}
	if keyword != "" {
		data["matched_keyword"] = keyword
	}
	return workflow.OKEnvelope(
		difySummary("分类为「"+category+"」（"+via+"）"), data, nil)
}

// difyMatchCategory accepts an exact reply, else the longest
// category name contained in the reply (models love adding prose).
func difyMatchCategory(raw string, categories []string) (string, bool) {
	reply := strings.Trim(strings.TrimSpace(raw), "\"'“”‘’`。．.：: \t\r\n")
	for _, cat := range categories {
		if reply == cat {
			return cat, true
		}
	}
	best := ""
	for _, cat := range categories {
		if strings.Contains(reply, cat) && len([]rune(cat)) > len([]rune(best)) {
			best = cat
		}
	}
	return best, best != ""
}

// ---- code (python / javascript, controlled execution) ----

const (
	difyCodeDefaultTimeoutMs = 10_000
	difyCodeMaxTimeoutMs     = 60_000
	difyCodeMaxOutputBytes   = 64 << 10
)

// code runs config.code with the public inputs as JSON on stdin.
// Controlled, not sandboxed (see file header): approval first, temp
// cwd, PATH-only environment, timeout config.timeout_ms (default
// 10s, cap 60s), stdout/stderr each truncated at 64KB.
func (h *handlers) code(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	codeText := difyCfgStr(node, inputs, "code", "script")
	if strings.TrimSpace(codeText) == "" {
		return failedWF("missing_code", "代码节点缺少 config.code", "在节点参数里写代码"), nil
	}
	lang := strings.ToLower(firstNonEmpty(node.Preset,
		difyCfgStr(node, inputs, "language", "lang")))
	var interpCandidates []string
	var scriptName string
	switch lang {
	case "python", "python3", "py":
		interpCandidates = []string{"python3", "python"}
		scriptName = "main.py"
		lang = "python"
	case "javascript", "js", "node":
		interpCandidates = []string{"node"}
		scriptName = "main.js"
		lang = "javascript"
	default:
		return failedWF("unknown_language",
			"代码节点语言不支持："+lang+"（仅 python/javascript）", ""), nil
	}
	if !difyApproved(node, inputs) {
		return difyNeedsApproval(
			"代码节点需要审批后才能执行（"+lang+"，受控执行非强沙箱，批准即以当前用户权限运行）",
			"在审批中心核对代码后批准"), nil
	}
	interp := ""
	for _, cand := range interpCandidates {
		if path, err := exec.LookPath(cand); err == nil {
			interp = path
			break
		}
	}
	if interp == "" {
		return failedWF("interpreter_not_found",
			"找不到 "+lang+" 解释器（尝试了 "+strings.Join(interpCandidates, "/")+"），请先安装并加入 PATH",
			""), nil
	}
	timeoutMs := intIn(node.Config, "timeout_ms")
	if timeoutMs <= 0 {
		timeoutMs = intIn(inputs, "timeout_ms")
	}
	if timeoutMs <= 0 {
		timeoutMs = difyCodeDefaultTimeoutMs
	}
	if timeoutMs > difyCodeMaxTimeoutMs {
		timeoutMs = difyCodeMaxTimeoutMs
	}
	dir, err := os.MkdirTemp("", "pa-code-*")
	if err != nil {
		return failedWF("code_tempdir_failed", "创建临时目录失败："+err.Error(), ""), nil
	}
	defer os.RemoveAll(dir)
	scriptPath := filepath.Join(dir, scriptName)
	if err := os.WriteFile(scriptPath, []byte(codeText), 0o600); err != nil {
		return failedWF("code_write_failed", "写入脚本失败："+err.Error(), ""), nil
	}
	stdinJSON, _ := json.Marshal(difyPublicInputs(inputs))
	// Run through tools.RunLimitedOpts so timeout/cancel kills
	// the whole process tree (Unix process group / Windows Job
	// Object) and WaitDelay bounds pipe stragglers (R04-06: the
	// old exec.CommandContext killed only the interpreter,
	// leaving orphaned children holding the stdout pipe and
	// blocking cmd.Run past the timeout). RunLimited has no
	// stdin/separate-stderr support, so a tiny wrapper in the
	// temp dir spawns the real script with stdin=input.json,
	// stdout/stderr to files — script semantics (argv, stdin
	// fd, separate streams, exit code) are preserved, and the
	// wrapper+script+grandchildren all live inside the same
	// containment.
	if err := os.WriteFile(filepath.Join(dir, "input.json"), stdinJSON, 0o600); err != nil {
		return failedWF("code_write_failed", "写入输入失败："+err.Error(), ""), nil
	}
	wrapperName, wrapperCode := difyCodeWrapper(lang, scriptName)
	if err := os.WriteFile(filepath.Join(dir, wrapperName), []byte(wrapperCode), 0o600); err != nil {
		return failedWF("code_write_failed", "写入运行包装失败："+err.Error(), ""), nil
	}
	res, runErr := tools.RunLimitedOpts(ctx, tools.RunOptions{
		Name: interp,
		Args: []string{wrapperName},
		Dir:  dir,
		// PATH only: no API keys or other secrets reach the child.
		Env:       []string{"PATH=" + os.Getenv("PATH")},
		Timeout:   time.Duration(timeoutMs) * time.Millisecond,
		MaxOutput: difyCodeMaxOutputBytes,
	})
	stdoutText, stdoutTrunc := difyReadCapped(filepath.Join(dir, "stdout.txt"))
	stderrText, stderrTrunc := difyReadCapped(filepath.Join(dir, "stderr.txt"))
	if stderrText == "" && res.Output != "" && runErr != nil {
		// Wrapper itself failed before spawning the script.
		stderrText = res.Output
	}
	exitCode := res.ExitCode
	timedOut := errors.Is(runErr, context.DeadlineExceeded) && ctx.Err() == nil
	data := map[string]any{
		"stdout": stdoutText, "stderr": stderrText,
		"output":    strings.TrimSpace(stdoutText),
		"exit_code": exitCode, "language": lang,
		"truncated": stdoutTrunc || stderrTrunc || res.Truncated,
		"timed_out": timedOut, "timeout_ms": timeoutMs,
		"sandbox": "受控执行非强沙箱：审批+超时+临时目录+PATH-only 环境，无文件系统/网络隔离保证",
	}
	if parsed := difyParseJSONValue(strings.TrimSpace(stdoutText)); parsed != nil {
		data["parsed"] = parsed
	}
	if timedOut {
		env := failedWF("code_timeout",
			fmt.Sprintf("代码执行超时（%dms）已终止", timeoutMs), "缩短代码或调大 config.timeout_ms（上限 60s）")
		for k, v := range data {
			env.Data[k] = v
		}
		return env, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if runErr != nil || exitCode != 0 {
		env := failedWF("code_exit_nonzero",
			difySummary(fmt.Sprintf("%s 代码退出码 %d：%s", lang, exitCode,
				difyTruncRunes(strings.TrimSpace(stderrText), 120))),
			"查看 data.stderr")
		for k, v := range data {
			env.Data[k] = v
		}
		return env, nil
	}
	return workflow.OKEnvelope(
		difySummary(fmt.Sprintf("%s 代码执行完成 exit=0（受控执行，非强沙箱）", lang)),
		data, nil), nil
}

// difyCodeWrapper returns the wrapper script that spawns the user
// script with file-backed stdin/stdout/stderr inside RunLimited
// containment (see code()). Exit status is propagated; a script
// killed by a signal maps to 128+signal (Python) / 1 (Node).
func difyCodeWrapper(lang, scriptName string) (string, string) {
	if lang == "javascript" {
		return "wrapper.js", "const {spawnSync}=require('child_process');const fs=require('fs');" +
			"const inp=fs.openSync('input.json','r');" +
			"const out=fs.openSync('stdout.txt','w');" +
			"const err=fs.openSync('stderr.txt','w');" +
			"const r=spawnSync(process.execPath,['" + scriptName + "'],{stdio:[inp,out,err]});" +
			"if(r.error){fs.writeSync(err,String(r.error));process.exit(1);}" +
			"process.exit(r.status===null?1:r.status);\n"
	}
	return "wrapper.py",
		"import subprocess,sys\n" +
			"with open('input.json','rb') as inp, open('stdout.txt','wb') as out, open('stderr.txt','wb') as err:\n" +
			"    p=subprocess.run([sys.executable,'" + scriptName + "'],stdin=inp,stdout=out,stderr=err)\n" +
			"sys.exit(p.returncode if p.returncode>=0 else 128-p.returncode)\n"
}

// difyReadCapped reads at most difyCodeMaxOutputBytes of a file,
// reporting whether it was truncated.
func difyReadCapped(path string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, difyCodeMaxOutputBytes+1))
	if err != nil {
		return "", false
	}
	if len(raw) > difyCodeMaxOutputBytes {
		return string(raw[:difyCodeMaxOutputBytes]), true
	}
	return string(raw), false
}

// difyParseJSONValue parses s as a JSON object/array, else nil.
func difyParseJSONValue(s string) any {
	if s == "" || (s[0] != '{' && s[0] != '[') {
		return nil
	}
	var v any
	if json.Unmarshal([]byte(s), &v) != nil {
		return nil
	}
	return v
}

// ---- template ----

var difyTemplateVarRe = regexp.MustCompile(`\{\{\s*([A-Za-z_][A-Za-z0-9_.]*)\s*\}\}`)

// template renders config.template, substituting {{var}} (dotted
// paths traverse nested maps) from config.variables (defaults) and
// inputs (bound upstream values win). Missing variables stay
// verbatim in the output and are listed in data.missing.
func (h *handlers) template(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	tpl := difyCfgStr(node, inputs, "template")
	if tpl == "" {
		tpl = strings.TrimSpace(node.Goal)
	}
	if tpl == "" {
		return failedWF("missing_template",
			"模板节点缺少 config.template（用 {{变量}} 占位）", "在节点参数里写模板"), nil
	}
	vars := map[string]any{}
	for k, v := range difyMap(node.Config, "variables") {
		vars[k] = v
	}
	for k, v := range difyPublicInputs(inputs) {
		if k != "template" && k != "variables" {
			vars[k] = v
		}
	}
	// Loop-injected variables are user-facing in templates even
	// though they carry the internal underscore prefix:
	// {{_iteration}} / {{_item}} (plain {{iteration}} / {{item}}
	// are injected alongside). Other _ keys stay hidden.
	for _, k := range []string{"_iteration", "_item"} {
		if v, ok := inputs[k]; ok {
			vars[k] = v
		}
	}
	for k, v := range difyMap(inputs, "variables") {
		vars[k] = v
	}
	rendered, missing := difyRenderTemplate(tpl, vars)
	missingList := make([]any, 0, len(missing))
	for _, m := range missing {
		missingList = append(missingList, m)
	}
	data := map[string]any{
		"output": rendered, "text": rendered, "missing": missingList,
	}
	summary := "模板渲染完成"
	if len(missing) > 0 {
		summary += "，缺失变量：" + strings.Join(missing, "、")
	}
	return workflow.OKEnvelope(difySummary(summary), data, nil), nil
}

func difyRenderTemplate(tpl string, vars map[string]any) (string, []string) {
	var missing []string
	seen := map[string]bool{}
	out := difyTemplateVarRe.ReplaceAllStringFunc(tpl, func(match string) string {
		sub := difyTemplateVarRe.FindStringSubmatch(match)
		name := sub[1]
		if v, ok := difyLookupVar(vars, name); ok {
			return difyStringify(v)
		}
		if !seen[name] {
			seen[name] = true
			missing = append(missing, name)
		}
		return match
	})
	return out, missing
}

func difyLookupVar(vars map[string]any, dotted string) (any, bool) {
	parts := strings.Split(dotted, ".")
	cur, ok := vars[parts[0]]
	if !ok {
		return nil, false
	}
	for _, p := range parts[1:] {
		m, ok := cur.(map[string]any)
		if !ok {
			// {{a.output}} / {{a.text}} where inputs carry the bound
			// value itself under "a" (not a nested envelope map).
			if p == "output" || p == "text" {
				return cur, true
			}
			return nil, false
		}
		cur, ok = m[p]
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

// ---- aggregator ----

// aggregator merges every public input key (nested variables/merged
// maps are flattened in) into data.merged, with data.output as its
// JSON text. Branch-skipped dependencies never reach inputs — the
// executor prunes their bindings — so this simply merges what ran.
func (h *handlers) aggregator(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	// Deterministic concat mode: config.mode="concat_items" flattens
	// inputs.items (already-collected structured items, e.g. loop
	// data.items from dispatch batches) into one JSON array.
	// No LLM involved — merging JSON must not burn model time.
	if difyCfgStr(node, inputs, "mode") == "concat_items" {
		var items []any
		switch v := inputs["items"].(type) {
		case []any:
			for _, it := range v {
				if nested, ok := it.([]any); ok {
					items = append(items, nested...)
				} else {
					items = append(items, it)
				}
			}
		case string:
			items = parseItemsJSON(v)
		}
		if items == nil {
			items = []any{}
		}
		raw, _ := json.MarshalIndent(items, "", "  ")
		data := map[string]any{"items": items, "output": string(raw), "text": string(raw), "count": len(items)}
		return workflow.OKEnvelope(difySummary(fmt.Sprintf("确定性合并完成：%d 条", len(items))), data, nil), nil
	}
	merged := map[string]any{}
	pub := difyPublicInputs(inputs)
	keys := make([]string, 0, len(pub))
	for k := range pub {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if k == "variables" || k == "merged" {
			if m, ok := pub[k].(map[string]any); ok {
				for mk, mv := range m {
					merged[mk] = mv
				}
				continue
			}
		}
		merged[k] = pub[k]
	}
	raw, _ := json.Marshal(merged)
	data := map[string]any{
		"merged": merged, "output": string(raw), "text": string(raw),
		"count": len(merged),
	}
	return workflow.OKEnvelope(
		difySummary(fmt.Sprintf("聚合完成：合并 %d 项", len(merged))), data, nil), nil
}

// ---- assigner ----

// assigner sets variables from config.assignments (or
// inputs.assignments): values may be literals or {{var}} references
// resolved against inputs and earlier assignments (sorted key order
// for determinism). Emits data.variables plus each variable
// flattened into data.
func (h *handlers) assigner(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	assignments := difyMap(node.Config, "assignments")
	if assignments == nil {
		assignments = difyMap(inputs, "assignments")
	}
	if len(assignments) == 0 {
		assignments = difyMap(node.Config, "variables")
	}
	if len(assignments) == 0 {
		return failedWF("missing_assignments",
			"变量赋值节点缺少 config.assignments（{变量: 值或 {{引用}}}）",
			"在节点参数里填 assignments"), nil
	}
	vars := map[string]any{}
	for k, v := range difyPublicInputs(inputs) {
		if k != "assignments" {
			vars[k] = v
		}
	}
	keys := make([]string, 0, len(assignments))
	for k := range assignments {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	assigned := map[string]any{}
	var missing []string
	for _, k := range keys {
		v, miss := difyResolveRefs(assignments[k], vars)
		assigned[k] = v
		vars[k] = v
		missing = append(missing, miss...)
	}
	data := map[string]any{}
	for k, v := range assigned {
		data[k] = v
	}
	data["variables"] = assigned
	raw, _ := json.Marshal(assigned)
	data["output"] = string(raw)
	if len(missing) > 0 {
		list := make([]any, 0, len(missing))
		for _, m := range missing {
			list = append(list, m)
		}
		data["missing"] = list
	}
	summary := fmt.Sprintf("变量赋值完成：%d 个变量", len(assigned))
	if len(missing) > 0 {
		summary += "，未解析引用：" + strings.Join(missing, "、")
	}
	return workflow.OKEnvelope(difySummary(summary), data, nil), nil
}

// difyResolveRefs resolves {{var}} references inside a value. A
// whole-string reference keeps the referenced value's type; embedded
// references are stringified; unknown references stay verbatim and
// are reported.
func difyResolveRefs(v any, vars map[string]any) (any, []string) {
	switch t := v.(type) {
	case string:
		matches := difyTemplateVarRe.FindAllStringSubmatchIndex(t, -1)
		if len(matches) == 0 {
			return t, nil
		}
		if len(matches) == 1 && matches[0][0] == 0 && matches[0][1] == len(t) {
			name := t[matches[0][2]:matches[0][3]]
			if val, ok := difyLookupVar(vars, name); ok {
				return val, nil
			}
			return t, []string{name}
		}
		var missing []string
		out := difyTemplateVarRe.ReplaceAllStringFunc(t, func(match string) string {
			name := difyTemplateVarRe.FindStringSubmatch(match)[1]
			if val, ok := difyLookupVar(vars, name); ok {
				return difyStringify(val)
			}
			missing = append(missing, name)
			return match
		})
		return out, missing
	case map[string]any:
		out := make(map[string]any, len(t))
		var missing []string
		for k, vv := range t {
			rv, miss := difyResolveRefs(vv, vars)
			out[k] = rv
			missing = append(missing, miss...)
		}
		return out, missing
	case []any:
		out := make([]any, len(t))
		var missing []string
		for i, vv := range t {
			rv, miss := difyResolveRefs(vv, vars)
			out[i] = rv
			missing = append(missing, miss...)
		}
		return out, missing
	default:
		return v, nil
	}
}

// ---- extractor ----

// extractor pulls config.fields out of the input text, cheapest
// first: fields already present in inputs, JSON embedded in the
// text, config.patterns regexes ({field: regex}, first capture
// group wins), and finally the model when config.use_model=true.
// Emits data.extracted plus each field flattened, data.missing for
// fields nothing could fill.
func (h *handlers) extractor(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	fields := difyStrList(node.Config["fields"])
	if len(fields) == 0 {
		fields = difyStrList(inputs["fields"])
	}
	if len(fields) == 0 {
		return failedWF("missing_fields",
			"参数提取节点缺少 config.fields（字段名数组）", "在节点参数里填 fields"), nil
	}
	text := difyText(inputs)
	extracted := map[string]any{}
	for _, f := range fields {
		if v, ok := inputs[f]; ok && v != nil && difyStringify(v) != "" {
			extracted[f] = v
		}
	}
	if obj := difyParseJSONObject(text); obj != nil {
		for _, f := range fields {
			if _, done := extracted[f]; !done {
				if v, ok := obj[f]; ok && v != nil {
					extracted[f] = v
				}
			}
		}
	}
	patterns := difyMap(node.Config, "patterns")
	if patterns == nil {
		patterns = difyMap(inputs, "patterns")
	}
	for _, f := range fields {
		if _, done := extracted[f]; done {
			continue
		}
		rawPat, ok := patterns[f].(string)
		if !ok || rawPat == "" {
			continue
		}
		re, err := regexp.Compile(rawPat)
		if err != nil {
			return failedWF("bad_pattern",
				"字段 "+f+" 的正则无效："+err.Error(), "检查 config.patterns"), nil
		}
		if m := re.FindStringSubmatch(text); m != nil {
			if len(m) > 1 {
				extracted[f] = m[1]
			} else {
				extracted[f] = m[0]
			}
		}
	}
	missing := difyMissingFields(fields, extracted)
	if len(missing) > 0 && difyUseModel(node, inputs) {
		if !h.difyModelReady() {
			return failedWF("model_not_configured",
				"规则提取缺字段（"+strings.Join(missing, "、")+"）且模型未配置完整，无法用模型提取",
				"在设置页配置模型，或补充 config.patterns 正则"), nil
		}
		system := prompt.Get("node-extractor.md")
		user := "字段：" + strings.Join(missing, "、") + "\n\n文本：\n" + difyTruncRunes(text, 8000)
		raw, err := h.chatWithLease(ctx, "workflow-"+node.ID, system, user, h.app.llm.Settings().MaxOutputTokens)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return failedWF("provider_error", "模型提取调用失败："+err.Error(), ""), nil
		}
		if obj := difyParseJSONObject(raw); obj != nil {
			for _, f := range missing {
				if v, ok := obj[f]; ok && v != nil && difyStringify(v) != "" {
					extracted[f] = v
				}
			}
		}
		missing = difyMissingFields(fields, extracted)
	}
	if len(extracted) == 0 {
		return failedWF("extract_nothing",
			"未能提取任何字段（"+strings.Join(fields, "、")+"）",
			"检查输入文本，或补充 config.patterns / 设 config.use_model=true"), nil
	}
	data := map[string]any{}
	for k, v := range extracted {
		data[k] = v
	}
	data["extracted"] = extracted
	raw, _ := json.Marshal(extracted)
	data["output"] = string(raw)
	missingList := make([]any, 0, len(missing))
	for _, m := range missing {
		missingList = append(missingList, m)
	}
	data["missing"] = missingList
	summary := fmt.Sprintf("参数提取完成：%d/%d 字段", len(extracted), len(fields))
	if len(missing) > 0 {
		summary += "，缺失：" + strings.Join(missing, "、")
	}
	return workflow.OKEnvelope(difySummary(summary), data, nil), nil
}

func difyMissingFields(fields []string, extracted map[string]any) []string {
	var missing []string
	for _, f := range fields {
		if _, ok := extracted[f]; !ok {
			missing = append(missing, f)
		}
	}
	return missing
}

// difyParseJSONObject parses s as a JSON object, tolerating prose
// around the outermost {...} (model replies, log lines).
func difyParseJSONObject(s string) map[string]any {
	s = strings.TrimSpace(s)
	var obj map[string]any
	if json.Unmarshal([]byte(s), &obj) == nil {
		return obj
	}
	start, end := strings.Index(s, "{"), strings.LastIndex(s, "}")
	if start < 0 || end <= start {
		return nil
	}
	if json.Unmarshal([]byte(s[start:end+1]), &obj) == nil {
		return obj
	}
	return nil
}

// ---- doc_extract ----

const (
	difyDocMaxChars = 200_000
	difyDocMaxBytes = 32 << 20
)

// docExtract reads a workspace-relative txt/md/pdf file and emits
// its text (truncated at 200k chars). The path is confined to the
// workspace: absolute paths, ../ escapes and symlink escapes are
// rejected, mirroring tools.Runner.resolve.
func (h *handlers) docExtract(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	rel := difyCfgStr(node, inputs, "path", "file", "filepath")
	if rel == "" {
		return failedWF("missing_path",
			"文档提取节点缺少 config.path（工作区相对路径）", "在节点参数里填 path"), nil
	}
	if h.app == nil || h.app.workspace == "" {
		return failedWF("workspace_unavailable", "工作区未配置，无法读取文档", ""), nil
	}
	abs, err := difyResolveWorkspacePath(h.app.workspace, rel)
	if err != nil {
		return failedWF("path_rejected", "文档路径被拒绝："+err.Error(),
			"只能读工作区内的相对路径"), nil
	}
	info, err := os.Stat(abs)
	if err != nil {
		return failedWF("doc_not_found", "文档不存在或不可读："+rel, ""), nil
	}
	if info.IsDir() {
		return failedWF("doc_is_dir", "路径是目录不是文档："+rel, ""), nil
	}
	if info.Size() > difyDocMaxBytes {
		return failedWF("doc_too_large",
			fmt.Sprintf("文档 %d 字节超过上限 %d", info.Size(), difyDocMaxBytes), ""), nil
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		return failedWF("doc_read_failed", "读取文档失败："+err.Error(), ""), nil
	}
	text, kind, err := knowledge.ExtractText(rel, raw)
	if err != nil {
		return failedWF("doc_extract_failed", "文档文本提取失败："+err.Error(),
			"仅支持 txt/md/pdf"), nil
	}
	if kind == "" {
		kind = "txt"
	}
	totalChars := len([]rune(text))
	truncated := totalChars > difyDocMaxChars
	if truncated {
		text = difyTruncRunes(text, difyDocMaxChars)
	}
	data := map[string]any{
		"text": text, "output": text, "path": rel, "kind": kind,
		"chars": len([]rune(text)), "total_chars": totalChars,
		"truncated": truncated,
	}
	return workflow.OKEnvelope(
		difySummary(fmt.Sprintf("文档提取完成：%s（%s，%d 字）", rel, kind, totalChars)),
		data, nil), nil
}

// difyResolveWorkspacePath confines a relative path to root and
// returns its real absolute path (symlinks evaluated).
func difyResolveWorkspacePath(root, p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("path is empty")
	}
	if strings.ContainsRune(p, '\x00') {
		return "", fmt.Errorf("path contains NUL")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = real
	}
	joined := ""
	if filepath.IsAbs(p) || difyIsWindowsAbs(p) {
		joined = filepath.Clean(p)
	} else {
		joined = filepath.Join(absRoot, filepath.Clean(p))
	}
	if !difyWithin(absRoot, joined) {
		return "", fmt.Errorf("path escapes workspace: %q", p)
	}
	real, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return "", err
	}
	if !difyWithin(absRoot, real) {
		return "", fmt.Errorf("path escapes workspace via symlink: %q", p)
	}
	return real, nil
}

func difyIsWindowsAbs(p string) bool {
	if strings.HasPrefix(p, `\\`) {
		return true
	}
	return len(p) >= 3 &&
		((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) &&
		p[1] == ':' && (p[2] == '\\' || p[2] == '/')
}

func difyWithin(root, path string) bool {
	if strings.EqualFold(path, root) ||
		strings.HasPrefix(strings.ToLower(path), strings.ToLower(root)+string(filepath.Separator)) {
		return true
	}
	if path == root {
		return true
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// ---- http ----

const (
	difyHTTPTimeout   = 30 * time.Second
	difyHTTPMaxBody   = 256 << 10
	difyHTTPMaxRedirs = 5
)

// httpNode performs one HTTP request (config.url/method/headers/
// body, inputs as fallback). Approval first (L3). SSRF defense:
// http/https only, no embedded credentials, and — unless
// config.allow_private=true on an approved node — the host must
// resolve exclusively to public addresses, verified again at dial
// time (DNS-rebinding) and on every redirect. Response body is
// truncated at 256KB; any HTTP status is a successful node result
// carried in data.status.
func (h *handlers) httpNode(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	rawURL := difyCfgStr(node, inputs, "url")
	if rawURL == "" {
		return failedWF("missing_url", "HTTP 节点缺少 config.url", "在节点参数里填 url"), nil
	}
	method := strings.ToUpper(firstNonEmpty(
		difyCfgStr(node, inputs, "method"), http.MethodGet))
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodHead:
	default:
		return failedWF("bad_method", "HTTP 方法不支持："+method, "仅 GET/POST/PUT/PATCH/DELETE/HEAD"), nil
	}
	if !difyApproved(node, inputs) {
		return difyNeedsApproval(
			"HTTP 节点需要审批后才能请求："+method+" "+difyTruncRunes(rawURL, 120),
			"在审批中心核对 URL 后批准"), nil
	}
	allowPrivate := boolIn(node.Config, "allow_private") // approved above
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return failedWF("bad_url", "URL 无法解析："+rawURL, ""), nil
	}
	if err := difyValidateHTTPURL(ctx, u, allowPrivate); err != nil {
		return failedWF("http_blocked", "HTTP 请求被拒绝："+err.Error(),
			"私网目标需 config.allow_private=true 且经审批"), nil
	}
	var bodyReader io.Reader
	bodyText := ""
	hasBody := false
	for _, src := range []map[string]any{node.Config, inputs} {
		if v, ok := src["body"]; ok && v != nil {
			bodyText = difyStringify(v)
			hasBody = true
			break
		}
	}
	if hasBody && bodyText != "" {
		bodyReader = strings.NewReader(bodyText)
	}
	timeout := difyHTTPTimeout
	if ms := intIn(node.Config, "timeout_ms"); ms > 0 &&
		time.Duration(ms)*time.Millisecond < timeout {
		timeout = time.Duration(ms) * time.Millisecond
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, method, u.String(), bodyReader)
	if err != nil {
		return failedWF("bad_request", "构造 HTTP 请求失败："+err.Error(), ""), nil
	}
	headers := map[string]any{}
	for k, v := range difyMap(node.Config, "headers") {
		headers[k] = v
	}
	for k, v := range difyMap(inputs, "headers") {
		headers[k] = v
	}
	for k, v := range headers {
		if strings.EqualFold(k, "host") {
			continue // Host override is not offered
		}
		req.Header.Set(k, difyStringify(v))
	}
	if hasBody && req.Header.Get("Content-Type") == "" &&
		(strings.HasPrefix(strings.TrimSpace(bodyText), "{") ||
			strings.HasPrefix(strings.TrimSpace(bodyText), "[")) {
		req.Header.Set("Content-Type", "application/json")
	}
	transport := &http.Transport{
		Proxy: nil, // a proxy env must not reroute around SSRF checks
		DialContext: func(dialCtx context.Context, network, addr string) (net.Conn, error) {
			return difyGuardedDial(dialCtx, network, addr, allowPrivate)
		},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: timeout,
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			if len(via) >= difyHTTPMaxRedirs {
				return fmt.Errorf("重定向超过 %d 次", difyHTTPMaxRedirs)
			}
			// Every hop re-validated: a public URL must not bounce
			// the request into the private network.
			if err := difyValidateHTTPURL(next.Context(), next.URL, allowPrivate); err != nil {
				return err
			}
			if len(via) > 0 && !strings.EqualFold(via[len(via)-1].URL.Host, next.URL.Host) {
				next.Header.Del("Authorization")
				next.Header.Del("Cookie")
			}
			return nil
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return failedWF("http_failed", "HTTP 请求失败："+difyTruncRunes(err.Error(), 160), ""), nil
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, difyHTTPMaxBody+1))
	if err != nil {
		return failedWF("http_read_failed", "读取 HTTP 响应失败："+err.Error(), ""), nil
	}
	truncated := len(raw) > difyHTTPMaxBody
	if truncated {
		raw = raw[:difyHTTPMaxBody]
	}
	respHeaders := map[string]any{}
	for k, vals := range resp.Header {
		if len(vals) > 0 {
			respHeaders[k] = vals[0]
		}
	}
	// Byte cap may split a multi-byte rune; drop the partial tail
	// instead of surfacing U+FFFD replacement characters.
	body := strings.ToValidUTF8(string(raw), "")
	data := map[string]any{
		"status": resp.StatusCode, "status_text": resp.Status,
		"body": body, "output": body, "text": body,
		"headers": respHeaders, "truncated": truncated,
		"url": resp.Request.URL.String(), "method": method,
	}
	return workflow.OKEnvelope(
		difySummary(fmt.Sprintf("HTTP %s %s -> %d", method,
			difyTruncRunes(resp.Request.URL.String(), 100), resp.StatusCode)),
		data, nil), nil
}

// difyValidateHTTPURL enforces scheme/credential/host rules and,
// unless allowPrivate, that the host is not local and resolves only
// to public addresses (any private answer poisons the name).
func difyValidateHTTPURL(ctx context.Context, u *url.URL, allowPrivate bool) error {
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("scheme %q 不允许（仅 http/https）", u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("URL 缺少 host")
	}
	if u.User != nil {
		return fmt.Errorf("URL 内嵌凭据不允许")
	}
	if allowPrivate {
		return nil
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return fmt.Errorf("host %q 是本地/私网名称，已拒绝（SSRF 防护）", host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if !difyIsPublicIP(ip) {
			return fmt.Errorf("IP %s 不是公网地址，已拒绝（SSRF 防护）", host)
		}
		return nil
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return fmt.Errorf("host %s 解析失败：%v", host, err)
	}
	if len(ips) == 0 {
		return fmt.Errorf("host %s 无解析结果", host)
	}
	for _, ipa := range ips {
		if !difyIsPublicIP(ipa.IP) {
			return fmt.Errorf("host %s 解析到非公网地址 %s，已拒绝（SSRF 防护）", host, ipa.IP)
		}
	}
	return nil
}

// difyGuardedDial re-resolves at connect time and dials a verified
// address, closing the DNS-rebinding TOCTOU gap between validation
// and connection (same approach as internal/fetch).
func difyGuardedDial(ctx context.Context, network, addr string, allowPrivate bool) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	if allowPrivate {
		return dialer.DialContext(ctx, network, addr)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if ip := net.ParseIP(host); ip != nil {
		if !difyIsPublicIP(ip) {
			return nil, fmt.Errorf("IP %s 不是公网地址，已拒绝（SSRF 防护）", host)
		}
		return dialer.DialContext(ctx, network, addr)
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("host %s 无解析结果", host)
	}
	for _, ipa := range ips {
		if !difyIsPublicIP(ipa.IP) {
			return nil, fmt.Errorf("host %s 解析到非公网地址 %s，已拒绝（SSRF 防护）", host, ipa.IP)
		}
	}
	var lastErr error
	for _, ipa := range ips {
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ipa.IP.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

// difyIsPublicIP mirrors internal/fetch.isPublicIP: globally
// routable unicast only (no loopback/private/link-local/CGNAT/
// documentation/benchmark/reserved).
func difyIsPublicIP(ip net.IP) bool {
	if ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() ||
		ip.IsInterfaceLocalMulticast() {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		switch {
		case v4[0] == 0:
			return false
		case v4[0] == 100 && v4[1]&0xC0 == 64:
			return false
		case v4[0] == 192 && v4[1] == 0 && v4[2] == 0:
			return false
		case v4[0] == 192 && v4[1] == 0 && v4[2] == 2:
			return false
		case v4[0] == 198 && v4[1] == 51 && v4[2] == 100:
			return false
		case v4[0] == 203 && v4[1] == 0 && v4[2] == 113:
			return false
		case v4[0] == 198 && v4[1]&0xFE == 18:
			return false
		case v4[0] >= 240:
			return false
		}
		return true
	}
	if len(ip) == net.IPv6len && ip[0] == 0x20 && ip[1] == 0x01 &&
		ip[2] == 0x0d && ip[3] == 0xb8 {
		return false
	}
	return ip.IsGlobalUnicast()
}

// ---- knowledge ----

// knowledgeNode serves the knowledge base:
//   - search: BM25(+embedding) retrieval; data.hits plus
//     data.context/output, a source-attributed concatenation ready
//     to feed a downstream llm node.
//   - read: one wiki entry by id.
//   - write_candidate: propose a wiki candidate for human
//     confirmation (L2, approval first); never writes directly.
func (h *handlers) knowledgeNode(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	if h.app == nil || h.app.knowledge == nil {
		return failedWF("knowledge_unavailable",
			"知识库未就绪（未接线或打开失败），知识节点不可用", ""), nil
	}
	store := h.app.knowledge
	switch node.Preset {
	case "search", "":
		query := firstNonEmpty(
			strIn(inputs, "query", "objective", "goal", "question", "text"),
			strIn(node.Config, "query"), node.Goal)
		if strings.TrimSpace(query) == "" {
			return failedWF("missing_query", "知识检索节点缺少 query", "把问题绑定到 query"), nil
		}
		topK := intIn(node.Config, "top_k")
		if topK <= 0 {
			topK = intIn(inputs, "top_k")
		}
		if topK <= 0 {
			topK = 5
		}
		hits := store.Search(query, topK)
		hitList := make([]any, 0, len(hits))
		var ctxBuilder strings.Builder
		for i, hit := range hits {
			hitList = append(hitList, map[string]any{
				"doc_id": hit.DocID, "title": hit.Title, "source": hit.Source,
				"chunk": hit.Chunk, "text": hit.Text, "score": hit.Score,
			})
			if i > 0 {
				ctxBuilder.WriteString("\n\n")
			}
			fmt.Fprintf(&ctxBuilder, "[来源：%s（%s）]\n%s", hit.Title, hit.Source, hit.Text)
		}
		contextText := ctxBuilder.String()
		data := map[string]any{
			"hits": hitList, "context": contextText,
			"output": contextText, "text": contextText, "query": query,
		}
		summary := fmt.Sprintf("知识检索命中 %d 条", len(hits))
		if len(hits) == 0 {
			summary = "知识检索未命中：" + difyTruncRunes(query, 60)
		}
		return workflow.OKEnvelope(difySummary(summary), data, nil), nil
	case "read":
		id := firstNonEmpty(
			strIn(inputs, "id", "doc_id", "wiki_id", "entry_id"),
			strIn(node.Config, "id", "doc_id", "wiki_id"))
		if id == "" {
			return failedWF("missing_id", "知识读取节点缺少 id（wiki 条目 id）", ""), nil
		}
		entry, ok := store.WikiGet(id)
		if !ok {
			return failedWF("knowledge_not_found",
				"未找到 wiki 条目："+id+"（read 仅按 id 取 wiki 条目）", ""), nil
		}
		tags := make([]any, 0, len(entry.Tags))
		for _, t := range entry.Tags {
			tags = append(tags, t)
		}
		data := map[string]any{
			"id": entry.ID, "title": entry.Title, "category": entry.Category,
			"tags": tags, "content": entry.Content,
			"text": entry.Content, "output": entry.Content,
		}
		return workflow.OKEnvelope(
			difySummary("已读取知识条目："+entry.Title), data, nil), nil
	case "write_candidate":
		title := difyCfgStr(node, inputs, "title")
		content := firstNonEmpty(
			strIn(inputs, "content", "text", "output", "objective"),
			strIn(node.Config, "content"))
		if strings.TrimSpace(title) == "" || strings.TrimSpace(content) == "" {
			return failedWF("missing_candidate",
				"知识写入候选缺少 title/content", "在节点参数或上游绑定里提供"), nil
		}
		if !difyApproved(node, inputs) {
			return difyNeedsApproval(
				"知识写入候选需要审批："+difyTruncRunes(title, 80),
				"批准后只生成候选，仍需在知识库里人工确认才成为条目"), nil
		}
		category := difyCfgStr(node, inputs, "category")
		tags := difyStrList(node.Config["tags"])
		if len(tags) == 0 {
			tags = difyStrList(inputs["tags"])
		}
		cand, err := store.Propose(&knowledge.Candidate{
			Title: title, Content: content, Category: category, Tags: tags,
			Source: "workflow:" + strIn(inputs, "_workflow_id") + "/" + node.ID,
		})
		if err != nil {
			return failedWF("knowledge_propose_failed", "知识候选提交失败："+err.Error(), ""), nil
		}
		data := map[string]any{
			"candidate_id": cand.ID, "id": cand.ID, "title": cand.Title,
			"category": cand.Category, "status": "candidate_pending",
			"output": cand.ID,
		}
		return workflow.OKEnvelope(
			difySummary("知识候选已提交待确认："+cand.Title), data, nil), nil
	default:
		return failedWF("unknown_preset", "未知 knowledge preset："+node.Preset, ""), nil
	}
}
