package compose

// Environment report assembly: daemon detects dsh/Node/browser/
// dirs/profile; here we merge the model-endpoint probe and the
// dsh supervision state, and decide whether the first-run wizard
// should prompt about downloading dsh.

import (
	"context"
	"time"

	"lever/internal/daemon"
)

func (a *App) envReport(ctx context.Context) map[string]any {
	items := []daemon.EnvItem{}
	if a.core != nil {
		items = a.core.EnvReport(ctx)
	}
	// Model endpoint connectivity (GET /models, no tokens spent).
	model := daemon.EnvItem{ID: "model", Name: "模型端点连通"}
	if a.llm != nil {
		probeCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
		probe := a.llm.Probe(probeCtx)
		cancel()
		cur := a.llm.Settings()
		model.Path = cur.BaseURL
		model.Version = cur.Model
		switch {
		case cur.BaseURL == "" || cur.Model == "":
			model.Status, model.Detail = "missing", "模型 base_url/name 未配置"
			model.Action, model.ActionLabel, model.ActionTarget = "settings", "去设置填模型 API", "settings"
			model.Hint = "去设置页填模型 API（保存立即生效）"
		case probe["reachable"] == true && probe["model_available"] == true:
			model.Status, model.Detail = "ok", "端点可达，模型在列表中"
		case probe["reachable"] == true:
			model.Status, model.Detail = "warn", "端点可达，但配置的模型不在 /models 列表中"
			model.Action, model.ActionLabel, model.ActionTarget = "settings", "去设置核对 model_name", "settings"
			model.Hint = "核对设置页 model_name 与端点实际 id"
		default:
			model.Status = "error"
			model.Action, model.ActionLabel, model.ActionTarget = "settings", "去设置测试连接", "settings"
			model.Detail = "端点不可达"
			if e, ok := probe["error"].(string); ok && e != "" {
				model.Detail += "：" + e
			}
			model.Hint = "检查本地模型是否启动、隧道是否开启、base_url 是否正确"
		}
	} else {
		model.Status, model.Detail = "error", "provider 未初始化"
	}
	// Model item after dsh/node, before browser: keep detection
	// order dsh,node,model,browser,dirs,profile when present.
	if len(items) >= 2 {
		items = append(items[:2], append([]daemon.EnvItem{model}, items[2:]...)...)
	} else {
		items = append(items, model)
	}

	var dshStatus map[string]any
	needsPrompt := false
	if a.core != nil && a.core.DSH != nil {
		dshStatus = a.core.DSH.Status()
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
		"install":          a.dshInstallStatus(),
		"checked_at":       time.Now().Format(time.RFC3339),
	}
}

func (a *App) dshInstallStatus() map[string]any {
	if a.core == nil {
		return nil
	}
	return a.core.InstallStatus()
}

// dshPath is the effective dsh path: manual entry > config >
// auto-detection across PATH/package-manager locations.
func (a *App) dshPath() string {
	if a.core != nil && a.core.DSH != nil {
		return a.core.DSH.DiscoveredPath()
	}
	return ""
}

// startDSHInstall runs the confirmed download in the background
// and relaunches the supervisor on success.
func (a *App) startDSHInstall() {
	if a.core == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
		defer cancel()
		path, err := a.core.InstallDSH(ctx, "")
		if err != nil {
			a.log.Warn("dsh_install_failed", "err", err.Error())
			return
		}
		a.log.Info("dsh_install_done", "path", path)
		// Supervisor ctx: daemon lifetime is unknown here; use a
		// background ctx — Core.Close stops supervision.
		a.core.DSH.Relaunch(context.Background())
	}()
}
