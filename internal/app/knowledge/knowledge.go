// Package knowledge is the application layer for Memory &
// Knowledge (ADR-0009): memory files + candidate queue, the
// BM25/embedding document index, and Wiki entries/candidates —
// three domain services, one use-case surface. The api handlers
// decode bodies and write responses; validation, DTO shaping and
// the candidate/preference rules live here. A nil domain service
// (open failed at startup / partial assembly) is reported via
// the Has* checks, in the same order the handlers always did.
package knowledge

import (
	"bytes"
	"encoding/base64"
	"strconv"
	"strings"

	"lever/internal/infrastructure/errcode"
	"lever/internal/knowledge/memory"
	"lever/internal/knowledge/retrieval"
	"lever/internal/knowledge/wiki"
)

// Service is the memory/knowledge/wiki use-case set. Any field
// may be nil in partial assemblies.
type Service struct {
	Memory    memory.Service
	Retrieval retrieval.Service
	Wiki      wiki.Service
}

// Error carries the exact HTTP status, error code and message
// the handlers always returned.
type Error struct {
	Status int
	Code   string
	Msg    string
}

func (e *Error) Error() string { return e.Msg }

func (s *Service) HasMemory() bool    { return s.Memory != nil }
func (s *Service) HasRetrieval() bool { return s.Retrieval != nil }
func (s *Service) HasWiki() bool      { return s.Wiki != nil }

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func normTags(tags []string) []string {
	if tags == nil {
		return []string{}
	}
	return tags
}

// ---------- memory ----------

// ListMemory is the memory page payload: search or list, each
// entry with its content, plus the candidate queue.
func (s *Service) ListMemory(q string) (map[string]any, *Error) {
	var entries []memory.IndexEntry
	var err error
	if q != "" {
		entries, err = s.Memory.Search(q, 50)
	} else {
		entries, err = s.Memory.List()
	}
	if err != nil {
		return nil, &Error{500, errcode.MemoryFailed, err.Error()}
	}
	items := make([]any, 0, len(entries))
	for _, e := range entries {
		content, _ := s.Memory.Read(e.Path)
		items = append(items, map[string]any{
			"id": e.Path, "key": firstNonEmpty(e.Title, e.Path),
			"value": truncateRunes(content, 500), "content": content,
			"path": e.Path, "category": e.Category, "source": e.Category,
			"updated": e.UpdatedAt.Format("2006-01-02 15:04"), "size": e.Size,
			"sha256": e.SHA256,
		})
	}
	cands, _ := s.Memory.Candidates()
	if cands == nil {
		cands = []memory.Candidate{}
	}
	return map[string]any{
		"memory": items, "items": items, "entries": entries, "candidates": cands,
	}, nil
}

// CreateMemoryRequest is the POST /api/memory body.
type CreateMemoryRequest struct {
	Key      string `json:"key"`
	Value    string `json:"value"`
	Path     string `json:"path"`
	Content  string `json:"content"`
	Category string `json:"category"`
	Source   string `json:"source"`
}

// CreateMemory writes one memory file, or appends a human-entered
// key/value to preferences.md (versioned, reversible) rather
// than the candidate queue.
func (s *Service) CreateMemory(body CreateMemoryRequest) (map[string]any, *Error) {
	source := firstNonEmpty(body.Source, "ui")
	if body.Path != "" {
		content := firstNonEmpty(body.Content, body.Value)
		ver, err := s.Memory.Write(body.Path, content, source)
		if err != nil {
			return nil, &Error{400, errcode.MemoryFailed, err.Error()}
		}
		return map[string]any{"ok": true, "path": body.Path, "version": ver}, nil
	}
	if strings.TrimSpace(body.Key) == "" || strings.TrimSpace(body.Value) == "" {
		return nil, &Error{400, errcode.BadRequest, "key/value 或 path/content 必填"}
	}
	entry := "## " + strings.TrimSpace(body.Key) + "\n\n" + strings.TrimSpace(body.Value)
	if err := s.Memory.Append("preferences.md", entry, source); err != nil {
		return nil, &Error{500, errcode.MemoryFailed, err.Error()}
	}
	return map[string]any{"ok": true, "path": "preferences.md"}, nil
}

// ReadMemory returns one file plus its version history.
func (s *Service) ReadMemory(path string) (map[string]any, *Error) {
	content, err := s.Memory.Read(path)
	if err != nil {
		return nil, &Error{404, errcode.NotFound, err.Error()}
	}
	history, _ := s.Memory.History(path)
	return map[string]any{
		"path": path, "content": content, "history": history,
	}, nil
}

// WriteMemoryRequest is the PUT /api/memory/{path} body.
type WriteMemoryRequest struct {
	Content string `json:"content"`
	Value   string `json:"value"`
	Source  string `json:"source"`
}

// WriteMemory overwrites one memory file.
func (s *Service) WriteMemory(path string, body WriteMemoryRequest) (map[string]any, *Error) {
	ver, err := s.Memory.Write(path,
		firstNonEmpty(body.Content, body.Value), firstNonEmpty(body.Source, "ui"))
	if err != nil {
		return nil, &Error{400, errcode.MemoryFailed, err.Error()}
	}
	return map[string]any{"ok": true, "version": ver}, nil
}

// DeleteMemory removes one memory file (path validated first).
func (s *Service) DeleteMemory(path string) (map[string]any, *Error) {
	if _, err := memory.ValidatePath(path); err != nil {
		return nil, &Error{400, errcode.BadPath, err.Error()}
	}
	if err := s.Memory.Delete(path); err != nil {
		return nil, &Error{500, errcode.MemoryFailed, err.Error()}
	}
	return map[string]any{"ok": true, "deleted": path}, nil
}

// MemoryCandidates lists the candidate queue.
func (s *Service) MemoryCandidates() (map[string]any, *Error) {
	cands, err := s.Memory.Candidates()
	if err != nil {
		return nil, &Error{500, errcode.MemoryFailed, err.Error()}
	}
	if cands == nil {
		cands = []memory.Candidate{}
	}
	return map[string]any{"candidates": cands}, nil
}

// DecideMemoryCandidate confirms or rejects one candidate.
func (s *Service) DecideMemoryCandidate(id string, confirm, force bool) *Error {
	var err error
	if confirm {
		err = s.Memory.Confirm(id, force)
	} else {
		err = s.Memory.Reject(id)
	}
	if err != nil {
		return &Error{400, errcode.MemoryFailed, err.Error()}
	}
	return nil
}

// ---------- knowledge documents ----------

// MaxImportBytes caps one imported document (decoded).
const MaxImportBytes = 10 << 20

// ListKnowledge is docs + pending wiki candidates + wiki entries.
func (s *Service) ListKnowledge() map[string]any {
	docs := s.Retrieval.Docs()
	return map[string]any{
		"docs": docs, "documents": docs,
		"candidates": s.Wiki.Candidates(),
		"wiki":       s.Wiki.List("", ""),
	}
}

// ImportRequest is the POST /api/knowledge/import body: content
// for pasted txt/md, or content_base64 for file bytes (required
// for PDF).
type ImportRequest struct {
	Title         string   `json:"title"`
	Source        string   `json:"source"`
	Category      string   `json:"category"`
	Tags          []string `json:"tags"`
	Content       string   `json:"content"`
	ContentBase64 string   `json:"content_base64"`
}

// ImportKnowledge decodes and imports one document (10MB cap).
func (s *Service) ImportKnowledge(req ImportRequest) (map[string]any, *Error) {
	if req.Content != "" && req.ContentBase64 != "" {
		return nil, &Error{400, errcode.BadRequest,
			"content 与 content_base64 只能传一个"}
	}
	var data []byte
	switch {
	case req.ContentBase64 != "":
		raw := strings.TrimSpace(req.ContentBase64)
		// Tolerate a FileReader data URL: data:...;base64,XXXX
		if strings.HasPrefix(raw, "data:") {
			if i := strings.Index(raw, ","); i >= 0 {
				raw = raw[i+1:]
			}
		}
		decoded, err := base64.StdEncoding.DecodeString(raw)
		if err != nil {
			decoded, err = base64.RawStdEncoding.DecodeString(raw)
		}
		if err != nil {
			return nil, &Error{400, errcode.BadBase64,
				"content_base64 不是合法的 base64"}
		}
		data = decoded
	case req.Content != "":
		data = []byte(req.Content)
	default:
		return nil, &Error{400, errcode.BadRequest,
			"content 或 content_base64 必填"}
	}
	if len(data) > MaxImportBytes {
		return nil, &Error{413, errcode.TooLarge, "导入内容超过 10MB 上限"}
	}
	// The store picks the extractor from the source extension; fill
	// it in when the caller only gave a title or raw PDF bytes.
	source := strings.TrimSpace(req.Source)
	if source == "" {
		switch {
		case bytes.HasPrefix(data, []byte("%PDF")):
			source = "import.pdf"
		case strings.TrimSpace(req.Title) != "":
			source = strings.TrimSpace(req.Title)
		default:
			source = "import.txt"
		}
	}
	doc, err := s.Retrieval.Import(strings.TrimSpace(req.Title), source,
		strings.TrimSpace(req.Category), normTags(req.Tags), data)
	if err != nil {
		return nil, &Error{400, errcode.ImportFailed, err.Error()}
	}
	return map[string]any{"ok": true, "doc": doc, "id": doc.ID}, nil
}

// DeleteKnowledgeDoc removes one document.
func (s *Service) DeleteKnowledgeDoc(id string) (map[string]any, *Error) {
	if !s.Retrieval.DeleteDoc(id) {
		return nil, &Error{404, errcode.NotFound, "文档不存在"}
	}
	return map[string]any{"ok": true, "deleted": id}, nil
}

// SearchKnowledge parses top_k and runs the search (the store
// clamps top_k to its own ceiling).
func (s *Service) SearchKnowledge(q, topKRaw string) (map[string]any, *Error) {
	topK := 5
	if topKRaw != "" {
		n, err := strconv.Atoi(topKRaw)
		if err != nil || n <= 0 {
			return nil, &Error{400, errcode.BadRequest, "top_k 必须是正整数"}
		}
		topK = n
	}
	hits := s.Retrieval.Search(q, topK)
	return map[string]any{
		"query": q, "top_k": topK, "hits": hits, "results": hits,
	}, nil
}

// ---------- Wiki ----------

// WikiRequest is the wiki create/update/candidate body.
type WikiRequest struct {
	Title    string   `json:"title"`
	Category string   `json:"category"`
	Tags     []string `json:"tags"`
	Content  string   `json:"content"`
	Source   string   `json:"source"` // candidates only
}

// ListWiki lists entries matching q/category.
func (s *Service) ListWiki(q, category string) map[string]any {
	entries := s.Wiki.List(q, category)
	return map[string]any{"wiki": entries, "entries": entries}
}

// CreateWiki: a human creates an entry directly.
func (s *Service) CreateWiki(req WikiRequest) (map[string]any, *Error) {
	entry, err := s.Wiki.Put(&wiki.Entry{
		Title: strings.TrimSpace(req.Title), Category: strings.TrimSpace(req.Category),
		Tags: normTags(req.Tags), Content: req.Content,
	})
	if err != nil {
		return nil, &Error{400, errcode.WikiFailed, err.Error()}
	}
	return map[string]any{
		"ok": true, "wiki": entry, "entry": entry, "id": entry.ID,
	}, nil
}

// WikiExists reports whether an entry id exists (update guard:
// 404 when absent, so a stray id never creates a page or a path).
func (s *Service) WikiExists(id string) bool {
	_, exists := s.Wiki.Get(id)
	return exists
}

// UpdateWiki overwrites an existing entry.
func (s *Service) UpdateWiki(id string, req WikiRequest) (map[string]any, *Error) {
	entry, err := s.Wiki.Put(&wiki.Entry{
		ID: id, Title: strings.TrimSpace(req.Title),
		Category: strings.TrimSpace(req.Category),
		Tags:     normTags(req.Tags), Content: req.Content,
	})
	if err != nil {
		return nil, &Error{400, errcode.WikiFailed, err.Error()}
	}
	return map[string]any{
		"ok": true, "wiki": entry, "entry": entry, "id": entry.ID,
	}, nil
}

// DeleteWiki removes one entry.
func (s *Service) DeleteWiki(id string) (map[string]any, *Error) {
	if !s.Wiki.Delete(id) {
		return nil, &Error{404, errcode.NotFound, "Wiki 条目不存在"}
	}
	return map[string]any{"ok": true, "deleted": id}, nil
}

// ProposeWikiCandidate: model writes land here and wait for human
// confirmation; nothing is indexed until confirmed.
func (s *Service) ProposeWikiCandidate(req WikiRequest) (map[string]any, *Error) {
	cand, err := s.Wiki.Propose(&wiki.Candidate{
		Title: strings.TrimSpace(req.Title), Category: strings.TrimSpace(req.Category),
		Tags: normTags(req.Tags), Content: req.Content,
		Source: strings.TrimSpace(req.Source),
	})
	if err != nil {
		return nil, &Error{400, errcode.CandidateFailed, err.Error()}
	}
	return map[string]any{"ok": true, "candidate": cand, "id": cand.ID}, nil
}

// DecideWikiCandidate confirms or rejects one candidate.
func (s *Service) DecideWikiCandidate(id string, confirm bool) (map[string]any, *Error) {
	entry, err := s.Wiki.DecideCandidate(id, confirm)
	if err != nil {
		if strings.Contains(err.Error(), "not found") {
			return nil, &Error{404, errcode.NotFound, "候选不存在"}
		}
		return nil, &Error{400, errcode.CandidateFailed, err.Error()}
	}
	return map[string]any{
		"ok": true, "confirmed": confirm, "wiki": entry, "entry": entry,
	}, nil
}
