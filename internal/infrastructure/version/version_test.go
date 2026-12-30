package version

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The human-facing version copies must match the single source.
// Historical documents (docs/fixes, docs/reviews, HANDOVER) are
// records, not copies, and are deliberately not checked.
func TestVersionCopiesInSync(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	copies := []struct {
		file string
		want string
	}{
		{"README.md", "**" + Version + "**"},
		{"README.md", "lever-windows-" + Version + ".zip"},
		{"README.md", "lever-linux-" + Version + ".zip"},
		{"README.zh-CN.md", "**" + Version + "**"},
		{"README.zh-CN.md", "scripts/package.sh " + Version},
		{filepath.Join("frontend-src", "package.json"), `"version":"` + Semver + `"`},
		{filepath.Join("docs", "RELEASE_NOTES.md"), "# Lever " + Version},
		{filepath.Join(".github", "workflows", "release.yml"), `default: "` + Version + `"`},
		{filepath.Join("scripts", "package.sh"), "scripts/package.sh " + Version},
	}
	for _, c := range copies {
		raw, err := os.ReadFile(filepath.Join(root, c.file))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), c.want) {
			t.Errorf("%s does not contain %q (version.Version=%s)", c.file, c.want, Version)
		}
	}
	// package-lock.json carries the frontend version twice.
	raw, err := os.ReadFile(filepath.Join(root, "frontend-src", "package-lock.json"))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(raw), `"version": "`+Semver+`"`); n < 2 {
		t.Errorf("package-lock.json has %d %q entries, want >= 2", n, Semver)
	}
	if !strings.HasPrefix(Version, "v") || Semver != strings.TrimPrefix(Version, "v")+".0" {
		t.Errorf("Version %q / Semver %q inconsistent", Version, Semver)
	}
}
