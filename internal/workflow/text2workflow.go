package workflow

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Text-to-Workflow (P1-10): one sentence -> pick a template, fill
// slots, show a human preview. Nothing executes from here: a Draft
// always requires explicit user confirmation, and a model-authored
// restricted draft must pass schema + permission checks.

type Draft struct {
	TemplateID string         `json:"template_id,omitempty"`
	Params     map[string]any `json:"params,omitempty"`
	Missing    []Param        `json:"missing,omitempty"`
	Workflow   *Workflow      `json:"workflow,omitempty"` // nil until slots complete
	Preview    string         `json:"preview"`
	// NeedsConfirmation is always true: preview first, run only after
	// the user confirms.
	NeedsConfirmation bool `json:"needs_confirmation"`
	// Alternatives lists other plausible templates (id + score).
	Alternatives []TemplateMatch `json:"alternatives,omitempty"`
}

type TemplateMatch struct {
	TemplateID string `json:"template_id"`
	Name       string `json:"name"`
	Score      int    `json:"score"`
}

var (
	urlPattern    = regexp.MustCompile(`https?://[^\s"'<>，。；]+`)
	quotedPattern = regexp.MustCompile(`[「『"“]([^」』"”]{1,200})[」』"”]`)
	pathPattern   = regexp.MustCompile(`(?:[A-Za-z]:\\[^\s"'<>]+|(?:\./|\.\./|/)[^\s"'<>，。；]+)`)
)

// MatchTemplates scores templates against an utterance by keyword hits.
func MatchTemplates(store *TemplateStore, utterance string) []TemplateMatch {
	lower := strings.ToLower(utterance)
	var matches []TemplateMatch
	for _, t := range store.List() {
		score := 0
		for _, kw := range t.Keywords {
			if kw != "" && strings.Contains(lower, strings.ToLower(kw)) {
				score += len([]rune(kw))
			}
		}
		if strings.Contains(lower, strings.ToLower(t.Name)) {
			score += len([]rune(t.Name))
		}
		if score > 0 {
			matches = append(matches, TemplateMatch{TemplateID: t.ID, Name: t.Name, Score: score})
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].Score != matches[j].Score {
			return matches[i].Score > matches[j].Score
		}
		return matches[i].TemplateID < matches[j].TemplateID
	})
	return matches
}

// DraftFromText picks the best template, extracts obvious slots
// (URL / quoted topic / path) from the sentence, merges caller-supplied
// slots, and returns a preview draft. If no template matches, the
// draft is empty with guidance — the caller may then ask the model
// for a restricted draft (ParseRestrictedDraft).
func DraftFromText(store *TemplateStore, utterance string, slots map[string]any) (*Draft, error) {
	if strings.TrimSpace(utterance) == "" {
		return nil, fmt.Errorf("workflow: utterance is empty")
	}
	matches := MatchTemplates(store, utterance)
	if len(matches) == 0 {
		return &Draft{
			Preview:           "没有匹配到现成模板。可以换个说法，或让模型起草一个受限工作流（需过结构与权限检查后由你确认）。",
			NeedsConfirmation: true,
		}, nil
	}
	t, _ := store.Get(matches[0].TemplateID)
	params := extractSlots(t, utterance)
	for k, v := range slots {
		params[k] = v
	}
	draft := &Draft{
		TemplateID:        t.ID,
		Params:            params,
		Missing:           t.MissingParams(params),
		NeedsConfirmation: true,
	}
	if len(matches) > 1 {
		draft.Alternatives = matches[1:]
	}
	if len(draft.Missing) > 0 {
		var names []string
		for _, p := range draft.Missing {
			names = append(names, p.Label)
		}
		draft.Preview = fmt.Sprintf("匹配到模板「%s」，还缺：%s。补齐后会生成完整预览，确认后才执行。",
			t.Name, strings.Join(names, "、"))
		return draft, nil
	}
	wf, err := t.Instantiate("draft-"+t.ID, params)
	if err != nil {
		return nil, err
	}
	draft.Workflow = wf
	draft.Preview = HumanPreview(wf) + "\n（预览而已，确认后才执行）"
	return draft, nil
}

// extractSlots pulls obvious values from the sentence into declared
// params by type: first URL -> url param, first quoted span -> first
// required string param, first path -> path param.
func extractSlots(t *Template, utterance string) map[string]any {
	params := map[string]any{}
	url := urlPattern.FindString(utterance)
	quoted := ""
	if m := quotedPattern.FindStringSubmatch(utterance); m != nil {
		quoted = m[1]
	}
	path := pathPattern.FindString(utterance)
	for _, p := range t.Params {
		switch p.Type {
		case "url":
			if url != "" {
				params[p.Name] = url
			}
		case "path":
			if path != "" {
				params[p.Name] = path
			}
		case "string":
			if quoted != "" {
				if _, taken := params[p.Name]; !taken {
					params[p.Name] = quoted
					quoted = "" // only the first string slot
				}
			}
		case "enum":
			for _, e := range p.Enum {
				if strings.Contains(utterance, e) {
					params[p.Name] = e
					break
				}
			}
		}
	}
	return params
}

// ParseRestrictedDraft validates a model-authored workflow draft when
// no template fits (P1-10): strict schema, node cap, no destructive
// nodes, external/write nodes flagged for approval in the preview.
// The result still requires user confirmation before execution.
func ParseRestrictedDraft(raw []byte) (*Draft, error) {
	wf, err := ParseWorkflow(raw)
	if err != nil {
		return nil, err
	}
	for _, n := range wf.Nodes {
		if n.EffectiveSideEffect() == SideEffectDestructive {
			return nil, fmt.Errorf("workflow: restricted draft node %s is destructive; refused", n.ID)
		}
		for _, p := range n.Permissions {
			if p == "destructive" {
				return nil, fmt.Errorf("workflow: restricted draft node %s requests destructive permission; refused", n.ID)
			}
		}
	}
	return &Draft{
		Workflow:          wf,
		Preview:           HumanPreview(wf) + "\n（模型起草的受限工作流，确认后才执行）",
		NeedsConfirmation: true,
	}, nil
}
