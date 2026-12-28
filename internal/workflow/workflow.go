// Package workflow implements the P1 workflow layer: the unified node
// contract with strict schema validation (P1-01), the DAG executor
// (P1-02), small-model discipline (P1-03), templates (P1-04),
// breakpoint/idempotency records (P1-09), Text-to-Workflow (P1-10) and
// the artifact index (P1-12).
//
// Storage is deliberately behind interfaces defined in this package
// (SideEffectStore, ArtifactIndex, SubmissionRegistry) with in-memory
// defaults, so the SQLite storage layer can be injected later without
// this package depending on its schema.
package workflow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// NodeType is the closed enum of node kinds (BUILD-CONTRACT). A model
// may only pick one of these; anything else is rejected program-side.
type NodeType string

const (
	NodeLLM        NodeType = "llm"
	NodeTool       NodeType = "tool"
	NodeSkill      NodeType = "skill"
	NodeMCP        NodeType = "mcp"
	NodeSearch     NodeType = "search"
	NodeFetch      NodeType = "fetch"
	NodeBrowser    NodeType = "browser"
	NodeApproval   NodeType = "approval"
	NodeMemory     NodeType = "memory"
	NodeFile       NodeType = "file"
	NodeTimer      NodeType = "timer"
	NodeSchedule   NodeType = "schedule"
	NodePrompt     NodeType = "prompt"
	NodeLoop       NodeType = "loop"
	NodeCondLoop   NodeType = "condition_loop"
	NodeKnowledge  NodeType = "knowledge"
	NodeCondition  NodeType = "condition"
	NodeClassifier NodeType = "classifier"
	NodeCode       NodeType = "code"
	NodeTemplate   NodeType = "template"
	NodeAggregator NodeType = "aggregator"
	NodeAssigner   NodeType = "assigner"
	NodeExtractor  NodeType = "extractor"
	NodeDocExtract NodeType = "doc_extract"
	NodeHTTP       NodeType = "http"
	NodeStart      NodeType = "start"
	NodeEnd        NodeType = "end"
	NodeDispatch   NodeType = "dispatch"
	NodeCustom     NodeType = "custom"
)

// NodeTypes lists every legal node type, sorted.
func NodeTypes() []NodeType {
	return []NodeType{NodeApproval, NodeBrowser, NodeFetch, NodeFile, NodeLLM,
		NodeCondLoop, NodeLoop, NodeMCP, NodeMemory, NodePrompt, NodeSchedule,
		NodeSearch, NodeSkill, NodeTimer, NodeTool,
		NodeKnowledge, NodeCondition, NodeClassifier, NodeCode, NodeTemplate, NodeAggregator, NodeAssigner, NodeExtractor, NodeDocExtract, NodeHTTP, NodeStart, NodeEnd, NodeDispatch, NodeCustom}
}

func (t NodeType) Valid() bool {
	switch t {
	case NodeLLM, NodeTool, NodeSkill, NodeMCP, NodeSearch, NodeFetch,
		NodeBrowser, NodeApproval, NodeMemory, NodeFile,
		NodeTimer, NodeSchedule, NodePrompt, NodeLoop, NodeCondLoop,
		NodeKnowledge, NodeCondition, NodeClassifier, NodeCode, NodeTemplate, NodeAggregator, NodeAssigner, NodeExtractor, NodeDocExtract, NodeHTTP, NodeStart, NodeEnd, NodeDispatch, NodeCustom:
		return true
	}
	return false
}

// IsModel reports whether the node consumes the single model lease.
// Model nodes always run strictly serially (P1-02).
func (t NodeType) IsModel() bool {
	return t == NodeLLM || t == NodeClassifier || t == NodeExtractor || t == NodeDispatch
}

// IsModelNode is the instance-level lease check: a custom node only
// consumes the single model lease when its definition snapshot says
// prompt; code/http custom nodes (and unknown snapshots, which fail
// closed at the policy gate before running) do not.
func (n Node) IsModelNode() bool {
	if n.Type == NodeCustom {
		return customKind(n.Config) == "prompt"
	}
	return n.Type.IsModel()
}

// customKind extracts execution.kind from a custom node's
// config.custom_definition snapshot without importing the
// customnode package (workflow stays dependency-light).
func customKind(config map[string]any) string {
	def, _ := config["custom_definition"].(map[string]any)
	ex, _ := def["execution"].(map[string]any)
	kind, _ := ex["kind"].(string)
	return strings.ToLower(strings.TrimSpace(kind))
}

// Role is the closed enum of sub-agent roles (BUILD-CONTRACT).
type Role string

const (
	RoleResearcher Role = "researcher"
	RoleAnalyst    Role = "analyst"
	RoleCoder      Role = "coder"
	RoleReviewer   Role = "reviewer"
	RolePlanner    Role = "planner"
	RoleOperator   Role = "operator"
	RoleWriter     Role = "writer"
)

func (r Role) Valid() bool {
	switch r {
	case "", RoleResearcher, RoleAnalyst, RoleCoder, RoleReviewer,
		RolePlanner, RoleOperator, RoleWriter:
		return true
	}
	return false
}

// SideEffect classifies what a node may do to the world. It drives
// approval levels (policy package) and safe-retry decisions (P1-09).
type SideEffect string

const (
	SideEffectReadOnly    SideEffect = "read_only"
	SideEffectWrite       SideEffect = "write"
	SideEffectExternal    SideEffect = "external"
	SideEffectDestructive SideEffect = "destructive"
)

func (s SideEffect) Valid() bool {
	switch s {
	case "", SideEffectReadOnly, SideEffectWrite, SideEffectExternal, SideEffectDestructive:
		return true
	}
	return false
}

// Effective returns the side effect, defaulting empty to read_only for
// pure-read node types and write for file nodes (fail towards asking).
func (n Node) EffectiveSideEffect() SideEffect {
	if n.SideEffect != "" {
		return n.SideEffect
	}
	switch n.Type {
	case NodeCustom:
		// prompt = read-only model work; code/http (and an unknown
		// or absent snapshot) fail towards external/approval.
		if customKind(n.Config) == "prompt" {
			return SideEffectReadOnly
		}
		return SideEffectExternal
	case NodeFile:
		if n.Preset == "file_list" || n.Preset == "file_read" || n.Preset == "file_walk" {
			return SideEffectReadOnly
		}
		return SideEffectWrite
	case NodeBrowser, NodeMCP:
		return SideEffectExternal
	default:
		return SideEffectReadOnly
	}
}

// Limits for node fields. Generous for humans, tight enough that a
// runaway model proposal is rejected instead of executed.
const (
	MaxNodesPerWorkflow = 64
	MaxTimeoutMs        = 30 * 60 * 1000 // 30 minutes
	MaxGoalRunes        = 500
	MaxSummaryRunes     = 500
)

var (
	nodeIDPattern  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,63}$`)
	varNamePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)
)

// Node is the unified node contract (P1-01):
// id/type/preset/role/goal/inputs/outputs/config/success_criteria/
// timeout/idempotency_key, plus dependency and side-effect metadata.
//
// Inputs values may contain variable bindings "{{node_id.output}}" or
// "{{node_id.data.key}}" which the scheduler resolves before execution
// (P1-02: the scheduler binds variables, the model never copies data).
type Node struct {
	ID              string         `json:"id"`
	Type            NodeType       `json:"type"`
	Preset          string         `json:"preset,omitempty"`
	Role            Role           `json:"role,omitempty"`
	Goal            string         `json:"goal,omitempty"`
	Inputs          map[string]any `json:"inputs,omitempty"`
	Outputs         []string       `json:"outputs,omitempty"`
	Config          map[string]any `json:"config,omitempty"`
	Permissions     []string       `json:"permissions,omitempty"`
	SuccessCriteria []string       `json:"success_criteria,omitempty"`
	TimeoutMs       int            `json:"timeout_ms,omitempty"`
	IdempotencyKey  string         `json:"idempotency_key,omitempty"`
	SideEffect      SideEffect     `json:"side_effect,omitempty"`
	DependsOn       []string       `json:"depends_on,omitempty"`
}

// Workflow is a validated DAG of nodes.
type Workflow struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Template string `json:"template,omitempty"`
	Nodes    []Node `json:"nodes"`
}

// Envelope is the fixed result envelope every node returns
// (BUILD-CONTRACT): {"status":"ok|failed|needs_approval",...}.
type Envelope struct {
	Status    string         `json:"status"`
	Summary   string         `json:"summary"`
	Artifacts []string       `json:"artifacts"`
	Data      map[string]any `json:"data,omitempty"`
	NextHint  string         `json:"next_hint,omitempty"`
}

const (
	StatusOK            = "ok"
	StatusFailed        = "failed"
	StatusNeedsApproval = "needs_approval"
)

// ValidateEnvelope strictly checks an envelope (P1-03). Unlike the
// tolerant policy.ParseEnvelope used for legacy P0 nodes, this is the
// P1 contract check: unknown status, missing summary or non-string
// artifacts are rejected, never repaired silently.
func ValidateEnvelope(e *Envelope) error {
	if e == nil {
		return fmt.Errorf("workflow: envelope is nil")
	}
	switch e.Status {
	case StatusOK, StatusFailed, StatusNeedsApproval:
	default:
		return fmt.Errorf("workflow: envelope status %q not in {ok, failed, needs_approval}", e.Status)
	}
	if strings.TrimSpace(e.Summary) == "" {
		return fmt.Errorf("workflow: envelope summary is required")
	}
	if len([]rune(e.Summary)) > MaxSummaryRunes {
		return fmt.Errorf("workflow: envelope summary exceeds %d runes", MaxSummaryRunes)
	}
	for _, a := range e.Artifacts {
		if strings.TrimSpace(a) == "" || strings.ContainsRune(a, '\x00') {
			return fmt.Errorf("workflow: envelope artifact %q is invalid", a)
		}
	}
	return nil
}

// OKEnvelope / FailedEnvelope / ApprovalEnvelope build valid envelopes.
func OKEnvelope(summary string, data map[string]any, artifacts []string) *Envelope {
	if artifacts == nil {
		artifacts = []string{}
	}
	return &Envelope{Status: StatusOK, Summary: summary, Artifacts: artifacts, Data: data}
}

func FailedEnvelope(summary, hint string) *Envelope {
	return &Envelope{Status: StatusFailed, Summary: summary, Artifacts: []string{}, NextHint: hint}
}

func ApprovalEnvelope(summary, hint string) *Envelope {
	return &Envelope{Status: StatusNeedsApproval, Summary: summary, Artifacts: []string{}, NextHint: hint}
}

// knownPresets is the closed preset set per node type where the program
// owns the vocabulary. skill/mcp presets name a registered skill/server
// and are checked against their registries at run time, so here they
// only need to be well-formed identifiers.
var knownPresets = map[NodeType]map[string]bool{
	NodeLLM:        {"fast": true, "accurate": true, "long": true},
	NodeTool:       {"file_list": true, "file_read": true, "run_command": true, "shell": true},
	NodeFile:       {"file_list": true, "file_read": true, "file_write": true, "file_move": true, "file_copy": true, "file_walk": true, "file_trash": true},
	NodeSearch:     {"web_search": true},
	NodeFetch:      {"fetch_url": true},
	NodeBrowser:    {"open_page": true, "snapshot": true, "act": true},
	NodeApproval:   {"approve": true},
	NodeMemory:     {"memory_read": true, "memory_propose": true},
	NodeTimer:      {"delay": true},
	NodeSchedule:   {"cron": true, "at_time": true},
	NodePrompt:     {"prompt": true},
	NodeLoop:       {"count": true, "each": true},
	NodeCondLoop:   {"while": true, "until": true},
	NodeKnowledge:  {"search": true, "read": true, "write_candidate": true},
	NodeCondition:  {"if_else": true},
	NodeClassifier: {"classify": true},
	NodeCode:       {"python": true, "javascript": true},
	NodeTemplate:   {"render": true},
	NodeAggregator: {"aggregate": true},
	NodeAssigner:   {"assign": true},
	NodeExtractor:  {"extract": true},
	NodeDocExtract: {"extract": true},
	NodeHTTP:       {"request": true},
	NodeStart:      {"start": true},
	NodeEnd:        {"end": true},
	NodeDispatch:   {"dispatch": true},
}

var presetPattern = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)

// ValidateNode checks one node against the contract. Illegal types or
// presets invented by a model are rejected (P1-01 acceptance).
func ValidateNode(n Node) error {
	if !nodeIDPattern.MatchString(n.ID) {
		return fmt.Errorf("workflow: node id %q must match %s", n.ID, nodeIDPattern)
	}
	if !n.Type.Valid() {
		return fmt.Errorf("workflow: node %s: type %q not in {%s}", n.ID, n.Type, joinTypes())
	}
	if !n.Role.Valid() {
		return fmt.Errorf("workflow: node %s: role %q is not a registered role", n.ID, n.Role)
	}
	if n.Type == NodeLLM && n.Role == "" {
		return fmt.Errorf("workflow: node %s: llm node requires a role preset", n.ID)
	}
	if presets, closed := knownPresets[n.Type]; closed {
		if n.Preset == "" && n.Type != NodeApproval {
			return fmt.Errorf("workflow: node %s: preset is required for type %s", n.ID, n.Type)
		}
		if n.Preset != "" && !presets[n.Preset] {
			return fmt.Errorf("workflow: node %s: preset %q is not registered for type %s", n.ID, n.Preset, n.Type)
		}
	} else { // skill / mcp / custom: registry-checked identifier (custom preset = definition id)
		if !presetPattern.MatchString(n.Preset) {
			return fmt.Errorf("workflow: node %s: preset %q must name a registered %s", n.ID, n.Preset, n.Type)
		}
	}
	if len([]rune(n.Goal)) > MaxGoalRunes {
		return fmt.Errorf("workflow: node %s: goal exceeds %d runes (one sentence only)", n.ID, MaxGoalRunes)
	}
	if n.TimeoutMs < 0 || n.TimeoutMs > MaxTimeoutMs {
		return fmt.Errorf("workflow: node %s: timeout_ms %d out of range [0,%d]", n.ID, n.TimeoutMs, MaxTimeoutMs)
	}
	if !n.SideEffect.Valid() {
		return fmt.Errorf("workflow: node %s: unknown side_effect %q", n.ID, n.SideEffect)
	}
	if n.EffectiveSideEffect() != SideEffectReadOnly && n.IdempotencyKey == "" {
		// Not fatal for hand-authored graphs: the executor derives a
		// key from workflow+node+input hash. But a declared key, when
		// present, must be well-formed.
	}
	if strings.ContainsAny(n.IdempotencyKey, " \t\r\n\x00") || len(n.IdempotencyKey) > 128 {
		return fmt.Errorf("workflow: node %s: idempotency_key is malformed", n.ID)
	}
	for _, out := range n.Outputs {
		if !varNamePattern.MatchString(out) {
			return fmt.Errorf("workflow: node %s: output name %q is invalid", n.ID, out)
		}
	}
	seen := map[string]bool{}
	for _, dep := range n.DependsOn {
		if dep == n.ID {
			return fmt.Errorf("workflow: node %s depends on itself", n.ID)
		}
		if !nodeIDPattern.MatchString(dep) {
			return fmt.Errorf("workflow: node %s: dependency %q is not a valid node id", n.ID, dep)
		}
		if seen[dep] {
			return fmt.Errorf("workflow: node %s lists dependency %s twice", n.ID, dep)
		}
		seen[dep] = true
	}
	for _, p := range n.Permissions {
		if !presetPattern.MatchString(p) {
			return fmt.Errorf("workflow: node %s: permission %q is malformed", n.ID, p)
		}
	}
	// Parameter VALUES (path looks like a sentence, bad URL,
	// out-of-range number, illegal enum) fail here, at submit
	// time, not mid-run in the task centre. Warnings do not block.
	for _, prob := range ValidateNodeParams(n) {
		// Missing required values are canvas/run problems, not a
		// contract violation: internally constructed nodes (tests,
		// containers) may fill them from upstream at run time.
		if prob.Blocking() && prob.Code != "missing_param_value" {
			return fmt.Errorf("workflow: node %s: %s [%s] fix: %s",
				n.ID, prob.Message, prob.Code, prob.Fix)
		}
	}
	return nil
}

func joinTypes() string {
	ts := NodeTypes()
	parts := make([]string, len(ts))
	for i, t := range ts {
		parts[i] = string(t)
	}
	sort.Strings(parts)
	return strings.Join(parts, ", ")
}

// Validate checks the whole workflow: node contracts, unique ids,
// dependency existence, binding references and acyclicity.
func (w *Workflow) Validate() error {
	if w == nil {
		return fmt.Errorf("workflow: workflow is nil")
	}
	if strings.TrimSpace(w.ID) == "" {
		return fmt.Errorf("workflow: id is required")
	}
	if len(w.Nodes) == 0 {
		return fmt.Errorf("workflow: at least one node is required")
	}
	if len(w.Nodes) > MaxNodesPerWorkflow {
		return fmt.Errorf("workflow: %d nodes exceeds limit %d", len(w.Nodes), MaxNodesPerWorkflow)
	}
	ids := map[string]bool{}
	for _, n := range w.Nodes {
		if err := ValidateNode(n); err != nil {
			return err
		}
		if ids[n.ID] {
			return fmt.Errorf("workflow: duplicate node id %q", n.ID)
		}
		ids[n.ID] = true
	}
	for _, n := range w.Nodes {
		for _, dep := range n.DependsOn {
			if !ids[dep] {
				return fmt.Errorf("workflow: node %s depends on unknown node %q", n.ID, dep)
			}
		}
		for _, ref := range BindingRefs(n) {
			if !ids[ref] {
				return fmt.Errorf("workflow: node %s binds input from unknown node %q", n.ID, ref)
			}
			if ref == n.ID {
				return fmt.Errorf("workflow: node %s binds input from itself", n.ID)
			}
		}
	}
	if _, err := TopoSort(w.Nodes); err != nil {
		return err
	}
	return nil
}

// NodeByID returns the node with the given id.
func (w *Workflow) NodeByID(id string) (Node, bool) {
	for _, n := range w.Nodes {
		if n.ID == id {
			return n, true
		}
	}
	return Node{}, false
}

// ParseWorkflow strictly decodes a workflow from JSON: unknown fields
// are rejected (fail-closed), then the contract is validated.
func ParseWorkflow(raw []byte) (*Workflow, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var w Workflow
	if err := dec.Decode(&w); err != nil {
		return nil, fmt.Errorf("workflow: invalid workflow JSON: %w", err)
	}
	if dec.More() {
		return nil, fmt.Errorf("workflow: trailing data after workflow JSON")
	}
	if err := w.Validate(); err != nil {
		return nil, err
	}
	return &w, nil
}

// ParseNode strictly decodes one node (used for model proposals).
func ParseNode(raw []byte) (Node, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var n Node
	if err := dec.Decode(&n); err != nil {
		return Node{}, fmt.Errorf("workflow: invalid node JSON: %w", err)
	}
	if err := ValidateNode(n); err != nil {
		return Node{}, err
	}
	return n, nil
}

// configInputKeys are the hand-authored node parameters (canvas
// nodeSchema.js) that handlers read from inputs rather than config.
// Config is the canonical store for hand-picked parameters — it is
// what recipes round-trip — so conversion lifts these keys into
// inputs when inputs does not already carry them. Branch gating
// (branch/branches) deliberately stays config-only: it is routing,
// not handler input.
var configInputKeys = []string{
	"path", "content", "from", "to", "overwrite", "max_bytes", "max_entries",
	"program", "args", "script", "dir",
	"query", "language", "time_range", "categories",
	"url", "urls", "action", "offset", "limit",
	"title", "detail", "scope", "files", "commands",
	"key", "value", "tool", "tool_name", "text",
}

// LiftConfigInputs copies hand-authored config parameters into
// inputs (existing inputs win) and normalizes legacy string forms
// (headers "Name: value" lines, assignments "k = v" lines,
// doc_extract source alias) into the map shapes handlers expect.
// Both maps are mutated in place; nil maps are tolerated.
func LiftConfigInputs(config, inputs map[string]any) {
	if config == nil {
		return
	}
	if _, ok := config["path"]; !ok {
		if src, ok := config["source"].(string); ok && src != "" {
			config["path"] = src
		}
	}
	for _, key := range []string{"headers", "assignments", "variables", "patterns", "rules"} {
		if s, ok := config[key].(string); ok {
			config[key] = ParseConfigMap(s, key == "headers")
		}
	}
	if inputs == nil {
		return
	}
	for _, k := range configInputKeys {
		if _, ok := inputs[k]; ok {
			continue
		}
		if v, ok := config[k]; ok && v != nil {
			if s, isStr := v.(string); isStr && strings.TrimSpace(s) == "" {
				continue
			}
			inputs[k] = v
		}
	}
}

// ParseConfigMap parses the line forms the canvas used to store
// ("Name: value" for headers, "key = value" otherwise) into a map.
// Values that parse as JSON scalars/objects keep their type.
func ParseConfigMap(text string, colon bool) map[string]any {
	out := map[string]any{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		i := strings.Index(line, ":")
		if !colon {
			if j := strings.Index(line, "="); j >= 0 && (i < 0 || j < i) {
				i = j
			}
		}
		if i <= 0 {
			continue
		}
		k := strings.TrimSpace(line[:i])
		v := strings.TrimSpace(line[i+1:])
		if k == "" {
			continue
		}
		if !colon && v != "" {
			var parsed any
			if json.Unmarshal([]byte(v), &parsed) == nil {
				switch parsed.(type) {
				case float64, bool, map[string]any, []any:
					out[k] = parsed
					continue
				}
			}
		}
		out[k] = v
	}
	return out
}

// ApplyBranchGate merges an edge branch value (condition true/false
// or a classifier category) into the downstream node's config gate
// (config.branches), preserving any gate already declared there.
func ApplyBranchGate(config map[string]any, branch string) {
	branch = strings.TrimSpace(branch)
	if config == nil || branch == "" || branch == "out" {
		return
	}
	seen := map[string]bool{}
	var branches []any
	var add func(v any)
	add = func(v any) {
		switch t := v.(type) {
		case string:
			for _, part := range splitBranchList(t) {
				if !seen[part] {
					seen[part] = true
					branches = append(branches, part)
				}
			}
		case []any:
			for _, e := range t {
				add(e)
			}
		case []string:
			for _, e := range t {
				add(e)
			}
		}
	}
	add(config["branch"])
	add(config["branches"])
	add(branch)
	config["branches"] = branches
	delete(config, "branch")
}
