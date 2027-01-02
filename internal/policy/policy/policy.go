// Package policy is the P0 policy engine: approval levels L0-L4, the
// registered capability list, program-side node validation (closed enums,
// scheme 4.1/16.6), and tolerant parsing of small-model output envelopes
// (scheme 16.6: program-side repair first, at most one model repair).
//
// Policy is not an anti-injection boundary by itself (scheme 16.5): it
// decides what needs a human, based on the node's declared side effect
// and requested permissions — never on model-written prose.
package policy

import (
	"fmt"
	"strings"

	"lever/internal/kernel"
)

// NodeSpec is policy's own view of a node (M12 step 3): exactly
// the fields the policy engine reads, nothing else. Callers
// (handlers, convert, tools) project their workflow.Node onto it,
// so policy depends only on kernel value types — never on the
// workflow aggregate or on infrastructure.
type NodeSpec struct {
	ID          string
	Type        kernel.NodeType
	Preset      string
	Role        string
	Inputs      map[string]any
	Config      map[string]any
	Permissions []string
	TimeoutMs   int
	SideEffect  kernel.SideEffect
	DependsOn   []string
}

// Level is an approval level (scheme 10.2).
type Level int

const (
	L0 Level = iota // read authorized workspace / task state: automatic
	L1              // search, read public web, create new file: automatic, logged
	L2              // overwrite/move/batch-rename/download: preview then approve
	L3              // send/submit/upload/install/system change: approve every time
	L4              // pay, permanent delete, export credentials, open remote exec: forbidden in P0
)

func (l Level) String() string {
	if l < L0 || l > L4 {
		return fmt.Sprintf("L%d", int(l))
	}
	return [...]string{"L0", "L1", "L2", "L3", "L4"}[l]
}

// Decision is the policy verdict for one node. Allow means "may execute
// now without asking"; NeedApproval means a human must decide first. In
// P0 an L4 node is never Allow, even with approval (contract: destructive
// is forbidden outright).
type Decision struct {
	Allow        bool
	NeedApproval bool
	Level        Level
	// Reason is the user-facing wording (approval card);
	// ReasonEN is its English twin for model-facing envelopes
	// (system-authored prompt text is never Chinese). Empty
	// ReasonEN falls back to Reason (already-English reasons).
	Reason   string
	ReasonEN string
}

// ModelReason returns the reason as the model should see it.
func (d Decision) ModelReason() string {
	if d.ReasonEN != "" {
		return d.ReasonEN
	}
	return d.Reason
}

// permissionLevels escalates a node when it requests a permission token
// above what its declared side effect suggests, so a node cannot declare
// read_only while asking for write/external/destructive powers.
var permissionLevels = map[string]Level{
	"file_list": L0, "file_read": L0, "file_walk": L0, "llm": L0,
	"approval": L0, "memory": L0, "memory_read": L0, "read_only": L0,
	"search": L1, "fetch": L1, "web_search": L1, "fetch_url": L1, "dispatch": L1,
	"memory_write": L2, "memory_propose": L2, "file_write": L2,
	"file_move": L2, "file_copy": L2, "file_trash": L2,
	"write": L2, "run_command": L2, "shell": L3,
	"external": L3, "browser": L3, "mcp": L3, "skill": L3,
	"destructive": L4,
}

// Presets is the closed preset vocabulary per node type, kept in sync
// with internal/workflow knownPresets (integration: one vocabulary for
// canvas, templates, policy and handlers). skill/mcp presets name a
// registered skill/server and are registry-checked at run time.
var Presets = map[kernel.NodeType]map[string]bool{
	kernel.NodeLLM:        {"fast": true, "accurate": true, "long": true},
	kernel.NodeTool:       {"file_list": true, "file_read": true, "run_command": true, "shell": true},
	kernel.NodeFile:       {"file_list": true, "file_read": true, "file_write": true, "file_move": true, "file_copy": true, "file_walk": true, "file_trash": true},
	kernel.NodeSearch:     {"web_search": true},
	kernel.NodeFetch:      {"fetch_url": true},
	kernel.NodeBrowser:    {"open_page": true, "snapshot": true, "act": true},
	kernel.NodeApproval:   {"approve": true},
	kernel.NodeMemory:     {"memory_read": true, "memory_propose": true},
	kernel.NodeTimer:      {"delay": true},
	kernel.NodeSchedule:   {"cron": true, "at_time": true},
	kernel.NodePrompt:     {"prompt": true},
	kernel.NodeLoop:       {"count": true, "each": true},
	kernel.NodeCondLoop:   {"while": true, "until": true},
	kernel.NodeKnowledge:  {"search": true, "read": true, "write_candidate": true},
	kernel.NodeCondition:  {"if_else": true},
	kernel.NodeClassifier: {"classify": true},
	kernel.NodeCode:       {"python": true, "javascript": true},
	kernel.NodeTemplate:   {"render": true},
	kernel.NodeAggregator: {"aggregate": true},
	kernel.NodeAssigner:   {"assign": true},
	kernel.NodeExtractor:  {"extract": true},
	kernel.NodeDocExtract: {"extract": true},
	kernel.NodeHTTP:       {"request": true},
	kernel.NodeStart:      {"start": true},
	kernel.NodeEnd:        {"end": true},
	kernel.NodeDispatch:   {"dispatch": true},
}

// Roles is the closed sub-agent role enum (BUILD-CONTRACT).
var Roles = map[string]bool{
	"researcher": true, "analyst": true, "coder": true, "reviewer": true,
	"planner": true, "operator": true, "writer": true,
}

// Decide maps a node to its approval level:
//
//	read_only (file_list/file_read/llm/memory read) -> L0, automatic
//	search/fetch read                               -> L1, automatic, logged
//	write                                           -> L2, approval
//	external                                        -> L3, approval
//	destructive                                     -> L4, forbidden in P0
//
// An empty SideEffect is inferred from the node type/preset (the P0
// built-ins are read-only); an unrecognized side effect or node type
// fails closed at L3. Requested permission tokens can only escalate the
// level, never lower it. An approval node itself is the gate, so it is
// allowed to run (it suspends its workflow for the human decision).
func Decide(n NodeSpec) Decision {
	if n.Type == kernel.NodeApproval {
		return Decision{Allow: true, Level: L0,
			Reason: "L0 approval node: suspends workflow for human decision"}
	}

	level, known := sideEffectLevel(n)
	if !known {
		return Decision{Allow: false, NeedApproval: true, Level: L3,
			Reason: fmt.Sprintf("L3 unknown side_effect %q / node type %q: fail closed, approval required",
				n.SideEffect, n.Type)}
	}
	for _, p := range n.Permissions {
		if pl, ok := permissionLevels[strings.ToLower(strings.TrimSpace(p))]; ok && pl > level {
			level = pl
		}
	}

	switch level {
	case L0:
		return Decision{Allow: true, Level: L0,
			Reason: "L0 read-only: automatic"}
	case L1:
		return Decision{Allow: true, Level: L1,
			Reason: "L1 read/search: automatic, logged"}
	case L2:
		return Decision{Allow: false, NeedApproval: true, Level: L2,
			Reason: "L2 write: preview and approval required"}
	case L3:
		return Decision{Allow: false, NeedApproval: true, Level: L3,
			Reason: "L3 external action: approval required every time"}
	default: // L4
		return Decision{Allow: false, NeedApproval: true, Level: L4,
			Reason: "L4 destructive action: forbidden in P0, not executable even with approval"}
	}
}

func sideEffectLevel(n NodeSpec) (Level, bool) {
	if n.Type == kernel.NodeCustom {
		// The definition snapshot decides, never the declared
		// side_effect: code/http/subgraph custom nodes are L3 even
		// when declared read_only (a subgraph's inner nodes are
		// judged again inside); prompt/template are L0; agent is
		// L1 like dispatch (the inner task gates dangerous
		// actions); a missing or unknown snapshot fails closed at
		// L3 (the executor loads the library entry and re-checks
		// approval there).
		if n.SideEffect == kernel.SideEffectDestructive {
			return L4, true
		}
		switch customKindOfSnapshot(n.Config["custom_definition"]) {
		case "prompt", "template":
			return L0, true
		case "agent":
			return L1, true
		default:
			return L3, true
		}
	}
	switch n.SideEffect {
	case kernel.SideEffectReadOnly:
		switch n.Type {
		case kernel.NodeSearch, kernel.NodeFetch, kernel.NodeDispatch:
			return L1, true // dispatch: inner task approval gates dangerous actions
		case kernel.NodeBrowser, kernel.NodeMCP, kernel.NodeSkill, kernel.NodeCode, kernel.NodeHTTP:
			return L3, true // declared read_only cannot downgrade these
		}
		if n.Preset == "shell" {
			return L3, true
		}
		if n.Preset == "run_command" {
			return L2, true
		}
		switch n.Preset {
		case "file_write", "file_move", "file_copy", "file_trash",
			"memory_propose", "write_candidate":
			return L2, true // declared read_only cannot downgrade writes
		}
		return L0, true
	case kernel.SideEffectWrite:
		return L2, true
	case kernel.SideEffectExternal:
		return L3, true
	case kernel.SideEffectDestructive:
		return L4, true
	case "":
		// Infer from type/preset; anything else is unknown and
		// fails closed in Decide.
		switch n.Type {
		case kernel.NodeLLM, kernel.NodeTimer, kernel.NodeSchedule, kernel.NodePrompt,
			kernel.NodeLoop, kernel.NodeCondLoop, kernel.NodeCondition,
			kernel.NodeClassifier, kernel.NodeTemplate, kernel.NodeAggregator,
			kernel.NodeAssigner, kernel.NodeExtractor, kernel.NodeDocExtract,
			kernel.NodeStart, kernel.NodeEnd:
			return L0, true
		case kernel.NodeKnowledge:
			if n.Preset == "write_candidate" {
				return L2, true
			}
			return L0, true
		case kernel.NodeCode, kernel.NodeHTTP:
			return L3, true
		case kernel.NodeMemory:
			if n.Preset == "memory_propose" {
				return L2, true
			}
			return L0, true
		case kernel.NodeTool, kernel.NodeFile:
			switch n.Preset {
			case "file_list", "file_read", "file_walk":
				return L0, true
			case "shell":
				return L3, true
			default:
				return L2, true
			}
		case kernel.NodeSearch, kernel.NodeFetch, kernel.NodeDispatch:
			return L1, true
		case kernel.NodeBrowser, kernel.NodeMCP, kernel.NodeSkill:
			return L3, true
		}
	}
	return L0, false
}

// Capabilities returns the registered-capability list shown to the
// model/UI. All ten node types are wired (integration build); skill/mcp
// entries are per-registry and listed by /api/capabilities.
func Capabilities() []map[string]any {
	mk := func(name, typ string, presets []string, level, effect, desc string) map[string]any {
		return map[string]any{"name": name, "type": typ, "presets": presets,
			"level": level, "side_effect": effect, "available": true, "reserved": false,
			"description": desc}
	}
	return []map[string]any{
		mk("llm", "llm", []string{"fast", "accurate", "long"}, "L0", "read_only", "Sub-agent task via dsh ACP (serial, isolated context)"),
		mk("tool", "tool", []string{"file_list", "file_read", "run_command", "shell"}, "L0-L3", "read_only", "Built-in tools / controlled command execution"),
		mk("file", "file", []string{"file_list", "file_read", "file_write", "file_move", "file_copy", "file_walk", "file_trash"}, "L0-L2", "write", "Workspace file operations (writes approval-gated)"),
		mk("search", "search", []string{"web_search"}, "L1", "read_only", "SearXNG web search (off/local/vps)"),
		mk("fetch", "fetch", []string{"fetch_url"}, "L1", "read_only", "Fetch a public web page as text (SSRF-guarded)"),
		mk("browser", "browser", []string{"open_page", "snapshot", "act"}, "L3", "external", "Headed browser, numbered-element snapshots, no streaming"),
		mk("approval", "approval", []string{"approve"}, "L0", "read_only", "Suspend this workflow for a human decision"),
		mk("memory", "memory", []string{"memory_read", "memory_propose"}, "L0-L2", "write", "Read memory / propose candidate memory"),
		mk("skill", "skill", nil, "L3", "external", "Approved, hash-locked skill"),
		mk("mcp", "mcp", nil, "L3", "external", "Approved MCP server tool (untrusted output)"),
		mk("timer", "timer", []string{"delay"}, "L0", "read_only", "Delay node: wait delay_ms/delay_seconds, then release downstream"),
		mk("schedule", "schedule", []string{"cron", "at_time"}, "L0", "read_only", "Scheduled trigger: wait for next cron minute or specified time, then release downstream"),
		mk("prompt", "prompt", []string{"prompt"}, "L0", "read_only", "Prompt node: stacks its prompt into downstream model input, in chain order"),
		mk("loop", "loop", []string{"count", "each"}, "L0", "read_only", "Loop container: runs its subgraph count times or per item, serially"),
		mk("condition_loop", "condition_loop", []string{"while", "until"}, "L0", "read_only", "Condition loop container: repeats subgraph until/while condition, max rounds capped"),
		mk("knowledge", "knowledge", []string{"search", "read", "write_candidate"}, "L0-L2", "read_only", "Knowledge retrieval (BM25+optional embedding) / wiki candidate write"),
		mk("condition", "condition", []string{"if_else"}, "L0", "read_only", "Condition branch: outputs branch=true/false, downstream config.branch gates execution"),
		mk("classifier", "classifier", []string{"classify"}, "L0", "read_only", "Question classifier: keyword rules or model, outputs category/branch"),
		mk("code", "code", []string{"python", "javascript"}, "L3", "external", "Sandboxed code execution (approval, timeout, no network env, stdin=inputs JSON)"),
		mk("template", "template", []string{"render"}, "L0", "read_only", "Template transform: {{var}} substitution from inputs"),
		mk("aggregator", "aggregator", []string{"aggregate"}, "L0", "read_only", "Variable aggregator: merges branch outputs (tolerates skipped branches)"),
		mk("assigner", "assigner", []string{"assign"}, "L0", "read_only", "Variable assigner: sets/overwrites workflow variables"),
		mk("extractor", "extractor", []string{"extract"}, "L0", "read_only", "Parameter extractor: regex/JSON fields or model extraction"),
		mk("doc_extract", "doc_extract", []string{"extract"}, "L0", "read_only", "Document extractor: txt/md/pdf in workspace to text"),
		mk("http", "http", []string{"request"}, "L3", "external", "HTTP request node (approval, SSRF-guarded, bounded response)"),
		mk("start", "start", []string{"start"}, "L0", "read_only", "Workflow start: declares entry variables"),
		mk("end", "end", []string{"end"}, "L0", "read_only", "Workflow end: collects final outputs"),
		mk("custom", "custom", nil, "L0-L3", "external", "User/agent-defined node (prompt/code/http/agent/template/subgraph, declared inputs/output ports/params; preset = definition id, snapshot hash-pinned; code/http/subgraph always L3 approval, agent L1, prompt/template L0)"),
		mk("dispatch", "dispatch", []string{"dispatch"}, "L1", "read_only", "Dispatch one disposable sub-agent task (fresh isolated session, serial lease, synchronous wait); dangerous inner actions still suspend for approval"),
	}
}

// ValidateNode checks a node against the closed enums program-side
// (scheme 16.6 slot validator): type, preset per type (synced with
// internal/workflow), role, side effect, timeout, dependency sanity,
// and that every requested permission is registered.
func ValidateNode(n NodeSpec) error {
	if strings.TrimSpace(n.ID) == "" {
		return fmt.Errorf("policy: node id is required")
	}
	if n.Role != "" && !Roles[n.Role] {
		return fmt.Errorf("policy: role %q is not a registered role", n.Role)
	}
	switch n.Type {
	case kernel.NodeCustom:
		// Preset is the custom-node definition id; the snapshot in
		// config (or the library entry) is validated by the
		// customnode package at convert/execute time.
		if !presetNameOK(n.Preset) {
			return fmt.Errorf("policy: custom preset %q must name a registered custom node definition", n.Preset)
		}
	case kernel.NodeSkill, kernel.NodeMCP:
		// Preset names a registered skill/server; registry-checked
		// (approved + hash-locked) at run time, well-formed here.
		if !presetNameOK(n.Preset) {
			return fmt.Errorf("policy: %s preset %q must name a registered %s", n.Type, n.Preset, n.Type)
		}
	default:
		presets, known := Presets[n.Type]
		if !known {
			return fmt.Errorf("policy: unknown node type %q", n.Type)
		}
		if n.Preset == "" && n.Type == kernel.NodeApproval {
			// approval preset defaults to "approve"
		} else if !presets[n.Preset] {
			return fmt.Errorf("policy: %s preset %q is not registered", n.Type, n.Preset)
		}
	}
	switch n.SideEffect {
	case "", kernel.SideEffectReadOnly, kernel.SideEffectWrite,
		kernel.SideEffectExternal, kernel.SideEffectDestructive:
	default:
		return fmt.Errorf("policy: unknown side_effect %q", n.SideEffect)
	}
	if n.TimeoutMs < 0 || n.TimeoutMs > 24*60*60*1000 {
		return fmt.Errorf("policy: timeout_ms %d out of range [0,%d]", n.TimeoutMs, 24*60*60*1000)
	}
	seenDep := map[string]bool{}
	for _, dep := range n.DependsOn {
		if strings.TrimSpace(dep) == "" {
			return fmt.Errorf("policy: node %s has an empty depends_on entry", n.ID)
		}
		if dep == n.ID {
			return fmt.Errorf("policy: node %s depends on itself", n.ID)
		}
		if seenDep[dep] {
			return fmt.Errorf("policy: node %s lists dependency %s twice", n.ID, dep)
		}
		seenDep[dep] = true
	}
	for _, p := range n.Permissions {
		if _, ok := permissionLevels[strings.ToLower(strings.TrimSpace(p))]; !ok {
			return fmt.Errorf("policy: unregistered permission %q", p)
		}
	}
	return nil
}

func presetNameOK(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i, r := range s {
		ok := r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '.' || r == '-'
		if i == 0 {
			ok = r >= 'a' && r <= 'z'
		}
		if !ok {
			return false
		}
	}
	return true
}

// customKindOfSnapshot extracts the execution kind from a raw
// custom-definition snapshot. The kind vocabulary is owned by
// workflow/customnode; policy deliberately parses the snapshot
// shape itself (no cross-module import) and fails closed:
// an unknown/missing kind returns "" and callers judge L3 /
// external, so a future kind can never silently downgrade.
func customKindOfSnapshot(v any) string {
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
	case "prompt", "code", "http", "agent", "template", "subgraph":
		return strings.ToLower(strings.TrimSpace(kind))
	}
	return ""
}
