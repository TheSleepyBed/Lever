package adapter

// Concrete adapters: one per tool family, wrapping the existing
// tool implementations unchanged. The per-tool logic below is the
// logic that used to live in compose's node handlers (validation,
// fail-closed checks, envelope shaping), moved behind the uniform
// interface so handlers no longer know tool internals.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"lever/internal/infrastructure/errcode"
	"lever/internal/kernel"
	"lever/internal/policy/policy"
	"lever/internal/tools/browser"
	"lever/internal/tools/fetch"
	"lever/internal/tools/mcp"
	"lever/internal/tools/search"
	"lever/internal/tools/skill"
	"lever/internal/tools/tools"
)

// Deps are the concrete tool implementations plus the capability
// toggles, assembled by the composition root (compose). Any field
// may be nil: the corresponding adapter then fails closed with the
// same code/message the handler produced before (search_off,
// browser_unavailable, skill_disabled, ...).
type Deps struct {
	DataDir    string // permission file location (file roots)
	Runner     *tools.Runner
	Controlled *tools.ControlledExecutor
	Shell      *tools.ShellExecutor
	Search     *search.Client
	Fetch      *fetch.Client
	Browser    *browser.Manager
	Skills     *skill.Manager
	MCP        *mcp.Manager
	// Capability toggles (manual enable switches + skill content),
	// owned by the composition root's stores.
	SkillEnabled func(id string) bool
	SkillContent func(id string) (string, bool)
	MCPEnabled   func(name string) bool
}

// New builds the full registry: every tool family registered under
// its Kind.
func New(d Deps) *Registry {
	return NewRegistry(
		fileTool{d: d}, commandTool{d: d}, shellTool{d: d},
		searchTool{d: d}, fetchTool{d: d}, browserTool{d: d},
		mcpTool{d: d}, skillTool{d: d}, processTool{},
	)
}

// ---- file ----

type fileTool struct{ d Deps }

func (fileTool) Kind() Kind { return KindFile }

// Invoke runs one file_* preset confined to workspace + whitelist
// roots (+ full-access anywhere, + this node's own paths when a
// human approved this node / an upstream approval gate listed
// them). This permission-scope resolution used to be
// handlers.fileOpsFor; confinement enforcement stays in the tool.
func (t fileTool) Invoke(ctx context.Context, req Request) Result {
	reject := req.RejectCode
	if reject == "" {
		reject = errcode.FileRejected
	}
	if t.d.Runner == nil {
		return failed(reject, "文件工具未就绪", "")
	}
	perms := policy.LoadPermissions(t.d.DataDir)
	roots := perms.WhitelistRoots()
	addRoot := func(pth string) {
		if filepath.IsAbs(pth) {
			roots = append(roots, pth, filepath.Dir(pth))
		}
	}
	if boolIn(req.Config, "approved") {
		// Human approved THIS node's card, which listed its paths.
		probe := policy.NodeSpec{Inputs: req.Inputs, Config: req.Config}
		for _, pth := range policy.NodePaths(probe) {
			addRoot(pth)
		}
	}
	// Upstream-approved plan: only the card-listed paths, never
	// every path this node happens to declare (P0-3).
	switch v := req.Inputs["_outside_approved_paths"].(type) {
	case []string:
		for _, pth := range v {
			addRoot(pth)
		}
	case []any:
		for _, e := range v {
			if pth, ok := e.(string); ok {
				addRoot(pth)
			}
		}
	}
	ops := tools.NewFileOps(t.d.Runner.WithAllowedRoots(roots, perms.Mode == policy.ModeFull))
	env, err := ops.Run(ctx, req.Operation, req.Inputs)
	if err != nil {
		r := failed(reject, err.Error(), "")
		r.Err = err
		return r
	}
	return fromStateEnvelope(env)
}

// ---- controlled command / shell (self-bounded timeout) ----

type commandTool struct{ d Deps }

func (commandTool) Kind() Kind        { return KindCommand }
func (commandTool) SelfBounded() bool { return true }

func (t commandTool) Invoke(ctx context.Context, req Request) Result {
	if t.d.Controlled == nil {
		return failed(errcode.CommandNotConfigured,
			"受控命令执行未配置：config [tools] allowed_programs 为空时 fail-closed", "")
	}
	program := strIn(req.Inputs, "program", "command")
	var args []string
	switch v := req.Inputs["args"].(type) {
	case []any:
		for _, e := range v {
			args = append(args, fmt.Sprint(e))
		}
	case []string:
		args = v
	case string:
		if v != "" {
			args = strings.Fields(v)
		}
	}
	res, err := t.d.Controlled.Run(ctx, tools.Command{
		Program: program, Args: args, Dir: strIn(req.Inputs, "dir"), Timeout: req.Timeout,
	})
	if err != nil {
		r := failed(errcode.CommandRejected, err.Error(), "程序须在 [tools] allowed_programs 白名单内")
		r.Err = err
		return r
	}
	status := kernel.EnvelopeOK
	if res.ExitCode != 0 {
		status = kernel.EnvelopeFailed
	}
	return Result{Status: status,
		Summary:   fmt.Sprintf("%s exit=%d", program, res.ExitCode),
		Artifacts: []string{},
		Data: map[string]any{"output": truncateRunes(res.Output, 32768),
			"exit_code": res.ExitCode, "truncated": res.Truncated,
			"total_bytes": res.TotalBytes, "spill_path": res.SpillPath}}
}

type shellTool struct{ d Deps }

func (shellTool) Kind() Kind        { return KindShell }
func (shellTool) SelfBounded() bool { return true }

func (t shellTool) Invoke(ctx context.Context, req Request) Result {
	if t.d.Shell == nil {
		return failed(errcode.ShellNotConfigured,
			"shell 执行器未启用：config [tools] shell_enabled=true 且 shell_kind 显式选择后才可用", "")
	}
	script := strIn(req.Inputs, "script", "command")
	if script == "" {
		return failed(errcode.EmptyScript, "shell 节点缺少 script", "")
	}
	res, err := t.d.Shell.Run(ctx, script, strIn(req.Inputs, "dir"), req.Timeout)
	if err != nil {
		r := failed(errcode.ShellFailed, err.Error(), "")
		r.Err = err
		return r
	}
	status := kernel.EnvelopeOK
	if res.ExitCode != 0 {
		status = kernel.EnvelopeFailed
	}
	return Result{Status: status,
		Summary:   fmt.Sprintf("shell exit=%d", res.ExitCode),
		Artifacts: []string{},
		Data: map[string]any{"output": truncateRunes(res.Output, 32768),
			"exit_code": res.ExitCode, "truncated": res.Truncated}}
}

// ---- search / fetch / browser ----

type searchTool struct{ d Deps }

func (searchTool) Kind() Kind { return KindSearch }

func (t searchTool) Invoke(ctx context.Context, req Request) Result {
	query := strIn(req.Inputs, "query", "q", "topic")
	if query == "" {
		query = req.Goal
	}
	if t.d.Search == nil {
		return failed(errcode.SearchOff, "搜索未启用：config [search] mode=local|vps 后可用（默认 off，fail-closed）", "")
	}
	resp, err := t.d.Search.Search(ctx, query, search.Options{
		Language: strIn(req.Inputs, "language"), TimeRange: strIn(req.Inputs, "time_range"),
		Categories: strIn(req.Inputs, "categories"),
	})
	if err != nil {
		r := fromStateEnvelope(search.ErrorEnvelope(err))
		r.Err = err
		var se *search.Error
		if errors.As(err, &se) {
			r.Retryable = se.Retryable
		}
		return r
	}
	env := resp.Envelope()
	urls := make([]any, 0, len(resp.Results))
	for _, res := range resp.Results {
		urls = append(urls, res.URL)
	}
	env.Data["urls"] = urls
	return fromStateEnvelope(env)
}

type fetchTool struct{ d Deps }

func (fetchTool) Kind() Kind { return KindFetch }

func (t fetchTool) Invoke(ctx context.Context, req Request) Result {
	var urls []string
	if u := strIn(req.Inputs, "url"); u != "" {
		urls = append(urls, u)
	}
	switch v := req.Inputs["urls"].(type) {
	case []any:
		for _, e := range v {
			if s, ok := e.(string); ok && s != "" {
				urls = append(urls, s)
			}
		}
	case string:
		if v != "" {
			urls = append(urls, v)
		}
	}
	if len(urls) == 0 {
		return failed(errcode.MissingURL, "fetch 节点缺少 url/urls", "")
	}
	if t.d.Fetch == nil {
		return failed(errcode.FetchUnavailable, "抓取工具未就绪", "")
	}
	if len(urls) > 3 {
		urls = urls[:3] // serial, bounded: small-model context discipline
	}
	docs := make([]any, 0, len(urls))
	var failures []string
	var first *kernel.Envelope
	for _, u := range urls {
		doc, err := t.d.Fetch.Fetch(ctx, u)
		if err != nil {
			env := fetch.ErrorEnvelope(err)
			if env.Status == kernel.EnvelopeNeedsApproval {
				r := fromStateEnvelope(env) // captcha/login wall: human takes over
				r.Err = err
				var fe *fetch.Error
				if errors.As(err, &fe) {
					r.Retryable = fe.Retryable
				}
				return r
			}
			docs = append(docs, map[string]any{"url": u, "error": err.Error()})
			failures = append(failures, u+": "+err.Error())
			continue
		}
		if first == nil {
			first = doc.Envelope()
		}
		docs = append(docs, map[string]any{"url": doc.FinalURL, "title": doc.Title,
			"text": truncateRunes(doc.Text, 12000), "untrusted": true})
	}
	if first == nil {
		// Per-URL reasons, not a blanket "all failed": DNS vs
		// proxy vs HTTP status need different next steps.
		return failed(errcode.FetchFailed,
			"全部 URL 抓取失败："+strings.Join(failures, "；"),
			"按每条错误检查 URL/网络/代理，或改用浏览器节点")
	}
	first.Data["documents"] = docs
	first.Summary = fmt.Sprintf("fetched %d page(s), untrusted external content", len(docs))
	return fromStateEnvelope(first)
}

type browserTool struct{ d Deps }

func (browserTool) Kind() Kind { return KindBrowser }

func (t browserTool) Invoke(ctx context.Context, req Request) Result {
	if t.d.Browser == nil {
		return failed(errcode.BrowserUnavailable, "浏览器管理器未就绪", "")
	}
	var snap *browser.Snapshot
	var err error
	switch req.Operation {
	case "open_page":
		url := strIn(req.Inputs, "url")
		if url == "" {
			return failed(errcode.MissingURL, "browser open_page 缺少 url", "")
		}
		snap, err = t.d.Browser.Navigate(ctx, url)
	case "snapshot":
		snap, err = t.d.Browser.Snapshot(ctx, intIn(req.Inputs, "offset"), intIn(req.Inputs, "limit"))
	case "act":
		action := strIn(req.Inputs, "action", "tool")
		args, _ := req.Inputs["args"].(map[string]any)
		if args == nil {
			args = req.Inputs
		}
		snap, err = t.d.Browser.ExecuteTool(ctx, action, args, req.Approved)
	default:
		return failed(errcode.UnknownPreset, "未知 browser preset："+req.Operation, "")
	}
	if err != nil {
		r := fromStateEnvelope(browser.ErrorEnvelope(err))
		r.Err = err
		var be *browser.Error
		if errors.As(err, &be) {
			r.Retryable = be.Retryable
		}
		return r
	}
	return fromStateEnvelope(snap.Envelope())
}

// ---- MCP / Skill ----

type mcpTool struct{ d Deps }

func (mcpTool) Kind() Kind { return KindMCP }

// Invoke lists an MCP server's tools (no tool name in inputs) or
// calls one. Permission checks: manual enable switch here, plus
// the manager's approved + package-hash verification inside
// Tools/CallTool — both fail closed.
func (t mcpTool) Invoke(ctx context.Context, req Request) Result {
	name := req.Operation
	if t.d.MCP == nil || t.d.MCPEnabled == nil || !t.d.MCPEnabled(name) {
		return failed(errcode.MCPDisabled, "MCP "+name+" 未启用或未注册", "在 Skills-MCP 页批准并启用")
	}
	toolName := strIn(req.Inputs, "tool", "tool_name")
	if toolName == "" {
		toolsList, err := t.d.MCP.Tools(ctx, name)
		if err != nil {
			r := failed(errcode.MCPToolsFailed, err.Error(), "")
			r.Err = err
			return r
		}
		items := make([]any, 0, len(toolsList))
		for _, tl := range toolsList {
			items = append(items, map[string]any{"name": tl.Name, "description": tl.Description, "untrusted": true})
		}
		return Result{Status: kernel.EnvelopeOK,
			Summary:   fmt.Sprintf("MCP %s 工具 %d 个（描述不可信）", name, len(items)),
			Artifacts: []string{},
			Data:      map[string]any{"tools": items, "untrusted": true}}
	}
	args, _ := req.Inputs["args"].(map[string]any)
	res, err := t.d.MCP.CallTool(ctx, name, toolName, args)
	if err != nil {
		r := failed(errcode.MCPCallFailed, err.Error(), "未批准的 MCP 不可调用")
		r.Err = err
		return r
	}
	status := kernel.EnvelopeOK
	if res.IsError {
		status = kernel.EnvelopeFailed
	}
	return Result{Status: status,
		Summary:   fmt.Sprintf("MCP %s.%s 完成（结果不可信）", name, toolName),
		Artifacts: []string{},
		Data: map[string]any{"content": json.RawMessage(res.Content),
			"untrusted": true, "restarted": res.Restarted}}
}

type skillTool struct{ d Deps }

func (skillTool) Kind() Kind { return KindSkill }

// Invoke is the Skill load-check: manual enable switch, content
// presence and the approved-hash lock. On success the Result data
// carries the resolved instruction pack (skill_name /
// skill_content / objective) for the handler to run as a sub-agent
// task — model execution itself stays with the Model Gateway
// path, not the tool layer. Failure results never carry content.
func (t skillTool) Invoke(_ context.Context, req Request) Result {
	id := req.Operation
	if t.d.Skills == nil || t.d.SkillEnabled == nil || !t.d.SkillEnabled(id) {
		return failed(errcode.SkillDisabled, "Skill "+id+" 未启用或未注册", "在 Skills-MCP 页批准并启用")
	}
	content, ok := "", false
	if t.d.SkillContent != nil {
		content, ok = t.d.SkillContent(id)
	}
	if !ok {
		return failed(errcode.SkillNoContent, "Skill "+id+" 无内容（注册时需提供 content）", "")
	}
	sk, err := t.d.Skills.CheckLoadable(id, []byte(content))
	if err != nil {
		r := failed(errcode.SkillNotLoadable, err.Error(), "未批准或哈希已变化，需重新审批")
		r.Err = err
		return r
	}
	objective := strIn(req.Inputs, "objective", "prompt", "task", "text", "question")
	if objective == "" {
		objective = req.Goal
	}
	return Result{Status: kernel.EnvelopeOK,
		Summary:   "Skill " + sk.Manifest.Name + " 已通过加载检查",
		Artifacts: []string{},
		Data: map[string]any{"skill_name": sk.Manifest.Name,
			"skill_content": content, "objective": objective}}
}

// ---- contained process (code nodes) ----

type processTool struct{}

func (processTool) Kind() Kind        { return KindProcess }
func (processTool) SelfBounded() bool { return true }

// Invoke runs the subprocess under the existing containment
// (process-group / Job Object tree kill, output cap). The Result
// data carries output/exit_code/truncated; Err preserves the
// original error identity (deadline vs exit) for the caller.
func (processTool) Invoke(ctx context.Context, req Request) Result {
	if req.Process == nil || req.Process.Name == "" {
		return failed(errcode.MissingProgram, "process 工具缺少程序", "")
	}
	res, err := tools.RunLimitedOpts(ctx, tools.RunOptions{
		Name: req.Process.Name, Args: req.Process.Args, Dir: req.Process.Dir,
		Env: req.Process.Env, Timeout: req.Timeout, MaxOutput: req.Process.MaxOutput,
	})
	status := kernel.EnvelopeOK
	if err != nil || res.ExitCode != 0 {
		status = kernel.EnvelopeFailed
	}
	r := Result{Status: status,
		Summary:   fmt.Sprintf("%s exit=%d", req.Process.Name, res.ExitCode),
		Artifacts: []string{},
		Data: map[string]any{"output": res.Output,
			"exit_code": res.ExitCode, "truncated": res.Truncated},
		Err: err}
	if err != nil {
		r.ErrorMessage = err.Error()
		if errors.Is(err, context.DeadlineExceeded) {
			r.ErrorCode = errcode.ProcessTimeout
			r.Retryable = true
		}
	}
	return r
}
