// Package handlers is the facade over the workflow node-handler
// categories (M14): each node category lives in its own
// subpackage (modelnodes, toolnodes, flownodes, datanodes,
// knowledgenodes, approvalnodes, dispatchnodes, customnodes,
// loopnodes, timenodes) over the shared nodekit contract, and
// the scheduler adapter lives in executor. This package only
// merges the category tables and re-exports the shared types
// the composition root wires (Deps, NodeRunReader,
// DispatchTaskService, NodeExecutor). Envelope status is
// canonical ok|failed|needs_approval.
package handlers

import (
	"lever/internal/observability/obs"
	"lever/internal/workflow/handlers/approvalnodes"
	"lever/internal/workflow/handlers/customnodes"
	"lever/internal/workflow/handlers/datanodes"
	"lever/internal/workflow/handlers/dispatchnodes"
	"lever/internal/workflow/handlers/executor"
	"lever/internal/workflow/handlers/flownodes"
	"lever/internal/workflow/handlers/knowledgenodes"
	"lever/internal/workflow/handlers/loopnodes"
	"lever/internal/workflow/handlers/modelnodes"
	"lever/internal/workflow/handlers/nodekit"
	"lever/internal/workflow/handlers/timenodes"
	"lever/internal/workflow/handlers/toolnodes"
	"lever/internal/workflow/workflow"
)

// Deps is everything the node handlers need from the assembled
// daemon, injected by the composition root (nodekit.Deps).
type Deps = nodekit.Deps

// NodeRunReader is the handlers' consumer-side repository
// interface (nodekit.NodeRunReader).
type NodeRunReader = nodekit.NodeRunReader

// DispatchTaskService is the slice of task.Service the dispatch
// and llm nodes need (nodekit.DispatchTaskService).
type DispatchTaskService = nodekit.DispatchTaskService

// NodeExecutor is the scheduler adapter (executor.NodeExecutor).
type NodeExecutor = executor.NodeExecutor

// NewNodeExecutor builds the scheduler adapter over deps.
func NewNodeExecutor(deps *Deps, log obs.Logger) *NodeExecutor {
	return executor.NewNodeExecutor(deps, log)
}

// Handlers is the full node-handler set over one Deps: one
// category handler set per node category, all sharing deps
// (and its loop-progress state).
type Handlers struct {
	deps *Deps
}

// New builds the handler set over deps (nil deps = nothing wired).
func New(deps *Deps) *Handlers { return &Handlers{deps: deps} }

// Register builds the workflow.Executor handler table by
// merging every category's table.
func (h *Handlers) Register() map[workflow.NodeType]workflow.NodeHandler {
	out := map[workflow.NodeType]workflow.NodeHandler{}
	for _, table := range []map[workflow.NodeType]workflow.NodeHandler{
		modelnodes.New(h.deps).Register(),
		toolnodes.New(h.deps).Register(),
		approvalnodes.New(h.deps).Register(),
		knowledgenodes.New(h.deps).Register(),
		flownodes.New(h.deps).Register(),
		datanodes.New(h.deps).Register(),
		dispatchnodes.New(h.deps).Register(),
		customnodes.New(h.deps).Register(),
		loopnodes.New(h.deps).Register(),
		timenodes.New(h.deps).Register(),
	} {
		for typ, fn := range table {
			out[typ] = fn
		}
	}
	return out
}
