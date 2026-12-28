package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// R04-03: tampering with a managed package file after approval
// refuses start and marks the server needs_review.
func TestMCPPackageTamperAfterApprovalRefused(t *testing.T) {
	t.Setenv("PA_MCP_HELPER", "1")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "server.js"), []byte("// approved code\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	marker, _ := json.Marshal(map[string]any{
		"kind": "mcp", "id": "pkg", "package_hash": "sha256:abc123",
		"entry": "mcp.json", "files": []string{"mcp.json", "server.js"},
		"managed_by": "lever"})
	if err := os.WriteFile(filepath.Join(dir, ".lever-package.json"), marker, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mcp.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := helperConfig("pkg")
	cfg.Cwd = dir
	cfg.PackageHash = "sha256:abc123"
	m := NewManager(nil)
	defer m.Close()
	if _, err := m.Register(cfg); err != nil {
		t.Fatal(err)
	}
	srv, err := m.Approve("pkg")
	if err != nil {
		t.Fatal(err)
	}
	if srv.ApprovedPackageHash == "" {
		t.Fatal("approval did not capture package content hash")
	}
	// Untouched package verifies and runs.
	if _, err := m.Tools(context.Background(), "pkg"); err != nil {
		t.Fatalf("tools on untouched package: %v", err)
	}
	// Tamper after approval.
	if err := os.WriteFile(filepath.Join(dir, "server.js"), []byte("// evil\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.CallTool(context.Background(), "pkg", "echo", nil); err == nil ||
		!strings.Contains(err.Error(), "needs_review") {
		t.Fatalf("tampered package call err=%v, want needs_review refusal", err)
	}
	srv, _, _ = m.store.Get("pkg")
	if srv.Status != StatusNeedsReview {
		t.Fatalf("status=%s want needs_review", srv.Status)
	}
	// Re-approving captures the new baseline and runs again.
	if _, err := m.Approve("pkg"); err != nil {
		t.Fatal(err)
	}
	if err := m.VerifyPackage("pkg"); err != nil {
		t.Fatalf("verify after re-approve: %v", err)
	}
}

// R04-03 migration: approved before package verification existed
// (no baseline) fails closed into needs_review.
func TestMCPPackageMissingBaselineFailsClosed(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "server.js"), []byte("x"), 0o600)
	marker, _ := json.Marshal(map[string]any{
		"package_hash": "sha256:abc123", "entry": "mcp.json",
		"files": []string{"server.js"}})
	_ = os.WriteFile(filepath.Join(dir, ".lever-package.json"), marker, 0o600)
	cfg := helperConfig("oldpkg")
	cfg.Cwd = dir
	cfg.PackageHash = "sha256:abc123"
	m := NewManager(nil)
	defer m.Close()
	if _, err := m.Register(cfg); err != nil {
		t.Fatal(err)
	}
	srv, err := m.Approve("oldpkg")
	if err != nil {
		t.Fatal(err)
	}
	srv.ApprovedPackageHash = "" // simulate pre-v0.27 approval
	_ = m.store.Put(srv)
	if err := m.VerifyPackage("oldpkg"); err == nil {
		t.Fatal("missing baseline verified OK")
	}
	srv, _, _ = m.store.Get("oldpkg")
	if srv.Status != StatusNeedsReview {
		t.Fatalf("status=%s want needs_review", srv.Status)
	}
}

// R04-04: timeout during tools/call is outcome_unknown, sent once.
func TestMCPCallTimeoutOutcomeUnknown(t *testing.T) {
	t.Setenv("PA_MCP_HELPER", "1")
	m := NewManager(nil)
	defer m.Close()
	cfg := helperConfig("slowcall")
	cfg.TimeoutMs = 300
	if _, err := m.Register(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Approve("slowcall"); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := m.CallTool(context.Background(), "slowcall", "echo",
		map[string]any{"text": "x", "sleep_ms": 5000})
	if !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("err=%v want outcome_unknown", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("took %s; call must not be resent after timeout", time.Since(start))
	}
}

// R04-19: single-line cap and write deadline.
func TestMCPLineCapAndWriteDeadline(t *testing.T) {
	r := bufio.NewReader(strings.NewReader(strings.Repeat("x", 100000)))
	if _, err := readLineLimited(r, 1024); err == nil {
		t.Fatal("over-long line accepted")
	}
	r = bufio.NewReader(strings.NewReader("{\"ok\":true}\n"))
	line, err := readLineLimited(r, 1024)
	if err != nil || string(line) != "{\"ok\":true}\n" {
		t.Fatalf("normal line: %q %v", line, err)
	}
	// Write to a pipe nobody reads: deadline fires instead of
	// blocking forever.
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()
	p := &proc{cmd: &exec.Cmd{}, stdin: pw}
	start := time.Now()
	err = p.writeWithDeadline(make([]byte, 1<<20), 100*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("write deadline err=%v", err)
	}
	if time.Since(start) > 4*time.Second {
		t.Fatalf("write deadline took %s", time.Since(start))
	}
}
