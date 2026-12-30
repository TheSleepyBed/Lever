package memory_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"lever/internal/knowledge/memory"
)

func openStore(t *testing.T) *memory.Store {
	t.Helper()
	s, err := memory.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestLayoutWriteHistoryRollback(t *testing.T) {
	s := openStore(t)
	for _, rel := range []string{"profile.md", "preferences.md", "corrections.md"} {
		if _, err := s.Read(rel); err != nil {
			t.Fatalf("layout missing %s: %v", rel, err)
		}
	}
	if _, err := s.Write("projects/demo.md", "# demo\n\n- uses Go\n", "user"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Write("projects/demo.md", "# demo\n\n- uses Rust\n", "user"); err != nil {
		t.Fatal(err)
	}
	hist, err := s.History("projects/demo.md")
	if err != nil || len(hist) != 1 {
		t.Fatalf("history=%v err=%v", hist, err)
	}
	if err := s.Rollback("projects/demo.md", hist[0].ID, "test"); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Read("projects/demo.md")
	if !strings.Contains(got, "uses Go") {
		t.Fatalf("rollback failed: %q", got)
	}
	entries, err := s.List()
	if err != nil || len(entries) != 4 {
		t.Fatalf("index entries=%d err=%v", len(entries), err)
	}
	hits, err := s.Search("uses Go", 5)
	if err != nil || len(hits) != 1 {
		t.Fatalf("search hits=%v err=%v", hits, err)
	}
}

func TestPathTraversalRejected(t *testing.T) {
	s := openStore(t)
	for _, bad := range []string{"../etc.md", "profile.txt", "/abs.md",
		"projects/../profile.md", "projects/Bad Slug.md", "secrets.md",
		`projects\demo.md`, ""} {
		if _, err := s.Write(bad, "x", "test"); !errors.Is(err, memory.ErrInvalidPath) {
			t.Errorf("Write(%q) err=%v, want ErrInvalidPath", bad, err)
		}
		if _, err := s.Read(bad); err == nil {
			t.Errorf("Read(%q) unexpectedly ok", bad)
		}
	}
	if err := s.Rollback("profile.md", "../../etc", "x"); err == nil {
		t.Error("rollback traversal accepted")
	}
}

func TestReindexPicksUpHandEdit(t *testing.T) {
	dir := t.TempDir()
	s, err := memory.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Simulate a human editing the Markdown directly.
	if err := os.WriteFile(filepath.Join(dir, "workflows", "nightly.md"),
		[]byte("# nightly\n\n- backup first\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Reindex(); err != nil {
		t.Fatal(err)
	}
	hits, _ := s.Search("backup first", 5)
	if len(hits) != 1 || hits[0].Category != "workflows" {
		t.Fatalf("reindex search=%v", hits)
	}
}

func TestCandidatePipelineConflictAndConfirm(t *testing.T) {
	s := openStore(t)
	if err := s.Append("preferences.md", "- 编辑器：VSCode", "user"); err != nil {
		t.Fatal(err)
	}
	cands, err := s.Extract("记住 编辑器：Neovim。临时偏好：这次用浅色主题。编辑器：VSCode", "chat-1")
	if err != nil {
		t.Fatal(err)
	}
	var conflict, temporary, duplicate *memory.Candidate
	for i := range cands {
		switch {
		case cands[i].Status == memory.CandidateConflict:
			conflict = &cands[i]
		case cands[i].Temporary:
			temporary = &cands[i]
		case cands[i].Status == memory.CandidateDuplicate:
			duplicate = &cands[i]
		}
	}
	if conflict == nil || !conflict.Priority {
		t.Fatalf("expected priority conflict candidate, got %+v", cands)
	}
	if temporary == nil {
		t.Fatalf("temporary candidate not flagged: %+v", cands)
	}
	if duplicate == nil {
		t.Fatalf("duplicate not detected: %+v", cands)
	}
	// Conflict must not silently overwrite.
	if err := s.Confirm(conflict.ID, false); !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("confirm conflict err=%v", err)
	}
	got, _ := s.Read("preferences.md")
	if strings.Contains(got, "Neovim") {
		t.Fatal("conflict was silently written")
	}
	if err := s.Confirm(conflict.ID, true); err != nil {
		t.Fatal(err)
	}
	got, _ = s.Read("preferences.md")
	if !strings.Contains(got, "Neovim") || !strings.Contains(got, "source=chat-1") {
		t.Fatalf("confirmed candidate missing/source missing: %q", got)
	}
	// Reject drops without writing.
	if err := s.Reject(temporary.ID); err != nil {
		t.Fatal(err)
	}
	queue, _ := s.Candidates()
	if len(queue) != 0 {
		t.Fatalf("queue not drained: %+v", queue)
	}
	if err := s.Confirm("cand-nope", true); !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("confirm unknown err=%v", err)
	}
}

func TestCorrectionCarriesSource(t *testing.T) {
	s := openStore(t)
	if err := s.AppendCorrection("端口是 8080", "端口是 8787", "user-chat"); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Read("corrections.md")
	for _, want := range []string{"source=user-chat", "was: 端口是 8080", "now: 端口是 8787"} {
		if !strings.Contains(got, want) {
			t.Fatalf("corrections missing %q: %q", want, got)
		}
	}
	if err := s.AppendCorrection("x", "", "src"); err == nil {
		t.Error("empty correction accepted")
	}
	if err := s.AppendCorrection("x", "y", ""); err == nil {
		t.Error("sourceless correction accepted")
	}
}

func TestInjectBudgetAndRelevance(t *testing.T) {
	s := openStore(t)
	_ = s.Append("corrections.md", "- 模型端口是 8787 不是 8080", "user")
	_ = s.Append("preferences.md", "- 喜欢深色主题和紧凑布局", "user")
	_, _ = s.Write("projects/big.md", "# big\n\n- "+strings.Repeat("无关内容填充 ", 200)+"\n", "user")
	frags, used, err := s.Inject("模型端口配置", 60)
	if err != nil {
		t.Fatal(err)
	}
	if used > 60 {
		t.Fatalf("budget exceeded: %d", used)
	}
	if len(frags) == 0 || frags[0].Category != "corrections" {
		t.Fatalf("correction should rank first: %+v", frags)
	}
	if out := memory.RenderInjection(frags); !strings.Contains(out, "corrections.md") {
		t.Fatalf("render missing provenance: %q", out)
	}
	none, used, _ := s.Inject("anything", 0)
	if none != nil || used != 0 {
		t.Fatal("zero budget must inject nothing")
	}
	if memory.EstimateTokens("模型端口") < 4 {
		t.Fatal("CJK token estimate too low")
	}
}

// Regression: a heading line directly above bullets (no blank line)
// must not discard the whole block.
func TestInjectHeadingAboveBullets(t *testing.T) {
	s := openStore(t)
	_, _ = s.Write("corrections.md",
		"# 当天踩坑\n- PowerShell 脚本必须纯 ASCII\n- 长生成要用流式\n", "user")
	frags, _, err := s.Inject("今天 踩坑", 1200)
	if err != nil {
		t.Fatal(err)
	}
	if len(frags) != 2 {
		t.Fatalf("want 2 fragments under heading, got %+v", frags)
	}
}
