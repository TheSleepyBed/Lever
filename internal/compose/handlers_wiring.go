package compose

// Node-handler wiring: the composition root's only job here is to
// assemble handlers.Deps from the App's subsystems and register
// the Workflow module's handler table / scheduler adapter. The
// handler implementations live in internal/workflow/handlers.

import (
	"lever/internal/observability/notify"
	"lever/internal/workflow/handlers"
	"lever/internal/workflow/workflow"
)

// handlerDeps builds (once) the Deps the node handlers run over.
// It is first called when the executor/scheduler are wired in
// Build, after every subsystem field below is assigned; the
// late-bound pieces (executor, tool registry, task service, dsh
// detection, resource gate, notify hub, approval ceiling) are
// func fields read fresh on each use, as the handlers read them
// off the App before the move. Building once keeps the
// loop-progress state in Deps shared across every handler
// instance, as it was shared via the App.
func (a *App) handlerDeps() *handlers.Deps {
	if a == nil {
		return nil
	}
	a.nodeDepsOnce.Do(func() {
		a.nodeDeps = &handlers.Deps{
			DataDir: a.dataDir, Workspace: a.workspace,
			Log: a.log, Metrics: a.metrics,
			LLM: a.llm, Gateway: a.gateway, Store: storeAs[handlers.NodeRunReader](a.store),
			Approvals: a.approvals, Memory: a.memory,
			Knowledge: a.knowledge, Wiki: a.wiki,
			Executor:     func() *workflow.Executor { return a.executor },
			ToolRegistry: a.toolRegistry,
			Tasks: func() handlers.DispatchTaskService {
				if a.core != nil && a.core.Tasks != nil {
					return a.core.Tasks
				}
				return nil
			},
			DSHAvailable: a.dshAvailable,
			DispatchGate: a.dispatchGate,
			NotifyApproval: func(title, wfID string) {
				if a.patrol != nil {
					a.patrol.PublishNotify(notify.ApprovalNeeded, "需要审批", title, wfID)
				}
			},
			ApprovalAutoMaxLevel: func() int {
				return a.cfg.Approval.AutoMaxLevel
			},
		}
	})
	return a.nodeDeps
}

// registerHandlers registers the Workflow module's node-handler
// table for the executor.
func (a *App) registerHandlers() map[workflow.NodeType]workflow.NodeHandler {
	return handlers.New(a.handlerDeps()).Register()
}

// nodePolicy resolves one node's executor policy (Workflow module).
func (a *App) nodePolicy(node workflow.Node) workflow.ExecutionPolicy {
	return a.handlerDeps().NodePolicy(node)
}

// newNodeExecutor builds the scheduler adapter over the handlers.
func (a *App) newNodeExecutor() *handlers.NodeExecutor {
	return handlers.NewNodeExecutor(a.handlerDeps(), a.log)
}
