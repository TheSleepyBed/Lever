package api

// Knowledge base + Agent Wiki routes: decoding + response
// writing only. Use cases live in internal/app/knowledge
// (migration M7/M8); a nil store (open failed at startup) yields
// the usual structured 503, checked before decoding as before.

import (
	"encoding/json"
	"net/http"
	"strings"

	"lever/internal/app/knowledge"
	"lever/internal/infrastructure/errcode"
)

const (
	// Base64 inflates by ~4/3, so the JSON body cap must be larger
	// than the 10MiB document cap or a legal 10MiB PDF could
	// never arrive.
	maxKnowledgeBodyBytes = 15 << 20
)

// knowledgeSvc returns the compose-assembled service, or an empty
// fallback whose Has* checks report unavailable.
func (s *Server) knowledgeSvc() *knowledge.Service {
	if s.services != nil && s.services.Knowledge != nil {
		return s.services.Knowledge
	}
	return &knowledge.Service{}
}

func writeKnowledgeErr(w http.ResponseWriter, err *knowledge.Error) {
	writeErr(w, err.Status, err.Code, err.Msg)
}

// decodeKnowledgeBody is decodeBody with the larger import cap;
// oversized bodies get a structured 413 instead of a generic 400.
func decodeKnowledgeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxKnowledgeBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		if strings.Contains(err.Error(), "too large") {
			writeErr(w, http.StatusRequestEntityTooLarge, errcode.TooLarge,
				"导入内容超过 10MB 上限")
			return false
		}
		writeErr(w, http.StatusBadRequest, errcode.BadJSON, "请求体不是合法 JSON")
		return false
	}
	return true
}

// GET /api/knowledge — docs + pending candidates + wiki entries.
func (s *Server) handleListKnowledge(w http.ResponseWriter, r *http.Request) {
	svc := s.knowledgeSvc()
	if !svc.HasRetrieval() || !svc.HasWiki() {
		unavailable(w, "知识库")
		return
	}
	writeJSON(w, http.StatusOK, svc.ListKnowledge())
}

// POST /api/knowledge/import — {title,source,category,tags,
// content} for pasted txt/md, or content_base64 for file bytes
// (required for PDF). Decoded size is capped at 10MB.
func (s *Server) handleImportKnowledge(w http.ResponseWriter, r *http.Request) {
	svc := s.knowledgeSvc()
	if !svc.HasRetrieval() {
		unavailable(w, "知识库")
		return
	}
	var req knowledge.ImportRequest
	if !decodeKnowledgeBody(w, r, &req) {
		return
	}
	out, kerr := svc.ImportKnowledge(req)
	if kerr != nil {
		writeKnowledgeErr(w, kerr)
		return
	}
	s.inc("knowledge_imports_total", nil)
	writeJSON(w, http.StatusCreated, out)
}

// DELETE /api/knowledge/{id}
func (s *Server) handleDeleteKnowledgeDoc(w http.ResponseWriter, r *http.Request) {
	svc := s.knowledgeSvc()
	if !svc.HasRetrieval() {
		unavailable(w, "知识库")
		return
	}
	out, kerr := svc.DeleteKnowledgeDoc(r.PathValue("id"))
	if kerr != nil {
		writeKnowledgeErr(w, kerr)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// GET /api/knowledge/search?q=&top_k= — BM25 (+embedding) hits
// with provenance (doc id/title/source/chunk/score).
func (s *Server) handleSearchKnowledge(w http.ResponseWriter, r *http.Request) {
	svc := s.knowledgeSvc()
	if !svc.HasRetrieval() {
		unavailable(w, "知识库")
		return
	}
	out, kerr := svc.SearchKnowledge(r.URL.Query().Get("q"), r.URL.Query().Get("top_k"))
	if kerr != nil {
		writeKnowledgeErr(w, kerr)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------- Wiki ----------

// GET /api/wiki?q=&category=
func (s *Server) handleListWiki(w http.ResponseWriter, r *http.Request) {
	svc := s.knowledgeSvc()
	if !svc.HasWiki() {
		unavailable(w, "知识库")
		return
	}
	writeJSON(w, http.StatusOK,
		svc.ListWiki(r.URL.Query().Get("q"), r.URL.Query().Get("category")))
}

// POST /api/wiki — human creates an entry directly.
func (s *Server) handleCreateWiki(w http.ResponseWriter, r *http.Request) {
	svc := s.knowledgeSvc()
	if !svc.HasWiki() {
		unavailable(w, "知识库")
		return
	}
	var req knowledge.WikiRequest
	if !decodeBody(w, r, &req) {
		return
	}
	out, kerr := svc.CreateWiki(req)
	if kerr != nil {
		writeKnowledgeErr(w, kerr)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// PUT /api/wiki/{id} — update an existing entry (404 when absent,
// so a stray id never creates a page or a path).
func (s *Server) handleUpdateWiki(w http.ResponseWriter, r *http.Request) {
	svc := s.knowledgeSvc()
	if !svc.HasWiki() {
		unavailable(w, "知识库")
		return
	}
	id := r.PathValue("id")
	if !svc.WikiExists(id) {
		writeErr(w, http.StatusNotFound, errcode.NotFound, "Wiki 条目不存在")
		return
	}
	var req knowledge.WikiRequest
	if !decodeBody(w, r, &req) {
		return
	}
	out, kerr := svc.UpdateWiki(id, req)
	if kerr != nil {
		writeKnowledgeErr(w, kerr)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// DELETE /api/wiki/{id}
func (s *Server) handleDeleteWiki(w http.ResponseWriter, r *http.Request) {
	svc := s.knowledgeSvc()
	if !svc.HasWiki() {
		unavailable(w, "知识库")
		return
	}
	out, kerr := svc.DeleteWiki(r.PathValue("id"))
	if kerr != nil {
		writeKnowledgeErr(w, kerr)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// POST /api/wiki/candidates — model writes land here and wait for
// human confirmation; nothing is indexed until confirmed.
func (s *Server) handleProposeWikiCandidate(w http.ResponseWriter, r *http.Request) {
	svc := s.knowledgeSvc()
	if !svc.HasWiki() {
		unavailable(w, "知识库")
		return
	}
	var req knowledge.WikiRequest
	if !decodeBody(w, r, &req) {
		return
	}
	out, kerr := svc.ProposeWikiCandidate(req)
	if kerr != nil {
		writeKnowledgeErr(w, kerr)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// POST /api/wiki/candidates/{id}/confirm|reject
func (s *Server) handleWikiCandidateDecision(confirm bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		svc := s.knowledgeSvc()
		if !svc.HasWiki() {
			unavailable(w, "知识库")
			return
		}
		out, kerr := svc.DecideWikiCandidate(r.PathValue("id"), confirm)
		if kerr != nil {
			writeKnowledgeErr(w, kerr)
			return
		}
		writeJSON(w, http.StatusOK, out)
	}
}
