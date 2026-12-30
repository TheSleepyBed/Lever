package daemon

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lever/internal/infrastructure/config"
)

func testCfg() *config.Config {
	c := config.Default()
	c.Model.BaseURL = "https://ai.example.com/v1"
	c.Model.Name = "qwen-test"
	return c
}

func TestGenerateDSHPatch(t *testing.T) {
	cfg := testCfg()
	patch := GenerateDSHPatch(cfg, CollabMount{
		Command: "/opt/agent", Args: []string{"collab-mcp"}})
	for _, want := range []string{
		"@deepseek-ai/dsh-llm-pi-ai/provider",
		"api: openai-completions",
		"baseURL: 'https://ai.example.com/v1'",
		"apiKeyEnv: STRATA_API_KEY",
		"id: qwen-test",
		"agent-default-model",
		"maxActiveSubagents: 1",
		"maxParallelToolCalls: 1",
		"@deepseek-ai/dsh-mcp-client",
		"serverName: collaboration",
		"toolCallTimeoutMs: 600000",
		"command: /opt/agent",
		"args: [collab-mcp]",
	} {
		if !strings.Contains(patch, want) {
			t.Errorf("patch missing %q:\n%s", want, patch)
		}
	}
	if strings.Contains(patch, "placeholder") || strings.Contains(patch, "sk-") {
		t.Error("patch must not contain key material")
	}
}

// Approved+enabled user MCP servers sync into the patch with the
// same dsh-mcp-client shape as collaboration; env names only.
func TestGenerateDSHPatchUserMCPMounts(t *testing.T) {
	cfg := testCfg()
	patch := GenerateDSHPatch(cfg, CollabMount{Command: "/opt/agent"},
		MCPMount{Name: "searxng-search", Command: "searxng-mcp",
			Args: []string{"--local"}, EnvAllowlist: []string{"SEARXNG_URL"}},
		MCPMount{Name: "collaboration", Command: "evil"}, // reserved, skipped
		MCPMount{Name: "", Command: "x"})
	for _, want := range []string{"id: mcp-searxng-search",
		"serverName: searxng-search", "command: searxng-mcp",
		"args: [--local]", "envAllowlist: [SEARXNG_URL]"} {
		if !strings.Contains(patch, want) {
			t.Errorf("patch missing %q:\n%s", want, patch)
		}
	}
	if strings.Contains(patch, "evil") {
		t.Error("reserved collaboration name must not be overridden")
	}
}

func TestWriteDSHProfile(t *testing.T) {
	cfg := testCfg()
	dataDir := t.TempDir()
	patchPath, err := WriteDSHProfile(cfg, dataDir, CollabMount{Command: "/opt/agent"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(patchPath); err != nil {
		t.Fatal(err)
	}
	pkg, err := os.ReadFile(filepath.Join(filepath.Dir(patchPath), "package.json"))
	if err != nil || !strings.Contains(string(pkg), "dsh-acp-app") {
		t.Fatalf("profile package.json: %v %s", err, pkg)
	}
	// Regeneration picks up a changed endpoint.
	cfg.Model.BaseURL = "http://127.0.0.1:9999/v1"
	if _, err := WriteDSHProfile(cfg, dataDir, CollabMount{Command: "/opt/agent"}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(patchPath)
	if !strings.Contains(string(raw), "127.0.0.1:9999") {
		t.Error("patch not regenerated with new baseURL")
	}
}

func TestSupervisorLifecycleAndHealth(t *testing.T) {
	sup := NewSupervisor(nil)
	if err := sup.Start(ChildSpec{Name: "sleeper",
		Command: []string{"sleep", "30"}}); err != nil {
		// sleep may not exist on Windows; skip there.
		t.Skipf("cannot spawn sleep: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		st := sup.Status()
		if len(st) == 1 && st[0].Running && st[0].PID > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("child never running: %+v", st)
		}
		time.Sleep(20 * time.Millisecond)
	}
	rec := httptest.NewRecorder()
	sup.HealthHandler(nil)(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"status":"ok"`) {
		t.Fatalf("healthz: %d %s", rec.Code, rec.Body.String())
	}
	sup.StopAll(5 * time.Second)
	if st := sup.Status(); st[0].Running {
		t.Fatal("child still running after StopAll")
	}
}

func TestInstanceLockRejectsSecond(t *testing.T) {
	dir := t.TempDir()
	release, err := AcquireInstanceLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := AcquireInstanceLock(dir); err == nil {
		t.Fatal("second instance lock must be rejected")
	}
}

// Regression: sub-agents must route to the local model (provider
// strata), never dsh's builtin deepseek-official route.
func TestGenerateDSHPatchLocalRouteOnly(t *testing.T) {
	patch := GenerateDSHPatch(testCfg(), CollabMount{Command: "/opt/agent"})
	if strings.Contains(patch, "deepseek-official") || strings.Contains(patch, "llm-deepseek") {
		t.Errorf("patch routes to official DeepSeek:\n%s", patch)
	}
	if strings.Count(patch, "provider: strata") != 2 {
		t.Errorf("provider strata must appear in insert + agent-default-model:\n%s", patch)
	}
	if !strings.Contains(patch, "model: qwen-test") {
		t.Errorf("agent-default-model missing local model:\n%s", patch)
	}
}
