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
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	apptasks "lever/internal/app/tasks"
	"lever/internal/infrastructure/env"
)

// Service is the dispatch surface the MCP layer needs
// (app/tasks.Service; fakeable in tests). The adapter depends
// on the application layer only, never on the Task module or
// storage directly.
type Service interface {
	SubmitID(req apptasks.SubmitRequest) (string, error)
	WaitEnvelope(ctx context.Context, id string) (apptasks.Envelope, error)
	ResultEnvelope(id string) (apptasks.Envelope, string, error)
	CancelTask(id string) error
}

type Server struct {
	Svc Service
	// Depth guards nesting: sub-agents must not dispatch. The
	// daemon sets LEVER_COLLAB_DEPTH=1 (legacy
	// PRIVATE_AGENT_COLLAB_DEPTH) in environments it
	// hands to sub-agent tooling where possible; AGENTS.md states
	// the rule for the model as well.
	Depth int
	// IdentityFile, when set, is the daemon-published live-task
	// identity (dataDir/agent-identity.json). While a sub-agent
	// task is dispatched, dispatch calls are nested and refused
	// even though this resident process's own depth env never
	// changes. Empty = depth env only.
	IdentityFile string
	// Browser, when set, exposes the built-in minimal-browser
	// browser_* tools to main and sub-agents alike (same dsh
	// profile mount). Nil hides them (partial assemblies).
	Browser Browser
}

func New(svc Service) *Server {
	depth := 0
	depthEnv := env.First(env.LeverCollabDepth, env.PrivateAgentDepth)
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
	roleEnum := map[string]any{"type": "string", "enum": apptasks.Roles,
		"description": "sub-agent preset; pick exactly one"}
	return []toolDef{
		{Name: "dispatch",
			Description: "Dispatch one independent sub-task (planner preset only plans, never executes; pick operator/coder/researcher for execution) to a disposable sub-agent and BLOCK until it finishes. Strictly serial: never call in parallel. Returns envelope {status: ok|failed|needs_approval, summary, artifacts, next_hint, task_id}.",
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

// tools is the full tool list for this server instance. The
// browser module registers only while enabled in settings
// (config browser.enabled, default on).
func (s *Server) tools() []toolDef {
	out := Tools()
	if s.Browser != nil && s.browserEnabled(context.Background()) {
		out = append(out, browserTools()...)
	}
	return out
}

func (s *Server) browserEnabled(ctx context.Context) bool {
	if s.Browser == nil {
		return false
	}
	if en, ok := s.Browser.(BrowserEnabler); ok {
		return en.Enabled(ctx)
	}
	return true
}

// browserResult converts a proxied browser tool result into an
// MCP tool result. A screenshot frame (snapshot.image_base64)
// becomes a real image content block {type:image,data,mimeType}
// so vision models actually receive it; the base64 is stripped
// from both the text channel and structuredContent so it never
// pollutes the context as text. An invalid/oversize image is
// reported as an explicit diagnostic, never silently dropped.
func browserResult(raw json.RawMessage) map[string]any {
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return map[string]any{
			"content": []map[string]any{{"type": "text", "text": string(raw)}},
			"isError": false,
		}
	}
	var imageBlock map[string]any
	var diagnostic string
	if snap, ok := root["snapshot"].(map[string]any); ok {
		if data, ok := snap["image_base64"].(string); ok && data != "" {
			mime, _ := snap["image_mime"].(string)
			delete(snap, "image_base64")
			delete(snap, "image_mime")
			switch {
			case mime != "image/png" && mime != "image/jpeg" && mime != "image/webp" && mime != "image/gif":
				diagnostic = fmt.Sprintf("[image unavailable: unsupported mime %q; snapshot text follows]", mime)
			default:
				decoded, err := base64.StdEncoding.DecodeString(data)
				switch {
				case err != nil || base64.StdEncoding.EncodeToString(decoded) != data:
					diagnostic = "[image unavailable: screenshot data is not canonical base64; snapshot text follows]"
				case len(decoded) > 3<<20:
					diagnostic = fmt.Sprintf("[image unavailable: screenshot is %d bytes, over the %d model limit; snapshot text follows]", len(decoded), 3<<20)
				default:
					imageBlock = map[string]any{"type": "image", "data": data, "mimeType": mime}
					snap["image_bytes"] = len(decoded)
					snap["image_mime"] = mime
				}
			}
		}
	}
	textRaw, _ := json.Marshal(root)
	text := string(textRaw)
	if diagnostic != "" {
		text = diagnostic + "\n" + text
	}
	content := []map[string]any{{"type": "text", "text": text}}
	if imageBlock != nil {
		content = append(content, imageBlock)
	}
	return map[string]any{
		"content":           content,
		"structuredContent": json.RawMessage(textRaw),
		"isError":           false,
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
			result = map[string]any{"tools": s.tools()}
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
func envelopeResult(env apptasks.Envelope) map[string]any {
	raw, _ := json.Marshal(env.Normalize())
	return map[string]any{
		"content":           []map[string]any{{"type": "text", "text": string(raw)}},
		"structuredContent": env.Normalize(),
		"isError":           env.Status == apptasks.EnvelopeFailed,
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
			return envelopeResult(apptasks.Failed("task_id is required", "")), nil
		}
		switch call.Name {
		case "wait":
			wctx := ctx
			if args.TimeoutMs > 0 {
				var cancel context.CancelFunc
				wctx, cancel = context.WithTimeout(ctx, time.Duration(args.TimeoutMs)*time.Millisecond)
				defer cancel()
			}
			env, err := s.Svc.WaitEnvelope(wctx, args.TaskID)
			if err != nil && env.Status == "" {
				env = apptasks.Failed("waiting for task failed: "+err.Error(), "check the task status with status")
				env.TaskID = args.TaskID
			}
			return envelopeResult(env), nil
		case "status", "get_result":
			env, status, err := s.Svc.ResultEnvelope(args.TaskID)
			if err != nil {
				env = apptasks.Failed("querying task failed: "+err.Error(), "")
				env.TaskID = args.TaskID
				return envelopeResult(env), nil
			}
			if call.Name == "status" {
				env.NextHint = "task_status=" + status
			}
			return envelopeResult(env), nil
		case "cancel":
			if err := s.Svc.CancelTask(args.TaskID); err != nil {
				env := apptasks.Failed("cancel failed: "+err.Error(), "")
				env.TaskID = args.TaskID
				return envelopeResult(env), nil
			}
			env := apptasks.OK("cancellation requested for task " + args.TaskID)
			env.TaskID = args.TaskID
			return envelopeResult(env), nil
		}
	}
	if isBrowserTool(call.Name) {
		if s.Browser == nil {
			return nil, &rpcError{Code: -32602, Message: "browser tools unavailable (main process browser not wired)"}
		}
		if !s.browserEnabled(ctx) {
			return map[string]any{
				"content": []map[string]any{{"type": "text", "text": "browser_disabled: the agent browser module is off (Settings -> Mini browser -> enable agent browser); browser_* tools register again once enabled"}},
				"isError": true,
			}, nil
		}
		var args map[string]any
		_ = json.Unmarshal(call.Arguments, &args)
		raw, err := s.Browser.Execute(ctx, call.Name, args)
		if err != nil {
			return map[string]any{
				"content": []map[string]any{{"type": "text", "text": err.Error()}},
				"isError": true,
			}, nil
		}
		return browserResult(raw), nil
	}
	return nil, &rpcError{Code: -32602, Message: "unknown tool " + call.Name}
}

// Dispatch submits and blocks until the sub-task finishes or
// needs approval. This is the synchronous-serial core: the main
// agent sleeps inside this call while the sub-agent holds the
// model lease.
func (s *Server) Dispatch(ctx context.Context, args dispatchArgs) apptasks.Envelope {
	if s.Depth > 0 || s.taskRunning() {
		return apptasks.Failed("nested dispatch rejected: sub-agents cannot dispatch further sub-tasks (depth is always 1)", "complete the dispatched sub-task directly")
	}
	id, err := s.Svc.SubmitID(apptasks.SubmitRequest{
		Role: args.role(), Objective: args.Objective,
		Context: args.Context, TimeoutMs: args.TimeoutMs,
	})
	if err != nil {
		return apptasks.Failed("dispatch failed: "+err.Error(), "check that preset is one of researcher/analyst/coder/reviewer/planner/operator/writer")
	}
	env, err := s.Svc.WaitEnvelope(ctx, id)
	if err != nil {
		env = apptasks.Failed("waiting for sub-task failed: "+err.Error(), "check task "+id+" with status/wait")
	}
	env.TaskID = id
	if args.role() == "planner" && (env.Status == apptasks.EnvelopeOK || env.Status == apptasks.EnvelopePartial) {
		// planner is plan-only by design (prompt/subagent-planner.md:
		// plan-only, never executes). Make that unmissable so a completed plan is never
		// read as executed work.
		env.NextHint = strings.TrimSpace("planner delivered a plan only and executed nothing; to execute, dispatch operator/coder/researcher per the plan. " + env.NextHint)
	}
	return env.Normalize()
}

// taskRunning reports whether the daemon currently has a
// sub-agent task dispatched (identity file present). The main
// agent's own dispatch happens before the file is written and
// blocks until it is cleared, so a dispatch call that observes
// the file can only come from inside the running sub-agent.
func (s *Server) taskRunning() bool {
	if s.IdentityFile == "" {
		return false
	}
	_, ok := env.ReadAgentIdentity(filepath.Dir(s.IdentityFile))
	return ok
}

// RunCollaboration dispatches tasks one at a time, in order,
// stopping at the first non-ok envelope. Structured result
// fields aggregate across steps (Phase 4); a partial step
// stops the chain as partial — never rounded up to ok or
// down to failed — and an ok step with unresolved items
// makes the aggregate partial.
func (s *Server) RunCollaboration(ctx context.Context, tasks []dispatchArgs) apptasks.Envelope {
	if len(tasks) == 0 {
		return apptasks.Failed("tasks is empty", "provide at least one sub-task")
	}
	var summaries, bodies []string
	agg := apptasks.Envelope{}
	partial := false
	for i, args := range tasks {
		env := s.Dispatch(ctx, args)
		summaries = append(summaries, fmt.Sprintf("[%d/%d %s] %s", i+1, len(tasks), env.Status, env.Summary))
		if strings.TrimSpace(env.Body) != "" {
			bodies = append(bodies, env.Body)
		}
		agg.Artifacts = append(agg.Artifacts, env.Artifacts...)
		agg.Findings = append(agg.Findings, env.Findings...)
		agg.ChangedFiles = append(agg.ChangedFiles, env.ChangedFiles...)
		agg.Tests = append(agg.Tests, env.Tests...)
		agg.Unresolved = append(agg.Unresolved, env.Unresolved...)
		agg.Errors = append(agg.Errors, env.Errors...)
		if env.Status == apptasks.EnvelopeOK && len(env.Unresolved) > 0 {
			partial = true
		}
		if env.Status != apptasks.EnvelopeOK {
			agg.Status = env.Status
			agg.Summary = strings.Join(summaries, "\n")
			agg.Body = strings.Join(bodies, "\n\n")
			agg.NextHint = env.NextHint
			agg.TaskID = env.TaskID
			return agg.Normalize()
		}
	}
	agg.Status = apptasks.EnvelopeOK
	if partial {
		agg.Status = apptasks.EnvelopePartial
	}
	agg.Summary = strings.Join(summaries, "\n")
	agg.Body = strings.Join(bodies, "\n\n")
	return agg.Normalize()
}
