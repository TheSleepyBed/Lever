// Package gateway is the single entry point for every model
// request in Lever (Model Gateway, ADR-0002).
//
// Why: the single local model must serve one request at a time.
// Before the gateway, each caller remembered to take the lease
// itself (chat, llm nodes) or was already inside it (task
// executor, dsh/ACP), and token accounting / error classes were
// whatever each path happened to produce. Now:
//
//   - Chat / ChatConversation take the global lease themselves.
//   - ChatLeased / ChatConversationLeased are for callers already
//     holding the lease (task executor DirectChat fallback, and
//     conceptually the dsh/ACP path): they must NOT take it again
//     — the lease is not re-entrant and would deadlock against
//     itself. They still record usage, so gateway stats see the
//     occupancy.
//   - Probe / TestConnection are read-only: no lease, but counted.
//
// dsh/ACP note: sub-agent model traffic happens inside dsh, under
// the task lease the Task Engine already holds. The gateway
// cannot intercept those HTTP calls; NoteExternal records that
// occupancy (holder + duration) so stats and diagnostics stay
// truthful without double-acquiring.
package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"lever/internal/infrastructure/errcode"
	"lever/internal/model/provider"
	"lever/internal/observability/obs"
)

// Client is the provider surface the gateway needs.
type Client interface {
	Chat(ctx context.Context, system, user string, maxOut int) (string, error)
	ChatConversation(ctx context.Context, system string, msgs []provider.ConvMessage, opts provider.ConvOptions) (provider.ConvResult, error)
	Probe(ctx context.Context) map[string]any
	TestConnection(ctx context.Context) provider.TestResult
	Settings() provider.Settings
}

// LeaseAcquirer blocks until the global single-model lease is
// free and returns an idempotent release. Implemented by the
// Task Engine (task.Service.AcquireModelLease); nil = no lease
// configured (unit tests), calls proceed unleased.
type LeaseAcquirer func(ctx context.Context, holder string) (release func(), err error)

// ErrorClass is the gateway's unified error vocabulary.
type ErrorClass string

const (
	ClassNone          ErrorClass = ""
	ClassContextLong   ErrorClass = errcode.ContextTooLong
	ClassBusy          ErrorClass = errcode.ModelBusy
	ClassTimeout       ErrorClass = errcode.Timeout
	ClassCancelled     ErrorClass = errcode.Cancelled
	ClassNotConfigured ErrorClass = errcode.ModelNotConfigured
	ClassUpstream      ErrorClass = errcode.ModelError
)

// Classify maps an error to the unified class. Callers keep the
// original error for display; the class drives retry/UX.
func Classify(err error) ErrorClass {
	if err == nil {
		return ClassNone
	}
	if provider.IsContextTooLong(err) {
		return ClassContextLong
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ClassTimeout
	}
	if errors.Is(err, context.Canceled) {
		return ClassCancelled
	}
	if strings.Contains(err.Error(), "未配置") {
		return ClassNotConfigured
	}
	return ClassUpstream
}

// ModelStats is per-model accounting (ADR-0003).
type ModelStats struct {
	Calls            int64
	Probes           int64
	ExternalNotes    int64
	Errors           int64
	PromptTokens     int64
	CompletionTokens int64
	TotalDurationMs  int64
	LastHolder       string
	LastClass        ErrorClass
}

// Stats is a point-in-time accounting snapshot. The flat fields
// aggregate all models (historical shape); Models breaks the
// same numbers down per registered model.
type Stats struct {
	Models           map[string]ModelStats
	Calls            int64
	Probes           int64
	ExternalNotes    int64
	Errors           int64
	PromptTokens     int64
	CompletionTokens int64
	TotalDurationMs  int64
	LastHolder       string
	LastClass        ErrorClass
}

type Gateway struct {
	client  Client // default model's client (kept in sync by RegisterModel)
	acquire LeaseAcquirer

	// observer, when set, receives one obs.Record per model
	// request/probe/external occupancy (ADR-0010). It is called
	// outside mu and must not block (obs.Recorder.Add).
	observer func(obs.Record)

	mu        sync.Mutex
	stats     Stats
	models    map[string]*registeredModel
	domains   map[string]*domain
	defaultID string
	router    Router
}

func New(client Client, acquire LeaseAcquirer) *Gateway {
	g := &Gateway{client: client, acquire: acquire,
		models: map[string]*registeredModel{}, domains: map[string]*domain{},
		defaultID: DefaultModelID, router: defaultRouter{}}
	// One default model, concurrency 1, external lease domain:
	// behavior identical to the pre-registry gateway.
	_ = g.RegisterModel(Model{ID: DefaultModelID, Client: client, MaxConcurrent: 1})
	return g
}

// SetAcquirer wires the lease after construction (compose builds
// the gateway before the task service exists in some paths).
func (g *Gateway) SetAcquirer(a LeaseAcquirer) { g.acquire = a }

func (g *Gateway) Settings() provider.Settings { return g.client.Settings() }

// SetObserver wires the observability recorder feed. Nil (the
// default) records nothing beyond Stats, as before.
func (g *Gateway) SetObserver(fn func(obs.Record)) { g.observer = fn }

// observe emits one model record correlated by ctx's trace (task/
// workflow/node ids set by the caller chain) plus the holder label
// the gateway already accounts by. No new id is minted.
func (g *Gateway) observe(ctx context.Context, name, holder string, dur time.Duration, prompt, completion int, err error) {
	if g.observer == nil {
		return
	}
	tr, _ := obs.TraceFrom(ctx)
	tr = tr.Merge(obs.Trace{Holder: holder})
	rec := obs.Record{
		Kind: obs.KindModel, Name: name, Status: "ok",
		DurationMs:   dur.Milliseconds(),
		PromptTokens: int64(prompt), CompletionTokens: int64(completion),
		Trace: tr,
	}
	if err != nil {
		rec.Status = "failed"
		rec.ErrorCode = string(Classify(err))
	}
	g.observer(rec)
}

func (g *Gateway) record(modelID, holder string, dur time.Duration, prompt, completion int, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.stats.Calls++
	g.stats.PromptTokens += int64(prompt)
	g.stats.CompletionTokens += int64(completion)
	g.stats.TotalDurationMs += dur.Milliseconds()
	g.stats.LastHolder = holder
	g.stats.LastClass = Classify(err)
	if err != nil {
		g.stats.Errors++
	}
	if g.stats.Models == nil {
		g.stats.Models = map[string]ModelStats{}
	}
	ms := g.stats.Models[modelID]
	ms.Calls++
	ms.PromptTokens += int64(prompt)
	ms.CompletionTokens += int64(completion)
	ms.TotalDurationMs += dur.Milliseconds()
	ms.LastHolder = holder
	ms.LastClass = Classify(err)
	if err != nil {
		ms.Errors++
	}
	g.stats.Models[modelID] = ms
}

func (g *Gateway) recordBusy(ctx context.Context, modelID, holder string) {
	g.mu.Lock()
	g.stats.Errors++
	g.stats.LastHolder = holder
	g.stats.LastClass = ClassBusy
	if g.stats.Models == nil {
		g.stats.Models = map[string]ModelStats{}
	}
	ms := g.stats.Models[modelID]
	ms.Errors++
	ms.LastHolder = holder
	ms.LastClass = ClassBusy
	g.stats.Models[modelID] = ms
	g.mu.Unlock()
	g.observe(ctx, "busy", holder, 0, 0, 0, fmt.Errorf(errcode.ModelBusy))
}

func (g *Gateway) Stats() Stats {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := g.stats
	if g.stats.Models != nil {
		out.Models = make(map[string]ModelStats, len(g.stats.Models))
		for k, v := range g.stats.Models {
			out.Models[k] = v
		}
	}
	return out
}

// leaseExternal takes the Task Engine lease (default domain)
// unless no acquirer is configured.
func (g *Gateway) leaseExternal(ctx context.Context, modelID, holder string, onQueued func()) (func(), error) {
	if g.acquire == nil {
		return func() {}, nil
	}
	if onQueued != nil {
		onQueued()
	}
	release, err := g.acquire(ctx, holder)
	if err != nil {
		g.recordBusy(ctx, modelID, holder)
		return nil, fmt.Errorf("model_busy: %w", err)
	}
	return release, nil
}

// Chat runs one leased call on the default model.
func (g *Gateway) Chat(ctx context.Context, holder, system, user string, maxOut int) (string, error) {
	return g.ChatModel(ctx, Selection{}, holder, system, user, maxOut)
}

// ChatModel runs one leased call on the selected model
// (empty selection = default model, historical behavior).
func (g *Gateway) ChatModel(ctx context.Context, sel Selection, holder, system, user string, maxOut int) (string, error) {
	rm, err := g.resolve(sel)
	if err != nil {
		return "", err
	}
	release, err := g.acquireDomain(ctx, rm, holder, nil)
	if err != nil {
		return "", err
	}
	defer release()
	return g.chatLeased(ctx, rm, holder, system, user, maxOut)
}

// ChatLeased runs one call for a caller already holding the
// lease. It never acquires — see package comment (deadlock).
func (g *Gateway) ChatLeased(ctx context.Context, holder, system, user string, maxOut int) (string, error) {
	rm, err := g.resolve(Selection{})
	if err != nil {
		return "", err
	}
	return g.chatLeased(ctx, rm, holder, system, user, maxOut)
}

func (g *Gateway) chatLeased(ctx context.Context, rm *registeredModel, holder, system, user string, maxOut int) (string, error) {
	start := time.Now()
	out, err := rm.model.Client.Chat(ctx, system, user, maxOut)
	g.record(rm.model.ID, holder, time.Since(start), 0, 0, err)
	g.observe(ctx, "chat", holder, time.Since(start), 0, 0, err)
	return out, err
}

// ChatConversation runs one leased multi-turn call. onQueued
// fires before the lease wait (chat UI "queued" phase).
func (g *Gateway) ChatConversation(ctx context.Context, holder, system string, msgs []provider.ConvMessage, opts provider.ConvOptions, onQueued func()) (provider.ConvResult, error) {
	return g.ChatConversationModel(ctx, Selection{}, holder, system, msgs, opts, onQueued)
}

// ChatConversationModel is ChatConversation on the selected model.
func (g *Gateway) ChatConversationModel(ctx context.Context, sel Selection, holder, system string, msgs []provider.ConvMessage, opts provider.ConvOptions, onQueued func()) (provider.ConvResult, error) {
	rm, err := g.resolve(sel)
	if err != nil {
		return provider.ConvResult{}, err
	}
	release, err := g.acquireDomain(ctx, rm, holder, onQueued)
	if err != nil {
		return provider.ConvResult{}, err
	}
	defer release()
	return g.chatConversationLeased(ctx, rm, holder, system, msgs, opts)
}

// ChatConversationLeased: caller already holds the lease; a
// whole retry sequence (e.g. context-halving) stays inside one
// acquisition by calling this repeatedly.
func (g *Gateway) ChatConversationLeased(ctx context.Context, holder, system string, msgs []provider.ConvMessage, opts provider.ConvOptions) (provider.ConvResult, error) {
	rm, err := g.resolve(Selection{})
	if err != nil {
		return provider.ConvResult{}, err
	}
	return g.chatConversationLeased(ctx, rm, holder, system, msgs, opts)
}

func (g *Gateway) chatConversationLeased(ctx context.Context, rm *registeredModel, holder, system string, msgs []provider.ConvMessage, opts provider.ConvOptions) (provider.ConvResult, error) {
	start := time.Now()
	res, err := rm.model.Client.ChatConversation(ctx, system, msgs, opts)
	g.record(rm.model.ID, holder, time.Since(start), res.PromptTokens, res.CompletionTokens, err)
	g.observe(ctx, "chat_conversation", holder, time.Since(start), res.PromptTokens, res.CompletionTokens, err)
	return res, err
}

// Acquire exposes the lease for callers whose model work spans
// several gateway calls (chat context-halving retries). Prefer
// Chat/ChatConversation; this exists so such callers still go
// through the gateway instead of the Task Engine directly.
func (g *Gateway) Acquire(ctx context.Context, holder string, onQueued func()) (func(), error) {
	return g.AcquireModel(ctx, Selection{}, holder, onQueued)
}

// AcquireModel takes one slot in the selected model's lease domain.
func (g *Gateway) AcquireModel(ctx context.Context, sel Selection, holder string, onQueued func()) (func(), error) {
	rm, err := g.resolve(sel)
	if err != nil {
		return nil, err
	}
	return g.acquireDomain(ctx, rm, holder, onQueued)
}

// Probe is read-only: no lease, but counted.
func (g *Gateway) Probe(ctx context.Context) map[string]any {
	return g.ProbeModel(ctx, Selection{})
}

// ProbeModel is Probe on the selected model (read-only).
func (g *Gateway) ProbeModel(ctx context.Context, sel Selection) map[string]any {
	rm, err := g.resolve(sel)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	g.mu.Lock()
	g.stats.Probes++
	if g.stats.Models == nil {
		g.stats.Models = map[string]ModelStats{}
	}
	ms := g.stats.Models[rm.model.ID]
	ms.Probes++
	g.stats.Models[rm.model.ID] = ms
	g.mu.Unlock()
	start := time.Now()
	out := rm.model.Client.Probe(ctx)
	var perr error
	if ok, isBool := out["ok"].(bool); isBool && !ok {
		perr = fmt.Errorf("model_error: probe not ok")
	}
	g.observe(ctx, "probe", "", time.Since(start), 0, 0, perr)
	return out
}

// TestConnection is read-only: no lease, but counted.
func (g *Gateway) TestConnection(ctx context.Context) provider.TestResult {
	rm, err := g.resolve(Selection{})
	if err != nil {
		return provider.TestResult{OK: false, Error: err.Error()}
	}
	g.mu.Lock()
	g.stats.Probes++
	if g.stats.Models == nil {
		g.stats.Models = map[string]ModelStats{}
	}
	ms := g.stats.Models[rm.model.ID]
	ms.Probes++
	g.stats.Models[rm.model.ID] = ms
	g.mu.Unlock()
	start := time.Now()
	res := rm.model.Client.TestConnection(ctx)
	var terr error
	if !res.OK {
		terr = fmt.Errorf("model_error: %s", res.Error)
	}
	g.observe(ctx, "test_connection", "", time.Since(start), 0, 0, terr)
	return res
}

// NoteExternal records model occupancy the gateway cannot
// intercept (dsh/ACP sub-agent traffic under the task lease).
// It never acquires the lease.
func (g *Gateway) NoteExternal(holder string, dur time.Duration) {
	g.NoteExternalModel(DefaultModelID, holder, dur)
}

// NoteExternalModel records external occupancy against a model.
func (g *Gateway) NoteExternalModel(modelID, holder string, dur time.Duration) {
	g.mu.Lock()
	g.stats.ExternalNotes++
	g.stats.TotalDurationMs += dur.Milliseconds()
	g.stats.LastHolder = holder
	if g.stats.Models == nil {
		g.stats.Models = map[string]ModelStats{}
	}
	ms := g.stats.Models[modelID]
	ms.ExternalNotes++
	ms.TotalDurationMs += dur.Milliseconds()
	ms.LastHolder = holder
	g.stats.Models[modelID] = ms
	g.mu.Unlock()
	// Holder is the owning task's id on the dsh/ACP path
	// (collab passes t.ID), so the external occupancy joins the
	// task's chain by holder matching.
	g.observe(context.Background(), "external", holder, dur, 0, 0, nil)
}
