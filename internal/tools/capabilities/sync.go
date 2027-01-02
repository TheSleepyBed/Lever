// Package capabilities is the Tool Integration use case that
// reconciles the approved+enabled Skill/MCP set into the agent
// kernel (dsh) and seeds the factory skills (moved out of the
// composition root unchanged; dependencies are injected).
package capabilities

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
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"lever/internal/agent/runtime"
	"lever/internal/observability/obs"
	"lever/internal/tools/mcp"
	"lever/internal/tools/skill"
)

// Toggles is the persisted enabled/content side of the registries
// (implemented by infrastructure/registrystore.Toggles).
type Toggles interface {
	MCPEnabled(name string) bool
	SkillEnabled(id string) bool
	SkillContent(id string) (string, bool)
	SetSkillContent(id, content string)
	SetSkillEnabled(id string, on bool)
}

// Syncer carries the injected dependencies for capability sync
// and factory-skill seeding. Runtime/LeaseBusy are providers so
// the composition root can late-bind the agent core; a nil
// Runtime means "core not ready", exactly as before the move.
type Syncer struct {
	DataDir   string
	Skills    *skill.Manager
	MCP       *mcp.Manager
	Toggles   Toggles
	Runtime   func() runtime.Runtime
	LeaseBusy func() bool
	Log       obs.Logger

	mu      sync.Mutex
	syncSig string // last capability set synced to dsh
}

func (s *Syncer) runtime() runtime.Runtime {
	if s.Runtime == nil {
		return nil
	}
	return s.Runtime()
}

const leverMarker = ".lever-managed.json"

func (s *Syncer) Sync() map[string]any {
	mcpNames := []string{}
	skillIDs := []string{}
	var mounts []runtime.CapabilityMount
	// Verification failures (R04-03) exclude the capability from
	// the synced set and surface in the note; they never sync
	// silently on the strength of the registry hash alone.
	var verifyNotes []string
	if s.Skills != nil {
		s.Skills.SetPackageBaseDir(filepath.Join(s.DataDir, "capabilities"))
	}
	if s.MCP != nil {
		list, err := s.MCP.List()
		if err != nil {
			return map[string]any{"ok": false, "mcp": mcpNames, "skills": skillIDs,
				"note": "MCP 注册表读取失败，已中止同步（不清空现有挂载）：" + err.Error()}
		}
		for _, srv := range list {
			if srv.Status == mcp.StatusApproved && s.Toggles.MCPEnabled(srv.Config.Name) {
				// dsh launches mounted servers itself, so the
				// package-content check must happen here, not
				// only in mcp startProc (R04-03).
				if err := s.MCP.VerifyPackage(srv.Config.Name); err != nil {
					verifyNotes = append(verifyNotes, err.Error())
					continue
				}
				mounts = append(mounts, runtime.CapabilityMount{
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
		Description             string
		Permissions             []string
	}
	var entries []skillEntry
	if s.Skills != nil {
		list, err := s.Skills.List()
		if err != nil {
			return map[string]any{"ok": false, "mcp": mcpNames, "skills": skillIDs,
				"note": "Skill 注册表读取失败，已中止同步（不清空现有物化）：" + err.Error()}
		}
		for _, sk := range list {
			if sk.Loadable() && s.Toggles.SkillEnabled(sk.Manifest.ID) {
				// Re-verify what is about to be materialized:
				// the stored content must hash to the approved
				// hash, and a zip package's files must match
				// the baseline captured at approval (R04-03).
				content, _ := s.Toggles.SkillContent(sk.Manifest.ID)
				if _, err := s.Skills.CheckLoadable(sk.Manifest.ID, []byte(content)); err != nil {
					verifyNotes = append(verifyNotes, err.Error())
					continue
				}
				pkgDir := filepath.Join(s.DataDir, "capabilities", "skill-"+sk.Manifest.ID)
				if _, err := os.Stat(filepath.Join(pkgDir, ".lever-package.json")); err == nil {
					if err := s.Skills.VerifyPackageDir(sk.Manifest.ID, pkgDir); err != nil {
						verifyNotes = append(verifyNotes, err.Error())
						continue
					}
				}
				skillIDs = append(skillIDs, sk.Manifest.ID)
				entries = append(entries, skillEntry{
					sk.Manifest.ID, sk.Manifest.Name, sk.Manifest.Version,
					"sha256:" + sk.Hash, sk.Manifest.Description, sk.Manifest.Permissions,
				})
			}
		}
	}
	sort.Strings(mcpNames)
	sort.Strings(skillIDs)
	sigBytes, _ := json.Marshal(map[string]any{"m": mounts, "s": entries})
	s.mu.Lock()
	changed := s.syncSig != string(sigBytes)
	s.mu.Unlock()

	note := "已同步到内核：批准+启用的 MCP 与 Skill 已挂载"
	ok := true
	if len(verifyNotes) > 0 {
		ok = false
		note = "能力包校验失败，已排除同步并打回复审：" + strings.Join(verifyNotes, "；")
	}
	consumeSig := true
	if rt := s.runtime(); rt != nil {
		refs := make([]runtime.SkillRef, len(entries))
		for i, e := range entries {
			e := e
			refs[i] = runtime.SkillRef{
				ID: e.ID, Name: e.Name, Version: e.Version, Hash: e.Hash,
				Permissions: e.Permissions,
				Materialize: func(dir string) error {
					return s.materializeSkill(dir, e.ID, e.Name, e.Version, e.Hash, e.Description, e.Permissions)
				},
			}
		}
		if err := rt.SyncCapabilities(mounts, refs); err != nil {
			ok = false
			note = "能力同步写入失败：" + err.Error()
		}
		st := rt.Status()
		leaseBusy := s.LeaseBusy != nil && s.LeaseBusy()
		switch {
		case st.Running && leaseBusy && changed:
			consumeSig = false // retry relaunch on next sync
			note += "；内核正在跑任务，挂载已落盘，任务结束后下次同步将重启生效"
		case st.Running && changed:
			go rt.Restart(context.Background())
			note += "；内核空闲，已触发自动重启加载新挂载"
		case st.Running:
			note += "；内核已加载当前集合"
		default:
			note += "；内核下次启动时加载"
		}
	} else {
		ok = false
		if len(verifyNotes) > 0 {
			note += "；core 未就绪，尚未同步到内核"
		} else {
			note = "core 未就绪，尚未同步到内核"
		}
	}
	if consumeSig && ok {
		s.mu.Lock()
		s.syncSig = string(sigBytes)
		s.mu.Unlock()
	}
	return map[string]any{
		"ok": ok, "note": note, "mcp": mcpNames, "skills": skillIDs,
	}
}

// materializeSkill writes one skill into the dsh profile: the whole
// managed package dir when the skill came from a zip (scripts/
// references included), else a synthesized SKILL.md. Callers must
// have verified content/package hashes first (Sync).
func (s *Syncer) materializeSkill(dir, id, name, version, hash, description string, perms []string) error {
	pkgDir := filepath.Join(s.DataDir, "capabilities", "skill-"+id)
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
		content, _ := s.Toggles.SkillContent(id)
		// description rides in the header: it is what skill
		// discovery (dsh) matches triggers against.
		desc := strings.NewReplacer("\n", " ", "\r", " ").Replace(description)
		header := "---\nname: " + name + "\ndescription: " + desc +
			"\nversion: " + version +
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
