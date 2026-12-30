package wiki

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"lever/internal/knowledge/retrieval"
)

// openTestStores wires wiki over a real retrieval index in one
// shared dir, exactly as compose does.
func openTestStores(t *testing.T) (*Store, *retrieval.Store) {
	t.Helper()
	dir := t.TempDir()
	r, err := retrieval.Open(dir, retrieval.EmbedConfig{})
	if err != nil {
		t.Fatalf("retrieval.Open: %v", err)
	}
	s, err := Open(dir, r)
	if err != nil {
		t.Fatalf("wiki.Open: %v", err)
	}
	return s, r
}

func TestWikiCRUDAndSearch(t *testing.T) {
	s, r := openTestStores(t)
	if _, err := s.Put(&Entry{Title: "", Content: "x"}); err == nil {
		t.Error("wiki without title accepted")
	}
	entry, err := s.Put(&Entry{
		Title: "串行租约", Category: "架构", Tags: []string{"模型"},
		Content: "同一时刻只有一个会话调用本地模型，靠租约串行化。",
	})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if entry.ID == "" {
		t.Fatal("wiki id not assigned")
	}
	got, ok := s.Get(entry.ID)
	if !ok || got.Title != "串行租约" {
		t.Fatalf("Get = %+v, %v", got, ok)
	}
	if list := s.List("租约", ""); len(list) != 1 {
		t.Errorf("List query hits = %d, want 1", len(list))
	}
	if list := s.List("", "不存在的分类"); len(list) != 0 {
		t.Errorf("List category filter = %d, want 0", len(list))
	}
	// Wiki content is searchable through the same index.
	if hits := r.Search("租约串行化", 5); len(hits) != 1 || hits[0].DocID != entry.ID {
		t.Fatalf("wiki search hits = %+v", hits)
	}
	// Update in place: old text leaves the index, new text enters.
	entry.Content = "审批挂起时不占模型租约，队列继续往前走。"
	if _, err := s.Put(entry); err != nil {
		t.Fatalf("Put update: %v", err)
	}
	if list := s.List("", ""); len(list) != 1 {
		t.Errorf("after update wiki entries = %d, want 1", len(list))
	}
	if hits := r.Search("审批挂起", 5); len(hits) != 1 {
		t.Errorf("updated wiki search hits = %+v", hits)
	}
	if hits := r.Search("只有一个会话调用", 5); len(hits) != 0 {
		t.Errorf("stale wiki text still searchable: %+v", hits)
	}
	if !s.Delete(entry.ID) {
		t.Fatal("Delete returned false")
	}
	if _, ok := s.Get(entry.ID); ok {
		t.Error("deleted wiki still readable")
	}
	if hits := r.Search("审批挂起", 5); len(hits) != 0 {
		t.Errorf("deleted wiki still searchable: %+v", hits)
	}
	if s.Delete(entry.ID) {
		t.Error("second Delete returned true")
	}
}

func TestCandidatesConfirmReject(t *testing.T) {
	s, r := openTestStores(t)
	if _, err := s.Propose(&Candidate{Title: "只有标题"}); err == nil {
		t.Error("candidate without content accepted")
	}
	c1, err := s.Propose(&Candidate{
		Title: "模型写的新页", Category: "笔记", Tags: []string{"模型"},
		Content: "这是模型提议写入 Wiki 的内容，确认后才生效。", Source: "task-1",
	})
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}
	c2, err := s.Propose(&Candidate{
		Title: "将被拒绝的页", Content: "这条不该进 Wiki。", Source: "task-2",
	})
	if err != nil {
		t.Fatalf("Propose 2: %v", err)
	}
	if got := s.Candidates(); len(got) != 2 {
		t.Fatalf("candidates = %d, want 2", len(got))
	}
	// Unconfirmed candidates are not Wiki entries and not indexed.
	if list := s.List("", ""); len(list) != 0 {
		t.Errorf("unconfirmed candidate leaked into wiki: %+v", list)
	}
	if hits := r.Search("确认后才生效", 5); len(hits) != 0 {
		t.Errorf("unconfirmed candidate searchable: %+v", hits)
	}
	// Confirm: becomes a Wiki entry, leaves the queue, searchable.
	entry, err := s.DecideCandidate(c1.ID, true)
	if err != nil {
		t.Fatalf("DecideCandidate confirm: %v", err)
	}
	if entry == nil || entry.Title != "模型写的新页" {
		t.Fatalf("confirmed entry = %+v", entry)
	}
	if got := s.Candidates(); len(got) != 1 || got[0].ID != c2.ID {
		t.Errorf("candidates after confirm = %+v", got)
	}
	if hits := r.Search("确认后才生效", 5); len(hits) != 1 || hits[0].DocID != entry.ID {
		t.Errorf("confirmed candidate search hits = %+v", hits)
	}
	// Reject: no entry, leaves the queue.
	entry, err = s.DecideCandidate(c2.ID, false)
	if err != nil {
		t.Fatalf("DecideCandidate reject: %v", err)
	}
	if entry != nil {
		t.Errorf("reject returned entry %+v", entry)
	}
	if got := s.Candidates(); len(got) != 0 {
		t.Errorf("candidates after reject = %+v", got)
	}
	if list := s.List("将被拒绝", ""); len(list) != 0 {
		t.Errorf("rejected candidate in wiki: %+v", list)
	}
	if _, err := s.DecideCandidate("cand-missing", true); err == nil {
		t.Error("deciding unknown candidate accepted")
	}
}

// Wiki entries + candidate queue survive reopen over the same
// shared dir (retrieval index reopened alongside).
func TestWikiAndCandidatesPersistence(t *testing.T) {
	dir := t.TempDir()
	r, err := retrieval.Open(dir, retrieval.EmbedConfig{})
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir, r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(&Entry{Title: "持久页", Content: "重启后还在。"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Propose(&Candidate{Title: "待确认", Content: "重启后还在队列里。"}); err != nil {
		t.Fatal(err)
	}
	r2, err := retrieval.Open(dir, retrieval.EmbedConfig{})
	if err != nil {
		t.Fatalf("retrieval reopen: %v", err)
	}
	s2, err := Open(dir, r2)
	if err != nil {
		t.Fatalf("wiki reopen: %v", err)
	}
	if list := s2.List("持久页", ""); len(list) != 1 {
		t.Errorf("wiki after reopen = %+v", list)
	}
	if got := s2.Candidates(); len(got) != 1 {
		t.Errorf("candidates after reopen = %+v", got)
	}
	if hits := r2.Search("重启后还在", 5); len(hits) == 0 {
		t.Error("wiki search after reopen found nothing")
	}
}

func TestOpenCorruptCandidatesPreservedAndErrors(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "candidates.json"), []byte(`[{"id":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, nil); err == nil {
		t.Fatal("Open accepted corrupt candidates.json")
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "candidates.json.corrupt-") {
			return
		}
	}
	t.Fatalf("no candidates .corrupt file, dir=%v", entries)
}
