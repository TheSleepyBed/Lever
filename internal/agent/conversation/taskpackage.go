package conversation

import (
	"fmt"
	"strings"
)

// TaskPackage is the sub-agent's independent Task Context
// Package: everything one dispatched sub-agent needs, and
// nothing else. Sub-agents never inherit the full conversation
// history and never share session state with each other — the
// main agent (application layer) distils the canonical history
// into this package, the sub-agent runs in a fresh disposable
// session with only the rendered package, and its conclusion
// returns to the canonical history as a final_report entry.
type TaskPackage struct {
	Objective      string   // 本次目标（当前指令）
	Background     string   // 背景摘要（目标/近期结论的蒸馏，非完整历史）
	Constraints    []string // 用户明确约束（原文保留）
	ConfirmedPlan  string   // 已确认方案（最新 proposal，如有）
	Inputs         []string // 输入（附件路径、引用材料等）
	Resources      []string // 资源（工作区、可用工具说明等）
	Dependencies   []string // 依赖（前置任务/文件/服务）
	ExpectedOutput string   // 预期输出
	Acceptance     []string // 验收标准
	Prohibitions   []string // 禁止事项
}

// PackageOptions carries the caller-supplied parts the history
// cannot know (attachments digest, workspace, explicit
// acceptance criteria…).
type PackageOptions struct {
	Workspace      string
	Inputs         []string
	Resources      []string
	Dependencies   []string
	ExpectedOutput string
	Acceptance     []string
	Prohibitions   []string
	// BackgroundBudget caps the distilled background (chars).
	// Zero takes the default. The cap is what makes this a
	// package instead of a history dump.
	BackgroundBudget int
}

const defaultBackgroundBudget = 6000

// BuildTaskPackage distils canonical entries + the current
// objective into one sub-agent package. The current objective
// itself is not read back out of history (the caller passes
// the live instruction); history contributes the goal,
// constraints, confirmed plan and a bounded background digest.
func BuildTaskPackage(entries []Entry, objective string, opts PackageOptions) TaskPackage {
	budget := opts.BackgroundBudget
	if budget <= 0 {
		budget = defaultBackgroundBudget
	}
	pkg := TaskPackage{
		Objective:      strings.TrimSpace(objective),
		Inputs:         append([]string(nil), opts.Inputs...),
		Resources:      append([]string(nil), opts.Resources...),
		Dependencies:   append([]string(nil), opts.Dependencies...),
		ExpectedOutput: opts.ExpectedOutput,
		Acceptance:     append([]string(nil), opts.Acceptance...),
		Prohibitions:   append([]string(nil), opts.Prohibitions...),
	}
	if pkg.ExpectedOutput == "" {
		pkg.ExpectedOutput = "After completing the objective, give a conclusion summary, key evidence / artifact paths and open risks; " +
			"if you cannot complete it, state the blocker plainly and do not fabricate results."
	}
	if len(pkg.Acceptance) == 0 {
		pkg.Acceptance = []string{
			"The conclusion answers the objective directly and satisfies every explicit user constraint, item by item",
			"Artifacts/evidence give verifiable absolute paths or sources",
		}
	}
	// Isolation prohibitions are always present: they are the
	// package contract, not caller decoration.
	pkg.Prohibitions = append([]string{
		"You only have this context package, not the full conversation history; do not guess context outside the package — if information is missing, report exactly what is missing",
		"Do not assume any other sub-agent's session state; your session is disposable and your conclusion must be self-contained",
	}, pkg.Prohibitions...)
	if ws := strings.TrimSpace(opts.Workspace); ws != "" {
		pkg.Resources = append([]string{
			"Workspace: " + ws + " (work in this directory; always use absolute paths)",
		}, pkg.Resources...)
	}

	var goal string
	var latestPlan, latestReport string
	var recent []string
	for _, e := range entries {
		switch e.Kind {
		case KindUserMessage:
			if goal == "" {
				goal = e.Content
			}
			if e.Pinned || IsConstraintText(e.Content) {
				if strings.TrimSpace(e.Content) != strings.TrimSpace(objective) {
					pkg.Constraints = append(pkg.Constraints, e.Content)
				}
			}
			recent = append(recent, "User: "+clip(e.Content, 500))
		case KindAssistantMessage:
			recent = append(recent, "Main agent: "+clip(e.Content, 500))
		case KindProposal:
			latestPlan = ModelContent(e)
			recent = append(recent, "Execution proposal: "+clip(ModelContent(e), 500))
		case KindFinalReport:
			latestReport = ModelContent(e)
			recent = append(recent, "Previous conclusion: "+clip(ModelContent(e), 500))
		case KindToolResult:
			recent = append(recent, fmt.Sprintf("Tool result [%s]: %s",
				toolLabel(e), clip(ModelContent(e), 300)))
			// tool_call/internal_event contribute nothing: the
			// call text is main-agent bookkeeping, internal
			// events are state, neither is sub-agent context.
		}
	}
	pkg.ConfirmedPlan = clip(latestPlan, 4000)

	// Background: goal first, then the newest exchanges that
	// fit the budget (oldest digest lines drop first).
	var bg []string
	used := 0
	if goal != "" && strings.TrimSpace(goal) != strings.TrimSpace(objective) {
		line := "Original goal: " + clip(goal, 1000)
		bg = append(bg, line)
		used += len(line)
	}
	if latestReport != "" {
		line := "Latest task conclusion: " + clip(latestReport, 1000)
		if used+len(line) <= budget {
			bg = append(bg, line)
			used += len(line)
		}
	}
	var tail []string
	for i := len(recent) - 1; i >= 0; i-- {
		if used+len(recent[i]) > budget {
			break
		}
		tail = append([]string{recent[i]}, tail...)
		used += len(recent[i])
	}
	if len(tail) > 0 {
		bg = append(bg, "Recent discussion digest (distilled, not the full history):\n"+strings.Join(tail, "\n"))
	}
	pkg.Background = strings.Join(bg, "\n\n")
	return pkg
}

func clip(s string, max int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "... (truncated)"
	}
	return s
}

// Render formats the package as the sub-agent's context text.
// Sections are labelled and empty ones omitted (except the
// objective, which the caller validated non-empty).
func (p TaskPackage) Render() string {
	var b strings.Builder
	b.WriteString("[Sub-agent task context package]\n")
	section := func(title, body string) {
		if strings.TrimSpace(body) == "" {
			return
		}
		fmt.Fprintf(&b, "\n## %s\n%s\n", title, strings.TrimSpace(body))
	}
	list := func(title string, items []string) {
		var lines []string
		for _, it := range items {
			if strings.TrimSpace(it) != "" {
				lines = append(lines, "- "+strings.TrimSpace(it))
			}
		}
		section(title, strings.Join(lines, "\n"))
	}
	section("Objective", p.Objective)
	section("Background", p.Background)
	list("Explicit user constraints", p.Constraints)
	section("Confirmed plan", p.ConfirmedPlan)
	list("Inputs", p.Inputs)
	list("Resources", p.Resources)
	list("Dependencies", p.Dependencies)
	section("Expected output", p.ExpectedOutput)
	list("Acceptance criteria", p.Acceptance)
	list("Prohibitions", p.Prohibitions)
	return strings.TrimSpace(b.String())
}
