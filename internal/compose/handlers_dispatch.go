package compose

// Dispatch node: one disposable sub-agent per execution, with a
// stable idempotency key per (workflow, node, round inputs) so an
// approval re-run reuses — and approves — the SAME waiting task
// instead of orphaning it and submitting a second one. Loop
// rounds differ by iteration/item in the key, so round N's
// sub-agent still cannot see round N-1's conversation; only what
// the objective template explicitly carries ({{_item}} /
// {{iteration}} / upstream inputs) crosses.
//
// Objective source, first non-empty wins: config.objective,
// inputs.objective/prompt/task/text/question, config.prompt, goal.
// {{key}} placeholders render from inputs (loop-injected _item /
// item / _iteration / iteration included), then config; unknown
// placeholders stay literal so a typo is visible, not silent.
// Role: node role > config.role > inputs.role > role-named preset >
// researcher. Context: only explicit config.context /
// inputs.context / upstream text / prompt stack — no memory
// injection, isolation is the point.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"lever/internal/policy"
	"lever/internal/state"
	"lever/internal/storage"
	"lever/internal/task"
	"lever/internal/workflow"
)

// dispatchTaskService is the slice of task.Service the node needs
// (fakeable in tests; *task.Service satisfies it).
type dispatchTaskService interface {
	Submit(req task.SubmitRequest) (*storage.Task, error)
	Wait(ctx context.Context, id string) (task.Envelope, *storage.Task, error)
	Approve(id string, approved bool, by string) error
	Cancel(id string) error
}

func (h *handlers) taskService() dispatchTaskService {
	if h.tasks != nil {
		return h.tasks
	}
	if h.app != nil && h.app.core != nil && h.app.core.Tasks != nil {
		return h.app.core.Tasks
	}
	return nil
}

var dispatchPlaceholder = regexp.MustCompile(`\{\{\s*([A-Za-z_][A-Za-z0-9_]*)\s*\}\}`)

func renderDispatchObjective(tpl string, node workflow.Node, inputs map[string]any) string {
	return dispatchPlaceholder.ReplaceAllStringFunc(tpl, func(m string) string {
		key := dispatchPlaceholder.FindStringSubmatch(m)[1]
		if v, ok := inputs[key]; ok && v != nil {
			return difyStringify(v)
		}
		if v, ok := node.Config[key]; ok && v != nil {
			return difyStringify(v)
		}
		if key == "input" {
			if up := strIn(inputs, "_upstream"); up != "" {
				return up
			}
		}
		return m // unknown placeholder: keep literal, fail visible
	})
}

func (h *handlers) dispatch(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	svc := h.taskService()
	if svc == nil {
		return failedWF("dispatch_unavailable",
			"任务服务未就绪（core.Tasks 为空），无法派发子 agent",
			"确认守护进程已完整启动；子 agent 执行体需要 dsh"), nil
	}
	rawObjective := firstNonEmpty(
		strIn(node.Config, "objective"),
		strIn(inputs, "objective", "prompt", "task", "text", "question"),
		strIn(node.Config, "prompt"),
		node.Goal)
	objective := strings.TrimSpace(renderDispatchObjective(rawObjective, node, inputs))
	if objective == "" {
		return failedWF("missing_objective",
			"dispatch 节点没有子任务目标（config.objective / inputs.objective / goal 均为空）",
			"在节点参数里写子任务目标，可用 {{_item}} / {{iteration}}"), nil
	}
	role := firstNonEmpty(string(node.Role),
		strIn(node.Config, "role"), strIn(inputs, "role"))
	if role == "" && policy.Roles[node.Preset] {
		role = node.Preset
	}
	if role == "" {
		role = "researcher"
	}
	if !task.ValidRole(role) {
		return failedWF("bad_role",
			"dispatch 角色 "+role+" 不是注册角色（researcher/analyst/coder/reviewer/planner/operator/writer）",
			""), nil
	}
	contextText := strings.TrimSpace(strings.Join([]string{
		renderPromptStack(promptStackIn(inputs)),
		strIn(node.Config, "context"),
		strIn(inputs, "context"),
		strIn(inputs, "_upstream"),
	}, "\n\n"))
	timeoutMs := node.TimeoutMs
	if timeoutMs <= 0 {
		timeoutMs = intIn(node.Config, "timeout_ms")
	}
	started := time.Now()
	title := firstNonEmpty(strIn(node.Config, "title"), node.Goal)
	if title == "" || strings.Contains(title, "{{") {
		title = objective // goal often carries the unrendered template
	}
	approved := boolIn(node.Config, "approved") || boolIn(inputs, "_approved")
	req := task.SubmitRequest{
		Role:           role,
		Title:          truncateStr(title, 120),
		Objective:      objective,
		Context:        contextText,
		ParentID:       firstNonEmpty(strIn(node.Config, "parent_id"), strIn(inputs, "_parent_task_id")),
		WorkflowID:     strIn(inputs, "_workflow_id"),
		TimeoutMs:      timeoutMs,
		IdempotencyKey: dispatchIdempotencyKey(node, inputs, role, objective, contextText),
	}
	// Workflow-internal origin: if this node/container was already
	// approved at the workflow gate, record that on the task so
	// it is not carded twice; otherwise the task service applies
	// permission-mode gating itself. The marker is a separate
	// method, not a request field, so API callers cannot forge it.
	var t *storage.Task
	var err error
	if internal, ok := svc.(interface {
		SubmitInternal(task.SubmitRequest, bool) (*storage.Task, error)
	}); ok {
		t, err = internal.SubmitInternal(req, approved)
	} else {
		t, err = svc.Submit(req)
	}
	if err != nil {
		return failedWF("dispatch_submit_failed", "派发子任务失败："+err.Error(), ""), nil
	}
	env, done, err := svc.Wait(ctx, t.ID)
	// Container/node approved after the sub-agent suspended: approve
	// the (same, idempotency-reused) task and keep waiting, same
	// contract as llmViaTask.
	if err == nil && env.Status == task.EnvelopeNeedsApproval && approved {
		if aerr := svc.Approve(t.ID, true, "workflow-approval"); aerr == nil {
			env, done, err = svc.Wait(ctx, t.ID)
		}
	}
	finished := time.Now()
	if err != nil {
		if ctx.Err() != nil {
			// Workflow cancelled/timed out: stop the sub-agent so it
			// does not keep holding the single model lease.
			_ = svc.Cancel(t.ID)
			return nil, ctx.Err()
		}
		return failedWF("dispatch_wait_failed", "等待子任务结果失败："+err.Error(), ""), nil
	}
	status := state.NormalizeEnvelopeStatus(env.Status)
	summary := strings.TrimSpace(env.Summary)
	if summary == "" {
		summary = status
	}
	output := env.Summary
	if env.Data != nil {
		if raw, ok := env.Data["raw"].(string); ok && raw != "" {
			output = raw
		}
	}
	data := map[string]any{
		"output":        output, // full text; summary field is capped below
		"envelope_data": env.Data,
		"task_id":       t.ID,
		"role":          role,
		"objective":     objective,
		"started_at":    started.Format(time.RFC3339Nano),
		"finished_at":   finished.Format(time.RFC3339Nano),
		"duration_ms":   finished.Sub(started).Milliseconds(),
	}
	if done != nil {
		data["task_status"] = done.Status
		if done.StartedAt != nil {
			data["task_started_at"] = done.StartedAt.Format(time.RFC3339Nano)
		}
		if done.FinishedAt != nil {
			data["task_finished_at"] = done.FinishedAt.Format(time.RFC3339Nano)
		}
		if done.UsageJSON != "" {
			data["usage"] = done.UsageJSON
		}
	}
	for _, k := range []string{"_item", "item", "_iteration", "iteration"} {
		if v, ok := inputs[k]; ok {
			data[k] = v
		}
	}
	// Propagate the sub-agent's own failure identity and texts:
	// flattening to dispatch_failed hid why it actually failed.
	if env.Data != nil {
		for _, k := range []string{"reasoning", "content", "error", "error_code"} {
			if v, ok := env.Data[k]; ok {
				data[k] = v
			}
		}
	}
	if status == state.EnvelopeFailed {
		if _, ok := data["error_code"]; !ok {
			if done != nil && done.ErrorCode != "" {
				data["error_code"] = done.ErrorCode
			} else {
				data["error_code"] = "dispatch_failed"
			}
		}
		if _, ok := data["error"]; !ok {
			data["error"] = summary
		}
	}
	out := &workflow.Envelope{
		Status:    status,
		Summary:   truncateStr(summary, workflow.MaxSummaryRunes),
		Artifacts: env.Artifacts,
		Data:      data,
		NextHint:  env.NextHint,
	}
	return out, nil
}

// dispatchIdempotencyKey is stable across approval re-runs of the
// same node execution and distinct across loop rounds: workflow +
// node + hash(role, objective, context, iteration, item). The
// iteration/item are hashed even when the objective template does
// not reference them, so count-loop rounds never collide.
func dispatchIdempotencyKey(node workflow.Node, inputs map[string]any, role, objective, contextText string) string {
	round := map[string]any{}
	for _, k := range []string{"_iteration", "iteration", "_item", "item"} {
		if v, ok := inputs[k]; ok {
			round[k] = v
		}
	}
	raw, _ := json.Marshal(struct {
		Role      string         `json:"role"`
		Objective string         `json:"objective"`
		Context   string         `json:"context"`
		Round     map[string]any `json:"round"`
	}{role, objective, contextText, round})
	sum := sha256.Sum256(raw)
	wfID := strIn(inputs, "_workflow_id")
	if wfID == "" {
		wfID = "direct"
	}
	return "dispatch:" + wfID + ":" + node.ID + ":" + hex.EncodeToString(sum[:])
}
