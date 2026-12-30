package workflow

// Declarative node parameter schema (P1-1): the backend definition
// of what each of the 28 builtin node types takes. This table and
// the canvas form schema (frontend-src/src/nodeSchema.js) are two
// renderings of one contract, locked together by
// frontend-src/src/nodeSchema.snapshot.json: the frontend test
// asserts nodeSchema.js projects to the snapshot, the Go contract
// test (contract_test.go) asserts this table equals it. Change a
// field on either side -> regenerate the snapshot
// (node scripts/dump-node-schema.mjs) and update the other side,
// or a test fails.
//
// Presentation (label/help/placeholder/when-visibility) stays
// frontend-only; structure (key/kind/store/required/options/
// min/max, preset vocabulary, default preset, roles) lives here
// and drives backend validation: knownPresets, role/method/
// action/language/time_range/mode/op enums and numeric ranges in
// param_validation.go read from this table, not from literals.
//
// Custom nodes are not in the table: their inputs/params are
// declared per definition (internal/workflow/customnode) and
// rendered dynamically; they obey the same execution contract
// (contract.go).

// ParamField is one declared node parameter. Duplicate keys are
// allowed (e.g. file.path appears once per preset visibility
// group on the canvas); lookups return the first match.
type ParamField struct {
	Key      string
	Kind     string // text|textarea|number|select|switch|path|url|kv|kvlist|list|tags|json
	Store    string // "" = config, "preset", "objective"
	Required bool
	Options  []string // select vocabulary; nil = open
	Min      *float64
	Max      *float64
}

// NodeSchema is the declared parameter shape of one node type.
type NodeSchema struct {
	Type          NodeType
	DefaultPreset string
	Fields        []ParamField
}

func f64(v float64) *float64 { return &v }

// Roles is the closed sub-agent role vocabulary (canvas ROLES).
var Roles = []Role{RoleResearcher, RoleAnalyst, RoleCoder, RoleReviewer,
	RolePlanner, RoleOperator, RoleWriter}

var nodeSchemas = []NodeSchema{
	{Type: NodeLLM, DefaultPreset: "accurate", Fields: []ParamField{
		{Key: "preset", Kind: "select", Store: "preset", Options: []string{"accurate", "fast", "long"}},
		{Key: "role", Kind: "select", Options: []string{"researcher", "analyst", "coder", "reviewer", "planner", "operator", "writer"}},
		{Key: "objective", Kind: "textarea", Store: "objective", Required: true},
	}},
	{Type: NodeTool, DefaultPreset: "file_list", Fields: []ParamField{
		{Key: "preset", Kind: "select", Store: "preset", Options: []string{"file_list", "file_read", "run_command", "shell"}},
		{Key: "path", Kind: "path", Required: true},
		{Key: "path", Kind: "path", Required: true},
		{Key: "max_bytes", Kind: "number", Min: f64(0)},
		{Key: "program", Kind: "text", Required: true},
		{Key: "args", Kind: "list"},
		{Key: "script", Kind: "textarea", Required: true},
		{Key: "dir", Kind: "path"},
	}},
	{Type: NodeSkill, DefaultPreset: "", Fields: []ParamField{
		{Key: "preset", Kind: "text", Store: "preset", Required: true},
		{Key: "role", Kind: "select", Options: []string{"researcher", "analyst", "coder", "reviewer", "planner", "operator", "writer"}},
		{Key: "objective", Kind: "textarea", Store: "objective", Required: true},
	}},
	{Type: NodeMCP, DefaultPreset: "", Fields: []ParamField{
		{Key: "preset", Kind: "text", Store: "preset", Required: true},
		{Key: "tool", Kind: "text"},
		{Key: "args", Kind: "json"},
	}},
	{Type: NodeSearch, DefaultPreset: "web_search", Fields: []ParamField{
		{Key: "query", Kind: "text"},
		{Key: "language", Kind: "select", Options: []string{"", "zh-CN", "en"}},
		{Key: "time_range", Kind: "select", Options: []string{"", "day", "week", "month", "year"}},
		{Key: "categories", Kind: "text"},
	}},
	{Type: NodeFetch, DefaultPreset: "fetch_url", Fields: []ParamField{
		{Key: "url", Kind: "url", Required: true},
		{Key: "urls", Kind: "list"},
	}},
	{Type: NodeBrowser, DefaultPreset: "open_page", Fields: []ParamField{
		{Key: "preset", Kind: "select", Store: "preset", Options: []string{"open_page", "snapshot", "act"}},
		{Key: "url", Kind: "url", Required: true},
		{Key: "offset", Kind: "number", Min: f64(0)},
		{Key: "limit", Kind: "number", Min: f64(0)},
		{Key: "action", Kind: "select", Options: []string{"navigate", "snapshot", "click", "type", "press", "scroll", "wait", "screenshot", "source", "mouse", "screenshot_grid"}},
		{Key: "args.url", Kind: "url", Required: true},
		{Key: "args.ref", Kind: "number", Min: f64(0)},
		{Key: "args.text", Kind: "text"},
		{Key: "args.key", Kind: "text"},
		{Key: "args.dy", Kind: "number"},
		{Key: "args.selector", Kind: "text"},
		{Key: "args", Kind: "json"},
	}},
	{Type: NodeApproval, DefaultPreset: "approve", Fields: []ParamField{
		{Key: "title", Kind: "text", Required: true},
		{Key: "detail", Kind: "textarea"},
		{Key: "scope", Kind: "text"},
		{Key: "files", Kind: "list"},
		{Key: "commands", Kind: "list"},
	}},
	{Type: NodeMemory, DefaultPreset: "memory_read", Fields: []ParamField{
		{Key: "preset", Kind: "select", Store: "preset", Options: []string{"memory_read", "memory_propose"}},
		{Key: "query", Kind: "text"},
		{Key: "path", Kind: "path"},
		{Key: "key", Kind: "text"},
		{Key: "content", Kind: "textarea", Required: true},
	}},
	{Type: NodeFile, DefaultPreset: "file_list", Fields: []ParamField{
		{Key: "preset", Kind: "select", Store: "preset", Options: []string{"file_list", "file_read", "file_write", "file_move", "file_copy", "file_walk", "file_trash"}},
		{Key: "path", Kind: "path", Required: true},
		{Key: "path", Kind: "path", Required: true},
		{Key: "content", Kind: "textarea", Required: true},
		{Key: "from", Kind: "path", Required: true},
		{Key: "to", Kind: "path", Required: true},
		{Key: "overwrite", Kind: "switch"},
		{Key: "max_bytes", Kind: "number", Min: f64(0)},
		{Key: "max_entries", Kind: "number", Min: f64(0)},
	}},
	{Type: NodeTimer, DefaultPreset: "delay", Fields: []ParamField{
		{Key: "delay_seconds", Kind: "number", Required: true, Min: f64(0)},
	}},
	{Type: NodeSchedule, DefaultPreset: "cron", Fields: []ParamField{
		{Key: "preset", Kind: "select", Store: "preset", Options: []string{"cron", "at_time"}},
		{Key: "cron", Kind: "text", Required: true},
		{Key: "at", Kind: "text", Required: true},
	}},
	{Type: NodePrompt, DefaultPreset: "prompt", Fields: []ParamField{
		{Key: "prompt", Kind: "textarea", Required: true},
	}},
	{Type: NodeLoop, DefaultPreset: "count", Fields: []ParamField{
		{Key: "preset", Kind: "select", Store: "preset", Options: []string{"count", "each"}},
		{Key: "count", Kind: "number", Required: true, Min: f64(1), Max: f64(100)},
		{Key: "items", Kind: "list", Required: true},
		{Key: "extensions", Kind: "tags"},
		{Key: "batch_size", Kind: "number", Min: f64(1)},
	}},
	{Type: NodeCondLoop, DefaultPreset: "until", Fields: []ParamField{
		{Key: "preset", Kind: "select", Store: "preset", Options: []string{"until", "while"}},
		{Key: "op", Kind: "select", Options: []string{"contains", "not_contains", "equals", "gt", "lt", "gte", "lte", "status_ok"}},
		{Key: "arg", Kind: "text"},
		{Key: "max_iterations", Kind: "number", Required: true, Min: f64(1), Max: f64(100)},
	}},
	{Type: NodeKnowledge, DefaultPreset: "search", Fields: []ParamField{
		{Key: "preset", Kind: "select", Store: "preset", Options: []string{"search", "read", "write_candidate"}},
		{Key: "query", Kind: "text"},
		{Key: "top_k", Kind: "number", Min: f64(1), Max: f64(50)},
		{Key: "id", Kind: "text", Required: true},
		{Key: "title", Kind: "text", Required: true},
		{Key: "content", Kind: "textarea"},
		{Key: "category", Kind: "text"},
		{Key: "tags", Kind: "tags"},
	}},
	{Type: NodeCondition, DefaultPreset: "if_else", Fields: []ParamField{
		{Key: "op", Kind: "select", Options: []string{"contains", "not_contains", "equals", "gt", "lt", "gte", "lte", "status_ok"}},
		{Key: "arg", Kind: "text", Required: true},
		{Key: "text", Kind: "textarea"},
	}},
	{Type: NodeClassifier, DefaultPreset: "classify", Fields: []ParamField{
		{Key: "categories", Kind: "tags", Required: true},
		{Key: "rules", Kind: "kvlist"},
		{Key: "use_model", Kind: "switch"},
		{Key: "text", Kind: "textarea"},
	}},
	{Type: NodeCode, DefaultPreset: "python", Fields: []ParamField{
		{Key: "preset", Kind: "select", Store: "preset", Options: []string{"python", "javascript"}},
		{Key: "code", Kind: "textarea", Required: true},
		{Key: "timeout_ms", Kind: "number", Min: f64(0)},
	}},
	{Type: NodeTemplate, DefaultPreset: "render", Fields: []ParamField{
		{Key: "template", Kind: "textarea", Required: true},
		{Key: "variables", Kind: "kv"},
	}},
	{Type: NodeAggregator, DefaultPreset: "aggregate", Fields: []ParamField{
		{Key: "mode", Kind: "select", Options: []string{"", "concat_items"}},
	}},
	{Type: NodeAssigner, DefaultPreset: "assign", Fields: []ParamField{
		{Key: "assignments", Kind: "kv", Required: true},
	}},
	{Type: NodeExtractor, DefaultPreset: "extract", Fields: []ParamField{
		{Key: "fields", Kind: "tags", Required: true},
		{Key: "patterns", Kind: "kv"},
		{Key: "use_model", Kind: "switch"},
		{Key: "text", Kind: "textarea"},
	}},
	{Type: NodeDocExtract, DefaultPreset: "extract", Fields: []ParamField{
		{Key: "path", Kind: "path", Required: true},
	}},
	{Type: NodeHTTP, DefaultPreset: "request", Fields: []ParamField{
		{Key: "method", Kind: "select", Options: []string{"GET", "POST", "PUT", "PATCH", "DELETE", "HEAD"}},
		{Key: "url", Kind: "url", Required: true},
		{Key: "headers", Kind: "kv"},
		{Key: "body", Kind: "textarea"},
		{Key: "timeout_ms", Kind: "number", Min: f64(0)},
		{Key: "allow_private", Kind: "switch"},
	}},
	{Type: NodeStart, DefaultPreset: "start", Fields: []ParamField{
		{Key: "variables", Kind: "kv"},
	}},
	{Type: NodeEnd, DefaultPreset: "end", Fields: []ParamField{
		{Key: "output_keys", Kind: "tags"},
	}},
	{Type: NodeDispatch, DefaultPreset: "dispatch", Fields: []ParamField{
		{Key: "objective", Kind: "textarea", Store: "objective", Required: true},
		{Key: "role", Kind: "select", Options: []string{"researcher", "analyst", "coder", "reviewer", "planner", "operator", "writer"}},
		{Key: "context", Kind: "textarea"},
		{Key: "title", Kind: "text"},
		{Key: "timeout_ms", Kind: "number", Min: f64(0)},
	}},
}

// NodeSchemas returns the declared schema of every builtin node
// type (28; custom is definition-declared).
func NodeSchemas() []NodeSchema { return nodeSchemas }

// SchemaFor returns the declared schema of one builtin type.
func SchemaFor(t NodeType) (NodeSchema, bool) {
	for _, s := range nodeSchemas {
		if s.Type == t {
			return s, true
		}
	}
	return NodeSchema{}, false
}

// Field returns the first declared field with the given key.
func (s NodeSchema) Field(key string) (ParamField, bool) {
	for _, f := range s.Fields {
		if f.Key == key {
			return f, true
		}
	}
	return ParamField{}, false
}

// Presets is the closed preset vocabulary of the type: the preset
// field's options when declared, otherwise the single default
// preset. skill/mcp presets name registry entries and are open
// (nil here); custom presets name definitions (no schema).
func (s NodeSchema) Presets() []string {
	if s.Type == NodeSkill || s.Type == NodeMCP {
		return nil
	}
	if f, ok := s.Field("preset"); ok && len(f.Options) > 0 {
		return f.Options
	}
	if s.DefaultPreset != "" {
		return []string{s.DefaultPreset}
	}
	return nil
}

// FieldOptions returns the declared select vocabulary of a field
// (nil when the field is absent or open).
func FieldOptions(t NodeType, key string) []string {
	s, ok := SchemaFor(t)
	if !ok {
		return nil
	}
	f, ok := s.Field(key)
	if !ok {
		return nil
	}
	return f.Options
}
