package tasks

// Task-center DTOs (v0.21): GET /api/tasks merges dispatch tasks
// (kind=task) and submitted workflows (kind=workflow) into one
// list. Every item carries the same field set so the UI never has
// to guess: kind, workflow_id, progress (0-100), progress_label,
// error, error_code, output, content, reasoning, started_at,
// finished_at, duration_ms, tokens_used. Times/durations/tokens
// are real recorded values; tokens_used is 0 only when the
// executor reported no usage, duration_ms is 0 only before start.
// The DTO shaping moved here from internal/api with the tasks
// domain (migration M7); the wire shape is unchanged.

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"lever/internal/agent/conversation"
	"lever/internal/infrastructure/errcode"
	"lever/internal/infrastructure/storage"
	"lever/internal/kernel"
	"lever/internal/task/task"
	"lever/internal/workflow/workflow"
)

func TaskDTO(t *storage.Task, queuePos int) map[string]any {
	if t == nil {
		return nil
	}
	dto := map[string]any{
		"id": t.ID, "title": t.Title, "objective": t.Objective, "role": t.Role,
		"status": t.Status, "workflow_id": t.WorkflowID, "parent_id": t.ParentID,
		"conversation_id": t.ConversationID,
		"queue":           queuePos, "error_code": t.ErrorCode,
		"created_at": t.CreatedAt.Format(time.RFC3339),
		"updated_at": t.UpdatedAt.Format(time.RFC3339),
	}
	if t.Title == "" {
		dto["title"] = truncateRunes(t.Objective, 60)
	}
	elapsed := "—"
	if t.StartedAt != nil {
		end := time.Now()
		if t.FinishedAt != nil {
			end = *t.FinishedAt
		}
		elapsed = end.Sub(*t.StartedAt).Round(time.Second).String()
	}
	dto["elapsed"] = elapsed
	dto["tokens"] = usageTokens(t.UsageJSON)
	action := map[string]string{
		"queued": "排队中（串行，一次只跑一个）", "planning": "规划中",
		"running": "子 agent 执行中", "waiting_approval": "等你批准（不占模型租约）",
		"completed": "已完成", "failed": "失败（见结果信封）",
		"cancelled": "已取消", "unknown": "结果待确认，需人工核对",
	}[t.Status]
	if t.ResultJSON != "" {
		var env task.Envelope
		if err := json.Unmarshal([]byte(t.ResultJSON), &env); err == nil {
			env = env.Normalize()
			dto["result"] = env
			if env.Summary != "" {
				action = env.Summary
			}
		}
	}
	dto["action"] = action
	enrichTaskDTO(dto, t, queuePos)
	return dto
}

func usageTokens(usageJSON string) string {
	if usageJSON == "" {
		return "—"
	}
	var u map[string]any
	if err := json.Unmarshal([]byte(usageJSON), &u); err != nil {
		return "—"
	}
	for _, k := range []string{"total_tokens", "totalTokens", "tokens"} {
		if v, ok := u[k].(float64); ok {
			return strconv.Itoa(int(v))
		}
	}
	return "—"
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// usageTokensUsed parses a usage JSON blob into a token count:
// total_tokens when present, else input+output. 0 = not reported.
func usageTokensUsed(usageJSON string) int64 {
	if strings.TrimSpace(usageJSON) == "" {
		return 0
	}
	var u map[string]any
	if err := json.Unmarshal([]byte(usageJSON), &u); err != nil {
		return 0
	}
	return tokensFromMap(u)
}

func tokensFromMap(u map[string]any) int64 {
	get := func(keys ...string) int64 {
		for _, k := range keys {
			switch v := u[k].(type) {
			case float64:
				return int64(v)
			case int64:
				return v
			case int:
				return int64(v)
			case json.Number:
				n, _ := v.Int64()
				return n
			}
		}
		return 0
	}
	if total := get("total_tokens", "totalTokens", "tokens", "used"); total > 0 {
		return total
	}
	return get("input_tokens", "inputTokens", "prompt_tokens", "promptTokens") +
		get("output_tokens", "outputTokens", "completion_tokens", "completionTokens")
}

// tokensFromData extracts usage from an envelope Data map, where
// usage rides as a JSON string (task nodes) or a nested map.
func tokensFromData(data map[string]any) int64 {
	if data == nil {
		return 0
	}
	switch u := data["usage"].(type) {
	case string:
		return usageTokensUsed(u)
	case map[string]any:
		return tokensFromMap(u)
	}
	if v, ok := data["tokens_used"].(float64); ok {
		return int64(v)
	}
	return 0
}

func dataString(data map[string]any, keys ...string) string {
	if data == nil {
		return ""
	}
	for _, k := range keys {
		if v, ok := data[k].(string); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// readableResultText is the only text a content/output field
// may carry (Phase 4): the structured body, else the
// summary, else a legacy plain-text data.content — never a
// raw JSON envelope/object. Legacy raw envelopes are parsed
// back into their body/summary.
func readableResultText(r kernel.StructuredResult, data map[string]any) string {
	if r.Body != "" {
		return r.Body
	}
	// Plain-text node/task output in Data is legitimate
	// display text (template/code nodes); only JSON-shaped
	// values are withheld below.
	for _, key := range []string{"content", "output", "raw"} {
		text := dataString(data, key)
		if text == "" {
			continue
		}
		if parsed, ok := kernel.LooksLikeResultEnvelope(text); ok {
			if parsed.Body != "" {
				return parsed.Body
			}
			return parsed.Summary
		}
		if strings.HasPrefix(strings.TrimSpace(text), "{") ||
			strings.HasPrefix(strings.TrimSpace(text), "[") {
			continue // internal JSON object: not display text
		}
		return kernel.RedactSecrets(text)
	}
	return r.Summary
}

// structuredDTOFields renders the Phase 4 structured result
// for the task centre detail (chat only ever shows the
// natural-language report/body).
func structuredDTOFields(dto map[string]any, r kernel.StructuredResult) {
	dto["result_status"] = r.Status
	dto["body"] = r.Body
	dto["findings"] = orEmptyList(r.Findings)
	dto["changed_files"] = orEmptyList(r.ChangedFiles)
	dto["tests"] = orEmptyList(r.Tests)
	dto["unresolved"] = orEmptyList(r.Unresolved)
	dto["errors"] = orEmptyList(r.Errors)
	dto["artifacts"] = orEmptyList(r.Artifacts)
}

func orEmptyList(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func rfc3339OrEmpty(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339)
}

// durationMs is the real elapsed time: finished-started for
// terminal items, now-started while running, 0 before start.
func durationMs(started, finished *time.Time) int64 {
	if started == nil || started.IsZero() {
		return 0
	}
	end := time.Now()
	if finished != nil && !finished.IsZero() {
		end = *finished
	}
	if d := end.Sub(*started).Milliseconds(); d > 0 {
		return d
	}
	return 0
}

// taskProgress maps a dispatch-task status to (0-100, label).
func taskProgress(t *storage.Task, queuePos int) (int, string) {
	switch t.Status {
	case string(task.StatusQueued):
		if queuePos > 0 {
			return 0, fmt.Sprintf("排队中（第 %d 位，串行一次只跑一个）", queuePos)
		}
		return 0, "排队中（等待派发）"
	case string(task.StatusPlanning):
		return 10, "规划中 / 等待模型租约"
	case string(task.StatusRunning):
		return 50, "子 agent 执行中"
	case string(task.StatusWaitingApproval):
		return 50, "等待审批（不占模型租约）"
	case string(task.StatusCompleted):
		return 100, "已完成"
	case string(task.StatusFailed):
		return 100, "失败"
	case string(task.StatusCancelled):
		return 100, "已取消"
	case string(task.StatusUnknown):
		return 50, "结果待确认，需人工核对"
	default:
		return 0, t.Status
	}
}

// enrichTaskDTO adds the v0.21 task-center fields to a task DTO.
func enrichTaskDTO(dto map[string]any, t *storage.Task, queuePos int) {
	progress, label := taskProgress(t, queuePos)
	var env task.Envelope
	hasEnv := false
	if t.ResultJSON != "" {
		if err := json.Unmarshal([]byte(t.ResultJSON), &env); err == nil {
			hasEnv = true
			env = env.Normalize()
		}
	}
	result := recoverLegacyResult(env)
	content := readableResultText(result, env.Data)
	output := content
	reasoning := kernel.RedactSecrets(dataString(env.Data, "reasoning", "thinking"))
	errorCode := t.ErrorCode
	if errorCode == "" {
		errorCode = dataString(env.Data, "error_code")
	}
	errText := ""
	switch t.Status {
	case string(task.StatusFailed), string(task.StatusCancelled), string(task.StatusUnknown):
		if errorCode == "" {
			errorCode = map[string]string{
				string(task.StatusFailed):    "task_failed",
				string(task.StatusCancelled): "cancelled",
				string(task.StatusUnknown):   "interrupted",
			}[t.Status]
		}
		errText = kernel.RedactSecrets(dataString(env.Data, "error"))
		if errText == "" && hasEnv {
			errText = env.Summary
		}
		if errText == "" {
			errText = "任务" + label + "（" + errorCode + "）"
		}
	}
	summary := ""
	if hasEnv {
		summary = env.Summary
	}
	dto["kind"] = "task"
	dto["progress"] = progress
	dto["progress_label"] = label
	// DTO boundary redaction (legacy persisted envelopes may
	// predate write-side normalization): user-visible
	// summary/content/error fields never carry query tokens
	// or labelled credentials.
	errText = kernel.RedactSecrets(errText)
	dto["error"] = errText
	dto["error_code"] = errorCode
	dto["error_message"] = errText
	dto["next_hint"] = kernel.RedactSecrets(env.NextHint)
	dto["output"] = kernel.RedactSecrets(output)
	dto["content"] = kernel.RedactSecrets(content)
	dto["reasoning"] = reasoning
	dto["summary"] = kernel.RedactSecrets(summary)
	dto["started_at"] = rfc3339OrEmpty(t.StartedAt)
	dto["finished_at"] = rfc3339OrEmpty(t.FinishedAt)
	dto["duration_ms"] = durationMs(t.StartedAt, t.FinishedAt)
	dto["tokens_used"] = usageTokensUsed(t.UsageJSON)
	structuredDTOFields(dto, result)
	// Main-agent review outcome + natural-language report
	// (objective-level audit here; the conversation sync
	// reviews against the confirmed acceptance criteria).
	if hasEnv {
		review := conversation.ReviewResult(conversation.ReviewInput{
			Objective: t.Objective, TaskStatus: t.Status,
			ErrorCode: errorCode, Result: result,
		})
		dto["outcome"] = review.Outcome
		dto["report"] = review.Report
		if review.Outcome == conversation.OutcomePartial &&
			t.Status == string(task.StatusCompleted) {
			dto["progress_label"] = "部分完成"
		}
	}
}

// workflowTaskStatus maps workflow status onto the task-center
// status vocabulary (raw value stays in workflow_status).
func workflowTaskStatus(s kernel.WorkflowStatus) string {
	switch s {
	case kernel.WorkflowStatusDraft, kernel.WorkflowStatusReady:
		return "queued"
	case kernel.WorkflowStatusRunning:
		return "running"
	case kernel.WorkflowStatusAwaitingApproval, kernel.WorkflowStatusPaused:
		return "waiting_approval"
	case kernel.WorkflowStatusCompleted:
		return "completed"
	case kernel.WorkflowStatusFailed:
		return "failed"
	case kernel.WorkflowStatusCancelled:
		return "cancelled"
	default:
		return string(s)
	}
}

// workflowTaskDTO renders one workflow as a task-center item,
// deriving progress/output/error/times/tokens from its node runs.
func WorkflowTaskDTO(wf *workflow.WorkflowRun, runs []*workflow.NodeRun) map[string]any {
	latest := map[string]*workflow.NodeRun{}
	var started, finished *time.Time
	var tokens int64
	for _, run := range runs { // chronological: last per node wins
		latest[run.NodeID] = run
		if run.StartedAt != nil && (started == nil || run.StartedAt.Before(*started)) {
			t := *run.StartedAt
			started = &t
		}
		if run.FinishedAt != nil && (finished == nil || run.FinishedAt.After(*finished)) {
			t := *run.FinishedAt
			finished = &t
		}
		if run.Output != nil {
			tokens += tokensFromData(run.Output.Data)
		}
	}
	total := len(wf.Nodes)
	done, failed := 0, 0
	currentNode := ""
	var lastOK, firstFailed *workflow.NodeRun
	// Walk in declared node order for stable output/error picks.
	for _, n := range wf.Nodes {
		run := latest[n.ID]
		if run == nil {
			continue
		}
		switch run.Status {
		case kernel.NodeStatusSucceeded, kernel.NodeStatusSkipped:
			done++
			if run.Status == kernel.NodeStatusSucceeded {
				lastOK = run
			}
		case kernel.NodeStatusFailed, kernel.NodeStatusCancelled:
			done++
			failed++
			if firstFailed == nil {
				firstFailed = run
			}
		case kernel.NodeStatusRunning, kernel.NodeStatusAwaitingApproval, kernel.NodeStatusUnknown:
			if currentNode == "" {
				currentNode = n.ID
			}
		}
	}
	status := workflowTaskStatus(wf.Status)
	terminal := status == "completed" || status == "failed" || status == "cancelled"
	progress := 0
	if total > 0 {
		progress = done * 100 / total
	}
	if status == "completed" {
		progress = 100
	}
	if terminal && finished == nil {
		t := wf.UpdatedAt
		finished = &t
	}
	if !terminal {
		finished = nil
	}
	label := ""
	switch status {
	case "queued":
		label = fmt.Sprintf("排队中（%d 个节点待执行）", total)
	case "running":
		label = fmt.Sprintf("%d/%d 节点完成", done, total)
		if currentNode != "" {
			label += " · 正在运行 " + currentNode
		}
	case "waiting_approval":
		label = fmt.Sprintf("%d/%d 节点完成 · 等待审批/确认", done, total)
		if currentNode != "" {
			label += "（" + currentNode + "）"
		}
	case "completed":
		label = fmt.Sprintf("已完成（%d/%d 节点）", done, total)
	case "failed":
		label = fmt.Sprintf("失败（%d/%d 节点完成，%d 个失败）", done, total, failed)
	case "cancelled":
		label = "已取消"
	default:
		label = status
	}
	output, content, reasoning, summary := "", "", "", ""
	var wfResult kernel.StructuredResult
	partialNode := false
	for _, run := range latest {
		if run.Output != nil &&
			kernel.NormalizeEnvelopeStatus(run.Output.Status) == kernel.EnvelopePartial {
			partialNode = true
		}
	}
	if lastOK != nil && lastOK.Output != nil {
		summary = lastOK.Output.Summary
		wfResult = lastOK.Output.Structured()
		content = readableResultText(wfResult, lastOK.Output.Data)
		output = content
		reasoning = kernel.RedactSecrets(dataString(lastOK.Output.Data, "reasoning", "thinking"))
	}
	errText, errorCode, nextHint := "", "", ""
	if firstFailed != nil {
		errorCode = firstFailed.ErrorCode
		if firstFailed.Output != nil {
			nextHint = firstFailed.Output.NextHint
			if firstFailed.Output.Error != nil {
				if errorCode == "" {
					errorCode = firstFailed.Output.Error.Code
				}
				errText = firstFailed.Output.Error.Message
			}
			if errText == "" {
				errText = dataString(firstFailed.Output.Data, "error")
			}
			if errText == "" {
				errText = firstFailed.Output.Summary
			}
			if reasoning == "" {
				reasoning = kernel.RedactSecrets(dataString(firstFailed.Output.Data, "reasoning", "thinking"))
			}
		}
		if errText == "" {
			errText = fmt.Sprintf("节点 %s 失败", firstFailed.NodeID)
		}
		if errorCode == "" {
			errorCode = errcode.NodeFailed
		}
		errText = fmt.Sprintf("节点 %s：%s", firstFailed.NodeID, errText)
	}
	if status == "failed" && errText == "" {
		errorCode = errcode.WorkflowFailed
		errText = "工作流失败（无节点失败记录，见工作流事件）"
	}
	if status == "cancelled" && errorCode == "" {
		errorCode = errcode.Cancelled
		errText = "工作流已取消"
	}
	title := wf.Title
	if title == "" {
		title = "未命名工作流"
	}
	// DTO boundary redaction, as in the task DTO above.
	summary = kernel.RedactSecrets(summary)
	errText = kernel.RedactSecrets(errText)
	nextHint = kernel.RedactSecrets(nextHint)
	output = kernel.RedactSecrets(output)
	content = kernel.RedactSecrets(content)
	dto := map[string]any{
		"id": wf.ID, "kind": "workflow", "workflow_id": wf.ID,
		"title": title, "objective": title, "role": "",
		"status": status, "workflow_status": string(wf.Status),
		"template": wf.Template, "parent_id": "", "queue": 0,
		"progress": progress, "progress_label": label,
		"action": label, "summary": summary,
		"error": errText, "error_code": errorCode, "error_message": errText,
		"next_hint": nextHint,
		"output":    output, "content": content, "reasoning": reasoning,
		"node_count": total, "nodes_done": done, "nodes_failed": failed,
		"current_node": currentNode,
		"created_at":   wf.CreatedAt.Format(time.RFC3339),
		"updated_at":   wf.UpdatedAt.Format(time.RFC3339),
		"started_at":   rfc3339OrEmpty(started),
		"finished_at":  rfc3339OrEmpty(finished),
		"duration_ms":  durationMs(started, finished),
		"tokens_used":  tokens,
		"tokens":       fmt.Sprint(tokens),
		"elapsed":      elapsedString(started, finished),
	}
	structuredDTOFields(dto, wfResult)
	dto["outcome"] = map[string]string{
		"completed": conversation.OutcomeSuccess, "failed": conversation.OutcomeFailed,
		"cancelled": conversation.OutcomeCancelled,
	}[status]
	if partialNode && status == "completed" {
		dto["outcome"] = conversation.OutcomePartial
		dto["progress_label"] = label + " · 部分完成"
	}
	return dto
}

func elapsedString(started, finished *time.Time) string {
	if started == nil {
		return "—"
	}
	end := time.Now()
	if finished != nil {
		end = *finished
	}
	return end.Sub(*started).Round(time.Second).String()
}

// sortTaskCenterItems orders merged items newest-created first
// (RFC3339 strings sort lexicographically), id as tiebreak.
func sortTaskCenterItems(items []map[string]any) {
	sort.SliceStable(items, func(i, j int) bool {
		ci, _ := items[i]["created_at"].(string)
		cj, _ := items[j]["created_at"].(string)
		if ci != cj {
			return ci > cj
		}
		ii, _ := items[i]["id"].(string)
		ij, _ := items[j]["id"].(string)
		return ii > ij
	})
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func WorkflowDTO(wf *workflow.WorkflowRun) map[string]any {
	return WorkflowDTOWithRuns(wf, nil)
}

func WorkflowDTOWithRuns(wf *workflow.WorkflowRun, runs []*workflow.NodeRun) map[string]any {
	if wf == nil {
		return nil
	}
	runStatus := map[string]string{}
	latestRun := map[string]*workflow.NodeRun{}
	for _, run := range runs { // NodeRuns is chronological: last wins
		runStatus[run.NodeID] = string(run.Status)
		latestRun[run.NodeID] = run
	}
	nodes := make([]any, 0, len(wf.Nodes))
	edges := make([]any, 0)
	for _, n := range wf.Nodes {
		name, _ := n.Config["name"].(string)
		if name == "" {
			name = n.Goal
		}
		if name == "" {
			name = n.ID
		}
		objective := n.Goal
		if objective == "" {
			objective, _ = n.Inputs["objective"].(string)
		}
		if objective == "" {
			objective, _ = n.Inputs["prompt"].(string)
		}
		x, _ := n.Config["x"].(float64)
		y, _ := n.Config["y"].(float64)
		nodeDTO := map[string]any{
			"id": n.ID, "type": string(n.Type), "preset": n.Preset,
			"role": n.Role, "goal": n.Goal, "name": name, "objective": objective,
			"x": x, "y": y, "status": firstNonEmptyStr(runStatus[n.ID], "queued"),
			"inputs": n.Inputs, "outputs": n.Outputs, "config": n.Config,
			"permissions": n.Permissions, "success_criteria": n.SuccessCriteria,
			"timeout_ms": n.TimeoutMs, "side_effect": string(n.SideEffect),
			"depends_on": n.DependsOn, "idempotency_key": n.IdempotencyKey,
		}
		// exposed: missing in config means true; explicit false hides.
		exposed := true
		if v, ok := n.Config["exposed"].(bool); ok {
			exposed = v
		}
		nodeDTO["exposed"] = exposed
		// Failure identity on every node DTO (empty when healthy)
		// so the canvas/detail never has to dig into runs.
		nodeDTO["error_code"] = ""
		nodeDTO["error_message"] = ""
		nodeDTO["next_hint"] = ""
		if run := latestRun[n.ID]; run != nil && run.Output != nil {
			nodeDTO["next_hint"] = run.Output.NextHint
			if run.Output.Error != nil {
				nodeDTO["error_code"] = run.Output.Error.Code
				nodeDTO["error_message"] = kernel.RedactSecrets(run.Output.Error.Message)
			}
			if nodeDTO["error_code"] == "" {
				nodeDTO["error_code"] = dataString(run.Output.Data, "error_code")
			}
			if nodeDTO["error_message"] == "" {
				nodeDTO["error_message"] = kernel.RedactSecrets(dataString(run.Output.Data, "error"))
			}
			if nodeDTO["error_message"] == "" &&
				(run.Status == kernel.NodeStatusFailed || run.Status == kernel.NodeStatusUnknown) {
				nodeDTO["error_message"] = kernel.RedactSecrets(run.Output.Summary)
			}
			nodeDTO["reasoning"] = kernel.RedactSecrets(dataString(run.Output.Data, "reasoning", "thinking"))
			nodeContent := readableResultText(run.Output.Structured(), run.Output.Data)
			nodeDTO["content"] = nodeContent
			nodeDTO["output"] = nodeContent
			nodeDTO["body"] = run.Output.Body
			nodeDTO["result_status"] = kernel.NormalizeEnvelopeStatus(run.Output.Status)
		}
		if run := latestRun[n.ID]; run != nil && nodeDTO["error_code"] == "" && run.ErrorCode != "" {
			nodeDTO["error_code"] = run.ErrorCode
		}
		// Run timing for the canvas params panel (elapsed is shown
		// there only, never inside the node card).
		if run := latestRun[n.ID]; run != nil {
			if run.StartedAt != nil {
				nodeDTO["started_at"] = run.StartedAt.Format(time.RFC3339)
			}
			if run.FinishedAt != nil {
				nodeDTO["finished_at"] = run.FinishedAt.Format(time.RFC3339)
			}
			if run.StartedAt != nil && run.FinishedAt != nil {
				nodeDTO["duration_ms"] = run.FinishedAt.Sub(*run.StartedAt).Milliseconds()
			}
		}
		nodes = append(nodes, nodeDTO)
		for _, dep := range n.DependsOn {
			edges = append(edges, map[string]any{"from": dep, "to": n.ID, "kind": "envelope"})
		}
	}
	// Task-center fields ride along so canvas and task list agree.
	agg := WorkflowTaskDTO(wf, runs)
	return map[string]any{
		"id": wf.ID, "title": wf.Title, "name": wf.Title, "template": wf.Template,
		"status": string(wf.Status), "kind": "workflow", "workflow_id": wf.ID,
		"progress": agg["progress"], "progress_label": agg["progress_label"],
		"error": agg["error"], "error_code": agg["error_code"],
		"error_message": agg["error_message"], "next_hint": agg["next_hint"],
		"output": agg["output"], "content": agg["content"],
		"reasoning": agg["reasoning"], "summary": agg["summary"],
		"started_at": agg["started_at"], "finished_at": agg["finished_at"],
		"duration_ms": agg["duration_ms"], "tokens_used": agg["tokens_used"],
		"node_count": agg["node_count"], "nodes_done": agg["nodes_done"],
		"nodes_failed": agg["nodes_failed"], "current_node": agg["current_node"],
		"nodes": nodes, "edges": edges,
		"created_at": wf.CreatedAt.Format(time.RFC3339),
		"updated_at": wf.UpdatedAt.Format(time.RFC3339),
	}
}

func NodeRunDTO(run *workflow.NodeRun) map[string]any {
	if run == nil {
		return nil
	}
	dto := map[string]any{
		"run_id": run.RunID, "workflow_id": run.WorkflowID, "node_id": run.NodeID,
		"attempt": run.Attempt, "status": string(run.Status),
		"error_code": run.ErrorCode, "error_message": "", "next_hint": "",
		"reasoning": "", "content": "", "output_text": "",
		"side_effect_state": run.SideEffectState,
	}
	if run.StartedAt != nil && run.FinishedAt != nil {
		dto["duration_ms"] = run.FinishedAt.Sub(*run.StartedAt).Milliseconds()
	} else {
		dto["duration_ms"] = durationMs(run.StartedAt, run.FinishedAt)
	}
	if run.StartedAt != nil {
		dto["started_at"] = run.StartedAt.Format(time.RFC3339)
	}
	if run.FinishedAt != nil {
		dto["finished_at"] = run.FinishedAt.Format(time.RFC3339)
	}
	if run.Output != nil {
		out := map[string]any{
			"status": kernel.NormalizeEnvelopeStatus(run.Output.Status), "summary": run.Output.Summary,
			"body": run.Output.Body, "findings": orEmptyList(run.Output.Findings),
			"changed_files": orEmptyList(run.Output.ChangedFiles),
			"tests":         orEmptyList(run.Output.Tests),
			"unresolved":    orEmptyList(run.Output.Unresolved),
			"errors":        orEmptyList(run.Output.Errors),
			"artifacts":     run.Output.Artifacts, "data": kernel.RedactData(run.Output.Data),
			"next_hint": run.Output.NextHint,
		}
		if run.Output.Error != nil {
			out["error"] = map[string]any{"code": run.Output.Error.Code, "message": run.Output.Error.Message}
			if dto["error_code"] == "" {
				dto["error_code"] = run.Output.Error.Code
			}
			dto["error_message"] = kernel.RedactSecrets(run.Output.Error.Message)
		}
		if dto["error_code"] == "" {
			dto["error_code"] = dataString(run.Output.Data, "error_code")
		}
		if dto["error_message"] == "" {
			dto["error_message"] = kernel.RedactSecrets(dataString(run.Output.Data, "error"))
		}
		dto["next_hint"] = run.Output.NextHint
		dto["reasoning"] = kernel.RedactSecrets(dataString(run.Output.Data, "reasoning", "thinking"))
		nodeContent := readableResultText(run.Output.Structured(), run.Output.Data)
		dto["content"] = nodeContent
		dto["output_text"] = nodeContent
		dto["tokens_used"] = tokensFromData(run.Output.Data)
		dto["output"] = out
	}
	return dto
}
