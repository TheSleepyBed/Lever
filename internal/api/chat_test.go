package api

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"lever/internal/config"
	"lever/internal/obs"
	"lever/internal/provider"
)

// chatMockModel records the last request body and replies with
// reasoning + content, like a thinking local model.
func chatMockModel(t *testing.T, lastBody *map[string]any) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(lastBody)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"想一想\",\"content\":\"结论：\"}}]}\n\n" +
			"data: {\"choices\":[{\"delta\":{\"content\":\"先讨论再拍板\"},\"finish_reason\":\"stop\"}]}\n\n" +
			"data: [DONE]\n\n"))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func newChatServer(t *testing.T, modelURL string) (http.Handler, string, *Server) {
	t.Helper()
	dataDir := t.TempDir()
	cfg := &config.Config{}
	cfg.UI.Mode = "local"
	cfg.UI.Listen = "127.0.0.1:8787"
	llm := provider.NewWithSettings(provider.Settings{
		BaseURL: modelURL + "/v1", Model: "mock-model-1", Temperature: -1,
		RequestTimeoutMs: 5000,
	}, stubLogger{}, obs.NewMetrics())
	srv := New(cfg, nil, nil, llm, stubLogger{}, obs.NewMetrics(), obs.NewBus(), dataDir)
	srv.WithDeps(&Deps{Workspace: dataDir})
	return srv.Handler(), dataDir, srv
}

func TestChatDiscussRepliesInChatWithThinking(t *testing.T) {
	var last map[string]any
	mock := chatMockModel(t, &last)
	h, dataDir, _ := newChatServer(t, mock.URL)
	cookie := setupAndLogin(t, h, dataDir)

	body := `{"mode":"discuss","task_mode":false,"thinking":"high","deep_think":true,` +
		`"workspace":"/tmp/ws","messages":[` +
		`{"role":"user","content":"这个项目先聊聊"},` +
		`{"role":"assistant","content":"好"},` +
		`{"role":"user","content":"方案 A 还是 B？"}]}`
	rec := doReq(t, h, "POST", "/api/chat", body, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("discuss status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp["reply"] != "结论：先讨论再拍板" || resp["reasoning"] != "想一想" ||
		resp["thinking"] != "high" || resp["mode"] != "discuss" {
		t.Fatalf("unexpected reply: %v", resp)
	}
	if _, hasID := resp["id"]; hasID {
		t.Fatalf("discuss must not create a task: %v", resp)
	}
	if last["reasoning_effort"] != "high" {
		t.Fatalf("reasoning_effort=%v want high", last["reasoning_effort"])
	}
	kwargs, _ := last["chat_template_kwargs"].(map[string]any)
	if kwargs["enable_thinking"] != true || kwargs["thinking_budget"] != float64(16384) {
		t.Fatalf("chat_template_kwargs=%v", kwargs)
	}
	msgs, _ := last["messages"].([]any)
	if len(msgs) != 4 { // system + 3 turns of history
		t.Fatalf("history not forwarded: %d messages", len(msgs))
	}
	sys, _ := msgs[0].(map[string]any)["content"].(string)
	if !strings.Contains(sys, "讨论模式") || !strings.Contains(sys, "/tmp/ws") {
		t.Fatalf("system prompt missing mode/workspace: %s", sys)
	}
}

func TestChatDiscussThinkingOffAndBadLevel(t *testing.T) {
	var last map[string]any
	mock := chatMockModel(t, &last)
	h, dataDir, _ := newChatServer(t, mock.URL)
	cookie := setupAndLogin(t, h, dataDir)

	rec := doReq(t, h, "POST", "/api/chat",
		`{"mode":"discuss","thinking":"max","deep_think":false,"text":"hi"}`, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	kwargs, _ := last["chat_template_kwargs"].(map[string]any)
	if kwargs["enable_thinking"] != false {
		t.Fatalf("deep_think=false must disable thinking: %v", kwargs)
	}
	rec = doReq(t, h, "POST", "/api/chat",
		`{"mode":"discuss","thinking":"ultra","text":"hi"}`, cookie)
	if rec.Code != http.StatusBadRequest || errCode(t, rec) != "bad_thinking" {
		t.Fatalf("bad level: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestChatDiscussSmartSearchNotes(t *testing.T) {
	var last map[string]any
	mock := chatMockModel(t, &last)
	h, dataDir, srv := newChatServer(t, mock.URL)
	cookie := setupAndLogin(t, h, dataDir)

	// Search off: honest note, model told not to fake results.
	rec := doReq(t, h, "POST", "/api/chat",
		`{"mode":"discuss","smart_search":true,"text":"最新消息？"}`, cookie)
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if !strings.Contains(resp["search_note"].(string), "未启用") {
		t.Fatalf("search_note=%v", resp["search_note"])
	}
	// Search wired: results injected as untrusted reference.
	srv.deps.ChatSearch = func(ctx context.Context, q string) (string, error) {
		return "1. 标题\n   https://example.com\n   摘要", nil
	}
	rec = doReq(t, h, "POST", "/api/chat",
		`{"mode":"discuss","smart_search":true,"text":"最新消息？"}`, cookie)
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp["search_note"] != "已智能搜索" {
		t.Fatalf("search_note=%v", resp["search_note"])
	}
	msgs, _ := last["messages"].([]any)
	sys, _ := msgs[0].(map[string]any)["content"].(string)
	if !strings.Contains(sys, "https://example.com") || !strings.Contains(sys, "不可信") {
		t.Fatalf("search results not injected safely: %s", sys)
	}
}

func uploadFile(t *testing.T, h http.Handler, cookie *http.Cookie, name, contentType string, data []byte) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, _ := mw.CreateFormFile("file", name)
	_, _ = part.Write(data)
	_ = mw.Close()
	r := httptest.NewRequest("POST", "/api/chat/upload", &buf)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	r.Host = "127.0.0.1:8787"
	r.RemoteAddr = "127.0.0.1:54321"
	r.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	return rec.Code, resp
}

func TestChatUploadVideoAndImagePathPassed(t *testing.T) {
	var last map[string]any
	mock := chatMockModel(t, &last)
	h, dataDir, _ := newChatServer(t, mock.URL)
	cookie := setupAndLogin(t, h, dataDir)

	// Unauthenticated upload is rejected.
	code, _ := uploadFile(t, h, &http.Cookie{Name: "x", Value: "y"}, "a.mp4", "video/mp4", []byte("x"))
	if code == http.StatusCreated {
		t.Fatal("unauthenticated upload must not succeed")
	}
	code, resp := uploadFile(t, h, cookie, "录屏 demo.mp4", "video/mp4", []byte("fake-mp4"))
	if code != http.StatusCreated {
		t.Fatalf("upload status=%d resp=%v", code, resp)
	}
	att, _ := resp["attachment"].(map[string]any)
	if att["kind"] != "video" || att["id"] == "" || att["url"] == "" {
		t.Fatalf("attachment=%v", att)
	}
	path, _ := att["path"].(string)
	if !strings.HasPrefix(path, dataDir) {
		t.Fatalf("path not under dataDir: %s", path)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != "fake-mp4" {
		t.Fatalf("stored file wrong: %v %q", err, raw)
	}
	// Serve it back (video preview / range).
	rec := doReq(t, h, "GET", att["url"].(string), "", cookie)
	if rec.Code != http.StatusOK || rec.Body.String() != "fake-mp4" {
		t.Fatalf("serve attachment: %d %q", rec.Code, rec.Body.String())
	}
	// Path traversal id is rejected.
	rec = doReq(t, h, "GET", "/api/chat/files/..%2f..%2fetc", "", cookie)
	if rec.Code == http.StatusOK {
		t.Fatal("traversal id must not serve files")
	}
	// Discuss with the attachment: absolute path reaches the model,
	// and a forged path in the request is ignored/re-derived.
	body := `{"mode":"discuss","text":"看这个视频","attachments":[{"id":"` +
		att["id"].(string) + `","path":"/etc/passwd"}]}`
	rec = doReq(t, h, "POST", "/api/chat", body, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("discuss+att status=%d body=%s", rec.Code, rec.Body.String())
	}
	msgs, _ := last["messages"].([]any)
	user, _ := msgs[len(msgs)-1].(map[string]any)["content"].(string)
	if !strings.Contains(user, path) || strings.Contains(user, "/etc/passwd") {
		t.Fatalf("attachment path not passed safely: %s", user)
	}
	// Image uploads ride as multimodal parts.
	png := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 1, 2, 3}
	code, resp = uploadFile(t, h, cookie, "shot.png", "image/png", png)
	if code != http.StatusCreated {
		t.Fatalf("png upload %d %v", code, resp)
	}
	imgAtt, _ := resp["attachment"].(map[string]any)
	if imgAtt["kind"] != "image" {
		t.Fatalf("kind=%v", imgAtt["kind"])
	}
	body = `{"mode":"discuss","text":"看图","attachments":[{"id":"` + imgAtt["id"].(string) + `"}]}`
	rec = doReq(t, h, "POST", "/api/chat", body, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("discuss+img %d %s", rec.Code, rec.Body.String())
	}
	msgs, _ = last["messages"].([]any)
	parts, _ := msgs[len(msgs)-1].(map[string]any)["content"].([]any)
	foundImage := false
	for _, p := range parts {
		pm, _ := p.(map[string]any)
		if pm["type"] == "image_url" {
			url, _ := pm["image_url"].(map[string]any)["url"].(string)
			foundImage = strings.HasPrefix(url, "data:image/png;base64,")
		}
	}
	if !foundImage {
		t.Fatalf("image_url part missing: %v", parts)
	}
}

func TestChatMetaAndTaskModeNeedsTaskService(t *testing.T) {
	var last map[string]any
	mock := chatMockModel(t, &last)
	h, dataDir, _ := newChatServer(t, mock.URL)
	cookie := setupAndLogin(t, h, dataDir)

	rec := doReq(t, h, "GET", "/api/chat/meta", "", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("meta %d %s", rec.Code, rec.Body.String())
	}
	var meta map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &meta)
	if meta["model"] != "mock-model-1" {
		t.Fatalf("meta=%v", meta)
	}
	if levels, _ := meta["thinking_levels"].([]any); len(levels) != 4 {
		t.Fatalf("thinking_levels=%v", meta["thinking_levels"])
	}
	if ws, _ := meta["workspaces"].([]any); len(ws) == 0 {
		t.Fatalf("workspaces empty: %v", meta)
	}
	// Task mode still goes to the task service (nil here -> 503,
	// proving it did NOT fall through to discuss).
	rec = doReq(t, h, "POST", "/api/chat",
		`{"mode":"task","task_mode":true,"text":"做个工作流任务"}`, cookie)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("task mode status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Legacy body without mode keeps task behaviour.
	rec = doReq(t, h, "POST", "/api/chat", `{"objective":"旧调用"}`, cookie)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("legacy status=%d body=%s", rec.Code, rec.Body.String())
	}
}
