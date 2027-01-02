// Package nodekit is the shared contract for the workflow node
// handler categories (M14): the injected Deps, envelope/input/
// binding helpers, approval-card rendering, inner-subgraph
// policy judgement and loop-progress state. Category packages
// (modelnodes, toolnodes, flownodes, ...) hold only their own
// node handlers and depend on nodekit + workflow/kernel; the
// cross-module subsystem handles live in Deps here, so the
// architecture exceptions concentrate on this one package
// instead of multiplying per category.
package nodekit

import (
	"context"
	"fmt"
	"lever/internal/infrastructure/storage"
	"lever/internal/kernel"
	"lever/internal/knowledge/memory"
	"lever/internal/knowledge/retrieval"
	"lever/internal/knowledge/wiki"
	"lever/internal/model/gateway"
	"lever/internal/model/provider"
	"lever/internal/observability/obs"
	"lever/internal/policy/approval"
	"lever/internal/policy/policy"
	"lever/internal/task/task"
	"lever/internal/tools/adapter"
	"lever/internal/workflow/workflow"
	"strings"
	"sync"
)

// NodeRunReader is the handlers' consumer-side repository
// interface (M12 step 4): the one store method the handlers
// actually call (dify dependency inputs). Nil = unwired; pass a
// true nil interface, not a typed nil pointer.
type NodeRunReader interface {
	NodeRuns(workflowID string) ([]*workflow.NodeRun, error)
}

// Deps is everything the node handlers need from the assembled
// daemon, injected by the composition root. Plain fields are the
// subsystem handles as wired at registration time; the func fields
// are the genuinely late-bound pieces (the executor is assigned
// after the handler table is built, the tool registry is rebuilt
// per call from current wiring, the resource gate / notify hub /
// dsh detection / task service / approval ceiling are read fresh
// on each use, exactly as the handlers read them off the App
// before). A nil func field means "not wired" and degrades the
// same way the corresponding nil App field did. Deps is used by
// pointer only: it also owns the loop-progress state shared by
// every handler instance built from it.
type Deps struct {
	DataDir   string
	Workspace string
	Log       obs.Logger
	Metrics   *obs.Metrics
	LLM       *provider.Client
	Gateway   *gateway.Gateway
	Store     NodeRunReader
	Approvals *approval.Engine
	Memory    memory.Service
	Knowledge retrieval.Service
	Wiki      wiki.Service

	Executor             func() *workflow.Executor
	ToolRegistry         func() *adapter.Registry
	Tasks                func() DispatchTaskService
	DSHAvailable         func() bool
	DispatchGate         func() (bool, string)
	NotifyApproval       func(title, wfID string)
	ApprovalAutoMaxLevel func() int

	loopMu       sync.Mutex
	loopProgress map[string]*LoopProgressRecord
}

// SpecOf projects a workflow node onto policy's own input type
// (M12 step 3): policy reads only these fields and depends only
// on kernel value types, never on the workflow aggregate.
func SpecOf(n workflow.Node) policy.NodeSpec {
	return policy.NodeSpec{
		ID: n.ID, Type: n.Type, Preset: n.Preset, Role: string(n.Role),
		Inputs: n.Inputs, Config: n.Config, Permissions: n.Permissions,
		TimeoutMs: n.TimeoutMs, SideEffect: n.SideEffect, DependsOn: n.DependsOn,
	}
}

// executor is the late-bound inner executor, nil when unwired.
func (a *Deps) InnerExecutor() *workflow.Executor {
	if a == nil || a.Executor == nil {
		return nil
	}
	return a.Executor()
}

// dshAvailable reports whether the dsh sub-agent path is usable.
func (a *Deps) IsDSHAvailable() bool {
	return a != nil && a.DSHAvailable != nil && a.DSHAvailable()
}

// dispatchGate is the resource gate consulted before dispatch;
// unwired means open, as a nil gate did.
func (a *Deps) DispatchGateOK() (bool, string) {
	if a == nil || a.DispatchGate == nil {
		return true, ""
	}
	return a.DispatchGate()
}

// notifyApproval publishes an approval-needed notice, if wired.
func (a *Deps) NotifyApprovalCard(title, wfID string) {
	if a != nil && a.NotifyApproval != nil {
		a.NotifyApproval(title, wfID)
	}
}

// approvalAutoMaxLevel is the configured auto-approve ceiling.
func (a *Deps) ApprovalAutoMax() int {
	if a == nil || a.ApprovalAutoMaxLevel == nil {
		return 0
	}
	return a.ApprovalAutoMaxLevel()
}

// chatWithLease runs one provider-direct model call through the
// Model Gateway under the single-model lease, so lease status
// tells the truth while a workflow node (not a dispatch task) is
// talking to the model, and chat/tasks cannot overlap it. Only
// the Chat call itself is wrapped — never a task Wait, which
// needs the lease itself.
//
// Fail-closed without a gateway (ADR-0002): compose always
// builds the gateway when a provider client exists, so a nil
// gateway is a wiring error, never a licence to call the
// provider directly and bypass lease/accounting.
func (a *Deps) ChatWithLease(ctx context.Context, label, system, user string, maxOut int) (string, error) {
	if a == nil || a.Gateway == nil {
		return "", fmt.Errorf("model gateway unavailable")
	}
	return a.Gateway.Chat(ctx, label, system, user, maxOut)
}

// DispatchTaskService is the slice of task.Service the node needs
// (fakeable in tests; *task.Service satisfies it).
type DispatchTaskService interface {
	Submit(req task.SubmitRequest) (*storage.Task, error)
	Wait(ctx context.Context, id string) (task.Envelope, *storage.Task, error)
	Approve(id string, approved bool, by string) error
	Cancel(id string) error
}

// TaskService resolves the dispatch task service: an explicit
// override (tests) wins over the wired Deps.Tasks.
func TaskService(deps *Deps, override DispatchTaskService) DispatchTaskService {
	if override != nil {
		return override
	}
	if deps != nil && deps.Tasks != nil {
		return deps.Tasks()
	}
	return nil
}

// difyDependencyInputs collects each declared dependency's output
// under its node id, mirroring workflow.Executor's edge-only
// fallback for aggregator/end inside loop subgraphs (P2-6). The
// top-level scheduler path only passes bound inputs, so a canvas
// graph wired A -> aggregator -> end with no variable bindings
// would otherwise aggregate nothing and still report ok. The
// persisted node runs carry the real data.output/text; the
// _upstream summary lines are the fallback when no store is wired
// (direct handler calls). Inside a loop subgraph the executor has
// already collected dependencies into inputs, and _workflow_id
// names the outer workflow, so the store must not be consulted
// there (inner ids could collide with outer node ids).
func (a *Deps) DependencyInputs(node workflow.Node, inputs map[string]any) map[string]any {
	out := map[string]any{}
	if len(node.DependsOn) == 0 {
		return out
	}
	deps := map[string]bool{}
	for _, dep := range node.DependsOn {
		deps[dep] = true
	}
	if _, inLoop := inputs["_loop_depth"]; !inLoop &&
		a != nil && a.Store != nil {
		if wfID := StrIn(inputs, "_workflow_id"); wfID != "" {
			if runs, err := a.Store.NodeRuns(wfID); err == nil {
				for _, run := range runs {
					if run == nil || !deps[run.NodeID] ||
						run.Status != kernel.NodeStatusSucceeded || run.Output == nil {
						continue
					}
					// Later attempts overwrite earlier ones:
					// runs are ordered by start/attempt.
					if run.Output.Data != nil {
						if v, ok := run.Output.Data["output"]; ok {
							out[run.NodeID] = v
							continue
						}
						if v, ok := run.Output.Data["text"]; ok {
							out[run.NodeID] = v
							continue
						}
					}
					out[run.NodeID] = run.Output.Summary
				}
			}
		}
	}
	if len(out) < len(deps) {
		// Fallback: "- <id> [<status>] <summary>" lines.
		for _, line := range strings.Split(StrIn(inputs, "_upstream"), "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "- ") {
				continue
			}
			rest := line[2:]
			i := strings.Index(rest, " [")
			if i <= 0 {
				continue
			}
			id := rest[:i]
			if !deps[id] {
				continue
			}
			if _, done := out[id]; done {
				continue
			}
			if j := strings.Index(rest[i:], "] "); j >= 0 {
				out[id] = rest[i+j+2:]
			}
		}
	}
	return out
}

// difyModelReady reports whether a model call is actually possible
// (client wired and base_url/model configured).
func (a *Deps) ModelReady() bool {
	if a == nil || a.LLM == nil {
		return false
	}
	cur := a.LLM.Settings()
	return cur.BaseURL != "" && cur.Model != ""
}

// ChatWithLeaseResponse is ChatWithLease returning the
// layered ModelResponse (Phase 4): reasoning/tool calls/
// metadata stay separate from content.
func (a *Deps) ChatWithLeaseResponse(ctx context.Context, label, system, user string, maxOut int) (kernel.ModelResponse, error) {
	if a == nil || a.Gateway == nil {
		return kernel.ModelResponse{}, fmt.Errorf("model gateway unavailable")
	}
	return a.Gateway.ChatResponse(ctx, label, system, user, maxOut)
}
