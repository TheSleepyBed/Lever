package nodekit

import (
	"context"
	"lever/internal/tools/adapter"
	"lever/internal/workflow/workflow"
)

// ToolResultEnv converts a standardized adapter result into the
// workflow envelope, preserving the historical shape: summary
// capped at MaxSummaryRunes, error_code/error stamped into data
// when the tool classified its failure.
func ToolResultEnv(r adapter.Result) *workflow.Envelope {
	summary := r.Summary
	if summary == "" {
		summary = r.Status
	}
	if runes := []rune(summary); len(runes) > workflow.MaxSummaryRunes {
		summary = string(runes[:workflow.MaxSummaryRunes])
	}
	data := r.Data
	if r.ErrorCode != "" {
		if data == nil {
			data = map[string]any{}
		}
		data["error_code"] = r.ErrorCode
		data["error"] = r.ErrorMessage
	}
	return &workflow.Envelope{Version: r.Version, Status: r.Status, Summary: summary,
		Artifacts: r.Artifacts, Data: data, NextHint: r.NextHint}
}

func (a *Deps) ToolRegistryOrDefault() *adapter.Registry {
	if a == nil {
		return adapter.New(adapter.Deps{})
	}
	if a.ToolRegistry == nil {
		return adapter.New(adapter.Deps{DataDir: a.DataDir})
	}
	return a.ToolRegistry()
}

func (a *Deps) InvokeTool(ctx context.Context, req adapter.Request) *workflow.Envelope {
	return ToolResultEnv(a.ToolRegistryOrDefault().Invoke(ctx, req))
}
