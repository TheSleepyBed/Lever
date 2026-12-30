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
		return nodekit.FailedWF(errcode.MemoryUnavailable, "记忆存储未就绪", ""), nil
	}
	switch node.Preset {
	case "memory_read":
		query := nodekit.StrIn(inputs, "query", "key", "topic")
		if path := nodekit.StrIn(inputs, "path"); path != "" {
			content, err := a.Memory.Read(path)
			if err != nil {
				return nodekit.FailedWF(errcode.MemoryReadFailed, err.Error(), ""), nil
			}
			return workflow.OKEnvelope("已读取记忆 "+path,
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
		return workflow.OKEnvelope(fmt.Sprintf("记忆片段 %d 条（约 %d token）", len(frags), tokens),
			map[string]any{"fragments": items, "content": nodekit.RenderMemoryInjection(frags)}, nil), nil
	case "memory_propose":
		text := nodekit.StrIn(inputs, "value", "content", "text")
		if text == "" {
			return nodekit.FailedWF(errcode.EmptyContent, "memory_propose 缺少 value/content", ""), nil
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
		return workflow.OKEnvelope(fmt.Sprintf("已生成 %d 条记忆候选，待确认", len(cands)),
			map[string]any{"candidates": ids}, nil), nil
	default:
		return nodekit.FailedWF(errcode.UnknownPreset, "未知 memory preset："+node.Preset, ""), nil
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
			"知识库未就绪（未接线或打开失败），知识节点不可用", ""), nil
	}
	store := h.deps.Knowledge
	wikiStore := h.deps.Wiki
	switch node.Preset {
	case "search", "":
		query := nodekit.FirstNonEmpty(
			nodekit.StrIn(inputs, "query", "objective", "goal", "question", "text"),
			nodekit.StrIn(node.Config, "query"), node.Goal)
		if strings.TrimSpace(query) == "" {
			return nodekit.FailedWF(errcode.MissingQuery, "知识检索节点缺少 query", "把问题绑定到 query"), nil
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
			fmt.Fprintf(&ctxBuilder, "[来源：%s（%s）]\n%s", hit.Title, hit.Source, hit.Text)
		}
		contextText := ctxBuilder.String()
		data := map[string]any{
			"hits": hitList, "context": contextText,
			"output": contextText, "text": contextText, "query": query,
		}
		summary := fmt.Sprintf("知识检索命中 %d 条", len(hits))
		if len(hits) == 0 {
			summary = "知识检索未命中：" + nodekit.TruncRunes(query, 60)
		}
		return workflow.OKEnvelope(nodekit.Summary(summary), data, nil), nil
	case "read":
		id := nodekit.FirstNonEmpty(
			nodekit.StrIn(inputs, "id", "doc_id", "wiki_id", "entry_id"),
			nodekit.StrIn(node.Config, "id", "doc_id", "wiki_id"))
		if id == "" {
			return nodekit.FailedWF(errcode.MissingID, "知识读取节点缺少 id（wiki 条目 id）", ""), nil
		}
		entry, ok := wikiStore.Get(id)
		if !ok {
			return nodekit.FailedWF(errcode.KnowledgeNotFound,
				"未找到 wiki 条目："+id+"（read 仅按 id 取 wiki 条目）", ""), nil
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
			nodekit.Summary("已读取知识条目："+entry.Title), data, nil), nil
	case "write_candidate":
		title := nodekit.CfgStr(node, inputs, "title")
		content := nodekit.FirstNonEmpty(
			nodekit.StrIn(inputs, "content", "text", "output", "objective"),
			nodekit.StrIn(node.Config, "content"))
		if strings.TrimSpace(title) == "" || strings.TrimSpace(content) == "" {
			return nodekit.FailedWF(errcode.MissingCandidate,
				"知识写入候选缺少 title/content", "在节点参数或上游绑定里提供"), nil
		}
		if !nodekit.ApprovedAttempt(node, inputs) {
			return nodekit.NeedsApprovalEnv(
				"知识写入候选需要审批："+nodekit.TruncRunes(title, 80),
				"批准后只生成候选，仍需在知识库里人工确认才成为条目"), nil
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
			return nodekit.FailedWF(errcode.KnowledgeProposeFailed, "知识候选提交失败："+err.Error(), ""), nil
		}
		data := map[string]any{
			"candidate_id": cand.ID, "id": cand.ID, "title": cand.Title,
			"category": cand.Category, "status": "candidate_pending",
			"output": cand.ID,
		}
		return workflow.OKEnvelope(
			nodekit.Summary("知识候选已提交待确认："+cand.Title), data, nil), nil
	default:
		return nodekit.FailedWF(errcode.UnknownPreset, "未知 knowledge preset："+node.Preset, ""), nil
	}
}

// Register returns this category's handler table entries.
func (h *Handlers) Register() map[workflow.NodeType]workflow.NodeHandler {
	return map[workflow.NodeType]workflow.NodeHandler{
		workflow.NodeMemory:    h.Memory,
		workflow.NodeKnowledge: h.Knowledge,
	}
}
