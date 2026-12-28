// Package acp is the client for the dsh ACP profile (P0-06):
// one resident dsh process, JSON-RPC over stdio, a fresh session
// per sub-task (context destroyed with the session).
//
// Spike findings baked in (dsh-P1尖峰实测.md):
//   - ACP sessions do NOT inherit agent-default-model; every
//     session must session/set_config_option model before
//     prompting. The value is dsh's opaque selector
//     JSON.stringify([provider, model]) — a *string* such as
//     `["strata","<model-id>"]` (dsh-acp model-control.ts
//     modelValue). It is only accepted when that exact value is
//     in the catalog the running dsh loaded at startup, which
//     session/new advertises as configOptions. A resident dsh
//     started before the model was configured (or before a model
//     change rewrote cordis.patch.yml) therefore answers
//     "unknown model option: [...]" even though the format is
//     right; NewSession resolves the advertised value and, on a
//     stale catalog, restarts dsh once via Options.Restart so it
//     reloads the patch, then retries.
//   - initialize -> session/new -> set_config_option ->
//     session/prompt; stopReason and usage come back on the
//     prompt result; text arrives as session/update notifications.
package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"lever/internal/config"
	"lever/internal/obs"
)

// Error is a structured ACP failure. Code is machine-readable:
// dsh_not_found, dsh_exit, rpc_error, timeout, cancelled,
// not_started, bad_response, invalid_cwd.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return "acp: " + e.Code + ": " + e.Message }

func errCode(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

type Options struct {
	Command  []string // full argv; overrides Path/Profile discovery
	Path     string   // dsh executable ("" = discover)
	Profile  string   // default "acp"
	Home     string   // DSH_HOME ("" = inherit)
	Dir      string   // working directory for dsh + sessions
	Env      []string // extra env KEY=VALUE (api key env placeholder…)
	Provider string   // provider id for set_config_option
	Model    string   // model id for set_config_option
	Logger   obs.Logger
	// Restart, when set, restarts the resident dsh process and
	// waits until it has re-initialized (daemon wires this to the
	// supervisor so restart accounting stays correct). Used once
	// per NewSession when session/new's advertised model options
	// do not contain Provider/Model — the stale-catalog case
	// above. Nil disables the self-heal; the structured
	// model_option_unknown error is returned instead.
	Restart func(ctx context.Context) error
	// Stderr receives dsh stderr (bounded by caller); nil discards
	// into a small ring kept for error messages.
	Stderr io.Writer
}

type Usage struct {
	InputTokens  int64  `json:"input_tokens,omitempty"`
	OutputTokens int64  `json:"output_tokens,omitempty"`
	TotalTokens  int64  `json:"total_tokens,omitempty"`
	ContextSize  int64  `json:"context_size,omitempty"`
	Raw          string `json:"-"`
}

type Result struct {
	SessionID  string
	Text       string
	StopReason string
	Usage      Usage
}

type Client struct {
	opts Options
	log  obs.Logger

	mu       sync.Mutex
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	nextID   int64
	pending  map[int64]chan rpcMessage
	sessions map[string]*strings.Builder
	usage    map[string]Usage
	closed   bool
	stderr   *ringBuffer
	done     chan struct{}
	pid      int
	exited   bool
}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int64          `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data,omitempty"`
	} `json:"error,omitempty"`
}

func New(opts Options) *Client {
	if opts.Profile == "" {
		opts.Profile = "acp"
	}
	// ACP session/new rejects a relative cwd ("Invalid params:
	// cwd must be an absolute path" — the default workspace_dir
	// is the relative "workspace"). Absolutize Dir/Home here so
	// no caller can hand dsh a relative path; NewSession
	// re-checks per call as the last line of defence.
	if abs, err := absPath(opts.Dir); err == nil {
		opts.Dir = abs
	}
	if abs, err := absPath(opts.Home); err == nil {
		opts.Home = abs
	}
	return &Client{opts: opts, log: obs.OrNop(opts.Logger),
		pending: map[int64]chan rpcMessage{}, sessions: map[string]*strings.Builder{},
		usage: map[string]Usage{}}
}

// SetPath updates the explicit dsh path (manual entry in the
// UI); takes effect on next Start.
func (c *Client) SetPath(path string) {
	c.mu.Lock()
	c.opts.Path = path
	c.mu.Unlock()
}

// Version runs `dsh --version` (bounded) for diagnostics.
func Version(ctx context.Context, path string) (string, error) {
	if path == "" {
		path = DiscoverPath("")
	}
	if path == "" {
		return "", errCode("dsh_not_found", "dsh executable not found (install @deepseek-ai/dsh@%s or set dsh.path)", config.PinnedDSHVersion)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	argv := wrapArgv(path, []string{"--version"})
	out, err := exec.CommandContext(ctx, argv[0], argv[1:]...).Output()
	if err != nil {
		return "", errCode("dsh_exit", "dsh --version failed: %v", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// Start spawns the resident dsh ACP process and initializes it.
// A missing binary is a structured dsh_not_found error, never a
// panic or a silent fallback.
func (c *Client) Start(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cmd != nil && !c.exited {
		return nil
	}
	c.cmd, c.stdin, c.exited, c.closed = nil, nil, false, false
	argv := c.opts.Command
	if len(argv) == 0 {
		path := DiscoverPath(c.opts.Path)
		if path == "" {
			return errCode("dsh_not_found",
				"dsh executable not found (install @deepseek-ai/dsh@%s or set dsh.path in config)",
				config.PinnedDSHVersion)
		}
		argv = []string{path, "--profile", c.opts.Profile}
	}
	argv = wrapArgv(argv[0], argv[1:])
	cmd := exec.Command(argv[0], argv[1:]...)
	if c.opts.Dir != "" {
		// dsh inherits this as its working directory and ACP
		// session cwd defaults to it: never hand it a relative
		// path (session/new rejects those as Invalid params).
		dir, err := absPath(c.opts.Dir)
		if err != nil {
			return errCode("invalid_cwd", "dsh working directory %q: %v", c.opts.Dir, err)
		}
		c.opts.Dir = dir
		cmd.Dir = dir
	}
	env := os.Environ()
	if c.opts.Home != "" {
		env = append(env, "DSH_HOME="+c.opts.Home)
	}
	env = append(env, c.opts.Env...)
	cmd.Env = env
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return errCode("dsh_exit", "stdin pipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return errCode("dsh_exit", "stdout pipe: %v", err)
	}
	c.stderr = newRingBuffer(8192)
	if c.opts.Stderr != nil {
		cmd.Stderr = io.MultiWriter(c.stderr, c.opts.Stderr)
	} else {
		cmd.Stderr = c.stderr
	}
	if err := cmd.Start(); err != nil {
		if errors.Is(err, exec.ErrNotFound) || os.IsNotExist(err) {
			return errCode("dsh_not_found", "cannot start %s: %v", argv[0], err)
		}
		return errCode("dsh_exit", "cannot start %s: %v", argv[0], err)
	}
	c.cmd, c.stdin, c.closed, c.exited = cmd, stdin, false, false
	c.pid = cmd.Process.Pid
	c.done = make(chan struct{})
	done := c.done
	go c.readLoop(stdout)
	go func() {
		_ = cmd.Wait()
		c.mu.Lock()
		if c.cmd == cmd {
			c.exited = true
		}
		c.mu.Unlock()
		close(done)
		c.failPending(errCode("dsh_exit", "dsh process exited; stderr tail: %s", c.stderr.String()))
	}()
	c.log.Info("acp_started", "argv0", argv[0], "profile", c.opts.Profile)

	// initialize (spike-proven params).
	_, err = c.callLocked(ctx, "initialize", map[string]any{
		"protocolVersion": 1,
		"clientCapabilities": map[string]any{
			"fs":       map[string]any{"readTextFile": false, "writeTextFile": false},
			"terminal": false,
		},
	})
	if err != nil {
		c.killLocked()
		return err
	}
	return nil
}

func (c *Client) Running() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cmd != nil && !c.closed && !c.exited
}

// PID returns the resident dsh pid (0 when not running).
func (c *Client) PID() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cmd == nil || c.exited {
		return 0
	}
	return c.pid
}

// Done closes when the current dsh process exits. A nil channel
// (never started) blocks forever, which is what supervisors want
// before the first launch.
func (c *Client) Done() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.done
}

// absPath returns the cleaned absolute form of p ("" stays "").
// Relative paths resolve against this process's working directory,
// which is where the daemon created workspace_dir/data_dir.
func absPath(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", nil
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}

// sessionCwd resolves the cwd for session/new: explicit argument,
// else Options.Dir, else the process working directory — always
// absolute and an existing directory, because dsh validates cwd
// and rejects relative paths with "Invalid params".
func (c *Client) sessionCwd(cwd string) (string, error) {
	if strings.TrimSpace(cwd) == "" {
		cwd = c.opts.Dir
	}
	if strings.TrimSpace(cwd) == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", errCode("invalid_cwd", "no cwd given and working directory unavailable: %v", err)
		}
		cwd = wd
	}
	abs, err := absPath(cwd)
	if err != nil {
		return "", errCode("invalid_cwd", "cwd %q cannot be made absolute: %v", cwd, err)
	}
	if st, err := os.Stat(abs); err != nil || !st.IsDir() {
		return "", errCode("invalid_cwd", "cwd %q is not an existing directory", abs)
	}
	return abs, nil
}

// modelOptionValue is dsh's opaque ACP model selector:
// JSON.stringify([provider, model]), sent as a string.
func modelOptionValue(provider, model string) string {
	value, _ := json.Marshal([]string{provider, model})
	return string(value)
}

// advertisedModel is one entry of session/new's model config
// option (grouped by provider in dsh; flat lists also occur in
// ACP, so both shapes are read).
type advertisedModel struct {
	Group string // provider id ("" for flat options)
	Name  string
	Value string
}

// parseAdvertisedModels extracts the model config option from a
// session/new result. ok=false means the result advertised no
// model option at all (older dsh / fakes): the caller falls back
// to the constructed selector value.
func parseAdvertisedModels(raw json.RawMessage) (models []advertisedModel, ok bool) {
	var res struct {
		ConfigOptions []struct {
			ID      string `json:"id"`
			Options []struct {
				Group   string `json:"group"`
				Name    string `json:"name"`
				Value   string `json:"value"`
				Options []struct {
					Name  string `json:"name"`
					Value string `json:"value"`
				} `json:"options"`
			} `json:"options"`
		} `json:"configOptions"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, false
	}
	for _, opt := range res.ConfigOptions {
		if opt.ID != "model" {
			continue
		}
		for _, entry := range opt.Options {
			if len(entry.Options) > 0 {
				for _, sub := range entry.Options {
					models = append(models, advertisedModel{
						Group: entry.Group, Name: sub.Name, Value: sub.Value})
				}
			} else if entry.Value != "" {
				models = append(models, advertisedModel{
					Name: entry.Name, Value: entry.Value})
			}
		}
		return models, true
	}
	return nil, false
}

// resolveModelValue picks the advertised selector for
// provider/model, returned verbatim (the value is opaque; never
// reconstruct what dsh already handed us). Matching, in order:
// exact constructed value, value parsing as [provider, model],
// group==provider && name==model.
func resolveModelValue(models []advertisedModel, provider, model string) (string, bool) {
	want := modelOptionValue(provider, model)
	for _, m := range models {
		if m.Value == want {
			return m.Value, true
		}
	}
	for _, m := range models {
		var pair []string
		if json.Unmarshal([]byte(m.Value), &pair) == nil &&
			len(pair) == 2 && pair[0] == provider && pair[1] == model {
			return m.Value, true
		}
	}
	for _, m := range models {
		if m.Group == provider && m.Name == model && m.Value != "" {
			return m.Value, true
		}
	}
	return "", false
}

func advertisedValues(models []advertisedModel) string {
	values := make([]string, 0, len(models))
	for _, m := range models {
		values = append(values, m.Value)
	}
	if len(values) == 0 {
		return "（无）"
	}
	return strings.Join(values, ", ")
}

// NewSession creates a session and explicitly sets provider+model
// (ACP does not inherit agent-default-model — spike pitfall).
// cwd may be relative (e.g. the default "workspace"); it is made
// absolute before session/new, which requires an absolute path.
//
// The selector is resolved against the model options session/new
// advertises. If the running dsh does not advertise the
// configured provider/model, its catalog predates the current
// cordis.patch.yml (dsh reads the patch only at startup), so dsh
// is restarted once via Options.Restart and session creation is
// retried; a still-unknown option is a structured
// model_option_unknown naming what dsh does advertise.
func (c *Client) NewSession(ctx context.Context, cwd string) (string, error) {
	cwd, err := c.sessionCwd(cwd)
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	provider, model, restart := c.opts.Provider, c.opts.Model, c.opts.Restart
	c.mu.Unlock()
	if provider == "" || model == "" {
		// Never silently inherit dsh's builtin default route
		// (deepseek-official): that surfaces as a confusing
		// "llm-deepseek: no API key" deep inside a sub-agent.
		return "", errCode("model_not_configured",
			"本地模型未配置（provider=%q model=%q）：先在设置页填 base_url 与模型名并保存，子 agent 才会走本地模型而不是 dsh 官方路由",
			provider, model)
	}
	for attempt := 0; ; attempt++ {
		sid, advertised, err := c.newSessionOnce(ctx, cwd, provider, model)
		if err == nil {
			return sid, nil
		}
		var ae *Error
		if !errors.As(err, &ae) || ae.Code != "model_option_unknown" {
			return "", err
		}
		if attempt > 0 || restart == nil {
			return "", errCode("model_option_unknown",
				"dsh 不认识模型选项 %s：运行中的 dsh 模型目录里只有 %s。cordis.patch.yml 只在 dsh 启动时加载——模型刚改过或 patch 被改过时需重启 dsh；也请核对设置页模型名与端点 /v1/models 的 id 一致",
				modelOptionValue(provider, model), advertisedValues(advertised))
		}
		c.log.Warn("acp_model_option_stale_restarting_dsh",
			"provider", provider, "model", model,
			"advertised", advertisedValues(advertised))
		if rerr := restart(ctx); rerr != nil {
			return "", errCode("model_option_unknown",
				"dsh 不认识模型选项 %s（目录里只有 %s），自动重启 dsh 重新加载 cordis.patch.yml 失败：%v",
				modelOptionValue(provider, model), advertisedValues(advertised), rerr)
		}
	}
}

// newSessionOnce is one session/new + set_config_option round.
// A model_option_unknown error carries the advertised models so
// the caller can decide on the stale-catalog restart.
func (c *Client) newSessionOnce(ctx context.Context, cwd, provider, model string) (string, []advertisedModel, error) {
	raw, err := c.Call(ctx, "session/new", map[string]any{
		"cwd": cwd, "mcpServers": []any{},
	})
	if err != nil {
		return "", nil, err
	}
	var res struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || res.SessionID == "" {
		return "", nil, errCode("bad_response", "session/new returned no sessionId: %s", truncate(string(raw), 200))
	}
	value := modelOptionValue(provider, model)
	if models, ok := parseAdvertisedModels(raw); ok {
		resolved, found := resolveModelValue(models, provider, model)
		if !found {
			return "", models, errCode("model_option_unknown",
				"unknown model option: %s", value)
		}
		value = resolved
	}
	c.mu.Lock()
	c.sessions[res.SessionID] = &strings.Builder{}
	c.mu.Unlock()
	if _, err := c.Call(ctx, "session/set_config_option", map[string]any{
		"sessionId": res.SessionID, "configId": "model", "value": value,
	}); err != nil {
		// Advertised yet rejected (catalog changed under us):
		// same stale-catalog signature, same one-restart retry.
		if strings.Contains(err.Error(), "unknown model option") {
			return "", nil, errCode("model_option_unknown", "%v", err)
		}
		return "", nil, err
	}
	return res.SessionID, nil, nil
}

// SetModel hot-updates provider+model for future sessions (settings
// page save), so sub-agents follow the same model as direct chat.
func (c *Client) SetModel(provider, model string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.opts.Provider = provider
	c.opts.Model = model
}

// SetRestartHook wires the stale-catalog self-heal (see
// Options.Restart) after construction — the daemon builds the
// supervisor around this client, so the hook cannot be an
// Options field there.
func (c *Client) SetRestartHook(restart func(ctx context.Context) error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.opts.Restart = restart
}

// Prompt sends one prompt and waits for completion, collecting
// streamed agent text. ctx cancellation sends session/cancel.
func (c *Client) Prompt(ctx context.Context, sessionID, text string) (*Result, error) {
	type outcome struct {
		raw json.RawMessage
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		raw, err := c.Call(context.Background(), "session/prompt", map[string]any{
			"sessionId": sessionID,
			"prompt":    []map[string]any{{"type": "text", "text": text}},
		})
		done <- outcome{raw, err}
	}()
	var raw json.RawMessage
	select {
	case <-ctx.Done():
		c.Cancel(sessionID)
		// Give dsh a bounded moment to acknowledge the cancel so
		// the next task does not race a still-running turn.
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
		return nil, errCode("cancelled", "prompt cancelled: %v", ctx.Err())
	case out := <-done:
		if out.err != nil {
			return nil, out.err
		}
		raw = out.raw
	}
	var res struct {
		StopReason string          `json:"stopReason"`
		Usage      json.RawMessage `json:"usage"`
	}
	_ = json.Unmarshal(raw, &res)
	c.mu.Lock()
	textOut := ""
	if b := c.sessions[sessionID]; b != nil {
		textOut = b.String()
	}
	usage := parseUsage(res.Usage)
	if u, ok := c.usage[sessionID]; ok {
		// dsh reports context occupancy via usage_update
		// notifications ({used, size}), not the prompt result.
		if usage.TotalTokens == 0 {
			usage.TotalTokens = u.TotalTokens
		}
		if usage.InputTokens == 0 {
			usage.InputTokens = u.InputTokens
		}
		if usage.ContextSize == 0 {
			usage.ContextSize = u.ContextSize
		}
	}
	c.mu.Unlock()
	return &Result{
		SessionID: sessionID, Text: textOut,
		StopReason: res.StopReason, Usage: usage,
	}, nil
}

// RunTask is the one-shot path: new session, prompt, discard
// session (context destroyed). Used by the task executor.
func (c *Client) RunTask(ctx context.Context, cwd, prompt string) (*Result, error) {
	if err := c.Start(ctx); err != nil {
		return nil, err
	}
	sid, err := c.NewSession(ctx, cwd)
	if err != nil {
		return nil, err
	}
	defer func() {
		c.mu.Lock()
		delete(c.sessions, sid)
		delete(c.usage, sid)
		c.mu.Unlock()
	}()
	return c.Prompt(ctx, sid, prompt)
}

// Cancel sends session/cancel (notification, best effort).
func (c *Client) Cancel(sessionID string) {
	_ = c.notify("session/cancel", map[string]any{"sessionId": sessionID})
}

// Close gracefully terminates the resident process: close stdin
// (ACP EOF), give it a bounded grace period, then kill. Safe to
// call repeatedly and concurrently with a crash.
func (c *Client) Close() error {
	c.mu.Lock()
	cmd, stdin, done := c.cmd, c.stdin, c.done
	c.closed = true
	c.mu.Unlock()
	if cmd == nil {
		return nil
	}
	if stdin != nil {
		_ = stdin.Close()
	}
	if done != nil {
		select {
		case <-done:
			return nil
		case <-time.After(3 * time.Second):
		}
	}
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
	return nil
}

// killLocked is the immediate-kill path used when initialize
// fails. Caller holds c.mu.
func (c *Client) killLocked() {
	if c.cmd == nil {
		return
	}
	c.closed = true
	if c.stdin != nil {
		c.stdin.Close()
	}
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
	c.cmd = nil
	c.exited = true
}

// Call issues one JSON-RPC request.
func (c *Client) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	raw, err := c.callLocked(ctx, method, params)
	c.mu.Unlock()
	return raw, err
}

// callLocked requires c.mu held on entry and returns with it held;
// the lock is released while waiting for the response.
func (c *Client) callLocked(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if c.cmd == nil || c.closed {
		return nil, errCode("not_started", "acp client not started")
	}
	c.nextID++
	id := c.nextID
	ch := make(chan rpcMessage, 1)
	c.pending[id] = ch
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": id, "method": method, "params": params,
	})
	_, werr := c.stdin.Write(append(payload, '\n'))
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
	}()
	if werr != nil {
		return nil, errCode("dsh_exit", "write to dsh stdin: %v (stderr: %s)", werr, c.stderr.String())
	}
	select {
	case <-ctx.Done():
		return nil, errCode("cancelled", "%s: %v", method, ctx.Err())
	case msg := <-ch:
		if msg.Error != nil {
			return nil, errCode("rpc_error", "%s: [%d] %s", method, msg.Error.Code, msg.Error.Message)
		}
		return msg.Result, nil
	}
}

func (c *Client) notify(method string, params any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cmd == nil || c.closed {
		return errCode("not_started", "acp client not started")
	}
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "method": method, "params": params,
	})
	_, err := c.stdin.Write(append(payload, '\n'))
	return err
}

func (c *Client) failPending(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, ch := range c.pending {
		select {
		case ch <- rpcMessage{ID: &id, Error: &struct {
			Code    int             `json:"code"`
			Message string          `json:"message"`
			Data    json.RawMessage `json:"data,omitempty"`
		}{Code: -32000, Message: err.Error()}}:
		default:
		}
	}
}

func (c *Client) readLoop(stdout io.Reader) {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64<<10), 16<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var msg rpcMessage
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			c.log.Warn("acp_bad_line", "line", truncate(line, 200))
			continue
		}
		if msg.ID != nil && msg.Method == "" {
			c.mu.Lock()
			ch := c.pending[*msg.ID]
			c.mu.Unlock()
			if ch != nil {
				ch <- msg
			}
			continue
		}
		if msg.Method == "session/update" {
			c.handleUpdate(msg.Params)
		}
		// Other notifications/requests from dsh are logged, not
		// answered: clientCapabilities declare no fs/terminal.
	}
}

func (c *Client) handleUpdate(params json.RawMessage) {
	var u struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			SessionUpdate string `json:"sessionUpdate"`
			Used          int64  `json:"used"`
			Size          int64  `json:"size"`
			Content       struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"update"`
	}
	if err := json.Unmarshal(params, &u); err != nil {
		return
	}
	if u.Update.SessionUpdate == "usage_update" {
		c.mu.Lock()
		c.usage[u.SessionID] = Usage{
			InputTokens: u.Update.Used, TotalTokens: u.Update.Used,
			ContextSize: u.Update.Size,
		}
		c.mu.Unlock()
		return
	}
	if u.Update.SessionUpdate != "agent_message_chunk" || u.Update.Content.Text == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	b := c.sessions[u.SessionID]
	if b == nil {
		b = &strings.Builder{}
		c.sessions[u.SessionID] = b
	}
	// Bound retained text (context economy); summaries are short.
	if b.Len() < 256<<10 {
		b.WriteString(u.Update.Content.Text)
	}
}

func parseUsage(raw json.RawMessage) Usage {
	u := Usage{Raw: string(raw)}
	if len(raw) == 0 {
		return u
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return u
	}
	get := func(keys ...string) int64 {
		for _, k := range keys {
			if v, ok := m[k].(float64); ok {
				return int64(v)
			}
		}
		return 0
	}
	u.InputTokens = get("inputTokens", "input_tokens", "promptTokens", "used")
	u.OutputTokens = get("outputTokens", "output_tokens", "completionTokens")
	u.TotalTokens = get("totalTokens", "total_tokens")
	u.ContextSize = get("contextSize", "size", "contextWindow")
	if u.TotalTokens == 0 {
		u.TotalTokens = u.InputTokens + u.OutputTokens
	}
	return u
}

// truncate caps s at max runes (not bytes) so multi-byte UTF-8 is
// never split into U+FFFD replacement characters.
func truncate(s string, max int) string {
	if max < 0 {
		max = 0
	}
	s = strings.ToValidUTF8(s, "")
	if r := []rune(s); len(r) > max {
		return string(r[:max])
	}
	return s
}

type ringBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func newRingBuffer(max int) *ringBuffer { return &ringBuffer{max: max} }

func (r *ringBuffer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, p...)
	if len(r.buf) > r.max {
		r.buf = r.buf[len(r.buf)-r.max:]
	}
	return len(p), nil
}

func (r *ringBuffer) String() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.TrimSpace(string(r.buf))
}
