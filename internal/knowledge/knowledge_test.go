package knowledge

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"strings"
	"testing"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.TempDir(), EmbedConfig{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s
}

func mustImport(t *testing.T, s *Store, title, source, content string) *Doc {
	t.Helper()
	doc, err := s.Import(title, source, "", nil, []byte(content))
	if err != nil {
		t.Fatalf("Import %q: %v", title, err)
	}
	return doc
}

// BM25 with CJK bigrams: the doc that is actually about the query
// must outrank a passing mention and unrelated docs must not hit.
func TestSearchChineseBM25Ranking(t *testing.T) {
	s := openTestStore(t)
	relevant := mustImport(t, s, "模型租约设计", "lease.md",
		"本地模型只有一个，模型租约保证同一时刻只有一个会话调用模型。"+
			"租约带心跳续期，租约过期后其他任务才能拿到模型租约。审批挂起不占租约。")
	passing := mustImport(t, s, "随手记", "notes.txt",
		"今天整理了工作区，顺便提到模型租约这个词一次。"+
			strings.Repeat("其余内容是日常记录，买菜、天气、散步、读书、整理桌面。", 12))
	mustImport(t, s, "菜谱", "cook.txt",
		"红烧肉的做法：五花肉切块焯水，加冰糖炒糖色，小火慢炖四十分钟收汁。")

	hits := s.Search("模型租约", 5)
	if len(hits) < 2 {
		t.Fatalf("want >=2 hits, got %d: %+v", len(hits), hits)
	}
	if hits[0].DocID != relevant.ID {
		t.Errorf("top hit = %q (%s), want relevant doc %q", hits[0].Title, hits[0].DocID, relevant.ID)
	}
	if hits[0].Source != "lease.md" || hits[0].Score <= 0 {
		t.Errorf("hit provenance/score wrong: %+v", hits[0])
	}
	foundPassing := false
	for i, h := range hits {
		if h.DocID == passing.ID {
			foundPassing = true
			if i == 0 {
				t.Errorf("passing mention outranked relevant doc")
			}
		}
		if i > 0 && hits[i-1].Score < h.Score {
			t.Errorf("hits not sorted by score desc: %+v", hits)
		}
		if h.Title == "菜谱" {
			t.Errorf("unrelated doc in hits: %+v", h)
		}
	}
	if !foundPassing {
		t.Errorf("passing-mention doc missing from hits: %+v", hits)
	}
	if got := s.Search("", 5); len(got) != 0 {
		t.Errorf("empty query hits = %v, want none", got)
	}
	if got := s.Search("不存在的词组xyz", 5); len(got) != 0 {
		t.Errorf("no-match query hits = %v, want none", got)
	}
	// top_k is honoured.
	if got := s.Search("模型租约", 1); len(got) != 1 {
		t.Errorf("top_k=1 hits = %d, want 1", len(got))
	}
}

func TestChunkText(t *testing.T) {
	if got := ChunkText("   \n "); got != nil {
		t.Errorf("empty text chunks = %v, want nil", got)
	}
	if got := ChunkText("短文本。"); len(got) != 1 || got[0] != "短文本。" {
		t.Errorf("short text chunks = %v", got)
	}
	para := strings.Repeat("这是一个用于测试分块的句子，包含足够多的汉字。", 20) // 440 runes
	long := strings.Join([]string{para, para, para, para}, "\n\n")
	chunks := ChunkText(long)
	if len(chunks) < 2 {
		t.Fatalf("long text chunks = %d, want >=2", len(chunks))
	}
	for i, c := range chunks {
		if n := len([]rune(c)); n > 800 {
			t.Errorf("chunk %d is %d runes, want <=800", i, n)
		}
		if strings.TrimSpace(c) == "" {
			t.Errorf("chunk %d empty", i)
		}
	}
	// No paragraph breaks at all: still splits.
	flat := ChunkText(strings.Repeat("字", 2000))
	if len(flat) < 3 {
		t.Errorf("flat 2000-rune chunks = %d, want >=3", len(flat))
	}
}

// minimalPDF builds a one-page PDF whose content stream shows text;
// flate=true wraps it in FlateDecode (zlib) like real producers.
func minimalPDF(t *testing.T, text string, flate bool) []byte {
	t.Helper()
	content := fmt.Sprintf("BT /F1 12 Tf 72 720 Td (%s) Tj ET", text)
	stream := []byte(content)
	filter := ""
	if flate {
		var buf bytes.Buffer
		zw := zlib.NewWriter(&buf)
		if _, err := zw.Write(stream); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		stream = buf.Bytes()
		filter = " /Filter /FlateDecode"
	}
	var pdf bytes.Buffer
	pdf.WriteString("%PDF-1.4\n")
	fmt.Fprintf(&pdf, "1 0 obj\n<< /Length %d%s >>\nstream\n", len(stream), filter)
	pdf.Write(stream)
	pdf.WriteString("\nendstream\nendobj\ntrailer\n<< /Root 1 0 R >>\n%%EOF\n")
	return pdf.Bytes()
}

func TestExtractPDFText(t *testing.T) {
	for _, flate := range []bool{false, true} {
		text, kind, err := ExtractText("doc.pdf", minimalPDF(t, "Hello Knowledge Base", flate))
		if err != nil {
			t.Fatalf("flate=%v ExtractText: %v", flate, err)
		}
		if kind != "pdf" {
			t.Errorf("flate=%v kind = %q, want pdf", flate, kind)
		}
		if !strings.Contains(text, "Hello Knowledge Base") {
			t.Errorf("flate=%v text = %q, want shown string", flate, text)
		}
	}
	// Imported PDF is indexed and searchable.
	s := openTestStore(t)
	doc, err := s.Import("手册", "manual.pdf", "", nil,
		minimalPDF(t, "Serial model lease handbook", true))
	if err != nil {
		t.Fatalf("Import pdf: %v", err)
	}
	if doc.Kind != "pdf" || doc.Chunks != 1 {
		t.Errorf("pdf doc = %+v", doc)
	}
	if hits := s.Search("lease handbook", 5); len(hits) != 1 || hits[0].DocID != doc.ID {
		t.Errorf("pdf search hits = %+v", hits)
	}
	// Not a PDF / unsupported type are errors, never faked text.
	if _, _, err := ExtractText("x.pdf", []byte("not a pdf")); err == nil {
		t.Error("non-PDF bytes accepted as pdf")
	}
	if _, _, err := ExtractText("x.docx", []byte("whatever")); err == nil {
		t.Error("unsupported .docx accepted")
	}
}

func TestWikiCRUDAndSearch(t *testing.T) {
	s := openTestStore(t)
	if _, err := s.WikiPut(&WikiEntry{Title: "", Content: "x"}); err == nil {
		t.Error("wiki without title accepted")
	}
	entry, err := s.WikiPut(&WikiEntry{
		Title: "串行租约", Category: "架构", Tags: []string{"模型"},
		Content: "同一时刻只有一个会话调用本地模型，靠租约串行化。",
	})
	if err != nil {
		t.Fatalf("WikiPut: %v", err)
	}
	if entry.ID == "" {
		t.Fatal("wiki id not assigned")
	}
	got, ok := s.WikiGet(entry.ID)
	if !ok || got.Title != "串行租约" {
		t.Fatalf("WikiGet = %+v, %v", got, ok)
	}
	if list := s.WikiList("租约", ""); len(list) != 1 {
		t.Errorf("WikiList query hits = %d, want 1", len(list))
	}
	if list := s.WikiList("", "不存在的分类"); len(list) != 0 {
		t.Errorf("WikiList category filter = %d, want 0", len(list))
	}
	// Wiki content is searchable through the same index.
	if hits := s.Search("租约串行化", 5); len(hits) != 1 || hits[0].DocID != entry.ID {
		t.Fatalf("wiki search hits = %+v", hits)
	}
	// Update in place: old text leaves the index, new text enters.
	entry.Content = "审批挂起时不占模型租约，队列继续往前走。"
	if _, err := s.WikiPut(entry); err != nil {
		t.Fatalf("WikiPut update: %v", err)
	}
	if list := s.WikiList("", ""); len(list) != 1 {
		t.Errorf("after update wiki entries = %d, want 1", len(list))
	}
	if hits := s.Search("审批挂起", 5); len(hits) != 1 {
		t.Errorf("updated wiki search hits = %+v", hits)
	}
	if hits := s.Search("只有一个会话调用", 5); len(hits) != 0 {
		t.Errorf("stale wiki text still searchable: %+v", hits)
	}
	if !s.WikiDelete(entry.ID) {
		t.Fatal("WikiDelete returned false")
	}
	if _, ok := s.WikiGet(entry.ID); ok {
		t.Error("deleted wiki still readable")
	}
	if hits := s.Search("审批挂起", 5); len(hits) != 0 {
		t.Errorf("deleted wiki still searchable: %+v", hits)
	}
	if s.WikiDelete(entry.ID) {
		t.Error("second WikiDelete returned true")
	}
}

func TestCandidatesConfirmReject(t *testing.T) {
	s := openTestStore(t)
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
	if list := s.WikiList("", ""); len(list) != 0 {
		t.Errorf("unconfirmed candidate leaked into wiki: %+v", list)
	}
	if hits := s.Search("确认后才生效", 5); len(hits) != 0 {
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
	if hits := s.Search("确认后才生效", 5); len(hits) != 1 || hits[0].DocID != entry.ID {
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
	if list := s.WikiList("将被拒绝", ""); len(list) != 0 {
		t.Errorf("rejected candidate in wiki: %+v", list)
	}
	if _, err := s.DecideCandidate("cand-missing", true); err == nil {
		t.Error("deciding unknown candidate accepted")
	}
}

func TestDeleteDocAndPersistence(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, EmbedConfig{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	keep := mustImport(t, s, "保留", "keep.txt", "保留文档讲的是知识库检索。")
	drop := mustImport(t, s, "删除", "drop.txt", "删除文档讲的是临时内容。")
	if _, err := s.WikiPut(&WikiEntry{Title: "持久页", Content: "重启后还在。"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Propose(&Candidate{Title: "待确认", Content: "重启后还在队列里。"}); err != nil {
		t.Fatal(err)
	}
	if !s.DeleteDoc(drop.ID) {
		t.Fatal("DeleteDoc returned false")
	}
	if s.DeleteDoc(drop.ID) {
		t.Error("second DeleteDoc returned true")
	}
	if hits := s.Search("临时内容", 5); len(hits) != 0 {
		t.Errorf("deleted doc still searchable: %+v", hits)
	}
	// Reopen: docs/wiki/candidates survive, deleted doc stays gone.
	s2, err := Open(dir, EmbedConfig{})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	docs := s2.Docs()
	foundKeep := false
	for _, d := range docs {
		if d.ID == keep.ID {
			foundKeep = true
		}
		if d.ID == drop.ID {
			t.Error("deleted doc resurrected after reopen")
		}
	}
	if !foundKeep {
		t.Errorf("kept doc missing after reopen: %+v", docs)
	}
	if list := s2.WikiList("持久页", ""); len(list) != 1 {
		t.Errorf("wiki after reopen = %+v", list)
	}
	if got := s2.Candidates(); len(got) != 1 {
		t.Errorf("candidates after reopen = %+v", got)
	}
	if hits := s2.Search("知识库检索", 5); len(hits) == 0 {
		t.Error("search after reopen found nothing")
	}
}
