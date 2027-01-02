package chat

import (
	"context"
	"fmt"

	"lever/internal/kernel"
	"lever/internal/model/gateway"
	"lever/internal/model/provider"
)

// DirectChat is the provider-direct fallback for main chat when
// dsh is unavailable (M9: moved out of compose, which only
// wires it into the task executor). Every call still goes
// through the Model Gateway lease (ADR-0002); Settings is read
// fresh per call so settings-page changes apply without
// restart, exactly as the compose closures read them.
type DirectChat struct {
	Gateway  *gateway.Gateway
	Settings func() provider.Settings
}

func (d *DirectChat) settings() (provider.Settings, error) {
	cur := d.Settings()
	if cur.BaseURL == "" || cur.Model == "" {
		return cur, fmt.Errorf("模型 API 未配置完整（设置页填 base_url/model_name）")
	}
	return cur, nil
}

// Chat is the non-streaming direct call.
func (d *DirectChat) Chat(ctx context.Context, system, user string) (string, error) {
	cur, err := d.settings()
	if err != nil {
		return "", err
	}
	return d.Gateway.ChatLeased(ctx, "direct-chat", system, user, cur.MaxOutputTokens)
}

// ChatStream is Chat with a live sink: text deltas as
// "message", reasoning deltas as "thought", tool calls as
// "tool" lines — the mapping the task executor's stream
// consumer expects.
func (d *DirectChat) ChatStream(ctx context.Context, system, user string,
	sink func(kind, text string)) (string, error) {
	cur, err := d.settings()
	if err != nil {
		return "", err
	}
	res, err := d.Gateway.ChatConversationLeased(ctx, "direct-chat", system,
		[]provider.ConvMessage{{Role: "user", Content: user}},
		provider.ConvOptions{Thinking: "medium", MaxOut: cur.MaxOutputTokens,
			OnEvent: func(ev provider.ConvEvent) {
				if sink == nil {
					return
				}
				switch ev.Type {
				case "text_delta":
					sink("message", ev.Delta)
				case "reasoning_delta":
					sink("thought", ev.Delta)
				case "tool_call":
					if ev.ToolName != "" {
						sink("tool", "工具："+ev.ToolName+"\n")
					}
				}
			}})
	return res.Text, err
}

// ChatResponse is the layered direct call (Phase 4): the
// executor gets content/reasoning/tool calls/metadata
// separate, while the sink still receives kind-tagged
// stream deltas (message|thought|tool-name) for the task
// centre. Tool argument fragments never reach the sink.
func (d *DirectChat) ChatResponse(ctx context.Context, system, user string,
	sink func(kind, text string)) (kernel.ModelResponse, error) {
	cur, err := d.settings()
	if err != nil {
		return kernel.ModelResponse{}, err
	}
	res, err := d.Gateway.ChatConversationLeased(ctx, "direct-chat", system,
		[]provider.ConvMessage{{Role: "user", Content: user}},
		provider.ConvOptions{Thinking: "medium", MaxOut: cur.MaxOutputTokens,
			OnEvent: func(ev provider.ConvEvent) {
				if sink == nil {
					return
				}
				switch ev.Type {
				case "text_delta":
					sink("message", ev.Delta)
				case "reasoning_delta":
					sink("thought", ev.Delta)
				case "tool_call":
					if ev.ToolName != "" {
						sink("tool", "工具："+ev.ToolName+"\n")
					}
				}
			}})
	return res.Response(), err
}
