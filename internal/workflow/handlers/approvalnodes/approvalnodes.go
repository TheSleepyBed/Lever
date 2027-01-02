// Package approvalnodes holds the approval gate node handler (card rendering lives in nodekit).
package approvalnodes

import (
	"context"
	"fmt"
	"strings"

	"lever/internal/kernel"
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

func (h *Handlers) Approval(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	a := h.deps
	if nodekit.BoolIn(node.Config, "approved") {
		return workflow.OKEnvelope("Approved", map[string]any{"approved": true}, nil), nil
	}
	wfID := nodekit.StrIn(inputs, "_workflow_id")
	title := nodekit.FirstNonEmpty(nodekit.StrIn(node.Config, "title"), node.Goal, nodekit.StrIn(inputs, "title", "objective"), "需要人工审批")
	if a.Approvals != nil {
		files, commands, _, scope := nodekit.ApprovalBlastRadius(node.Config, inputs)
		var moveLines []string
		if moves, ok := inputs["_plan_moves"].([]any); ok {
			for _, item := range moves {
				if m, ok := item.(map[string]any); ok {
					from, _ := m["from"].(string)
					to, _ := m["to"].(string)
					if from != "" && to != "" {
						files = append(files, from+" → "+to)
						moveLines = append(moveLines, "- "+from+" → "+to)
					}
				}
			}
			if len(moveLines) > 0 {
				scope = "按计划移动 " + fmt.Sprint(len(moveLines)) + " 个文件（含 workspace 外路径）"
			}
		}
		if scope == "" {
			scope = "风险等级 L2 · 批准后继续后续节点"
		}
		snode := workflow.Node{ID: node.ID, Type: kernel.NodeType(node.Type),
			Preset: node.Preset, Role: node.Role, Goal: node.Goal,
			Config: node.Config, Inputs: inputs}
		detail := "批准后继续后续节点。批准只豁免下方列明路径的 workspace 外一项；" +
			"删除/执行/写脚本等动作仍需各自审批。"
		if len(moveLines) > 0 {
			detail += "\n计划移动清单：\n" + strings.Join(moveLines, "\n")
		}
		if declared := nodekit.FirstNonEmpty(nodekit.StrIn(node.Config, "detail"), nodekit.StrIn(inputs, "detail", "scope")); declared != "" {
			detail += "\n节点自述（未经核实）：" + nodekit.TruncateStr(declared, 1000)
		}
		contentHash := nodekit.ApprovalContentHash(snode, inputs)
		a.CreateApprovalCard(nodekit.ApprovalRequest{
			ID: nodekit.NodeApprovalID(wfID, node.ID), WorkflowID: wfID, NodeID: node.ID,
			Title: title, Detail: detail,
			Risk: "L2", Reversible: true, Scope: scope,
			Files: files, Commands: commands, Hash: contentHash,
			ContentHash: contentHash,
			Role:        string(node.Role),
		})
	}
	a.NotifyApprovalCard(title, wfID)
	return workflow.ApprovalEnvelope("Waiting for human approval: "+title, "Approve or reject in the approval centre"), nil
}

// Register returns this category's handler table entries.
func (h *Handlers) Register() map[workflow.NodeType]workflow.NodeHandler {
	return map[workflow.NodeType]workflow.NodeHandler{
		workflow.NodeApproval: h.Approval,
	}
}
