package workflow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Template is a parameterized DAG (P1-04). Node string fields may
// contain {{param.name}} placeholders filled at instantiation;
// {{node.output}} bindings pass through untouched for the executor.
type Template struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Keywords    []string `json:"keywords,omitempty"` // Text-to-Workflow matching
	Params      []Param  `json:"params,omitempty"`
	Nodes       []Node   `json:"nodes"`
	// Edges carry typed-port handles (kind/sourceHandle/targetHandle)
	// for the canvas; execution order still comes from depends_on.
	Edges []map[string]any `json:"edges,omitempty"`
}

// Param is one template slot.
type Param struct {
	Name        string   `json:"name"`
	Label       string   `json:"label"`
	Type        string   `json:"type"` // string | int | bool | enum | path | url
	Required    bool     `json:"required,omitempty"`
	Default     any      `json:"default,omitempty"`
	Enum        []string `json:"enum,omitempty"`
	Description string   `json:"description,omitempty"`
}

var paramPattern = regexp.MustCompile(`\{\{\s*param\.([A-Za-z][A-Za-z0-9_]*)\s*\}\}`)

// Validate checks the template itself: params well-formed, every
// {{param.x}} placeholder declared, and the DAG valid once required
// params are given placeholder values.
func (t *Template) Validate() error {
	if !presetPattern.MatchString(t.ID) {
		return fmt.Errorf("workflow: template id %q is malformed", t.ID)
	}
	if strings.TrimSpace(t.Name) == "" {
		return fmt.Errorf("workflow: template %s: name is required", t.ID)
	}
	declared := map[string]Param{}
	for _, p := range t.Params {
		if !varNamePattern.MatchString(p.Name) {
			return fmt.Errorf("workflow: template %s: param name %q is invalid", t.ID, p.Name)
		}
		if _, dup := declared[p.Name]; dup {
			return fmt.Errorf("workflow: template %s: duplicate param %q", t.ID, p.Name)
		}
		switch p.Type {
		case "string", "int", "bool", "path", "url":
		case "enum":
			if len(p.Enum) == 0 {
				return fmt.Errorf("workflow: template %s: enum param %q has no values", t.ID, p.Name)
			}
		default:
			return fmt.Errorf("workflow: template %s: param %q type %q unknown", t.ID, p.Name, p.Type)
		}
		declared[p.Name] = p
	}
	// Every placeholder must be declared.
	raw, _ := json.Marshal(t.Nodes)
	for _, m := range paramPattern.FindAllStringSubmatch(string(raw), -1) {
		if _, ok := declared[m[1]]; !ok {
			return fmt.Errorf("workflow: template %s: placeholder {{param.%s}} is not declared", t.ID, m[1])
		}
	}
	// Instantiate with dummy values to validate the DAG shape.
	dummy := map[string]any{}
	for _, p := range t.Params {
		switch p.Type {
		case "int":
			dummy[p.Name] = 1
		case "bool":
			dummy[p.Name] = true
		case "enum":
			dummy[p.Name] = p.Enum[0]
		case "url":
			dummy[p.Name] = "https://example.invalid/"
		case "path":
			dummy[p.Name] = "."
		default:
			dummy[p.Name] = "x"
		}
	}
	if _, err := t.Instantiate("validate-"+t.ID, dummy); err != nil {
		return fmt.Errorf("workflow: template %s does not instantiate: %w", t.ID, err)
	}
	return nil
}

// Instantiate fills params and returns a validated workflow. Missing
// required params, unknown params and enum/type violations are
// rejected; nothing is guessed.
func (t *Template) Instantiate(workflowID string, values map[string]any) (*Workflow, error) {
	declared := map[string]Param{}
	for _, p := range t.Params {
		declared[p.Name] = p
	}
	for name := range values {
		if _, ok := declared[name]; !ok {
			return nil, fmt.Errorf("workflow: template %s: unknown param %q", t.ID, name)
		}
	}
	filled := map[string]any{}
	for _, p := range t.Params {
		v, ok := values[p.Name]
		if !ok || v == nil || (p.Type != "bool" && fmt.Sprint(v) == "") {
			if p.Default != nil {
				v, ok = p.Default, true
			} else if p.Required {
				return nil, fmt.Errorf("workflow: template %s: param %q (%s) is required", t.ID, p.Name, p.Label)
			} else {
				continue
			}
		}
		cv, err := coerceParam(p, v)
		if err != nil {
			return nil, fmt.Errorf("workflow: template %s: %w", t.ID, err)
		}
		filled[p.Name] = cv
	}

	// Substitute via JSON round-trip so every string field is covered.
	raw, err := json.Marshal(t.Nodes)
	if err != nil {
		return nil, err
	}
	// Whole-string placeholders keep the param's JSON type (int/bool);
	// embedded placeholders are stringified.
	wholeString := regexp.MustCompile(`"\{\{\s*param\.([A-Za-z][A-Za-z0-9_]*)\s*\}\}"`)
	substituted := wholeString.ReplaceAllStringFunc(string(raw), func(m string) string {
		name := wholeString.FindStringSubmatch(m)[1]
		v, ok := filled[name]
		if !ok {
			return `""`
		}
		enc, _ := json.Marshal(v)
		return string(enc)
	})
	substituted = paramPattern.ReplaceAllStringFunc(substituted, func(m string) string {
		name := paramPattern.FindStringSubmatch(m)[1]
		v, ok := filled[name]
		if !ok {
			return "" // optional param left empty
		}
		// Inside a JSON string: escape the value as JSON string content.
		enc, _ := json.Marshal(fmt.Sprint(v))
		return string(enc[1 : len(enc)-1])
	})
	var nodes []Node
	dec := json.NewDecoder(bytes.NewReader([]byte(substituted)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&nodes); err != nil {
		return nil, fmt.Errorf("workflow: template %s: substitution broke node JSON: %w", t.ID, err)
	}
	wf := &Workflow{ID: workflowID, Title: t.Name, Template: t.ID, Nodes: nodes}
	if err := wf.Validate(); err != nil {
		return nil, err
	}
	return wf, nil
}

func coerceParam(p Param, v any) (any, error) {
	switch p.Type {
	case "int":
		switch n := v.(type) {
		case int:
			return n, nil
		case int64:
			return int(n), nil
		case float64:
			return int(n), nil
		case string:
			i, err := strconv.Atoi(strings.TrimSpace(n))
			if err != nil {
				return nil, fmt.Errorf("param %q must be an integer", p.Name)
			}
			return i, nil
		}
		return nil, fmt.Errorf("param %q must be an integer", p.Name)
	case "bool":
		switch b := v.(type) {
		case bool:
			return b, nil
		case string:
			switch strings.ToLower(strings.TrimSpace(b)) {
			case "true", "1", "yes":
				return true, nil
			case "false", "0", "no":
				return false, nil
			}
		}
		return nil, fmt.Errorf("param %q must be a boolean", p.Name)
	case "enum":
		s := fmt.Sprint(v)
		for _, e := range p.Enum {
			if e == s {
				return s, nil
			}
		}
		return nil, fmt.Errorf("param %q value %q not in {%s}", p.Name, s, strings.Join(p.Enum, ", "))
	case "url":
		s := strings.TrimSpace(fmt.Sprint(v))
		if !strings.HasPrefix(s, "https://") && !strings.HasPrefix(s, "http://") {
			return nil, fmt.Errorf("param %q must be an http(s) URL", p.Name)
		}
		return s, nil
	default: // string, path
		return fmt.Sprint(v), nil
	}
}

// MissingParams lists required params not supplied (for slot-filling UI).
func (t *Template) MissingParams(values map[string]any) []Param {
	var missing []Param
	for _, p := range t.Params {
		if !p.Required || p.Default != nil {
			continue
		}
		if v, ok := values[p.Name]; !ok || v == nil || fmt.Sprint(v) == "" {
			missing = append(missing, p)
		}
	}
	return missing
}

// HumanPreview renders a workflow as plain-language steps for user
// confirmation (P1-04/P1-10: 人话预览，确认后才执行）.
func HumanPreview(wf *Workflow) string {
	order, err := TopoSort(wf.Nodes)
	if err != nil {
		order = wf.Nodes
	}
	var b strings.Builder
	fmt.Fprintf(&b, "工作流「%s」共 %d 步：\n", wf.Title, len(order))
	for i, n := range order {
		fmt.Fprintf(&b, "%d. [%s] %s", i+1, nodeTypeLabel(n.Type), previewGoal(n))
		if n.EffectiveSideEffect() == SideEffectWrite {
			b.WriteString("（会写入文件，执行前需审批）")
		} else if n.EffectiveSideEffect() == SideEffectExternal {
			b.WriteString("（会访问外部服务，执行前需审批）")
		} else if n.EffectiveSideEffect() == SideEffectDestructive {
			b.WriteString("（破坏性操作，默认禁止自动执行）")
		}
		if n.Type == NodeApproval {
			b.WriteString("（在此停下等你确认，不占用模型）")
		}
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func previewGoal(n Node) string {
	if strings.TrimSpace(n.Goal) != "" {
		return n.Goal
	}
	if n.Preset != "" {
		return n.Preset
	}
	return string(n.Type)
}

func nodeTypeLabel(t NodeType) string {
	switch t {
	case NodeLLM:
		return "模型"
	case NodeTool:
		return "工具"
	case NodeSkill:
		return "技能"
	case NodeMCP:
		return "MCP"
	case NodeSearch:
		return "搜索"
	case NodeFetch:
		return "抓取"
	case NodeBrowser:
		return "浏览器"
	case NodeApproval:
		return "审批"
	case NodeMemory:
		return "记忆"
	case NodeFile:
		return "文件"
	}
	return string(t)
}

// TemplateStore loads and holds templates.
type TemplateStore struct {
	byID map[string]*Template
}

// NewTemplateStore validates and indexes templates.
func NewTemplateStore(templates []*Template) (*TemplateStore, error) {
	s := &TemplateStore{byID: map[string]*Template{}}
	for _, t := range templates {
		if err := t.Validate(); err != nil {
			return nil, err
		}
		if _, dup := s.byID[t.ID]; dup {
			return nil, fmt.Errorf("workflow: duplicate template id %q", t.ID)
		}
		s.byID[t.ID] = t
	}
	return s, nil
}

func (s *TemplateStore) Get(id string) (*Template, bool) {
	t, ok := s.byID[id]
	return t, ok
}

func (s *TemplateStore) List() []*Template {
	out := make([]*Template, 0, len(s.byID))
	for _, t := range s.byID {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// LoadTemplatesDir loads *.json templates from a directory.
func LoadTemplatesDir(dir string) (*TemplateStore, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var templates []*Template
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		t, err := ParseTemplate(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		templates = append(templates, t)
	}
	return NewTemplateStore(templates)
}

// LoadTemplatesFS loads *.json templates from an fs.FS (embed support).
func LoadTemplatesFS(fsys fs.FS, dir string) (*TemplateStore, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, err
	}
	var templates []*Template
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := fs.ReadFile(fsys, filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		t, err := ParseTemplate(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		templates = append(templates, t)
	}
	return NewTemplateStore(templates)
}

// ParseTemplate strictly decodes one template.
func ParseTemplate(raw []byte) (*Template, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var t Template
	if err := dec.Decode(&t); err != nil {
		return nil, fmt.Errorf("workflow: invalid template JSON: %w", err)
	}
	if err := t.Validate(); err != nil {
		return nil, err
	}
	return &t, nil
}

// TemplateLoadIssue is one non-fatal problem during
// LoadMergedTemplates: File is the override file name, or ""
// for the embedded set itself. The caller logs them; loading
// continues with what parsed (M9: the merge policy moved out
// of compose into the workflow module).
type TemplateLoadIssue struct {
	File string
	Err  error
}

// LoadMergedTemplates loads the embedded built-ins from fsys
// and overlays overrideDir/*.json by id (data-dir templates
// override/add). An embedded failure degrades to an empty
// store plus an issue; an unparsable override file is skipped
// with an issue; a missing override dir is fine.
func LoadMergedTemplates(fsys fs.FS, overrideDir string) (*TemplateStore, []TemplateLoadIssue) {
	var issues []TemplateLoadIssue
	store, err := LoadTemplatesFS(fsys, ".")
	if err != nil {
		issues = append(issues, TemplateLoadIssue{Err: err})
		store, _ = NewTemplateStore(nil)
	}
	entries, err := os.ReadDir(overrideDir)
	if err != nil {
		return store, issues
	}
	byID := map[string]*Template{}
	for _, t := range store.List() {
		byID[t.ID] = t
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(overrideDir, e.Name()))
		if err != nil {
			continue
		}
		t, err := ParseTemplate(raw)
		if err != nil {
			issues = append(issues, TemplateLoadIssue{File: e.Name(), Err: err})
			continue
		}
		byID[t.ID] = t
	}
	all := make([]*Template, 0, len(byID))
	for _, t := range byID {
		all = append(all, t)
	}
	if merged, err := NewTemplateStore(all); err == nil {
		store = merged
	}
	return store, issues
}
