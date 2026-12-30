// Package skills holds factory skills shipped with Lever, one
// directory per skill (skills/<id>/SKILL.md). The disk copy next
// to the executable wins over the embedded one, so users can edit
// a skill without rebuilding.
package skills

import (
	"embed"
	"lever/internal/infrastructure/env"
	"os"
	"path/filepath"
	"strings"
)

//go:embed */SKILL.md
var embedded embed.FS

// Get returns skills/<id>/SKILL.md content: $LEVER_SKILLS_DIR,
// ./skills, then next to the executable; embedded fallback.
func Get(id string) string {
	rel := filepath.Join(id, "SKILL.md")
	var roots []string
	if d := env.Get(env.LeverSkillsDir); d != "" {
		roots = append(roots, d)
	}
	roots = append(roots, "skills")
	if exe, err := os.Executable(); err == nil {
		roots = append(roots, filepath.Join(filepath.Dir(exe), "skills"))
	}
	for _, r := range roots {
		if b, err := os.ReadFile(filepath.Join(r, rel)); err == nil && len(strings.TrimSpace(string(b))) > 0 {
			return string(b)
		}
	}
	b, _ := embedded.ReadFile(id + "/SKILL.md")
	return string(b)
}
