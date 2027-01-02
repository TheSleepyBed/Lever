package browser

// Browser 2.0 Phase 4: accessibility-tree observation layer.
//
// browser_a11y_snapshot is deliberately distinct from the DOM
// browser_snapshot: the tool name differs, every result carries
// observation="a11y" (DOM results carry observation="dom"), the
// snapshot_id is prefixed "a11y-", and refs only mean anything
// together with that id. The raw AX tree (~400B/node in the
// Phase 1 prototype; 32 nodes ≈ 12.9KB raw vs ≈365B compressed)
// never reaches the model: ignored/generic/none/InlineTextBox
// nodes are dropped, only whitelisted state properties survive,
// input values are never included, and the result is filtered,
// paged and hard-capped with explicit truncation metadata.
//
// Ref invalidation (stale rules): an a11y snapshot_id dies when
//   - a newer observation (a11y or DOM) is taken on the session,
//   - the session navigates (any tool that re-snapshots after
//     acting therefore also invalidates it),
//   - the page crashes / the target is destroyed / the browser
//     process dies, or
//   - the live tree no longer contains the ref's backend node
//     with the same role+name (DOM changed under us) — checked
//     against a fresh tree before every click/type, so a stale
//     ref fails with browser_stale_snapshot instead of clicking
//     whatever now sits there.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"sort"
	"strings"
	"time"

	"lever/internal/infrastructure/errcode"
)

const (
	// Observation kinds: which layer produced a Snapshot.
	ObservationDOM  = "dom"
	ObservationA11y = "a11y"

	defaultA11yLimit = 80
	maxA11yLimit     = 200
	// Hard cap on the compact text handed to the model, whatever
	// limit the caller asked for. Truncation is explicit.
	maxA11yTextBytes = 24 << 10
)

// A11yNode is one compressed accessibility node. Ref is non-zero
// only for actionable nodes (click/type targets); static text
// carries no ref so the model cannot act on it.
type A11yNode struct {
	Ref        int    `json:"ref,omitempty"`
	Role       string `json:"role"`
	Name       string `json:"name,omitempty"`
	Depth      int    `json:"depth"`
	Actionable bool   `json:"actionable,omitempty"`
	Disabled   bool   `json:"disabled,omitempty"`
	Checked    *bool  `json:"checked,omitempty"`
	Expanded   *bool  `json:"expanded,omitempty"`
	Selected   bool   `json:"selected,omitempty"`
	Required   bool   `json:"required,omitempty"`
	Readonly   bool   `json:"readonly,omitempty"`
	Focused    bool   `json:"focused,omitempty"`
	Level      int    `json:"level,omitempty"`

	backendNodeID int64 // CDP backendDOMNodeId; never serialised
}

// A11yView is the compressed a11y observation attached to a
// Snapshot when observation="a11y".
type A11yView struct {
	// Text is the compact indented tree, one node per line:
	// `- button "Submit" [ref=3]`. This is the model-facing form.
	Text string `json:"text"`
	// Nodes is the same page of nodes, structured.
	Nodes []A11yNode `json:"nodes"`
	// Total counts kept nodes after filtering (before paging);
	// RawNodes counts the uncompressed tree; Dropped counts
	// ignored/generic/etc. nodes removed by compression.
	Total    int `json:"total_nodes"`
	RawNodes int `json:"raw_nodes"`
	Dropped  int `json:"dropped_nodes"`
	Offset   int `json:"offset"`
	Returned int `json:"returned_nodes"`
	// Truncated: more kept nodes exist beyond this page, or the
	// text cap cut the page. Never silent.
	Truncated bool `json:"truncated,omitempty"`
	// RawBytes/CompressedBytes make the compression ratio
	// observable (prototype: ~35x on a 32-node page).
	RawBytes        int `json:"raw_bytes"`
	CompressedBytes int `json:"compressed_bytes"`
	// Filter echoes the applied filter so the model knows this
	// is a partial view, not the whole page.
	Filter string `json:"filter,omitempty"`
	// Partial: this view came from a subtree (root_ref) or a
	// filter, not the full tree.
	Partial bool `json:"partial,omitempty"`
}

// A11yOptions controls one a11y snapshot: paging, filtering and
// partial (subtree) capture — the context-budget knobs.
type A11yOptions struct {
	Offset int
	Limit  int // <=0 = default, capped at maxA11yLimit
	// Roles filters to these roles (comma-separated in the tool
	// layer), e.g. ["button","link"].
	Roles []string
	// Query keeps nodes whose name contains it (case-insensitive).
	Query string
	// InteractiveOnly drops static text/headings.
	InteractiveOnly bool
	// RootRef, when >0, captures only the subtree under that ref
	// of the session's current a11y snapshot
	// (Accessibility.getPartialAXTree). The previous snapshot_id
	// must be supplied too, so a stale root cannot be reused.
	RootSnapshotID string
	RootRef        int
	// MaxDepth caps tree depth (Accessibility.getFullAXTree
	// depth); 0 = full tree.
	MaxDepth int
}

// a11ySnapshotState is the session's live a11y observation: the
// only refs click/type will accept under its snapshot_id.
type a11ySnapshotState struct {
	id          string
	url         string
	fingerprint string
	nodes       []A11yNode // all kept nodes, refs assigned
	byRef       map[int]*A11yNode
}

// rawAXNode mirrors the CDP Accessibility.AXNode subset we use.
// Value is deliberately not decoded: for textboxes it holds the
// typed content, which must never reach the model or logs.
type rawAXNode struct {
	NodeID     string `json:"nodeId"`
	Ignored    bool   `json:"ignored"`
	Role       axVal  `json:"role"`
	Name       axVal  `json:"name"`
	Properties []struct {
		Name  string `json:"name"`
		Value axVal  `json:"value"`
	} `json:"properties"`
	ChildIDs         []string `json:"childIds"`
	ParentID         string   `json:"parentId"`
	BackendDOMNodeID int64    `json:"backendDOMNodeId"`
}

type axVal struct {
	Value json.RawMessage `json:"value"`
}

func (v axVal) str() string {
	var s string
	if json.Unmarshal(v.Value, &s) == nil {
		return s
	}
	return ""
}

func (v axVal) boolean() (bool, bool) {
	var b bool
	if json.Unmarshal(v.Value, &b) == nil {
		return b, true
	}
	// checked can arrive as "true"/"false"/"mixed" strings.
	switch v.str() {
	case "true":
		return true, true
	case "false", "mixed":
		return false, true
	}
	return false, false
}

func (v axVal) number() int {
	var n float64
	if json.Unmarshal(v.Value, &n) == nil {
		return int(n)
	}
	return 0
}

// actionableRoles can be clicked/typed into via a ref.
var actionableRoles = map[string]bool{
	"button": true, "link": true, "textbox": true, "searchbox": true,
	"checkbox": true, "radio": true, "switch": true, "combobox": true,
	"listbox": true, "option": true, "menuitem": true, "menuitemcheckbox": true,
	"menuitemradio": true, "tab": true, "slider": true, "spinbutton": true,
	"treeitem": true, "gridcell": true,
}

// droppedRoles are structural noise: their children are promoted.
var droppedRoles = map[string]bool{
	"": true, "none": true, "generic": true, "InlineTextBox": true,
	"LineBreak": true, "presentation": true,
}

// compressAXTree turns raw CDP nodes into the compact kept list
// in tree (DFS) order. Pure function: unit-testable without a
// browser. Returns kept nodes (refs assigned to actionable ones
// that have a backend node), raw and dropped counts.
func compressAXTree(raw []rawAXNode) (kept []A11yNode, dropped int) {
	byID := make(map[string]*rawAXNode, len(raw))
	hasParent := map[string]bool{}
	for i := range raw {
		byID[raw[i].NodeID] = &raw[i]
	}
	for i := range raw {
		for _, c := range raw[i].ChildIDs {
			hasParent[c] = true
		}
	}
	var roots []*rawAXNode
	for i := range raw {
		if !hasParent[raw[i].NodeID] {
			roots = append(roots, &raw[i])
		}
	}
	seen := map[string]bool{}
	ref := 0
	var walk func(n *rawAXNode, depth int, parentName string)
	walk = func(n *rawAXNode, depth int, parentName string) {
		if n == nil || seen[n.NodeID] {
			return
		}
		seen[n.NodeID] = true
		role := n.Role.str()
		name := truncateStr(n.Name.str(), 120)
		// StaticText duplicating its parent's name (button/
		// heading/link label echo) and empty LabelText wrappers
		// are pure context cost.
		if n.Ignored || droppedRoles[role] ||
			(role == "StaticText" && name != "" && name == parentName) ||
			(role == "LabelText" && name == "") {
			dropped++
			for _, c := range n.ChildIDs {
				walk(byID[c], depth, parentName) // promote children
			}
			return
		}
		node := A11yNode{
			Role: role, Name: name,
			Depth: depth, backendNodeID: n.BackendDOMNodeID,
		}
		for _, p := range n.Properties {
			switch p.Name {
			case "disabled":
				if b, ok := p.Value.boolean(); ok {
					node.Disabled = b
				}
			case "checked":
				if b, ok := p.Value.boolean(); ok {
					node.Checked = &b
				}
			case "expanded":
				if b, ok := p.Value.boolean(); ok {
					node.Expanded = &b
				}
			case "selected":
				if b, ok := p.Value.boolean(); ok {
					node.Selected = b
				}
			case "required":
				if b, ok := p.Value.boolean(); ok {
					node.Required = b
				}
			case "readonly":
				if b, ok := p.Value.boolean(); ok {
					node.Readonly = b
				}
			case "focused":
				if b, ok := p.Value.boolean(); ok {
					node.Focused = b
				}
			case "level":
				node.Level = p.Value.number()
			}
		}
		if actionableRoles[role] && n.BackendDOMNodeID != 0 {
			node.Actionable = true
			ref++
			node.Ref = ref
		}
		kept = append(kept, node)
		for _, c := range n.ChildIDs {
			walk(byID[c], depth+1, name)
		}
	}
	for _, r := range roots {
		walk(r, 0, "")
	}
	// Orphans whose parent chain was cut (partial trees): append
	// in input order so nothing silently vanishes.
	for i := range raw {
		if !seen[raw[i].NodeID] {
			walk(&raw[i], 0, "")
		}
	}
	return kept, dropped
}

func a11yFingerprint(url string, nodes []A11yNode) string {
	h := fnv.New64a()
	fmt.Fprintf(h, "%s|%d", url, len(nodes))
	for _, n := range nodes {
		fmt.Fprintf(h, "|%d:%s:%s", n.backendNodeID, n.Role, n.Name)
	}
	return fmt.Sprintf("%016x", h.Sum64())
}

// filterA11yNodes applies role/query/interactive filters. Refs
// are preserved from the full kept list, so a filtered view's
// refs still resolve against the stored snapshot.
func filterA11yNodes(nodes []A11yNode, opts A11yOptions) []A11yNode {
	roles := map[string]bool{}
	for _, r := range opts.Roles {
		if r = strings.TrimSpace(strings.ToLower(r)); r != "" {
			roles[r] = true
		}
	}
	query := strings.ToLower(strings.TrimSpace(opts.Query))
	if len(roles) == 0 && query == "" && !opts.InteractiveOnly {
		return nodes
	}
	out := make([]A11yNode, 0, len(nodes))
	for _, n := range nodes {
		if len(roles) > 0 && !roles[strings.ToLower(n.Role)] {
			continue
		}
		if query != "" && !strings.Contains(strings.ToLower(n.Name), query) {
			continue
		}
		if opts.InteractiveOnly && !n.Actionable {
			continue
		}
		out = append(out, n)
	}
	return out
}

// renderA11yText renders one page of nodes as compact indented
// lines, stopping at the byte cap (truncated=true then).
func renderA11yText(nodes []A11yNode) (string, int, bool) {
	var b strings.Builder
	returned := 0
	for _, n := range nodes {
		indent := n.Depth
		if indent > 12 {
			indent = 12
		}
		line := strings.Repeat("  ", indent) + "- " + n.Role
		if n.Name != "" {
			line += " " + fmt.Sprintf("%q", n.Name)
		}
		if n.Ref > 0 {
			line += fmt.Sprintf(" [ref=%d]", n.Ref)
		}
		var flags []string
		if n.Disabled {
			flags = append(flags, "disabled")
		}
		if n.Checked != nil {
			flags = append(flags, fmt.Sprintf("checked=%v", *n.Checked))
		}
		if n.Expanded != nil {
			flags = append(flags, fmt.Sprintf("expanded=%v", *n.Expanded))
		}
		if n.Selected {
			flags = append(flags, "selected")
		}
		if n.Required {
			flags = append(flags, "required")
		}
		if n.Readonly {
			flags = append(flags, "readonly")
		}
		if n.Focused {
			flags = append(flags, "focused")
		}
		if n.Level > 0 {
			flags = append(flags, fmt.Sprintf("level=%d", n.Level))
		}
		if len(flags) > 0 {
			line += " (" + strings.Join(flags, ", ") + ")"
		}
		line += "\n"
		if b.Len()+len(line) > maxA11yTextBytes && returned > 0 {
			return b.String(), returned, true
		}
		b.WriteString(line)
		returned++
	}
	return b.String(), returned, false
}

// fetchAXTree pulls the raw tree (full or partial) over CDP.
func fetchAXTree(ctx context.Context, cdp *cdpClient, cdpSessionID string, opts A11yOptions, rootBackendID int64) ([]rawAXNode, int, error) {
	if _, err := cdp.call(ctx, cdpSessionID, "Accessibility.enable", nil); err != nil {
		return nil, 0, err
	}
	method := "Accessibility.getFullAXTree"
	params := map[string]any{}
	if rootBackendID != 0 {
		method = "Accessibility.getPartialAXTree"
		params["backendNodeId"] = rootBackendID
		params["fetchRelatives"] = false
	} else if opts.MaxDepth > 0 {
		params["depth"] = opts.MaxDepth
	}
	raw, err := cdp.call(ctx, cdpSessionID, method, params)
	if err != nil {
		return nil, 0, err
	}
	var res struct {
		Nodes []rawAXNode `json:"nodes"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, 0, &Error{Code: errcode.BrowserCDPError,
			Message: "unparseable Accessibility tree: " + err.Error()}
	}
	return res.Nodes, len(raw), nil
}

// A11ySnapshotAs captures owner's session page as a compressed
// accessibility tree (observation="a11y"), distinct from the DOM
// snapshot. The returned Snapshot.Elements stays empty: a11y
// nodes live in Snapshot.A11y, refs resolve only under the
// a11y- snapshot_id.
func (m *Manager) A11ySnapshotAs(ctx context.Context, owner Owner, sessionID string, opts A11yOptions) (*Snapshot, error) {
	return m.withSession(ctx, owner, sessionID, "browser_a11y_snapshot",
		func(ctx context.Context, cdp *cdpClient, sess *browserSession) (*Snapshot, error) {
			return m.a11ySnapshotSession(ctx, cdp, sess, opts)
		})
}

// A11ySnapshotForUser is the browser page's read-only a11y view
// (Phase 7): the human may inspect any session's accessibility
// tree, including an agent's isolated session, without taking
// ownership. It is reachable only from the owner session (the
// agent-token allowlist excludes the endpoint), never from a
// model tool. For a session the frontend does not own the
// capture is non-invasive: the agent's live a11y observation and
// snapshot id are restored afterwards, so its refs stay valid
// and the post-handback re-observe gate is not cleared; the
// returned refs are display-only in that case.
func (m *Manager) A11ySnapshotForUser(ctx context.Context, sessionID string, opts A11yOptions) (*Snapshot, error) {
	if err := m.checkEnabled(); err != nil {
		return nil, err
	}
	if sessionID == "" {
		sessionID = MainSessionID
	}
	m.sessionsMu.Lock()
	sess, ok := m.sessions[sessionID]
	m.sessionsMu.Unlock()
	if !ok {
		return nil, &Error{Code: errcode.BrowserSessionNotFound, Retryable: true,
			Message: fmt.Sprintf("browser session %q does not exist; refresh the status to see existing sessions first", sessionID)}
	}
	return m.withResolvedSession(ctx, OwnerFrontend, sess, "browser_a11y_snapshot", false,
		func(ctx context.Context, cdp *cdpClient, sess *browserSession) (*Snapshot, error) {
			own := sess.getOwner().Kind == "frontend" || sess.getOwner().Kind == "system"
			prevA11y := sess.a11y
			sess.infoMu.RLock()
			prevSnapID := sess.lastSnapshotID
			sess.infoMu.RUnlock()
			snap, err := m.a11ySnapshotSession(ctx, cdp, sess, opts)
			if err == nil && !own {
				sess.a11y = prevA11y
				sess.infoMu.Lock()
				sess.lastSnapshotID = prevSnapID
				sess.infoMu.Unlock()
			}
			return snap, err
		})
}

func (m *Manager) a11ySnapshotSession(ctx context.Context, cdp *cdpClient, sess *browserSession, opts A11yOptions) (*Snapshot, error) {
	if err := m.enforceCurrentURL(ctx, cdp, sess, "a11y_snapshot"); err != nil {
		return nil, err
	}
	cdpSessionID, _, _ := sess.cdpIDs()
	var rootBackendID int64
	partial := opts.Query != "" || len(opts.Roles) > 0 || opts.InteractiveOnly || opts.MaxDepth > 0
	if opts.RootRef > 0 {
		prev := sess.a11y
		if prev == nil || opts.RootSnapshotID == "" || opts.RootSnapshotID != prev.id {
			return nil, staleA11yError(opts.RootSnapshotID, sess)
		}
		node, ok := prev.byRef[opts.RootRef]
		if !ok {
			return nil, &Error{Code: errcode.BrowserBadRef,
				Message: fmt.Sprintf("root_ref %d not in a11y snapshot %q", opts.RootRef, prev.id)}
		}
		rootBackendID = node.backendNodeID
		partial = true
	}
	rawNodes, rawBytes, err := fetchAXTree(ctx, cdp, cdpSessionID, opts, rootBackendID)
	if err != nil {
		return nil, err
	}
	kept, dropped := compressAXTree(rawNodes)
	var loc struct {
		URL   string `json:"url"`
		Title string `json:"title"`
	}
	_ = cdp.evaluate(ctx, cdpSessionID,
		`JSON.stringify({url: location.href, title: document.title || ''})`, &loc)

	sess.snapSeq++
	h := fnv.New32a()
	fmt.Fprintf(h, "a11y|%s|%s|%d|%d", sess.id, loc.URL, len(kept), sess.snapSeq)
	id := fmt.Sprintf("a11y-%s-%d-%08x", sess.id, sess.snapSeq, h.Sum32())
	state := &a11ySnapshotState{
		id: id, url: loc.URL, nodes: kept,
		fingerprint: a11yFingerprint(loc.URL, kept),
		byRef:       make(map[int]*A11yNode, len(kept)),
	}
	for i := range state.nodes {
		if state.nodes[i].Ref > 0 {
			state.byRef[state.nodes[i].Ref] = &state.nodes[i]
		}
	}
	// A new observation replaces the old one (stale rule); the
	// DOM snapshot is left in place but its id differs, so refs
	// can never be confused across layers.
	sess.a11y = state
	sess.infoMu.Lock()
	sess.url, sess.title = loc.URL, truncateStr(loc.Title, 200)
	sess.lastSnapshotID = id
	sess.infoMu.Unlock()

	filtered := filterA11yNodes(kept, opts)
	limit := opts.Limit
	if limit <= 0 {
		limit = defaultA11yLimit
	}
	if limit > maxA11yLimit {
		limit = maxA11yLimit
	}
	offset := opts.Offset
	if offset < 0 {
		offset = 0
	}
	if offset > len(filtered) {
		offset = len(filtered)
	}
	end := offset + limit
	if end > len(filtered) {
		end = len(filtered)
	}
	page := filtered[offset:end]
	text, returned, textTruncated := renderA11yText(page)
	if returned < len(page) {
		page = page[:returned]
	}
	filterDesc := describeA11yFilter(opts)
	view := &A11yView{
		Text: text, Nodes: append([]A11yNode{}, page...),
		Total: len(filtered), RawNodes: len(rawNodes), Dropped: dropped,
		Offset: offset, Returned: returned,
		Truncated:       end < len(filtered) || textTruncated,
		RawBytes:        rawBytes,
		CompressedBytes: len(text),
		Filter:          filterDesc,
		Partial:         partial,
	}
	m.appendLog(ActionLogEntry{Action: "a11y_snapshot", SessionID: sess.id, OK: true,
		URL: loc.URL,
		Detail: fmt.Sprintf("raw=%d kept=%d returned=%d raw_bytes=%d compressed_bytes=%d partial=%v",
			len(rawNodes), len(filtered), returned, rawBytes, len(text), partial)})
	return &Snapshot{
		ID: id, URL: sanitizeHref(loc.URL), Title: truncateStr(loc.Title, 200),
		Elements: []Element{}, Total: len(filtered), Offset: offset,
		Truncated: view.Truncated, Captured: time.Now(), Untrusted: true,
		Warning:       untrustedWarning + " accessibility-tree observation (not DOM snapshot); refs valid only with this snapshot_id until navigation or a newer snapshot",
		ContentSource: ContentSourceWebPage,
		Observation:   ObservationA11y,
		A11y:          view,
	}, nil
}

func describeA11yFilter(opts A11yOptions) string {
	var parts []string
	if len(opts.Roles) > 0 {
		parts = append(parts, "roles="+strings.Join(opts.Roles, ","))
	}
	if opts.Query != "" {
		parts = append(parts, "query="+opts.Query)
	}
	if opts.InteractiveOnly {
		parts = append(parts, "interactive_only=true")
	}
	if opts.RootRef > 0 {
		parts = append(parts, fmt.Sprintf("root_ref=%d", opts.RootRef))
	}
	if opts.MaxDepth > 0 {
		parts = append(parts, fmt.Sprintf("max_depth=%d", opts.MaxDepth))
	}
	sort.Strings(parts)
	return strings.Join(parts, " ")
}

func staleA11yError(snapshotID string, sess *browserSession) *Error {
	current := "none"
	if sess.a11y != nil {
		current = sess.a11y.id
	}
	return &Error{Code: errcode.BrowserStaleSnapshot, Retryable: true,
		Message: fmt.Sprintf("a11y snapshot_id %q is stale (current %q); refs die on navigation, a newer snapshot, crash, or DOM change — take a fresh browser_a11y_snapshot", snapshotID, current)}
}

// invalidateA11y drops the session's a11y refs. Called on
// navigation, DOM re-snapshot, crash/destroy and process death.
// Caller holds sess sem, except crash events (infoMu-guarded
// pointer swap is not used; the field is only read under sem,
// and clearing it from the event goroutine races only with a
// concurrent clear — use the atomic-free approach: events set
// sess.dead, and withSession clears before the next op).
func (s *browserSession) invalidateA11y() { s.a11y = nil }

// resolveA11yRef validates snapshot_id + ref and re-checks the
// live tree: the backend node must still exist with the same
// role+name on the same URL, else the ref is stale.
func (m *Manager) resolveA11yRef(ctx context.Context, cdp *cdpClient, sess *browserSession, snapshotID string, ref int) (*A11yNode, error) {
	state := sess.a11y
	if state == nil || snapshotID == "" || snapshotID != state.id {
		return nil, staleA11yError(snapshotID, sess)
	}
	node, ok := state.byRef[ref]
	if !ok {
		return nil, &Error{Code: errcode.BrowserBadRef,
			Message: fmt.Sprintf("a11y ref %d not in snapshot %q (actionable refs only; static nodes have no ref)", ref, state.id)}
	}
	if node.Disabled {
		return nil, &Error{Code: errcode.BrowserElementDisabled,
			Message: fmt.Sprintf("a11y element %d (%s %q) is disabled", ref, node.Role, node.Name)}
	}
	cdpSessionID, _, _ := sess.cdpIDs()
	var current string
	if err := cdp.evaluate(ctx, cdpSessionID, `JSON.stringify(location.href)`, &current); err == nil {
		if current != state.url {
			sess.invalidateA11y()
			return nil, staleA11yError(snapshotID, sess)
		}
	}
	rawNodes, _, err := fetchAXTree(ctx, cdp, cdpSessionID, A11yOptions{}, 0)
	if err != nil {
		return nil, err
	}
	live, _ := compressAXTree(rawNodes)
	for _, n := range live {
		if n.backendNodeID == node.backendNodeID {
			if n.Role == node.Role && n.Name == node.Name {
				return node, nil
			}
			break // same backend node, different identity: DOM mutated
		}
	}
	sess.invalidateA11y()
	return nil, &Error{Code: errcode.BrowserStaleSnapshot, Retryable: true,
		Message: fmt.Sprintf("a11y ref %d (%s %q) no longer matches the live page (DOM changed); take a fresh browser_a11y_snapshot", ref, node.Role, node.Name)}
}

// a11yElementDescriptor resolves the live DOM element behind an
// a11y node for approval classification (tag/type/label/href/
// password). Best-effort: on any failure it falls back to the
// AX role+name, which still feeds the high-risk word list.
func (m *Manager) a11yElementDescriptor(ctx context.Context, cdp *cdpClient, sess *browserSession, node *A11yNode) Element {
	el := Element{Ref: node.Ref, Tag: node.Role, Role: node.Role, Text: node.Name, Label: node.Name}
	cdpSessionID, _, _ := sess.cdpIDs()
	raw, err := cdp.call(ctx, cdpSessionID, "DOM.resolveNode",
		map[string]any{"backendNodeId": node.backendNodeID})
	if err != nil {
		return el
	}
	var resolved struct {
		Object struct {
			ObjectID string `json:"objectId"`
		} `json:"object"`
	}
	if json.Unmarshal(raw, &resolved) != nil || resolved.Object.ObjectID == "" {
		return el
	}
	raw, err = cdp.call(ctx, cdpSessionID, "Runtime.callFunctionOn", map[string]any{
		"objectId": resolved.Object.ObjectID,
		"functionDeclaration": `function() {
			const el = this;
			return JSON.stringify({
				tag: (el.tagName || '').toLowerCase(),
				type: (el.type || '').toLowerCase(),
				text: (el.innerText || '').trim().replace(/\s+/g, ' ').slice(0, 120),
				label: (el.getAttribute && (el.getAttribute('aria-label') || '')) || '',
				placeholder: (el.placeholder || '').slice(0, 80),
				autocomplete: el.autocomplete || '',
				href: el.href || '',
				is_password: el.type === 'password'
			});
		}`,
		"returnByValue": true,
	})
	if err != nil {
		return el
	}
	var res struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &res) != nil || res.Result.Value == "" {
		return el
	}
	var live Element
	if json.Unmarshal([]byte(res.Result.Value), &live) != nil {
		return el
	}
	live.Ref = node.Ref
	live.Role = node.Role
	if live.Text == "" {
		live.Text = node.Name
	}
	if live.Label == "" {
		live.Label = node.Name
	}
	live.Href = sanitizeHref(live.Href)
	return live
}

// clickA11yRef clicks via backend node box model + real mouse
// events (same input path as DOM refs).
func (m *Manager) clickA11yRef(ctx context.Context, owner Owner, cdp *cdpClient, sess *browserSession, snapshotID string, ref int, approved bool) (*Snapshot, error) {
	node, err := m.resolveA11yRef(ctx, cdp, sess, snapshotID, ref)
	if err != nil {
		m.appendLog(ActionLogEntry{Action: "click", SessionID: sess.id, Ref: ref, OK: false, Code: errCode(err), Detail: "a11y"})
		return nil, err
	}
	el := m.a11yElementDescriptor(ctx, cdp, sess, node)
	if needs, reason := classifyClick(el); needs {
		pageURL := sess.info().URL
		if err := m.approvalGate(approvalBinding{
			owner: owner, sessionID: sess.id, tool: "browser_click",
			argsHash:   hashArgs(fmt.Sprint(ref)),
			snapshotID: snapshotID, ref: ref,
			identity: elementIdentity(el, pageURL),
			reason:   "a11y: " + reason, target: el.Tag + " " + el.Text + " " + el.Label,
			pageURL: pageURL,
			replay: func() error {
				_, err := m.ClickAs(context.Background(), owner, sess.id, snapshotID, ref, true)
				return err
			},
		}, approved); err != nil {
			return nil, err
		}
	}
	cdpSessionID, _, _ := sess.cdpIDs()
	_, _ = cdp.call(ctx, cdpSessionID, "DOM.scrollIntoViewIfNeeded",
		map[string]any{"backendNodeId": node.backendNodeID})
	raw, err := cdp.call(ctx, cdpSessionID, "DOM.getBoxModel",
		map[string]any{"backendNodeId": node.backendNodeID})
	if err != nil {
		return nil, err
	}
	var box struct {
		Model struct {
			Content []float64 `json:"content"`
		} `json:"model"`
	}
	if json.Unmarshal(raw, &box) != nil || len(box.Model.Content) < 8 {
		return nil, &Error{Code: errcode.BrowserElementGone, Retryable: true,
			Message: fmt.Sprintf("a11y element %d has no layout box (hidden or removed); re-snapshot", ref)}
	}
	c := box.Model.Content
	x := (c[0] + c[2] + c[4] + c[6]) / 4
	y := (c[1] + c[3] + c[5] + c[7]) / 4
	if hx, hy, herr := m.hitTestBackendNode(ctx, cdp, sess, node.backendNodeID, x, y); herr != nil {
		m.appendLog(ActionLogEntry{Action: "click", SessionID: sess.id, Ref: ref, OK: false, Code: errCode(herr), Detail: "a11y"})
		return nil, herr
	} else {
		x, y = hx, hy
	}
	for _, ev := range []string{"mousePressed", "mouseReleased"} {
		if _, err := cdp.call(ctx, cdpSessionID, "Input.dispatchMouseEvent", map[string]any{
			"type": ev, "x": x, "y": y, "button": "left", "clickCount": 1,
		}); err != nil {
			m.appendLog(ActionLogEntry{Action: "click", SessionID: sess.id, Ref: ref, OK: false, Code: errCode(err), Detail: "a11y"})
			return nil, err
		}
	}
	m.appendLog(ActionLogEntry{Action: "click", SessionID: sess.id, Ref: ref, OK: true,
		Detail: "a11y " + truncateStr(node.Role+" "+node.Name, 80)})
	return m.afterAction(ctx, cdp, sess, "click")
}

// typeA11yRef focuses via backend node and inserts text (same
// approval rules as DOM refs; text never logged).
func (m *Manager) typeA11yRef(ctx context.Context, owner Owner, cdp *cdpClient, sess *browserSession, snapshotID string, ref int, text string, clear, approved bool) (*Snapshot, error) {
	node, err := m.resolveA11yRef(ctx, cdp, sess, snapshotID, ref)
	if err != nil {
		m.appendLog(ActionLogEntry{Action: "type", SessionID: sess.id, Ref: ref, OK: false, Code: errCode(err), Detail: "a11y"})
		return nil, err
	}
	el := m.a11yElementDescriptor(ctx, cdp, sess, node)
	if el.Type == "file" {
		return nil, &Error{Code: errcode.BrowserUploadForbidden,
			Message: "ref is a file input; use browser_upload (workspace file, human approval) instead of typing a path"}
	}
	if needs, reason := classifyType(el); needs {
		pageURL := sess.info().URL
		if err := m.approvalGate(approvalBinding{
			owner: owner, sessionID: sess.id, tool: "browser_type",
			argsHash: hashArgs(fmt.Sprint(ref), fmt.Sprint(clear),
				fmt.Sprint(len([]rune(text))), hashArgs(text)),
			snapshotID: snapshotID, ref: ref,
			identity: elementIdentity(el, pageURL),
			reason:   "a11y: " + reason, target: el.Tag + " " + el.Label,
			pageURL: pageURL,
			replay: func() error {
				_, err := m.TypeAs(context.Background(), owner, sess.id, snapshotID, ref, text, clear, true)
				return err
			},
		}, approved); err != nil {
			return nil, err
		}
	}
	cdpSessionID, _, _ := sess.cdpIDs()
	_, _ = cdp.call(ctx, cdpSessionID, "DOM.scrollIntoViewIfNeeded",
		map[string]any{"backendNodeId": node.backendNodeID})
	if _, err := cdp.call(ctx, cdpSessionID, "DOM.focus",
		map[string]any{"backendNodeId": node.backendNodeID}); err != nil {
		return nil, &Error{Code: errcode.BrowserElementGone, Retryable: true,
			Message: fmt.Sprintf("a11y element %d cannot be focused (gone or not editable); re-snapshot", ref)}
	}
	if clear {
		for _, ev := range []map[string]any{
			{"type": "keyDown", "key": "a", "code": "KeyA", "modifiers": 2},
			{"type": "keyUp", "key": "a", "code": "KeyA", "modifiers": 2},
			{"type": "keyDown", "key": "Backspace", "code": "Backspace"},
			{"type": "keyUp", "key": "Backspace", "code": "Backspace"},
		} {
			_, _ = cdp.call(ctx, cdpSessionID, "Input.dispatchKeyEvent", ev)
		}
	}
	if _, err := cdp.call(ctx, cdpSessionID, "Input.insertText", map[string]any{"text": text}); err != nil {
		m.appendLog(ActionLogEntry{Action: "type", SessionID: sess.id, Ref: ref, OK: false, Code: errCode(err), Detail: "a11y"})
		return nil, err
	}
	m.appendLog(ActionLogEntry{Action: "type", SessionID: sess.id, Ref: ref, OK: true,
		Detail: fmt.Sprintf("a11y typed %d chars into %s (content not logged)", len([]rune(text)), node.Role)})
	return m.afterAction(ctx, cdp, sess, "type")
}

var errNotA11ySnapshot = errors.New("not an a11y snapshot id")

func isA11ySnapshotID(id string) bool { return strings.HasPrefix(id, "a11y-") }
