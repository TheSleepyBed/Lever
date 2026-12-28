package compose

// Capability sync into dsh (Skills-MCP enterprise flow): the set
// a human approved AND manually enabled is exactly what dsh can
// use — MCP servers become dsh-mcp-client inserts in
// cordis.patch.yml (same mechanism as the collaboration mount),
// skills are materialized under the dsh profile skills/ dir with
// an index. Anything pending/rejected/disabled is removed.
// Idempotent; called on every capability change and on list.
//
// Honesty rules: a registry List error aborts the sync (never
// clears mounts on a transient failure); prune only removes
// directories carrying Lever's marker; write errors surface in
// ok/note instead of reporting a synced set that is not on disk;
// a busy dsh does not consume the sync signature, so the next
// sync still relaunches it.

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"lever/internal/daemon"
	"lever/internal/mcp"
)

const leverMarker = ".lever-managed.json"

func (a *App) syncCapabilitiesToDSH() map[string]any {
	mcpNames := []string{}
	skillIDs := []string{}
	var mounts []daemon.MCPMount
	// Verification failures (R04-03) exclude the capability from
	// the synced set and surface in the note; they never sync
	// silently on the strength of the registry hash alone.
	var verifyNotes []string
	if a.skills != nil {
		a.skills.SetPackageBaseDir(filepath.Join(a.dataDir, "capabilities"))
	}
	if a.mcp != nil {
		list, err := a.mcp.List()
		if err != nil {
			return map[string]any{"ok": false, "mcp": mcpNames, "skills": skillIDs,
				"note": "MCP 注册表读取失败，已中止同步（不清空现有挂载）：" + err.Error()}
		}
		for _, srv := range list {
			if srv.Status == mcp.StatusApproved && a.toggles.MCPEnabled(srv.Config.Name) {
				// dsh launches mounted servers itself, so the
				// package-content check must happen here, not
				// only in mcp startProc (R04-03).
				if err := a.mcp.VerifyPackage(srv.Config.Name); err != nil {
					verifyNotes = append(verifyNotes, err.Error())
					continue
				}
				mounts = append(mounts, daemon.MCPMount{
					Name: srv.Config.Name, Command: srv.Config.Command,
					Args: srv.Config.Args, EnvAllowlist: srv.Config.EnvAllowlist,
					Cwd: srv.Config.Cwd,
				})
				mcpNames = append(mcpNames, srv.Config.Name)
			}
		}
	}
	type skillEntry struct {
		ID, Name, Version, Hash string
		Permissions             []string
	}
	var entries []skillEntry
	if a.skills != nil {
		list, err := a.skills.List()
		if err != nil {
			return map[string]any{"ok": false, "mcp": mcpNames, "skills": skillIDs,
				"note": "Skill 注册表读取失败，已中止同步（不清空现有物化）：" + err.Error()}
		}
		for _, sk := range list {
			if sk.Loadable() && a.toggles.SkillEnabled(sk.Manifest.ID) {
				// Re-verify what is about to be materialized:
				// the stored content must hash to the approved
				// hash, and a zip package's files must match
				// the baseline captured at approval (R04-03).
				content, _ := a.toggles.SkillContent(sk.Manifest.ID)
				if _, err := a.skills.CheckLoadable(sk.Manifest.ID, []byte(content)); err != nil {
					verifyNotes = append(verifyNotes, err.Error())
					continue
				}
				pkgDir := filepath.Join(a.dataDir, "capabilities", "skill-"+sk.Manifest.ID)
				if _, err := os.Stat(filepath.Join(pkgDir, ".lever-package.json")); err == nil {
					if err := a.skills.VerifyPackageDir(sk.Manifest.ID, pkgDir); err != nil {
						verifyNotes = append(verifyNotes, err.Error())
						continue
					}
				}
				skillIDs = append(skillIDs, sk.Manifest.ID)
				entries = append(entries, skillEntry{
					sk.Manifest.ID, sk.Manifest.Name, sk.Manifest.Version,
					"sha256:" + sk.Hash, sk.Manifest.Permissions,
				})
			}
		}
	}
	sort.Strings(mcpNames)
	sort.Strings(skillIDs)
	sigBytes, _ := json.Marshal(map[string]any{"m": mounts, "s": entries})
	a.mu.Lock()
	changed := a.syncSig != string(sigBytes)
	a.mu.Unlock()

	note := "已同步到 dsh：批准+启用的 MCP 挂载进 cordis.patch.yml，Skill 物化到 dsh profile/skills/"
	ok := true
	if len(verifyNotes) > 0 {
		ok = false
		note = "能力包校验失败，已排除同步并打回复审：" + strings.Join(verifyNotes, "；")
	}
	consumeSig := true
	if a.core != nil {
		if _, err := a.core.SyncMCPMounts(mounts); err != nil {
			ok = false
			note = "dsh profile 写入失败：" + err.Error()
		}
		skillsDir := filepath.Join(daemon.DSHProfileDir(a.cfg, a.dataDir), "skills")
		if err := os.MkdirAll(skillsDir, 0o700); err != nil {
			ok = false
			note = "dsh skills 目录创建失败：" + err.Error()
		} else {
			want := map[string]bool{}
			for _, e := range entries {
				want[e.ID] = true
				dir := filepath.Join(skillsDir, e.ID)
				if err := a.materializeSkill(dir, e.ID, e.Name, e.Version, e.Hash, e.Permissions); err != nil {
					ok = false
					note = fmt.Sprintf("Skill %s 物化失败：%v", e.ID, err)
				}
			}
			// Prune only Lever-managed dirs no longer synced;
			// user/dsh-owned skills are never touched.
			if dirs, err := os.ReadDir(skillsDir); err == nil {
				for _, d := range dirs {
					if !d.IsDir() || want[d.Name()] {
						continue
					}
					if _, err := os.Stat(filepath.Join(skillsDir, d.Name(), leverMarker)); err == nil {
						_ = os.RemoveAll(filepath.Join(skillsDir, d.Name()))
					}
				}
			}
			index, _ := json.MarshalIndent(entries, "", "  ")
			if err := os.WriteFile(filepath.Join(skillsDir, "index.json"), index, 0o600); err != nil {
				ok = false
				note = "dsh skills 索引写入失败：" + err.Error()
			}
		}
		if a.core.DSH != nil {
			st := a.core.DSH.Status()
			running, _ := st["state"].(string)
			leaseBusy := a.core.Lease != nil && a.core.Lease.Current().Holder != ""
			switch {
			case running == daemon.DSHRunning && leaseBusy && changed:
				consumeSig = false // retry relaunch on next sync
				note += "；dsh 正在跑任务，挂载已落盘，任务结束后下次同步将重启 dsh 生效"
			case running == daemon.DSHRunning && changed:
				go a.core.DSH.Relaunch(context.Background())
				note += "；dsh 空闲，已触发自动重启加载新挂载"
			case running == daemon.DSHRunning:
				note += "；dsh 已加载当前集合"
			default:
				note += "；dsh 下次启动时加载"
			}
		}
	} else {
		ok = false
		if len(verifyNotes) > 0 {
			note += "；core 未就绪，尚未同步到 dsh"
		} else {
			note = "core 未就绪，尚未同步到 dsh"
		}
	}
	if consumeSig && ok {
		a.mu.Lock()
		a.syncSig = string(sigBytes)
		a.mu.Unlock()
	}
	return map[string]any{
		"ok": ok, "note": note, "mcp": mcpNames, "skills": skillIDs,
	}
}

// materializeSkill writes one skill into the dsh profile: the whole
// managed package dir when the skill came from a zip (scripts/
// references included), else a synthesized SKILL.md. Callers must
// have verified content/package hashes first (syncCapabilitiesToDSH).
func (a *App) materializeSkill(dir, id, name, version, hash string, perms []string) error {
	pkgDir := filepath.Join(a.dataDir, "capabilities", "skill-"+id)
	if _, err := os.Stat(filepath.Join(pkgDir, ".lever-package.json")); err == nil {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		err := filepath.WalkDir(pkgDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(pkgDir, p)
			if rel == ".lever-package.json" {
				return nil
			}
			dst := filepath.Join(dir, rel)
			if d.IsDir() {
				return os.MkdirAll(dst, 0o700)
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				return err
			}
			return os.WriteFile(dst, data, 0o600)
		})
		if err != nil {
			return err
		}
	} else {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		content, _ := a.toggles.SkillContent(id)
		header := "---\nname: " + name + "\nversion: " + version +
			"\nhash: " + hash + "\npermissions: " +
			strings.Join(perms, ",") + "\n---\n\n"
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"),
			[]byte(header+content), 0o600); err != nil {
			return err
		}
	}
	marker, _ := json.Marshal(map[string]any{"id": id, "hash": hash, "managed_by": "lever"})
	return os.WriteFile(filepath.Join(dir, leverMarker), marker, 0o600)
}
