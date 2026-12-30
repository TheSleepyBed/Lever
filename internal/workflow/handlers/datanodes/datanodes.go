// Package datanodes holds the code/extractor/doc-extract/http node handlers.
package datanodes

import (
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
	"strings"
	"time"

	"lever/internal/infrastructure/env"
	"lever/internal/infrastructure/errcode"
	"lever/internal/workflow/handlers/nodekit"
	"lever/internal/workflow/workflow"
	"lever/prompt"
)

// Handlers is this category's node-handler set over the shared
// nodekit.Deps.
type Handlers struct {
	deps *nodekit.Deps
}

// New builds the category handler set over deps.
func New(deps *nodekit.Deps) *Handlers { return &Handlers{deps: deps} }

const (
	difyCodeDefaultTimeoutMs = 10_000
	difyCodeMaxTimeoutMs     = 60_000
	difyCodeMaxOutputBytes   = 64 << 10
)

// code runs config.code with the public inputs as JSON on stdin.
// Controlled, not sandboxed (see file header): approval first, temp
// cwd, PATH-only environment, timeout config.timeout_ms (default
// 10s, cap 60s), stdout/stderr each truncated at 64KB.
func (h *Handlers) Code(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	codeText := nodekit.CfgStr(node, inputs, "code", "script")
	if strings.TrimSpace(codeText) == "" {
		return nodekit.FailedWF(errcode.MissingCode, "代码节点缺少 config.code", "在节点参数里写代码"), nil
	}
	lang := strings.ToLower(nodekit.FirstNonEmpty(node.Preset,
		nodekit.CfgStr(node, inputs, "language", "lang")))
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
		return nodekit.FailedWF(errcode.UnknownLanguage,
			"代码节点语言不支持："+lang+"（仅 python/javascript）", ""), nil
	}
	if !nodekit.ApprovedAttempt(node, inputs) {
		return nodekit.NeedsApprovalEnv(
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
		return nodekit.FailedWF(errcode.InterpreterNotFound,
			"找不到 "+lang+" 解释器（尝试了 "+strings.Join(interpCandidates, "/")+"），请先安装并加入 PATH",
			""), nil
	}
	timeoutMs := nodekit.IntIn(node.Config, "timeout_ms")
	if timeoutMs <= 0 {
		timeoutMs = nodekit.IntIn(inputs, "timeout_ms")
	}
	if timeoutMs <= 0 {
		timeoutMs = difyCodeDefaultTimeoutMs
	}
	if timeoutMs > difyCodeMaxTimeoutMs {
		timeoutMs = difyCodeMaxTimeoutMs
	}
	dir, err := os.MkdirTemp("", "pa-code-*")
	if err != nil {
		return nodekit.FailedWF(errcode.CodeTempdirFailed, "创建临时目录失败："+err.Error(), ""), nil
	}
	defer os.RemoveAll(dir)
	scriptPath := filepath.Join(dir, scriptName)
	if err := os.WriteFile(scriptPath, []byte(codeText), 0o600); err != nil {
		return nodekit.FailedWF(errcode.CodeWriteFailed, "写入脚本失败："+err.Error(), ""), nil
	}
	stdinJSON, _ := json.Marshal(nodekit.PublicInputs(inputs))
	// Run through the tool adapter's contained process runner so
	// timeout/cancel kills the whole process tree (Unix process
	// group / Windows Job Object) and WaitDelay bounds pipe
	// stragglers (R04-06: the old exec.CommandContext killed only
	// the interpreter, leaving orphaned children holding the
	// stdout pipe and blocking cmd.Run past the timeout). The
	// runner has no stdin/separate-stderr support, so a tiny
	// wrapper in the temp dir spawns the real script with
	// stdin=input.json, stdout/stderr to files — script semantics
	// (argv, stdin fd, separate streams, exit code) are
	// preserved, and the wrapper+script+grandchildren all live
	// inside the same containment.
	if err := os.WriteFile(filepath.Join(dir, "input.json"), stdinJSON, 0o600); err != nil {
		return nodekit.FailedWF(errcode.CodeWriteFailed, "写入输入失败："+err.Error(), ""), nil
	}
	wrapperName, wrapperCode := difyCodeWrapper(lang, scriptName)
	if err := os.WriteFile(filepath.Join(dir, wrapperName), []byte(wrapperCode), 0o600); err != nil {
		return nodekit.FailedWF(errcode.CodeWriteFailed, "写入运行包装失败："+err.Error(), ""), nil
	}
	procRes := h.deps.InvokeRegistry(ctx, nodekit.ToolRequest{
		Kind:    nodekit.KindProcess,
		Timeout: time.Duration(timeoutMs) * time.Millisecond,
		Process: &nodekit.ProcessSpec{
			Name: interp,
			Args: []string{wrapperName},
			Dir:  dir,
			// PATH only: no API keys or other secrets reach the child.
			Env:       []string{"PATH=" + env.Get(env.Path)},
			MaxOutput: difyCodeMaxOutputBytes,
		},
	})
	runErr := procRes.Err
	resOutput, _ := procRes.Data["output"].(string)
	resExitCode, _ := procRes.Data["exit_code"].(int)
	resTruncated, _ := procRes.Data["truncated"].(bool)
	stdoutText, stdoutTrunc := difyReadCapped(filepath.Join(dir, "stdout.txt"))
	stderrText, stderrTrunc := difyReadCapped(filepath.Join(dir, "stderr.txt"))
	if stderrText == "" && resOutput != "" && runErr != nil {
		// Wrapper itself failed before spawning the script.
		stderrText = resOutput
	}
	exitCode := resExitCode
	timedOut := errors.Is(runErr, context.DeadlineExceeded) && ctx.Err() == nil
	data := map[string]any{
		"stdout": stdoutText, "stderr": stderrText,
		"output":    strings.TrimSpace(stdoutText),
		"exit_code": exitCode, "language": lang,
		"truncated": stdoutTrunc || stderrTrunc || resTruncated,
		"timed_out": timedOut, "timeout_ms": timeoutMs,
		"sandbox": "受控执行非强沙箱：审批+超时+临时目录+PATH-only 环境，无文件系统/网络隔离保证",
	}
	if parsed := nodekit.ParseJSONValue(strings.TrimSpace(stdoutText)); parsed != nil {
		data["parsed"] = parsed
	}
	if timedOut {
		env := nodekit.FailedWF(errcode.CodeTimeout,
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
		env := nodekit.FailedWF(errcode.CodeExitNonzero,
			nodekit.Summary(fmt.Sprintf("%s 代码退出码 %d：%s", lang, exitCode,
				nodekit.TruncRunes(strings.TrimSpace(stderrText), 120))),
			"查看 data.stderr")
		for k, v := range data {
			env.Data[k] = v
		}
		return env, nil
	}
	return workflow.OKEnvelope(
		nodekit.Summary(fmt.Sprintf("%s 代码执行完成 exit=0（受控执行，非强沙箱）", lang)),
		data, nil), nil
}

// difyCodeWrapper returns the wrapper script that spawns the user
// script with file-backed stdin/stdout/stderr inside the contained
// process runner (see code()). Exit status is propagated; a script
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

// extractor pulls config.fields out of the input text, cheapest
// first: fields already present in inputs, JSON embedded in the
// text, config.patterns regexes ({field: regex}, first capture
// group wins), and finally the model when config.use_model=true.
// Emits data.extracted plus each field flattened, data.missing for
// fields nothing could fill.
func (h *Handlers) Extractor(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	fields := nodekit.StrList(node.Config["fields"])
	if len(fields) == 0 {
		fields = nodekit.StrList(inputs["fields"])
	}
	if len(fields) == 0 {
		return nodekit.FailedWF(errcode.MissingFields,
			"参数提取节点缺少 config.fields（字段名数组）", "在节点参数里填 fields"), nil
	}
	text := nodekit.TextIn(inputs)
	extracted := map[string]any{}
	for _, f := range fields {
		if v, ok := inputs[f]; ok && v != nil && nodekit.Stringify(v) != "" {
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
	patterns := nodekit.MapIn(node.Config, "patterns")
	if patterns == nil {
		patterns = nodekit.MapIn(inputs, "patterns")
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
			return nodekit.FailedWF(errcode.BadPattern,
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
	if len(missing) > 0 && nodekit.UseModel(node, inputs) {
		if !h.deps.ModelReady() {
			return nodekit.FailedWF(errcode.ModelNotConfigured,
				"规则提取缺字段（"+strings.Join(missing, "、")+"）且模型未配置完整，无法用模型提取",
				"在设置页配置模型，或补充 config.patterns 正则"), nil
		}
		system := prompt.Get("node-extractor.md")
		user := "Fields: " + strings.Join(missing, ", ") + "\n\nText:\n" + nodekit.TruncRunes(text, 8000)
		raw, err := h.deps.ChatWithLease(ctx, "workflow-"+node.ID, system, user, h.deps.LLM.Settings().MaxOutputTokens)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nodekit.FailedWF(errcode.ProviderError, "模型提取调用失败："+err.Error(), ""), nil
		}
		if obj := difyParseJSONObject(raw); obj != nil {
			for _, f := range missing {
				if v, ok := obj[f]; ok && v != nil && nodekit.Stringify(v) != "" {
					extracted[f] = v
				}
			}
		}
		missing = difyMissingFields(fields, extracted)
	}
	if len(extracted) == 0 {
		return nodekit.FailedWF(errcode.ExtractNothing,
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
	return workflow.OKEnvelope(nodekit.Summary(summary), data, nil), nil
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

const (
	difyDocMaxChars = 200_000
	difyDocMaxBytes = 32 << 20
)

// docExtract reads a workspace-relative txt/md/pdf file and emits
// its text (truncated at 200k chars). The path is confined to the
// workspace: absolute paths, ../ escapes and symlink escapes are
// rejected, mirroring tools.Runner.resolve.
func (h *Handlers) DocExtract(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	rel := nodekit.CfgStr(node, inputs, "path", "file", "filepath")
	if rel == "" {
		return nodekit.FailedWF(errcode.MissingPath,
			"文档提取节点缺少 config.path（工作区相对路径）", "在节点参数里填 path"), nil
	}
	if h.deps == nil || h.deps.Workspace == "" {
		return nodekit.FailedWF(errcode.WorkspaceUnavailable, "工作区未配置，无法读取文档", ""), nil
	}
	abs, err := difyResolveWorkspacePath(h.deps.Workspace, rel)
	if err != nil {
		return nodekit.FailedWF(errcode.PathRejected, "文档路径被拒绝："+err.Error(),
			"只能读工作区内的相对路径"), nil
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nodekit.FailedWF(errcode.DocNotFound, "文档不存在或不可读："+rel, ""), nil
	}
	if info.IsDir() {
		return nodekit.FailedWF(errcode.DocIsDir, "路径是目录不是文档："+rel, ""), nil
	}
	if info.Size() > difyDocMaxBytes {
		return nodekit.FailedWF(errcode.DocTooLarge,
			fmt.Sprintf("文档 %d 字节超过上限 %d", info.Size(), difyDocMaxBytes), ""), nil
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		return nodekit.FailedWF(errcode.DocReadFailed, "读取文档失败："+err.Error(), ""), nil
	}
	text, kind, err := nodekit.ExtractText(rel, raw)
	if err != nil {
		return nodekit.FailedWF(errcode.DocExtractFailed, "文档文本提取失败："+err.Error(),
			"仅支持 txt/md/pdf"), nil
	}
	if kind == "" {
		kind = "txt"
	}
	totalChars := len([]rune(text))
	truncated := totalChars > difyDocMaxChars
	if truncated {
		text = nodekit.TruncRunes(text, difyDocMaxChars)
	}
	data := map[string]any{
		"text": text, "output": text, "path": rel, "kind": kind,
		"chars": len([]rune(text)), "total_chars": totalChars,
		"truncated": truncated,
	}
	return workflow.OKEnvelope(
		nodekit.Summary(fmt.Sprintf("文档提取完成：%s（%s，%d 字）", rel, kind, totalChars)),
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
func (h *Handlers) HTTP(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	rawURL := nodekit.CfgStr(node, inputs, "url")
	if rawURL == "" {
		return nodekit.FailedWF(errcode.MissingURL, "HTTP 节点缺少 config.url", "在节点参数里填 url"), nil
	}
	method := strings.ToUpper(nodekit.FirstNonEmpty(
		nodekit.CfgStr(node, inputs, "method"), http.MethodGet))
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodHead:
	default:
		return nodekit.FailedWF(errcode.BadMethod, "HTTP 方法不支持："+method, "仅 GET/POST/PUT/PATCH/DELETE/HEAD"), nil
	}
	if !nodekit.ApprovedAttempt(node, inputs) {
		return nodekit.NeedsApprovalEnv(
			"HTTP 节点需要审批后才能请求："+method+" "+nodekit.TruncRunes(rawURL, 120),
			"在审批中心核对 URL 后批准"), nil
	}
	allowPrivate := nodekit.BoolIn(node.Config, "allow_private") // approved above
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nodekit.FailedWF(errcode.BadURL, "URL 无法解析："+rawURL, ""), nil
	}
	if err := difyValidateHTTPURL(ctx, u, allowPrivate); err != nil {
		return nodekit.FailedWF(errcode.HTTPBlocked, "HTTP 请求被拒绝："+err.Error(),
			"私网目标需 config.allow_private=true 且经审批"), nil
	}
	var bodyReader io.Reader
	bodyText := ""
	hasBody := false
	for _, src := range []map[string]any{node.Config, inputs} {
		if v, ok := src["body"]; ok && v != nil {
			bodyText = nodekit.Stringify(v)
			hasBody = true
			break
		}
	}
	if hasBody && bodyText != "" {
		bodyReader = strings.NewReader(bodyText)
	}
	timeout := difyHTTPTimeout
	if ms := nodekit.IntIn(node.Config, "timeout_ms"); ms > 0 &&
		time.Duration(ms)*time.Millisecond < timeout {
		timeout = time.Duration(ms) * time.Millisecond
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, method, u.String(), bodyReader)
	if err != nil {
		return nodekit.FailedWF(errcode.BadRequest, "构造 HTTP 请求失败："+err.Error(), ""), nil
	}
	headers := map[string]any{}
	for k, v := range nodekit.MapIn(node.Config, "headers") {
		headers[k] = v
	}
	for k, v := range nodekit.MapIn(inputs, "headers") {
		headers[k] = v
	}
	for k, v := range headers {
		if strings.EqualFold(k, "host") {
			continue // Host override is not offered
		}
		req.Header.Set(k, nodekit.Stringify(v))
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
		return nodekit.FailedWF(errcode.HTTPFailed, "HTTP 请求失败："+nodekit.TruncRunes(err.Error(), 160), ""), nil
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, difyHTTPMaxBody+1))
	if err != nil {
		return nodekit.FailedWF(errcode.HTTPReadFailed, "读取 HTTP 响应失败："+err.Error(), ""), nil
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
		nodekit.Summary(fmt.Sprintf("HTTP %s %s -> %d", method,
			nodekit.TruncRunes(resp.Request.URL.String(), 100), resp.StatusCode)),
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

// Register returns this category's handler table entries.
func (h *Handlers) Register() map[workflow.NodeType]workflow.NodeHandler {
	return map[workflow.NodeType]workflow.NodeHandler{
		workflow.NodeCode:       h.Code,
		workflow.NodeExtractor:  h.Extractor,
		workflow.NodeDocExtract: h.DocExtract,
		workflow.NodeHTTP:       h.HTTP,
	}
}
