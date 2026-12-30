// Package modelnodes holds the model node handlers (llm, skill-as-llm).
package modelnodes

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"lever/internal/infrastructure/errcode"
	"lever/internal/kernel"
	"lever/internal/workflow/handlers/nodekit"
	"lever/internal/workflow/workflow"
	"lever/prompt"
)

// Handlers is this category's node-handler set over the shared
// nodekit.Deps.
type Handlers struct {
	deps  *nodekit.Deps
	tasks nodekit.DispatchTaskService
}

// New builds the category handler set over deps.
func New(deps *nodekit.Deps) *Handlers { return &Handlers{deps: deps} }

func (h *Handlers) LLM(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	a := h.deps
	objective := nodekit.StrIn(inputs, "objective", "prompt", "task", "text", "question")
	if objective == "" {
		objective = node.Goal
	}
	if objective == "" {
		raw, _ := json.Marshal(inputs)
		objective = string(raw)
	}
	role := string(node.Role)
	if role == "" {
		if nodekit.IsRolePreset(node.Preset) {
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
	if raw, err := json.Marshal(nodekit.PublicInputs(inputs)); err == nil && string(raw) != "{}" {
		memCtx = "Node inputs (JSON):\n" + nodekit.TruncateStr(string(raw), 24000)
	}
	upstreamCtx := nodekit.StrIn(inputs, "_upstream")
	promptCtx := nodekit.RenderPromptStack(nodekit.PromptStackIn(inputs))
	contextText := strings.TrimSpace(strings.Join([]string{promptCtx, memCtx, upstreamCtx}, "\n\n"))

	if a.IsDSHAvailable() {
		return h.llmViaTask(ctx, node, inputs, role, objective, contextText)
	}
	return h.llmViaProvider(ctx, node, role, objective, contextText)
}

func (h *Handlers) llmViaTask(ctx context.Context, node workflow.Node, inputs map[string]any,
	role, objective, contextText string) (*workflow.Envelope, error) {
	svc := nodekit.TaskService(h.deps, h.tasks)
	if svc == nil {
		return nodekit.FailedWF(errcode.TaskSubmitFailed, "任务服务未就绪", ""), nil
	}
	wfID := nodekit.StrIn(inputs, "_workflow_id")
	idem := node.IdempotencyKey
	if idem == "" {
		idem = fmt.Sprintf("wf:%s:%s:%s", wfID, node.ID, workflow.InputHash(inputs))
	}
	req := nodekit.SubmitRequest{
		Role: role, Title: nodekit.FirstNonEmpty(node.Goal, objective),
		Objective: objective, Context: contextText,
		WorkflowID: wfID, IdempotencyKey: idem, TimeoutMs: node.TimeoutMs,
	}
	// Workflow-internal origin (same as dispatch): a node already
	// approved at the workflow gate must not be carded twice, and
	// readonly still rejects write roles inside SubmitInternal.
	var t *nodekit.TaskRecord
	var err error
	if internal, ok := svc.(interface {
		nodekit.InternalSubmitter
	}); ok {
		t, err = internal.SubmitInternal(req, nodekit.BoolIn(node.Config, "approved"))
	} else {
		t, err = svc.Submit(req)
	}
	if err != nil {
		return nodekit.FailedWF(errcode.TaskSubmitFailed, "派发子任务失败："+err.Error(), ""), nil
	}
	// Re-run after approval: the same idempotent task is waiting;
	// approving the node approves the task, then we wait for it.
	if t.Status == string(nodekit.StatusWaitingApproval) && nodekit.BoolIn(node.Config, "approved") {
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
		return nodekit.FailedWF(errcode.TaskWaitFailed, err.Error(), ""), nil
	}
	out := &workflow.Envelope{Status: kernel.NormalizeEnvelopeStatus(env.Status),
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
				if parsed, err := nodekit.ParseModelEnvelope(text); err == nil && parsed != nil {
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
	if out.Status == kernel.EnvelopeFailed {
		code, _ := out.Data["error_code"].(string)
		if code == "" {
			code = errcode.TaskFailed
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

func (h *Handlers) llmViaProvider(ctx context.Context, node workflow.Node,
	role, objective, contextText string) (*workflow.Envelope, error) {
	a := h.deps
	cur := a.LLM.Settings()
	if cur.BaseURL == "" || cur.Model == "" {
		return nodekit.FailedWF(errcode.ModelNotConfigured,
			"dsh 未找到且模型 API 未配置完整：请在设置页填 base_url/model_name，或安装 dsh",
			"设置页保存后立即生效"), nil
	}
	system := prompt.Render("node-llm.md", map[string]string{"role": role})
	user := objective
	if contextText != "" {
		user = contextText + "\n\nTask:\n" + objective
	}
	// No per-preset output cap: 0 (default) omits max_tokens so
	// reasoning + answer run until the work is done. A positive
	// max_output_tokens in settings is honoured as-is.
	maxOut := cur.MaxOutputTokens
	raw, err := h.deps.ChatWithLease(ctx, "workflow-"+node.ID, system, user, maxOut)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nodekit.FailedWF(errcode.ProviderError, "模型调用失败："+err.Error(), ""), nil
	}
	env, err := nodekit.ParseModelEnvelope(raw)
	if err != nil || env == nil {
		summary := strings.TrimSpace(raw)
		if r := []rune(summary); len(r) > 200 {
			summary = string(r[:200])
		}
		out := nodekit.FailedWF(errcode.ParseError, "模型输出无法解析为结果信封", "查看 data.raw_output 人工核对")
		out.Data["raw_output"] = nodekit.TruncateStr(raw, 8192)
		out.Data["content"] = nodekit.TruncateStr(raw, 60000)
		out.Data["output"] = nodekit.TruncateStr(raw, 60000)
		out.Data["summary_raw"] = summary
		return out, nil
	}
	out := nodekit.ToWorkflowEnv(env)
	if out.Data == nil {
		out.Data = map[string]any{}
	}
	if _, ok := out.Data["content"]; !ok {
		out.Data["content"] = nodekit.TruncateStr(raw, 60000)
	}
	if _, ok := out.Data["output"]; !ok {
		out.Data["output"] = nodekit.TruncateStr(raw, 60000)
	}
	return out, nil
}

func (h *Handlers) Skill(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	// The adapter does the load-check (enabled switch, content,
	// approved-hash lock) and resolves the instruction pack;
	// running it as a sub-agent task stays on the model path.
	res := h.deps.InvokeRegistry(ctx, nodekit.ToolRequest{
		Kind: nodekit.KindSkill, Operation: node.Preset,
		Inputs: inputs, Config: node.Config, Goal: node.Goal})
	if !res.OK() {
		return nodekit.ToolResultEnv(res), nil
	}
	id := node.Preset
	name, _ := res.Data["skill_name"].(string)
	content, _ := res.Data["skill_content"].(string)
	objective, _ := res.Data["objective"].(string)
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
	inputs2["_upstream"] = "Skill \"" + name + "\" instructions (approved, hash-locked):\n" +
		nodekit.TruncateStr(content, 12000) + "\n\nInputs:\n" + nodekit.StringifyBinding(inputs)
	// Distinct idempotency so skill runs don't collide with llm nodes.
	skillNode.IdempotencyKey = "skill:" + id + ":" + nodekit.StrIn(inputs, "_workflow_id") + ":" + node.ID
	return h.LLM(ctx, skillNode, inputs2)
}

// Register returns this category's handler table entries.
func (h *Handlers) Register() map[workflow.NodeType]workflow.NodeHandler {
	return map[workflow.NodeType]workflow.NodeHandler{
		workflow.NodeLLM:   h.LLM,
		workflow.NodeSkill: h.Skill,
	}
}
