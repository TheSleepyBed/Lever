package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestChatConversationThinkingLevels(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"好","reasoning_content":"想"}}]}`))
	}))
	defer srv.Close()
	c := NewWithSettings(Settings{BaseURL: srv.URL + "/v1", Model: "m", Temperature: -1}, nil, nil)
	for _, level := range []string{"low", "medium", "high", "max", "off"} {
		res, err := c.ChatConversation(context.Background(), "sys",
			[]ConvMessage{{Role: "user", Content: "hi"}}, ConvOptions{Thinking: level})
		wantReasoning := "想"
		if level == "off" {
			wantReasoning = "" // off suppresses reasoning in the UI
		}
		if err != nil || res.Text != "好" || res.Reasoning != wantReasoning {
			t.Fatalf("%s: res=%+v err=%v", level, res, err)
		}
	}
	wantBudget := []float64{1024, 4096, 16384, 65536}
	for i, want := range wantBudget {
		kwargs := bodies[i]["chat_template_kwargs"].(map[string]any)
		if kwargs["thinking_budget"] != want || kwargs["enable_thinking"] != true {
			t.Fatalf("level %d kwargs=%v", i, kwargs)
		}
	}
	if bodies[3]["reasoning_effort"] != "max" {
		t.Fatalf("max reasoning_effort=%v", bodies[3]["reasoning_effort"])
	}
	off := bodies[4]["chat_template_kwargs"].(map[string]any)
	if off["enable_thinking"] != false || off["thinking_budget"] != float64(0) {
		t.Fatalf("off kwargs=%v", off)
	}
	if bodies[4]["reasoning_effort"] != "none" {
		t.Fatalf("off reasoning_effort=%v", bodies[4]["reasoning_effort"])
	}
	msgs := bodies[4]["messages"].([]any)
	last := msgs[len(msgs)-1].(map[string]any)
	if last["content"] != "hi /no_think" {
		t.Fatalf("off must append /no_think, got %v", last["content"])
	}
	if _, err := c.ChatConversation(context.Background(), "",
		[]ConvMessage{{Role: "user", Content: "hi"}}, ConvOptions{Thinking: "ultra"}); err == nil {
		t.Fatal("unknown level must error")
	}
}

func TestChatConversationRetriesPlainOn400(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if _, strict := body["chat_template_kwargs"]; strict {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"unknown field"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer srv.Close()
	c := NewWithSettings(Settings{BaseURL: srv.URL + "/v1", Model: "m", Temperature: -1}, nil, nil)
	res, err := c.ChatConversation(context.Background(), "",
		[]ConvMessage{{Role: "user", Content: "hi", Images: []string{"data:image/png;base64,AA=="}}},
		ConvOptions{Thinking: "high"})
	if err != nil || res.Text != "ok" || calls != 2 {
		t.Fatalf("res=%+v err=%v calls=%d", res, err, calls)
	}
}

func TestChatConversationEmitsRealStreamEvents(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"先拆\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"解问题\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":\"search_\",\"arguments\":\"{\\\"q\\\":\"}}]}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":\"web\",\"arguments\":\"\\\"x\\\"}\"}}]}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{\"content\":\"结论\"}}]}\n\n" +
				"data: [DONE]\n\n"))
	}))
	defer srv.Close()
	c := NewWithSettings(Settings{BaseURL: srv.URL + "/v1", Model: "m", Temperature: -1}, nil, nil)
	var events []ConvEvent
	res, err := c.ChatConversation(context.Background(), "",
		[]ConvMessage{{Role: "user", Content: "hi"}},
		ConvOptions{Thinking: "high", OnEvent: func(ev ConvEvent) { events = append(events, ev) }})
	if err != nil || res.Reasoning != "先拆解问题" || res.Text != "结论" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	var phases []string
	var reasoning, toolName string
	for _, ev := range events {
		if ev.Phase != "" && (len(phases) == 0 || phases[len(phases)-1] != ev.Phase) {
			phases = append(phases, ev.Phase)
		}
		if ev.Type == "reasoning_delta" {
			reasoning += ev.Delta
		}
		if ev.Type == "tool_call" {
			toolName = ev.ToolName
		}
	}
	want := "connecting,waiting_first_token,thinking,tool_call,answering"
	got := ""
	for i, p := range phases {
		if i > 0 {
			got += ","
		}
		got += p
	}
	if got != want || reasoning != "先拆解问题" || toolName != "search_web" {
		t.Fatalf("phases=%s reasoning=%q tool=%q events=%+v", got, reasoning, toolName, events)
	}
}
