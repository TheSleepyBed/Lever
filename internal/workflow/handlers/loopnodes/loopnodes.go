// Package loopnodes holds the loop/condition-loop container node handlers.
package loopnodes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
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

const maxLoopIterations = 100

func loopBatchHash(node workflow.Node, inputs map[string]any, rounds int, items []any, condMode, cond string) string {
	cfg := map[string]any{}
	for k, v := range node.Config {
		if k != "approved" {
			cfg[k] = v
		}
	}
	relevant := map[string]any{}
	for k, v := range inputs {
		if k == "_approved" || k == "_workflow_id" || k == "_parent_task_id" {
			continue
		}
		relevant[k] = v
	}
	raw, _ := json.Marshal(struct {
		Config   map[string]any `json:"config"`
		Inputs   map[string]any `json:"inputs"`
		Rounds   int            `json:"rounds"`
		Items    []any          `json:"items"`
		CondMode string         `json:"cond_mode"`
		Cond     string         `json:"cond"`
	}{cfg, relevant, rounds, items, condMode, cond})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (h *Handlers) loopProgressKey(node workflow.Node, inputs map[string]any, batchHash string) string {
	wfID := nodekit.StrIn(inputs, "_workflow_id")
	if wfID == "" {
		wfID = "direct"
	}
	return wfID + ":" + node.ID + ":" + batchHash
}

// collectRoundItems extracts structured data.items from a round:
// dispatch puts sub-agent envelope data under envelope_data, other
// nodes may emit data.items directly; raw/output JSON is parsed as
// fallback ({"items":[...]} or bare array). Deterministic merge
// downstream needs the real items, not truncated summary text.
func CollectRoundItems(res *workflow.RunResult) []any {
	ids := make([]string, 0, len(res.Results))
	for id, env := range res.Results {
		if env != nil {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	var out []any
	for _, id := range ids {
		env := res.Results[id]
		if items := nodekit.ItemsFromData(env.Data); len(items) > 0 {
			out = append(out, items...)
			continue
		}
		for _, k := range []string{"raw", "output"} {
			if txt, ok := env.Data[k].(string); ok {
				if items := nodekit.ParseItemsJSON(txt); len(items) > 0 {
					out = append(out, items...)
					break
				}
			}
		}
	}
	return out
}

// evalLoopCondition: forms "contains:X", "not_contains:X",
// "status_ok", "status_failed". Bare text means contains.
func evalLoopCondition(cond, status, text string) bool {
	cond = strings.TrimSpace(cond)
	switch {
	case cond == "":
		return false
	case cond == "status_ok":
		return status == string(workflow.RunCompleted)
	case cond == "status_failed":
		return status == string(workflow.RunFailed)
	case strings.HasPrefix(cond, "contains:"):
		return strings.Contains(text, strings.TrimSpace(cond[len("contains:"):]))
	case strings.HasPrefix(cond, "not_contains:"):
		return !strings.Contains(text, strings.TrimSpace(cond[len("not_contains:"):]))
	default:
		return strings.Contains(text, cond)
	}
}

func (h *Handlers) runLoop(ctx context.Context, node workflow.Node, inputs map[string]any,
	rounds int, items []any, condMode, cond string) (*workflow.Envelope, error) {
	a := h.deps
	depth := 0
	if v, ok := nodekit.NumIn(inputs, "_loop_depth"); ok {
		depth = int(v)
	}
	if depth >= nodekit.MaxLoopDepth {
		return nodekit.FailedWF(errcode.LoopTooDeep, fmt.Sprintf("Loop nesting exceeds %d levels", nodekit.MaxLoopDepth), ""), nil
	}
	sub, err := nodekit.SubgraphWorkflow(node)
	if err != nil {
		return nodekit.FailedWF(errcode.BadSubgraph, err.Error(), "Double-click the container node to edit the subgraph"), nil
	}
	if a == nil || a.InnerExecutor() == nil {
		return nodekit.FailedWF(errcode.ExecutorUnavailable, "Executor is not ready", ""), nil
	}
	approved := nodekit.BoolIn(node.Config, "approved") || nodekit.BoolIn(inputs, "_approved")
	batchHash := loopBatchHash(node, inputs, rounds, items, condMode, cond)
	progressKey := h.loopProgressKey(node, inputs, batchHash)
	progress := h.deps.LoadLoopProgress(progressKey)
	startRound := 0
	var summaries []string
	var collectedItems []any
	if progress != nil && progress.Completed > 0 && progress.Completed <= rounds {
		startRound = progress.Completed
		summaries = progress.Summaries
		collectedItems = progress.Items
	}

	// Per-round, per-inner-node permission scan BEFORE any round
	// runs: denied (readonly/L4) fails outright even if the
	// container was approved; approval needs suspend with the
	// full batch scope on the card. Batch approval is bound to
	// batchHash (all rounds' inputs) via the scheduler's content
	// hash plus this progress key — changed items hash
	// differently and re-card.
	if denied, needs := h.deps.ScanInnerPolicy(sub, rounds, items, inputs, depth, startRound, approved); denied != nil {
		return denied, nil
	} else if len(needs) > 0 && !approved {
		h.deps.SaveLoopProgress(progressKey, &nodekit.LoopProgressRecord{
			Completed: startRound, Summaries: summaries, Items: collectedItems})
		shown := needs
		if len(shown) > 20 {
			shown = shown[:20]
		}
		var lines []string
		for _, nd := range shown {
			reason := nd.ReasonEN
			if reason == "" {
				reason = nd.Reason
			}
			lines = append(lines, fmt.Sprintf("Round %d node %s: %s", nd.Round, nd.NodeID, reason))
		}
		env := workflow.ApprovalEnvelope(
			fmt.Sprintf("Loop batch approval: %d rounds total (%d completed rounds skipped), %d inner actions need approval. Approval covers all round inputs below (batch %s...):\n%s",
				rounds, startRound, len(needs), batchHash[:12], strings.Join(lines, "\n")),
			"Approve the container node in the approval centre and re-run; completed rounds are not replayed, and changed inputs re-card")
		env.Data = map[string]any{
			"error_code": errcode.NeedsApproval, "batch_hash": batchHash,
			"rounds": rounds, "completed_rounds": startRound,
			"inner_needs": needs, "summaries": summaries, "items": collectedItems,
		}
		return env, nil
	}

	hasModelNode := false
	for _, n := range sub.Nodes {
		if n.IsModelNode() {
			hasModelNode = true
			break
		}
	}
	stopped := "rounds_done"
	ran := startRound
	lastStatus := ""
	conditionHit := false
	for i := startRound; i < rounds; i++ {
		if err := ctx.Err(); err != nil {
			h.deps.SaveLoopProgress(progressKey, &nodekit.LoopProgressRecord{
				Completed: i, Summaries: summaries, Items: collectedItems})
			return nil, err
		}
		// Re-check the resource gate every round (P2-3): a loop
		// admitted while resources were healthy must not keep
		// dispatching model rounds after the gate turns danger.
		// Progress is kept so a re-run resumes at this round.
		if hasModelNode {
			if ok, reason := a.DispatchGateOK(); !ok {
				h.deps.SaveLoopProgress(progressKey, &nodekit.LoopProgressRecord{
					Completed: i, Summaries: summaries, Items: collectedItems})
				return nodekit.FailedWF(errcode.ResourceDanger,
					fmt.Sprintf("Resource gate paused: round %d did not execute (%s)", i+1, reason),
					"Re-run the container after resources recover; completed rounds are not replayed"), nil
			}
		}
		inject := nodekit.LoopInject(i, items, inputs, depth)
		// Re-judge this round right before running it: the mode
		// may have changed since the batch scan/approval (e.g.
		// switched to readonly — approval must not override it).
		for _, n := range sub.Nodes {
			dec := h.deps.InnerNodeDecision(n, inject)
			verdict, _ := nodekit.Gate(dec, nodekit.GateOptions{
				AutoMaxLevel: -1, Approved: approved})
			if verdict == nodekit.VerdictDeny {
				h.deps.SaveLoopProgress(progressKey, &nodekit.LoopProgressRecord{
					Completed: i, Summaries: summaries, Items: collectedItems})
				return nodekit.FailedWF(errcode.PolicyDenied, dec.ModelReason(), ""), nil
			}
			if verdict == nodekit.VerdictNeedApproval {
				h.deps.SaveLoopProgress(progressKey, &nodekit.LoopProgressRecord{
					Completed: i, Summaries: summaries, Items: collectedItems})
				env := workflow.ApprovalEnvelope(
					fmt.Sprintf("Loop round %d subgraph node %s needs approval: %s", i+1, n.ID, dec.ModelReason()),
					"Approve the container node in the approval centre and re-run; completed rounds are not replayed")
				env.Data = map[string]any{
					"error_code": errcode.NeedsApproval, "batch_hash": batchHash,
					"inner_node": n.ID, "round": i + 1,
					"completed_rounds": i, "summaries": summaries, "items": collectedItems,
				}
				return env, nil
			}
		}
		cloned := nodekit.CloneSubgraph(sub, inject)
		// Namespace inner workflow id by container+batch+round so
		// the persistent side-effect store dedups a re-run of the
		// same round (same inputs) but never across rounds or
		// different batches.
		cloned.ID = fmt.Sprintf("subgraph_%s_%s_r%d", node.ID, batchHash[:16], i+1)
		opts := workflow.RunOptions{}
		if approved {
			opts.ApprovedNodes = map[string]bool{}
			for j := range cloned.Nodes {
				if cloned.Nodes[j].Config == nil {
					cloned.Nodes[j].Config = map[string]any{}
				}
				cloned.Nodes[j].Config["approved"] = true
				if cloned.Nodes[j].Type == workflow.NodeApproval {
					opts.ApprovedNodes[cloned.Nodes[j].ID] = true
				}
			}
		} else {
			for j := range cloned.Nodes {
				delete(cloned.Nodes[j].Config, "approved")
			}
		}
		res, err := a.InnerExecutor().Run(ctx, cloned, opts)
		if err != nil {
			h.deps.SaveLoopProgress(progressKey, &nodekit.LoopProgressRecord{
				Completed: i, Summaries: summaries, Items: collectedItems})
			return nodekit.FailedWF(errcode.LoopFailed, fmt.Sprintf("Round %d subgraph failed: %s", i+1, err), ""), nil
		}
		ran++
		itemsBefore := collectedItems
		collectedItems = append(collectedItems, CollectRoundItems(res)...)
		status, text := nodekit.IterationSummary(res)
		summaries = append(summaries, fmt.Sprintf("Round %d [%s] %s", i+1, status, nodekit.TruncateStr(text, 8000)))
		if res.Status == workflow.RunWaitingApproval {
			// This round did not complete: progress stays at i
			// so the approved re-run redoes only this round
			// (inner committed nodes dedup via side-effect
			// records), never earlier rounds.
			h.deps.SaveLoopProgress(progressKey, &nodekit.LoopProgressRecord{
				Completed: i, Summaries: summaries[:len(summaries)-1],
				Items: itemsBefore})
			env := workflow.ApprovalEnvelope(
				fmt.Sprintf("Loop round %d subgraph is waiting for approval (node %s)", i+1, res.WaitingNode),
				"Handle it in the approval centre and re-run the container; completed rounds are not replayed")
			env.Data = map[string]any{"iterations": ran, "summaries": summaries,
				"items": collectedItems, "batch_hash": batchHash, "completed_rounds": i}
			return env, nil
		}
		roundOK := res.Status == workflow.RunCompleted
		if roundOK {
			h.deps.SaveLoopProgress(progressKey, &nodekit.LoopProgressRecord{
				Completed: i + 1, Summaries: summaries, Items: collectedItems})
		}
		lastStatus = string(res.Status)
		// Unknown/cancelled outrank the condition: a round whose
		// outcome is unknown must never read as condition_met just
		// because its partial text matched (P2-1).
		if res.Status == workflow.RunUnknown || res.Status == workflow.RunCancelled {
			stopped = "subgraph_" + string(res.Status)
			break
		}
		if condMode != "" {
			conditionHit = evalLoopCondition(cond, status, text)
			if condMode == "until" && conditionHit {
				stopped = "condition_met"
				break
			}
			if condMode == "while" && !conditionHit {
				stopped = "condition_lost"
				break
			}
		}
		if res.Status == workflow.RunFailed && condMode == "" {
			stopped = "subgraph_failed"
			break
		}
	}
	if ran == rounds && condMode != "" && stopped == "rounds_done" {
		stopped = "max_iterations"
	}
	summary := fmt.Sprintf("Loop container completed %d rounds (%s)", ran, stopped)
	switch {
	case condMode == "until" && stopped == "max_iterations":
		summary = fmt.Sprintf("Loop container hit the %d-round cap and the until condition is still unmet", ran)
	case condMode == "while" && stopped == "max_iterations":
		// Explicit semantics: while ran the full cap with the
		// condition still holding — it did not exit naturally.
		summary = fmt.Sprintf("Loop container hit the %d-round cap (while condition still holds; it did not exit naturally)", ran)
	}
	if len(summaries) > 0 {
		summary += ": " + nodekit.TruncateStr(summaries[len(summaries)-1], 200)
	}
	data := map[string]any{
		"iterations": ran, "stopped_reason": stopped, "summaries": summaries, "items": collectedItems,
		"prompt_stack": nodekit.PromptStackIn(inputs), "batch_hash": batchHash,
		"resumed_from_round": startRound,
	}
	if condMode != "" {
		data["condition_mode"] = condMode
		data["condition_hit_last_round"] = conditionHit
		data["last_round_status"] = lastStatus
	}
	// Failure determination (P2-1): reaching max_iterations with
	// an unmet until condition is a failure, not a success, and a
	// failed last round never reads as ok — except an until loop
	// whose condition explicitly waits for failure
	// (status_failed), where the failed round is the goal.
	// Progress is kept so a re-run skips completed rounds.
	failCode := ""
	switch {
	case stopped == "subgraph_failed" || strings.HasPrefix(stopped, "subgraph_unknown") ||
		strings.HasPrefix(stopped, "subgraph_cancelled"):
		failCode = stopped
	case condMode == "until" && stopped == "max_iterations":
		failCode = errcode.ConditionNotMet
	case lastStatus == string(workflow.RunFailed) &&
		!(condMode == "until" && stopped == "condition_met" &&
			strings.TrimSpace(cond) == "status_failed"):
		failCode = errcode.SubgraphFailed
	}
	if failCode != "" {
		data["error_code"] = failCode
		env := workflow.FailedEnvelope(summary, "See the failed round's reason in summaries, fix it and re-run the container (completed rounds are not replayed)")
		env.Data = data
		return env, nil
	}
	// Success: clear progress so an intentional identical re-run
	// executes again.
	h.deps.SaveLoopProgress(progressKey, nil)
	return workflow.OKEnvelope(summary, data, nil), nil
}

// loopItems normalizes a loop/each item source. Besides plain
// []any lists it accepts file_walk's []map[string]any entries
// ({{walk.data.entries}} keeps its type through whole-string
// bindings) and []string. When config.extensions is set
// (e.g. [".mp4", ".mkv"]), only matching files survive:
// directories and other extensions are dropped and map entries
// collapse to their path string, so {{_item}} is the file path.
// Without extensions, items pass through untouched.
func loopItems(raw any, extensions []string) []any {
	var list []any
	switch t := raw.(type) {
	case []any:
		list = t
	case []map[string]any:
		for _, m := range t {
			list = append(list, m)
		}
	case []string:
		for _, v := range t {
			list = append(list, v)
		}
	default:
		return nil
	}
	if len(extensions) == 0 {
		return list
	}
	want := map[string]bool{}
	for _, e := range extensions {
		e = strings.ToLower(strings.TrimSpace(e))
		if e == "" {
			continue
		}
		if !strings.HasPrefix(e, ".") {
			e = "." + e
		}
		want[e] = true
	}
	var out []any
	for _, item := range list {
		path := ""
		switch t := item.(type) {
		case string:
			path = t
		case map[string]any:
			if isDir, _ := t["is_dir"].(bool); isDir {
				continue
			}
			path, _ = t["path"].(string)
		}
		if path == "" || !want[strings.ToLower(filepath.Ext(path))] {
			continue
		}
		out = append(out, path)
	}
	return out
}

// loopExtensions reads config.extensions (list of ".mp4"-style
// suffixes, dot optional) for loop/each filtering.
func loopExtensions(node workflow.Node, inputs map[string]any) []string {
	for _, raw := range []any{node.Config["extensions"], inputs["extensions"]} {
		var out []string
		switch t := raw.(type) {
		case []any:
			for _, v := range t {
				if s, ok := v.(string); ok {
					out = append(out, s)
				}
			}
		case []string:
			out = t
		case string:
			for _, part := range strings.FieldsFunc(t, func(r rune) bool {
				return r == ',' || r == ' ' || r == ';'
			}) {
				out = append(out, part)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return nil
}

func (h *Handlers) Loop(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	if node.Preset == "each" {
		extensions := loopExtensions(node, inputs)
		var items []any
		// Presence decides the source, not non-emptiness: an
		// items list that filters to zero must report empty,
		// never fall through to objective lines (the goal text
		// would become a bogus item).
		if _, present := node.Config["items"]; present {
			items = loopItems(node.Config["items"], extensions)
		} else if _, present := inputs["items"]; present {
			items = loopItems(inputs["items"], extensions)
		} else {
			obj := nodekit.FirstNonEmpty(nodekit.StrIn(node.Config, "items"), nodekit.StrIn(inputs, "objective"), node.Goal)
			for _, line := range strings.Split(obj, "\n") {
				if line = strings.TrimSpace(line); line != "" {
					items = append(items, line)
				}
			}
			if len(extensions) > 0 {
				items = loopItems(items, extensions)
			}
		}
		if len(items) == 0 {
			if len(extensions) > 0 {
				return nodekit.FailedWF(errcode.EmptyItems,
					"Each-loop has no files matching the extensions ("+strings.Join(extensions, " ")+")",
					"Check the folder path and file extensions"), nil
			}
			return nodekit.FailedWF(errcode.EmptyItems, "Each-loop has no list (config.items or one item per line)", ""), nil
		}
		if len(items) > maxLoopIterations {
			return nodekit.FailedWF(errcode.TooManyItems, fmt.Sprintf("List has %d items, over the %d limit", len(items), maxLoopIterations), ""), nil
		}
		// batch_size>1 groups items into chunks of at most
		// batch_size per round (e.g. one disposable sub-agent
		// per 4 videos); _item renders as a JSON array.
		if bs := nodekit.IntIn(node.Config, "batch_size"); bs > 1 {
			var chunks []any
			for i := 0; i < len(items); i += bs {
				end := i + bs
				if end > len(items) {
					end = len(items)
				}
				chunks = append(chunks, items[i:end])
			}
			items = chunks
		}
		return h.runLoop(ctx, node, inputs, len(items), items, "", "")
	}
	count := 0
	if v, ok := nodekit.NumIn(node.Config, "count", "iterations"); ok {
		count = int(v)
	} else if v, ok := nodekit.NumIn(inputs, "count", "iterations"); ok {
		count = int(v)
	} else if v, err := strconv.Atoi(strings.TrimSpace(nodekit.FirstNonEmpty(nodekit.StrIn(inputs, "objective"), node.Goal))); err == nil {
		count = v
	}
	if count <= 0 || count > maxLoopIterations {
		return nodekit.FailedWF(errcode.BadCount, fmt.Sprintf("Loop count %d is out of range [1,%d]", count, maxLoopIterations), "Fill in the count in the node parameters"), nil
	}
	return h.runLoop(ctx, node, inputs, count, nil, "", "")
}

func (h *Handlers) ConditionLoop(ctx context.Context, node workflow.Node, inputs map[string]any) (*workflow.Envelope, error) {
	mode := node.Preset
	if mode != "while" {
		mode = "until"
	}
	cond := nodekit.FirstNonEmpty(nodekit.StrIn(node.Config, "condition"), nodekit.StrIn(inputs, "condition"))
	if cond == "" {
		if v := nodekit.StrIn(node.Config, "until_contains"); v != "" {
			cond, mode = "contains:"+v, "until"
		} else if v := nodekit.StrIn(node.Config, "while_contains"); v != "" {
			cond, mode = "contains:"+v, "while"
		} else {
			cond = strings.TrimSpace(nodekit.FirstNonEmpty(nodekit.StrIn(inputs, "objective"), node.Goal))
		}
	}
	if cond == "" {
		return nodekit.FailedWF(errcode.MissingCondition, "Condition loop is missing its condition (contains:text / status_ok, etc.)", ""), nil
	}
	maxRounds := 10
	if v, ok := nodekit.NumIn(node.Config, "max_iterations", "max_rounds"); ok {
		maxRounds = int(v)
	} else if v, ok := nodekit.NumIn(inputs, "max_iterations", "max_rounds"); ok {
		maxRounds = int(v)
	}
	if maxRounds <= 0 || maxRounds > maxLoopIterations {
		return nodekit.FailedWF(errcode.BadMaxIterations, fmt.Sprintf("Max rounds %d is out of range [1,%d]", maxRounds, maxLoopIterations), ""), nil
	}
	return h.runLoop(ctx, node, inputs, maxRounds, nil, mode, cond)
}

// Register returns this category's handler table entries.
func (h *Handlers) Register() map[workflow.NodeType]workflow.NodeHandler {
	return map[workflow.NodeType]workflow.NodeHandler{
		workflow.NodeLoop:     h.Loop,
		workflow.NodeCondLoop: h.ConditionLoop,
	}
}
