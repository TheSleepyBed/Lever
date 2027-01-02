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
	"bytes"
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

	"lever/internal/infrastructure/config"
	"lever/internal/infrastructure/errcode"
	"lever/internal/observability/obs"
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
	SessionID string
	Text      string
	// Reasoning is the agent_thought_chunk stream, kept separate
	// from Text so task detail can show thinking vs answer.
	// Empty when dsh/the model exposes no thought chunks.
	Reasoning  string
	StopReason string
	Usage      Usage
	// ToolCalls records tool activity (title/kind/status)
	// separately from Text/Reasoning (Phase 4).
	ToolCalls []ToolActivity
}

// ToolActivity is one ACP tool_call/tool_call_update record.
type ToolActivity struct {
	Title  string
	Kind   string
	Status string
}

type Client struct {
	opts Options
	log  obs.Logger

	mu sync.Mutex
	// writeMu serializes stdin writes so payloads never
	// interleave. It is separate from mu: a write wedged on a
	// full pipe (dsh not reading) must not block Running/PID/
	// SetModel/Close, which only need mu (R04-09).
	writeMu   sync.Mutex
	cmd       *exec.Cmd
	contained procContainment
	stdin     io.WriteCloser
	// poisoned holds session IDs whose turn could not be
	// confirmed cancelled (dsh was killed instead) plus discarded
	// one-shot sessions: late chunks for them are dropped, never
	// resurrecting a builder (R04-01). Cleared when a new session
	// reuses the ID or a new dsh generation starts.
	poisoned  map[string]bool
	nextID    int64
	pending   map[int64]chan rpcMessage
	sessions  map[string]*strings.Builder
	observers map[string]func(kind, text string)
	thoughts  map[string]*strings.Builder
	tools     map[string][]ToolActivity
	usage     map[string]Usage
	closed    bool
	// ready is true only after initialize completed for the
	// current cmd; cmd alone being set (spawn done, initialize
	// in flight) must never be read as "usable".
	ready bool
	// starting is the in-flight Start attempt, if any. Concurrent
	// Start callers wait on it and share its result instead of
	// observing a half-initialized process.
	starting *startAttempt
	stderr   *ringBuffer
	done     chan struct{}
	pid      int
	exited   bool
}

// startAttempt is one Start execution shared by every concurrent
// caller: done closes when the leader finished, err is its result
// (written before done closes, so waiters may read it lock-free).
type startAttempt struct {
	done chan struct{}
	err  error
}

// maxACPLineBytes caps one JSON-RPC line from dsh. The old
// bufio.Scanner died silently past 16MiB (a long tool result /
// chunk line), leaving every pending call hanging forever; the
// Reader loop tolerates lines up to this bound and fails pending
// calls past it. A var so tests can shrink it.
var maxACPLineBytes = 64 << 20

// cancelConfirmTimeout bounds how long Prompt waits for dsh to
// confirm session/cancel before killing the dsh process tree
// (R04-01). A var so tests can shrink it.
var cancelConfirmTimeout = 5 * time.Second

// acpWriteTimeout bounds one stdin write (R04-09): a large
// prompt filling the pipe while dsh stops reading must not
// wedge the client forever. On expiry (or ctx cancellation
// mid-write, which may leave a partial line) the process tree
// is killed — the stream is unusable either way, and killing
// is what unblocks the write. A var so tests can shrink it.
var acpWriteTimeout = 10 * time.Second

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
	// failErr carries a locally-generated failure (process exit,
	// stdout EOF) to a pending call with its structured code
	// intact, instead of laundering it into an rpc_error.
	failErr error `json:"-"`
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
		poisoned: map[string]bool{},
		thoughts: map[string]*strings.Builder{},
		tools:    map[string][]ToolActivity{},
		usage:    map[string]Usage{}}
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
		return "", errCode(errcode.DSHNotFound, "dsh executable not found (install @deepseek-ai/dsh@%s or set dsh.path)", config.PinnedDSHVersion)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	argv := wrapArgv(path, []string{"--version"})
	out, err := exec.CommandContext(ctx, argv[0], argv[1:]...).Output()
	if err != nil {
		return "", errCode(errcode.DSHExit, "dsh --version failed: %v", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// Start spawns the resident dsh ACP process and initializes it.
// A missing binary is a structured dsh_not_found error, never a
// panic or a silent fallback.
//
// Concurrency: exactly one caller leads a start attempt; every
// concurrent caller waits for that same attempt and returns its
// result. Nobody returns early on a spawned-but-uninitialized
// process (the old code released the lock while waiting for the
// initialize response, so a second Start saw cmd set and returned
// nil, and its session/new raced initialize and failed), and
// nobody spawns a second process.
func (c *Client) Start(ctx context.Context) error {
	c.mu.Lock()
	if c.cmd != nil && c.ready && !c.closed && !c.exited {
		c.mu.Unlock()
		return nil
	}
	if att := c.starting; att != nil {
		c.mu.Unlock()
		select {
		case <-att.done:
			return att.err
		case <-ctx.Done():
			return errCode(errcode.Cancelled, "waiting for dsh start: %v", ctx.Err())
		}
	}
	att := &startAttempt{done: make(chan struct{})}
	c.starting = att
	err := c.startLocked(ctx) // mu held on entry and return
	att.err = err
	if c.starting == att {
		c.starting = nil
	}
	close(att.done)
	c.mu.Unlock()
	return err
}

// envHas reports whether env (KEY=value entries) sets name.
func envHas(env []string, name string) bool {
	prefix := name + "="
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			return true
		}
	}
	return false
}

// startLocked is the leader's spawn+initialize. Caller holds c.mu
// and gets it back held (callLocked releases it while waiting for
// the initialize response, which is exactly when concurrent Start
// callers queue on c.starting above).
func (c *Client) startLocked(ctx context.Context) error {
	// Replacing a previous generation (exited, closed, or killed
	// after a failed initialize): its pending calls belong to a
	// dead process and must fail now, not hang — and must fail
	// before the new generation registers its own pending calls,
	// so the old generation's late exit handlers (identity-checked
	// in processExited) can never fail the new one's.
	if c.cmd != nil && !c.exited {
		c.killTreeLocked()
	}
	c.failPendingLocked(errCode(errcode.DSHExit, "dsh process restarting"))
	c.cmd, c.contained, c.stdin, c.exited, c.closed, c.ready = nil, nil, nil, false, false, false
	c.sessions = map[string]*strings.Builder{}
	c.thoughts = map[string]*strings.Builder{}
	c.usage = map[string]Usage{}
	c.poisoned = map[string]bool{}
	argv := c.opts.Command
	if len(argv) == 0 {
		path := DiscoverPath(c.opts.Path)
		if path == "" {
			return errCode(errcode.DSHNotFound,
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
			return errCode(errcode.InvalidCwd, "dsh working directory %q: %v", c.opts.Dir, err)
		}
		c.opts.Dir = dir
		cmd.Dir = dir
	}
	env := os.Environ()
	if c.opts.Home != "" {
		env = append(env, "DSH_HOME="+c.opts.Home)
	}
	env = append(env, c.opts.Env...)
	// Node (dsh) does not read the OS cert store by default, so a
	// local TLS-intercepting proxy/accelerator whose CA is
	// installed in Windows breaks dsh's web_fetch with
	// UNABLE_TO_VERIFY_LEAF_SIGNATURE while the browser and Go
	// fetch work fine. NODE_USE_SYSTEM_CA=1 (Node >= 22.15) makes
	// Node trust the system pool too; older Node ignores the
	// unknown variable. An explicit user value always wins.
	if !envHas(env, "NODE_USE_SYSTEM_CA") {
		env = append(env, "NODE_USE_SYSTEM_CA=1")
	}
	cmd.Env = env
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return errCode(errcode.DSHExit, "stdin pipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return errCode(errcode.DSHExit, "stdout pipe: %v", err)
	}
	stderrBuf := newRingBuffer(8192)
	c.stderr = stderrBuf
	if c.opts.Stderr != nil {
		cmd.Stderr = io.MultiWriter(stderrBuf, c.opts.Stderr)
	} else {
		cmd.Stderr = stderrBuf
	}
	// Contained start (Unix process group / Windows Job Object)
	// so killing dsh kills its whole tree — a dsh.cmd -> node
	// orphan would keep holding the model (R04-08).
	contained, err := startContained(cmd)
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) || os.IsNotExist(err) {
			return errCode(errcode.DSHNotFound, "cannot start %s: %v", argv[0], err)
		}
		return errCode(errcode.DSHExit, "cannot start %s: %v", argv[0], err)
	}
	c.cmd, c.contained, c.stdin, c.closed, c.exited, c.ready = cmd, contained, stdin, false, false, false
	c.pid = cmd.Process.Pid
	c.done = make(chan struct{})
	done := c.done
	go c.readLoop(stdout, cmd, stderrBuf)
	go func() {
		_ = cmd.Wait()
		contained.cleanup()
		// Mark exited + fail pending before closing done, so a
		// Close() waiter that wakes on done never observes a
		// process that still looks alive with hanging calls.
		c.processExited(cmd, errCode(errcode.DSHExit,
			"dsh process exited; stderr tail: %s", stderrBuf.String()))
		close(done)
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
	if c.exited {
		// Died between the initialize response and here: report
		// the exit instead of declaring a dead process ready.
		c.killLocked()
		return errCode(errcode.DSHExit, "dsh exited during initialize; stderr tail: %s", stderrBuf.String())
	}
	c.ready = true
	return nil
}

// Running reports a spawned AND initialized process; during
// initialize it is false, so supervisors/diagnostics never treat
// a half-started dsh as usable.
func (c *Client) Running() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cmd != nil && c.ready && !c.closed && !c.exited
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

// killTreeLocked kills the current dsh process tree. Caller
// holds c.mu. Falls back to a direct kill if containment is
// somehow absent.
func (c *Client) killTreeLocked() {
	if c.contained != nil {
		_ = c.contained.killTree()
	} else if c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
}

// killCurrentTree kills the current generation's process tree
// without holding c.mu during the kill.
func (c *Client) killCurrentTree() {
	c.mu.Lock()
	contained, cmd := c.contained, c.cmd
	c.mu.Unlock()
	if contained != nil {
		_ = contained.killTree()
	} else if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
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
			return "", errCode(errcode.InvalidCwd, "no cwd given and working directory unavailable: %v", err)
		}
		cwd = wd
	}
	abs, err := absPath(cwd)
	if err != nil {
		return "", errCode(errcode.InvalidCwd, "cwd %q cannot be made absolute: %v", cwd, err)
	}
	if st, err := os.Stat(abs); err != nil || !st.IsDir() {
		return "", errCode(errcode.InvalidCwd, "cwd %q is not an existing directory", abs)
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
		return "(none)"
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
		return "", errCode(errcode.ModelNotConfigured,
			"local model not configured (provider=%q model=%q): fill in base_url and the model name on the settings page and save, so sub-agents use the local model instead of the official dsh route",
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
			return "", errCode(errcode.ModelOptionUnknown,
				"dsh does not recognise model option %s: the running dsh model catalogue only has %s. cordis.patch.yml loads only at dsh start — restart dsh after changing the model or the patch; also check the settings-page model name matches an id from the endpoint /v1/models",
				modelOptionValue(provider, model), advertisedValues(advertised))
		}
		c.log.Warn("acp_model_option_stale_restarting_dsh",
			"provider", provider, "model", model,
			"advertised", advertisedValues(advertised))
		if rerr := restart(ctx); rerr != nil {
			return "", errCode(errcode.ModelOptionUnknown,
				"dsh does not recognise model option %s (catalogue only has %s); auto-restarting dsh to reload cordis.patch.yml failed: %v",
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
		return "", nil, errCode(errcode.BadResponse, "session/new returned no sessionId: %s", truncate(string(raw), 200))
	}
	value := modelOptionValue(provider, model)
	if models, ok := parseAdvertisedModels(raw); ok {
		resolved, found := resolveModelValue(models, provider, model)
		if !found {
			return "", models, errCode(errcode.ModelOptionUnknown,
				"unknown model option: %s", value)
		}
		value = resolved
	}
	c.mu.Lock()
	c.sessions[res.SessionID] = &strings.Builder{}
	delete(c.poisoned, res.SessionID) // ID reuse by a fresh session
	c.mu.Unlock()
	if _, err := c.Call(ctx, "session/set_config_option", map[string]any{
		"sessionId": res.SessionID, "configId": "model", "value": value,
	}); err != nil {
		c.mu.Lock()
		delete(c.sessions, res.SessionID)
		delete(c.thoughts, res.SessionID)
		delete(c.tools, res.SessionID)
		if c.poisoned == nil {
			c.poisoned = map[string]bool{}
		}
		c.poisoned[res.SessionID] = true
		c.mu.Unlock()
		// Advertised yet rejected (catalog changed under us):
		// same stale-catalog signature, same one-restart retry.
		if strings.Contains(err.Error(), "unknown model option") {
			return "", nil, errCode(errcode.ModelOptionUnknown, "%v", err)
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
// streamed agent text. ctx cancellation sends session/cancel and
// waits for the pending prompt call to truly end before
// returning: the caller releases the single-model lease on our
// return, so returning while the old turn may still be
// generating would let two turns hit the local model at once
// (R04-01, the serial-lease hard rule). If dsh does not confirm
// the cancel within cancelConfirmTimeout, the session is
// poisoned and the dsh process tree is killed; killing it trips
// the supervisor's crash-restart (supervised mode) or the next
// Start respawns it (lazy mode). Prompt returns only after the
// pending call ended AND the process exited.
func (c *Client) Prompt(ctx context.Context, sessionID, text string) (*Result, error) {
	c.mu.Lock()
	poisoned := c.poisoned[sessionID]
	c.mu.Unlock()
	if poisoned {
		return nil, errCode(errcode.SessionPoisoned,
			"session %s was poisoned by an unconfirmed cancel; create a fresh session", sessionID)
	}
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
		select {
		case <-done:
			// Cancel confirmed: the turn is over.
			return nil, errCode(errcode.Cancelled, "prompt cancelled: %v", ctx.Err())
		case <-time.After(cancelConfirmTimeout):
		}
		// Unconfirmed: poison the session and kill dsh. Do not
		// return (and so do not let the caller release the model
		// lease) until the pending call ended and the process
		// is confirmed exited; re-kill periodically in case the
		// first kill raced a respawn.
		c.mu.Lock()
		if c.poisoned == nil {
			c.poisoned = map[string]bool{}
		}
		c.poisoned[sessionID] = true
		procDone := c.done
		c.mu.Unlock()
		c.log.Warn("acp_cancel_unconfirmed_killing_dsh",
			"session", sessionID, "timeout", cancelConfirmTimeout.String())
		c.killCurrentTree()
		for {
			select {
			case <-done:
				goto pendingEnded
			case <-time.After(5 * time.Second):
				c.killCurrentTree()
			}
		}
	pendingEnded:
		if procDone != nil {
			for {
				select {
				case <-procDone:
					goto processExited
				case <-time.After(5 * time.Second):
					c.killCurrentTree()
				}
			}
		}
	processExited:
		return nil, errCode(errcode.Cancelled,
			"prompt cancelled: %v (dsh did not confirm cancel within %s; session poisoned and dsh process tree killed, supervisor will restart it)",
			ctx.Err(), cancelConfirmTimeout)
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
	reasoningOut := ""
	if b := c.thoughts[sessionID]; b != nil {
		reasoningOut = b.String()
	}
	toolCalls := append([]ToolActivity(nil), c.tools[sessionID]...)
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
		SessionID: sessionID, Text: textOut, Reasoning: reasoningOut,
		StopReason: res.StopReason, Usage: usage, ToolCalls: toolCalls,
	}, nil
}

// RunTask is the one-shot path: new session, prompt, discard
// session (context destroyed). Used by the task executor.
func (c *Client) RunTask(ctx context.Context, cwd, prompt string) (*Result, error) {
	return c.RunTaskObserved(ctx, cwd, prompt, nil)
}

// RunTaskObserved is RunTask plus a live stream observer: kind is
// "message" | "thought" | "tool", text is the delta (tool lines
// are human-readable). The observer is called from the read loop
// and must not block for long.
func (c *Client) RunTaskObserved(ctx context.Context, cwd, prompt string, observe func(kind, text string)) (*Result, error) {
	if err := c.Start(ctx); err != nil {
		return nil, err
	}
	sid, err := c.NewSession(ctx, cwd)
	if err != nil {
		return nil, err
	}
	if observe != nil {
		c.mu.Lock()
		if c.observers == nil {
			c.observers = map[string]func(kind, text string){}
		}
		c.observers[sid] = observe
		c.mu.Unlock()
	}
	defer func() {
		c.mu.Lock()
		delete(c.sessions, sid)
		delete(c.thoughts, sid)
		delete(c.usage, sid)
		delete(c.observers, sid)
		delete(c.tools, sid)
		if c.poisoned == nil {
			c.poisoned = map[string]bool{}
		}
		// Tombstone: a late chunk must not resurrect a builder
		// for this discarded one-shot session (R04-01).
		c.poisoned[sid] = true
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
	cmd, stdin, done, contained := c.cmd, c.stdin, c.done, c.contained
	c.closed = true
	c.ready = false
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
			c.failPendingFor(cmd, errCode(errcode.DSHExit, "dsh process closed"))
			return nil
		case <-time.After(3 * time.Second):
		}
	}
	if contained != nil {
		_ = contained.killTree()
	} else if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
	// Even if the process ignored EOF and the kill, no pending
	// call may hang past Close. Identity-checked: a Start that
	// already respawned a new generation keeps its own pending.
	c.failPendingFor(cmd, errCode(errcode.DSHExit, "dsh process closed"))
	return nil
}

// killLocked is the immediate-kill path used when initialize
// fails. Caller holds c.mu. Pending calls are failed here (the
// exit handlers will identity-mismatch on cmd=nil and skip), so
// nothing registered during the failed start can hang.
func (c *Client) killLocked() {
	if c.cmd == nil {
		c.ready = false
		return
	}
	_, stdin := c.cmd, c.stdin
	c.closed = true
	c.ready = false
	c.killTreeLocked()
	c.cmd = nil
	c.contained = nil
	c.stdin = nil
	c.exited = true
	if stdin != nil {
		stdin.Close()
	}
	c.failPendingLocked(errCode(errcode.DSHExit, "dsh process terminated"))
}

// Call issues one JSON-RPC request. While a Start is in flight
// (spawned, initialize pending) Call waits for it instead of
// racing session/new ahead of initialize; the leader's own
// initialize goes through callLocked directly.
func (c *Client) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	for {
		c.mu.Lock()
		att := c.starting
		if att == nil {
			raw, err := c.callLocked(ctx, method, params)
			c.mu.Unlock()
			return raw, err
		}
		c.mu.Unlock()
		select {
		case <-att.done:
			// Loop: callLocked's guards report the outcome
			// (ready -> proceed; failed start -> structured
			// not_started/dsh_exit) without trusting a stale
			// attempt result if a newer start already ran.
		case <-ctx.Done():
			return nil, errCode(errcode.Cancelled, "%s: %v", method, ctx.Err())
		}
	}
}

// callLocked requires c.mu held on entry and returns with it held;
// the lock is released while writing the request and while waiting
// for the response (R04-09: the write itself used to happen under
// c.mu with no deadline, so one wedged pipe froze Cancel/Close/
// Running/SetModel behind it).
func (c *Client) callLocked(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if c.exited || (c.cmd != nil && c.closed) {
		// The exit handlers already failed the pending calls
		// registered before death; a call registering after it
		// must fail here instead of waiting on a response that
		// can never arrive.
		return nil, errCode(errcode.DSHExit, "dsh process exited; stderr tail: %s", c.stderr.String())
	}
	if c.cmd == nil || c.stdin == nil {
		return nil, errCode(errcode.NotStarted, "acp client not started")
	}
	c.nextID++
	id := c.nextID
	ch := make(chan rpcMessage, 1)
	c.pending[id] = ch
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": id, "method": method, "params": params,
	})
	cmd, stdin, stderr := c.cmd, c.stdin, c.stderr
	c.mu.Unlock()
	werr := c.writeStdin(ctx, cmd, stdin, append(payload, '\n'))
	if werr != nil {
		c.mu.Lock()
		delete(c.pending, id)
		var ae *Error
		if errors.As(werr, &ae) {
			return nil, ae
		}
		return nil, errCode(errcode.DSHExit, "write to dsh stdin: %v (stderr: %s)", werr, stderr.String())
	}
	var raw json.RawMessage
	var rerr error
	select {
	case <-ctx.Done():
		rerr = errCode(errcode.Cancelled, "%s: %v", method, ctx.Err())
	case msg := <-ch:
		switch {
		case msg.failErr != nil:
			rerr = msg.failErr
		case msg.Error != nil:
			rerr = errCode(errcode.RPCError, "%s: [%d] %s", method, msg.Error.Code, msg.Error.Message)
		default:
			raw = msg.Result
		}
	}
	c.mu.Lock()
	delete(c.pending, id)
	return raw, rerr
}

func (c *Client) notify(method string, params any) error {
	c.mu.Lock()
	if c.cmd == nil || c.stdin == nil || c.closed || c.exited {
		c.mu.Unlock()
		return errCode(errcode.NotStarted, "acp client not started")
	}
	cmd, stdin := c.cmd, c.stdin
	c.mu.Unlock()
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "method": method, "params": params,
	})
	return c.writeStdin(context.Background(), cmd, stdin, append(payload, '\n'))
}

// writeStdin writes one payload to the given generation's stdin
// under writeMu (payloads never interleave) but WITHOUT c.mu,
// bounded by acpWriteTimeout and ctx (R04-09, mirroring MCP's
// writeWithDeadline). A timeout or mid-write ctx cancellation
// kills that generation's process tree: the pipe may hold a
// partial line, so the stream cannot be reused, and the kill is
// what unblocks the wedged write. The identity check keeps a
// stale writer from killing a respawned generation.
func (c *Client) writeStdin(ctx context.Context, cmd *exec.Cmd, stdin io.WriteCloser, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.mu.Lock()
	stale := c.cmd != cmd || c.closed || c.exited
	c.mu.Unlock()
	if stale {
		return errCode(errcode.DSHExit, "dsh process exited before write")
	}
	if err := ctx.Err(); err != nil {
		// Nothing written yet: no partial line, no kill needed.
		return errCode(errcode.Cancelled, "write to dsh stdin: %v", err)
	}
	timeout := acpWriteTimeout
	if dl, ok := ctx.Deadline(); ok {
		if d := time.Until(dl); d < timeout {
			timeout = d
		}
	}
	done := make(chan error, 1)
	go func() {
		_, err := stdin.Write(payload)
		done <- err
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		c.killGeneration(cmd)
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
		return errCode(errcode.Cancelled,
			"write to dsh stdin cancelled mid-write: %v (partial line possible; dsh process tree killed)", ctx.Err())
	case <-timer.C:
		c.killGeneration(cmd)
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
		return errCode(errcode.Timeout,
			"write to dsh stdin timed out after %s (dsh not reading stdin; process tree killed)", timeout)
	}
}

// killGeneration kills cmd's process tree only if cmd is still
// the current generation.
func (c *Client) killGeneration(cmd *exec.Cmd) {
	c.mu.Lock()
	if c.cmd != cmd {
		c.mu.Unlock()
		return
	}
	contained := c.contained
	c.mu.Unlock()
	if contained != nil {
		_ = contained.killTree()
	} else if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

// failPendingLocked fails and forgets every pending call.
// Caller holds c.mu. Sends are non-blocking: a call whose real
// response already landed keeps that response.
func (c *Client) failPendingLocked(err error) {
	for id, ch := range c.pending {
		delete(c.pending, id)
		msgID := id
		select {
		case ch <- rpcMessage{ID: &msgID, failErr: err}:
		default:
		}
	}
}

// failPendingFor fails pending calls only if cmd is still the
// current generation, so a late exit/close handler from a
// replaced process can never fail the new process's calls.
func (c *Client) failPendingFor(cmd *exec.Cmd, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cmd != cmd {
		return
	}
	c.failPendingLocked(err)
}

// processExited is the single exit path for both the Wait
// goroutine and the readLoop (EOF / read error / over-long line):
// mark exited, fail every pending call, and kill the process (a
// stdout EOF with a lingering process must not leave a zombie
// holding the model endpoint). Identity-checked against the
// current generation; safe to call from both paths.
func (c *Client) processExited(cmd *exec.Cmd, err error) {
	c.mu.Lock()
	if c.cmd != cmd {
		c.mu.Unlock()
		return
	}
	c.exited = true
	c.ready = false
	contained := c.contained
	c.failPendingLocked(err)
	c.mu.Unlock()
	if contained != nil {
		_ = contained.killTree()
	} else if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

// readLoop consumes dsh stdout line by line with a bufio.Reader:
// unlike bufio.Scanner it has no hard token limit that silently
// ends the loop on a long line. Lines up to maxACPLineBytes are
// tolerated; EOF, a read error, or an over-long line all funnel
// into processExited, which fails pending calls and kills the
// process — the loop never just stops and leaves tasks hanging
// on responses that will never come (holding the model lease).
func (c *Client) readLoop(stdout io.Reader, cmd *exec.Cmd, stderr *ringBuffer) {
	reader := bufio.NewReaderSize(stdout, 64<<10)
	for {
		line, err := readACPLine(reader, maxACPLineBytes)
		if len(bytes.TrimSpace(line)) > 0 {
			c.handleLine(line)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				c.processExited(cmd, errCode(errcode.DSHExit,
					"dsh stdout closed (EOF); stderr tail: %s", stderr.String()))
			} else {
				c.processExited(cmd, errCode(errcode.DSHExit,
					"reading dsh stdout: %v; stderr tail: %s", err, stderr.String()))
			}
			return
		}
	}
}

// readACPLine reads one '\n'-terminated line, accumulating across
// buffer-full chunks. A partial final line is returned together
// with io.EOF so it can still be dispatched before the exit is
// processed. A line longer than max is an error (and its bytes
// are dropped) rather than unbounded memory growth.
func readACPLine(reader *bufio.Reader, max int) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := reader.ReadSlice('\n')
		if len(buf)+len(chunk) > max {
			return nil, fmt.Errorf("acp line exceeds %d bytes", max)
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

func (c *Client) handleLine(line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return
	}
	var msg rpcMessage
	if err := json.Unmarshal(line, &msg); err != nil {
		c.log.Warn("acp_bad_line", "line", truncate(string(line), 200))
		return
	}
	if msg.ID != nil && msg.Method == "" {
		c.mu.Lock()
		ch := c.pending[*msg.ID]
		c.mu.Unlock()
		if ch != nil {
			// Non-blocking: if failPending already delivered an
			// exit error into the buffered channel, a late real
			// response must not wedge the readLoop forever.
			select {
			case ch <- msg:
			default:
				c.log.Warn("acp_late_response_dropped", "id", *msg.ID)
			}
		}
		return
	}
	if msg.Method == "session/update" {
		c.handleUpdate(msg.Params)
	}
	// Other notifications/requests from dsh are logged, not
	// answered: clientCapabilities declare no fs/terminal.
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
	c.mu.Lock()
	poisoned := c.poisoned[u.SessionID]
	c.mu.Unlock()
	if poisoned {
		return // late chunk for a poisoned/discarded session
	}
	if u.Update.SessionUpdate == "usage_update" {
		c.mu.Lock()
		if c.usage == nil {
			c.usage = map[string]Usage{}
		}
		c.usage[u.SessionID] = Usage{
			InputTokens: u.Update.Used, TotalTokens: u.Update.Used,
			ContextSize: u.Update.Size,
		}
		c.mu.Unlock()
		return
	}
	// Compaction events (dsh compaction-basic): diagnostics
	// only — record that the sub-agent context was compacted
	// (log + task stream) instead of silently dropping the
	// unknown update kind. Exact sessionUpdate spelling is
	// dsh-version dependent, hence the substring match.
	if strings.Contains(u.Update.SessionUpdate, "compact") {
		c.log.Info("acp_compaction", "session", u.SessionID,
			"update", u.Update.SessionUpdate)
		c.mu.Lock()
		observe := c.observers[u.SessionID]
		c.mu.Unlock()
		if observe != nil {
			observe("tool", "Context compacted ("+u.Update.SessionUpdate+")\n")
		}
		return
	}
	// Tool/plan updates: surface what the sub-agent is doing to
	// the stream observer as human-readable lines.
	if u.Update.SessionUpdate == "tool_call" || u.Update.SessionUpdate == "tool_call_update" ||
		u.Update.SessionUpdate == "plan" {
		if u.Update.SessionUpdate != "plan" {
			if act, ok := toolActivityOf(params); ok {
				c.mu.Lock()
				if c.tools == nil {
					c.tools = map[string][]ToolActivity{}
				}
				list := c.tools[u.SessionID]
				if len(list) < 200 && (len(list) == 0 || list[len(list)-1] != act) {
					c.tools[u.SessionID] = append(list, act)
				}
				c.mu.Unlock()
			}
		}
		c.mu.Lock()
		observe := c.observers[u.SessionID]
		c.mu.Unlock()
		if observe != nil {
			if line := toolUpdateLine(params); line != "" {
				observe("tool", line)
			}
		}
		return
	}
	if u.Update.Content.Text == "" ||
		(u.Update.SessionUpdate != "agent_message_chunk" &&
			u.Update.SessionUpdate != "agent_thought_chunk") {
		return
	}
	c.mu.Lock()
	if c.sessions == nil {
		c.sessions = map[string]*strings.Builder{}
	}
	store := c.sessions
	if u.Update.SessionUpdate == "agent_thought_chunk" {
		if c.thoughts == nil {
			c.thoughts = map[string]*strings.Builder{}
		}
		store = c.thoughts
	}
	b := store[u.SessionID]
	if b == nil {
		b = &strings.Builder{}
		store[u.SessionID] = b
	}
	// Bound retained text (context economy); summaries are short.
	if b.Len() < 256<<10 {
		b.WriteString(u.Update.Content.Text)
	}
	observe := c.observers[u.SessionID]
	c.mu.Unlock()
	if observe != nil {
		kind := "message"
		if u.Update.SessionUpdate == "agent_thought_chunk" {
			kind = "thought"
		}
		observe(kind, u.Update.Content.Text)
	}
}

// toolActivityOf extracts the structured tool record from an
// ACP tool_call update (title/kind/status; no arguments).
func toolActivityOf(params json.RawMessage) (ToolActivity, bool) {
	var u struct {
		Update struct {
			Title  string `json:"title"`
			Kind   string `json:"kind"`
			Status string `json:"status"`
		} `json:"update"`
	}
	if err := json.Unmarshal(params, &u); err != nil {
		return ToolActivity{}, false
	}
	act := ToolActivity{Title: u.Update.Title, Kind: u.Update.Kind, Status: u.Update.Status}
	return act, act.Title != "" || act.Kind != ""
}

// toolUpdateLine renders an ACP tool_call / tool_call_update /
// plan notification as one human-readable line for the task
// stream (what the sub-agent is doing, not just what it says).
func toolUpdateLine(params json.RawMessage) string {
	var u struct {
		Update struct {
			SessionUpdate string `json:"sessionUpdate"`
			Title         string `json:"title"`
			Kind          string `json:"kind"`
			Status        string `json:"status"`
			Entries       []struct {
				Content string `json:"content"`
				Status  string `json:"status"`
			} `json:"entries"`
		} `json:"update"`
	}
	if err := json.Unmarshal(params, &u); err != nil {
		return ""
	}
	if u.Update.SessionUpdate == "plan" {
		var parts []string
		for _, e := range u.Update.Entries {
			if e.Content != "" {
				parts = append(parts, e.Content+"（"+e.Status+"）")
			}
		}
		if len(parts) == 0 {
			return ""
		}
		return "计划：" + truncate(strings.Join(parts, "；"), 500) + "\n"
	}
	title := u.Update.Title
	if title == "" {
		title = u.Update.Kind
	}
	if title == "" {
		return ""
	}
	line := "工具：" + title
	if u.Update.Status != "" {
		line += "（" + u.Update.Status + "）"
	}
	return truncate(line, 500) + "\n"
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
