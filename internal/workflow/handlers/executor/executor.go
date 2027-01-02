// Package executor is the scheduler adapter over the node handlers: policy gate first, then the registered handler.
package executor

import (
	"context"
	"fmt"
	"strings"
	"time"

	"lever/internal/infrastructure/errcode"
	"lever/internal/kernel"
	"lever/internal/observability/obs"
	"lever/internal/workflow/customnode"
	"lever/internal/workflow/handlers/nodekit"
	"lever/internal/workflow/workflow"
)

// NodeExecutor implements scheduler.Executor over the workflow
// handlers, applying the policy gate first (L2/L3 suspend for
// approval unless this attempt is the approved re-run; L4 forbidden).
type NodeExecutor struct {
	deps *nodekit.Deps
	log  obs.Logger
}

// NewNodeExecutor builds the scheduler adapter over deps.
func NewNodeExecutor(deps *nodekit.Deps, log obs.Logger) *NodeExecutor {
	return &NodeExecutor{deps: deps, log: log}
}

func (e *NodeExecutor) Execute(ctx context.Context, wf *workflow.WorkflowRun, n workflow.Node,
	upstream map[string]*kernel.Envelope) (*kernel.Envelope, error) {
	a := e.deps
	// Correlation identity for the handler chain (model/tool/
	// sub-task records): workflow+node ids merged over any task
	// trace the scheduler ctx carries (ADR-0010).
	ctx = obs.WithTrace(ctx, obs.Trace{WorkflowID: wf.ID, NodeID: n.ID})
	start := time.Now()
	defer func() {
		if a.Metrics != nil {
			a.Metrics.Inc("node_execute_total", map[string]string{"type": string(n.Type)})
			a.Metrics.Observe("node_execute_seconds", time.Since(start).Seconds(),
				map[string]string{"type": string(n.Type)})
		}
	}()
	if err := nodekit.ValidateNodeSpec(n); err != nil {
		return &kernel.Envelope{Status: kernel.EnvelopeFailed, Summary: err.Error(),
			Artifacts: []string{}, Data: map[string]any{},
			Error: &kernel.ErrInfo{Code: errcode.InvalidNode, Message: err.Error()}}, nil
	}
	// Ancestors only (P2-2): the scheduler already filters, but
	// enforce here too so no caller can leak an independent
	// branch's prompt_stack/summary/plan into this node. Binding
	// references count as dependencies, so legitimate bindings
	// still resolve.
	ancestors := nodekit.AncestorOrder(wf, n)
	{
		ancestorSet := make(map[string]bool, len(ancestors))
		for _, id := range ancestors {
			ancestorSet[id] = true
		}
		filtered := make(map[string]*kernel.Envelope, len(ancestors))
		for id, env := range upstream {
			if ancestorSet[id] {
				filtered[id] = env
			}
		}
		upstream = filtered
	}
	resolvedInputs, unresolved := nodekit.ResolveBindingsChecked(n.Inputs, upstream)
	if len(unresolved) > 0 {
		msg := "Input bindings cannot be resolved (upstream node produced nothing or the field does not exist): " + strings.Join(unresolved, ", ")
		return &kernel.Envelope{Status: kernel.EnvelopeFailed, Summary: msg,
			Artifacts: []string{}, Data: map[string]any{},
			Error: &kernel.ErrInfo{Code: errcode.BindingUnresolved, Message: msg}}, nil
	}
	policyNode := n
	policyNode.Inputs = resolvedInputs
	perms := nodekit.LoadPermissions(a.DataDir)
	// Upstream approval exempts ONLY the workspace-outside item
	// for paths listed on that card; delete/execute/write_script/
	// secret/sensitive/overwrite still gate on their own (P0-3).
	exemptPaths := nodekit.AncestorApprovalPaths(wf, n, upstream)
	dec := nodekit.DecideWithOutsideExempt(policyNode, perms, a.Workspace, exemptPaths)
	approved, _ := n.Config["approved"].(bool)
	// Unified chain (ADR-0008): request -> policy check -> Gate ->
	// card/deny/execute. On an approved re-run the approved card's
	// content hash is the pin: parameters substituted after
	// approval re-card instead of executing. No approved card
	// (scheduler-only / unknown-review approval) leaves the pin
	// empty and the scheduler's own content hash guards dispatch.
	gateOpts := nodekit.GateOptions{
		AutoMaxLevel: a.ApprovalAutoMax(), Approved: approved,
	}
	if approved && dec.NeedApproval {
		if pinned := a.ApprovedCardHash(wf.ID, n.ID); pinned != "" {
			gateOpts.PinnedHash = pinned
			gateOpts.CurrentHash = nodekit.ApprovalContentHash(policyNode, resolvedInputs)
		}
	}
	verdict, gateReason := nodekit.Gate(dec, gateOpts)
	_, gateReasonModel := nodekit.GateModel(dec, gateOpts)
	if verdict == nodekit.VerdictDeny {
		return &kernel.Envelope{Status: kernel.EnvelopeFailed,
			Summary:   "Permission denied: " + dec.ModelReason(),
			Artifacts: []string{}, Data: map[string]any{},
			Error: &kernel.ErrInfo{Code: errcode.PolicyDenied, Message: dec.ModelReason()}}, nil
	}
	if verdict == nodekit.VerdictNeedApproval {
		if a.Approvals != nil {
			files, commands, _, scope := nodekit.ApprovalBlastRadius(n.Config, resolvedInputs)
			if outside := nodekit.OutsidePaths(policyNode, a.Workspace); len(outside) > 0 {
				files = append(files, outside...)
				if scope == "" {
					scope = "workspace 外路径：" + strings.Join(outside, ", ")
				}
			}
			for _, m := range nodekit.PlanEntries(resolvedInputs, n.Config) {
				files = append(files, m[0]+" → "+m[1])
			}
			if n.Type == kernel.NodeCustom {
				if def, err := customnode.FromSnapshot(n.Config["custom_definition"]); err == nil {
					scope = "自定义节点「" + def.Name + "」(" + def.Execution.Kind + ")"
					switch def.Execution.Kind {
					case customnode.KindCode:
						commands = []string{def.Execution.Language + " 代码：\n" + def.Execution.Code}
					case customnode.KindHTTP:
						commands = []string{nodekit.FirstNonEmpty(def.Execution.Method, "GET") + " " + def.Execution.URL}
					case customnode.KindSubgraph:
						if w := def.Execution.Workflow; w != nil {
							commands = []string{fmt.Sprintf("package 内层工作流 %d 个节点", len(w.Nodes))}
						}
					}
				}
			}
			if scope == "" {
				scope = "风险等级 " + dec.Level.String() + " · " + string(n.Type) + " 节点"
				if n.Preset != "" {
					scope += "（" + n.Preset + "）"
				}
			}
			if len(commands) == 0 && (n.Type == kernel.NodeTool || n.Type == kernel.NodeCode) && n.Preset != "" {
				commands = []string{n.Preset}
			}
			detail := gateReason + "\n" + nodekit.ApprovalDetail(policyNode, resolvedInputs, a.Workspace)
			contentHash := nodekit.ApprovalContentHash(policyNode, resolvedInputs)
			a.CreateApprovalCard(nodekit.ApprovalRequest{
				ID: nodekit.NodeApprovalID(wf.ID, n.ID), WorkflowID: wf.ID, NodeID: n.ID,
				Title:  nodekit.FirstNonEmpty(n.Goal, string(n.Type)+" 节点 "+n.ID),
				Detail: detail, Risk: dec.Level.String(), Reversible: dec.Level < nodekit.LevelL3,
				Scope: scope, Files: files, Commands: commands, Hash: contentHash,
				ContentHash: contentHash,
				Role:        string(n.Role), Action: nodekit.ActionOf(policyNode), Path: nodekit.FirstNonEmpty(nodekit.NodePath(policyNode), firstOutside(policyNode, a.Workspace)),
			})
		}
		a.NotifyApprovalCard(gateReason, wf.ID)
		return &kernel.Envelope{Status: kernel.EnvelopeNeedsApproval,
			Summary: "Waiting for human approval: " + gateReasonModel, Artifacts: []string{},
			Data:     map[string]any{"level": dec.Level.String()},
			NextHint: "Approve or reject in the approval centre"}, nil
	}
	handler, ok := a.InnerExecutor().Handlers[workflow.NodeType(n.Type)]
	if !ok {
		return &kernel.Envelope{Status: kernel.EnvelopeFailed,
			Summary: "Node type has no handler: " + string(n.Type), Artifacts: []string{},
			Data: map[string]any{}, Error: &kernel.ErrInfo{Code: errcode.NoHandler, Message: string(n.Type)}}, nil
	}
	inputs := resolvedInputs
	inputs["_workflow_id"] = wf.ID
	if approved {
		inputs["_outside_approved"] = true
	}
	if len(exemptPaths) > 0 {
		inputs["_outside_approved_paths"] = exemptPaths
	}
	// Approval cards must show the concrete plan: surface upstream
	// moves so blast radius lists every file that will move.
	// Topological order: the nearest ancestor's plan wins.
	for _, id := range ancestors {
		if env := upstream[id]; env != nil && env.Data != nil {
			if moves, ok := env.Data["moves"]; ok {
				inputs["_plan_moves"] = moves
			}
		}
	}
	if inputs["_prompt_stack"] == nil {
		// Ancestor prompt stacks in topological order,
		// de-duplicated by node id (P2-2).
		byID := map[string]workflow.Node{}
		for _, wn := range wf.Nodes {
			byID[wn.ID] = wn
		}
		own := map[string]string{}
		for _, id := range ancestors {
			if env := upstream[id]; env != nil {
				own[id] = workflow.PromptStackSourceOf(workflow.NodeType(byID[id].Type), env.Data, nil).Own
			}
		}
		sources := map[string]workflow.PromptStackSource{}
		for _, id := range ancestors {
			env := upstream[id]
			if env == nil || env.Data == nil {
				continue
			}
			var explained []string
			for _, anc := range nodekit.AncestorOrder(wf, byID[id]) {
				if own[anc] != "" {
					explained = append(explained, own[anc])
				}
			}
			sources[id] = workflow.PromptStackSourceOf(workflow.NodeType(byID[id].Type), env.Data, explained)
		}
		if stack := workflow.MergePromptStacks(ancestors, sources); len(stack) > 0 {
			inputs["_prompt_stack"] = stack
		}
	}
	if len(upstream) > 0 && inputs["_upstream"] == nil {
		var b strings.Builder
		for _, id := range ancestors {
			env := upstream[id]
			if env == nil {
				continue
			}
			fmt.Fprintf(&b, "- %s [%s] %s\n", id, kernel.NormalizeEnvelopeStatus(env.Status), env.Summary)
		}
		if b.Len() > 0 {
			inputs["_upstream"] = "Upstream node results:\n" + b.String()
		}
	}
	wnode := workflow.Node{
		ID: n.ID, Type: workflow.NodeType(n.Type), Preset: n.Preset,
		Role: workflow.Role(n.Role), Goal: n.Goal, Inputs: inputs,
		Outputs: n.Outputs, Config: n.Config, Permissions: n.Permissions,
		SuccessCriteria: n.SuccessCriteria, TimeoutMs: n.TimeoutMs,
		IdempotencyKey: n.IdempotencyKey,
		SideEffect:     workflow.SideEffect(n.SideEffect), DependsOn: n.DependsOn,
	}
	// Unified attempt lifecycle (per-attempt timeout, retry,
	// panic recovery, envelope version + error classification):
	// the same workflow.RunHandler the inner subgraph executor
	// uses, so all 29 node types share one contract. The overall
	// node timeout and node state stay with the scheduler ctx /
	// Task Engine; policy gate and approval cards above stay
	// with Policy & Approval.
	env, err := workflow.RunHandler(ctx, handler, wnode, inputs, a.NodePolicy(wnode))
	if err != nil {
		return nil, err
	}
	return nodekit.ToKernelEnv(env), nil
}

func firstOutside(n workflow.Node, workspace string) string {
	if outside := nodekit.OutsidePaths(n, workspace); len(outside) > 0 {
		return outside[0]
	}
	return ""
}
