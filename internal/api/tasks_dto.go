package api

// Task-center DTOs (v0.21): GET /api/tasks merges dispatch tasks
// (kind=task) and submitted workflows (kind=workflow) into one
// list. Every item carries the same field set so the UI never has
// to guess: kind, workflow_id, progress (0-100), progress_label,
// error, error_code, output, content, reasoning, started_at,
// finished_at, duration_ms, tokens_used. Times/durations/tokens
// are real recorded values; tokens_used is 0 only when the
// executor reported no usage, duration_ms is 0 only before start.

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"lever/internal/state"
	"lever/internal/storage"
	"lever/internal/task"
)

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
	output := dataString(env.Data, "output", "content", "raw")
	content := dataString(env.Data, "content", "output", "raw")
	reasoning := dataString(env.Data, "reasoning", "thinking")
	if output == "" && t.Status == string(task.StatusCompleted) && hasEnv {
		output = env.Summary
		content = env.Summary
	}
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
		errText = dataString(env.Data, "error")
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
	dto["error"] = errText
	dto["error_code"] = errorCode
	dto["error_message"] = errText
	dto["next_hint"] = env.NextHint
	dto["output"] = output
	dto["content"] = content
	dto["reasoning"] = reasoning
	dto["summary"] = summary
	dto["started_at"] = rfc3339OrEmpty(t.StartedAt)
	dto["finished_at"] = rfc3339OrEmpty(t.FinishedAt)
	dto["duration_ms"] = durationMs(t.StartedAt, t.FinishedAt)
	dto["tokens_used"] = usageTokensUsed(t.UsageJSON)
}

// workflowTaskStatus maps workflow status onto the task-center
// status vocabulary (raw value stays in workflow_status).
func workflowTaskStatus(s state.WorkflowStatus) string {
	switch s {
	case state.WorkflowStatusDraft, state.WorkflowStatusReady:
		return "queued"
	case state.WorkflowStatusRunning:
		return "running"
	case state.WorkflowStatusAwaitingApproval, state.WorkflowStatusPaused:
		return "waiting_approval"
	case state.WorkflowStatusCompleted:
		return "completed"
	case state.WorkflowStatusFailed:
		return "failed"
	case state.WorkflowStatusCancelled:
		return "cancelled"
	default:
		return string(s)
	}
}

// workflowTaskDTO renders one workflow as a task-center item,
// deriving progress/output/error/times/tokens from its node runs.
func workflowTaskDTO(wf *state.Workflow, runs []*state.NodeRun) map[string]any {
	latest := map[string]*state.NodeRun{}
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
	var lastOK, firstFailed *state.NodeRun
	// Walk in declared node order for stable output/error picks.
	for _, n := range wf.Nodes {
		run := latest[n.ID]
		if run == nil {
			continue
		}
		switch run.Status {
		case state.NodeStatusSucceeded, state.NodeStatusSkipped:
			done++
			if run.Status == state.NodeStatusSucceeded {
				lastOK = run
			}
		case state.NodeStatusFailed, state.NodeStatusCancelled:
			done++
			failed++
			if firstFailed == nil {
				firstFailed = run
			}
		case state.NodeStatusRunning, state.NodeStatusAwaitingApproval, state.NodeStatusUnknown:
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
	if lastOK != nil && lastOK.Output != nil {
		summary = lastOK.Output.Summary
		output = dataString(lastOK.Output.Data, "output", "content", "raw")
		content = dataString(lastOK.Output.Data, "content", "output", "raw")
		reasoning = dataString(lastOK.Output.Data, "reasoning", "thinking")
		if output == "" {
			output, content = summary, summary
		}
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
				reasoning = dataString(firstFailed.Output.Data, "reasoning", "thinking")
			}
		}
		if errText == "" {
			errText = fmt.Sprintf("节点 %s 失败", firstFailed.NodeID)
		}
		if errorCode == "" {
			errorCode = "node_failed"
		}
		errText = fmt.Sprintf("节点 %s：%s", firstFailed.NodeID, errText)
	}
	if status == "failed" && errText == "" {
		errorCode = "workflow_failed"
		errText = "工作流失败（无节点失败记录，见工作流事件）"
	}
	if status == "cancelled" && errorCode == "" {
		errorCode = "cancelled"
		errText = "工作流已取消"
	}
	title := wf.Title
	if title == "" {
		title = "未命名工作流"
	}
	return map[string]any{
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
