package api

// Custom node library API (自定义节点库): user/agent-defined node
// definitions persisted in dataDir/custom-nodes.json. Registering a
// definition makes it appear in the canvas node library (自定义
// category); instantiating it yields a canvas node of type "custom"
// with a hash-pinned definition snapshot. See
// internal/customnode for the schema and docs/custom-nodes.md for
// the agent-facing contract.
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
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"lever/internal/customnode"
)

// Body cap: definitions are bounded by field validation (code
// 64KB, prompt 32KB, ...); 256KB leaves JSON-escaping headroom.
const maxCustomNodeBodyBytes = 256 << 10

func decodeCustomNode(w http.ResponseWriter, r *http.Request) (*customnode.Definition, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxCustomNodeBodyBytes))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "custom_node_too_large", "请求超过上限，已拒绝")
		return nil, false
	}
	// Accept the bare definition or a {"custom_node": {...}} /
	// {"node": {...}} wrapper, mirroring recipe import tolerance.
	var wrapper struct {
		CustomNode json.RawMessage `json:"custom_node"`
		Node       json.RawMessage `json:"node"`
	}
	raw := body
	if json.Unmarshal(body, &wrapper) == nil {
		if len(wrapper.CustomNode) > 0 {
			raw = wrapper.CustomNode
		} else if len(wrapper.Node) > 0 {
			raw = wrapper.Node
		}
	}
	var def customnode.Definition
	if err := json.Unmarshal(raw, &def); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", "请求体不是合法的自定义节点定义 JSON："+err.Error())
		return nil, false
	}
	// Server-owned fields are never taken from the caller.
	def.Version = 0
	def.Hash = ""
	def.CreatedAt = time.Time{}
	def.UpdatedAt = time.Time{}
	return &def, true
}

func writeCustomNodeErr(w http.ResponseWriter, err error) {
	var ve *customnode.ValidationError
	switch {
	case errors.As(err, &ve):
		writeErr(w, http.StatusBadRequest, ve.Code, ve.Msg)
	case errors.Is(err, customnode.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not_found", "自定义节点不存在")
	case errors.Is(err, customnode.ErrConflict):
		writeErr(w, http.StatusConflict, "custom_node_conflict", err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, "custom_node_store_error", err.Error())
	}
}

// GET /api/custom-nodes — full definitions (the palette needs the
// whole definition to instantiate), updated_at descending.
func (s *Server) handleListCustomNodes(w http.ResponseWriter, r *http.Request) {
	nodes, err := customnode.List(s.dataDir)
	if err != nil {
		writeCustomNodeErr(w, err)
		return
	}
	if nodes == nil {
		nodes = []*customnode.Definition{}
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
	created, err := customnode.Create(s.dataDir, def)
	if err != nil {
		writeCustomNodeErr(w, err)
		return
	}
	s.inc("custom_nodes_registered_total", map[string]string{"kind": created.Execution.Kind})
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "custom_node": created})
}

// GET /api/custom-nodes/{id}
func (s *Server) handleGetCustomNode(w http.ResponseWriter, r *http.Request) {
	def, err := customnode.Get(s.dataDir, r.PathValue("id"))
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
	updated, err := customnode.Update(s.dataDir, r.PathValue("id"), def)
	if err != nil {
		writeCustomNodeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "custom_node": updated})
}

// DELETE /api/custom-nodes/{id} — removes the library entry only;
// instantiated canvas nodes keep their snapshot.
func (s *Server) handleDeleteCustomNode(w http.ResponseWriter, r *http.Request) {
	if err := customnode.Delete(s.dataDir, r.PathValue("id")); err != nil {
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
	def, err := customnode.Get(s.dataDir, r.PathValue("id"))
	if err != nil {
		writeCustomNodeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "custom_node": def, "node": def.Instantiate(),
	})
}
