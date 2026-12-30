package memory

import (
	"os"
	"sort"
	"strings"
	"unicode"
)

// Fragment is one memory snippet selected for injection into a
// sub-agent context.
type Fragment struct {
	Path     string `json:"path"`
	Category string `json:"category"`
	Text     string `json:"text"`
	Tokens   int    `json:"tokens"` // estimated
	Score    int    `json:"score"`
}

// EstimateTokens is a conservative estimate: each CJK rune ~1 token,
// ASCII words ~1.3 tokens, other runes ~0.5. Injection budgeting must
// err on the high side so a small model's context is never blown.
func EstimateTokens(s string) int {
	tokens := 0.0
	inWord := false
	for _, r := range s {
		switch {
		case unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) ||
			unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r):
			tokens++
			inWord = false
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if !inWord {
				tokens += 1.3
				inWord = true
			}
		default:
			tokens += 0.25
			inWord = false
		}
	}
	return int(tokens + 0.999)
}

var categoryPriority = map[string]int{
	"corrections": 50, "preferences": 40, "profile": 30,
	"projects": 20, "workflows": 10,
}

// Inject selects the most task-relevant fragments within budgetTokens.
// Corrections outrank preferences outrank profile; keyword overlap with
// the task breaks ties. The returned total never exceeds the budget;
// a zero/negative budget injects nothing (injection disabled).
func (s *Store) Inject(task string, budgetTokens int) ([]Fragment, int, error) {
	if budgetTokens <= 0 {
		return nil, 0, nil
	}
	entries, err := s.List()
	if err != nil {
		return nil, 0, err
	}
	keywords := keywordsOf(task)
	var frags []Fragment
	for _, e := range entries {
		raw, err := os.ReadFile(s.abs(e.Path))
		if err != nil {
			continue
		}
		for _, para := range paragraphs(string(raw)) {
			score := categoryPriority[e.Category]
			lower := strings.ToLower(para)
			hits := 0
			for _, kw := range keywords {
				if strings.Contains(lower, kw) {
					hits++
				}
			}
			score += hits * 100
			// With a task description, unrelated low-priority bulk
			// (projects/workflows with zero hits) is skipped entirely.
			if task != "" && hits == 0 &&
				(e.Category == "projects" || e.Category == "workflows") {
				continue
			}
			frags = append(frags, Fragment{
				Path: e.Path, Category: e.Category, Text: para,
				Tokens: EstimateTokens(para), Score: score,
			})
		}
	}
	sort.SliceStable(frags, func(i, j int) bool {
		if frags[i].Score != frags[j].Score {
			return frags[i].Score > frags[j].Score
		}
		return frags[i].Tokens < frags[j].Tokens
	})
	var out []Fragment
	used := 0
	for _, f := range frags {
		if used+f.Tokens > budgetTokens {
			continue // a smaller later fragment may still fit
		}
		out = append(out, f)
		used += f.Tokens
	}
	return out, used, nil
}

// RenderInjection formats fragments as a context block with provenance,
// so the sub-agent (and the UI timeline) can see what was injected.
func RenderInjection(frags []Fragment) string {
	if len(frags) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("[long-term memory]\n")
	for _, f := range frags {
		b.WriteString("- (")
		b.WriteString(f.Path)
		b.WriteString(") ")
		b.WriteString(oneLine(f.Text))
		b.WriteByte('\n')
	}
	return b.String()
}

func paragraphs(content string) []string {
	var out []string
	for _, block := range strings.Split(content, "\n\n") {
		block = strings.TrimSpace(block)
		// Drop heading lines only; a heading followed by bullets in
		// the same block must not discard the bullets.
		var kept []string
		for _, l := range strings.Split(block, "\n") {
			if strings.HasPrefix(strings.TrimSpace(l), "#") {
				continue
			}
			kept = append(kept, l)
		}
		block = strings.TrimSpace(strings.Join(kept, "\n"))
		if block == "" {
			continue
		}
		// Bullet lists: each bullet is its own fragment.
		lines := strings.Split(block, "\n")
		bullets := 0
		for _, l := range lines {
			if strings.HasPrefix(strings.TrimSpace(l), "- ") {
				bullets++
			}
		}
		if bullets > 1 {
			for _, l := range lines {
				l = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "- "))
				if l != "" {
					out = append(out, l)
				}
			}
			continue
		}
		out = append(out, oneLine(strings.TrimPrefix(block, "- ")))
	}
	return out
}

func keywordsOf(task string) []string {
	seen := map[string]bool{}
	var out []string
	for _, w := range strings.FieldsFunc(strings.ToLower(task), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if len([]rune(w)) >= 2 && !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	// CJK runs have no spaces: add bigrams so overlap still works.
	runes := []rune(task)
	for i := 0; i+1 < len(runes); i++ {
		if unicode.Is(unicode.Han, runes[i]) && unicode.Is(unicode.Han, runes[i+1]) {
			bi := string(runes[i : i+2])
			if !seen[bi] {
				seen[bi] = true
				out = append(out, bi)
			}
		}
	}
	return out
}
