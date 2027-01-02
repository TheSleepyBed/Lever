package api

// Custom node HTTP handlers: request decoding + response writing
// only. Register/approve/instantiate/export/import use cases live
// in internal/app/customnodes (application layer).
//
//	GET    /api/custom-nodes                 list (full definitions)
//	POST   /api/custom-nodes                 register (201)
//	GET    /api/custom-nodes/{id}            one definition
//	PUT    /api/custom-nodes/{id}            replace (version+1)
//	DELETE /api/custom-nodes/{id}            remove from library
//	POST   /api/custom-nodes/{id}/instantiate canvas node template
//
// All require auth (registered in routes.go). Errors use the
// standard {error:{code,message}} shape; validation codes are
// stable custom_node_* strings.

import (
	"errors"
	"io"
	"mime"
	"net/http"

	"lever/internal/app/customnodes"
	"lever/internal/infrastructure/errcode"
	"lever/internal/infrastructure/zipguard"
)

// Body cap: definitions are bounded by field validation (code
// 64KB, prompt 32KB, package workflow 256KB, ...); 512KB leaves
// JSON-escaping headroom.
const maxCustomNodeBodyBytes = 512 << 10

func (s *Server) customNodesSvc() *customnodes.Service {
	if s.services != nil && s.services.CustomNodes != nil {
		return s.services.CustomNodes
	}
	return &customnodes.Service{DataDir: s.dataDir}
}

// customNodeActor is the provenance the application layer
// records, decided from the authenticated request.
func (s *Server) customNodeActor(r *http.Request) string {
	return customnodes.Actor(s.isAgentRequest(r))
}

func decodeCustomNode(w http.ResponseWriter, r *http.Request) (*customnodes.Definition, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxCustomNodeBodyBytes))
	if err != nil {
		writeErr(w, http.StatusBadRequest, errcode.CustomNodeTooLarge, "请求超过上限，已拒绝")
		return nil, false
	}
	def, err := customnodes.DecodeDefinition(body)
	if err != nil {
		writeErr(w, http.StatusBadRequest, errcode.BadJSON, "请求体不是合法的自定义节点定义 JSON："+err.Error())
		return nil, false
	}
	return def, true
}

func writeCustomNodeErr(w http.ResponseWriter, err error) {
	var ve *customnodes.ValidationError
	switch {
	case errors.As(err, &ve):
		writeErrUser(w, http.StatusBadRequest, ve.Code, ve.Msg, ve.UserMsg)
	case errors.Is(err, customnodes.ErrNotFound):
		writeErr(w, http.StatusNotFound, errcode.NotFound, "自定义节点不存在")
	case errors.Is(err, customnodes.ErrConflict):
		writeErr(w, http.StatusConflict, errcode.CustomNodeConflict, err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, errcode.CustomNodeStoreError, err.Error())
	}
}

// GET /api/custom-nodes — full definitions (the palette needs the
// whole definition to instantiate), updated_at descending.
func (s *Server) handleListCustomNodes(w http.ResponseWriter, r *http.Request) {
	nodes, err := s.customNodesSvc().List()
	if err != nil {
		writeCustomNodeErr(w, err)
		return
	}
	if nodes == nil {
		nodes = []*customnodes.Definition{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "custom_nodes": nodes})
}

// POST /api/custom-nodes — register a definition. Body is the
// definition; id optional (agent slug or server-generated cn_<hex>).
func (s *Server) handleCreateCustomNode(w http.ResponseWriter, r *http.Request) {
	def, ok := decodeCustomNode(w, r)
	if !ok {
		return
	}
	created, err := s.customNodesSvc().Create(def, s.customNodeActor(r))
	if err != nil {
		writeCustomNodeErr(w, err)
		return
	}
	s.inc("custom_nodes_registered_total", map[string]string{"kind": created.Execution.Kind})
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "custom_node": created})
}

// GET /api/custom-nodes/{id}
func (s *Server) handleGetCustomNode(w http.ResponseWriter, r *http.Request) {
	def, err := s.customNodesSvc().Get(r.PathValue("id"))
	if err != nil {
		writeCustomNodeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "custom_node": def})
}

// PUT /api/custom-nodes/{id} — full replace; id immutable, version
// bumps, hash recomputed. Existing canvas snapshots are unaffected.
func (s *Server) handleUpdateCustomNode(w http.ResponseWriter, r *http.Request) {
	def, ok := decodeCustomNode(w, r)
	if !ok {
		return
	}
	updated, err := s.customNodesSvc().Update(r.PathValue("id"), def, s.customNodeActor(r))
	if err != nil {
		writeCustomNodeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "custom_node": updated})
}

// DELETE /api/custom-nodes/{id} — removes the library entry only;
// instantiated canvas nodes keep their snapshot.
func (s *Server) handleDeleteCustomNode(w http.ResponseWriter, r *http.Request) {
	if err := s.customNodesSvc().Delete(r.PathValue("id")); err != nil {
		writeCustomNodeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// POST /api/custom-nodes/{id}/instantiate — the canvas node
// template for this definition (type custom, preset=id, declared
// input defaults, output port names, hash-pinned snapshot). The
// caller assigns id/x/y and may fill config.inputs values.
func (s *Server) handleInstantiateCustomNode(w http.ResponseWriter, r *http.Request) {
	def, node, err := s.customNodesSvc().Instantiate(r.PathValue("id"))
	if err != nil {
		if errors.Is(err, customnodes.ErrPendingApproval) {
			writeErr(w, http.StatusForbidden, errcode.CustomNodePendingApproval, err.Error())
			return
		}
		writeCustomNodeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "custom_node": def, "node": node,
	})
}

// POST /api/custom-nodes/{id}/approve — owner review of an external
// definition (agent/imported), owner-only: locks the reviewed hash.
// The owner's own definitions never need this.
func (s *Server) handleApproveCustomNode(w http.ResponseWriter, r *http.Request) {
	def, err := s.customNodesSvc().Approve(r.PathValue("id"))
	if err != nil {
		writeCustomNodeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "custom_node": def})
}

// GET /api/custom-nodes/export[?id=] — portable JSON bundle:
// {"custom_nodes":[definition,...]}. Server-owned fields
// (approved_hash, timestamps) are stripped so the file can be
// imported elsewhere; approval never travels with the file.
func (s *Server) handleExportCustomNodes(w http.ResponseWriter, r *http.Request) {
	out, err := s.customNodesSvc().Export(r.URL.Query().Get("id"))
	if err != nil {
		writeCustomNodeErr(w, err)
		return
	}
	if r.URL.Query().Get("format") == "zip" {
		raw, err := customnodes.ZipBundle(out)
		if err != nil {
			writeCustomNodeErr(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="lever-custom-nodes.zip"`)
		_, _ = w.Write(raw)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "custom_nodes": out})
}

// POST /api/custom-nodes/import — external definitions, always
// pending one owner review (whoever uploads them). Accepts the
// same shapes as workflow zip import: multipart file=<zip|json>,
// raw application/zip, JSON {zip_base64}, or plain definition
// JSON (bundle / array / single). Per-item results. Shape
// dispatch lives in app/customnodes (ImportPayload); this
// handler only reads the body bytes.
func (s *Server) handleImportCustomNodes(w http.ResponseWriter, r *http.Request) {
	source := customnodes.ImportSource(s.isAgentRequest(r))
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	zipShape := ct == "multipart/form-data" || ct == "application/zip" ||
		ct == "application/octet-stream" || ct == "application/x-zip-compressed"
	var raw []byte
	if zipShape {
		var ok bool
		raw, _, ok = readZipUpload(w, r)
		if !ok {
			return
		}
	} else {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, zipguard.MaxBodyBytes))
		if err != nil {
			writeErr(w, http.StatusBadRequest, errcode.CustomNodeTooLarge, "请求超过上限，已拒绝")
			return
		}
		raw = body
	}
	out, ierr := s.customNodesSvc().ImportPayload(raw, source, zipShape)
	if ierr != nil {
		writeErr(w, http.StatusBadRequest, ierr.Code, ierr.Msg)
		return
	}
	s.inc("custom_nodes_imported_total", map[string]string{"source": source})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "imported": out.Imported, "pending_review": out.Pending, "results": out.Results,
	})
}
