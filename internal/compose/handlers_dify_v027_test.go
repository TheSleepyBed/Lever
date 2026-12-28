package compose

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"lever/internal/workflow"
)

// R04-06: code-node timeout kills the whole process tree. The
// script spawns a grandchild that would write a marker after 2s;
// after the 500ms timeout the handler must return promptly and
// the grandchild must be dead (no marker).
func TestCodeTimeoutKillsProcessTree(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		if _, err := exec.LookPath("python"); err != nil {
			t.Skip("no python interpreter")
		}
	}
	h := &handlers{app: &App{}}
	marker := filepath.Join(t.TempDir(), "grandchild-alive")
	code := "import subprocess,sys,json,time\n" +
		"data=json.load(sys.stdin)\n" +
		"subprocess.Popen([sys.executable,'-c',\"import time;time.sleep(2);open(\"+repr(data['marker'])+\",'w').write('alive')\"])\n" +
		"print('started',flush=True)\n" +
		"time.sleep(30)\n"
	node := difyNode("code-tree", workflow.NodeCode, "python",
		map[string]any{"code": code, "approved": true, "timeout_ms": 500}, nil)
	start := time.Now()
	env, err := h.code(context.Background(), node, map[string]any{"marker": marker})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if env.Status != "failed" || env.Data["timed_out"] != true {
		t.Fatalf("env=%+v data=%v want code timeout", env, env.Data)
	}
	if elapsed > 8*time.Second {
		t.Fatalf("handler took %s; timeout not enforced on the tree", elapsed)
	}
	// Grandchild would write at ~2s if it survived.
	time.Sleep(2500 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("grandchild survived code-node timeout (orphan process)")
	}
}

// stdin JSON, separate stdout/stderr and exit code survive the
// RunLimited wrapper for JavaScript too.
func TestCodeJavaScriptStdinStdoutStderr(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("no node interpreter")
	}
	h := &handlers{app: &App{}}
	code := "let s='';process.stdin.on('data',d=>s+=d);" +
		"process.stdin.on('end',()=>{const d=JSON.parse(s);" +
		"console.log('out'+(d.x+1));console.error('err-line');});"
	node := difyNode("code-js", workflow.NodeCode, "javascript",
		map[string]any{"code": code, "approved": true}, nil)
	env, err := h.code(context.Background(), node, map[string]any{"x": float64(41)})
	if err != nil || env.Status != "ok" || env.Data["output"] != "out42" {
		t.Fatalf("env=%+v err=%v", env, err)
	}
	if stderr, _ := env.Data["stderr"].(string); stderr != "err-line\n" {
		t.Fatalf("stderr=%q want separate err-line", stderr)
	}
}
