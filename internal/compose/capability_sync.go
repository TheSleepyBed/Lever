package compose

// Capability sync into dsh (Skills-MCP enterprise flow): the set
// a human approved AND manually enabled is exactly what dsh can
// use — MCP servers become dsh-mcp-client inserts in
// cordis.patch.yml (same mechanism as the collaboration mount),
// skills are materialized under the dsh profile skills/ dir with
// an index. Anything pending/rejected/disabled is removed.
// Idempotent; called on every capability change and on list.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"lever/internal/daemon"
	"lever/internal/mcp"
)

func (a *App) syncCapabilitiesToDSH() map[string]any {
	mcpNames := []string{}
	skillIDs := []string{}
	var mounts []daemon.MCPMount
	if a.mcp != nil {
		if list, err := a.mcp.List(); err == nil {
			for _, srv := range list {
				if srv.Status == mcp.StatusApproved && a.toggles.MCPEnabled(srv.Config.Name) {
					mounts = append(mounts, daemon.MCPMount{
						Name: srv.Config.Name, Command: srv.Config.Command,
						Args: srv.Config.Args, EnvAllowlist: srv.Config.EnvAllowlist,
					})
					mcpNames = append(mcpNames, srv.Config.Name)
				}
			}
		}
	}
	type skillEntry struct {
		ID, Name, Version, Hash string
		Permissions             []string
	}
	var entries []skillEntry
	if a.skills != nil {
		if list, err := a.skills.List(); err == nil {
			for _, sk := range list {
				if sk.Loadable() && a.toggles.SkillEnabled(sk.Manifest.ID) {
					skillIDs = append(skillIDs, sk.Manifest.ID)
					entries = append(entries, skillEntry{
						sk.Manifest.ID, sk.Manifest.Name, sk.Manifest.Version,
						"sha256:" + sk.Hash, sk.Manifest.Permissions,
					})
				}
			}
		}
	}
	sort.Strings(mcpNames)
	sort.Strings(skillIDs)
	// Relaunch dsh only when the synced set actually changed;
	// list-reads reconcile files but must not bounce a healthy dsh.
	sigBytes, _ := json.Marshal(map[string]any{"m": mounts, "s": entries})
	a.mu.Lock()
	changed := a.syncSig != string(sigBytes)
	a.syncSig = string(sigBytes)
	a.mu.Unlock()

	note := "已同步到 dsh：批准+启用的 MCP 挂载进 cordis.patch.yml，Skill 物化到 dsh profile/skills/"
	ok := true
	if a.core != nil {
		if _, err := a.core.SyncMCPMounts(mounts); err != nil {
			ok = false
			note = "dsh profile 写入失败：" + err.Error()
		}
		// Materialize skills; prune anything no longer synced.
		skillsDir := filepath.Join(daemon.DSHProfileDir(a.cfg, a.dataDir), "skills")
		if err := os.MkdirAll(skillsDir, 0o700); err == nil {
			want := map[string]bool{}
			for _, e := range entries {
				want[e.ID] = true
				dir := filepath.Join(skillsDir, e.ID)
				_ = os.MkdirAll(dir, 0o700)
				content, _ := a.toggles.SkillContent(e.ID)
				header := "---\nname: " + e.Name + "\nversion: " + e.Version +
					"\nhash: " + e.Hash + "\npermissions: " +
					strings.Join(e.Permissions, ",") + "\n---\n\n"
				_ = os.WriteFile(filepath.Join(dir, "SKILL.md"),
					[]byte(header+content), 0o600)
			}
			if dirs, err := os.ReadDir(skillsDir); err == nil {
				for _, d := range dirs {
					if d.IsDir() && !want[d.Name()] {
						_ = os.RemoveAll(filepath.Join(skillsDir, d.Name()))
					}
				}
			}
			index, _ := json.MarshalIndent(entries, "", "  ")
			_ = os.WriteFile(filepath.Join(skillsDir, "index.json"), index, 0o600)
		}
		// Running dsh only re-reads the patch on restart: relaunch
		// when idle (no lease holder), else say so honestly.
		if a.core.DSH != nil {
			st := a.core.DSH.Status()
			running, _ := st["state"].(string)
			leaseBusy := a.core.Lease != nil && a.core.Lease.Current().Holder != ""
			switch {
			case running == daemon.DSHRunning && leaseBusy:
				note += "；dsh 正在跑任务，当前任务结束后重启 dsh 生效"
			case running == daemon.DSHRunning && changed:
				go a.core.DSH.Relaunch(context.Background())
				note += "；dsh 空闲，已自动重启加载新挂载"
			case running == daemon.DSHRunning:
				note += "；dsh 已加载当前集合"
			default:
				note += "；dsh 下次启动时加载"
			}
		}
	} else {
		ok = false
		note = "core 未就绪，尚未同步到 dsh"
	}
	return map[string]any{
		"ok": ok, "note": note, "mcp": mcpNames, "skills": skillIDs,
	}
}
