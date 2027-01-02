// Package knowledgenodes holds the memory and knowledge-base node handlers.
package knowledgenodes

import (
	"context"
	"fmt"
	"strings"

	"lever/internal/infrastructure/errcode"
	"lever/internal/workflow/handlers/nodekit"
	"lever/internal/workflow/workflow"
)

// Handlers is this category's node-handler set over the shared
// nodekit.Deps.
type Handlers struct {
	deps *nodekit.Deps
}

// New builds the category handler set over deps.
func New(deps *nodekit.Deps) *Handlers { return &Handlers{deps: deps} }

func (h *Handlers) Memory(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	a := h.deps
	if a.Memory == nil {
		return nodekit.FailedWF(errcode.MemoryUnavailable, "Memory store is not ready", ""), nil
	}
	switch node.Preset {
	case "memory_read":
		query := nodekit.StrIn(inputs, "query", "key", "topic")
		if path := nodekit.StrIn(inputs, "path"); path != "" {
			content, err := a.Memory.Read(path)
			if err != nil {
				return nodekit.FailedWF(errcode.MemoryReadFailed, err.Error(), ""), nil
			}
			return workflow.OKEnvelope("Read memory "+path,
				map[string]any{"path": path, "content": nodekit.TruncateStr(content, 32768)}, nil), nil
		}
		frags, tokens, err := a.Memory.Inject(nodekit.FirstNonEmpty(query, node.Goal), 1200)
		if err != nil {
			return nodekit.FailedWF(errcode.MemoryReadFailed, err.Error(), ""), nil
		}
		items := make([]any, 0, len(frags))
		for _, f := range frags {
			items = append(items, map[string]any{"path": f.Path, "text": f.Text, "tokens": f.Tokens})
		}
		return workflow.OKEnvelope(fmt.Sprintf("%d memory fragments (about %d tokens)", len(frags), tokens),
			map[string]any{"fragments": items, "content": nodekit.RenderMemoryInjection(frags)}, nil), nil
	case "memory_propose":
		text := nodekit.StrIn(inputs, "value", "content", "text")
		if text == "" {
			return nodekit.FailedWF(errcode.EmptyContent, "memory_propose is missing value/content", ""), nil
		}
		if key := nodekit.StrIn(inputs, "key"); key != "" {
			text = key + "：" + text
		}
		cands, err := a.Memory.Extract(text, "workflow:"+nodekit.StrIn(inputs, "_workflow_id")+"/"+node.ID)
		if err != nil {
			return nodekit.FailedWF(errcode.MemoryProposeFailed, err.Error(), ""), nil
		}
		ids := make([]any, 0, len(cands))
		for _, c := range cands {
			ids = append(ids, map[string]any{"id": c.ID, "status": string(c.Status), "category": c.Category})
		}
		return workflow.OKEnvelope(fmt.Sprintf("Generated %d memory candidates, pending confirmation", len(cands)),
			map[string]any{"candidates": ids}, nil), nil
	default:
		return nodekit.FailedWF(errcode.UnknownPreset, "Unknown memory preset: "+node.Preset, ""), nil
	}
}

// knowledgeNode serves the knowledge base:
//   - search: BM25(+embedding) retrieval; data.hits plus
//     data.context/output, a source-attributed concatenation ready
//     to feed a downstream llm node.
//   - read: one wiki entry by id.
//   - write_candidate: propose a wiki candidate for human
//     confirmation (L2, approval first); never writes directly.
func (h *Handlers) Knowledge(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	if h.deps == nil || h.deps.Knowledge == nil || h.deps.Wiki == nil {
		return nodekit.FailedWF(errcode.KnowledgeUnavailable,
			"Knowledge base is not ready (not wired or failed to open); knowledge nodes are unavailable", ""), nil
	}
	store := h.deps.Knowledge
	wikiStore := h.deps.Wiki
	switch node.Preset {
	case "search", "":
		query := nodekit.FirstNonEmpty(
			nodekit.StrIn(inputs, "query", "objective", "goal", "question", "text"),
			nodekit.StrIn(node.Config, "query"), node.Goal)
		if strings.TrimSpace(query) == "" {
			return nodekit.FailedWF(errcode.MissingQuery, "Knowledge search node is missing query", "Bind the question to query"), nil
		}
		topK := nodekit.IntIn(node.Config, "top_k")
		if topK <= 0 {
			topK = nodekit.IntIn(inputs, "top_k")
		}
		if topK <= 0 {
			topK = 5
		}
		hits := store.Search(query, topK)
		hitList := make([]any, 0, len(hits))
		var ctxBuilder strings.Builder
		for i, hit := range hits {
			hitList = append(hitList, map[string]any{
				"doc_id": hit.DocID, "title": hit.Title, "source": hit.Source,
				"chunk": hit.Chunk, "text": hit.Text, "score": hit.Score,
			})
			if i > 0 {
				ctxBuilder.WriteString("\n\n")
			}
			fmt.Fprintf(&ctxBuilder, "[Source: %s (%s)]\n%s", hit.Title, hit.Source, hit.Text)
		}
		contextText := ctxBuilder.String()
		data := map[string]any{
			"hits": hitList, "context": contextText,
			"output": contextText, "text": contextText, "query": query,
		}
		summary := fmt.Sprintf("Knowledge search hit %d entries", len(hits))
		if len(hits) == 0 {
			summary = "Knowledge search found nothing: " + nodekit.TruncRunes(query, 60)
		}
		return workflow.OKEnvelope(nodekit.Summary(summary), data, nil), nil
	case "read":
		id := nodekit.FirstNonEmpty(
			nodekit.StrIn(inputs, "id", "doc_id", "wiki_id", "entry_id"),
			nodekit.StrIn(node.Config, "id", "doc_id", "wiki_id"))
		if id == "" {
			return nodekit.FailedWF(errcode.MissingID, "Knowledge read node is missing id (wiki entry id)", ""), nil
		}
		entry, ok := wikiStore.Get(id)
		if !ok {
			return nodekit.FailedWF(errcode.KnowledgeNotFound,
				"Wiki entry not found: "+id+" (read fetches wiki entries by id only)", ""), nil
		}
		tags := make([]any, 0, len(entry.Tags))
		for _, t := range entry.Tags {
			tags = append(tags, t)
		}
		data := map[string]any{
			"id": entry.ID, "title": entry.Title, "category": entry.Category,
			"tags": tags, "content": entry.Content,
			"text": entry.Content, "output": entry.Content,
		}
		return workflow.OKEnvelope(
			nodekit.Summary("Read knowledge entry: "+entry.Title), data, nil), nil
	case "write_candidate":
		title := nodekit.CfgStr(node, inputs, "title")
		content := nodekit.FirstNonEmpty(
			nodekit.StrIn(inputs, "content", "text", "output", "objective"),
			nodekit.StrIn(node.Config, "content"))
		if strings.TrimSpace(title) == "" || strings.TrimSpace(content) == "" {
			return nodekit.FailedWF(errcode.MissingCandidate,
				"Knowledge-write candidate is missing title/content", "Provide them in node parameters or upstream bindings"), nil
		}
		if !nodekit.ApprovedAttempt(node, inputs) {
			return nodekit.NeedsApprovalEnv(
				"Knowledge-write candidate needs approval: "+nodekit.TruncRunes(title, 80),
				"Approval only creates a candidate; it still needs manual confirmation in the knowledge base to become an entry"), nil
		}
		category := nodekit.CfgStr(node, inputs, "category")
		tags := nodekit.StrList(node.Config["tags"])
		if len(tags) == 0 {
			tags = nodekit.StrList(inputs["tags"])
		}
		cand, err := wikiStore.Propose(&nodekit.WikiCandidate{
			Title: title, Content: content, Category: category, Tags: tags,
			Source: "workflow:" + nodekit.StrIn(inputs, "_workflow_id") + "/" + node.ID,
		})
		if err != nil {
			return nodekit.FailedWF(errcode.KnowledgeProposeFailed, "Submitting the knowledge candidate failed: "+err.Error(), ""), nil
		}
		data := map[string]any{
			"candidate_id": cand.ID, "id": cand.ID, "title": cand.Title,
			"category": cand.Category, "status": "candidate_pending",
			"output": cand.ID,
		}
		return workflow.OKEnvelope(
			nodekit.Summary("Knowledge candidate submitted, pending confirmation: "+cand.Title), data, nil), nil
	default:
		return nodekit.FailedWF(errcode.UnknownPreset, "Unknown knowledge preset: "+node.Preset, ""), nil
	}
}

// Register returns this category's handler table entries.
func (h *Handlers) Register() map[workflow.NodeType]workflow.NodeHandler {
	return map[workflow.NodeType]workflow.NodeHandler{
		workflow.NodeMemory:    h.Memory,
		workflow.NodeKnowledge: h.Knowledge,
	}
}
