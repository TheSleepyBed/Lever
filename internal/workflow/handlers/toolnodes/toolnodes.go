// Package toolnodes holds the tool-integration node handlers (tool/file/search/fetch/browser/mcp), all via the adapter.
package toolnodes

import (
	"context"
	"time"

	"lever/internal/infrastructure/errcode"
	"lever/internal/workflow/handlers/nodekit"
	"lever/internal/workflow/workflow"
)

// Handlers is this category's node-handler set over the shared
// nodekit.Deps.
type Handlers struct {
	deps *nodekit.Deps
}

// New builds the category handler set over deps.
func New(deps *nodekit.Deps) *Handlers { return &Handlers{deps: deps} }

func (h *Handlers) Tool(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	switch node.Preset {
	case "file_list", "file_read":
		return h.deps.InvokeTool(ctx, nodekit.ToolRequest{Kind: nodekit.KindFile,
			Operation: node.Preset, Inputs: inputs, Config: node.Config,
			RejectCode: errcode.ToolRejected}), nil
	case "run_command":
		return h.deps.InvokeTool(ctx, nodekit.ToolRequest{Kind: nodekit.KindCommand,
			Inputs: inputs, Config: node.Config,
			Timeout: time.Duration(node.TimeoutMs) * time.Millisecond}), nil
	case "shell":
		return h.deps.InvokeTool(ctx, nodekit.ToolRequest{Kind: nodekit.KindShell,
			Inputs: inputs, Config: node.Config,
			Timeout: time.Duration(node.TimeoutMs) * time.Millisecond}), nil
	default:
		return nodekit.FailedWF(errcode.UnknownPreset, "Unknown tool preset: "+node.Preset, ""), nil
	}
}

func (h *Handlers) File(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	return h.deps.InvokeTool(ctx, nodekit.ToolRequest{Kind: nodekit.KindFile,
		Operation: node.Preset, Inputs: inputs, Config: node.Config,
		RejectCode: errcode.FileRejected}), nil
}

func (h *Handlers) Search(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	return h.deps.InvokeTool(ctx, nodekit.ToolRequest{Kind: nodekit.KindSearch,
		Inputs: inputs, Config: node.Config, Goal: node.Goal}), nil
}

func (h *Handlers) Fetch(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	return h.deps.InvokeTool(ctx, nodekit.ToolRequest{Kind: nodekit.KindFetch,
		Inputs: inputs, Config: node.Config}), nil
}

func (h *Handlers) Browser(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	return h.deps.InvokeTool(ctx, nodekit.ToolRequest{Kind: nodekit.KindBrowser,
		Operation: node.Preset, Inputs: inputs, Config: node.Config,
		Approved: nodekit.BoolIn(node.Config, "approved")}), nil
}

func (h *Handlers) Mcp(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	return h.deps.InvokeTool(ctx, nodekit.ToolRequest{Kind: nodekit.KindMCP,
		Operation: node.Preset, Inputs: inputs, Config: node.Config}), nil
}

// Register returns this category's handler table entries.
func (h *Handlers) Register() map[workflow.NodeType]workflow.NodeHandler {
	return map[workflow.NodeType]workflow.NodeHandler{
		workflow.NodeTool:    h.Tool,
		workflow.NodeFile:    h.File,
		workflow.NodeSearch:  h.Search,
		workflow.NodeFetch:   h.Fetch,
		workflow.NodeBrowser: h.Browser,
		workflow.NodeMCP:     h.Mcp,
	}
}
