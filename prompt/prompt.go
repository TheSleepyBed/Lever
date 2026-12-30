// Package prompt holds every main-agent / sub-agent Markdown
// prompt in the repository-root prompt/ folder, so the owner can
// review and edit them in one place.
//
// Resolution order in Get: $LEVER_PROMPT_DIR/<name>, then
// ./prompt/<name> (working directory), then <exe-dir>/prompt/<name>,
// then the copy embedded at build time. Editing a file in prompt/
// therefore takes effect on the next call without recompiling;
// deleting it falls back to the embedded factory version.
package prompt

import (
	"embed"
	"lever/internal/infrastructure/env"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

//go:embed *.md
var embedded embed.FS

type cacheEntry struct {
	text string
	path string
	mod  time.Time
	size int64
}

var (
	mu    sync.Mutex
	cache = map[string]cacheEntry{}
)

// diskCandidates lists where an editable copy may live.
func diskCandidates(name string) []string {
	var out []string
	if dir := env.Get(env.LeverPromptDir); dir != "" {
		out = append(out, filepath.Join(dir, name))
	}
	out = append(out, filepath.Join("prompt", name))
	if exe, err := os.Executable(); err == nil {
		out = append(out, filepath.Join(filepath.Dir(exe), "prompt", name))
	}
	return out
}

// Get returns the prompt text for name (e.g. "main-agent.md"),
// trimmed of trailing whitespace. Unknown names return "".
func Get(name string) string {
	name = filepath.Base(name)
	for _, path := range diskCandidates(name) {
		st, err := os.Stat(path)
		if err != nil || st.IsDir() {
			continue
		}
		mu.Lock()
		if hit, ok := cache[name]; ok && hit.path == path &&
			hit.mod.Equal(st.ModTime()) && hit.size == st.Size() {
			mu.Unlock()
			return hit.text
		}
		mu.Unlock()
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		text := strings.TrimRight(string(raw), " \t\r\n")
		if text == "" {
			continue
		}
		mu.Lock()
		cache[name] = cacheEntry{text: text, path: path, mod: st.ModTime(), size: st.Size()}
		mu.Unlock()
		return text
	}
	raw, err := embedded.ReadFile(name)
	if err != nil {
		return ""
	}
	return strings.TrimRight(string(raw), " \t\r\n")
}

// Render substitutes {{key}} placeholders in a prompt template.
func Render(name string, vars map[string]string) string {
	text := Get(name)
	for k, v := range vars {
		text = strings.ReplaceAll(text, "{{"+k+"}}", v)
	}
	return text
}
