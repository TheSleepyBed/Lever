package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// TestHelperProcess is the fake MCP server, re-executed from the test
// binary. It speaks newline JSON-RPC: initialize, tools/list,
// tools/call (echo; crash-once via marker file; sleep via arg).
func TestHelperProcess(t *testing.T) {
	if os.Getenv("PA_MCP_HELPER") != "1" {
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	enc := json.NewEncoder(os.Stdout)
	for scanner.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
			continue
		}
		if len(req.ID) == 0 {
			continue // notification
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}}
		case "tools/list":
			result = map[string]any{"tools": []map[string]any{
				{"name": "echo", "description": "echo back (untrusted text)",
					"inputSchema": map[string]any{"type": "object"}},
			}}
		case "tools/call":
			args := req.Params.Arguments
			if marker, ok := args["crash_marker"].(string); ok && marker != "" {
				if _, err := os.Stat(marker); os.IsNotExist(err) {
					_ = os.WriteFile(marker, []byte("crashed"), 0o644)
					os.Exit(1) // crash: manager must restart and retry
				}
			}
			if ms, ok := args["sleep_ms"].(float64); ok && ms > 0 {
				time.Sleep(time.Duration(ms) * time.Millisecond)
			}
			result = map[string]any{
				"content": []map[string]any{{"type": "text", "text": fmt.Sprint(args["text"])}},
				"isError": false,
			}
		default:
			result = map[string]any{}
		}
		_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(req.ID), "result": result})
	}
	os.Exit(0)
}

func helperConfig(name string) ServerConfig {
	return ServerConfig{
		Name:         name,
		Command:      os.Args[0],
		Args:         []string{"-test.run=TestHelperProcess"},
		EnvAllowlist: []string{"PA_MCP_HELPER"},
		TimeoutMs:    5000,
	}
}

func TestMCPApprovalGateAndCall(t *testing.T) {
	t.Setenv("PA_MCP_HELPER", "1")
	m := NewManager(nil)
	defer m.Close()
	if _, err := m.Register(helperConfig("probe")); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// Unapproved: refuse to start.
	if _, err := m.CallTool(ctx, "probe", "echo", map[string]any{"text": "hi"}); err == nil {
		t.Fatal("unapproved MCP server was started")
	}
	if _, err := m.Approve("probe"); err != nil {
		t.Fatal(err)
	}
	tools, err := m.Tools(ctx, "probe")
	if err != nil || len(tools) != 1 || tools[0].Name != "echo" || !tools[0].Untrusted {
		t.Fatalf("tools=%+v err=%v", tools, err)
	}
	res, err := m.CallTool(ctx, "probe", "echo", map[string]any{"text": "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Untrusted || !strings.Contains(string(res.Content), "hello") {
		t.Fatalf("result=%s untrusted=%v", res.Content, res.Untrusted)
	}
	// Config change after approval forces re-review and stops server.
	cfg := helperConfig("probe")
	cfg.TimeoutMs = 9000
	srv, err := m.Update(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if srv.Status != StatusNeedsReview {
		t.Fatalf("status=%s want needs_review", srv.Status)
	}
	if _, err := m.CallTool(ctx, "probe", "echo", nil); err == nil {
		t.Fatal("needs_review server was started")
	}
}

func TestMCPCrashRestart(t *testing.T) {
	t.Setenv("PA_MCP_HELPER", "1")
	m := NewManager(nil)
	defer m.Close()
	if _, err := m.Register(helperConfig("crasher")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Approve("crasher"); err != nil {
		t.Fatal(err)
	}
	marker := t.TempDir() + "/crashed.marker"
	// R04-04: the call was sent and the server crashed without
	// answering — the tool may have executed, so it must NOT be
	// auto-resent; outcome_unknown is returned instead.
	_, err := m.CallTool(context.Background(), "crasher", "echo",
		map[string]any{"text": "after-crash", "crash_marker": marker})
	if !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("crash during tools/call: err=%v, want outcome_unknown (no auto-resend)", err)
	}
	// A human/upstream decision to call again works on the
	// restarted process.
	res, err := m.CallTool(context.Background(), "crasher", "echo",
		map[string]any{"text": "after-crash", "crash_marker": marker})
	if err != nil {
		t.Fatalf("manual retry after crash failed: %v", err)
	}
	if !strings.Contains(string(res.Content), "after-crash") {
		t.Fatalf("res=%+v content=%s", res, res.Content)
	}
	srv, _, _ := m.store.Get("crasher")
	if srv.Restarts < 1 {
		t.Fatalf("restarts=%d", srv.Restarts)
	}
}

func TestMCPTimeoutStructuredError(t *testing.T) {
	t.Setenv("PA_MCP_HELPER", "1")
	m := NewManager(nil)
	defer m.Close()
	cfg := helperConfig("slow")
	cfg.TimeoutMs = 300
	if _, err := m.Register(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Approve("slow"); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := m.CallTool(context.Background(), "slow", "echo",
		map[string]any{"text": "x", "sleep_ms": 5000})
	if err == nil {
		t.Fatal("slow call must time out")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("error should be structured timeout: %v", err)
	}
	if time.Since(start) > 4*time.Second {
		t.Fatalf("timeout took too long: %s", time.Since(start))
	}
}

func TestMCPValidation(t *testing.T) {
	m := NewManager(nil)
	bad := []ServerConfig{
		{Name: "Bad Name", Command: "x"},
		{Name: "ok", Command: ""},
		{Name: "ok", Command: "echo hi; rm -rf /"},
		{Name: "ok", Command: "x", TimeoutMs: -1},
	}
	for i, cfg := range bad {
		if _, err := m.Register(cfg); err == nil {
			t.Errorf("case %d accepted: %+v", i, cfg)
		}
	}
}
