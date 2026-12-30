package gateway

import (
	"context"
	"fmt"
	"sort"
	"sync"

	"lever/internal/model/provider"
)

// DefaultModelID is the built-in model registered by New. Existing
// callers that pass no model selection keep hitting exactly this
// model, with the Task Engine lease, as before (ADR-0003).
const DefaultModelID = "default"

// Model is one registered model behind the gateway.
//
// LeaseDomain groups models that share one physical resource
// (e.g. the same local GPU / same upstream account): models in
// one domain serialize against each other up to MaxConcurrent,
// models in different domains may run concurrently. Empty domain
// defaults to the model ID (its own domain).
//
// MaxConcurrent <= 0 means 1. The default model's domain is
// backed by the injected Task Engine lease when one is wired, so
// its effective concurrency stays 1 regardless, preserving the
// historical single-model guarantee (including dsh/ACP traffic
// holding the same lease). Additional domains use an in-process
// counting semaphore.
type Model struct {
	ID            string
	Client        Client
	MaxConcurrent int
	LeaseDomain   string
}

// ModelInfo is the read-only registry view (no client handle).
type ModelInfo struct {
	ID            string
	MaxConcurrent int
	LeaseDomain   string
	Default       bool
	Settings      provider.Settings
}

// Selection is what a caller knows when it wants a model: an
// explicit ID wins; otherwise the Router may decide from task
// kind / node type. Empty everything = default model.
type Selection struct {
	ModelID  string
	TaskKind string // e.g. "chat", "dispatch", "llm-node"
	NodeType string // workflow node type, when applicable
}

// Router picks a model ID for a Selection. Implementations must
// return a registered ID or "" for the default model. This is
// the extension hook for future policy (local vs cloud API by
// task type, cost/latency routing, ...); no policy ships yet.
type Router interface {
	Route(sel Selection) string
}

type defaultRouter struct{}

func (defaultRouter) Route(sel Selection) string { return sel.ModelID }

// domain is one lease domain's concurrency gate.
type domain struct {
	sem      chan struct{} // nil when external (Task Engine lease)
	external bool
}

type registeredModel struct {
	model  Model
	domain *domain
}

// RegisterModel adds a model to the registry. Registering the
// default ID replaces the default model's client/limits (the
// domain stays the external-lease domain). Duplicate non-default
// IDs are an error: silently swapping a model under in-flight
// callers would break accounting and lease domains.
func (g *Gateway) RegisterModel(m Model) error {
	if m.ID == "" {
		return fmt.Errorf("model_not_configured: empty model id")
	}
	if m.Client == nil {
		return fmt.Errorf("model_not_configured: model %q has no client", m.ID)
	}
	if m.MaxConcurrent <= 0 {
		m.MaxConcurrent = 1
	}
	if m.LeaseDomain == "" {
		m.LeaseDomain = m.ID
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, exists := g.models[m.ID]; exists && m.ID != DefaultModelID {
		return fmt.Errorf("model_not_configured: model %q already registered", m.ID)
	}
	d := g.domains[m.LeaseDomain]
	if d == nil {
		d = &domain{}
		if m.ID == DefaultModelID {
			// The default domain is the historical global lease.
			d.external = true
		} else {
			d.sem = make(chan struct{}, m.MaxConcurrent)
		}
		g.domains[m.LeaseDomain] = d
	}
	g.models[m.ID] = &registeredModel{model: m, domain: d}
	if m.ID == DefaultModelID {
		g.client = m.Client
	}
	return nil
}

// SetRouter installs a routing policy hook (nil restores default).
func (g *Gateway) SetRouter(r Router) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r == nil {
		r = defaultRouter{}
	}
	g.router = r
}

// Models lists the registry, sorted by ID.
func (g *Gateway) Models() []ModelInfo {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]ModelInfo, 0, len(g.models))
	for id, rm := range g.models {
		out = append(out, ModelInfo{
			ID: id, MaxConcurrent: rm.model.MaxConcurrent,
			LeaseDomain: rm.model.LeaseDomain, Default: id == g.defaultID,
			Settings: rm.model.Client.Settings(),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// resolve maps a Selection (or bare ID) to a registered model.
func (g *Gateway) resolve(sel Selection) (*registeredModel, error) {
	g.mu.Lock()
	router := g.router
	g.mu.Unlock()
	id := sel.ModelID
	if router != nil {
		if routed := router.Route(sel); routed != "" {
			id = routed
		}
	}
	if id == "" {
		id = g.defaultID
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	rm, ok := g.models[id]
	if !ok {
		return nil, fmt.Errorf("model_not_configured: unknown model %q", id)
	}
	return rm, nil
}

// acquireDomain takes one slot in the model's lease domain.
// External (default) domain delegates to the Task Engine lease
// when wired; internal domains use a ctx-aware semaphore.
func (g *Gateway) acquireDomain(ctx context.Context, rm *registeredModel, holder string, onQueued func()) (func(), error) {
	if rm.domain.external {
		return g.leaseExternal(ctx, rm.model.ID, holder, onQueued)
	}
	if onQueued != nil {
		onQueued()
	}
	select {
	case rm.domain.sem <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-rm.domain.sem }) }, nil
	case <-ctx.Done():
		g.recordBusy(ctx, rm.model.ID, holder)
		return nil, fmt.Errorf("model_busy: %w", ctx.Err())
	}
}
