// Package customnode defines user/agent-defined custom workflow
// nodes: a named definition with declared input fields, declared
// output ports and one execution kind (prompt | code | http).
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
// handlers (internal/compose), so approval, SSRF and sandbox rules
// are inherited, never re-implemented here. This package only owns
// the definition schema, validation and persistence; it imports no
// other internal package.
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
	"sync"
	"time"
	"unicode/utf8"
)

// Execution kinds. Exactly one per definition.
const (
	KindPrompt = "prompt" // rendered prompt -> llm handler (model lease)
	KindCode   = "code"   // python/javascript -> code handler (L3 approval)
	KindHTTP   = "http"   // HTTP request -> http handler (L3, SSRF-guarded)
)

// Input field types.
const (
	InputText    = "text"
	InputNumber  = "number"
	InputBoolean = "boolean"
	InputJSON    = "json"
)

const (
	FileName       = "custom-nodes.json"
	MaxDefinitions = 200
	MaxInputs      = 32
	MaxOutputs     = 16
	MaxNameRunes   = 80
	MaxDescRunes   = 500
	MaxPromptBytes = 32 << 10
	MaxCodeBytes   = 64 << 10
	MaxBodyBytes   = 64 << 10
	MaxHeaderCount = 32
	fileVersion    = 1
	defaultColor   = "#00897b"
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
}

// Port is one declared output port. The count of ports is
// len(Outputs); each becomes a source handle on the canvas and a
// key in the result envelope data (bind downstream with
// {{node_id.data.<port>}}).
type Port struct {
	Name  string `json:"name"`
	Label string `json:"label,omitempty"`
	Type  string `json:"type,omitempty"` // advisory: text|number|boolean|json
}

// Execution is the single execution method of a definition. Only
// the fields of the chosen kind are meaningful; the rest must be
// empty (validated, so a definition cannot smuggle a second,
// unreviewed payload).
type Execution struct {
	Kind string `json:"kind"` // prompt|code|http
	// prompt
	Prompt string `json:"prompt,omitempty"`
	Role   string `json:"role,omitempty"` // llm role preset, default researcher
	// code
	Language string `json:"language,omitempty"` // python|javascript
	Code     string `json:"code,omitempty"`
	// http
	Method  string            `json:"method,omitempty"` // default GET
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    string            `json:"body,omitempty"`
}

// Definition is one registered custom node type.
type Definition struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	Color       string    `json:"color,omitempty"`
	Inputs      []Field   `json:"inputs"`
	Outputs     []Port    `json:"outputs"`
	Execution   Execution `json:"execution"`
	CreatedBy   string    `json:"created_by,omitempty"` // "user" | "agent" (provenance only)
	Version     int       `json:"version"`
	Hash        string    `json:"hash"` // sha256 of the canonical definition (see ComputeHash)
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// ValidationError carries a stable machine-readable code for the API.
type ValidationError struct{ Code, Msg string }

func (e *ValidationError) Error() string { return e.Msg }

var (
	ErrNotFound = errors.New("custom node not found")
	ErrConflict = errors.New("custom node conflict")
)

func verr(code, format string, args ...any) error {
	return &ValidationError{Code: code, Msg: fmt.Sprintf(format, args...)}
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
	if d.Color == "" {
		d.Color = defaultColor
	}
	if d.Inputs == nil {
		d.Inputs = []Field{}
	}
	for i := range d.Inputs {
		d.Inputs[i].Name = strings.TrimSpace(d.Inputs[i].Name)
		if d.Inputs[i].Type == "" {
			d.Inputs[i].Type = InputText
		}
	}
	if d.Outputs == nil {
		d.Outputs = []Port{}
	}
	for i := range d.Outputs {
		d.Outputs[i].Name = strings.TrimSpace(d.Outputs[i].Name)
		if d.Outputs[i].Type == "" {
			d.Outputs[i].Type = InputText
		}
	}
	ex := &d.Execution
	ex.Kind = strings.ToLower(strings.TrimSpace(ex.Kind))
	ex.Language = strings.ToLower(strings.TrimSpace(ex.Language))
	ex.Method = strings.ToUpper(strings.TrimSpace(ex.Method))
	if ex.Kind == KindHTTP && ex.Method == "" {
		ex.Method = "GET"
	}
	if ex.Kind == KindPrompt && ex.Role == "" {
		ex.Role = "researcher"
	}
}

// Validate checks the definition contract. It assumes Normalize ran
// (defaults filled) but does not depend on server fields
// (version/hash/timestamps).
func (d *Definition) Validate() error {
	if d.ID != "" && !idPattern.MatchString(d.ID) {
		return verr("custom_node_bad_id", "id %q 须匹配 %s（小写字母开头）", d.ID, idPattern)
	}
	if d.Name == "" {
		return verr("custom_node_name_required", "自定义节点名称不能为空")
	}
	if utf8.RuneCountInString(d.Name) > MaxNameRunes {
		return verr("custom_node_name_too_long", "名称超过 %d 字上限", MaxNameRunes)
	}
	if utf8.RuneCountInString(d.Description) > MaxDescRunes {
		return verr("custom_node_description_too_long", "描述超过 %d 字上限", MaxDescRunes)
	}
	if d.Color != "" && !colorPattern.MatchString(d.Color) {
		return verr("custom_node_bad_color", "color %q 须为 #rrggbb", d.Color)
	}
	if d.CreatedBy != "" && d.CreatedBy != "user" && d.CreatedBy != "agent" {
		return verr("custom_node_bad_created_by", "created_by 只能是 user 或 agent")
	}
	if len(d.Inputs) > MaxInputs {
		return verr("custom_node_too_many_inputs", "输入字段 %d 个超过上限 %d", len(d.Inputs), MaxInputs)
	}
	seen := map[string]bool{}
	for _, f := range d.Inputs {
		if !fieldPattern.MatchString(f.Name) {
			return verr("custom_node_bad_input", "输入字段名 %q 须匹配 %s", f.Name, fieldPattern)
		}
		if reservedInputNames[f.Name] || strings.HasPrefix(f.Name, "_") {
			return verr("custom_node_reserved_input", "输入字段名 %q 是运行时保留名", f.Name)
		}
		if seen[f.Name] {
			return verr("custom_node_duplicate_input", "输入字段 %q 重复", f.Name)
		}
		seen[f.Name] = true
		switch f.Type {
		case InputText, InputNumber, InputBoolean, InputJSON:
		default:
			return verr("custom_node_bad_input_type", "输入字段 %q 类型 %q 不支持（text/number/boolean/json）", f.Name, f.Type)
		}
		if f.Default != nil {
			if _, err := CoerceValue(f, f.Default); err != nil {
				return err
			}
		}
	}
	if len(d.Outputs) == 0 {
		return verr("custom_node_no_outputs", "至少声明 1 个输出端口（outputs）")
	}
	if len(d.Outputs) > MaxOutputs {
		return verr("custom_node_too_many_outputs", "输出端口 %d 个超过上限 %d", len(d.Outputs), MaxOutputs)
	}
	seen = map[string]bool{}
	for _, p := range d.Outputs {
		if !fieldPattern.MatchString(p.Name) {
			return verr("custom_node_bad_output", "输出端口名 %q 须匹配 %s", p.Name, fieldPattern)
		}
		if seen[p.Name] {
			return verr("custom_node_duplicate_output", "输出端口 %q 重复", p.Name)
		}
		seen[p.Name] = true
		switch p.Type {
		case InputText, InputNumber, InputBoolean, InputJSON:
		default:
			return verr("custom_node_bad_output_type", "输出端口 %q 类型 %q 不支持（text/number/boolean/json）", p.Name, p.Type)
		}
	}
	return d.Execution.validate()
}

func (ex *Execution) validate() error {
	switch ex.Kind {
	case KindPrompt:
		if strings.TrimSpace(ex.Prompt) == "" {
			return verr("custom_node_missing_prompt", "prompt 执行方式须填写 execution.prompt")
		}
		if len(ex.Prompt) > MaxPromptBytes {
			return verr("custom_node_prompt_too_large", "prompt 超过 %d 字节上限", MaxPromptBytes)
		}
		if ex.Role != "" && !validRoles[ex.Role] {
			return verr("custom_node_bad_role", "role %q 不是已注册角色", ex.Role)
		}
		if ex.Code != "" || ex.URL != "" {
			return verr("custom_node_mixed_execution", "prompt 节点不能同时带 code/url")
		}
	case KindCode:
		if ex.Language != "python" && ex.Language != "javascript" {
			return verr("custom_node_bad_language", "code 执行方式 language 只能是 python 或 javascript")
		}
		if strings.TrimSpace(ex.Code) == "" {
			return verr("custom_node_missing_code", "code 执行方式须填写 execution.code")
		}
		if len(ex.Code) > MaxCodeBytes {
			return verr("custom_node_code_too_large", "code 超过 %d 字节上限", MaxCodeBytes)
		}
		if ex.Prompt != "" || ex.URL != "" {
			return verr("custom_node_mixed_execution", "code 节点不能同时带 prompt/url")
		}
	case KindHTTP:
		if !validMethods[ex.Method] {
			return verr("custom_node_bad_method", "http method %q 不支持（GET/POST/PUT/PATCH/DELETE/HEAD）", ex.Method)
		}
		u, err := url.Parse(strings.TrimSpace(ex.URL))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return verr("custom_node_bad_url", "http 执行方式须填写合法的 http/https execution.url")
		}
		if u.User != nil {
			return verr("custom_node_url_credentials", "url 内嵌凭据不允许")
		}
		if len(ex.Body) > MaxBodyBytes {
			return verr("custom_node_body_too_large", "body 超过 %d 字节上限", MaxBodyBytes)
		}
		if len(ex.Headers) > MaxHeaderCount {
			return verr("custom_node_too_many_headers", "headers 超过 %d 个上限", MaxHeaderCount)
		}
		for k := range ex.Headers {
			if strings.TrimSpace(k) == "" || strings.ContainsAny(k, " \t\r\n:") {
				return verr("custom_node_bad_header", "header 名 %q 不合法", k)
			}
			if secretHeaderRE.MatchString(k) {
				return verr("custom_node_secret_header",
					"header %q 疑似凭据：自定义节点定义会持久化并快照进配方，不能内嵌密钥", k)
			}
		}
		if ex.Prompt != "" || ex.Code != "" {
			return verr("custom_node_mixed_execution", "http 节点不能同时带 prompt/code")
		}
	default:
		return verr("custom_node_bad_kind", "execution.kind 只能是 prompt、code 或 http，收到 %q", ex.Kind)
	}
	return nil
}

// ComputeHash is the sha256 of the canonical definition content
// (everything except version/hash/timestamps). The canvas snapshot
// carries it; the executor recomputes and refuses a tampered
// snapshot instead of running unreviewed code.
func (d *Definition) ComputeHash() string {
	canonical := struct {
		ID          string    `json:"id"`
		Name        string    `json:"name"`
		Description string    `json:"description,omitempty"`
		Color       string    `json:"color,omitempty"`
		Inputs      []Field   `json:"inputs"`
		Outputs     []Port    `json:"outputs"`
		Execution   Execution `json:"execution"`
		CreatedBy   string    `json:"created_by,omitempty"`
	}{d.ID, d.Name, d.Description, d.Color, d.Inputs, d.Outputs, d.Execution, d.CreatedBy}
	raw, _ := json.Marshal(canonical)
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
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
// vocabulary: prompt is read-only model work; code/http are
// external and always approval-gated (policy enforces this even if
// a node declares read_only).
func (d *Definition) SideEffect() string {
	if d.Execution.Kind == KindPrompt {
		return "read_only"
	}
	return "external"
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
		return nil, verr("custom_node_no_snapshot", "节点缺少 custom_definition 快照")
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var d Definition
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, verr("custom_node_bad_snapshot", "custom_definition 快照无法解析：%v", err)
	}
	d.Normalize()
	if err := d.Validate(); err != nil {
		return nil, err
	}
	if d.ID == "" {
		return nil, verr("custom_node_bad_snapshot", "custom_definition 快照缺少 id")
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
	case KindPrompt, KindCode, KindHTTP:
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
		return nil, verr("custom_node_bad_input_value", "输入字段 %q 须为数字，收到 %v", f.Name, v)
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
		return nil, verr("custom_node_bad_input_value", "输入字段 %q 须为布尔值，收到 %v", f.Name, v)
	case InputJSON:
		if s, ok := v.(string); ok {
			if strings.TrimSpace(s) == "" {
				return nil, nil
			}
			var parsed any
			if err := json.Unmarshal([]byte(s), &parsed); err != nil {
				return nil, verr("custom_node_bad_input_value", "输入字段 %q 不是合法 JSON：%v", f.Name, err)
			}
			return parsed, nil
		}
		return v, nil
	}
	return v, nil
}

// ---- persistence (dataDir/custom-nodes.json) ----

// mu serializes every load-modify-save in this process (same model
// as recipes.json; one daemon owns dataDir).
var mu sync.Mutex

type fileShape struct {
	Version int           `json:"version"`
	Nodes   []*Definition `json:"nodes"`
}

// load reads the library. Missing file = empty library; corrupt
// file = error, never silently cleared.
func load(dataDir string) ([]*Definition, error) {
	raw, err := os.ReadFile(filepath.Join(dataDir, FileName))
	if errors.Is(err, os.ErrNotExist) {
		return []*Definition{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取自定义节点库失败：%w", err)
	}
	var f fileShape
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("自定义节点库文件 %s 已损坏（%v），未自动清空，请检查或移走该文件", FileName, err)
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
		d.Hash = d.ComputeHash()
	}
	return f.Nodes, nil
}

// save atomically persists the library (tmp + rename, 0600).
func save(dataDir string, nodes []*Definition) error {
	if nodes == nil {
		nodes = []*Definition{}
	}
	raw, err := json.MarshalIndent(fileShape{Version: fileVersion, Nodes: nodes}, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	tmpFile, err := os.CreateTemp(dataDir, FileName+".tmp-*")
	if err != nil {
		return err
	}
	tmp := tmpFile.Name()
	defer os.Remove(tmp)
	if _, err := tmpFile.Write(raw); err != nil {
		tmpFile.Close()
		return err
	}
	_ = tmpFile.Chmod(0o600)
	if err := tmpFile.Sync(); err != nil {
		tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	dst := filepath.Join(dataDir, FileName)
	if err := os.Rename(tmp, dst); err != nil {
		if werr := os.WriteFile(dst, raw, 0o600); werr != nil {
			return werr
		}
	}
	_ = os.Chmod(dst, 0o600)
	return nil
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
	mu.Lock()
	defer mu.Unlock()
	nodes, err := load(dataDir)
	if err != nil {
		return nil, err
	}
	sortNodes(nodes)
	return nodes, nil
}

// Get returns one definition by id.
func Get(dataDir, id string) (*Definition, error) {
	mu.Lock()
	defer mu.Unlock()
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
	mu.Lock()
	defer mu.Unlock()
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
		return nil, verr("custom_node_id_mismatch", "body id %q 与路径 id %q 不一致（id 不可改）", d.ID, id)
	}
	d.ID = id
	d.Normalize()
	if err := d.Validate(); err != nil {
		return nil, err
	}
	mu.Lock()
	defer mu.Unlock()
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
		*e = *d
		if err := save(dataDir, nodes); err != nil {
			return nil, err
		}
		return e, nil
	}
	return nil, ErrNotFound
}

// Delete removes a definition. Already-instantiated canvas nodes
// keep their snapshot and remain executable.
func Delete(dataDir, id string) error {
	mu.Lock()
	defer mu.Unlock()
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
