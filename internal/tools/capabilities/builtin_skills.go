package capabilities

// Factory skills (出厂内置): registered + approved + enabled on
// first boot so main/sub agents can proactively load them. Only the
// first boot auto-approves: a skill the user rejected, or a same-id
// skill the user registered themselves, is never overwritten or
// re-approved by a later boot, and a shipped content update to an
// existing builtin goes back through human review instead of
// silently inheriting approval (R04-23). A user who toggles one off
// keeps it off.

import (
	"lever/internal/tools/skill"
	"lever/skills"
)

func (s *Syncer) SeedBuiltinSkills() {
	manifest := skill.Manifest{
		ID: "workflow-api", Name: "Workflow API 画布操控", Version: "1.0.0",
		Description:  "Proactive trigger: use the API to view/edit/run workflow canvas nodes, fill parameters, and check errors and missing pieces. Callable by both the main agent and sub-agents.",
		Capabilities: []string{"workflow.canvas"},
		Permissions:  []string{"read_only"},
		Source:       "builtin:skills/workflow-api/SKILL.md",
	}
	content := []byte(skills.Get("workflow-api"))
	var existing *skill.Skill
	if list, err := s.Skills.List(); err == nil {
		for _, sk := range list {
			if sk.Manifest.ID == manifest.ID {
				existing = sk
			}
		}
	}
	if existing == nil {
		// First boot: register, auto-approve, enable.
		if _, err := s.Skills.Register(manifest, content); err != nil {
			s.Log.Warn("builtin_skill_seed_failed", "err", err.Error())
			return
		}
		if _, err := s.Skills.Approve(manifest.ID); err != nil {
			s.Log.Warn("builtin_skill_approve_failed", "err", err.Error())
			return
		}
		s.Toggles.SetSkillContent(manifest.ID, skills.Get("workflow-api"))
		s.Toggles.SetSkillEnabled(manifest.ID, true)
		return
	}
	if existing.Manifest.Source != manifest.Source {
		// Same id, but the user's own skill: never overwrite it.
		s.Log.Info("builtin_skill_shadowed_by_user", "id", manifest.ID,
			"source", existing.Manifest.Source)
		return
	}
	if existing.Status == skill.StatusRejected {
		// The user said no; a restart must not undo that.
		s.Log.Info("builtin_skill_rejected_kept", "id", manifest.ID)
		return
	}
	// Existing builtin: pick up a shipped content update, but do
	// not re-approve — Update flips an approved skill whose hash
	// changed to needs_review, and a human re-approves it. The
	// enabled toggle is the user's and stays as they left it.
	if _, err := s.Skills.Update(manifest, content); err != nil {
		s.Log.Warn("builtin_skill_update_failed", "err", err.Error())
		return
	}
	s.Toggles.SetSkillContent(manifest.ID, skills.Get("workflow-api"))
}
