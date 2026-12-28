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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	// ApprovedPackageHash is the canonical managed-package
	// content hash captured at approval (zip-imported servers);
	// start/sync re-compute and compare (R04-03).
	ApprovedPackageHash string `json:"approved_package_hash,omitempty"`
	Status              Status `json:"status"`
	Restarts            int    `json:"restarts"`
	LastError           string `json:"last_error,omitempty"`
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

// Approve locks approval onto the current config hash. For a
// zip-imported server it also captures the managed package's
// content hash, so later tampering with the extracted files is
// detected at start/sync (R04-03); a package that cannot be
// hashed cannot be approved.
func (m *Manager) Approve(name string) (*Server, error) {
	srv, exists, err := m.store.Get(name)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("mcp: server %s is not registered", name)
	}
	if srv.Config.PackageHash != "" {
		if srv.Config.Cwd == "" {
			return nil, fmt.Errorf("mcp: server %s has a package hash but no managed dir; refusing to approve", name)
		}
		sum, marker, err := hashManagedPackage(srv.Config.Cwd)
		if err != nil {
			return nil, fmt.Errorf("mcp: server %s package cannot be verified, refusing to approve: %w", name, err)
		}
		if marker.PackageHash != srv.Config.PackageHash {
			return nil, fmt.Errorf("mcp: server %s package marker hash %s does not match registered package hash %s; refusing to approve", name, marker.PackageHash, srv.Config.PackageHash)
		}
		srv.ApprovedPackageHash = sum
	} else {
		srv.ApprovedPackageHash = ""
	}
	srv.Status = StatusApproved
	srv.ApprovedHash = srv.Hash
	if err := m.store.Put(srv); err != nil {
		return nil, err
	}
	return srv, nil
}

// VerifyPackage re-computes the managed package content hash and
// compares it with the baseline captured at approval. On any
// mismatch — including a missing baseline on a server approved
// before this check existed — the server is marked needs_review,
// any running process is stopped, and an error is returned.
// Non-package servers (no PackageHash) verify trivially. Called
// before start (approvedServer) and before dsh mount sync, since
// dsh launches mounted servers itself, bypassing startProc.
func (m *Manager) VerifyPackage(name string) error {
	srv, exists, err := m.store.Get(name)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("mcp: server %s is not registered", name)
	}
	return m.verifyPackage(srv)
}

func (m *Manager) verifyPackage(srv *Server) error {
	if srv.Config.PackageHash == "" {
		return nil
	}
	fail := func(format string, args ...any) error {
		srv.Status = StatusNeedsReview
		srv.LastError = fmt.Sprintf(format, args...)
		_ = m.store.Put(srv)
		m.stopProc(srv.Config.Name)
		return fmt.Errorf("mcp: server %s %s; marked needs_review, re-approve to run", srv.Config.Name, srv.LastError)
	}
	if srv.ApprovedPackageHash == "" {
		return fail("was approved before package-content verification existed; package contents cannot be confirmed")
	}
	if srv.Config.Cwd == "" {
		return fail("has a package hash but no managed dir")
	}
	sum, marker, err := hashManagedPackage(srv.Config.Cwd)
	if err != nil {
		return fail("package verification failed: %v", err)
	}
	if marker.PackageHash != srv.Config.PackageHash {
		return fail("package marker hash changed since approval")
	}
	if sum != srv.ApprovedPackageHash {
		return fail("package contents changed since approval (hash mismatch)")
	}
	return nil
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
	if err := m.verifyPackage(srv); err != nil {
		return nil, err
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
	cmd       *exec.Cmd
	contained procContainment
	stdin     io.WriteCloser
	reader    *bufio.Reader
	mu        sync.Mutex // one request at a time per server
	nextID    int
	done      chan struct{}
}

func (m *Manager) stopProc(name string) {
	m.mu.Lock()
	p := m.procs[name]
	delete(m.procs, name)
	m.mu.Unlock()
	if p != nil {
		p.kill()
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
	contained, err := startContained(cmd)
	if err != nil {
		return nil, fmt.Errorf("mcp: start %s: %w", cfg.Name, err)
	}
	p := &proc{
		cmd: cmd, contained: contained, stdin: stdin,
		reader: bufio.NewReaderSize(stdout, 64<<10),
		done:   make(chan struct{}),
	}
	go func() {
		_ = cmd.Wait()
		contained.cleanup()
		close(p.done)
	}()
	// MCP initialize handshake.
	if _, err := p.request(context.Background(), "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "lever", "version": "p1"},
	}, 30*time.Second); err != nil {
		p.kill()
		<-p.done
		return nil, fmt.Errorf("mcp: %s initialize failed: %w", cfg.Name, err)
	}
	if err := p.notify("notifications/initialized", map[string]any{}); err != nil {
		p.kill()
		<-p.done
		return nil, fmt.Errorf("mcp: %s initialize notify failed: %w", cfg.Name, err)
	}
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

// ErrOutcomeUnknown marks a tools/call whose request was sent but
// whose outcome could not be confirmed (timeout/disconnect). The
// tool may already have executed; it is never auto-resent (R04-04).
var ErrOutcomeUnknown = errors.New("outcome_unknown")

// OutcomeUnknownError is the structured form: errors.Is(err,
// ErrOutcomeUnknown) is true and the underlying failure is kept.
type OutcomeUnknownError struct {
	Server string
	Tool   string
	Err    error
}

func (e *OutcomeUnknownError) Error() string {
	return fmt.Sprintf("mcp: outcome_unknown: %s tool %s may already have executed (not resent): %v",
		e.Server, e.Tool, e.Err)
}
func (e *OutcomeUnknownError) Is(target error) bool { return target == ErrOutcomeUnknown }
func (e *OutcomeUnknownError) Unwrap() error        { return e.Err }

// rpcServerError is a definite JSON-RPC error response: the server
// answered, so the outcome is known and never retried.
type rpcServerError struct {
	code int
	msg  string
}

func (e *rpcServerError) Error() string {
	return fmt.Sprintf("mcp: server error %d: %s", e.code, e.msg)
}

// maxMCPLineBytes caps one JSON-RPC line from a server (R04-19):
// an unbounded ReadBytes let a faulty/malicious server OOM the
// daemon with a single newline-free flood. A var for tests.
var maxMCPLineBytes = 8 << 20

func readLineLimited(r *bufio.Reader, max int) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if len(buf)+len(chunk) > max {
			return nil, fmt.Errorf("mcp: server line exceeds %d bytes", max)
		}
		buf = append(buf, chunk...)
		switch {
		case err == nil:
			return buf, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		default:
			return buf, err
		}
	}
}

// kill terminates the whole server process tree.
func (p *proc) kill() {
	if p.contained != nil {
		_ = p.contained.killTree()
	} else if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
}

// writeWithDeadline writes payload to the server's stdin, killing
// the process tree if the write blocks past the deadline (a server
// that stops reading stdin must not wedge the caller forever,
// R04-19). The write goroutine is abandoned only when even the
// kill cannot unblock it; the proc is discarded by callers then.
func (p *proc) writeWithDeadline(payload []byte, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	done := make(chan error, 1)
	go func() {
		_, err := p.stdin.Write(payload)
		done <- err
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("mcp: write to server: %w", err)
		}
		return nil
	case <-timer.C:
		p.kill()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
		return fmt.Errorf("mcp: write to server timed out after %s (server not reading stdin; process killed)", timeout)
	}
}

// request sends one JSON-RPC request and waits for its response,
// skipping notifications. Timeout kills the process tree (a hung
// server must not wedge the manager) and returns a structured
// error; the caller decides whether the method may be retried.
func (p *proc) request(ctx context.Context, method string, params any, timeout time.Duration) (json.RawMessage, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nextID++
	id := p.nextID
	reqBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": id, "method": method, "params": params,
	})
	if err := p.writeWithDeadline(append(reqBody, '\n'), timeout); err != nil {
		return nil, err
	}
	type outcome struct {
		raw json.RawMessage
		err error
	}
	ch := make(chan outcome, 1)
	go func() {
		for {
			line, err := readLineLimited(p.reader, maxMCPLineBytes)
			if err != nil {
				if len(bytes.TrimSpace(line)) == 0 {
					ch <- outcome{err: fmt.Errorf("mcp: server closed connection: %w", err)}
					return
				}
				// Partial final line: try to parse it below,
				// then the next read reports the close.
				if !bytes.HasSuffix(line, []byte("\n")) {
					// fall through to parse attempt
				} else {
					ch <- outcome{err: fmt.Errorf("mcp: server closed connection: %w", err)}
					return
				}
			}
			var resp rpcResponse
			if uerr := json.Unmarshal(line, &resp); uerr != nil {
				if err != nil {
					ch <- outcome{err: fmt.Errorf("mcp: server closed connection: %w", err)}
					return
				}
				continue // non-JSON noise on stdout: skip line
			}
			if resp.Method != "" && len(resp.ID) == 0 {
				if err != nil {
					ch <- outcome{err: fmt.Errorf("mcp: server closed connection: %w", err)}
					return
				}
				continue // notification
			}
			var respID int
			if uerr := json.Unmarshal(resp.ID, &respID); uerr != nil || respID != id {
				if err != nil {
					ch <- outcome{err: fmt.Errorf("mcp: server closed connection: %w", err)}
					return
				}
				continue
			}
			if resp.Error != nil {
				ch <- outcome{err: &rpcServerError{code: resp.Error.Code, msg: resp.Error.Message}}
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
		p.kill()
		return nil, ctx.Err()
	case <-timer.C:
		p.kill()
		return nil, fmt.Errorf("mcp: request %s timed out after %s", method, timeout)
	case out := <-ch:
		if out.err != nil {
			// Over-long line / closed connection: the process
			// state is untrustworthy; kill the tree so no
			// orphan keeps running.
			var rpcErr *rpcServerError
			if !errors.As(out.err, &rpcErr) {
				p.kill()
			}
		}
		return out.raw, out.err
	}
}

func (p *proc) notify(method string, params any) error {
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "method": method, "params": params,
	})
	return p.writeWithDeadline(append(body, '\n'), 10*time.Second)
}

// readOnlyMethod reports whether re-sending the method after a
// crash/timeout is safe. tools/call is never read-only: the tool
// may have executed before the response was lost (R04-04).
func readOnlyMethod(method string) bool {
	switch method {
	case "tools/list", "prompts/list", "resources/list", "resources/read", "ping":
		return true
	}
	return false
}

// callWithRestartFlag retries read-only methods once (or
// MaxRestarts) when the server crashed / timed out, restarting the
// process. A tools/call that was sent but not confirmed returns
// OutcomeUnknownError and is NOT resent; only a failure to even
// start the server (nothing sent) may retry a call. A JSON-RPC
// error response is a definite outcome and is returned as-is.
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
			// Nothing was sent: safe to retry even tools/call.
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
			m.stopProc(srv.Config.Name)
			return nil, restarted, ctx.Err()
		}
		var rpcErr *rpcServerError
		if errors.As(err, &rpcErr) {
			return nil, restarted, err
		}
		// Crash/timeout/disconnect after the request was sent:
		// drop the process and count the restart.
		m.stopProc(srv.Config.Name)
		srv.Restarts++
		srv.LastError = err.Error()
		_ = m.store.Put(srv)
		if !readOnlyMethod(method) {
			tool, _ := params.(map[string]any)["name"].(string)
			return nil, restarted, &OutcomeUnknownError{
				Server: srv.Config.Name, Tool: tool, Err: err}
		}
		restarted = true
	}
	return nil, restarted, fmt.Errorf("mcp: %s %s failed after restart: %w", srv.Config.Name, method, lastErr)
}

func (m *Manager) callWithRestart(ctx context.Context, srv *Server, method string, params any) (json.RawMessage, error) {
	raw, _, err := m.callWithRestartFlag(ctx, srv, method, params)
	return raw, err
}
