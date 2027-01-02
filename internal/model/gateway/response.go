package gateway

// Phase 4 layered-response surface: same lease/accounting
// as Chat/ChatConversation, returning kernel.ModelResponse
// (content / reasoning / tool calls / metadata / raw kept
// separate). The historical string/ConvResult methods stay
// for compatibility; new callers use these.

import (
	"context"
	"time"

	"lever/internal/kernel"
	"lever/internal/model/provider"
)

// responseClient is the optional provider capability for a
// layered single-turn response. Clients without it (test
// fakes) degrade to wrapping their plain text — the layers
// they never produced stay empty, nothing is invented.
type responseClient interface {
	ChatResponse(ctx context.Context, system, user string, maxOut int) (kernel.ModelResponse, error)
}

// ChatResponse runs one leased call on the default model.
func (g *Gateway) ChatResponse(ctx context.Context, holder, system, user string, maxOut int) (kernel.ModelResponse, error) {
	rm, err := g.resolve(Selection{})
	if err != nil {
		return kernel.ModelResponse{}, err
	}
	release, err := g.acquireDomain(ctx, rm, holder, nil)
	if err != nil {
		return kernel.ModelResponse{}, err
	}
	defer release()
	return g.chatResponseLeased(ctx, rm, holder, system, user, maxOut)
}

// ChatLeasedResponse: caller already holds the lease.
func (g *Gateway) ChatLeasedResponse(ctx context.Context, holder, system, user string, maxOut int) (kernel.ModelResponse, error) {
	rm, err := g.resolve(Selection{})
	if err != nil {
		return kernel.ModelResponse{}, err
	}
	return g.chatResponseLeased(ctx, rm, holder, system, user, maxOut)
}

func (g *Gateway) chatResponseLeased(ctx context.Context, rm *registeredModel, holder, system, user string, maxOut int) (kernel.ModelResponse, error) {
	start := time.Now()
	var resp kernel.ModelResponse
	var err error
	if rc, ok := rm.model.Client.(responseClient); ok {
		resp, err = rc.ChatResponse(ctx, system, user, maxOut)
	} else {
		var text string
		text, err = rm.model.Client.Chat(ctx, system, user, maxOut)
		resp = kernel.ModelResponse{Content: text}
	}
	g.record(rm.model.ID, holder, time.Since(start),
		resp.Metadata.PromptTokens, resp.Metadata.CompletionTokens, err)
	g.observe(ctx, "chat", holder, time.Since(start),
		resp.Metadata.PromptTokens, resp.Metadata.CompletionTokens, err)
	return *resp.Normalize(), err
}

// ChatConversationResponse is ChatConversation returning the
// layered response.
func (g *Gateway) ChatConversationResponse(ctx context.Context, holder, system string, msgs []provider.ConvMessage, opts provider.ConvOptions, onQueued func()) (kernel.ModelResponse, error) {
	res, err := g.ChatConversation(ctx, holder, system, msgs, opts, onQueued)
	return res.Response(), err
}

// ChatConversationLeasedResponse: caller already holds the lease.
func (g *Gateway) ChatConversationLeasedResponse(ctx context.Context, holder, system string, msgs []provider.ConvMessage, opts provider.ConvOptions) (kernel.ModelResponse, error) {
	res, err := g.ChatConversationLeased(ctx, holder, system, msgs, opts)
	return res.Response(), err
}
