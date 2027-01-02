package capabilities

// Factory skills (出厂内置): registered + approved + enabled on
// first boot so main/sub agents can proactively load them. Only the
// first boot auto-approves: a skill the user rejected, or a same-id
// skill the user registered themselves, is never overwritten or
// re-approved by a later boot, and a shipped content update to an
// existing builtin goes back through human review instead of
// silently inheriting approval (R04-23). A user who toggles one off
// keeps it off. Each skill seeds independently: one failure or
// user-shadowed id never blocks the rest.

import (
	"lever/internal/tools/skill"
	"lever/skills"
)

// builtinSkills is the factory set: workflow-api plus the Browser
// 2.0 Phase 6 skills (browser core + on-demand task skills that
// depend on it). Content lives in skills/<id>/SKILL.md (embedded,
// disk copy wins); only metadata is declared here.
func builtinSkills() []skill.Manifest {
	return []skill.Manifest{
		{
			ID: "workflow-api", Name: "Workflow API Canvas Control", Version: "1.0.0",
			Description:  "Proactive trigger: use the API to view/edit/run workflow canvas nodes, fill parameters, and check errors and missing pieces. Callable by both the main agent and sub-agents.",
			Capabilities: []string{"workflow.canvas"},
			Permissions:  []string{"read_only"},
			Source:       "builtin:skills/workflow-api/SKILL.md",
		},
		{
			ID: "browser", Name: "Browser", Version: "1.0.0",
			Description:  "Proactive trigger: operate web pages with the browser_* tools — sessions/ownership, observe-act-verify, stale refs, approvals, human handoff, untrusted page content.",
			Capabilities: []string{"browser.operate"},
			Permissions:  []string{"browser"},
			Source:       "builtin:skills/browser/SKILL.md",
		},
		{
			ID: "web-research", Name: "Web Research", Version: "1.0.0",
			Description:  "Proactive trigger: research a question on the web — search strategy, source evaluation, cross-checking, evidence with citations.",
			Capabilities: []string{"web.research"},
			Permissions:  []string{"browser", "search", "fetch"},
			Dependencies: []string{"browser"},
			Source:       "builtin:skills/web-research/SKILL.md",
		},
		{
			ID: "web-form", Name: "Web Form", Version: "1.0.0",
			Description:  "Proactive trigger: fill and submit web forms — inspect fields, validate, submit once, verify confirmation, hand sensitive fields to the user.",
			Capabilities: []string{"web.form"},
			Permissions:  []string{"browser"},
			Dependencies: []string{"browser"},
			Source:       "builtin:skills/web-form/SKILL.md",
		},
		{
			ID: "web-extraction", Name: "Web Extraction", Version: "1.0.0",
			Description:  "Proactive trigger: extract structured records from pages/listings — pagination, deduplication, per-record source URLs.",
			Capabilities: []string{"web.extraction"},
			Permissions:  []string{"browser", "fetch"},
			Dependencies: []string{"browser"},
			Source:       "builtin:skills/web-extraction/SKILL.md",
		},
		{
			ID: "file-download", Name: "File Download", Version: "1.0.0",
			Description:  "Proactive trigger: download files through the browser — approval, verify the download record, controlled-directory path discipline.",
			Capabilities: []string{"file.download"},
			Permissions:  []string{"browser", "file_read"},
			Dependencies: []string{"browser"},
			Source:       "builtin:skills/file-download/SKILL.md",
		},
	}
}

func (s *Syncer) SeedBuiltinSkills() {
	for _, manifest := range builtinSkills() {
		s.seedBuiltinSkill(manifest)
	}
}

func (s *Syncer) seedBuiltinSkill(manifest skill.Manifest) {
	content := []byte(skills.Get(manifest.ID))
	if len(content) == 0 {
		s.Log.Warn("builtin_skill_seed_failed", "id", manifest.ID,
			"err", "empty embedded content")
		return
	}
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
			s.Log.Warn("builtin_skill_seed_failed", "id", manifest.ID, "err", err.Error())
			return
		}
		if _, err := s.Skills.Approve(manifest.ID); err != nil {
			s.Log.Warn("builtin_skill_approve_failed", "id", manifest.ID, "err", err.Error())
			return
		}
		s.Toggles.SetSkillContent(manifest.ID, string(content))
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
		s.Log.Warn("builtin_skill_update_failed", "id", manifest.ID, "err", err.Error())
		return
	}
	s.Toggles.SetSkillContent(manifest.ID, string(content))
}
