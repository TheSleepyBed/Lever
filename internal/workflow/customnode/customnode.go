// Package customnode defines user/agent-defined custom workflow
// nodes: a named definition with declared input fields, declared
// output ports, optional typed parameters and one execution kind
// (prompt | code | http | agent | template | subgraph).
//
// A definition is registered once (persisted in
// dataDir/custom-nodes.json, atomic 0600 writes like recipes.json),
// then appears in the canvas node library. Dragging it onto the
// canvas instantiates a node of type "custom" whose preset is the
// definition id and whose config carries a hash-pinned snapshot of
// the definition (config.custom_definition + config.custom_hash),
// so a saved recipe keeps executing exactly what was approved even
// if the library entry is later edited or deleted. A node may also
// reference a definition by id only (config.custom_node_id); the
// executor then loads the current library entry.
//
// Execution itself is delegated to the existing llm/code/http
// handlers (internal/workflow/handlers), so approval, SSRF and
// sandbox rules
// are inherited, never re-implemented here. This package only owns
// the definition schema, validation and persistence; its only
// internal dependencies are infrastructure leaves
// (errcode/jsonstore, ADR-0011).
package customnode

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"lever/internal/infrastructure/errcode"
	"lever/internal/infrastructure/jsonstore"
)

// Execution kinds. Exactly one per definition.
const (
	KindPrompt   = "prompt"   // rendered prompt -> llm handler (model lease)
	KindCode     = "code"     // python/javascript -> code handler (L3 approval)
	KindHTTP     = "http"     // HTTP request -> http handler (L3, SSRF-guarded)
	KindAgent    = "agent"    // rendered task template -> dispatch handler (sub-agent)
	KindTemplate = "template" // rendered prompt template -> direct output, no model
	KindSubgraph = "subgraph" // packaged inner workflow -> subgraph executor (L3)
)

// Input field types.
const (
	InputText    = "text"
	InputNumber  = "number"
	InputBoolean = "boolean"
	InputJSON    = "json"
)

// Param types (declared node parameters, filled on the canvas).
const (
	ParamText    = "text"
	ParamNumber  = "number"
	ParamBoolean = "boolean"
	ParamSelect  = "select"
)

// Categories a definition may declare for the node library. Empty
// means CategoryCustom (kept empty on old definitions so their
// canonical hash does not change).
const (
	CategoryTrigger   = "trigger"
	CategoryReasoning = "reasoning"
	CategoryControl   = "control"
	CategoryData      = "data"
	CategoryExecution = "execution"
	CategoryStorage   = "storage"
	CategoryCustom    = "custom"
)

var validCategories = map[string]bool{
	CategoryTrigger: true, CategoryReasoning: true, CategoryControl: true,
	CategoryData: true, CategoryExecution: true, CategoryStorage: true,
	CategoryCustom: true,
}

// Port kinds: the typed-port vocabulary shared with canvas edges.
// Empty means PortKindText (kept empty on old definitions so their
// canonical hash does not change).
const (
	PortKindEnvelope = "envelope"
	PortKindText     = "text"
	PortKindImage    = "image"
	PortKindFile     = "file"
	PortKindURL      = "url"
	PortKindJSON     = "json"
	PortKindCode     = "code"
	PortKindApproval = "approval"
	PortKindTool     = "tool"
)

var validPortKinds = map[string]bool{
	PortKindEnvelope: true, PortKindText: true, PortKindImage: true,
	PortKindFile: true, PortKindURL: true, PortKindJSON: true,
	PortKindCode: true, PortKindApproval: true, PortKindTool: true,
}

const (
	FileName         = "custom-nodes.json"
	MaxDefinitions   = 200
	MaxInputs        = 32
	MaxOutputs       = 16
	MaxParams        = 32
	MaxParamOptions  = 64
	MaxNameRunes     = 80
	MaxDescRunes     = 500
	MaxIconRunes     = 32
	MaxPromptBytes   = 32 << 10
	MaxCodeBytes     = 64 << 10
	MaxBodyBytes     = 64 << 10
	MaxHeaderCount   = 32
	MaxTimeoutMs     = 30 * 60 * 1000 // matches workflow.MaxTimeoutMs
	MaxRetries       = 5
	MaxWorkflowBytes = 256 << 10 // marshaled execution.workflow cap
	MaxWorkflowNodes = 64        // matches workflow.MaxNodesPerWorkflow
	MaxWorkflowEdges = 256
	MaxWorkflowDefs  = 32 // custom_nodes bundled in one package
	MaxSubgraphDepth = 3  // package-in-package nesting (mirrors loop depth)
	fileVersion      = 1
	defaultColor     = "#00897b"
)

// Field is one declared input. Name is the variable name used in
// prompt {{name}} placeholders, code stdin JSON and http
// {{name}} substitution in url/body.
type Field struct {
	Name        string `json:"name"`
	Label       string `json:"label,omitempty"`
	Type        string `json:"type,omitempty"` // text|number|boolean|json (default text)
	Required    bool   `json:"required,omitempty"`
	Default     any    `json:"default,omitempty"`
	Description string `json:"description,omitempty"`
	// Kind is the canvas port type (envelope|text|image|file|url|
	// json|code|approval|tool); empty = text. Type above stays the
	// value-coercion type for compatibility.
	Kind string `json:"kind,omitempty"`
}

// EffectiveKind returns the port kind, defaulting empty to text.
func (f Field) EffectiveKind() string {
	if f.Kind == "" {
		return PortKindText
	}
	return f.Kind
}

// Port is one declared output port. The count of ports is
// len(Outputs); each becomes a source handle on the canvas and a
// key in the result envelope data (bind downstream with
// {{node_id.data.<port>}}).
type Port struct {
	Name  string `json:"name"`
	Label string `json:"label,omitempty"`
	Type  string `json:"type,omitempty"` // advisory: text|number|boolean|json
	// Kind is the canvas port type (see Field.Kind); empty = text.
	Kind string `json:"kind,omitempty"`
}

// EffectiveKind returns the port kind, defaulting empty to text.
func (p Port) EffectiveKind() string {
	if p.Kind == "" {
		return PortKindText
	}
	return p.Kind
}

// Param is one declared node parameter: a typed knob the canvas
// renders in the node's parameter panel and the user fills per
// instance (config.params). Values are referenced as {{param.name}}
// in templates and injected alongside inputs at execution.
type Param struct {
	Name        string   `json:"name"`
	Label       string   `json:"label,omitempty"`
	Type        string   `json:"type,omitempty"` // text|number|boolean|select (default text)
	Required    bool     `json:"required,omitempty"`
	Default     any      `json:"default,omitempty"`
	Description string   `json:"description,omitempty"`
	Options     []string `json:"options,omitempty"` // select only, non-empty
}

// Execution is the single execution method of a definition. Only
// the fields of the chosen kind are meaningful; the rest must be
// empty (validated, so a definition cannot smuggle a second,
// unreviewed payload).
type Execution struct {
	Kind string `json:"kind"` // prompt|code|http|agent|template|subgraph
	// prompt / agent / template: Prompt is the template text
	// ({{field}} and {{param.x}} placeholders). Role applies to
	// prompt and agent only (default researcher).
	Prompt string `json:"prompt,omitempty"`
	Role   string `json:"role,omitempty"`
	// code
	Language string `json:"language,omitempty"` // python|javascript
	Code     string `json:"code,omitempty"`
	// http
	Method  string            `json:"method,omitempty"` // default GET
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    string            `json:"body,omitempty"`
	// subgraph: the packaged inner workflow.
	Workflow *SubWorkflow `json:"workflow,omitempty"`
}

// SubWorkflow is a packaged canvas/recipe-shaped workflow carried
// by a subgraph (package) definition: inner nodes and edges in the
// same shape as a loop container's config.subgraph, plus the
// custom definitions the inner nodes use (registered for review
// alongside the package on import).
type SubWorkflow struct {
	Nodes       []map[string]any `json:"nodes"`
	Edges       []map[string]any `json:"edges,omitempty"`
	CustomNodes []Definition     `json:"custom_nodes,omitempty"`
}

// Definition is one registered custom node type.
type Definition struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Color       string `json:"color,omitempty"`
	// Category groups the node in the library (trigger|reasoning|
	// control|data|execution|storage|custom); empty = custom.
	Category string `json:"category,omitempty"`
	// Icon is a short library glyph (emoji or icon name), optional.
	Icon    string  `json:"icon,omitempty"`
	Inputs  []Field `json:"inputs"`
	Outputs []Port  `json:"outputs"`
	// Params are the declared per-instance parameters
	// (config.params on the canvas node).
	Params    []Param   `json:"params,omitempty"`
	Execution Execution `json:"execution"`
	// TimeoutMs bounds one execution attempt (0 = no extra bound
	// beyond the delegate's own); Retries re-runs a failed attempt
	// up to this many times (approval waits never retry).
	TimeoutMs    int       `json:"timeout_ms,omitempty"`
	Retries      int       `json:"retries,omitempty"`
	CreatedBy    string    `json:"created_by,omitempty"` // "user" | "agent" (provenance only)
	Version      int       `json:"version"`
	Hash         string    `json:"hash"`                    // sha256 of the canonical definition (see ComputeHash)
	ApprovedHash string    `json:"approved_hash,omitempty"` // server-locked at owner approval; empty = pending
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// ValidationError carries a stable machine-readable code for the API.
// ValidationError: Msg is English (model-facing; the agent
// registers custom nodes via the API and self-repairs from these
// errors), UserMsg is the Chinese wording for the UI.
type ValidationError struct{ Code, Msg, UserMsg string }

func (e *ValidationError) Error() string { return e.Msg }

var (
	ErrNotFound = errors.New("custom node not found")
	ErrConflict = errors.New("custom node conflict")
)

// verr builds a ValidationError from paired English/Chinese
// formats sharing the same args.
func verr(code, formatEN, formatZH string, args ...any) error {
	return &ValidationError{Code: code,
		Msg: fmt.Sprintf(formatEN, args...), UserMsg: fmt.Sprintf(formatZH, args...)}
}

var (
	// idPattern: caller-chosen ids (agent-friendly slugs). Server
	// generated ids are cn_<32 hex> and also match.
	idPattern    = regexp.MustCompile(`^[a-z][a-z0-9_-]{1,63}$`)
	fieldPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)
	colorPattern = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
	// secretHeaderRE: credentials must not be baked into a
	// definition — it is persisted, snapshotted into recipes and
	// shown in the library. Fail at registration, not at export.
	secretHeaderRE = regexp.MustCompile(`(?i)(authorization|cookie|api[_-]?key|access[_-]?key|secret|token|password|credential)`)
)

// reservedInputNames are runtime-injected input keys; a declared
// field must never shadow them.
var reservedInputNames = map[string]bool{
	"approved": true, "objective": true, "prompt": true,
	"output": true, "summary": true, "status": true,
}

var validRoles = map[string]bool{
	"researcher": true, "analyst": true, "coder": true, "reviewer": true,
	"planner": true, "operator": true, "writer": true,
}

var validMethods = map[string]bool{
	"GET": true, "POST": true, "PUT": true, "PATCH": true,
	"DELETE": true, "HEAD": true,
}

// UnmarshalJSON accepts the agent-friendly shorthands
// inputs:["text", ...] and outputs:["result", ...] alongside the
// full object forms, normalizing both to objects.
func (d *Definition) UnmarshalJSON(raw []byte) error {
	type alias Definition
	aux := &struct {
		Inputs  []json.RawMessage `json:"inputs"`
		Outputs []json.RawMessage `json:"outputs"`
		*alias
	}{alias: (*alias)(d)}
	if err := json.Unmarshal(raw, aux); err != nil {
		return err
	}
	d.Inputs = nil
	for _, item := range aux.Inputs {
		var name string
		if json.Unmarshal(item, &name) == nil {
			d.Inputs = append(d.Inputs, Field{Name: name})
			continue
		}
		var f Field
		if err := json.Unmarshal(item, &f); err != nil {
			return fmt.Errorf("inputs entry %s is neither a name nor a field object", item)
		}
		d.Inputs = append(d.Inputs, f)
	}
	d.Outputs = nil
	for _, item := range aux.Outputs {
		var name string
		if json.Unmarshal(item, &name) == nil {
			d.Outputs = append(d.Outputs, Port{Name: name})
			continue
		}
		var p Port
		if err := json.Unmarshal(item, &p); err != nil {
			return fmt.Errorf("outputs entry %s is neither a name nor a port object", item)
		}
		d.Outputs = append(d.Outputs, p)
	}
	return nil
}

// Normalize fills defaults in place (types, method, color, slices).
// Call before Validate; both are idempotent.
func (d *Definition) Normalize() {
	d.ID = strings.TrimSpace(d.ID)
	d.Name = strings.TrimSpace(d.Name)
	d.Description = strings.TrimSpace(d.Description)
	d.Category = strings.ToLower(strings.TrimSpace(d.Category))
	d.Icon = strings.TrimSpace(d.Icon)
	if d.Color == "" {
		d.Color = defaultColor
	}
	if d.Inputs == nil {
		d.Inputs = []Field{}
	}
	for i := range d.Inputs {
		d.Inputs[i].Name = strings.TrimSpace(d.Inputs[i].Name)
		d.Inputs[i].Kind = strings.ToLower(strings.TrimSpace(d.Inputs[i].Kind))
		if d.Inputs[i].Type == "" {
			d.Inputs[i].Type = InputText
		}
	}
	if d.Outputs == nil {
		d.Outputs = []Port{}
	}
	for i := range d.Outputs {
		d.Outputs[i].Name = strings.TrimSpace(d.Outputs[i].Name)
		d.Outputs[i].Kind = strings.ToLower(strings.TrimSpace(d.Outputs[i].Kind))
		if d.Outputs[i].Type == "" {
			d.Outputs[i].Type = InputText
		}
	}
	for i := range d.Params {
		d.Params[i].Name = strings.TrimSpace(d.Params[i].Name)
		d.Params[i].Type = strings.ToLower(strings.TrimSpace(d.Params[i].Type))
		if d.Params[i].Type == "" {
			d.Params[i].Type = ParamText
		}
	}
	ex := &d.Execution
	ex.Kind = strings.ToLower(strings.TrimSpace(ex.Kind))
	ex.Language = strings.ToLower(strings.TrimSpace(ex.Language))
	ex.Method = strings.ToUpper(strings.TrimSpace(ex.Method))
	ex.Role = strings.ToLower(strings.TrimSpace(ex.Role))
	if ex.Kind == KindHTTP && ex.Method == "" {
		ex.Method = "GET"
	}
	if (ex.Kind == KindPrompt || ex.Kind == KindAgent) && ex.Role == "" {
		ex.Role = "researcher"
	}
	if ex.Workflow != nil {
		for i := range ex.Workflow.CustomNodes {
			ex.Workflow.CustomNodes[i].Normalize()
		}
	}
	// Category/kind/timeout/retries defaults are deliberately NOT
	// filled in: empty/zero must stay empty so a pre-v0.31
	// definition's canonical hash is unchanged.
}

// Validate checks the definition contract. It assumes Normalize ran
// (defaults filled) but does not depend on server fields
// (version/hash/timestamps).
func (d *Definition) Validate() error { return d.validateDepth(0) }

// validateDepth is Validate with package nesting depth (a subgraph
// definition inside a subgraph definition ...), capped so a
// crafted package cannot recurse validation unboundedly.
func (d *Definition) validateDepth(depth int) error {
	if d.ID != "" && !idPattern.MatchString(d.ID) {
		return verr(errcode.CustomNodeBadID, "id %q must match %s (starts with a lowercase letter)", "id %q 须匹配 %s（小写字母开头）", d.ID, idPattern)
	}
	if d.Name == "" {
		return verr(errcode.CustomNodeNameRequired, "custom node name must not be empty", "自定义节点名称不能为空")
	}
	if utf8.RuneCountInString(d.Name) > MaxNameRunes {
		return verr(errcode.CustomNodeNameTooLong, "name exceeds the %d-character limit", "名称超过 %d 字上限", MaxNameRunes)
	}
	if utf8.RuneCountInString(d.Description) > MaxDescRunes {
		return verr(errcode.CustomNodeDescriptionTooLong, "description exceeds the %d-character limit", "描述超过 %d 字上限", MaxDescRunes)
	}
	if d.Color != "" && !colorPattern.MatchString(d.Color) {
		return verr(errcode.CustomNodeBadColor, "color %q must be #rrggbb", "color %q 须为 #rrggbb", d.Color)
	}
	if d.CreatedBy != "" && d.CreatedBy != "user" && d.CreatedBy != "agent" && d.CreatedBy != "import" {
		return verr(errcode.CustomNodeBadCreatedBy, "created_by must be user, agent or import", "created_by 只能是 user、agent 或 import")
	}
	if d.Category != "" && !validCategories[d.Category] {
		return verr(errcode.CustomNodeBadCategory, "category %q is not supported (trigger/reasoning/control/data/execution/storage/custom)", "category %q 不支持（trigger/reasoning/control/data/execution/storage/custom）", d.Category)
	}
	if utf8.RuneCountInString(d.Icon) > MaxIconRunes ||
		strings.ContainsAny(d.Icon, "<>\"'&") || hasControl(d.Icon) {
		return verr(errcode.CustomNodeBadIcon, "icon must be a short string within %d characters (emoji or icon name)", "icon 须为 %d 字以内的短字符串（emoji 或图标名）", MaxIconRunes)
	}
	if d.TimeoutMs < 0 || d.TimeoutMs > MaxTimeoutMs {
		return verr(errcode.CustomNodeBadTimeout, "timeout_ms %d is out of range [0,%d]", "timeout_ms %d 超出范围 [0,%d]", d.TimeoutMs, MaxTimeoutMs)
	}
	if d.Retries < 0 || d.Retries > MaxRetries {
		return verr(errcode.CustomNodeBadRetries, "retries %d is out of range [0,%d]", "retries %d 超出范围 [0,%d]", d.Retries, MaxRetries)
	}
	if len(d.Inputs) > MaxInputs {
		return verr(errcode.CustomNodeTooManyInputs, "%d input fields exceed the limit of %d", "输入字段 %d 个超过上限 %d", len(d.Inputs), MaxInputs)
	}
	seen := map[string]bool{}
	for _, f := range d.Inputs {
		if !fieldPattern.MatchString(f.Name) {
			return verr(errcode.CustomNodeBadInput, "input field name %q must match %s", "输入字段名 %q 须匹配 %s", f.Name, fieldPattern)
		}
		if reservedInputNames[f.Name] || strings.HasPrefix(f.Name, "_") {
			return verr(errcode.CustomNodeReservedInput, "input field name %q is a runtime-reserved name", "输入字段名 %q 是运行时保留名", f.Name)
		}
		if seen[f.Name] {
			return verr(errcode.CustomNodeDuplicateInput, "duplicate input field %q", "输入字段 %q 重复", f.Name)
		}
		seen[f.Name] = true
		switch f.Type {
		case InputText, InputNumber, InputBoolean, InputJSON:
		default:
			return verr(errcode.CustomNodeBadInputType, "input field %q type %q is not supported (text/number/boolean/json)", "输入字段 %q 类型 %q 不支持（text/number/boolean/json）", f.Name, f.Type)
		}
		if f.Kind != "" && !validPortKinds[f.Kind] {
			return verr(errcode.CustomNodeBadInputKind, "input field %q port kind %q is not supported (envelope/text/image/file/url/json/code/approval/tool)", "输入字段 %q 端口类型 kind %q 不支持（envelope/text/image/file/url/json/code/approval/tool）", f.Name, f.Kind)
		}
		if f.Default != nil {
			if _, err := CoerceValue(f, f.Default); err != nil {
				return err
			}
		}
	}
	if len(d.Outputs) == 0 {
		return verr(errcode.CustomNodeNoOutputs, "declare at least 1 output port (outputs)", "至少声明 1 个输出端口（outputs）")
	}
	if len(d.Outputs) > MaxOutputs {
		return verr(errcode.CustomNodeTooManyOutputs, "%d output ports exceed the limit of %d", "输出端口 %d 个超过上限 %d", len(d.Outputs), MaxOutputs)
	}
	seen = map[string]bool{}
	for _, p := range d.Outputs {
		if !fieldPattern.MatchString(p.Name) {
			return verr(errcode.CustomNodeBadOutput, "output port name %q must match %s", "输出端口名 %q 须匹配 %s", p.Name, fieldPattern)
		}
		if seen[p.Name] {
			return verr(errcode.CustomNodeDuplicateOutput, "duplicate output port %q", "输出端口 %q 重复", p.Name)
		}
		seen[p.Name] = true
		switch p.Type {
		case InputText, InputNumber, InputBoolean, InputJSON:
		default:
			return verr(errcode.CustomNodeBadOutputType, "output port %q type %q is not supported (text/number/boolean/json)", "输出端口 %q 类型 %q 不支持（text/number/boolean/json）", p.Name, p.Type)
		}
		if p.Kind != "" && !validPortKinds[p.Kind] {
			return verr(errcode.CustomNodeBadOutputKind, "output port %q port kind %q is not supported (envelope/text/image/file/url/json/code/approval/tool)", "输出端口 %q 端口类型 kind %q 不支持（envelope/text/image/file/url/json/code/approval/tool）", p.Name, p.Kind)
		}
	}
	if err := d.validateParams(); err != nil {
		return err
	}
	return d.Execution.validateDepth(depth)
}

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// validateParams checks declared parameters. A param name must not
// collide with an input field name: both are injected flat into
// delegates/subgraphs, so a collision would be ambiguous.
func (d *Definition) validateParams() error {
	if len(d.Params) > MaxParams {
		return verr(errcode.CustomNodeTooManyParams, "%d params exceed the limit of %d", "参数 %d 个超过上限 %d", len(d.Params), MaxParams)
	}
	inputNames := map[string]bool{}
	for _, f := range d.Inputs {
		inputNames[f.Name] = true
	}
	seen := map[string]bool{}
	for _, p := range d.Params {
		if !fieldPattern.MatchString(p.Name) {
			return verr(errcode.CustomNodeBadParam, "param name %q must match %s", "参数名 %q 须匹配 %s", p.Name, fieldPattern)
		}
		if reservedInputNames[p.Name] || strings.HasPrefix(p.Name, "_") {
			return verr(errcode.CustomNodeReservedParam, "param name %q is a runtime-reserved name", "参数名 %q 是运行时保留名", p.Name)
		}
		if seen[p.Name] {
			return verr(errcode.CustomNodeDuplicateParam, "duplicate param %q", "参数 %q 重复", p.Name)
		}
		seen[p.Name] = true
		if inputNames[p.Name] {
			return verr(errcode.CustomNodeParamInputCollision, "param %q collides with an input field name", "参数 %q 与输入字段同名", p.Name)
		}
		if utf8.RuneCountInString(p.Label) > MaxNameRunes ||
			utf8.RuneCountInString(p.Description) > MaxDescRunes {
			return verr(errcode.CustomNodeParamTextTooLong, "param %q label/description exceeds the length limit", "参数 %q 的 label/description 超过长度上限", p.Name)
		}
		switch p.Type {
		case ParamText, ParamNumber, ParamBoolean:
			if len(p.Options) > 0 {
				return verr(errcode.CustomNodeParamOptionsNotAllowed, "param %q of type %s must not carry options (select only)", "参数 %q 类型 %s 不能带 options（仅 select）", p.Name, p.Type)
			}
		case ParamSelect:
			if len(p.Options) == 0 {
				return verr(errcode.CustomNodeParamOptionsRequired, "select param %q must declare non-empty options", "select 参数 %q 须声明非空 options", p.Name)
			}
			if len(p.Options) > MaxParamOptions {
				return verr(errcode.CustomNodeParamTooManyOptions, "select param %q options exceed the limit of %d", "select 参数 %q 的 options 超过上限 %d", p.Name, MaxParamOptions)
			}
			optSeen := map[string]bool{}
			for _, o := range p.Options {
				if strings.TrimSpace(o) == "" || utf8.RuneCountInString(o) > 200 {
					return verr(errcode.CustomNodeBadParamOption, "select param %q option %q is invalid (non-empty, within 200 characters)", "select 参数 %q 的选项 %q 不合法（非空、200 字以内）", p.Name, o)
				}
				if optSeen[o] {
					return verr(errcode.CustomNodeDuplicateParamOption, "duplicate option %q for select param %q", "select 参数 %q 的选项 %q 重复", p.Name, o)
				}
				optSeen[o] = true
			}
		default:
			return verr(errcode.CustomNodeBadParamType, "param %q type %q is not supported (text/number/boolean/select)", "参数 %q 类型 %q 不支持（text/number/boolean/select）", p.Name, p.Type)
		}
		if p.Default != nil {
			if _, err := CoerceParamValue(p, p.Default); err != nil {
				return err
			}
		}
	}
	return nil
}

func (ex *Execution) validateDepth(depth int) error {
	// Each kind carries only its own fields, so a definition cannot
	// smuggle a second, unreviewed payload. The three legacy kinds
	// keep their historical checks (plus workflow, which is new and
	// therefore cannot exist on a stored legacy definition); stray
	// inert legacy fields stay tolerated so old library entries do
	// not brick on load. New kinds are strict.
	mixed := func(kind string) error {
		return verr(errcode.CustomNodeMixedExecution, "a %s node may only carry its own execution fields (no smuggled second execution mode)", "%s 节点只能带自己的 execution 字段（防夹带其它执行方式）", kind)
	}
	switch ex.Kind {
	case KindPrompt, KindAgent, KindTemplate:
		if strings.TrimSpace(ex.Prompt) == "" {
			return verr(errcode.CustomNodeMissingPrompt, "%s execution requires execution.prompt", "%s 执行方式须填写 execution.prompt", ex.Kind)
		}
		if len(ex.Prompt) > MaxPromptBytes {
			return verr(errcode.CustomNodePromptTooLarge, "prompt exceeds the %d-byte limit", "prompt 超过 %d 字节上限", MaxPromptBytes)
		}
		if ex.Kind == KindTemplate {
			if ex.Role != "" || ex.Language != "" || ex.Code != "" || ex.Method != "" ||
				ex.URL != "" || len(ex.Headers) > 0 || ex.Body != "" || ex.Workflow != nil {
				return mixed(ex.Kind)
			}
			return nil
		}
		if ex.Role != "" && !validRoles[ex.Role] {
			return verr(errcode.CustomNodeBadRole, "role %q is not a registered role", "role %q 不是已注册角色", ex.Role)
		}
		if ex.Kind == KindAgent {
			if ex.Language != "" || ex.Code != "" || ex.Method != "" || ex.URL != "" ||
				len(ex.Headers) > 0 || ex.Body != "" || ex.Workflow != nil {
				return mixed(ex.Kind)
			}
		} else if ex.Code != "" || ex.URL != "" || ex.Workflow != nil {
			return verr(errcode.CustomNodeMixedExecution, "a prompt node must not also carry code/url/workflow", "prompt 节点不能同时带 code/url/workflow")
		}
	case KindCode:
		if ex.Language != "python" && ex.Language != "javascript" {
			return verr(errcode.CustomNodeBadLanguage, "code execution language must be python or javascript", "code 执行方式 language 只能是 python 或 javascript")
		}
		if strings.TrimSpace(ex.Code) == "" {
			return verr(errcode.CustomNodeMissingCode, "code execution requires execution.code", "code 执行方式须填写 execution.code")
		}
		if len(ex.Code) > MaxCodeBytes {
			return verr(errcode.CustomNodeCodeTooLarge, "code exceeds the %d-byte limit", "code 超过 %d 字节上限", MaxCodeBytes)
		}
		if ex.Prompt != "" || ex.URL != "" || ex.Workflow != nil {
			return verr(errcode.CustomNodeMixedExecution, "a code node must not also carry prompt/url/workflow", "code 节点不能同时带 prompt/url/workflow")
		}
	case KindHTTP:
		if !validMethods[ex.Method] {
			return verr(errcode.CustomNodeBadMethod, "http method %q is not supported (GET/POST/PUT/PATCH/DELETE/HEAD)", "http method %q 不支持（GET/POST/PUT/PATCH/DELETE/HEAD）", ex.Method)
		}
		u, err := url.Parse(strings.TrimSpace(ex.URL))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return verr(errcode.CustomNodeBadURL, "http execution requires a valid http/https execution.url", "http 执行方式须填写合法的 http/https execution.url")
		}
		if u.User != nil {
			return verr(errcode.CustomNodeURLCredentials, "credentials embedded in the url are not allowed", "url 内嵌凭据不允许")
		}
		if len(ex.Body) > MaxBodyBytes {
			return verr(errcode.CustomNodeBodyTooLarge, "body exceeds the %d-byte limit", "body 超过 %d 字节上限", MaxBodyBytes)
		}
		if len(ex.Headers) > MaxHeaderCount {
			return verr(errcode.CustomNodeTooManyHeaders, "headers exceed the limit of %d", "headers 超过 %d 个上限", MaxHeaderCount)
		}
		for k := range ex.Headers {
			if strings.TrimSpace(k) == "" || strings.ContainsAny(k, " \t\r\n:") {
				return verr(errcode.CustomNodeBadHeader, "header name %q is invalid", "header 名 %q 不合法", k)
			}
			if secretHeaderRE.MatchString(k) {
				return verr(errcode.CustomNodeSecretHeader, "header %q looks like a credential: custom node definitions persist and snapshot into recipes, so embedded secrets are not allowed", "header %q 疑似凭据：自定义节点定义会持久化并快照进配方，不能内嵌密钥", k)
			}
		}
		if ex.Prompt != "" || ex.Code != "" || ex.Workflow != nil {
			return verr(errcode.CustomNodeMixedExecution, "an http node must not also carry prompt/code/workflow", "http 节点不能同时带 prompt/code/workflow")
		}
	case KindSubgraph:
		if ex.Prompt != "" || ex.Role != "" || ex.Language != "" || ex.Code != "" ||
			ex.Method != "" || ex.URL != "" || len(ex.Headers) > 0 || ex.Body != "" {
			return mixed(ex.Kind)
		}
		if depth >= MaxSubgraphDepth {
			return verr(errcode.CustomNodeSubgraphTooDeep, "package node nesting exceeds %d levels", "package 节点嵌套超过 %d 层", MaxSubgraphDepth)
		}
		return ex.Workflow.validate(depth)
	default:
		return verr(errcode.CustomNodeBadKind, "execution.kind must be prompt, code, http, agent, template or subgraph, got %q", "execution.kind 只能是 prompt、code、http、agent、template 或 subgraph，收到 %q", ex.Kind)
	}
	return nil
}

// knownInnerNodeTypes mirrors workflow.NodeType (this package
// must not import the workflow engine). An unknown inner type would
// fail at execution anyway; rejecting at registration keeps the
// reviewed definition honest.
var knownInnerNodeTypes = map[string]bool{
	"llm": true, "tool": true, "skill": true, "mcp": true, "search": true,
	"fetch": true, "browser": true, "approval": true, "memory": true,
	"file": true, "timer": true, "schedule": true, "prompt": true,
	"loop": true, "condition_loop": true, "knowledge": true,
	"condition": true, "classifier": true, "code": true, "template": true,
	"aggregator": true, "assigner": true, "extractor": true,
	"doc_extract": true, "http": true, "start": true, "end": true,
	"dispatch": true, "custom": true,
}

var innerNodeIDPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,63}$`)

// validate checks a packaged workflow: size/node/edge caps, node
// ids and types, edge endpoints, and every bundled or snapshotted
// custom definition inside it (recursively, depth-capped).
func (w *SubWorkflow) validate(depth int) error {
	if w == nil {
		return verr(errcode.CustomNodeMissingWorkflow, "subgraph execution requires execution.workflow", "subgraph 执行方式须填写 execution.workflow")
	}
	if len(w.Nodes) == 0 {
		return verr(errcode.CustomNodeEmptyWorkflow, "execution.workflow.nodes must not be empty", "execution.workflow.nodes 不能为空")
	}
	if len(w.Nodes) > MaxWorkflowNodes {
		return verr(errcode.CustomNodeWorkflowTooManyNodes, "execution.workflow has %d nodes, over the limit of %d", "execution.workflow 节点 %d 个超过上限 %d", len(w.Nodes), MaxWorkflowNodes)
	}
	if len(w.Edges) > MaxWorkflowEdges {
		return verr(errcode.CustomNodeWorkflowTooManyEdges, "execution.workflow has %d edges, over the limit of %d", "execution.workflow 边 %d 条超过上限 %d", len(w.Edges), MaxWorkflowEdges)
	}
	if len(w.CustomNodes) > MaxWorkflowDefs {
		return verr(errcode.CustomNodeWorkflowTooManyDefs, "execution.workflow.custom_nodes has %d entries, over the limit of %d", "execution.workflow.custom_nodes %d 个超过上限 %d", len(w.CustomNodes), MaxWorkflowDefs)
	}
	raw, err := json.Marshal(w)
	if err != nil {
		return verr(errcode.CustomNodeBadWorkflow, "execution.workflow cannot be serialised: %v", "execution.workflow 无法序列化：%v", err)
	}
	if len(raw) > MaxWorkflowBytes {
		return verr(errcode.CustomNodeWorkflowTooLarge, "execution.workflow exceeds the %d-byte limit", "execution.workflow 超过 %d 字节上限", MaxWorkflowBytes)
	}
	ids := map[string]bool{}
	for i, n := range w.Nodes {
		id, _ := n["id"].(string)
		typ, _ := n["type"].(string)
		if !innerNodeIDPattern.MatchString(id) {
			return verr(errcode.CustomNodeBadWorkflowNode, "execution.workflow.nodes[%d] id %q is invalid", "execution.workflow.nodes[%d] id %q 不合法", i, id)
		}
		if ids[id] {
			return verr(errcode.CustomNodeDuplicateWorkflowNode, "duplicate execution.workflow node id %q", "execution.workflow 节点 id %q 重复", id)
		}
		ids[id] = true
		if !knownInnerNodeTypes[typ] {
			return verr(errcode.CustomNodeBadWorkflowNodeType, "execution.workflow node %q type %q is not a known node type", "execution.workflow 节点 %q type %q 不是已知节点类型", id, typ)
		}
	}
	for i, e := range w.Edges {
		from, _ := e["from"].(string)
		if from == "" {
			from, _ = e["source"].(string)
		}
		to, _ := e["to"].(string)
		if to == "" {
			to, _ = e["target"].(string)
		}
		if !ids[from] || !ids[to] {
			return verr(errcode.CustomNodeBadWorkflowEdge, "execution.workflow.edges[%d] %q -> %q points at an unknown node", "execution.workflow.edges[%d] %q -> %q 指向未知节点", i, from, to)
		}
		if from == to {
			return verr(errcode.CustomNodeBadWorkflowEdge, "execution.workflow node %q must not self-loop", "execution.workflow 节点 %q 不能自环", from)
		}
	}
	for i := range w.CustomNodes {
		d := &w.CustomNodes[i]
		if d.ID == "" {
			return verr(errcode.CustomNodeBadWorkflowDef, "execution.workflow.custom_nodes[%d] has no id (inner references use id)", "execution.workflow.custom_nodes[%d] 缺少 id（内层引用靠 id）", i)
		}
		if err := d.validateDepth(depth + 1); err != nil {
			return err
		}
	}
	// Snapshotted definitions inside inner nodes (including inside
	// loop containers) are part of the reviewed package too.
	return validateInnerSnapshots(w.Nodes, depth)
}

// validateInnerSnapshots walks canvas-shaped node maps validating
// every config.custom_definition snapshot and recursing into loop
// config.subgraph node lists.
func validateInnerSnapshots(nodes []map[string]any, depth int) error {
	for _, n := range nodes {
		config, _ := n["config"].(map[string]any)
		if config == nil {
			continue
		}
		if snap, ok := config["custom_definition"]; ok && snap != nil {
			def, err := FromSnapshot(snap)
			if err != nil {
				return err
			}
			// FromSnapshot validated at depth 0; re-validate at the
			// real depth so package-in-package nesting is capped.
			if err := def.validateDepth(depth + 1); err != nil {
				return err
			}
		}
		if sg, ok := config["subgraph"].(map[string]any); ok {
			inner, _ := sg["nodes"].([]any)
			maps := make([]map[string]any, 0, len(inner))
			for _, item := range inner {
				if m, ok := item.(map[string]any); ok {
					maps = append(maps, m)
				}
			}
			if err := validateInnerSnapshots(maps, depth); err != nil {
				return err
			}
		}
	}
	return nil
}

// NestedDefinitions returns every custom definition bundled inside
// this one: execution.workflow.custom_nodes, snapshotted
// definitions in inner nodes (incl. loop subgraphs), and —
// recursively — whatever those bundle. Import paths register these
// alongside the outer definition for owner review; duplicates are
// the caller's to dedupe by id+hash.
func (d *Definition) NestedDefinitions() []*Definition {
	var out []*Definition
	var walk func(def *Definition, depth int)
	walk = func(def *Definition, depth int) {
		if def == nil || depth > MaxSubgraphDepth {
			return
		}
		w := def.Execution.Workflow
		if w == nil {
			return
		}
		for i := range w.CustomNodes {
			inner := w.CustomNodes[i]
			out = append(out, &inner)
			walk(&inner, depth+1)
		}
		collectSnapshots(w.Nodes, func(snap *Definition) {
			out = append(out, snap)
			walk(snap, depth+1)
		})
	}
	walk(d, 0)
	return out
}

func collectSnapshots(nodes []map[string]any, add func(*Definition)) {
	for _, n := range nodes {
		config, _ := n["config"].(map[string]any)
		if config == nil {
			continue
		}
		if snap, ok := config["custom_definition"]; ok && snap != nil {
			if def, err := FromSnapshot(snap); err == nil {
				add(def)
			}
		}
		if sg, ok := config["subgraph"].(map[string]any); ok {
			inner, _ := sg["nodes"].([]any)
			maps := make([]map[string]any, 0, len(inner))
			for _, item := range inner {
				if m, ok := item.(map[string]any); ok {
					maps = append(maps, m)
				}
			}
			collectSnapshots(maps, add)
		}
	}
}

// CollectSnapshots exposes snapshot extraction for canvas node
// lists outside a definition (recipe import: loop containers at
// the top level may carry custom nodes inside their subgraph).
func CollectSnapshots(nodes []map[string]any) []*Definition {
	var out []*Definition
	collectSnapshots(nodes, func(d *Definition) { out = append(out, d) })
	return out
}

// ComputeHash is the sha256 of the canonical definition content
// (everything except version/hash/timestamps/provenance). CreatedBy
// is excluded (v0.31): the same definition imported from a file,
// a workflow package or an agent must hash identically to the
// owner's own copy, so "already reviewed this exact hash" dedupe
// works across sources. The canvas snapshot carries the hash; the
// executor recomputes and refuses a tampered snapshot instead of
// running unreviewed code.
func (d *Definition) ComputeHash() string {
	// New v0.31 fields are all omitempty and Normalize never fills
	// their defaults, so a definition without them marshals to the
	// exact pre-v0.31 canonical bytes and keeps its hash (and its
	// approval).
	canonical := struct {
		ID          string    `json:"id"`
		Name        string    `json:"name"`
		Description string    `json:"description,omitempty"`
		Color       string    `json:"color,omitempty"`
		Category    string    `json:"category,omitempty"`
		Icon        string    `json:"icon,omitempty"`
		Inputs      []Field   `json:"inputs"`
		Outputs     []Port    `json:"outputs"`
		Params      []Param   `json:"params,omitempty"`
		Execution   Execution `json:"execution"`
		TimeoutMs   int       `json:"timeout_ms,omitempty"`
		Retries     int       `json:"retries,omitempty"`
	}{d.ID, d.Name, d.Description, d.Color, d.Category, d.Icon,
		d.Inputs, d.Outputs, d.Params, d.Execution, d.TimeoutMs, d.Retries}
	raw, _ := json.Marshal(canonical)
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// LegacyHash is the pre-v0.31 hash (provenance included), accepted
// only to migrate approved_hash and old canvas snapshots.
func (d *Definition) LegacyHash() string {
	canonical := struct {
		ID          string    `json:"id"`
		Name        string    `json:"name"`
		Description string    `json:"description,omitempty"`
		Color       string    `json:"color,omitempty"`
		Category    string    `json:"category,omitempty"`
		Icon        string    `json:"icon,omitempty"`
		Inputs      []Field   `json:"inputs"`
		Outputs     []Port    `json:"outputs"`
		Params      []Param   `json:"params,omitempty"`
		Execution   Execution `json:"execution"`
		TimeoutMs   int       `json:"timeout_ms,omitempty"`
		Retries     int       `json:"retries,omitempty"`
		CreatedBy   string    `json:"created_by,omitempty"`
	}{d.ID, d.Name, d.Description, d.Color, d.Category, d.Icon,
		d.Inputs, d.Outputs, d.Params, d.Execution, d.TimeoutMs, d.Retries, d.CreatedBy}
	raw, _ := json.Marshal(canonical)
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// HashMatches reports whether claimed pins this exact definition
// (current or legacy hash spelling).
func (d *Definition) HashMatches(claimed string) bool {
	return claimed != "" && (claimed == d.ComputeHash() || claimed == d.LegacyHash())
}

// OutputNames returns the declared output port names in order.
func (d *Definition) OutputNames() []string {
	names := make([]string, 0, len(d.Outputs))
	for _, p := range d.Outputs {
		names = append(names, p.Name)
	}
	return names
}

// SideEffect maps the execution kind to the workflow side-effect
// vocabulary: prompt/template are read-only, agent is read-only
// dispatch work (its inner task gates dangerous actions);
// code/http/subgraph are external and always approval-gated
// (policy enforces this even if a node declares read_only).
func (d *Definition) SideEffect() string {
	switch d.Execution.Kind {
	case KindPrompt, KindTemplate, KindAgent:
		return "read_only"
	}
	return "external"
}

// EffectiveCategory returns the library category, defaulting empty
// to custom.
func (d *Definition) EffectiveCategory() string {
	if d.Category == "" {
		return CategoryCustom
	}
	return d.Category
}

// Snapshot returns the definition as a plain map for embedding in a
// canvas node's config.custom_definition.
func (d *Definition) Snapshot() map[string]any {
	raw, _ := json.Marshal(d)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return m
}

// FromSnapshot parses config.custom_definition (a decoded JSON
// map) back into a Definition, normalized and validated.
func FromSnapshot(v any) (*Definition, error) {
	if v == nil {
		return nil, verr(errcode.CustomNodeNoSnapshot, "node has no custom_definition snapshot", "节点缺少 custom_definition 快照")
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var d Definition
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, verr(errcode.CustomNodeBadSnapshot, "custom_definition snapshot cannot be parsed: %v", "custom_definition 快照无法解析：%v", err)
	}
	d.Normalize()
	if err := d.Validate(); err != nil {
		return nil, err
	}
	if d.ID == "" {
		return nil, verr(errcode.CustomNodeBadSnapshot, "custom_definition snapshot has no id", "custom_definition 快照缺少 id")
	}
	return &d, nil
}

// KindOfSnapshot extracts just the execution kind from a raw
// snapshot map without full validation (policy fast path). ""
// means unknown/absent — callers must fail closed.
func KindOfSnapshot(v any) string {
	m, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	ex, ok := m["execution"].(map[string]any)
	if !ok {
		return ""
	}
	kind, _ := ex["kind"].(string)
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case KindPrompt, KindCode, KindHTTP, KindAgent, KindTemplate, KindSubgraph:
		return strings.ToLower(strings.TrimSpace(kind))
	}
	return ""
}

// Instantiate builds the canvas node template for this definition:
// type custom, preset = definition id, declared inputs prefilled
// with defaults in config.inputs, hash-pinned snapshot embedded.
// The caller assigns the canvas node id and position.
func (d *Definition) Instantiate() map[string]any {
	inputs := map[string]any{}
	for _, f := range d.Inputs {
		if f.Default != nil {
			inputs[f.Name] = f.Default
		} else {
			inputs[f.Name] = ""
		}
	}
	params := map[string]any{}
	for _, p := range d.Params {
		if p.Default != nil {
			params[p.Name] = p.Default
		} else {
			params[p.Name] = ""
		}
	}
	objective := d.Description
	if objective == "" {
		objective = d.Name
	}
	return map[string]any{
		"type":      "custom",
		"name":      d.Name,
		"objective": objective,
		"preset":    d.ID,
		"outputs":   d.OutputNames(),
		"config": map[string]any{
			"custom_node_id":    d.ID,
			"custom_hash":       d.Hash,
			"custom_definition": d.Snapshot(),
			"inputs":            inputs,
			"params":            params,
		},
		"exposed": true,
	}
}

// CoerceValue checks (and where safe converts) one input value
// against its declared field type: numeric/boolean strings from
// canvas form fields become real numbers/booleans, json strings
// are parsed. Anything else is an error naming the field.
func CoerceValue(f Field, v any) (any, error) {
	switch f.Type {
	case InputText, "":
		switch t := v.(type) {
		case string:
			return t, nil
		case nil:
			return "", nil
		default:
			raw, _ := json.Marshal(t)
			return string(raw), nil
		}
	case InputNumber:
		switch t := v.(type) {
		case float64, int, int64, json.Number:
			return t, nil
		case string:
			var n float64
			if _, err := fmt.Sscan(strings.TrimSpace(t), &n); err == nil && strings.TrimSpace(t) != "" {
				return n, nil
			}
		}
		return nil, verr(errcode.CustomNodeBadInputValue, "input field %q must be a number, got %v", "输入字段 %q 须为数字，收到 %v", f.Name, v)
	case InputBoolean:
		switch t := v.(type) {
		case bool:
			return t, nil
		case string:
			switch strings.ToLower(strings.TrimSpace(t)) {
			case "true", "1", "yes":
				return true, nil
			case "false", "0", "no":
				return false, nil
			}
		}
		return nil, verr(errcode.CustomNodeBadInputValue, "input field %q must be a boolean, got %v", "输入字段 %q 须为布尔值，收到 %v", f.Name, v)
	case InputJSON:
		if s, ok := v.(string); ok {
			if strings.TrimSpace(s) == "" {
				return nil, nil
			}
			var parsed any
			if err := json.Unmarshal([]byte(s), &parsed); err != nil {
				return nil, verr(errcode.CustomNodeBadInputValue, "input field %q is not valid JSON: %v", "输入字段 %q 不是合法 JSON：%v", f.Name, err)
			}
			return parsed, nil
		}
		return v, nil
	}
	return v, nil
}

// CoerceParamValue checks (and where safe converts) one parameter
// value against its declared param type. Select values must be one
// of the declared options (scalar values are stringified first, so
// a numeric option filled from JSON still matches).
func CoerceParamValue(p Param, v any) (any, error) {
	switch p.Type {
	case ParamSelect:
		s, ok := v.(string)
		if !ok {
			switch v.(type) {
			case float64, int, int64, bool, json.Number:
				s = fmt.Sprint(v)
			default:
				return nil, verr(errcode.CustomNodeBadParamValue, "param %q must be one of the options (%s), got %v", "参数 %q 须为选项之一（%s），收到 %v", p.Name, strings.Join(p.Options, "/"), v)
			}
		}
		for _, o := range p.Options {
			if s == o {
				return s, nil
			}
		}
		return nil, verr(errcode.CustomNodeBadParamValue, "param %q value %q is not among the options (%s)", "参数 %q 的值 %q 不在选项内（%s）", p.Name, s, strings.Join(p.Options, "/"))
	case ParamNumber, ParamBoolean, ParamText, "":
		// Reuse the input-field coercion; only the wording differs.
		coerced, err := CoerceValue(Field{Name: p.Name, Type: p.Type}, v)
		if err != nil {
			innerEN, innerZH := err.Error(), err.Error()
			if ve, ok := err.(*ValidationError); ok {
				innerEN, innerZH = ve.Msg, ve.UserMsg
			}
			return nil, &ValidationError{Code: errcode.CustomNodeBadParamValue,
				Msg: fmt.Sprintf("param %q value is invalid: %s", p.Name,
					strings.TrimPrefix(innerEN, fmt.Sprintf("input field %q ", p.Name))),
				UserMsg: fmt.Sprintf("参数 %q 的值不合法：%s", p.Name,
					strings.TrimPrefix(innerZH, fmt.Sprintf("输入字段 %q ", p.Name)))}
		}
		return coerced, nil
	}
	return v, nil
}

// ---- persistence (dataDir/custom-nodes.json) ----

// lockLibrary serializes every load-modify-save in this process
// via the jsonstore per-path lock (same model as recipes.json;
// one daemon owns dataDir).
func lockLibrary(dataDir string) func() {
	return jsonstore.Lock(filepath.Join(dataDir, FileName))
}

type fileShape struct {
	Version int           `json:"version"`
	Nodes   []*Definition `json:"nodes"`
}

// load reads the library. Missing file = empty library; corrupt
// file = error, never silently cleared.
func load(dataDir string) ([]*Definition, error) {
	var f fileShape
	if err := jsonstore.Read(filepath.Join(dataDir, FileName), &f); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []*Definition{}, nil
		}
		var de *jsonstore.DecodeError
		if errors.As(err, &de) {
			return nil, fmt.Errorf("自定义节点库文件 %s 已损坏（%v），未自动清空，请检查或移走该文件", FileName, de.Err)
		}
		return nil, fmt.Errorf("读取自定义节点库失败：%w", err)
	}
	if f.Nodes == nil {
		f.Nodes = []*Definition{}
	}
	seen := map[string]bool{}
	for _, d := range f.Nodes {
		if d == nil || d.ID == "" || seen[d.ID] {
			return nil, fmt.Errorf("自定义节点库文件 %s 已损坏（条目缺 id 或 id 重复），未自动清空", FileName)
		}
		seen[d.ID] = true
		d.Normalize()
		if err := d.Validate(); err != nil {
			return nil, fmt.Errorf("自定义节点库文件 %s 中 %q 不合法（%v），未自动清空", FileName, d.ID, err)
		}
		// A hand-edited file must not silently change what a
		// hash-pinned snapshot claims to be; re-derive the hash.
		// Migrate a pre-v0.31 approved_hash (provenance-included
		// spelling) so reviewed definitions stay reviewed.
		if d.ApprovedHash != "" && d.ApprovedHash == d.LegacyHash() {
			d.ApprovedHash = d.ComputeHash()
		}
		d.Hash = d.ComputeHash()
	}
	return f.Nodes, nil
}

// save atomically persists the library (jsonstore: tmp + fsync
// + rename, 0600).
func save(dataDir string, nodes []*Definition) error {
	if nodes == nil {
		nodes = []*Definition{}
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	return jsonstore.Write(filepath.Join(dataDir, FileName),
		fileShape{Version: fileVersion, Nodes: nodes}, jsonstore.IndentedNewline)
}

func sortNodes(nodes []*Definition) {
	sort.SliceStable(nodes, func(i, j int) bool {
		if !nodes[i].UpdatedAt.Equal(nodes[j].UpdatedAt) {
			return nodes[i].UpdatedAt.After(nodes[j].UpdatedAt)
		}
		return nodes[i].ID < nodes[j].ID
	})
}

func nextTime(nodes []*Definition) time.Time {
	now := time.Now().UTC()
	for _, d := range nodes {
		if !now.After(d.UpdatedAt) {
			now = d.UpdatedAt.Add(time.Millisecond)
		}
	}
	return now
}

func newID(nodes []*Definition) (string, error) {
	taken := map[string]bool{}
	for _, d := range nodes {
		taken[d.ID] = true
	}
	for i := 0; i < 8; i++ {
		buf := make([]byte, 16)
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		id := "cn_" + hex.EncodeToString(buf)
		if !taken[id] {
			return id, nil
		}
	}
	return "", errors.New("生成自定义节点 id 失败")
}

// checkUnique enforces id and (case-insensitive) name uniqueness
// against the library, excluding excludeID (the entry being updated).
func checkUnique(nodes []*Definition, d *Definition, excludeID string) error {
	for _, e := range nodes {
		if e.ID == excludeID {
			continue
		}
		if e.ID == d.ID {
			return fmt.Errorf("%w: id %q 已存在", ErrConflict, d.ID)
		}
		if strings.EqualFold(e.Name, d.Name) {
			return fmt.Errorf("%w: 已有同名自定义节点 %q（id %s）", ErrConflict, e.Name, e.ID)
		}
	}
	return nil
}

// List returns all definitions, most recently updated first.
func List(dataDir string) ([]*Definition, error) {
	defer lockLibrary(dataDir)()
	nodes, err := load(dataDir)
	if err != nil {
		return nil, err
	}
	sortNodes(nodes)
	return nodes, nil
}

// Get returns one definition by id.
func Get(dataDir, id string) (*Definition, error) {
	defer lockLibrary(dataDir)()
	nodes, err := load(dataDir)
	if err != nil {
		return nil, err
	}
	for _, d := range nodes {
		if d.ID == id {
			return d, nil
		}
	}
	return nil, ErrNotFound
}

// Create registers a new definition. A caller-chosen id is honoured
// (agent-defined slugs); an empty id gets a generated cn_<hex>.
// Version starts at 1 and Hash is computed server-side.
func Create(dataDir string, d *Definition) (*Definition, error) {
	d.Normalize()
	if err := d.Validate(); err != nil {
		return nil, err
	}
	defer lockLibrary(dataDir)()
	nodes, err := load(dataDir)
	if err != nil {
		return nil, err
	}
	if len(nodes) >= MaxDefinitions {
		return nil, fmt.Errorf("%w: 自定义节点库已满（上限 %d 条），请先删除旧定义", ErrConflict, MaxDefinitions)
	}
	if d.ID == "" {
		id, err := newID(nodes)
		if err != nil {
			return nil, err
		}
		d.ID = id
	}
	if err := checkUnique(nodes, d, ""); err != nil {
		return nil, err
	}
	now := nextTime(nodes)
	d.Version = 1
	d.CreatedAt, d.UpdatedAt = now, now
	d.Hash = d.ComputeHash()
	if err := save(dataDir, append(nodes, d)); err != nil {
		return nil, err
	}
	return d, nil
}

// Update fully replaces the definition with the given id (the id
// itself is immutable), bumping Version and recomputing Hash.
// Canvas snapshots taken earlier keep their pinned hash/content.
func Update(dataDir, id string, d *Definition) (*Definition, error) {
	if d.ID != "" && d.ID != id {
		return nil, verr(errcode.CustomNodeIDMismatch, "body id %q does not match path id %q (id is immutable)", "body id %q 与路径 id %q 不一致（id 不可改）", d.ID, id)
	}
	d.ID = id
	d.Normalize()
	if err := d.Validate(); err != nil {
		return nil, err
	}
	defer lockLibrary(dataDir)()
	nodes, err := load(dataDir)
	if err != nil {
		return nil, err
	}
	for _, e := range nodes {
		if e.ID != id {
			continue
		}
		if err := checkUnique(nodes, d, id); err != nil {
			return nil, err
		}
		d.CreatedAt = e.CreatedAt
		if d.CreatedBy == "" {
			d.CreatedBy = e.CreatedBy
		}
		d.Version = e.Version + 1
		d.UpdatedAt = nextTime(nodes)
		d.Hash = d.ComputeHash()
		if d.Hash == e.Hash {
			d.ApprovedHash = e.ApprovedHash
		} else {
			d.ApprovedHash = "" // changed definition needs re-approval
		}
		*e = *d
		if err := save(dataDir, nodes); err != nil {
			return nil, err
		}
		return e, nil
	}
	return nil, ErrNotFound
}

// IsApproved reports whether this exact definition may run
// without review. The owner's own definitions (created_by "user",
// or legacy entries with no provenance) are ordinary nodes — no
// approval, ever. External definitions (agent-registered or
// file/workflow-imported) need one owner review of this hash.
func (d *Definition) IsApproved() bool {
	if d.ApprovedHash != "" {
		return d.ApprovedHash == d.ComputeHash()
	}
	return d.CreatedBy == "" || d.CreatedBy == "user"
}

// NeedsReview is the inverse, named for UI/API status fields.
func (d *Definition) NeedsReview() bool { return !d.IsApproved() }

// Approve locks the current hash as owner-approved.
func Approve(dataDir, id string) (*Definition, error) {
	defer lockLibrary(dataDir)()
	nodes, err := load(dataDir)
	if err != nil {
		return nil, err
	}
	for _, d := range nodes {
		if d.ID == id {
			d.ApprovedHash = d.Hash
			if err := save(dataDir, nodes); err != nil {
				return nil, err
			}
			return d, nil
		}
	}
	return nil, ErrNotFound
}

// Delete removes a definition. Already-instantiated canvas nodes
// keep their snapshot and remain executable.
func Delete(dataDir, id string) error {
	defer lockLibrary(dataDir)()
	nodes, err := load(dataDir)
	if err != nil {
		return err
	}
	for i, d := range nodes {
		if d.ID == id {
			return save(dataDir, append(nodes[:i], nodes[i+1:]...))
		}
	}
	return ErrNotFound
}
