package conversation

// Workflow-vs-sub-agent decision gate (Phase 5, docs/
// architecture/WORKFLOW_DECISION_POLICY.md). The main agent
// proposes a Workflow only when the work itself is a fixed,
// repeatable process; one-off / exploratory / flexible work
// goes to a sub-agent. That judgement is NOT left to the
// prompt: this deterministic gate reads reuse signals and
// anti-signals from the user's own words, and the application
// layer refuses a workflow_create proposal the gate does not
// allow (the model cannot force a Workflow onto a one-off
// audit to look complex). Like intent.go this is a
// conservative keyword safety net, not an NLP claim — the
// user can always explicitly ask to create a Workflow, or
// explicitly refuse one, and both win over signal scoring.

import "strings"

// WorkflowRoute is where one piece of work belongs.
type WorkflowRoute string

const (
	// RouteSubAgent: one-off / exploratory / flexible work,
	// dispatched to a sub-agent after confirmation.
	RouteSubAgent WorkflowRoute = "subagent"
	// RouteWorkflow: fixed-order, repeatable, reusable work
	// saved as a Workflow definition (created, not run).
	RouteWorkflow WorkflowRoute = "workflow"
	// RouteWorkflowHybrid: a fixed process whose open-ended
	// analysis step is delegated to a sub-agent / llm node
	// inside the Workflow.
	RouteWorkflowHybrid WorkflowRoute = "workflow_hybrid"
)

// WorkflowDecision is the recorded outcome of the gate. It is
// server-assigned onto the proposal (never trusted from the
// model block) so the user sees why this route was chosen.
type WorkflowDecision struct {
	Route           WorkflowRoute `json:"route"`
	WorkflowAllowed bool          `json:"workflow_allowed"`
	Explicit        bool          `json:"explicit,omitempty"`
	Signals         []string      `json:"signals,omitempty"`
	AntiSignals     []string      `json:"anti_signals,omitempty"`
	Reason          string        `json:"reason"`
	// ReasonEN is the English rendering of Reason for the
	// model-facing proposal text; Reason stays the user-facing
	// wording the proposal card renders.
	ReasonEN string `json:"reason_en,omitempty"`
}

// Signal categories (stable keys, shown in the UI/report):
// repeat / fixed_order / stable_io / reuse / canvas.
var workflowSignals = []struct {
	key    string
	weight int
	words  []string
}{
	{"repeat", 2, []string{
		"每天", "每日", "每周", "每月", "每小时", "定期", "定时",
		"重复执行", "反复执行", "每次运行", "每次都", "周期性",
		"长期运行", "daily", "weekly", "monthly", "recurring",
		"periodically", "every day", "every week",
	}},
	{"fixed_order", 1, []string{
		"固定流程", "固定顺序", "固定步骤", "按固定", "流水线",
		"标准流程", "流程固定", "步骤固定", "sop", "pipeline",
		"fixed process", "fixed order",
	}},
	{"stable_io", 1, []string{
		"输入输出固定", "输入格式固定", "输出格式固定", "格式固定",
		"每次输入", "相同格式", "稳定输入", "稳定输出",
		"fixed input", "fixed output", "same format",
	}},
	{"reuse", 2, []string{
		"长期复用", "复用", "保存下来", "以后还要用", "以后都用",
		"长期使用", "做成模板", "存成配方", "保存成配方", "保存为配方",
		"reusable", "reuse it", "save it for later",
	}},
	{"canvas", 2, []string{
		"画布上", "画布里", "在画布", "节点图", "可视化调整",
		"拖拽调整", "on the canvas", "in the canvas",
	}},
}

// Anti-signal categories: one_off / exploratory /
// single_file / flexible / no_workflow.
var workflowAntiSignals = []struct {
	key   string
	words []string
}{
	{"no_workflow", []string{
		"不要 workflow", "不要workflow", "不用工作流", "不要工作流",
		"别建 workflow", "别建workflow", "不要建工作流", "不需要 workflow",
		"不需要workflow", "直接派子", "直接让子 agent", "直接让子agent",
		"no workflow", "don't create a workflow",
	}},
	{"one_off", []string{
		"一次性", "这一次", "这次就", "只做一次", "一次就好", "临时",
		"one-off", "one off", "one-time", "just this once",
	}},
	{"exploratory", []string{
		"探索", "调研", "研究一下", "审计", "排查", "看看原因",
		"路径不确定", "还不确定怎么做", "exploratory", "investigate",
		"audit",
	}},
	{"single_file", []string{
		"单个文件", "一个文件", "这个文件", "单文件", "这个函数",
		"single file", "one file",
	}},
	{"flexible", []string{
		"灵活处理", "灵活推理", "走一步看一步", "视情况", "随机应变",
		"flexible", "figure it out as",
	}},
}

// openAnalysisWords mark the hybrid case: inside an otherwise
// fixed process, one step needs open-ended judgement.
var openAnalysisWords = []string{
	"分析判断", "需要判断", "开放分析", "灵活分析", "智能分析",
	"研判", "分析一下", "open-ended analysis", "judgement step",
	"judgment step",
}

func matchCategories(s string, table []struct {
	key    string
	weight int
	words  []string
}) (keys []string, weight int) {
	for _, cat := range table {
		if containsAny(s, cat.words) {
			keys = append(keys, cat.key)
			weight += cat.weight
		}
	}
	return keys, weight
}

func hasKey(keys []string, want string) bool {
	for _, k := range keys {
		if k == want {
			return true
		}
	}
	return false
}

// DecideWorkflowRoute classifies one user request. intent is
// the Phase 3 intent for the same message: an explicit
// workflow-create request is always allowed (the user asked
// for the artifact itself), an explicit refusal always wins,
// and otherwise a workflow_create proposal needs real reuse
// evidence (weighted signals >= 2: e.g. repeat, reuse or
// canvas alone, or fixed_order + stable_io together) with no
// one-off anti-signal. Everything else belongs to a
// sub-agent.
func DecideWorkflowRoute(text string, intent Intent) WorkflowDecision {
	s := strings.ToLower(strings.TrimSpace(text))
	signals, weight := matchCategories(s, workflowSignals)
	var anti []string
	for _, cat := range workflowAntiSignals {
		if containsAny(s, cat.words) {
			anti = append(anti, cat.key)
		}
	}
	hybrid := containsAny(s, openAnalysisWords) ||
		hasKey(anti, "exploratory")

	if hasKey(anti, "no_workflow") {
		return WorkflowDecision{
			Route: RouteSubAgent, Explicit: true,
			Signals: signals, AntiSignals: anti,
			Reason:   "你明确不要 Workflow，按一次性任务派子 agent。",
			ReasonEN: "You explicitly declined a Workflow, so this goes to a sub-agent as a one-off task.",
		}
	}
	if intent == IntentWorkflowCreate {
		route := RouteWorkflow
		if hybrid {
			route = RouteWorkflowHybrid
		}
		return WorkflowDecision{
			Route: route, WorkflowAllowed: true, Explicit: true,
			Signals:     append([]string{"explicit_request"}, signals...),
			AntiSignals: anti,
			Reason:      "你明确要求创建 Workflow，确认后只创建保存、不运行，运行由你之后在 Workflow 页自行决定。",
			ReasonEN:    "You explicitly asked to create a Workflow; confirmation only creates/saves it and never runs it — you run it later from the Workflow page.",
		}
	}
	if hasKey(anti, "one_off") {
		return WorkflowDecision{
			Route:   RouteSubAgent,
			Signals: signals, AntiSignals: anti,
			Reason:   "这是一次性/临时工作，不建 Workflow，派子 agent 直接做。",
			ReasonEN: "This is one-off/temporary work; no Workflow is created and a sub-agent does it directly.",
		}
	}
	if weight >= 2 {
		route := RouteWorkflow
		reason := "命中复用信号（" + strings.Join(signals, "/") +
			"）：固定流程、会重复执行或长期复用，适合保存为 Workflow；确认后只创建、不运行。"
		reasonEN := "Reuse signals matched (" + strings.Join(signals, "/") +
			"): a fixed process that repeats or will be reused long-term, worth saving as a Workflow; confirmation only creates it, never runs it."
		if hybrid {
			route = RouteWorkflowHybrid
			reason = "命中复用信号（" + strings.Join(signals, "/") +
				"），但含开放分析环节：固定流程保存为 Workflow，分析环节由节点调用子 agent/模型；确认后只创建、不运行。"
			reasonEN = "Reuse signals matched (" + strings.Join(signals, "/") +
				") but with an open-ended analysis step: save the fixed process as a Workflow and let a node call a sub-agent/model for the analysis; confirmation only creates it, never runs it."
		}
		return WorkflowDecision{
			Route: route, WorkflowAllowed: true,
			Signals: signals, AntiSignals: anti, Reason: reason, ReasonEN: reasonEN,
		}
	}
	reason := "没有足够的复用信号（固定顺序/重复执行/稳定输入输出/长期复用/画布调整），不为显得复杂而建 Workflow，派子 agent。"
	reasonEN := "Not enough reuse signals (fixed order / repeated runs / stable inputs and outputs / long-term reuse / canvas editing); do not build a Workflow just to look complex — dispatch a sub-agent."
	if len(anti) > 0 {
		reason = "偏一次性/探索性/灵活推理（" + strings.Join(anti, "/") +
			"），不建 Workflow，派子 agent。"
		reasonEN = "Leans one-off/exploratory/flexible reasoning (" + strings.Join(anti, "/") +
			"); no Workflow, dispatch a sub-agent."
	}
	return WorkflowDecision{
		Route:   RouteSubAgent,
		Signals: signals, AntiSignals: anti, Reason: reason, ReasonEN: reasonEN,
	}
}
