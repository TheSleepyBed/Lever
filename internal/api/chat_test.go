package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	appchat "lever/internal/app/chat"
	appsystem "lever/internal/app/system"
	apptasks "lever/internal/app/tasks"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"lever/internal/infrastructure/config"
	"lever/internal/model/gateway"
	"lever/internal/model/provider"
	"lever/internal/observability/obs"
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
	metrics := obs.NewMetrics()
	srv := New(Options{CFOrigin: cfg.UI.CFOrigin, WorkspaceDir: cfg.WorkspaceDir,
		HasWorkspace: true, Log: stubLogger{}, Metrics: metrics,
		Bus: obs.NewBus(), DataDir: dataDir})
	srv.WithServices(&Services{
		System: &appsystem.Service{Workspace: dataDir},
		Chat: &appchat.Service{
			DataDir: dataDir, Gateway: gateway.New(llm, nil),
			Tasks: &apptasks.Service{}, Metrics: metrics,
			SystemWorkspace: dataDir,
		},
	})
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
	if !strings.Contains(sys, "Discussion mode") || !strings.Contains(sys, "/tmp/ws") {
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
	srv.services.Chat.Search = func(ctx context.Context, q string) (string, error) {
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
	if !strings.Contains(sys, "https://example.com") || !strings.Contains(sys, "untrusted") {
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

// countImageParts counts image_url parts across model-bound messages
// and returns the per-message counts.
func countImageParts(msgs []any) (int, []int) {
	total := 0
	per := make([]int, len(msgs))
	for i, m := range msgs {
		parts, _ := m.(map[string]any)["content"].([]any)
		for _, p := range parts {
			if pm, _ := p.(map[string]any); pm["type"] == "image_url" {
				per[i]++
				total++
			}
		}
	}
	return total, per
}

func messagesText(msgs []any) string {
	var b strings.Builder
	for _, m := range msgs {
		switch c := m.(map[string]any)["content"].(type) {
		case string:
			b.WriteString(c)
		case []any:
			for _, p := range c {
				if pm, _ := p.(map[string]any); pm["type"] == "text" {
					b.WriteString(pm["text"].(string))
				}
			}
		}
		b.WriteString("\n")
	}
	return b.String()
}

// Historical images must not be re-sent as base64 every round (only
// the attachment text digest stays), past error notices stored as
// assistant turns are filtered out, and the last user turn inlines
// at most appchat.InlineImageCap images.
func TestChatDiscussHistoryImagesNotResentAndErrorTurnsFiltered(t *testing.T) {
	var last map[string]any
	mock := chatMockModel(t, &last)
	h, dataDir, _ := newChatServer(t, mock.URL)
	cookie := setupAndLogin(t, h, dataDir)

	png := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 1, 2, 3}
	code, resp := uploadFile(t, h, cookie, "shot.png", "image/png", png)
	if code != http.StatusCreated {
		t.Fatalf("png upload %d %v", code, resp)
	}
	imgID := resp["attachment"].(map[string]any)["id"].(string)

	// Image is in a history turn; two stored error notices follow.
	body := fmt.Sprintf(`{"mode":"discuss","messages":[`+
		`{"role":"user","content":"看这张图","attachments":[{"id":%q}]},`+
		`{"role":"assistant","content":"出错了：provider: HTTP 503"},`+
		`{"role":"assistant","content":"请求失败：timeout"},`+
		`{"role":"user","content":"继续刚才的问题"}]}`, imgID)
	rec := doReq(t, h, "POST", "/api/chat", body, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("discuss %d %s", rec.Code, rec.Body.String())
	}
	msgs, _ := last["messages"].([]any)
	if len(msgs) != 3 { // system + history user + current user
		t.Fatalf("error turns not filtered: %d messages %v", len(msgs), msgs)
	}
	if total, _ := countImageParts(msgs); total != 0 {
		t.Fatalf("history image re-sent: %d image parts", total)
	}
	text := messagesText(msgs)
	if strings.Contains(text, "出错了") || strings.Contains(text, "请求失败") {
		t.Fatalf("error notices leaked into prompt: %s", text)
	}
	if !strings.Contains(text, "shot.png") ||
		!strings.Contains(text, "Images from earlier turns were not resent") {
		t.Fatalf("history attachment digest/note missing: %s", text)
	}

	// Same image on the last user turn (x5) inlines, capped at 4,
	// and only in that last message.
	atts := strings.Repeat(fmt.Sprintf(`{"id":%q},`, imgID), 4) +
		fmt.Sprintf(`{"id":%q}`, imgID)
	body = fmt.Sprintf(`{"mode":"discuss","messages":[`+
		`{"role":"user","content":"旧图","attachments":[{"id":%q}]},`+
		`{"role":"assistant","content":"好"},`+
		`{"role":"user","content":"再看这些","attachments":[%s]}]}`, imgID, atts)
	rec = doReq(t, h, "POST", "/api/chat", body, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("discuss last-turn images %d %s", rec.Code, rec.Body.String())
	}
	msgs, _ = last["messages"].([]any)
	total, per := countImageParts(msgs)
	if total != appchat.InlineImageCap || per[len(per)-1] != appchat.InlineImageCap {
		t.Fatalf("image inline cap wrong: total=%d per=%v", total, per)
	}
}

// A context-too-long model error halves the history and retries
// (twice max) instead of surfacing as a hard chat error.
func TestChatDiscussContextTooLongHalvesHistory(t *testing.T) {
	var counts []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		msgs, _ := body["messages"].([]any)
		counts = append(counts, len(msgs))
		if len(msgs) > 3 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"This model's maximum context length is 8192 tokens"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"砍半后答上了\"},\"finish_reason\":\"stop\"}]}\n\n" +
			"data: [DONE]\n\n"))
	}))
	defer srv.Close()
	h, dataDir, _ := newChatServer(t, srv.URL)
	cookie := setupAndLogin(t, h, dataDir)

	var turns strings.Builder
	for i := 0; i < 7; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		fmt.Fprintf(&turns, `{"role":%q,"content":"第%d轮"},`, role, i)
	}
	body := `{"mode":"discuss","messages":[` + turns.String() +
		`{"role":"user","content":"最后的问题"}]}`
	rec := doReq(t, h, "POST", "/api/chat", body, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("halved retry must succeed: %d %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp["reply"] != "砍半后答上了" {
		t.Fatalf("reply=%v", resp["reply"])
	}
	// system+8 turns = 9, halved to 5, halved again to 3.
	if fmt.Sprint(counts) != "[9 5 3]" {
		t.Fatalf("message counts per attempt = %v, want [9 5 3]", counts)
	}
}

func TestChatDiscussStreamsDetectedState(t *testing.T) {
	var last map[string]any
	mock := chatMockModel(t, &last)
	h, dataDir, _ := newChatServer(t, mock.URL)
	cookie := setupAndLogin(t, h, dataDir)
	req := httptest.NewRequest("POST", "/api/chat",
		strings.NewReader(`{"mode":"discuss","thinking":"high","deep_think":true,"text":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Host = "127.0.0.1:8787"
	req.RemoteAddr = "127.0.0.1:54321"
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status=%d ct=%s body=%s", rec.Code, rec.Header().Get("Content-Type"), body)
	}
	for _, want := range []string{`"phase":"connecting"`, `"phase":"waiting_first_token"`,
		`"type":"reasoning_delta"`, `"delta":"想一想"`, `"type":"text_delta"`, `"type":"done"`,
		`"reply":"结论：先讨论再拍板"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("stream missing %s in %s", want, body)
		}
	}
	if strings.Index(body, "reasoning_delta") > strings.Index(body, `"type":"done"`) {
		t.Fatalf("reasoning delta must arrive before done: %s", body)
	}
}
