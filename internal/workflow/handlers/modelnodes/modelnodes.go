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
		return nodekit.FailedWF(errcode.TaskSubmitFailed, "Task service is not ready", ""), nil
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
		return nodekit.FailedWF(errcode.TaskSubmitFailed, "Dispatching the sub-task failed: "+err.Error(), ""), nil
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
		Body: env.Body, Findings: env.Findings, ChangedFiles: env.ChangedFiles,
		Tests: env.Tests, Unresolved: env.Unresolved, Errors: env.Errors,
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
	out.Summary = nodekit.TruncateStr(out.Summary, workflow.MaxSummaryRunes)
	// Display output is the readable body/summary; raw stays
	// in data.raw for the task centre.
	if _, ok := out.Data["output"]; !ok {
		if out.Body != "" {
			out.Data["output"] = out.Body
		} else {
			out.Data["output"] = out.Summary
		}
	}
	return out, nil
}

func (h *Handlers) llmViaProvider(ctx context.Context, node workflow.Node,
	role, objective, contextText string) (*workflow.Envelope, error) {
	a := h.deps
	cur := a.LLM.Settings()
	if cur.BaseURL == "" || cur.Model == "" {
		return nodekit.FailedWF(errcode.ModelNotConfigured,
			"dsh not found and the model API is not fully configured: fill in base_url/model_name on the settings page, or install dsh",
			"Saving on the settings page takes effect immediately"), nil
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
	resp, err := h.deps.ChatWithLeaseResponse(ctx, "workflow-"+node.ID, system, user, maxOut)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nodekit.FailedWF(errcode.ProviderError, "Model call failed: "+err.Error(), ""), nil
	}
	resp.Normalize()
	raw := resp.Content
	data := map[string]any{
		"raw_output": kernel.RedactSecrets(nodekit.TruncateStr(raw, 120000)),
	}
	if resp.Reasoning != "" {
		data["reasoning"] = resp.Reasoning
	}
	if len(resp.ToolCalls) > 0 {
		names := make([]any, 0, len(resp.ToolCalls))
		for _, tc := range resp.ToolCalls {
			names = append(names, tc.Name)
		}
		data["tool_calls"] = names
	}
	if resp.Metadata.Degraded {
		data["degraded"] = true
		data["degrade_note"] = resp.Metadata.DegradeNote
	}
	parsed, perr := nodekit.ParseModelEnvelope(raw)
	if perr != nil {
		// Phase 4 safe degradation: readable prose is a
		// partial node result (body preserved), not a hard
		// failure that throws the model's answer away; a
		// broken envelope yields its readable text the same
		// way. Only unrecoverable output fails, with the
		// raw kept in data.raw_output for the task centre.
		text := strings.TrimSpace(raw)
		if text == "" {
			if readable, ok := kernel.ExtractReadableText(raw); ok {
				text = readable
			}
		}
		if text == "" {
			out := nodekit.FailedWF(errcode.InvalidEnvelope,
				"Model output cannot be parsed as a result envelope and has no readable body (see the raw record in the task detail)",
				"Check the model and prompt, or run it as a sub-agent task instead")
			for k, v := range data {
				out.Data[k] = v
			}
			return out, nil
		}
		data["output"] = text
		data["content"] = text
		data["degraded"] = true
		return &workflow.Envelope{
			Status:  workflow.StatusPartial,
			Summary: nodekit.TruncateStr(nodekit.Summary(text), workflow.MaxSummaryRunes),
			Body:    text, Data: data,
			Unresolved: []string{"structured result fields missing (model returned no structured envelope; body kept verbatim)"},
			NextHint:   "The model did not reply in envelope format; check the model and prompt if structured fields are needed",
		}, nil
	}
	// Merge the envelope's data payload (bindings) under the
	// node's own keys; display output is body/summary.
	if parsed.Data != nil {
		for k, v := range parsed.Data {
			if _, exists := data[k]; !exists {
				data[k] = v
			}
		}
	}
	output := parsed.Body
	if output == "" {
		output = parsed.Summary
	}
	data["output"] = output
	data["content"] = output
	return &workflow.Envelope{
		Status:    kernel.NormalizeEnvelopeStatus(parsed.Status),
		Summary:   nodekit.TruncateStr(parsed.Summary, workflow.MaxSummaryRunes),
		Artifacts: parsed.Artifacts,
		Data:      data,
		NextHint:  parsed.NextHint,
		Body:      parsed.Body, Findings: parsed.Findings, ChangedFiles: parsed.ChangedFiles,
		Tests: parsed.Tests, Unresolved: parsed.Unresolved, Errors: parsed.Errors,
	}, nil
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
