package api

// Canvas HTTP handlers: route registration, request decoding and
// response writing only. Draft state, problems, node/edge/param
// edits and run orchestration live in internal/app/canvas
// (application layer).

import (
	"errors"
	"net/http"

	"lever/internal/app/canvas"
	apptasks "lever/internal/app/tasks"
	"lever/internal/infrastructure/errcode"
)

// canvasSvc returns the compose-assembled service, or a fallback
// built from the server's current wiring for partial
// assemblies/tests.
func (s *Server) canvasSvc() *canvas.Service {
	if s.services != nil && s.services.Canvas != nil {
		return s.services.Canvas
	}
	return &canvas.Service{
		DataDir:   s.dataDir,
		Workspace: s.systemSvc().Workspace,
		Metrics:   s.metrics,
		Push:      s.pushCanvasToUI,
	}
}

// pushCanvasToUI tells an open page to redraw from the draft.
func (s *Server) pushCanvasToUI(d *canvas.Draft) {
	s.dispatchAgentUICommand("load_canvas", map[string]any{
		"name": d.Name, "nodes": d.Nodes, "edges": d.Edges, "params": d.Params,
	}, nil, 0)
}

// writeCanvasErr maps the application layer's typed error codes to
// the exact status the handlers always returned.
func writeCanvasErr(w http.ResponseWriter, err error) {
	var ce *canvas.Error
	if errors.As(err, &ce) {
		status := http.StatusInternalServerError
		switch ce.Code {
		case errcode.UnknownNodeType, errcode.DanglingEdge,
			errcode.InvalidWorkflow, errcode.SubmitFailed:
			status = http.StatusBadRequest
		case errcode.DuplicateNodeID:
			status = http.StatusConflict
		case errcode.NodeNotFound, errcode.NotFound:
			status = http.StatusNotFound
		}
		writeErrUser(w, status, ce.Code, ce.Msg, ce.UserMsg)
		return
	}
	writeErr(w, http.StatusInternalServerError, errcode.CanvasError, err.Error())
}

func (s *Server) registerCanvasRoutes(mux *http.ServeMux) {
	auth := s.requireAuth
	mux.HandleFunc("GET /api/canvas", auth(s.handleGetCanvas))
	mux.HandleFunc("PUT /api/canvas", auth(s.handlePutCanvas))
	mux.HandleFunc("GET /api/canvas/problems", auth(s.handleCanvasProblems))
	mux.HandleFunc("POST /api/canvas/nodes", auth(s.handleAddCanvasNode))
	mux.HandleFunc("PATCH /api/canvas/nodes/{id}", auth(s.handlePatchCanvasNode))
	mux.HandleFunc("DELETE /api/canvas/nodes/{id}", auth(s.handleDeleteCanvasNode))
	mux.HandleFunc("POST /api/canvas/edges", auth(s.handleAddCanvasEdge))
	mux.HandleFunc("DELETE /api/canvas/edges", auth(s.handleDeleteCanvasEdge))
	mux.HandleFunc("POST /api/canvas/params", auth(s.handleCanvasParams))
	mux.HandleFunc("POST /api/canvas/run", auth(s.handleRunCanvas))
	mux.HandleFunc("GET /api/node-types", auth(s.handleNodeTypes))
	mux.HandleFunc("GET /api/workflows/{id}/nodes", auth(s.handleWorkflowNodes))
}

func (s *Server) handleGetCanvas(w http.ResponseWriter, r *http.Request) {
	svc := s.canvasSvc()
	d, err := svc.Get()
	if err != nil {
		writeCanvasErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, svc.View(d))
}

func (s *Server) handlePutCanvas(w http.ResponseWriter, r *http.Request) {
	var body canvas.PutInput
	if !decodeBody(w, r, &body) {
		return
	}
	svc := s.canvasSvc()
	d, rev, err := svc.Put(body)
	if err != nil {
		var ce *canvas.Error
		if errors.As(err, &ce) && ce.Code == errcode.CanvasRevConflict {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error": map[string]any{"code": errcode.CanvasRevConflict,
					"message": ce.Msg, "user_message": ce.UserMsg},
				"rev": rev,
			})
			return
		}
		writeCanvasErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, svc.View(d))
}

func (s *Server) handleCanvasProblems(w http.ResponseWriter, r *http.Request) {
	problems, runnable, nodeCount, err := s.canvasSvc().Problems()
	if err != nil {
		writeCanvasErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "problems": problems, "runnable": runnable,
		"node_count": nodeCount,
	})
}

func (s *Server) handleAddCanvasNode(w http.ResponseWriter, r *http.Request) {
	var node map[string]any
	if !decodeBody(w, r, &node) {
		return
	}
	svc := s.canvasSvc()
	d, node, err := svc.AddNode(node)
	if err != nil {
		writeCanvasErr(w, err)
		return
	}
	view := svc.View(d)
	view["node"] = node
	writeJSON(w, http.StatusCreated, view)
}

func (s *Server) handlePatchCanvasNode(w http.ResponseWriter, r *http.Request) {
	var patch map[string]any
	if !decodeBody(w, r, &patch) {
		return
	}
	svc := s.canvasSvc()
	d, node, err := svc.PatchNode(r.PathValue("id"), patch)
	if err != nil {
		writeCanvasErr(w, err)
		return
	}
	view := svc.View(d)
	view["node"] = node
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleDeleteCanvasNode(w http.ResponseWriter, r *http.Request) {
	svc := s.canvasSvc()
	d, err := svc.DeleteNode(r.PathValue("id"))
	if err != nil {
		writeCanvasErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, svc.View(d))
}

func (s *Server) handleAddCanvasEdge(w http.ResponseWriter, r *http.Request) {
	var body struct {
		From string `json:"from"`
		To   string `json:"to"`
		Kind string `json:"kind"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	svc := s.canvasSvc()
	d, err := svc.AddEdge(body.From, body.To, body.Kind)
	if err != nil {
		writeCanvasErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, svc.View(d))
}

func (s *Server) handleDeleteCanvasEdge(w http.ResponseWriter, r *http.Request) {
	svc := s.canvasSvc()
	d, err := svc.DeleteEdge(r.URL.Query().Get("from"), r.URL.Query().Get("to"))
	if err != nil {
		writeCanvasErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, svc.View(d))
}

// handleCanvasParams fills template params by name: {"folder":"/x"}.
func (s *Server) handleCanvasParams(w http.ResponseWriter, r *http.Request) {
	var values map[string]any
	if !decodeBody(w, r, &values) {
		return
	}
	svc := s.canvasSvc()
	d, err := svc.SetParams(values)
	if err != nil {
		writeCanvasErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, svc.View(d))
}

// handleRunCanvas submits the current draft. Params substitute into
// {{param.x}} placeholders; unresolved ones return problems, not a
// bare error, so the model knows exactly what to fill.
func (s *Server) handleRunCanvas(w http.ResponseWriter, r *http.Request) {
	id, blocking, err := s.canvasSvc().Run()
	if err != nil {
		if errors.Is(err, canvas.ErrSchedulerUnavailable) {
			unavailable(w, "调度器")
			return
		}
		writeCanvasErr(w, err)
		return
	}
	if len(blocking) > 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok": false, "problems": blocking,
			"error": map[string]any{"code": errcode.CanvasNotRunnable,
				"message":      "canvas is not runnable yet; fix per problems[].fix first",
				"user_message": "画布还不能运行，先按 problems[].fix 修"},
		})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"ok": true, "workflow_id": id, "id": id,
		"check": "GET /api/workflows/" + id + "/nodes",
	})
}

// handleNodeTypes: every node type with presets + ports, one call.
func (s *Server) handleNodeTypes(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node_types": canvas.NodeTypes()})
}

// handleWorkflowNodes: compact per-node status/error/output for a run.
func (s *Server) handleWorkflowNodes(w http.ResponseWriter, r *http.Request) {
	if !s.workflowsSvc().HasStore() {
		writeErr(w, http.StatusServiceUnavailable, errcode.StoreUnavailable, "存储未就绪")
		return
	}
	id := r.PathValue("id")
	wf, runs, err := s.canvasSvc().WorkflowRun(id)
	if err != nil {
		writeCanvasErr(w, err)
		return
	}
	dto := apptasks.WorkflowDTOWithRuns(wf, runs)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "workflow_id": id, "status": string(wf.Status),
		"progress": dto["progress"], "nodes": canvas.CompactWorkflowNodes(dto),
		"approvals": s.pendingApprovals(),
	})
}
