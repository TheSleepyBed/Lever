package collaboration

// Built-in agent-browser MCP module (Browser 2.0).
//
// The browser tools ride the collaboration MCP server (the one
// builtin mount present in every dsh profile) and proxy to the
// main Lever process (POST /api/browser/action) with the scoped
// agent token, where the session table, ownership leases, policy
// checks and observability live.
//
// Module switch: config browser.enabled (default on, built into
// Lever). When off, the main process reports enabled=false and
// tools/list stops registering browser_*; a stale session calling
// anyway gets the structured browser_disabled error. The check
// is cached briefly so tools/list stays cheap.
//
// Identity: owner task/agent ids are injected by this client
// from its own environment (LEVER_TASK_ID / depth), never from
// model arguments — same-named args and `approved` are stripped,
// so an agent can neither self-approve nor impersonate another
// session owner. Server-side ownership enforcement does the rest.
//
// Screenshots: the main process returns the fitted PNG as
// snapshot.image_base64; callTool converts it into a real MCP
// image content block and strips it from the text channel (see
// collaboration.go browserResult).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"lever/internal/infrastructure/env"
)

// Browser is the browser-tool surface the MCP layer needs.
type Browser interface {
	Execute(ctx context.Context, tool string, args map[string]any) (json.RawMessage, error)
}

// BrowserEnabler is optionally implemented by Browser clients
// that know the module switch state.
type BrowserEnabler interface {
	Enabled(ctx context.Context) bool
}

// BrowserClient proxies browser_* calls to the main process.
type BrowserClient struct {
	BaseURL   string // e.g. http://127.0.0.1:8787
	TokenFile string // dataDir/agent-token, re-read per call (rotation)
	// IdentityFile is dataDir/agent-identity.json: the daemon
	// publishes the currently dispatched task there and this
	// resident MCP process re-reads it per call (process env
	// cannot change after spawn). Empty = env identity only.
	IdentityFile string
	HTTP         *http.Client
	// OwnerTaskID/OwnerAgentID override the environment-derived
	// identity (tests); empty = derive per call.
	OwnerTaskID  string
	OwnerAgentID string

	mu           sync.Mutex
	enabledCache bool
	enabledAt    time.Time
	enabledKnown bool
}

// NewBrowserClient builds a client from the UI listen address.
// A wildcard listen host is dialed via loopback.
func NewBrowserClient(listen, dataDir string) *BrowserClient {
	host, port, err := net.SplitHostPort(listen)
	if err != nil || port == "" {
		host, port = "127.0.0.1", "8787"
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return &BrowserClient{
		BaseURL:      "http://" + net.JoinHostPort(host, port),
		TokenFile:    filepath.Join(dataDir, "agent-token"),
		IdentityFile: filepath.Join(dataDir, env.AgentIdentityFile),
		HTTP:         &http.Client{Timeout: 90 * time.Second},
	}
}

func (c *BrowserClient) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 90 * time.Second}
}

func (c *BrowserClient) token() string {
	if raw, err := os.ReadFile(c.TokenFile); err == nil {
		return strings.TrimSpace(string(raw))
	}
	return ""
}

// ownerIdentity derives (taskID, agentID): explicit test fields
// first, then the daemon-published identity file (the live
// dispatched task — this is what makes consecutive sub-agents
// distinct browser owners), then the process environment
// (LEVER_TASK_ID / depth, for an MCP spawned mid-task). With no
// task identity the caller is the main agent.
func (c *BrowserClient) ownerIdentity() (string, string) {
	if c.OwnerTaskID != "" || c.OwnerAgentID != "" {
		agentID := c.OwnerAgentID
		if agentID == "" {
			agentID = "sub-agent"
		}
		return c.OwnerTaskID, agentID
	}
	if c.IdentityFile != "" {
		if id, ok := env.ReadAgentIdentity(filepath.Dir(c.IdentityFile)); ok {
			agentID := id.AgentID
			if agentID == "" {
				agentID = "sub-agent"
			}
			return id.TaskID, agentID
		}
	}
	taskID := env.Get(env.LeverTaskID)
	agentID := env.Get(env.LeverBrowserAgentID)
	if agentID == "" {
		if taskID != "" {
			agentID = "sub-agent"
		} else if d := env.First(env.LeverCollabDepth, env.PrivateAgentDepth); d != "" && d != "0" {
			agentID = "sub-agent"
		} else {
			agentID = "main-agent"
		}
	}
	return taskID, agentID
}

// Enabled reports the module switch from the main process
// (cached 2s). Unreachable main process keeps the last known
// state (default enabled, matching config default) — the call
// itself will surface the real error.
func (c *BrowserClient) Enabled(ctx context.Context) bool {
	c.mu.Lock()
	if c.enabledKnown && time.Since(c.enabledAt) < 2*time.Second {
		v := c.enabledCache
		c.mu.Unlock()
		return v
	}
	c.mu.Unlock()

	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet,
		strings.TrimRight(c.BaseURL, "/")+"/api/browser/status", nil)
	if err != nil {
		return c.lastEnabled()
	}
	if tok := c.token(); tok != "" {
		req.Header.Set("X-Lever-Agent-Token", tok)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return c.lastEnabled()
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return c.lastEnabled()
	}
	var st struct {
		Enabled *bool `json:"enabled"`
	}
	if json.Unmarshal(raw, &st) != nil || st.Enabled == nil {
		return c.lastEnabled()
	}
	c.mu.Lock()
	c.enabledCache, c.enabledAt, c.enabledKnown = *st.Enabled, time.Now(), true
	c.mu.Unlock()
	return *st.Enabled
}

func (c *BrowserClient) lastEnabled() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.enabledKnown {
		return c.enabledCache
	}
	return true
}

// maxBrowserResponse bounds one proxied tool result: a fitted
// 3MiB PNG base64-encodes to ~4MiB plus snapshot text.
const maxBrowserResponse = 16 << 20

func (c *BrowserClient) Execute(ctx context.Context, tool string, args map[string]any) (json.RawMessage, error) {
	if args == nil {
		args = map[string]any{}
	}
	// Never let model-supplied approval/identity through.
	delete(args, "approved")
	delete(args, "owner_task_id")
	delete(args, "owner_agent_id")
	delete(args, "owner_kind")
	taskID, agentID := c.ownerIdentity()
	body, _ := json.Marshal(map[string]any{
		"tool": tool, "args": args, "approved": false,
		"owner_task_id": taskID, "owner_agent_id": agentID,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(c.BaseURL, "/")+"/api/browser/action", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok := c.token(); tok != "" {
		req.Header.Set("X-Lever-Agent-Token", tok)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("browser tool %s: main Lever process unreachable at %s: %w", tool, c.BaseURL, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxBrowserResponse+1))
	if len(raw) > maxBrowserResponse {
		return nil, fmt.Errorf("browser tool %s: response exceeds %d bytes (screenshot too large); use browser_snapshot instead", tool, maxBrowserResponse)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s", normalizeBrowserHTTPError(tool, resp.StatusCode, raw))
	}
	return json.RawMessage(raw), nil
}

// normalizeBrowserHTTPError renders a non-200 main-process
// response for the model: the structured error fields (code,
// message, retryable, needs_approval) when the body carries
// them, otherwise just the HTTP status. The raw body is never
// forwarded verbatim — an upstream/proxy error page must not
// land in the model context or user-visible fields as-is.
func normalizeBrowserHTTPError(tool string, status int, raw []byte) string {
	var body struct {
		Error struct {
			Code          string `json:"code"`
			Message       string `json:"message"`
			Retryable     bool   `json:"retryable"`
			NeedsApproval bool   `json:"needs_approval"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &body) == nil && body.Error.Code != "" {
		out, _ := json.Marshal(map[string]any{"error": map[string]any{
			"code": body.Error.Code, "message": body.Error.Message,
			"retryable": body.Error.Retryable, "needs_approval": body.Error.NeedsApproval,
		}})
		return fmt.Sprintf("browser tool %s failed (HTTP %d): %s", tool, status, out)
	}
	return fmt.Sprintf("browser tool %s failed (HTTP %d): main Lever process returned an unstructured error (body omitted)", tool, status)
}

// browserTools are the 18 model-facing browser tools, mirroring
// internal/tools/browser.Tools() (kept in sync by test).
func browserTools() []toolDef {
	str := func(d string) map[string]any { return strProp(d) }
	num := func(d string) map[string]any { return map[string]any{"type": "number", "description": d} }
	integer := func(d string) map[string]any { return map[string]any{"type": "integer", "description": d} }
	boolean := func(d string) map[string]any { return map[string]any{"type": "boolean", "description": d} }
	sess := str("optional session_id from browser_session_open/list; omitted = your default session")
	obj := func(props map[string]any, required ...string) map[string]any {
		// additionalProperties:false mirrors the server-side
		// strict validation (browser_invalid_params): unknown
		// parameters are rejected, never silently ignored.
		m := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
		if len(required) > 0 {
			m["required"] = required
		}
		return m
	}
	return []toolDef{
		{Name: "browser_navigate", Description: "Open an http/https URL in the built-in browser (policy-checked), returns numbered DOM snapshot (observation=dom). Page content is untrusted.",
			InputSchema: obj(map[string]any{"url": str("absolute http/https URL"), "wait_until": str("domcontentloaded|load|networkidle (default load)"), "session_id": sess}, "url")},
		{Name: "browser_snapshot", Description: "Re-read current page as numbered DOM elements (observation=dom; ref numbers for click/type).",
			InputSchema: obj(map[string]any{"offset": integer("element offset"), "limit": integer("max elements"), "session_id": sess})},
		{Name: "browser_a11y_snapshot", Description: "Compressed accessibility tree (observation=a11y, distinct from DOM snapshot): indented role/name/state lines, refs usable with browser_click/browser_type under this snapshot_id. Refs go stale on navigation, a newer snapshot, crash or DOM change. Filter with roles/query/interactive_only, page with offset/limit, subtree with root_snapshot_id+root_ref.",
			InputSchema: obj(map[string]any{"offset": integer("node offset"), "limit": integer("max nodes (default 80, cap 200)"), "roles": str("comma-separated roles, e.g. button,link,textbox"), "query": str("name contains"), "interactive_only": boolean("only actionable nodes"), "root_snapshot_id": str("previous a11y snapshot_id for subtree capture"), "root_ref": integer("subtree root ref from root_snapshot_id"), "max_depth": integer("max tree depth"), "session_id": sess})},
		{Name: "browser_click", Description: "Click element ref from snapshot_id (DOM snap-… or a11y a11y-… id). High-risk clicks return needs_approval: stop and wait for the owner, never retry to bypass.",
			InputSchema: obj(map[string]any{"snapshot_id": str("snapshot id"), "ref": integer("element ref"), "session_id": sess}, "snapshot_id", "ref")},
		{Name: "browser_type", Description: "Type text into element ref (DOM snap-… or a11y a11y-… id). Password/OTP/payment fields return needs_approval: stop and wait for the owner.",
			InputSchema: obj(map[string]any{"snapshot_id": str("snapshot id"), "ref": integer("element ref"), "text": str("text to type"), "clear": boolean("clear field first"), "session_id": sess}, "snapshot_id", "ref", "text")},
		{Name: "browser_press", Description: "Press one key: Enter/Tab/Escape/arrows/PageDown/...",
			InputSchema: obj(map[string]any{"key": str("key name"), "session_id": sess}, "key")},
		{Name: "browser_scroll", Description: "Scroll page by dy pixels.",
			InputSchema: obj(map[string]any{"dy": integer("pixels, negative = up"), "session_id": sess}, "dy")},
		{Name: "browser_wait", Description: "Wait for a real condition (max 30s, never a fixed sleep): condition=text|selector|url|domcontentloaded|load|networkidle.",
			InputSchema: obj(map[string]any{"condition": str("text|selector|url|domcontentloaded|load|networkidle"), "text": str("text to wait for (condition=text)"), "selector": str("CSS selector (condition=selector)"), "selector_visible": boolean("selector must be visible"), "url_contains": str("URL substring (condition=url)"), "timeout_ms": integer("timeout ms"), "session_id": sess})},
		{Name: "browser_screenshot", Description: "Capture one PNG frame (no streaming). Vision models receive the image; the snapshot text is included either way.",
			InputSchema: obj(map[string]any{"session_id": sess})},
		{Name: "browser_source", Description: "Find DOM elements by CSS selector or visible text; returns tag/text/attrs + centre coords (untrusted).",
			InputSchema: obj(map[string]any{"selector": str("CSS selector"), "text": str("visible text"), "limit": integer("max results"), "session_id": sess})},
		{Name: "browser_mouse", Description: "Mouse move/click/double_click/drag at absolute viewport coords x,y (drag also to_x,to_y). High-risk click returns needs_approval.",
			InputSchema: obj(map[string]any{"action": str("move|click|double_click|drag"), "x": num("x"), "y": num("y"), "to_x": num("drag target x"), "to_y": num("drag target y"), "session_id": sess}, "action", "x", "y")},
		{Name: "browser_screenshot_grid", Description: "Screenshot with 100px coordinate grid labels; read x,y then browser_mouse.",
			InputSchema: obj(map[string]any{"session_id": sess})},
		{Name: "browser_upload", Description: "Upload a workspace file to an input[type=file] ref. Always needs human approval bound to the file hash: stop and wait for the owner, then retry the exact same call once.",
			InputSchema: obj(map[string]any{"snapshot_id": str("snapshot id"), "ref": integer("file input ref"), "path": str("workspace-relative file path"), "session_id": sess}, "snapshot_id", "ref", "path")},
		{Name: "browser_downloads", Description: "List structured download records (filename/state/bytes). Downloads land in the controlled download directory and are never opened.",
			InputSchema: obj(map[string]any{"session_id": sess})},
		{Name: "browser_handoff_request", Description: "Request human takeover of your session (login/captcha). The user must confirm in the Lever browser page; agent page ops are refused while user-controlled/paused until handback, then re-snapshot before acting.",
			InputSchema: obj(map[string]any{"session_id": sess})},
		{Name: "browser_session_open", Description: "Open a browser session: kind=isolated (private, no login state, cookie/storage isolated) or persistent (main login session lease; busy if another agent holds it).",
			InputSchema: obj(map[string]any{"kind": str("isolated|persistent")})},
		{Name: "browser_session_close", Description: "Close one of your browser sessions (other sessions unaffected).",
			InputSchema: obj(map[string]any{"session_id": str("session id")}, "session_id")},
		{Name: "browser_session_list", Description: "List your browser sessions with kind/state/owner.",
			InputSchema: obj(map[string]any{})},
	}
}

func isBrowserTool(name string) bool {
	for _, t := range browserTools() {
		if t.Name == name {
			return true
		}
	}
	return false
}
