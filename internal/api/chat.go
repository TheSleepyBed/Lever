package api

// 对话中心 handlers: HTTP/SSE framing only. Discuss/task-mode
// orchestration, attachments and meta live in internal/app/chat.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	appchat "lever/internal/app/chat"
	"lever/internal/infrastructure/errcode"
)

// handleChatDispatch: discuss mode answers in-chat, task mode
// creates a task.
func (s *Server) handleChatDispatch(w http.ResponseWriter, r *http.Request) {
	var req appchat.Request
	if !decodeBody(w, r, &req) {
		return
	}
	if req.IsTaskMode() {
		out, aerr := s.chatSvc().CreateTask(req)
		if aerr != nil {
			writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
			return
		}
		writeJSON(w, http.StatusCreated, out)
		return
	}
	s.chatDiscuss(w, r, req)
}

func (s *Server) chatDiscuss(w http.ResponseWriter, r *http.Request, req appchat.Request) {
	// Streaming mode (Accept: text/event-stream): real detected
	// state is pushed as it happens — queued for the model lease,
	// searching, connecting, waiting for the first token, reasoning
	// deltas, answer deltas, tool-call fragments, retries — then a
	// final done/error event with the same payload as the JSON mode.
	stream := strings.Contains(r.Header.Get("Accept"), "text/event-stream")
	flusher, _ := w.(http.Flusher)
	// emit may be called from provider callbacks while the heartbeat
	// goroutine writes too: serialize every write to w.
	var emitMu sync.Mutex
	emit := func(ev map[string]any) {
		if !stream || flusher == nil {
			return
		}
		raw, err := json.Marshal(ev)
		if err != nil {
			return
		}
		emitMu.Lock()
		fmt.Fprintf(w, "data: %s\n\n", raw)
		flusher.Flush()
		emitMu.Unlock()
	}
	if stream {
		h := w.Header()
		h.Set("Content-Type", "text/event-stream; charset=utf-8")
		h.Set("Cache-Control", "no-cache")
		h.Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		if flusher != nil {
			flusher.Flush()
		}
		// Heartbeat: a silent queue/first-token wait must not look
		// like a dead connection to the browser (or the UI's
		// 2-minute wait watchdog, which treats any event as life).
		hbDone := make(chan struct{})
		defer close(hbDone)
		go func() {
			t := time.NewTicker(10 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-hbDone:
					return
				case <-r.Context().Done():
					return
				case <-t.C:
					emit(map[string]any{"type": "heartbeat"})
				}
			}
		}()
	}
	var emitFn func(map[string]any)
	if stream {
		emitFn = emit
	}
	payload, aerr := s.chatSvc().Discuss(r.Context(), req, emitFn)
	if aerr != nil {
		if stream {
			emit(map[string]any{"type": "error",
				"error": map[string]any{"code": aerr.Code, "message": aerr.Msg}})
			return
		}
		writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	if stream {
		payload["type"] = "done"
		emit(payload)
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

// handleChatMeta feeds the composer: model, thinking levels,
// workspaces, search availability, upload limits.
func (s *Server) handleChatMeta(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.chatSvc().Meta())
}

// handleChatUpload accepts multipart field "file" (one per request;
// the UI uploads each dropped/picked file separately for progress).
func (s *Server) handleChatUpload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, appchat.UploadMaxBytes+(1<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeErr(w, http.StatusBadRequest, errcode.BadUpload,
			"上传解析失败（单文件上限 200MB）: "+err.Error())
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeErr(w, http.StatusBadRequest, errcode.BadUpload, "缺少 file 字段")
		return
	}
	defer file.Close()
	att, aerr := s.chatSvc().SaveUpload(header.Filename,
		header.Header.Get("Content-Type"), header.Size, file)
	if aerr != nil {
		writeAppErr(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"attachment": att})
}

// handleChatFile serves an uploaded attachment by id (auth required,
// range requests supported so <video> can seek).
func (s *Server) handleChatFile(w http.ResponseWriter, r *http.Request) {
	path, name, contentType, inline, ok := s.chatSvc().ResolveFile(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, errcode.NotFound, "附件不存在")
		return
	}
	f, err := os.Open(path)
	if err != nil {
		writeErr(w, http.StatusNotFound, errcode.NotFound, "附件不存在")
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		writeErr(w, http.StatusNotFound, errcode.NotFound, "附件不存在")
		return
	}
	// Stored-XSS guard (P1-5): only whitelisted image/video/audio
	// types render inline; HTML/SVG/everything else downloads as
	// an attachment under a sandbox CSP, never same-origin script.
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", contentType)
	if inline {
		w.Header().Set("Content-Disposition", "inline")
	} else {
		safeName := strings.NewReplacer(`"`, "", "\\", "", "\r", "", "\n", "").Replace(name)
		w.Header().Set("Content-Disposition", `attachment; filename="`+safeName+`"`)
	}
	http.ServeContent(w, r, name, st.ModTime(), f)
}
