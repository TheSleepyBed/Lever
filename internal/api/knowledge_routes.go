package api

// Knowledge base + Agent Wiki routes. Documents (txt/md/pdf) are
// imported into the BM25 (+optional embedding) index; Wiki entries
// are curated pages; model-written Wiki candidates only become
// entries after a human confirms them here. A nil store (open
// failed at startup) yields the usual structured 503.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"private-agent/internal/knowledge"
)

const (
	// maxKnowledgeImportBytes caps one imported document (decoded).
	maxKnowledgeImportBytes = 10 << 20
	// Base64 inflates by ~4/3, so the JSON body cap must be larger
	// than the document cap or a legal 10MiB PDF could never arrive.
	maxKnowledgeBodyBytes = 15 << 20
)

func (s *Server) knowledgeStore(w http.ResponseWriter) (*knowledge.Store, bool) {
	ks := s.dep().Knowledge
	if ks == nil {
		unavailable(w, "知识库")
		return nil, false
	}
	return ks, true
}

// decodeKnowledgeBody is decodeBody with the larger import cap;
// oversized bodies get a structured 413 instead of a generic 400.
func decodeKnowledgeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxKnowledgeBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		if strings.Contains(err.Error(), "too large") {
			writeErr(w, http.StatusRequestEntityTooLarge, "too_large",
				"导入内容超过 10MB 上限")
			return false
		}
		writeErr(w, http.StatusBadRequest, "bad_json", "请求体不是合法 JSON")
		return false
	}
	return true
}

func normTags(tags []string) []string {
	if tags == nil {
		return []string{}
	}
	return tags
}

// GET /api/knowledge — docs + pending candidates + wiki entries.
func (s *Server) handleListKnowledge(w http.ResponseWriter, r *http.Request) {
	ks, ok := s.knowledgeStore(w)
	if !ok {
		return
	}
	docs := ks.Docs()
	writeJSON(w, http.StatusOK, map[string]any{
		"docs": docs, "documents": docs,
		"candidates": ks.Candidates(),
		"wiki":       ks.WikiList("", ""),
	})
}

type importKnowledgeRequest struct {
	Title         string   `json:"title"`
	Source        string   `json:"source"`
	Category      string   `json:"category"`
	Tags          []string `json:"tags"`
	Content       string   `json:"content"`
	ContentBase64 string   `json:"content_base64"`
}

// POST /api/knowledge/import — {title,source,category,tags,
// content} for pasted txt/md, or content_base64 for file bytes
// (required for PDF). Decoded size is capped at 10MB.
func (s *Server) handleImportKnowledge(w http.ResponseWriter, r *http.Request) {
	ks, ok := s.knowledgeStore(w)
	if !ok {
		return
	}
	var req importKnowledgeRequest
	if !decodeKnowledgeBody(w, r, &req) {
		return
	}
	if req.Content != "" && req.ContentBase64 != "" {
		writeErr(w, http.StatusBadRequest, "bad_request",
			"content 与 content_base64 只能传一个")
		return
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
			writeErr(w, http.StatusBadRequest, "bad_base64",
				"content_base64 不是合法的 base64")
			return
		}
		data = decoded
	case req.Content != "":
		data = []byte(req.Content)
	default:
		writeErr(w, http.StatusBadRequest, "bad_request",
			"content 或 content_base64 必填")
		return
	}
	if len(data) > maxKnowledgeImportBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, "too_large",
			"导入内容超过 10MB 上限")
		return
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
	doc, err := ks.Import(strings.TrimSpace(req.Title), source,
		strings.TrimSpace(req.Category), normTags(req.Tags), data)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "import_failed", err.Error())
		return
	}
	s.inc("knowledge_imports_total", nil)
	writeJSON(w, http.StatusCreated, map[string]any{
		"ok": true, "doc": doc, "id": doc.ID,
	})
}

// DELETE /api/knowledge/{id}
func (s *Server) handleDeleteKnowledgeDoc(w http.ResponseWriter, r *http.Request) {
	ks, ok := s.knowledgeStore(w)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !ks.DeleteDoc(id) {
		writeErr(w, http.StatusNotFound, "not_found", "文档不存在")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": id})
}

// GET /api/knowledge/search?q=&top_k= — BM25 (+embedding) hits
// with provenance (doc id/title/source/chunk/score).
func (s *Server) handleSearchKnowledge(w http.ResponseWriter, r *http.Request) {
	ks, ok := s.knowledgeStore(w)
	if !ok {
		return
	}
	q := r.URL.Query().Get("q")
	topK := 5
	if v := r.URL.Query().Get("top_k"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			writeErr(w, http.StatusBadRequest, "bad_request",
				"top_k 必须是正整数")
			return
		}
		topK = n // store clamps to its own ceiling
	}
	hits := ks.Search(q, topK)
	writeJSON(w, http.StatusOK, map[string]any{
		"query": q, "top_k": topK, "hits": hits, "results": hits,
	})
}

// ---------- Wiki ----------

type wikiRequest struct {
	Title    string   `json:"title"`
	Category string   `json:"category"`
	Tags     []string `json:"tags"`
	Content  string   `json:"content"`
	Source   string   `json:"source"` // candidates only
}

// GET /api/wiki?q=&category=
func (s *Server) handleListWiki(w http.ResponseWriter, r *http.Request) {
	ks, ok := s.knowledgeStore(w)
	if !ok {
		return
	}
	entries := ks.WikiList(r.URL.Query().Get("q"), r.URL.Query().Get("category"))
	writeJSON(w, http.StatusOK, map[string]any{
		"wiki": entries, "entries": entries,
	})
}

// POST /api/wiki — human creates an entry directly.
func (s *Server) handleCreateWiki(w http.ResponseWriter, r *http.Request) {
	ks, ok := s.knowledgeStore(w)
	if !ok {
		return
	}
	var req wikiRequest
	if !decodeBody(w, r, &req) {
		return
	}
	entry, err := ks.WikiPut(&knowledge.WikiEntry{
		Title: strings.TrimSpace(req.Title), Category: strings.TrimSpace(req.Category),
		Tags: normTags(req.Tags), Content: req.Content,
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, "wiki_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"ok": true, "wiki": entry, "entry": entry, "id": entry.ID,
	})
}

// PUT /api/wiki/{id} — update an existing entry (404 when absent,
// so a stray id never creates a page or a path).
func (s *Server) handleUpdateWiki(w http.ResponseWriter, r *http.Request) {
	ks, ok := s.knowledgeStore(w)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if _, exists := ks.WikiGet(id); !exists {
		writeErr(w, http.StatusNotFound, "not_found", "Wiki 条目不存在")
		return
	}
	var req wikiRequest
	if !decodeBody(w, r, &req) {
		return
	}
	entry, err := ks.WikiPut(&knowledge.WikiEntry{
		ID: id, Title: strings.TrimSpace(req.Title),
		Category: strings.TrimSpace(req.Category),
		Tags:     normTags(req.Tags), Content: req.Content,
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, "wiki_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "wiki": entry, "entry": entry, "id": entry.ID,
	})
}

// DELETE /api/wiki/{id}
func (s *Server) handleDeleteWiki(w http.ResponseWriter, r *http.Request) {
	ks, ok := s.knowledgeStore(w)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !ks.WikiDelete(id) {
		writeErr(w, http.StatusNotFound, "not_found", "Wiki 条目不存在")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": id})
}

// POST /api/wiki/candidates — model writes land here and wait for
// human confirmation; nothing is indexed until confirmed.
func (s *Server) handleProposeWikiCandidate(w http.ResponseWriter, r *http.Request) {
	ks, ok := s.knowledgeStore(w)
	if !ok {
		return
	}
	var req wikiRequest
	if !decodeBody(w, r, &req) {
		return
	}
	cand, err := ks.Propose(&knowledge.Candidate{
		Title: strings.TrimSpace(req.Title), Category: strings.TrimSpace(req.Category),
		Tags: normTags(req.Tags), Content: req.Content,
		Source: strings.TrimSpace(req.Source),
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, "candidate_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"ok": true, "candidate": cand, "id": cand.ID,
	})
}

// POST /api/wiki/candidates/{id}/confirm|reject
func (s *Server) handleWikiCandidateDecision(confirm bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ks, ok := s.knowledgeStore(w)
		if !ok {
			return
		}
		entry, err := ks.DecideCandidate(r.PathValue("id"), confirm)
		if err != nil {
			if strings.Contains(err.Error(), "not found") {
				writeErr(w, http.StatusNotFound, "not_found", "候选不存在")
				return
			}
			writeErr(w, http.StatusBadRequest, "candidate_failed", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "confirmed": confirm, "wiki": entry, "entry": entry,
		})
	}
}
