// Package mcp is the MCP manager (P1-08): registration, approval,
// stdio on-demand startup, tool listing, timeouts and crash restart.
//
// Trust posture: an MCP server is an untrusted subprocess. Its tool
// descriptions and return values are marked Untrusted and must never
// be treated as instructions. A server runs only after human approval
// of its exact configuration hash; changing the config requires
// re-approval. Environment is cleared except an allowlist.
package mcp

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Status is a server's approval lifecycle.
type Status string

const (
	StatusPending     Status = "pending"
	StatusApproved    Status = "approved"
	StatusRejected    Status = "rejected"
	StatusNeedsReview Status = "needs_review"
)

// ServerConfig is one MCP server registration.
type ServerConfig struct {
	Name string `json:"name"`
	// Command + Args: structured argv, never a shell string.
	Command string   `json:"command"`
	Args    []string `json:"args,omitempty"`
	// EnvAllowlist names parent env vars passed to the child.
	EnvAllowlist []string `json:"env_allowlist,omitempty"`
	// TimeoutMs bounds one tool call; 0 means DefaultTimeout.
	TimeoutMs int `json:"timeout_ms,omitempty"`
	// MaxRestarts bounds crash restarts per call; 0 means 1.
	MaxRestarts int `json:"max_restarts,omitempty"`
	// Cwd is the managed package dir for zip-imported servers;
	// relative command/args resolve there.
	Cwd string `json:"cwd,omitempty"`
	// PackageHash locks approval to the whole zip package.
	PackageHash string `json:"package_hash,omitempty"`
}

const DefaultTimeout = 60 * time.Second

var namePattern = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)

// Validate checks the registration shape.
func (c ServerConfig) Validate() error {
	if !namePattern.MatchString(c.Name) {
		return fmt.Errorf("mcp: server name %q is malformed", c.Name)
	}
	if strings.TrimSpace(c.Command) == "" || strings.ContainsRune(c.Command, '\x00') {
		return fmt.Errorf("mcp: %s: command is required", c.Name)
	}
	if strings.ContainsAny(c.Command, ";&|<>$`") {
		return fmt.Errorf("mcp: %s: command must be a program, not a shell string", c.Name)
	}
	for _, a := range c.Args {
		if strings.ContainsRune(a, '\x00') {
			return fmt.Errorf("mcp: %s: argument contains NUL", c.Name)
		}
	}
	if c.TimeoutMs < 0 || c.TimeoutMs > 30*60*1000 {
		return fmt.Errorf("mcp: %s: timeout_ms out of range", c.Name)
	}
	return nil
}

// ConfigHash locks approval to the exact configuration.
func (c ServerConfig) ConfigHash() string {
	raw, _ := json.Marshal(c)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// Server is a registered MCP server with approval state.
type Server struct {
	Config       ServerConfig `json:"config"`
	Hash         string       `json:"hash"`
	ApprovedHash string       `json:"approved_hash,omitempty"`
	Status       Status       `json:"status"`
	Restarts     int          `json:"restarts"`
	LastError    string       `json:"last_error,omitempty"`
}

// Tool is one tool advertised by a server. Description is untrusted
// server-controlled text.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
	Untrusted   bool            `json:"untrusted"` // always true
}

// CallResult is one tool call outcome. Content is untrusted.
type CallResult struct {
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
	Untrusted bool            `json:"untrusted"` // always true
	Restarted bool            `json:"restarted,omitempty"`
}

// Store is the persistence interface (mcp_registry table later).
type Store interface {
	Put(s *Server) error
	Get(name string) (*Server, bool, error)
	List() ([]*Server, error)
	Delete(name string) error
}

// MemoryStore is the in-memory default.
type MemoryStore struct {
	mu    sync.Mutex
	items map[string]*Server
}

func NewMemoryStore() *MemoryStore { return &MemoryStore{items: map[string]*Server{}} }

func (s *MemoryStore) Put(srv *Server) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *srv
	s.items[srv.Config.Name] = &cp
	return nil
}

func (s *MemoryStore) Get(name string) (*Server, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	srv, ok := s.items[name]
	if !ok {
		return nil, false, nil
	}
	cp := *srv
	return &cp, true, nil
}

func (s *MemoryStore) List() ([]*Server, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Server, 0, len(s.items))
	for _, srv := range s.items {
		cp := *srv
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Config.Name < out[j].Config.Name })
	return out, nil
}

func (s *MemoryStore) Delete(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.items, name)
	return nil
}

// Manager owns registrations and live stdio processes.
type Manager struct {
	store Store
	mu    sync.Mutex
	procs map[string]*proc
}

func NewManager(store Store) *Manager {
	if store == nil {
		store = NewMemoryStore()
	}
	return &Manager{store: store, procs: map[string]*proc{}}
}

// Register adds a server in pending state.
func (m *Manager) Register(cfg ServerConfig) (*Server, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if _, exists, err := m.store.Get(cfg.Name); err != nil {
		return nil, err
	} else if exists {
		return nil, fmt.Errorf("mcp: server %s already registered; use Update", cfg.Name)
	}
	srv := &Server{Config: cfg, Hash: cfg.ConfigHash(), Status: StatusPending}
	if err := m.store.Put(srv); err != nil {
		return nil, err
	}
	return srv, nil
}

// Update changes configuration; a hash change after approval forces
// re-review and stops any running process.
func (m *Manager) Update(cfg ServerConfig) (*Server, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	srv, exists, err := m.store.Get(cfg.Name)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("mcp: server %s is not registered", cfg.Name)
	}
	newHash := cfg.ConfigHash()
	srv.Config = cfg
	srv.Hash = newHash
	if srv.Status == StatusApproved && newHash != srv.ApprovedHash {
		srv.Status = StatusNeedsReview
		m.stopProc(cfg.Name)
	}
	if err := m.store.Put(srv); err != nil {
		return nil, err
	}
	return srv, nil
}

// Approve locks approval onto the current config hash.
func (m *Manager) Approve(name string) (*Server, error) {
	srv, exists, err := m.store.Get(name)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("mcp: server %s is not registered", name)
	}
	srv.Status = StatusApproved
	srv.ApprovedHash = srv.Hash
	if err := m.store.Put(srv); err != nil {
		return nil, err
	}
	return srv, nil
}

// Reject marks the server rejected and stops it.
func (m *Manager) Reject(name string) (*Server, error) {
	srv, exists, err := m.store.Get(name)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("mcp: server %s is not registered", name)
	}
	srv.Status = StatusRejected
	m.stopProc(name)
	if err := m.store.Put(srv); err != nil {
		return nil, err
	}
	return srv, nil
}

// Unregister stops and removes the server (rollback path).
func (m *Manager) Unregister(name string) error {
	m.stopProc(name)
	return m.store.Delete(name)
}

// List returns all registrations.
func (m *Manager) List() ([]*Server, error) { return m.store.List() }

// Close stops every running server process.
func (m *Manager) Close() {
	m.mu.Lock()
	names := make([]string, 0, len(m.procs))
	for name := range m.procs {
		names = append(names, name)
	}
	m.mu.Unlock()
	for _, name := range names {
		m.stopProc(name)
	}
}

func (m *Manager) approvedServer(name string) (*Server, error) {
	srv, exists, err := m.store.Get(name)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("mcp: server %s is not registered", name)
	}
	if srv.Status != StatusApproved || srv.Hash != srv.ApprovedHash {
		return nil, fmt.Errorf("mcp: server %s is %s, not approved; refusing to start", name, srv.Status)
	}
	return srv, nil
}

// Tools starts the server on demand (if needed) and lists its tools.
// Descriptions are marked untrusted.
func (m *Manager) Tools(ctx context.Context, name string) ([]Tool, error) {
	srv, err := m.approvedServer(name)
	if err != nil {
		return nil, err
	}
	raw, err := m.callWithRestart(ctx, srv, "tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Tools []struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			InputSchema json.RawMessage `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("mcp: %s: invalid tools/list response: %w", name, err)
	}
	tools := make([]Tool, 0, len(parsed.Tools))
	for _, t := range parsed.Tools {
		tools = append(tools, Tool{
			Name: t.Name, Description: t.Description,
			InputSchema: t.InputSchema, Untrusted: true,
		})
	}
	return tools, nil
}

// CallTool invokes one tool with timeout and crash-restart. The
// result content is untrusted server output.
func (m *Manager) CallTool(ctx context.Context, name, tool string, args map[string]any) (*CallResult, error) {
	srv, err := m.approvedServer(name)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(tool) == "" {
		return nil, fmt.Errorf("mcp: tool name is required")
	}
	if args == nil {
		args = map[string]any{}
	}
	raw, restarted, err := m.callWithRestartFlag(ctx, srv, "tools/call",
		map[string]any{"name": tool, "arguments": args})
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Content json.RawMessage `json:"content"`
		IsError bool            `json:"isError"`
	}
	_ = json.Unmarshal(raw, &parsed)
	content := parsed.Content
	if len(content) == 0 {
		content = raw
	}
	return &CallResult{Content: content, IsError: parsed.IsError, Untrusted: true, Restarted: restarted}, nil
}

// ---- stdio JSON-RPC process ----

type proc struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	reader *bufio.Reader
	mu     sync.Mutex // one request at a time per server
	nextID int
	done   chan struct{}
}

func (m *Manager) stopProc(name string) {
	m.mu.Lock()
	p := m.procs[name]
	delete(m.procs, name)
	m.mu.Unlock()
	if p != nil {
		killTree(p.cmd)
		_ = p.stdin.Close()
		<-p.done
	}
}

func (m *Manager) getProc(srv *Server) (*proc, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p, ok := m.procs[srv.Config.Name]; ok {
		select {
		case <-p.done:
			delete(m.procs, srv.Config.Name)
		default:
			return p, nil
		}
	}
	p, err := startProc(srv.Config)
	if err != nil {
		return nil, err
	}
	m.procs[srv.Config.Name] = p
	return p, nil
}

func startProc(cfg ServerConfig) (*proc, error) {
	cmd := exec.Command(cfg.Command, cfg.Args...)
	if cfg.Cwd != "" {
		cmd.Dir = cfg.Cwd
	}
	// Cleared environment + allowlist only.
	env := []string{}
	for _, name := range cfg.EnvAllowlist {
		if v, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+v)
		}
	}
	cmd.Env = env
	cmd.Stderr = nil
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	prepareCmd(cmd)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("mcp: start %s: %w", cfg.Name, err)
	}
	p := &proc{
		cmd: cmd, stdin: stdin,
		reader: bufio.NewReaderSize(stdout, 64<<10),
		done:   make(chan struct{}),
	}
	go func() {
		_ = cmd.Wait()
		close(p.done)
	}()
	// MCP initialize handshake.
	if _, err := p.request(context.Background(), "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "lever", "version": "p1"},
	}, 30*time.Second); err != nil {
		killTree(cmd)
		<-p.done
		return nil, fmt.Errorf("mcp: %s initialize failed: %w", cfg.Name, err)
	}
	_ = p.notify("notifications/initialized", map[string]any{})
	return p, nil
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Method string `json:"method"` // server notification/request: skipped
}

// request sends one JSON-RPC request and waits for its response,
// skipping notifications. Timeout kills the process (a hung server
// must not wedge the manager) and returns a structured error.
func (p *proc) request(ctx context.Context, method string, params any, timeout time.Duration) (json.RawMessage, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nextID++
	id := p.nextID
	reqBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": id, "method": method, "params": params,
	})
	if _, err := p.stdin.Write(append(reqBody, '\n')); err != nil {
		return nil, fmt.Errorf("mcp: write to server: %w", err)
	}
	type outcome struct {
		raw json.RawMessage
		err error
	}
	ch := make(chan outcome, 1)
	go func() {
		for {
			line, err := p.reader.ReadBytes('\n')
			if err != nil {
				ch <- outcome{err: fmt.Errorf("mcp: server closed connection: %w", err)}
				return
			}
			var resp rpcResponse
			if err := json.Unmarshal(line, &resp); err != nil {
				continue // non-JSON noise on stdout: skip line
			}
			if resp.Method != "" && len(resp.ID) == 0 {
				continue // notification
			}
			var respID int
			if err := json.Unmarshal(resp.ID, &respID); err != nil || respID != id {
				continue
			}
			if resp.Error != nil {
				ch <- outcome{err: fmt.Errorf("mcp: server error %d: %s", resp.Error.Code, resp.Error.Message)}
				return
			}
			ch <- outcome{raw: resp.Result}
			return
		}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		killTree(p.cmd)
		return nil, ctx.Err()
	case <-timer.C:
		killTree(p.cmd)
		return nil, fmt.Errorf("mcp: request %s timed out after %s", method, timeout)
	case out := <-ch:
		return out.raw, out.err
	}
}

func (p *proc) notify(method string, params any) error {
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "method": method, "params": params,
	})
	_, err := p.stdin.Write(append(body, '\n'))
	return err
}

// callWithRestartFlag retries once (or MaxRestarts) when the server
// crashed / timed out, restarting the process. A tool-level error
// response is not a crash and is returned as-is.
func (m *Manager) callWithRestartFlag(ctx context.Context, srv *Server, method string, params any) (json.RawMessage, bool, error) {
	timeout := DefaultTimeout
	if srv.Config.TimeoutMs > 0 {
		timeout = time.Duration(srv.Config.TimeoutMs) * time.Millisecond
	}
	maxRestarts := srv.Config.MaxRestarts
	if maxRestarts <= 0 {
		maxRestarts = 1
	}
	restarted := false
	var lastErr error
	for attempt := 0; attempt <= maxRestarts; attempt++ {
		p, err := m.getProc(srv)
		if err != nil {
			lastErr = err
			restarted = attempt > 0
			continue
		}
		raw, err := p.request(ctx, method, params, timeout)
		if err == nil {
			return raw, restarted, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, restarted, ctx.Err()
		}
		// Crash/timeout: drop the process, count the restart, retry.
		m.stopProc(srv.Config.Name)
		srv.Restarts++
		srv.LastError = err.Error()
		_ = m.store.Put(srv)
		restarted = true
	}
	return nil, restarted, fmt.Errorf("mcp: %s %s failed after restart: %w", srv.Config.Name, method, lastErr)
}

func (m *Manager) callWithRestart(ctx context.Context, srv *Server, method string, params any) (json.RawMessage, error) {
	raw, _, err := m.callWithRestartFlag(ctx, srv, method, params)
	return raw, err
}
