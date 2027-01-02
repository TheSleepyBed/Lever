// Package dispatchnodes holds the dispatch node handler (one disposable sub-agent per execution).
package dispatchnodes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"lever/internal/infrastructure/errcode"
	"lever/internal/kernel"
	"lever/internal/workflow/handlers/nodekit"
	"lever/internal/workflow/workflow"
)

// Handlers is this category's node-handler set over the shared
// nodekit.Deps.
type Handlers struct {
	deps  *nodekit.Deps
	tasks nodekit.DispatchTaskService
}

// New builds the category handler set over deps.
func New(deps *nodekit.Deps) *Handlers { return &Handlers{deps: deps} }

var dispatchPlaceholder = regexp.MustCompile(`\{\{\s*([A-Za-z_][A-Za-z0-9_]*)\s*\}\}`)

func renderDispatchObjective(tpl string, node workflow.Node, inputs map[string]any) string {
	return dispatchPlaceholder.ReplaceAllStringFunc(tpl, func(m string) string {
		key := dispatchPlaceholder.FindStringSubmatch(m)[1]
		if v, ok := inputs[key]; ok && v != nil {
			return nodekit.Stringify(v)
		}
		if v, ok := node.Config[key]; ok && v != nil {
			return nodekit.Stringify(v)
		}
		if key == "input" {
			if up := nodekit.StrIn(inputs, "_upstream"); up != "" {
				return up
			}
		}
		return m // unknown placeholder: keep literal, fail visible
	})
}

func (h *Handlers) Dispatch(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	svc := nodekit.TaskService(h.deps, h.tasks)
	if svc == nil {
		return nodekit.FailedWF(errcode.DispatchUnavailable,
			"Task service is not ready (core.Tasks is empty); cannot dispatch a sub-agent",
			"Confirm the daemon fully started; the sub-agent executor needs dsh"), nil
	}
	rawObjective := nodekit.FirstNonEmpty(
		nodekit.StrIn(node.Config, "objective"),
		nodekit.StrIn(inputs, "objective", "prompt", "task", "text", "question"),
		nodekit.StrIn(node.Config, "prompt"),
		node.Goal)
	objective := strings.TrimSpace(renderDispatchObjective(rawObjective, node, inputs))
	if objective == "" {
		return nodekit.FailedWF(errcode.MissingObjective,
			"Dispatch node has no sub-task objective (config.objective / inputs.objective / goal are all empty)",
			"Write the sub-task objective in the node parameters; {{_item}} / {{iteration}} are available"), nil
	}
	role := nodekit.FirstNonEmpty(string(node.Role),
		nodekit.StrIn(node.Config, "role"), nodekit.StrIn(inputs, "role"))
	if role == "" && nodekit.IsRolePreset(node.Preset) {
		role = node.Preset
	}
	if role == "" {
		role = "researcher"
	}
	if !nodekit.ValidRole(role) {
		return nodekit.FailedWF(errcode.BadRole,
			"Dispatch role "+role+" is not a registered role (researcher/analyst/coder/reviewer/planner/operator/writer)",
			""), nil
	}
	contextText := strings.TrimSpace(strings.Join([]string{
		nodekit.RenderPromptStack(nodekit.PromptStackIn(inputs)),
		nodekit.StrIn(node.Config, "context"),
		nodekit.StrIn(inputs, "context"),
		nodekit.StrIn(inputs, "_upstream"),
	}, "\n\n"))
	timeoutMs := node.TimeoutMs
	if timeoutMs <= 0 {
		timeoutMs = nodekit.IntIn(node.Config, "timeout_ms")
	}
	started := time.Now()
	title := nodekit.FirstNonEmpty(nodekit.StrIn(node.Config, "title"), node.Goal)
	if title == "" || strings.Contains(title, "{{") {
		title = objective // goal often carries the unrendered template
	}
	approved := nodekit.BoolIn(node.Config, "approved") || nodekit.BoolIn(inputs, "_approved")
	req := nodekit.SubmitRequest{
		Role:           role,
		Title:          nodekit.TruncateStr(title, 120),
		Objective:      objective,
		Context:        contextText,
		ParentID:       nodekit.FirstNonEmpty(nodekit.StrIn(node.Config, "parent_id"), nodekit.StrIn(inputs, "_parent_task_id")),
		WorkflowID:     nodekit.StrIn(inputs, "_workflow_id"),
		TimeoutMs:      timeoutMs,
		IdempotencyKey: dispatchIdempotencyKey(node, inputs, role, objective, contextText),
	}
	// Workflow-internal origin: if this node/container was already
	// approved at the workflow gate, record that on the task so
	// it is not carded twice; otherwise the task service applies
	// permission-mode gating itself. The marker is a separate
	// method, not a request field, so API callers cannot forge it.
	var t *nodekit.TaskRecord
	var err error
	if internal, ok := svc.(interface {
		nodekit.InternalSubmitter
	}); ok {
		t, err = internal.SubmitInternal(req, approved)
	} else {
		t, err = svc.Submit(req)
	}
	if err != nil {
		return nodekit.FailedWF(errcode.DispatchSubmitFailed, "Dispatching the sub-task failed: "+err.Error(), ""), nil
	}
	env, done, err := svc.Wait(ctx, t.ID)
	// Container/node approved after the sub-agent suspended: approve
	// the (same, idempotency-reused) task and keep waiting, same
	// contract as llmViaTask.
	if err == nil && env.Status == nodekit.EnvelopeNeedsApproval && approved {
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
		return nodekit.FailedWF(errcode.DispatchWaitFailed, "Waiting for the sub-task result failed: "+err.Error(), ""), nil
	}
	status := kernel.NormalizeEnvelopeStatus(env.Status)
	summary := strings.TrimSpace(env.Summary)
	if summary == "" {
		summary = status
	}
	// Phase 4: output is the readable body/summary; the raw
	// envelope JSON stays in envelope_data.raw for detail.
	output := env.Body
	if output == "" {
		output = env.Summary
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
	if status == kernel.EnvelopeFailed {
		if _, ok := data["error_code"]; !ok {
			if done != nil && done.ErrorCode != "" {
				data["error_code"] = done.ErrorCode
			} else {
				data["error_code"] = errcode.DispatchFailed
			}
		}
		if _, ok := data["error"]; !ok {
			data["error"] = summary
		}
	}
	out := &workflow.Envelope{
		Status:    status,
		Summary:   nodekit.TruncateStr(summary, workflow.MaxSummaryRunes),
		Artifacts: env.Artifacts,
		Data:      data,
		NextHint:  env.NextHint,
		Body:      env.Body, Findings: env.Findings, ChangedFiles: env.ChangedFiles,
		Tests: env.Tests, Unresolved: env.Unresolved, Errors: env.Errors,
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
	wfID := nodekit.StrIn(inputs, "_workflow_id")
	if wfID == "" {
		wfID = "direct"
	}
	return "dispatch:" + wfID + ":" + node.ID + ":" + hex.EncodeToString(sum[:])
}

// Register returns this category's handler table entries.
func (h *Handlers) Register() map[workflow.NodeType]workflow.NodeHandler {
	return map[workflow.NodeType]workflow.NodeHandler{
		workflow.NodeDispatch: h.Dispatch,
	}
}

// NewWithTasks builds the dispatch handler set with an explicit
// task-service override (tests inject a real task.Service).
func NewWithTasks(deps *nodekit.Deps, tasks nodekit.DispatchTaskService) *Handlers {
	return &Handlers{deps: deps, tasks: tasks}
}
