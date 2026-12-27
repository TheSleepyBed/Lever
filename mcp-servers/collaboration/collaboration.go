// Package collaboration is the collaboration MCP server (P0-09):
// the main agent dispatches disposable sub-agent tasks through it.
//
// Tools: dispatch (synchronous, blocks for the whole sub-task),
// wait, status, cancel, get_result, run_collaboration (several
// dispatches run strictly serially). Every tool returns the
// envelope {status, summary, artifacts, next_hint, task_id}.
//
// Transport: MCP over stdio (newline JSON-RPC), mounted into dsh
// via cordis.patch.yml with toolCallTimeoutMs=600000 so a long
// dispatch does not time out (spike: 75s block verified).
package collaboration

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"lever/internal/storage"
	"lever/internal/task"
)

// Service is the subset of task.Service the MCP layer needs
// (fakeable in tests).
type Service interface {
	Submit(req task.SubmitRequest) (*storage.Task, error)
	Wait(ctx context.Context, id string) (task.Envelope, *storage.Task, error)
	Result(id string) (task.Envelope, *storage.Task, error)
	Cancel(id string) error
}

type Server struct {
	Svc Service
	// Depth guards nesting: sub-agents must not dispatch. The
	// daemon sets LEVER_COLLAB_DEPTH=1 (legacy
	// PRIVATE_AGENT_COLLAB_DEPTH) in environments it
	// hands to sub-agent tooling where possible; AGENTS.md states
	// the rule for the model as well.
	Depth int
}

func New(svc Service) *Server {
	depth := 0
	depthEnv := os.Getenv("LEVER_COLLAB_DEPTH")
	if depthEnv == "" {
		depthEnv = os.Getenv("PRIVATE_AGENT_COLLAB_DEPTH") // pre-Lever name
	}
	if depthEnv != "" && depthEnv != "0" {
		depth = 1
	}
	return &Server{Svc: svc, Depth: depth}
}

type toolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func strProp(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

func Tools() []toolDef {
	roleEnum := map[string]any{"type": "string", "enum": task.Roles,
		"description": "sub-agent preset; pick exactly one"}
	return []toolDef{
		{Name: "dispatch",
			Description: "Dispatch one independent sub-task to a disposable sub-agent and BLOCK until it finishes. Strictly serial: never call in parallel. Returns envelope {status: ok|failed|needs_approval, summary, artifacts, next_hint, task_id}.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"preset": roleEnum, "objective": strProp("one clear, self-contained objective"),
				"context":    strProp("context the sub-agent needs (it cannot see this conversation)"),
				"timeout_ms": map[string]any{"type": "integer", "description": "optional task timeout"},
			}, "required": []string{"preset", "objective"}}},
		{Name: "wait",
			Description: "Block until a dispatched task finishes (or needs approval).",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"task_id":    strProp("task id from dispatch"),
				"timeout_ms": map[string]any{"type": "integer"},
			}, "required": []string{"task_id"}}},
		{Name: "status",
			Description: "Current status of a task without blocking.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"task_id": strProp("task id"),
			}, "required": []string{"task_id"}}},
		{Name: "cancel",
			Description: "Cancel a queued or running task; running execution is terminated.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"task_id": strProp("task id"),
			}, "required": []string{"task_id"}}},
		{Name: "get_result",
			Description: "Fetch the result envelope of a finished task.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"task_id": strProp("task id"),
			}, "required": []string{"task_id"}}},
		{Name: "run_collaboration",
			Description: "Run several sub-tasks strictly serially in order; stops at the first failure or approval wait. Returns one aggregated envelope.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{
				"tasks": map[string]any{"type": "array", "items": map[string]any{
					"type": "object", "properties": map[string]any{
						"preset": roleEnum, "objective": strProp("objective"),
						"context": strProp("context"),
					}, "required": []string{"preset", "objective"}}},
			}, "required": []string{"tasks"}}},
	}
}

// Serve runs the stdio MCP loop until EOF or ctx ends.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 64<<10), 16<<20)
	enc := json.NewEncoder(out)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}
		if msg.ID == nil {
			continue // notification (initialized, cancelled, …)
		}
		var result any
		var rpcErr *rpcError
		switch msg.Method {
		case "initialize":
			var p struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			version := p.ProtocolVersion
			if version == "" {
				version = "2025-03-26"
			}
			result = map[string]any{
				"protocolVersion": version,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "collaboration", "version": "0.1.0"},
			}
		case "ping":
			result = map[string]any{}
		case "tools/list":
			result = map[string]any{"tools": Tools()}
		case "tools/call":
			result, rpcErr = s.callTool(ctx, msg.Params)
		default:
			rpcErr = &rpcError{Code: -32601, Message: "unknown method " + msg.Method}
		}
		resp := map[string]any{"jsonrpc": "2.0", "id": msg.ID}
		if rpcErr != nil {
			resp["error"] = rpcErr
		} else {
			resp["result"] = result
		}
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return scanner.Err()
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type dispatchArgs struct {
	Preset    string `json:"preset"`
	Role      string `json:"role"`
	Objective string `json:"objective"`
	Context   string `json:"context"`
	TimeoutMs int    `json:"timeout_ms"`
}

func (a dispatchArgs) role() string {
	if a.Preset != "" {
		return a.Preset
	}
	return a.Role
}

// envelopeResult wraps an envelope as an MCP tool result: text
// content (JSON) + structuredContent for capable clients.
func envelopeResult(env task.Envelope) map[string]any {
	raw, _ := json.Marshal(env.Normalize())
	return map[string]any{
		"content":           []map[string]any{{"type": "text", "text": string(raw)}},
		"structuredContent": env.Normalize(),
		"isError":           env.Status == task.EnvelopeFailed,
	}
}

func (s *Server) callTool(ctx context.Context, params json.RawMessage) (any, *rpcError) {
	var call struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &call); err != nil {
		return nil, &rpcError{Code: -32602, Message: "bad tools/call params"}
	}
	switch call.Name {
	case "dispatch":
		var args dispatchArgs
		_ = json.Unmarshal(call.Arguments, &args)
		return envelopeResult(s.Dispatch(ctx, args)), nil
	case "run_collaboration":
		var args struct {
			Tasks []dispatchArgs `json:"tasks"`
		}
		_ = json.Unmarshal(call.Arguments, &args)
		return envelopeResult(s.RunCollaboration(ctx, args.Tasks)), nil
	case "wait", "status", "cancel", "get_result":
		var args struct {
			TaskID    string `json:"task_id"`
			TimeoutMs int    `json:"timeout_ms"`
		}
		_ = json.Unmarshal(call.Arguments, &args)
		if args.TaskID == "" {
			return envelopeResult(task.Failed("task_id is required", "")), nil
		}
		switch call.Name {
		case "wait":
			wctx := ctx
			if args.TimeoutMs > 0 {
				var cancel context.CancelFunc
				wctx, cancel = context.WithTimeout(ctx, time.Duration(args.TimeoutMs)*time.Millisecond)
				defer cancel()
			}
			env, _, err := s.Svc.Wait(wctx, args.TaskID)
			if err != nil && env.Status == "" {
				env = task.Failed("等待任务失败："+err.Error(), "用 status 查询任务状态")
				env.TaskID = args.TaskID
			}
			return envelopeResult(env), nil
		case "status", "get_result":
			env, t, err := s.Svc.Result(args.TaskID)
			if err != nil {
				env = task.Failed("查询任务失败："+err.Error(), "")
				env.TaskID = args.TaskID
				return envelopeResult(env), nil
			}
			if call.Name == "status" {
				env.NextHint = "task_status=" + t.Status
			}
			return envelopeResult(env), nil
		case "cancel":
			if err := s.Svc.Cancel(args.TaskID); err != nil {
				env := task.Failed("取消失败："+err.Error(), "")
				env.TaskID = args.TaskID
				return envelopeResult(env), nil
			}
			env := task.OK("已请求取消任务 " + args.TaskID)
			env.TaskID = args.TaskID
			return envelopeResult(env), nil
		}
	}
	return nil, &rpcError{Code: -32602, Message: "unknown tool " + call.Name}
}

// Dispatch submits and blocks until the sub-task finishes or
// needs approval. This is the synchronous-serial core: the main
// agent sleeps inside this call while the sub-agent holds the
// model lease.
func (s *Server) Dispatch(ctx context.Context, args dispatchArgs) task.Envelope {
	if s.Depth > 0 {
		return task.Failed("嵌套派发被拒绝：子 Agent 不能再派发子任务（深度恒为 1）", "直接完成被派发的子任务")
	}
	t, err := s.Svc.Submit(task.SubmitRequest{
		Role: args.role(), Objective: args.Objective,
		Context: args.Context, TimeoutMs: args.TimeoutMs,
	})
	if err != nil {
		return task.Failed("派发失败："+err.Error(), "检查 preset 是否为 researcher/analyst/coder/reviewer/planner/operator/writer 之一")
	}
	env, _, err := s.Svc.Wait(ctx, t.ID)
	if err != nil {
		env = task.Failed("等待子任务失败："+err.Error(), "用 status/wait 查询任务 "+t.ID)
	}
	env.TaskID = t.ID
	return env.Normalize()
}

// RunCollaboration dispatches tasks one at a time, in order,
// stopping at the first non-ok envelope.
func (s *Server) RunCollaboration(ctx context.Context, tasks []dispatchArgs) task.Envelope {
	if len(tasks) == 0 {
		return task.Failed("tasks 为空", "至少提供一个子任务")
	}
	var summaries []string
	var artifacts []string
	for i, args := range tasks {
		env := s.Dispatch(ctx, args)
		summaries = append(summaries, fmt.Sprintf("[%d/%d %s] %s", i+1, len(tasks), env.Status, env.Summary))
		artifacts = append(artifacts, env.Artifacts...)
		if env.Status != task.EnvelopeOK {
			out := task.Envelope{Status: env.Status, Artifacts: artifacts,
				Summary: strings.Join(summaries, "\n"), NextHint: env.NextHint, TaskID: env.TaskID}
			return out.Normalize()
		}
	}
	return task.Envelope{Status: task.EnvelopeOK, Artifacts: artifacts,
		Summary: strings.Join(summaries, "\n")}.Normalize()
}
