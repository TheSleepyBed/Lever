package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestMain doubles as the fake dsh ACP process when FAKE_ACP=1:
// initialize/session/new/set_config_option/session/prompt with
// streamed chunks, usage and cancel support.
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_ACP") == "1" {
		runFakeACP()
		return
	}
	os.Exit(m.Run())
}

// fakeAdvertised mirrors real dsh session/new configOptions:
// grouped model options with opaque JSON.stringify([provider,
// model]) values. FAKE_ACP_STATE_FILE containing "stale" makes
// the catalog predate the configured model (only the builtin
// deepseek-official route), like a resident dsh started before
// the model was configured.
func fakeAdvertised() (options []map[string]any, values map[string]bool) {
	stale := false
	if f := os.Getenv("FAKE_ACP_STATE_FILE"); f != "" {
		raw, err := os.ReadFile(f)
		stale = err != nil || strings.TrimSpace(string(raw)) != "fresh"
	}
	group := func(provider, name, model string) map[string]any {
		return map[string]any{"group": provider, "name": name,
			"options": []map[string]any{
				{"value": `["` + provider + `","` + model + `"]`, "name": model}}}
	}
	if stale {
		options = []map[string]any{group("deepseek-official", "DeepSeek API", "deepseek-v4-flash")}
	} else {
		options = []map[string]any{
			group("deepseek-official", "DeepSeek API", "deepseek-v4-flash"),
			group("strata", "Lever Model", "qwen-test"),
		}
	}
	values = map[string]bool{}
	for _, g := range options {
		for _, o := range g["options"].([]map[string]any) {
			values[o["value"].(string)] = true
		}
	}
	return options, values
}

func runFakeACP() {
	// Spawn accounting for the concurrent-Start test: one line
	// per process start.
	if f := os.Getenv("FAKE_ACP_SPAWN_FILE"); f != "" {
		if fh, err := os.OpenFile(f, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			_, _ = fh.WriteString("spawn\n")
			_ = fh.Close()
		}
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	enc := json.NewEncoder(os.Stdout)
	modelSet := ""
	sessionCwd := ""
	for scanner.Scan() {
		var msg struct {
			ID     *int64          `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
			continue
		}
		reply := func(result any) {
			if msg.ID != nil {
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": *msg.ID, "result": result})
			}
		}
		switch msg.Method {
		case "initialize":
			if ms, err := strconv.Atoi(os.Getenv("FAKE_ACP_INIT_DELAY_MS")); err == nil && ms > 0 {
				time.Sleep(time.Duration(ms) * time.Millisecond)
			}
			if os.Getenv("FAKE_ACP_INIT_FAIL") == "1" {
				if msg.ID != nil {
					_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": *msg.ID,
						"error": map[string]any{"code": -32000, "message": "initialize boom"}})
				}
				continue
			}
			reply(map[string]any{"protocolVersion": 1})
		case "session/new":
			var p struct {
				Cwd string `json:"cwd"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			sessionCwd = p.Cwd
			// Mirror real dsh: a relative cwd is Invalid params.
			if !filepath.IsAbs(p.Cwd) {
				if msg.ID != nil {
					_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": *msg.ID,
						"error": map[string]any{"code": -32602,
							"message": "Invalid params: cwd must be an absolute path"}})
				}
				continue
			}
			opts, _ := fakeAdvertised()
			reply(map[string]any{"sessionId": "sess-fake-1",
				"configOptions": []map[string]any{
					{"id": "model", "name": "Model", "category": "model",
						"type": "select", "options": opts}}})
		case "session/set_config_option":
			var p struct {
				ConfigID string `json:"configId"`
				Value    string `json:"value"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			// Mirror dsh-acp model-control: only advertised
			// values are accepted.
			if _, values := fakeAdvertised(); !values[p.Value] {
				if msg.ID != nil {
					_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": *msg.ID,
						"error": map[string]any{"code": -32602,
							"message": "Invalid params: unknown model option: " + p.Value}})
				}
				continue
			}
			modelSet = p.Value
			reply(map[string]any{"ok": true})
		case "session/prompt":
			var p struct {
				SessionID string `json:"sessionId"`
				Prompt    []struct {
					Text string `json:"text"`
				} `json:"prompt"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			text := ""
			if len(p.Prompt) > 0 {
				text = p.Prompt[0].Text
			}
			if strings.Contains(text, "SLEEP") {
				// Block until cancelled (notification arrives on
				// the same stdin; handled by the outer loop only
				// after we return — so poll with a short sleep
				// and let the client kill us if needed).
				time.Sleep(30 * time.Second)
			}
			chunk := "FAKE_OK model=" + modelSet + " cwd=" + sessionCwd
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "method": "session/update",
				"params": map[string]any{
					"sessionId": p.SessionID,
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": chunk},
					},
				},
			})
			reply(map[string]any{
				"stopReason": "end_turn",
				"usage":      map[string]any{"inputTokens": 100, "outputTokens": 5, "size": 131072},
			})
		case "session/cancel":
			// notification: no reply
		default:
			if msg.ID != nil {
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": *msg.ID,
					"error": map[string]any{"code": -32601, "message": "unknown method " + msg.Method}})
			}
		}
	}
}

func fakeClient(t *testing.T) *Client {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := New(Options{
		Command:  []string{exe},
		Env:      []string{"FAKE_ACP=1"},
		Provider: "strata",
		Model:    "qwen-test",
	})
	t.Cleanup(func() { c.Close() })
	return c
}

func TestFakeACPRunTaskSetsModelAndCollectsUsage(t *testing.T) {
	c := fakeClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	res, err := c.RunTask(ctx, t.TempDir(), "hello")
	if err != nil {
		t.Fatal(err)
	}
	if res.StopReason != "end_turn" {
		t.Errorf("stopReason = %q", res.StopReason)
	}
	if !strings.Contains(res.Text, `["strata","qwen-test"]`) {
		t.Errorf("model not set per session; text = %q", res.Text)
	}
	if res.Usage.InputTokens != 100 || res.Usage.OutputTokens != 5 || res.Usage.ContextSize != 131072 {
		t.Errorf("usage = %+v", res.Usage)
	}
	if !c.Running() {
		t.Error("resident process should stay up between tasks")
	}
}

func TestMissingDSHStructuredError(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	c := New(Options{Path: "/nonexistent/dsh-binary-xyz"})
	err := c.Start(context.Background())
	if err == nil {
		t.Fatal("missing dsh must error")
	}
	var ae *Error
	if !errors.As(err, &ae) || ae.Code != "dsh_not_found" {
		t.Fatalf("err = %v, want structured dsh_not_found", err)
	}
	if _, err := Version(context.Background(), "/nonexistent/dsh-binary-xyz"); err == nil {
		// Version falls back to discovery when path empty only;
		// an explicit bad path must error.
		t.Fatal("version of missing dsh must error")
	}
}

// TestTruncateChineseRunes: byte slicing split Chinese UTF-8 into
// U+FFFD; truncate must cap by runes.
func TestTruncateChineseRunes(t *testing.T) {
	long := strings.Repeat("中文错误信息", 50)
	got := truncate(long, 40)
	if n := len([]rune(got)); n != 40 || strings.ContainsRune(got, '�') {
		t.Fatalf("truncate = %q (%d runes)", got, n)
	}
	if truncate("中文", 40) != "中文" || truncate("中文", -1) != "" {
		t.Fatal("truncate short/negative cap wrong")
	}
}

// Regression: the default workspace_dir is the relative
// "workspace", which used to reach session/new verbatim and
// fail with "Invalid params: cwd must be an absolute path".
// A relative cwd (explicit, via Options.Dir, or empty) must be
// absolutized before it is sent; a missing dir is a structured
// invalid_cwd, never an RPC error from dsh.
func TestRelativeCwdAbsolutizedForSessionNew(t *testing.T) {
	base := t.TempDir()
	ws := filepath.Join(base, "workspace")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	prevWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(base); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(prevWd) })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	c := fakeClient(t)
	res, err := c.RunTask(ctx, "workspace", "hello")
	if err != nil {
		t.Fatalf("relative cwd must be absolutized, got: %v", err)
	}
	if !strings.Contains(res.Text, "cwd="+ws) {
		t.Errorf("session/new cwd not absolute workspace: %q", res.Text)
	}

	// Options.Dir relative + empty RunTask cwd: same path.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c2 := New(Options{Command: []string{exe}, Env: []string{"FAKE_ACP=1"},
		Dir: "workspace", Provider: "strata", Model: "qwen-test"})
	t.Cleanup(func() { c2.Close() })
	res, err = c2.RunTask(ctx, "", "hello")
	if err != nil {
		t.Fatalf("relative Options.Dir must be absolutized, got: %v", err)
	}
	if !strings.Contains(res.Text, "cwd="+ws) {
		t.Errorf("Options.Dir cwd not absolute workspace: %q", res.Text)
	}

	// Missing directory: structured invalid_cwd before any RPC.
	_, err = c.RunTask(ctx, filepath.Join(base, "nope"), "hello")
	var ae *Error
	if !errors.As(err, &ae) || ae.Code != "invalid_cwd" {
		t.Fatalf("missing cwd err = %v, want structured invalid_cwd", err)
	}
}

func TestSetModelHotUpdate(t *testing.T) {
	c := New(Options{Provider: "strata", Model: ""})
	c.SetModel("strata", "qwen-test")
	if c.opts.Provider != "strata" || c.opts.Model != "qwen-test" {
		t.Errorf("opts = %+v", c.opts)
	}
}

// Regression (unknown model option): dsh was auto-launched
// before the model was configured, so its catalog only has the
// builtin deepseek-official route. Dispatch must restart dsh
// once (reloading cordis.patch.yml) and retry, not fail with
// `unknown model option: ["strata",...]`.
func TestStaleCatalogRestartsDSHOnceAndRetries(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	if err := os.WriteFile(state, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := New(Options{
		Command:  []string{exe},
		Env:      []string{"FAKE_ACP=1", "FAKE_ACP_STATE_FILE=" + state},
		Provider: "strata",
		Model:    "qwen-test",
	})
	t.Cleanup(func() { c.Close() })
	restarts := 0
	c.SetRestartHook(func(ctx context.Context) error {
		restarts++
		// The restarted dsh reloads the patch: catalog fresh.
		if err := os.WriteFile(state, []byte("fresh"), 0o600); err != nil {
			return err
		}
		_ = c.Close()
		return c.Start(ctx)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	res, err := c.RunTask(ctx, t.TempDir(), "hello")
	if err != nil {
		t.Fatalf("stale catalog must self-heal, got: %v", err)
	}
	if restarts != 1 {
		t.Errorf("restarts = %d, want exactly 1", restarts)
	}
	if !strings.Contains(res.Text, `["strata","qwen-test"]`) {
		t.Errorf("model not set after restart; text = %q", res.Text)
	}
}

// Without a restart hook the same stale catalog is a structured
// model_option_unknown naming what dsh advertises, not an
// opaque rpc_error.
func TestStaleCatalogWithoutHookStructuredError(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	if err := os.WriteFile(state, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := New(Options{
		Command:  []string{exe},
		Env:      []string{"FAKE_ACP=1", "FAKE_ACP_STATE_FILE=" + state},
		Provider: "strata",
		Model:    "qwen-test",
	})
	t.Cleanup(func() { c.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, err = c.RunTask(ctx, t.TempDir(), "hello")
	var ae *Error
	if !errors.As(err, &ae) || ae.Code != "model_option_unknown" {
		t.Fatalf("err = %v, want structured model_option_unknown", err)
	}
	if !strings.Contains(err.Error(), `["deepseek-official","deepseek-v4-flash"]`) {
		t.Errorf("error must list advertised options: %v", err)
	}
}

// Regression (readLoop hang): the old bufio.Scanner loop ended
// silently on EOF / an over-long line, so pending calls waited
// forever and the task held the model lease. EOF must fail every
// pending call with structured dsh_exit and mark the client
// exited; a long-but-legal line must be delivered first.
func TestReadLoopEOFFailsPendingAndMarksExited(t *testing.T) {
	c := New(Options{Provider: "strata", Model: "qwen-test"})
	cmd := &exec.Cmd{}
	c.cmd = cmd
	answered := make(chan rpcMessage, 1)
	hanging := make(chan rpcMessage, 1)
	c.pending[1] = answered
	c.pending[2] = hanging

	// A chunk far past the old scanner's 64KiB initial buffer,
	// then the response for id 1, then EOF with id 2 unanswered.
	longText := strings.Repeat("x", 200<<10)
	var input strings.Builder
	input.WriteString(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"` + longText + `"}}}}` + "\n")
	input.WriteString(`{"jsonrpc":"2.0","id":1,"result":{"ok":true}}` + "\n")

	done := make(chan struct{})
	go func() {
		c.readLoop(strings.NewReader(input.String()), cmd, newRingBuffer(8192))
		close(done)
	}()
	select {
	case msg := <-answered:
		if msg.failErr != nil || !strings.Contains(string(msg.Result), "ok") {
			t.Fatalf("answered msg = %+v failErr=%v", msg, msg.failErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("response after long line never delivered")
	}
	select {
	case msg := <-hanging:
		var ae *Error
		if !errors.As(msg.failErr, &ae) || ae.Code != "dsh_exit" {
			t.Fatalf("pending failErr = %v, want structured dsh_exit", msg.failErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("EOF did not fail pending call (task would hang holding the lease)")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("readLoop did not return after EOF")
	}
	c.mu.Lock()
	exited, ready, pending := c.exited, c.ready, len(c.pending)
	c.mu.Unlock()
	if !exited || ready || pending != 0 {
		t.Fatalf("after EOF exited=%v ready=%v pending=%d", exited, ready, pending)
	}
	if c.Running() {
		t.Fatal("Running() true after stdout EOF")
	}
	// A call registering after death fails fast instead of hanging.
	if _, err := c.Call(context.Background(), "session/new", map[string]any{}); err == nil {
		t.Fatal("Call after exit must fail, not hang")
	} else {
		var ae *Error
		if !errors.As(err, &ae) || ae.Code != "dsh_exit" {
			t.Fatalf("Call after exit err = %v, want dsh_exit", err)
		}
	}
}

// An over-long line is a read error, not a silent loop exit:
// pending calls fail with dsh_exit exactly like EOF.
func TestReadLoopOverlongLineFailsPending(t *testing.T) {
	old := maxACPLineBytes
	maxACPLineBytes = 4096
	defer func() { maxACPLineBytes = old }()

	c := New(Options{Provider: "strata", Model: "qwen-test"})
	cmd := &exec.Cmd{}
	c.cmd = cmd
	hanging := make(chan rpcMessage, 1)
	c.pending[9] = hanging
	c.readLoop(strings.NewReader(strings.Repeat("y", 10000)+"\n"), cmd, newRingBuffer(8192))
	select {
	case msg := <-hanging:
		var ae *Error
		if !errors.As(msg.failErr, &ae) || ae.Code != "dsh_exit" ||
			!strings.Contains(msg.failErr.Error(), "exceeds") {
			t.Fatalf("over-long line failErr = %v, want dsh_exit exceeds", msg.failErr)
		}
	default:
		t.Fatal("over-long line did not fail pending call")
	}
	if !c.exited {
		t.Fatal("client not marked exited after over-long line")
	}
}

// Regression (Start race): cmd was set before initialize finished
// and the lock was released while waiting, so a concurrent Start
// returned nil early and its session/new raced initialize. All
// concurrent callers must wait for the one attempt, share its
// result, and spawn exactly one process.
func TestConcurrentStartWaitsForInitializeAndSpawnsOnce(t *testing.T) {
	spawnFile := filepath.Join(t.TempDir(), "spawns")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := New(Options{
		Command: []string{exe},
		Env: []string{"FAKE_ACP=1", "FAKE_ACP_INIT_DELAY_MS=400",
			"FAKE_ACP_SPAWN_FILE=" + spawnFile},
		Provider: "strata", Model: "qwen-test",
	})
	t.Cleanup(func() { c.Close() })

	const callers = 8
	errs := make([]error, callers)
	elapsed := make([]time.Duration, callers)
	var wg sync.WaitGroup
	start := time.Now()
	for i := range callers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = c.Start(context.Background())
			elapsed[i] = time.Since(start)
		}(i)
	}
	wg.Wait()
	for i := range callers {
		if errs[i] != nil {
			t.Fatalf("caller %d Start err = %v", i, errs[i])
		}
		if elapsed[i] < 350*time.Millisecond {
			t.Fatalf("caller %d returned after %v, before initialize finished", i, elapsed[i])
		}
	}
	if !c.Running() {
		t.Fatal("not Running after concurrent Start")
	}
	raw, err := os.ReadFile(spawnFile)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(raw), "spawn"); n != 1 {
		t.Fatalf("spawned %d processes, want exactly 1", n)
	}
	// And the initialized client actually serves a task.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := c.RunTask(ctx, t.TempDir(), "hello"); err != nil {
		t.Fatalf("RunTask after concurrent Start: %v", err)
	}
}

// Concurrent Start on a failing initialize: every waiter gets the
// leader's error (not nil, not a second spawn), and a later Start
// may retry from scratch.
func TestConcurrentStartSharesFailure(t *testing.T) {
	spawnFile := filepath.Join(t.TempDir(), "spawns")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := New(Options{
		Command: []string{exe},
		Env: []string{"FAKE_ACP=1", "FAKE_ACP_INIT_DELAY_MS=200",
			"FAKE_ACP_INIT_FAIL=1", "FAKE_ACP_SPAWN_FILE=" + spawnFile},
		Provider: "strata", Model: "qwen-test",
	})
	t.Cleanup(func() { c.Close() })

	const callers = 4
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = c.Start(context.Background())
		}(i)
	}
	wg.Wait()
	for i := range callers {
		var ae *Error
		if !errors.As(errs[i], &ae) || ae.Code != "rpc_error" {
			t.Fatalf("caller %d err = %v, want shared rpc_error", i, errs[i])
		}
	}
	raw, err := os.ReadFile(spawnFile)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(raw), "spawn"); n != 1 {
		t.Fatalf("spawned %d processes for one failed attempt, want 1", n)
	}
	if c.Running() {
		t.Fatal("Running() true after failed initialize")
	}
}
