package compose

// Node handlers: every workflow node type wired to its subsystem.
// Handlers are registered on a workflow.Executor (the DAG contract);
// the legacy serial scheduler drives them one node at a time through
// nodeExecutor so persistence/approval-suspend/unknown semantics stay
// in one place. Envelope status is canonical ok|failed|needs_approval.

import (
	"lever/prompt"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"lever/internal/approval"
	"lever/internal/browser"
	"lever/internal/customnode"
	"lever/internal/fetch"
	"lever/internal/memory"
	"lever/internal/obs"
	"lever/internal/policy"
	"lever/internal/provider"
	"lever/internal/search"
	"lever/internal/state"
	"lever/internal/storage"
	"lever/internal/task"
	"lever/internal/tools"
	"lever/internal/workflow"
)

type handlers struct {
	app *App
	// tasks overrides app.core.Tasks (tests inject a fake service).
	tasks dispatchTaskService
}

// register builds the workflow.Executor handler table.
func (a *App) registerHandlers() map[workflow.NodeType]workflow.NodeHandler {
	h := &handlers{app: a}
	return map[workflow.NodeType]workflow.NodeHandler{
		workflow.NodeLLM:      h.llm,
		workflow.NodeTool:     h.tool,
		workflow.NodeFile:     h.file,
		workflow.NodeSearch:   h.search,
		workflow.NodeFetch:    h.fetch,
		workflow.NodeBrowser:  h.browser,
		workflow.NodeApproval: h.approval,
		workflow.NodeMemory:   h.memory,
		workflow.NodeSkill:    h.skill,
		workflow.NodeMCP:      h.mcp,
		workflow.NodeTimer:    h.timer,
		workflow.NodeSchedule: h.schedule,
		workflow.NodePrompt:   h.prompt,
		workflow.NodeLoop:     h.loop,
		workflow.NodeCondLoop: h.conditionLoop,
		// Dify-style nodes (handlers_dify.go).
		workflow.NodeKnowledge:  h.knowledgeNode,
		workflow.NodeCondition:  h.condition,
		workflow.NodeClassifier: h.classifier,
		workflow.NodeCode:       h.code,
		workflow.NodeTemplate:   h.template,
		workflow.NodeAggregator: h.aggregator,
		workflow.NodeAssigner:   h.assigner,
		workflow.NodeExtractor:  h.extractor,
		workflow.NodeDocExtract: h.docExtract,
		workflow.NodeHTTP:       h.httpNode,
		workflow.NodeStart:      h.start,
		workflow.NodeEnd:        h.end,
		workflow.NodeDispatch:   h.dispatch,
		workflow.NodeCustom:     h.custom,
	}
}

// ---- envelope conversion (state <-> workflow) ----

func toWorkflowEnv(e *state.Envelope) *workflow.Envelope {
	if e == nil {
		return workflow.FailedEnvelope("empty envelope", "")
	}
	e.Normalize()
	summary := e.Summary
	if summary == "" {
		summary = e.Status
	}
	if r := []rune(summary); len(r) > workflow.MaxSummaryRunes {
		summary = string(r[:workflow.MaxSummaryRunes])
	}
	data := e.Data
	if e.Error != nil {
		if data == nil {
			data = map[string]any{}
		}
		data["error_code"] = e.Error.Code
		data["error"] = e.Error.Message
	}
	return &workflow.Envelope{Status: e.Status, Summary: summary,
		Artifacts: e.Artifacts, Data: data, NextHint: e.NextHint}
}

func toStateEnv(e *workflow.Envelope) *state.Envelope {
	if e == nil {
		return &state.Envelope{Status: state.EnvelopeFailed, Summary: "empty envelope",
			Artifacts: []string{}, Data: map[string]any{},
			Error: &state.ErrInfo{Code: "empty_envelope", Message: "empty envelope"}}
	}
	out := &state.Envelope{Status: state.NormalizeEnvelopeStatus(e.Status),
		Summary: e.Summary, Artifacts: e.Artifacts, Data: e.Data, NextHint: e.NextHint}
	if out.Status == state.EnvelopeFailed {
		code, _ := e.Data["error_code"].(string)
		if code == "" {
			code = "node_failed"
		}
		msg, _ := e.Data["error"].(string)
		if msg == "" {
			msg = e.Summary
		}
		out.Error = &state.ErrInfo{Code: code, Message: msg}
		if out.Data == nil {
			out.Data = map[string]any{}
		}
		out.Data["error_code"] = code
		out.Data["error"] = msg
	}
	return out.Normalize()
}

func failedWF(code, msg, hint string) *workflow.Envelope {
	env := workflow.FailedEnvelope(msg, hint)
	env.Data = map[string]any{"error_code": code, "error": msg}
	return env
}

// ---- input helpers ----

func strIn(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func boolIn(m map[string]any, key string) bool {
	v, _ := m[key].(bool)
	return v
}

func intIn(m map[string]any, key string) int {
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	case json.Number:
		n, _ := v.Int64()
		return int(n)
	}
	return 0
}

// resolveBindings substitutes {{node.output}} / {{node.data.key}}
// bindings in string inputs from upstream envelopes. The scheduler
// binds variables; the model never copies data (P1-02).
func resolveBindings(inputs map[string]any, upstream map[string]*state.Envelope) map[string]any {
	out, _ := resolveBindingsChecked(inputs, upstream)
	return out
}

// resolveBindingsChecked also reports binding-shaped expressions
// ({{node.output}} / {{node.data.key}} / ...) that could not be
// resolved, so the caller can fail the node instead of silently
// passing the literal placeholder downstream (01-P1-3 residual).
// Single-word placeholders ({{item}}, {{keywords}}) and param
// placeholders are other stages' business and are not reported.
func resolveBindingsChecked(inputs map[string]any, upstream map[string]*state.Envelope) (map[string]any, []string) {
	var unresolved []string
	out := make(map[string]any, len(inputs))
	for k, v := range inputs {
		out[k] = resolveValue(v, upstream, &unresolved)
	}
	return out, unresolved
}

func resolveValue(v any, upstream map[string]*state.Envelope, unresolved *[]string) any {
	switch t := v.(type) {
	case string:
		return resolveString(t, upstream, unresolved)
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[k] = resolveValue(e, upstream, unresolved)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = resolveValue(e, upstream, unresolved)
		}
		return out
	default:
		return v
	}
}

func isBindingExpr(expr string) bool {
	parts := strings.Split(expr, ".")
	if len(parts) < 2 || parts[0] == "param" {
		return false
	}
	switch parts[1] {
	case "output", "summary", "data", "artifacts":
		return true
	}
	return false
}

func resolveString(s string, upstream map[string]*state.Envelope, unresolved *[]string) any {
	trimmed := strings.TrimSpace(s)
	// Whole-string binding keeps the bound value's type.
	if strings.HasPrefix(trimmed, "{{") && strings.HasSuffix(trimmed, "}}") &&
		strings.Count(trimmed, "{{") == 1 {
		expr := strings.TrimSpace(trimmed[2 : len(trimmed)-2])
		if val, ok := lookupBinding(expr, upstream); ok {
			return val
		}
		if isBindingExpr(expr) {
			*unresolved = append(*unresolved, expr)
		}
		return s
	}
	for {
		start := strings.Index(s, "{{")
		if start < 0 {
			return s
		}
		end := strings.Index(s[start:], "}}")
		if end < 0 {
			return s
		}
		expr := strings.TrimSpace(s[start+2 : start+end])
		val, ok := lookupBinding(expr, upstream)
		if !ok {
			if isBindingExpr(expr) {
				*unresolved = append(*unresolved, expr)
			}
			return s
		}
		s = s[:start] + stringifyBinding(val) + s[start+end+2:]
	}
}

func lookupBinding(expr string, upstream map[string]*state.Envelope) (any, bool) {
	parts := strings.Split(expr, ".")
	if len(parts) < 2 {
		return nil, false
	}
	env, ok := upstream[parts[0]]
	if !ok || env == nil {
		return nil, false
	}
	switch parts[1] {
	case "output", "summary":
		if len(parts) == 2 {
			if env.Data != nil {
				if v, ok := env.Data["output"]; ok {
					return v, true
				}
				if v, ok := env.Data["text"]; ok {
					return v, true
				}
			}
			return env.Summary, true
		}
	case "data":
		cur := any(env.Data)
		for _, p := range parts[2:] {
			m, ok := cur.(map[string]any)
			if !ok {
				return nil, false
			}
			cur, ok = m[p]
			if !ok {
				return nil, false
			}
		}
		return cur, true
	case "artifacts":
		return env.Artifacts, true
	case "status":
		return env.Status, true
	}
	return nil, false
}

func stringifyBinding(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case nil:
		return ""
	default:
		raw, err := json.Marshal(t)
		if err != nil {
			return fmt.Sprint(t)
		}
		return truncateStr(string(raw), 8192)
	}
}

// ---- llm: ACP task service, provider fallback when dsh absent ----

func publicInputs(inputs map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range inputs {
		if strings.HasPrefix(k, "_") {
			continue
		}
		out[k] = v
	}
	return out
}

// ancestorApprovalPaths returns the exact paths an approved
// upstream approval gate listed on its card: plan moves surfaced
// from upstream envelopes (the v0.24 organize flow) plus any paths
// declared on the approval node itself. Only these paths may be
// exempted from the workspace-outside gate downstream; every
// other gate (delete/execute/write_script/secret/...) still
// applies (P0-3). Empty = no approved ancestor gate.
func ancestorApprovalPaths(wf *state.Workflow, n state.Node, upstream map[string]*state.Envelope) []string {
	byID := map[string]state.Node{}
	for _, wn := range wf.Nodes {
		byID[wn.ID] = wn
	}
	approvedGate := false
	gateAncestors := map[string]bool{}
	var paths []string
	seen := map[string]bool{}
	add := func(v string) {
		if v != "" && !seen[v] {
			seen[v] = true
			paths = append(paths, v)
		}
	}
	visited := map[string]bool{}
	stack := append([]string{}, n.DependsOn...)
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if visited[id] {
			continue
		}
		visited[id] = true
		wn, ok := byID[id]
		if !ok {
			continue
		}
		if wn.Type == state.NodeApproval {
			if env := upstream[id]; env != nil && state.NormalizeEnvelopeStatus(env.Status) == "ok" {
				approvedGate = true
				for _, pth := range policy.NodePaths(wn) {
					add(pth)
				}
				// Only plan outputs upstream of THIS gate were
				// listed on its card.
				anc := append([]string{}, wn.DependsOn...)
				for len(anc) > 0 {
					aid := anc[len(anc)-1]
					anc = anc[:len(anc)-1]
					if gateAncestors[aid] {
						continue
					}
					gateAncestors[aid] = true
					if awn, ok := byID[aid]; ok {
						anc = append(anc, awn.DependsOn...)
					}
				}
			}
		}
		stack = append(stack, wn.DependsOn...)
	}
	if !approvedGate {
		return nil
	}
	// Plan moves the approval card listed (plan output upstream
	// of the approved gate only).
	for id, env := range upstream {
		if !gateAncestors[id] {
			continue
		}
		if env == nil || env.Data == nil {
			continue
		}
		moves, ok := env.Data["moves"].([]any)
		if !ok {
			continue
		}
		for _, item := range moves {
			if m, ok := item.(map[string]any); ok {
				if v, ok := m["from"].(string); ok {
					add(v)
				}
				if v, ok := m["to"].(string); ok {
					add(v)
				}
			}
		}
	}
	return paths
}

// fileOpsFor builds file ops confined to workspace + whitelist
// roots (+ full-access anywhere, + this node's own paths when a
// human approved this node / an upstream approval gate).
func (h *handlers) fileOpsFor(node workflow.Node, inputs map[string]any) *tools.FileOps {
	a := h.app
	perms := policy.LoadPermissions(a.dataDir)
	roots := perms.WhitelistRoots()
	addRoot := func(pth string) {
		if filepath.IsAbs(pth) {
			roots = append(roots, pth, filepath.Dir(pth))
		}
	}
	if boolIn(node.Config, "approved") {
		// Human approved THIS node's card, which listed its paths.
		probe := state.Node{Inputs: inputs, Config: node.Config}
		for _, pth := range policy.NodePaths(probe) {
			addRoot(pth)
		}
	}
	// Upstream-approved plan: only the card-listed paths, never
	// every path this node happens to declare (P0-3).
	switch v := inputs["_outside_approved_paths"].(type) {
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
	return tools.NewFileOps(a.runner.WithAllowedRoots(roots, perms.Mode == policy.ModeFull))
}

func (h *handlers) llm(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	a := h.app
	objective := strIn(inputs, "objective", "prompt", "task", "text", "question")
	if objective == "" {
		objective = node.Goal
	}
	if objective == "" {
		raw, _ := json.Marshal(inputs)
		objective = string(raw)
	}
	role := string(node.Role)
	if role == "" {
		if policy.Roles[node.Preset] {
			role = node.Preset
		} else {
			role = "researcher"
		}
	}
	// Disposable sub-agent = fresh memory: no long-term memory
	// injection. Explicit memory nodes still read on demand.
	memCtx := ""
	// Node inputs (entries/rule/...) are the actual work material:
	// without them a plan node only sees its goal and cannot
	// produce e.g. data.moves for the real file list.
	if raw, err := json.Marshal(publicInputs(inputs)); err == nil && string(raw) != "{}" {
		memCtx = "节点输入（JSON）：\n" + truncateStr(string(raw), 24000)
	}
	upstreamCtx := strIn(inputs, "_upstream")
	promptCtx := renderPromptStack(promptStackIn(inputs))
	contextText := strings.TrimSpace(strings.Join([]string{promptCtx, memCtx, upstreamCtx}, "\n\n"))

	if a.dshPath() != "" && a.core != nil {
		return h.llmViaTask(ctx, node, inputs, role, objective, contextText)
	}
	return h.llmViaProvider(ctx, node, role, objective, contextText)
}

func (h *handlers) llmViaTask(ctx context.Context, node workflow.Node, inputs map[string]any,
	role, objective, contextText string) (*workflow.Envelope, error) {
	svc := h.taskService()
	if svc == nil {
		return failedWF("task_submit_failed", "任务服务未就绪", ""), nil
	}
	wfID := strIn(inputs, "_workflow_id")
	idem := node.IdempotencyKey
	if idem == "" {
		idem = fmt.Sprintf("wf:%s:%s:%s", wfID, node.ID, workflow.InputHash(inputs))
	}
	req := task.SubmitRequest{
		Role: role, Title: firstNonEmpty(node.Goal, objective),
		Objective: objective, Context: contextText,
		WorkflowID: wfID, IdempotencyKey: idem, TimeoutMs: node.TimeoutMs,
	}
	// Workflow-internal origin (same as dispatch): a node already
	// approved at the workflow gate must not be carded twice, and
	// readonly still rejects write roles inside SubmitInternal.
	var t *storage.Task
	var err error
	if internal, ok := svc.(interface {
		SubmitInternal(task.SubmitRequest, bool) (*storage.Task, error)
	}); ok {
		t, err = internal.SubmitInternal(req, boolIn(node.Config, "approved"))
	} else {
		t, err = svc.Submit(req)
	}
	if err != nil {
		return failedWF("task_submit_failed", "派发子任务失败："+err.Error(), ""), nil
	}
	// Re-run after approval: the same idempotent task is waiting;
	// approving the node approves the task, then we wait for it.
	if t.Status == string(task.StatusWaitingApproval) && boolIn(node.Config, "approved") {
		_ = svc.Approve(t.ID, true, "workflow-approval")
	}
	env, done, err := svc.Wait(ctx, t.ID)
	if err != nil {
		if ctx.Err() != nil {
			// Node cancelled/timed out: cancel the sub-task too,
			// or an orphan agent keeps running (and writing)
			// after the workflow moved on (01-P1-1).
			_ = svc.Cancel(t.ID)
			return nil, ctx.Err()
		}
		return failedWF("task_wait_failed", err.Error(), ""), nil
	}
	out := &workflow.Envelope{Status: state.NormalizeEnvelopeStatus(env.Status),
		Summary: env.Summary, Artifacts: env.Artifacts, NextHint: env.NextHint,
		Data: map[string]any{"task_id": t.ID, "role": role}}
	if env.Data != nil {
		for k, v := range env.Data {
			out.Data[k] = v
		}
		// Sub-agent envelope often arrives as content/output text:
		// parse it and merge its data (moves/items/...) so
		// downstream bindings like {{plan.data.moves}} resolve.
		for _, k := range []string{"content", "output", "raw"} {
			if text, ok := env.Data[k].(string); ok && text != "" {
				if parsed, err := policy.ParseEnvelope(text); err == nil && parsed != nil {
					for dk, dv := range parsed.Data {
						if _, exists := out.Data[dk]; !exists {
							out.Data[dk] = dv
						}
					}
					if out.Summary == "" || len([]rune(out.Summary)) > 200 {
						if parsed.Summary != "" {
							out.Summary = parsed.Summary
						}
					}
				}
			}
		}
	}
	if done != nil {
		out.Data["task_status"] = done.Status
		if done.UsageJSON != "" {
			out.Data["usage"] = done.UsageJSON
		}
		if done.ErrorCode != "" {
			if _, ok := out.Data["error_code"]; !ok {
				out.Data["error_code"] = done.ErrorCode
			}
		}
	}
	if out.Status == state.EnvelopeFailed {
		code, _ := out.Data["error_code"].(string)
		if code == "" {
			code = "task_failed"
			out.Data["error_code"] = code
		}
		msg, _ := out.Data["error"].(string)
		if msg == "" {
			msg = env.Summary
			out.Data["error"] = msg
		}
	}
	if out.Summary == "" {
		out.Summary = out.Status
	}
	return out, nil
}

// chatWithLease runs one provider-direct model call under the
// single-model lease, so lease status tells the truth while a
// workflow node (not a dispatch task) is talking to the model,
// and chat/tasks cannot overlap it. Only the Chat call itself is
// wrapped — never a task Wait, which needs the lease itself.
// Without a core (unit tests) it degrades to a plain call.
func (h *handlers) chatWithLease(ctx context.Context, label, system, user string, maxOut int) (string, error) {
	a := h.app
	if a == nil || a.core == nil || a.core.Tasks == nil {
		return a.llm.Chat(ctx, system, user, maxOut)
	}
	release, err := a.core.Tasks.AcquireModelLease(ctx, label)
	if err != nil {
		return "", err
	}
	defer release()
	return a.llm.Chat(ctx, system, user, maxOut)
}

func (h *handlers) llmViaProvider(ctx context.Context, node workflow.Node,
	role, objective, contextText string) (*workflow.Envelope, error) {
	a := h.app
	cur := a.llm.Settings()
	if cur.BaseURL == "" || cur.Model == "" {
		return failedWF("model_not_configured",
			"dsh 未找到且模型 API 未配置完整：请在设置页填 base_url/model_name，或安装 dsh",
			"设置页保存后立即生效"), nil
	}
	system := prompt.Render("node-llm.md", map[string]string{"role": role})
	user := objective
	if contextText != "" {
		user = contextText + "\n\n任务：\n" + objective
	}
	// No per-preset output cap: 0 (default) omits max_tokens so
	// reasoning + answer run until the work is done. A positive
	// max_output_tokens in settings is honoured as-is.
	maxOut := cur.MaxOutputTokens
	raw, err := h.chatWithLease(ctx, "workflow-"+node.ID, system, user, maxOut)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return failedWF("provider_error", "模型调用失败："+err.Error(), ""), nil
	}
	env, err := policy.ParseEnvelope(raw)
	if err != nil || env == nil {
		summary := strings.TrimSpace(raw)
		if r := []rune(summary); len(r) > 200 {
			summary = string(r[:200])
		}
		out := failedWF("parse_error", "模型输出无法解析为结果信封", "查看 data.raw_output 人工核对")
		out.Data["raw_output"] = truncateStr(raw, 8192)
		out.Data["content"] = truncateStr(raw, 60000)
		out.Data["output"] = truncateStr(raw, 60000)
		out.Data["summary_raw"] = summary
		return out, nil
	}
	out := toWorkflowEnv(env)
	if out.Data == nil {
		out.Data = map[string]any{}
	}
	if _, ok := out.Data["content"]; !ok {
		out.Data["content"] = truncateStr(raw, 60000)
	}
	if _, ok := out.Data["output"]; !ok {
		out.Data["output"] = truncateStr(raw, 60000)
	}
	return out, nil
}

// ---- tool / file ----

func (h *handlers) tool(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	switch node.Preset {
	case "file_list", "file_read":
		env, err := h.fileOpsFor(node, inputs).Run(ctx, node.Preset, inputs)
		if err != nil {
			return failedWF("tool_rejected", err.Error(), ""), nil
		}
		return toWorkflowEnv(env), nil
	case "run_command":
		return h.runCommand(ctx, node, inputs)
	case "shell":
		return h.runShell(ctx, node, inputs)
	default:
		return failedWF("unknown_preset", "未知 tool preset："+node.Preset, ""), nil
	}
}

func (h *handlers) runCommand(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	a := h.app
	if a.controlled == nil {
		return failedWF("command_not_configured",
			"受控命令执行未配置：config [tools] allowed_programs 为空时 fail-closed", ""), nil
	}
	program := strIn(inputs, "program", "command")
	var args []string
	switch v := inputs["args"].(type) {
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
	timeout := time.Duration(node.TimeoutMs) * time.Millisecond
	res, err := a.controlled.Run(ctx, tools.Command{
		Program: program, Args: args, Dir: strIn(inputs, "dir"), Timeout: timeout,
	})
	if err != nil {
		return failedWF("command_rejected", err.Error(), "程序须在 [tools] allowed_programs 白名单内"), nil
	}
	status := workflow.StatusOK
	if res.ExitCode != 0 {
		status = workflow.StatusFailed
	}
	return &workflow.Envelope{Status: status,
		Summary:   fmt.Sprintf("%s exit=%d", program, res.ExitCode),
		Artifacts: []string{},
		Data: map[string]any{"output": truncateStr(res.Output, 32768),
			"exit_code": res.ExitCode, "truncated": res.Truncated,
			"total_bytes": res.TotalBytes, "spill_path": res.SpillPath}}, nil
}

func (h *handlers) runShell(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	a := h.app
	if a.shellExec == nil {
		return failedWF("shell_not_configured",
			"shell 执行器未启用：config [tools] shell_enabled=true 且 shell_kind 显式选择后才可用", ""), nil
	}
	script := strIn(inputs, "script", "command")
	if script == "" {
		return failedWF("empty_script", "shell 节点缺少 script", ""), nil
	}
	timeout := time.Duration(node.TimeoutMs) * time.Millisecond
	res, err := a.shellExec.Run(ctx, script, strIn(inputs, "dir"), timeout)
	if err != nil {
		return failedWF("shell_failed", err.Error(), ""), nil
	}
	status := workflow.StatusOK
	if res.ExitCode != 0 {
		status = workflow.StatusFailed
	}
	return &workflow.Envelope{Status: status,
		Summary:   fmt.Sprintf("shell exit=%d", res.ExitCode),
		Artifacts: []string{},
		Data: map[string]any{"output": truncateStr(res.Output, 32768),
			"exit_code": res.ExitCode, "truncated": res.Truncated}}, nil
}

func (h *handlers) file(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	env, err := h.fileOpsFor(node, inputs).Run(ctx, node.Preset, inputs)
	if err != nil {
		return failedWF("file_rejected", err.Error(), ""), nil
	}
	return toWorkflowEnv(env), nil
}

// ---- search / fetch / browser (P2) ----

func (h *handlers) search(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	a := h.app
	query := strIn(inputs, "query", "q", "topic")
	if query == "" {
		query = node.Goal
	}
	if a.search == nil {
		return failedWF("search_off", "搜索未启用：config [search] mode=local|vps 后可用（默认 off，fail-closed）", ""), nil
	}
	resp, err := a.search.Search(ctx, query, search.Options{
		Language: strIn(inputs, "language"), TimeRange: strIn(inputs, "time_range"),
		Categories: strIn(inputs, "categories"),
	})
	if err != nil {
		return toWorkflowEnv(search.ErrorEnvelope(err)), nil
	}
	env := resp.Envelope()
	urls := make([]any, 0, len(resp.Results))
	for _, r := range resp.Results {
		urls = append(urls, r.URL)
	}
	env.Data["urls"] = urls
	return toWorkflowEnv(env), nil
}

func (h *handlers) fetch(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	a := h.app
	var urls []string
	if u := strIn(inputs, "url"); u != "" {
		urls = append(urls, u)
	}
	switch v := inputs["urls"].(type) {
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
		return failedWF("missing_url", "fetch 节点缺少 url/urls", ""), nil
	}
	if len(urls) > 3 {
		urls = urls[:3] // serial, bounded: small-model context discipline
	}
	docs := make([]any, 0, len(urls))
	var first *state.Envelope
	for _, u := range urls {
		doc, err := a.fetch.Fetch(ctx, u)
		if err != nil {
			env := fetch.ErrorEnvelope(err)
			if env.Status == state.EnvelopeNeedsApproval {
				return toWorkflowEnv(env), nil // captcha/login wall: human takes over
			}
			docs = append(docs, map[string]any{"url": u, "error": err.Error()})
			continue
		}
		if first == nil {
			first = doc.Envelope()
		}
		docs = append(docs, map[string]any{"url": doc.FinalURL, "title": doc.Title,
			"text": truncateStr(doc.Text, 12000), "untrusted": true})
	}
	if first == nil {
		return failedWF("fetch_failed", "全部 URL 抓取失败", "检查 URL 或改用浏览器节点"), nil
	}
	first.Data["documents"] = docs
	first.Summary = fmt.Sprintf("fetched %d page(s), untrusted external content", len(docs))
	return toWorkflowEnv(first), nil
}

func (h *handlers) browser(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	a := h.app
	if a.browser == nil {
		return failedWF("browser_unavailable", "浏览器管理器未就绪", ""), nil
	}
	approved := boolIn(node.Config, "approved")
	var snap *browser.Snapshot
	var err error
	switch node.Preset {
	case "open_page":
		url := strIn(inputs, "url")
		if url == "" {
			return failedWF("missing_url", "browser open_page 缺少 url", ""), nil
		}
		snap, err = a.browser.Navigate(ctx, url)
	case "snapshot":
		snap, err = a.browser.Snapshot(ctx, intIn(inputs, "offset"), intIn(inputs, "limit"))
	case "act":
		action := strIn(inputs, "action", "tool")
		args, _ := inputs["args"].(map[string]any)
		if args == nil {
			args = inputs
		}
		snap, err = a.browser.ExecuteTool(ctx, action, args, approved)
	default:
		return failedWF("unknown_preset", "未知 browser preset："+node.Preset, ""), nil
	}
	if err != nil {
		return toWorkflowEnv(browser.ErrorEnvelope(err)), nil
	}
	return toWorkflowEnv(snap.Envelope()), nil
}

// ---- approval: register card, suspend via envelope (no lease held) ----

func (h *handlers) approval(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	a := h.app
	if boolIn(node.Config, "approved") {
		return workflow.OKEnvelope("已批准", map[string]any{"approved": true}, nil), nil
	}
	wfID := strIn(inputs, "_workflow_id")
	title := firstNonEmpty(node.Goal, strIn(inputs, "title"), "需要人工审批")
	if a.approvals != nil {
		files, commands, _, scope := approvalBlastRadius(node.Config, inputs)
		var moveLines []string
		if moves, ok := inputs["_plan_moves"].([]any); ok {
			for _, item := range moves {
				if m, ok := item.(map[string]any); ok {
					from, _ := m["from"].(string)
					to, _ := m["to"].(string)
					if from != "" && to != "" {
						files = append(files, from+" → "+to)
						moveLines = append(moveLines, "- "+from+" → "+to)
					}
				}
			}
			if len(moveLines) > 0 {
				scope = "按计划移动 " + fmt.Sprint(len(moveLines)) + " 个文件（含 workspace 外路径）"
			}
		}
		if scope == "" {
			scope = "风险等级 L2 · 批准后继续后续节点"
		}
		snode := state.Node{ID: node.ID, Type: state.NodeType(node.Type),
			Preset: node.Preset, Role: string(node.Role), Goal: node.Goal,
			Config: node.Config, Inputs: inputs}
		detail := "批准后继续后续节点。批准只豁免下方列明路径的 workspace 外一项；" +
			"删除/执行/写脚本等动作仍需各自审批。"
		if len(moveLines) > 0 {
			detail += "\n计划移动清单：\n" + strings.Join(moveLines, "\n")
		}
		if declared := strIn(inputs, "detail", "scope"); declared != "" {
			detail += "\n节点自述（未经核实）：" + truncateStr(declared, 1000)
		}
		contentHash := approvalContentHash(snode, inputs)
		a.createApprovalCard(approval.Request{
			ID: approvalID(wfID, node.ID), WorkflowID: wfID, NodeID: node.ID,
			Title: title, Detail: detail,
			Risk: "L2", Reversible: true, Scope: scope,
			Files: files, Commands: commands, Hash: contentHash,
			ContentHash: contentHash,
			Role:        string(node.Role),
		})
	}
	a.notifyApproval(title, wfID)
	return workflow.ApprovalEnvelope("等待人工审批："+title, "在审批中心批准或拒绝"), nil
}

// approvalBlastRadius extracts the concrete files/commands/hash
// a card must show from node config + resolved inputs, so approval
// is never a blind yes. Unknown shapes yield empty lists, which
// the UI renders as 未声明 rather than inventing scope.
func approvalBlastRadius(config, inputs map[string]any) (files, commands []string, hash, scope string) {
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
			scope = strIn(m, "scope")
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

// ---- approval card content (P1-1): never a blind yes ----

// approvalContentHash is computed server-side over the normalized
// resolved inputs + config. Model-supplied hash fields are stripped
// before hashing and never trusted.
func approvalContentHash(n state.Node, resolved map[string]any) string {
	var strip func(v any) any
	strip = func(v any) any {
		switch t := v.(type) {
		case map[string]any:
			out := map[string]any{}
			for k, val := range t {
				switch k {
				case "approved", "_approved", "_outside_approved",
					"_outside_approved_paths", "_workflow_id", "_upstream",
					"_plan_moves", "_prompt_stack", "hash", "sha256",
					"approved_hash", "content_hash":
					continue
				}
				out[k] = strip(val)
			}
			return out
		case []any:
			out := make([]any, len(t))
			for i, e := range t {
				out[i] = strip(e)
			}
			return out
		default:
			return v
		}
	}
	payload := map[string]any{
		"type": string(n.Type), "preset": n.Preset, "role": n.Role,
		"side_effect": string(n.SideEffect),
		"config":      strip(n.Config), "inputs": strip(resolved),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		raw = []byte(fmt.Sprint(payload))
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func approvalJSON(v any, maxRunes int) string {
	if v == nil {
		return ""
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return truncateStr(fmt.Sprint(v), maxRunes)
	}
	return truncateStr(string(raw), maxRunes)
}

// approvalDetail renders, per node type, exactly what will happen:
// script/code text, method+URL+allow_private, browser action+args,
// MCP tool+args, move from->to, write target + overwrite state.
// Human-readable plain text for the card's detail field.
func approvalDetail(n state.Node, resolved map[string]any, workspace string) string {
	get := func(keys ...string) string {
		if v := strIn(resolved, keys...); v != "" {
			return v
		}
		return strIn(n.Config, keys...)
	}
	getBool := func(key string) bool {
		return boolIn(resolved, key) || boolIn(n.Config, key)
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
	fmt.Fprintf(&b, "）· 权限动作 %s\n", policy.ActionOf(state.Node{
		Type: n.Type, Preset: n.Preset, Config: n.Config, Inputs: resolved}))

	switch {
	case n.Preset == "shell":
		fmt.Fprintf(&b, "执行 shell 脚本（目录 %s）：\n%s\n",
			firstNonEmpty(get("dir"), "workspace"), get("script", "command"))
	case n.Preset == "run_command":
		args := approvalJSON(firstAny(resolved["args"], n.Config["args"]), 2000)
		fmt.Fprintf(&b, "执行命令：%s %s（目录 %s）\n",
			get("program", "command"), args, firstNonEmpty(get("dir"), "workspace"))
	case n.Type == state.NodeCode:
		fmt.Fprintf(&b, "执行 %s 代码：\n%s\n",
			firstNonEmpty(n.Preset, get("language", "lang")), get("code", "script"))
	case n.Type == state.NodeHTTP:
		method := strings.ToUpper(firstNonEmpty(get("method"), "GET"))
		fmt.Fprintf(&b, "HTTP 请求：%s %s\nallow_private=%v（true=允许访问本机/内网地址）\n",
			method, get("url"), getBool("allow_private"))
		if h := firstAny(resolved["headers"], n.Config["headers"]); h != nil {
			fmt.Fprintf(&b, "headers：%s\n", approvalJSON(maskSecretValues(h), 2000))
		}
		if body := get("body"); body != "" {
			fmt.Fprintf(&b, "body（%d 字节）：\n%s\n", len(body), truncateStr(body, 2000))
		}
	case n.Type == state.NodeBrowser:
		if n.Preset == "act" {
			fmt.Fprintf(&b, "浏览器动作：%s\n参数：%s\n",
				get("action", "tool"), approvalJSON(firstAny(resolved["args"], resolved), 3000))
		} else {
			fmt.Fprintf(&b, "浏览器 %s：%s\n", n.Preset, get("url"))
		}
	case n.Type == state.NodeMCP:
		fmt.Fprintf(&b, "MCP 服务 %s 调用工具 %s\n参数：%s\n",
			n.Preset, get("tool", "tool_name"), approvalJSON(resolved["args"], 3000))
	case n.Type == state.NodeSkill:
		fmt.Fprintf(&b, "Skill %s\n目标：%s\n", n.Preset,
			truncateStr(get("objective", "prompt", "task", "text"), 2000))
	case n.Type == state.NodeCustom:
		if def, err := customnode.FromSnapshot(n.Config["custom_definition"]); err == nil {
			fmt.Fprintf(&b, "自定义节点「%s」（%s）\n", def.Name, def.Execution.Kind)
			switch def.Execution.Kind {
			case customnode.KindCode:
				fmt.Fprintf(&b, "语言 %s，代码：\n%s\n", def.Execution.Language, def.Execution.Code)
			case customnode.KindHTTP:
				fmt.Fprintf(&b, "HTTP：%s %s\nallow_private=%v\nbody：%s\n",
					firstNonEmpty(def.Execution.Method, "GET"), def.Execution.URL,
					getBool("allow_private"), truncateStr(def.Execution.Body, 2000))
			default:
				fmt.Fprintf(&b, "prompt：%s\n", truncateStr(def.Execution.Prompt, 2000))
			}
		}
		fmt.Fprintf(&b, "输入：%s\n", approvalJSON(publicInputs(resolved), 3000))
	case n.Preset == "file_write":
		dest := get("path", "file", "filepath", "to", "dest")
		content := get("content")
		fmt.Fprintf(&b, "写入文件：%s%s，overwrite=%v\n内容（%d 字节）：\n%s\n",
			dest, existsNote(dest), getBool("overwrite"), len(content),
			truncateStr(content, 2000))
	case n.Preset == "file_move" || n.Preset == "file_copy":
		verb := "移动"
		if n.Preset == "file_copy" {
			verb = "复制"
		}
		if plan := planEntries(resolved, n.Config); len(plan) > 0 {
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
	case n.Type == state.NodeFetch:
		fmt.Fprintf(&b, "抓取 URL：%s %s\n", get("url"), approvalJSON(resolved["urls"], 1000))
	case n.Type == state.NodeSearch:
		fmt.Fprintf(&b, "搜索：%s\n", get("query", "q", "topic"))
	case n.Type == state.NodeLLM || n.Type == state.NodeDispatch:
		fmt.Fprintf(&b, "子 agent 角色 %s\n目标：%s\n", firstNonEmpty(n.Role, n.Preset),
			truncateStr(firstNonEmpty(get("objective", "prompt", "task", "text"), n.Goal), 3000))
	default:
		if goal := firstNonEmpty(n.Goal, get("objective", "prompt", "text")); goal != "" {
			fmt.Fprintf(&b, "目标：%s\n", truncateStr(goal, 2000))
		}
		if in := publicInputs(resolved); len(in) > 0 {
			fmt.Fprintf(&b, "输入：%s\n", approvalJSON(in, 3000))
		}
	}
	probe := state.Node{Type: n.Type, Preset: n.Preset, Config: n.Config, Inputs: resolved}
	for _, pth := range policy.NodePaths(probe) {
		switch {
		case policy.IsSecretPath(pth):
			fmt.Fprintf(&b, "⚠ 密钥/凭据路径：%s\n", pth)
		case policy.IsSensitivePath(pth):
			fmt.Fprintf(&b, "⚠ 敏感目标路径：%s\n", pth)
		}
	}
	return truncateStr(strings.TrimSpace(b.String()), 12000)
}

func firstAny(vals ...any) any {
	for _, v := range vals {
		if v != nil {
			return v
		}
	}
	return nil
}

// maskSecretValues hides credential-looking header values on cards
// (names stay visible so the approver sees auth is being sent).
func maskSecretValues(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	out := map[string]any{}
	for k, val := range m {
		lk := strings.ToLower(k)
		if strings.Contains(lk, "auth") || strings.Contains(lk, "key") ||
			strings.Contains(lk, "token") || strings.Contains(lk, "secret") ||
			strings.Contains(lk, "cookie") {
			out[k] = "***"
		} else {
			out[k] = val
		}
	}
	return out
}

func planEntries(resolved, config map[string]any) [][2]string {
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
func (a *App) createApprovalCard(req approval.Request) {
	if a == nil || a.approvals == nil {
		return
	}
	if pending, err := a.approvals.Pending(); err == nil {
		for _, p := range pending {
			if p.WorkflowID == req.WorkflowID && p.NodeID == req.NodeID {
				req.ID = p.ID
				break
			}
		}
	}
	if _, err := a.approvals.Create(req); err != nil {
		req.ID = req.ID + "-r" + fmt.Sprint(time.Now().UnixNano())
		if _, err2 := a.approvals.Create(req); err2 != nil && a.log != nil {
			a.log.Warn("approval_create_failed", "workflow_id", req.WorkflowID,
				"node_id", req.NodeID, "error", err2.Error())
		}
	}
}

func approvalID(wfID, nodeID string) string {
	if wfID == "" {
		return "ap_" + nodeID
	}
	return "ap_" + wfID + "_" + nodeID
}

// ---- memory ----

func (h *handlers) memory(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	a := h.app
	if a.memory == nil {
		return failedWF("memory_unavailable", "记忆存储未就绪", ""), nil
	}
	switch node.Preset {
	case "memory_read":
		query := strIn(inputs, "query", "key", "topic")
		if path := strIn(inputs, "path"); path != "" {
			content, err := a.memory.Read(path)
			if err != nil {
				return failedWF("memory_read_failed", err.Error(), ""), nil
			}
			return workflow.OKEnvelope("已读取记忆 "+path,
				map[string]any{"path": path, "content": truncateStr(content, 32768)}, nil), nil
		}
		frags, tokens, err := a.memory.Inject(firstNonEmpty(query, node.Goal), 1200)
		if err != nil {
			return failedWF("memory_read_failed", err.Error(), ""), nil
		}
		items := make([]any, 0, len(frags))
		for _, f := range frags {
			items = append(items, map[string]any{"path": f.Path, "text": f.Text, "tokens": f.Tokens})
		}
		return workflow.OKEnvelope(fmt.Sprintf("记忆片段 %d 条（约 %d token）", len(frags), tokens),
			map[string]any{"fragments": items, "content": memory.RenderInjection(frags)}, nil), nil
	case "memory_propose":
		text := strIn(inputs, "value", "content", "text")
		if text == "" {
			return failedWF("empty_content", "memory_propose 缺少 value/content", ""), nil
		}
		if key := strIn(inputs, "key"); key != "" {
			text = key + "：" + text
		}
		cands, err := a.memory.Extract(text, "workflow:"+strIn(inputs, "_workflow_id")+"/"+node.ID)
		if err != nil {
			return failedWF("memory_propose_failed", err.Error(), ""), nil
		}
		ids := make([]any, 0, len(cands))
		for _, c := range cands {
			ids = append(ids, map[string]any{"id": c.ID, "status": string(c.Status), "category": c.Category})
		}
		return workflow.OKEnvelope(fmt.Sprintf("已生成 %d 条记忆候选，待确认", len(cands)),
			map[string]any{"candidates": ids}, nil), nil
	default:
		return failedWF("unknown_preset", "未知 memory preset："+node.Preset, ""), nil
	}
}

// ---- skill / mcp ----

func (h *handlers) skill(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	a := h.app
	id := node.Preset
	if a.skills == nil || !a.toggles.SkillEnabled(id) {
		return failedWF("skill_disabled", "Skill "+id+" 未启用或未注册", "在 Skills-MCP 页批准并启用"), nil
	}
	content, ok := a.toggles.SkillContent(id)
	if !ok {
		return failedWF("skill_no_content", "Skill "+id+" 无内容（注册时需提供 content）", ""), nil
	}
	sk, err := a.skills.CheckLoadable(id, []byte(content))
	if err != nil {
		return failedWF("skill_not_loadable", err.Error(), "未批准或哈希已变化，需重新审批"), nil
	}
	objective := strIn(inputs, "objective", "prompt", "task", "text", "question")
	if objective == "" {
		objective = node.Goal
	}
	// A skill is an instruction pack: run it as a sub-agent task with
	// the approved content as context (hash-locked above).
	skillNode := node
	skillNode.Type = workflow.NodeLLM
	if skillNode.Role == "" {
		skillNode.Role = workflow.RoleOperator
	}
	inputs2 := map[string]any{}
	for k, v := range inputs {
		inputs2[k] = v
	}
	inputs2["objective"] = objective
	inputs2["_upstream"] = "Skill「" + sk.Manifest.Name + "」说明（已批准，哈希锁定）：\n" +
		truncateStr(content, 12000) + "\n\n输入：\n" + stringifyBinding(inputs)
	// Distinct idempotency so skill runs don't collide with llm nodes.
	skillNode.IdempotencyKey = "skill:" + id + ":" + strIn(inputs, "_workflow_id") + ":" + node.ID
	return h.llm(ctx, skillNode, inputs2)
}

func (h *handlers) mcp(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	a := h.app
	name := node.Preset
	if a.mcp == nil || !a.toggles.MCPEnabled(name) {
		return failedWF("mcp_disabled", "MCP "+name+" 未启用或未注册", "在 Skills-MCP 页批准并启用"), nil
	}
	toolName := strIn(inputs, "tool", "tool_name")
	if toolName == "" {
		toolsList, err := a.mcp.Tools(ctx, name)
		if err != nil {
			return failedWF("mcp_tools_failed", err.Error(), ""), nil
		}
		items := make([]any, 0, len(toolsList))
		for _, t := range toolsList {
			items = append(items, map[string]any{"name": t.Name, "description": t.Description, "untrusted": true})
		}
		return workflow.OKEnvelope(fmt.Sprintf("MCP %s 工具 %d 个（描述不可信）", name, len(items)),
			map[string]any{"tools": items, "untrusted": true}, nil), nil
	}
	args, _ := inputs["args"].(map[string]any)
	res, err := a.mcp.CallTool(ctx, name, toolName, args)
	if err != nil {
		return failedWF("mcp_call_failed", err.Error(), "未批准的 MCP 不可调用"), nil
	}
	status := workflow.StatusOK
	if res.IsError {
		status = workflow.StatusFailed
	}
	return &workflow.Envelope{Status: status,
		Summary:   fmt.Sprintf("MCP %s.%s 完成（结果不可信）", name, toolName),
		Artifacts: []string{},
		Data: map[string]any{"content": json.RawMessage(res.Content),
			"untrusted": true, "restarted": res.Restarted}}, nil
}

// ---- scheduler adapter ----

// nodeExecutor implements scheduler.Executor over the workflow
// handlers, applying the policy gate first (L2/L3 suspend for
// approval unless this attempt is the approved re-run; L4 forbidden).
type nodeExecutor struct {
	app *App
	log obs.Logger
}

func (e *nodeExecutor) Execute(ctx context.Context, wf *state.Workflow, n state.Node,
	upstream map[string]*state.Envelope) (*state.Envelope, error) {
	a := e.app
	start := time.Now()
	defer func() {
		if a.metrics != nil {
			a.metrics.Inc("node_execute_total", map[string]string{"type": string(n.Type)})
			a.metrics.Observe("node_execute_seconds", time.Since(start).Seconds(),
				map[string]string{"type": string(n.Type)})
		}
	}()
	if err := policy.ValidateNode(n); err != nil {
		return &state.Envelope{Status: state.EnvelopeFailed, Summary: err.Error(),
			Artifacts: []string{}, Data: map[string]any{},
			Error: &state.ErrInfo{Code: "invalid_node", Message: err.Error()}}, nil
	}
	resolvedInputs, unresolved := resolveBindingsChecked(n.Inputs, upstream)
	if len(unresolved) > 0 {
		msg := "输入绑定无法解析（上游节点未产出或字段不存在）：" + strings.Join(unresolved, ", ")
		return &state.Envelope{Status: state.EnvelopeFailed, Summary: msg,
			Artifacts: []string{}, Data: map[string]any{},
			Error: &state.ErrInfo{Code: "binding_unresolved", Message: msg}}, nil
	}
	policyNode := n
	policyNode.Inputs = resolvedInputs
	perms := policy.LoadPermissions(a.dataDir)
	// Upstream approval exempts ONLY the workspace-outside item
	// for paths listed on that card; delete/execute/write_script/
	// secret/sensitive/overwrite still gate on their own (P0-3).
	exemptPaths := ancestorApprovalPaths(wf, n, upstream)
	dec := policy.DecideWithOutsideExempt(policyNode, perms, a.workspace, exemptPaths)
	approved, _ := n.Config["approved"].(bool)
	if dec.Level >= policy.L4 && !dec.Allow {
		return &state.Envelope{Status: state.EnvelopeFailed,
			Summary:   "权限拒绝：" + dec.Reason,
			Artifacts: []string{}, Data: map[string]any{},
			Error: &state.ErrInfo{Code: "policy_denied", Message: dec.Reason}}, nil
	}
	if dec.NeedApproval && int(dec.Level) > a.cfg.Approval.AutoMaxLevel && !approved {
		if a.approvals != nil {
			files, commands, _, scope := approvalBlastRadius(n.Config, resolvedInputs)
			if outside := policy.OutsidePaths(policyNode, a.workspace); len(outside) > 0 {
				files = append(files, outside...)
				if scope == "" {
					scope = "workspace 外路径：" + strings.Join(outside, ", ")
				}
			}
			for _, m := range planEntries(resolvedInputs, n.Config) {
				files = append(files, m[0]+" → "+m[1])
			}
			if n.Type == state.NodeCustom {
				if def, err := customnode.FromSnapshot(n.Config["custom_definition"]); err == nil {
					scope = "自定义节点「" + def.Name + "」(" + def.Execution.Kind + ")"
					switch def.Execution.Kind {
					case customnode.KindCode:
						commands = []string{def.Execution.Language + " 代码：\n" + def.Execution.Code}
					case customnode.KindHTTP:
						commands = []string{firstNonEmpty(def.Execution.Method, "GET") + " " + def.Execution.URL}
					}
				}
			}
			if scope == "" {
				scope = "风险等级 " + dec.Level.String() + " · " + string(n.Type) + " 节点"
				if n.Preset != "" {
					scope += "（" + n.Preset + "）"
				}
			}
			if len(commands) == 0 && (n.Type == state.NodeTool || n.Type == state.NodeCode) && n.Preset != "" {
				commands = []string{n.Preset}
			}
			detail := dec.Reason + "\n" + approvalDetail(policyNode, resolvedInputs, a.workspace)
			contentHash := approvalContentHash(policyNode, resolvedInputs)
			a.createApprovalCard(approval.Request{
				ID: approvalID(wf.ID, n.ID), WorkflowID: wf.ID, NodeID: n.ID,
				Title:  firstNonEmpty(n.Goal, string(n.Type)+" 节点 "+n.ID),
				Detail: detail, Risk: dec.Level.String(), Reversible: dec.Level < policy.L3,
				Scope: scope, Files: files, Commands: commands, Hash: contentHash,
				ContentHash: contentHash,
				Role:        n.Role, Action: policy.ActionOf(policyNode), Path: firstNonEmpty(policy.NodePath(policyNode), firstOutside(policyNode, a.workspace)),
			})
		}
		a.notifyApproval(dec.Reason, wf.ID)
		return &state.Envelope{Status: state.EnvelopeNeedsApproval,
			Summary: "等待人工审批：" + dec.Reason, Artifacts: []string{},
			Data:     map[string]any{"level": dec.Level.String()},
			NextHint: "在审批中心批准或拒绝"}, nil
	}
	handler, ok := a.executor.Handlers[workflow.NodeType(n.Type)]
	if !ok {
		return &state.Envelope{Status: state.EnvelopeFailed,
			Summary: "无 handler 的节点类型：" + string(n.Type), Artifacts: []string{},
			Data: map[string]any{}, Error: &state.ErrInfo{Code: "no_handler", Message: string(n.Type)}}, nil
	}
	inputs := resolvedInputs
	inputs["_workflow_id"] = wf.ID
	if approved {
		inputs["_outside_approved"] = true
	}
	if len(exemptPaths) > 0 {
		inputs["_outside_approved_paths"] = exemptPaths
	}
	// Approval cards must show the concrete plan: surface upstream
	// moves so blast radius lists every file that will move.
	for _, env := range upstream {
		if env != nil && env.Data != nil {
			if moves, ok := env.Data["moves"]; ok {
				inputs["_plan_moves"] = moves
			}
		}
	}
	if inputs["_prompt_stack"] == nil {
		order := make([]string, 0, len(wf.Nodes))
		stacks := map[string][]string{}
		for _, wn := range wf.Nodes {
			order = append(order, wn.ID)
			if env := upstream[wn.ID]; env != nil && env.Data != nil {
				stacks[wn.ID] = promptStackIn(map[string]any{"_prompt_stack": env.Data["prompt_stack"]})
			}
		}
		if stack := collectPromptStack(order, stacks); len(stack) > 0 {
			inputs["_prompt_stack"] = stack
		}
	}
	if len(upstream) > 0 && inputs["_upstream"] == nil {
		var b strings.Builder
		for id, env := range upstream {
			if env == nil {
				continue
			}
			fmt.Fprintf(&b, "- %s [%s] %s\n", id, state.NormalizeEnvelopeStatus(env.Status), env.Summary)
		}
		inputs["_upstream"] = "上游节点结果：\n" + b.String()
	}
	wnode := workflow.Node{
		ID: n.ID, Type: workflow.NodeType(n.Type), Preset: n.Preset,
		Role: workflow.Role(n.Role), Goal: n.Goal, Inputs: inputs,
		Outputs: n.Outputs, Config: n.Config, Permissions: n.Permissions,
		SuccessCriteria: n.SuccessCriteria, TimeoutMs: n.TimeoutMs,
		IdempotencyKey: n.IdempotencyKey,
		SideEffect:     workflow.SideEffect(n.SideEffect), DependsOn: n.DependsOn,
	}
	env, err := handler(ctx, wnode, inputs)
	if err != nil {
		return nil, err
	}
	return toStateEnv(env), nil
}

func firstOutside(n state.Node, workspace string) string {
	if outside := policy.OutsidePaths(n, workspace); len(outside) > 0 {
		return outside[0]
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// truncateStr caps s at max runes (not bytes): byte slicing split
// multi-byte UTF-8 (e.g. Chinese prompt summaries) into U+FFFD
// replacement characters. Invalid byte sequences are dropped first so
// a partial rune at a byte-capped boundary cannot leak through either.
func truncateStr(s string, max int) string {
	if max < 0 {
		max = 0
	}
	s = strings.ToValidUTF8(s, "")
	if r := []rune(s); len(r) > max {
		return string(r[:max])
	}
	return s
}

var _ = provider.Settings{}
