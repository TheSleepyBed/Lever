package compose

// Factory skills (出厂内置): registered + approved + enabled on
// first boot so main/sub agents can proactively load them. A user
// who toggles one off keeps it off; a shipped content update is
// re-approved automatically because it ships with the binary.

import (
	"lever/prompt"
	"lever/internal/skill"
)

func (a *App) seedBuiltinSkills() {
	manifest := skill.Manifest{
		ID: "workflow-api", Name: "Workflow API 画布操控", Version: "1.0.0",
		Description:  "主动触发：用 API 看/改/跑工作流画布节点、填参数、查报错与缺失。主/子 agent 均可调用。",
		Capabilities: []string{"workflow.canvas"},
		Permissions:  []string{"read_only"},
		Source:       "builtin:prompt/workflow-api-skill.md",
	}
	content := []byte(prompt.Get("workflow-api-skill.md"))
	existing, err := a.skills.List()
	first := true
	if err == nil {
		for _, sk := range existing {
			if sk.Manifest.ID == manifest.ID {
				first = false
			}
		}
	}
	if first {
		if _, err := a.skills.Register(manifest, content); err != nil {
			a.log.Warn("builtin_skill_seed_failed", "err", err.Error())
			return
		}
	} else if _, err := a.skills.Update(manifest, content); err != nil {
		a.log.Warn("builtin_skill_update_failed", "err", err.Error())
		return
	}
	if _, err := a.skills.Approve(manifest.ID); err != nil {
		a.log.Warn("builtin_skill_approve_failed", "err", err.Error())
		return
	}
	a.toggles.SetSkillContent(manifest.ID, prompt.Get("workflow-api-skill.md"))
	if first {
		a.toggles.SetSkillEnabled(manifest.ID, true)
	}
}
