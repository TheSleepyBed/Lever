// Package dsh is the dsh Runtime Adapter (ADR-0005): all
// dsh-specific assumptions (ACP event shapes, error codes, tool
// event rendering) are converted here to runtime types. The ACP
// client, profile patch, supervisor and discovery stay in
// internal/agent/{acp,daemon} behind this adapter.
package dsh

import (
	"context"
	"errors"
	"strings"

	"lever/internal/agent/acp"
	"lever/internal/agent/runtime"
	"lever/internal/infrastructure/errcode"
	"lever/internal/kernel"
)

type Adapter struct {
	Client      *acp.Client
	AvailableFn func() bool // discovery check; nil = client present
	Hooks       Hooks
}

func New(client *acp.Client, available func() bool) *Adapter {
	return &Adapter{Client: client, AvailableFn: available}
}

func (a *Adapter) Name() string { return "dsh" }

func (a *Adapter) Capabilities() runtime.Capabilities {
	return runtime.Capabilities{Tools: true, Streaming: true, Cancel: true, ModelSync: true, CapabilitySync: true}
}

func (a *Adapter) Available() bool {
	if a == nil || a.Client == nil {
		return false
	}
	return a.AvailableFn == nil || a.AvailableFn()
}

func (a *Adapter) Start(ctx context.Context) error {
	if a.Client == nil {
		return &runtime.Error{Code: errcode.RuntimeNotFound, Message: "dsh client not configured"}
	}
	return convertErr(a.Client.Start(ctx))
}

func (a *Adapter) Close() error {
	if a.Client == nil {
		return nil
	}
	return a.Client.Close()
}

func (a *Adapter) Cancel(sessionID string) {
	if a.Client != nil {
		a.Client.Cancel(sessionID)
	}
}

func (a *Adapter) Dispatch(ctx context.Context, req runtime.Request) (*runtime.Result, error) {
	if a.Client == nil {
		return nil, &runtime.Error{Code: errcode.RuntimeNotFound, Message: "dsh client not configured"}
	}
	var res *acp.Result
	var err error
	if req.Observe != nil {
		res, err = a.Client.RunTaskObserved(ctx, req.Cwd, req.Prompt, func(kind, text string) {
			req.Observe(runtime.Event{Kind: kind, Text: text})
		})
	} else {
		res, err = a.Client.RunTask(ctx, req.Cwd, req.Prompt)
	}
	if err != nil {
		return nil, convertErr(err)
	}
	if res == nil {
		return nil, nil
	}
	var toolCalls []kernel.ToolCall
	for _, act := range res.ToolCalls {
		name := act.Title
		if name == "" {
			name = act.Kind
		}
		toolCalls = append(toolCalls, kernel.ToolCall{Name: name})
	}
	return &runtime.Result{
		SessionID: res.SessionID, Text: res.Text, Reasoning: res.Reasoning,
		StopReason: res.StopReason, ToolCalls: toolCalls,
		Usage: runtime.Usage{
			InputTokens: res.Usage.InputTokens, OutputTokens: res.Usage.OutputTokens,
			TotalTokens: res.Usage.TotalTokens, ContextSize: res.Usage.ContextSize,
		},
	}, nil
}

// convertErr maps dsh/ACP codes onto kernel-neutral runtime codes
// and classifies transient failures (process death, tunnel/endpoint
// 429/5xx) here, so Task retry policy never parses dsh text.
func convertErr(err error) error {
	if err == nil {
		return nil
	}
	var ae *acp.Error
	if !errors.As(err, &ae) {
		return err
	}
	code := ae.Code
	switch code {
	case errcode.DSHNotFound:
		code = errcode.RuntimeNotFound
	case errcode.DSHExit:
		code = errcode.RuntimeExit
	}
	transient := code == errcode.RuntimeExit || code == errcode.Timeout
	if ae.Code == errcode.RPCError {
		msg := strings.ToLower(ae.Message)
		for _, m := range []string{"429", "500", "502", "503", "504", "524", "530", "timeout", "timed out", "connection"} {
			if strings.Contains(msg, m) {
				transient = true
				break
			}
		}
	}
	return &runtime.Error{Code: code, Message: ae.Message, Transient: transient}
}
