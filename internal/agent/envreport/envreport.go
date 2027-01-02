// Package envreport is the Agent module's environment-report use
// case (moved out of the composition root unchanged): it merges
// the daemon's dsh/Node/browser detection with the model-endpoint
// probe and the dsh supervision/install state.
package envreport

// Environment report assembly: daemon detects dsh/Node/browser/
// dirs/profile; here we merge the model-endpoint probe and the
// dsh supervision state, and decide whether the first-run wizard
// should prompt about downloading dsh.

import (
	"context"
	"time"

	"lever/internal/agent/daemon"
	"lever/internal/agent/runtime"
	"lever/internal/observability/obs"
)

// ModelProbe is the consumer-side read-only model surface the
// report needs: the gateway probe (ADR-0002 read-only档) plus
// the current endpoint identity. Compose adapts gateway+client;
// nil = provider unwired.
type ModelProbe interface {
	Probe(ctx context.Context) map[string]any
	Endpoint() (baseURL, model string)
}

// Service carries the injected dependencies for the environment
// report and the dsh install trigger. Any field may be nil in
// partial assemblies, with the same degraded reports as before.
type Service struct {
	Core  *daemon.Core
	Model ModelProbe
	Log   obs.Logger
}

func (s *Service) Report(ctx context.Context) map[string]any {
	items := []runtime.EnvItem{}
	if s.Core != nil {
		items = s.Core.EnvReport(ctx)
	}
	// Model endpoint connectivity (GET /models, no tokens spent).
	model := runtime.EnvItem{ID: "model", Name: "模型端点连通", NameEN: "Model endpoint connectivity"}
	if s.Model != nil {
		probeCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
		probe := s.Model.Probe(probeCtx)
		cancel()
		baseURL, modelName := s.Model.Endpoint()
		model.Path = baseURL
		model.Version = modelName
		switch {
		case baseURL == "" || modelName == "":
			model.Status, model.Detail = "missing", "模型 base_url/name 未配置"
			model.DetailEN = "Model base_url/name not configured"
			model.Action, model.ActionLabel, model.ActionLabelEN, model.ActionTarget = "settings", "去设置填模型 API", "Fill in the model API in Settings", "settings"
			model.Hint = "去设置页填模型 API（保存立即生效）"
			model.HintEN = "Fill in the model API on the settings page (applies on save)"
		case probe["reachable"] == true && probe["model_available"] == true:
			model.Status, model.Detail, model.DetailEN = "ok", "端点可达，模型在列表中", "Endpoint reachable; model is listed"
		case probe["reachable"] == true:
			model.Status, model.Detail = "warn", "端点可达，但配置的模型不在 /models 列表中"
			model.DetailEN = "Endpoint reachable, but the configured model is not in the /models list"
			model.Action, model.ActionLabel, model.ActionLabelEN, model.ActionTarget = "settings", "去设置核对 model_name", "Check model_name in Settings", "settings"
			model.Hint = "核对设置页 model_name 与端点实际 id"
			model.HintEN = "Check the settings model_name against the endpoint's actual id"
		default:
			model.Status = "error"
			model.Action, model.ActionLabel, model.ActionLabelEN, model.ActionTarget = "settings", "去设置测试连接", "Test the connection in Settings", "settings"
			model.Detail = "端点不可达"
			model.DetailEN = "Endpoint unreachable"
			if e, ok := probe["error"].(string); ok && e != "" {
				model.Detail += "：" + e
				model.DetailEN += ": " + e
			}
			model.Hint = "检查本地模型是否启动、隧道是否开启、base_url 是否正确"
			model.HintEN = "Check the local model is running, the tunnel is up, and base_url is correct"
		}
	} else {
		model.Status, model.Detail, model.DetailEN = "error", "provider 未初始化", "Provider not initialised"
	}
	// Model item after dsh/node, before browser: keep detection
	// order dsh,node,model,browser,dirs,profile when present.
	if len(items) >= 2 {
		items = append(items[:2], append([]runtime.EnvItem{model}, items[2:]...)...)
	} else {
		items = append(items, model)
	}

	var dshStatus map[string]any
	needsPrompt := false
	if s.Core != nil && s.Core.DSH != nil {
		dshStatus = s.Core.DSH.Status()
		needsPrompt = dshStatus["found"] == false && dshStatus["declined"] == false
	}
	allOK := true
	for _, it := range items {
		if it.Status == "missing" || it.Status == "error" {
			allOK = false
		}
	}
	return map[string]any{
		"items":            items,
		"all_ok":           allOK,
		"dsh":              dshStatus,
		"needs_dsh_prompt": needsPrompt,
		"install":          s.InstallStatus(),
		"checked_at":       time.Now().Format(time.RFC3339),
	}
}

func (s *Service) InstallStatus() map[string]any {
	if s.Core == nil {
		return nil
	}
	return s.Core.InstallStatus()
}

// dshPath is the effective dsh path: manual entry > config >
// auto-detection across PATH/package-manager locations.
func (s *Service) DSHPath() string {
	if s.Core != nil && s.Core.DSH != nil {
		return s.Core.DSH.DiscoveredPath()
	}
	return ""
}

// StartDSHInstall runs the confirmed download in the background
// and relaunches the supervisor on success.
func (s *Service) StartDSHInstall() {
	if s.Core == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
		defer cancel()
		path, err := s.Core.InstallDSH(ctx, "")
		if err != nil {
			s.Log.Warn("dsh_install_failed", "err", err.Error())
			return
		}
		s.Log.Info("dsh_install_done", "path", path)
		// Supervisor ctx: daemon lifetime is unknown here; use a
		// background ctx — Core.Close stops supervision.
		s.Core.DSH.Relaunch(context.Background())
	}()
}
