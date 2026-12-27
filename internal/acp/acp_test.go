package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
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

func runFakeACP() {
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
			reply(map[string]any{"sessionId": "sess-fake-1"})
		case "session/set_config_option":
			var p struct {
				ConfigID string `json:"configId"`
				Value    string `json:"value"`
			}
			_ = json.Unmarshal(msg.Params, &p)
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
