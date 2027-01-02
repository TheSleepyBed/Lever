package conversation

// Main-agent review of sub-agent results (Phase 4 result
// protocol). The main agent does not relay status=completed
// blindly: ReviewResult checks the structured result against
// the objective and the confirmed acceptance criteria —
// evidence present or missing, unresolved/errors carried,
// tests actually reported — and renders the natural-language
// final report that lands in the conversation centre.
// Partial success is a first-class outcome: an ok envelope
// with unresolved items, a partial envelope, or a failed
// envelope that still delivered artifacts all report as
// partial with the landed and unlanded parts named.
//
// The review is deterministic code, not another model round:
// it cannot verify that a reported test really ran, so the
// report attributes test evidence to the sub-agent
// ("子 agent 报告的测试") instead of asserting it.

import (
	"strings"

	"lever/internal/kernel"
)

// Review outcomes (conversation-level, distinct from task
// status and envelope status).
const (
	OutcomeSuccess       = "success"
	OutcomePartial       = "partial"
	OutcomeFailed        = "failed"
	OutcomeUnknown       = "unknown"
	OutcomeCancelled     = "cancelled"
	OutcomeNeedsApproval = "needs_approval"
	OutcomeTimeout       = "timeout"
)

// ReviewInput is what the main agent reviews against.
type ReviewInput struct {
	Objective      string
	Acceptance     []string
	ExpectedOutput string
	// TaskStatus is the task machine's terminal status
	// (completed/failed/cancelled/unknown/...); ErrorCode
	// its machine code (timeout, cancelled, ...).
	TaskStatus string
	ErrorCode  string
	Result     kernel.StructuredResult
}

// Review is the audited outcome plus the rendered report.
type Review struct {
	Outcome string
	// Gaps are the audit findings: missing evidence, missing
	// body, acceptance without proof, degraded result, ...
	// (user-facing wording; GapsModel is the English twin).
	Gaps      []string
	GapsModel []string
	// Report is the user-facing final report (chat content);
	// ReportModel is the same report with English system
	// scaffolding, stored in the entry's model_content meta
	// for later context building / task packages. The
	// sub-agent's own summary/body/findings stay verbatim in
	// both.
	Report      string
	ReportModel string
}

// ReviewResult audits one terminal sub-agent result and
// renders the final report.
func ReviewResult(in ReviewInput) Review {
	r := in.Result.Normalize()
	var gaps []string

	delivered := len(r.Artifacts)+len(r.ChangedFiles)+len(r.Findings) > 0 ||
		strings.TrimSpace(r.Body) != ""
	evidence := len(r.Tests)+len(r.Findings)+len(r.Artifacts)+len(r.ChangedFiles) > 0

	outcome := OutcomeSuccess
	switch {
	case in.TaskStatus == "cancelled" || in.ErrorCode == "cancelled":
		outcome = OutcomeCancelled
	case in.TaskStatus == "unknown":
		outcome = OutcomeUnknown
	case r.Status == kernel.EnvelopeNeedsApproval:
		outcome = OutcomeNeedsApproval
	case r.Status == kernel.EnvelopePartial:
		outcome = OutcomePartial
	case r.Status == kernel.EnvelopeFailed || in.TaskStatus == "failed":
		if in.ErrorCode == "timeout" {
			outcome = OutcomeTimeout
		} else if delivered && (len(r.Artifacts)+len(r.ChangedFiles)+len(r.Findings) > 0) {
			// Failed overall, but real work landed: report
			// both halves instead of flattening to failure.
			outcome = OutcomePartial
		} else {
			outcome = OutcomeFailed
		}
	case r.Status == kernel.EnvelopeOK:
		if len(r.Unresolved) > 0 || len(r.Errors) > 0 {
			outcome = OutcomePartial
		}
	}

	// Audit gaps, independent of the claimed status. Each gap
	// is recorded in both audiences: Chinese for the user
	// report, English for the model-facing rendering.
	var gapsModel []string
	addGap := func(user, model string) {
		gaps = append(gaps, user)
		gapsModel = append(gapsModel, model)
	}
	if strings.TrimSpace(r.Summary) == "" && strings.TrimSpace(r.Body) == "" {
		addGap("子 agent 没有给出摘要或正文，无法确认做了什么",
			"The sub-agent gave no summary or body, so what it did cannot be confirmed")
		if outcome == OutcomeSuccess {
			outcome = OutcomePartial
		}
	}
	if len(in.Acceptance) > 0 && !evidence &&
		outcome != OutcomeCancelled && outcome != OutcomeUnknown {
		addGap("对照验收标准，未见测试/发现/产物等证据，不能确认验收通过",
			"Against the acceptance criteria there is no test/finding/artifact evidence, so acceptance cannot be confirmed")
		if outcome == OutcomeSuccess {
			outcome = OutcomePartial
		}
	}
	if len(in.Acceptance) > 0 && len(r.Tests) == 0 && evidence &&
		acceptanceNeedsTests(in.Acceptance) {
		addGap("验收标准含测试/验证要求，但结果里没有测试证据",
			"The acceptance criteria require tests/verification, but the result carries no test evidence")
		if outcome == OutcomeSuccess {
			outcome = OutcomePartial
		}
	}
	if in.ExpectedOutput != "" && !delivered &&
		outcome != OutcomeCancelled && outcome != OutcomeUnknown {
		addGap("预期输出未见交付（无正文、产物或改动文件）",
			"The expected output was not delivered (no body, artifacts or changed files)")
		if outcome == OutcomeSuccess {
			outcome = OutcomePartial
		}
	}
	for _, u := range r.Unresolved {
		// The degraded-envelope marker is system-authored in
		// English now; the Chinese form matches envelopes
		// persisted before that change.
		if strings.Contains(u, "structured result fields missing") ||
			strings.Contains(u, "结构化结果字段缺失") {
			addGap("结果不是完好结构化信封（"+u+"），证据完整性打折",
				"The result is not an intact structured envelope ("+u+"); evidence completeness is discounted")
			break
		}
	}

	return Review{Outcome: outcome, Gaps: gaps, GapsModel: gapsModel,
		Report:      renderReport(in, r, outcome, gaps, true),
		ReportModel: renderReport(in, r, outcome, gapsModel, false)}
}

func acceptanceNeedsTests(acceptance []string) bool {
	for _, a := range acceptance {
		low := strings.ToLower(a)
		for _, kw := range []string{"测试", "验证", "test", "verify", "验收通过", "跑通"} {
			if strings.Contains(low, kw) {
				return true
			}
		}
	}
	return false
}

// renderReport builds the final report: natural language,
// conclusion first, structured sections only when they carry
// content. No internal JSON, no tool records, no reasoning —
// those live in the task centre detail. user=true renders the
// Chinese user-facing report; user=false renders the same
// report with English system scaffolding for the model
// (summary/body/findings/... stay verbatim either way).
func renderReport(in ReviewInput, r kernel.StructuredResult, outcome string, gaps []string, user bool) string {
	var b strings.Builder
	lead := map[string]string{
		OutcomeSuccess:       "The task is complete. ",
		OutcomePartial:       "The task is partially complete: what landed and what did not are listed separately. ",
		OutcomeFailed:        "The task failed. ",
		OutcomeUnknown:       "The task outcome is unconfirmed (execution was interrupted and not auto-rerun; side effects need a manual check). ",
		OutcomeCancelled:     "The task was cancelled. ",
		OutcomeNeedsApproval: "The task is waiting for your approval and continues once approved. ",
		OutcomeTimeout:       "The task timed out and execution was terminated. ",
	}[outcome]
	findings, changed, artifacts := "Findings", "Changed files", "Artifacts"
	tests, unresolved, errs := "Test evidence (as reported by the sub-agent)", "Unresolved", "Errors"
	criteria, reviewGaps, next := "Acceptance criteria", "Main-agent review gaps", "Next step: "
	if user {
		lead = map[string]string{
			OutcomeSuccess:       "任务已完成。",
			OutcomePartial:       "任务部分完成：已落地的和没落地的分开说。",
			OutcomeFailed:        "任务失败。",
			OutcomeUnknown:       "任务结果待确认（执行被中断，未自动重跑，需人工核对副作用）。",
			OutcomeCancelled:     "任务已取消。",
			OutcomeNeedsApproval: "任务等你审批，批完继续。",
			OutcomeTimeout:       "任务超时，已终止执行。",
		}[outcome]
		findings, changed, artifacts = "发现", "改动文件", "产物"
		tests, unresolved, errs = "测试证据（子 agent 报告）", "未解决", "错误"
		criteria, reviewGaps, next = "验收标准", "主 Agent 审核缺口", "下一步："
	}
	b.WriteString(lead)
	if s := strings.TrimSpace(r.Summary); s != "" {
		b.WriteString(s)
		if !strings.HasSuffix(s, "。") && !strings.HasSuffix(s, ".") {
			if user {
				b.WriteString("。")
			} else {
				b.WriteString(".")
			}
		}
	}
	if body := strings.TrimSpace(r.Body); body != "" && body != strings.TrimSpace(r.Summary) {
		b.WriteString("\n\n")
		b.WriteString(body)
	}
	section := func(title string, items []string) {
		if len(items) == 0 {
			return
		}
		b.WriteString("\n\n**" + title + "**\n")
		for _, item := range items {
			b.WriteString("- " + item + "\n")
		}
	}
	section(findings, r.Findings)
	section(changed, r.ChangedFiles)
	section(artifacts, r.Artifacts)
	if len(r.Tests) > 0 {
		section(tests, r.Tests)
	}
	section(unresolved, r.Unresolved)
	section(errs, r.Errors)
	if len(in.Acceptance) > 0 {
		b.WriteString("\n\n**" + criteria + "**\n")
		for _, a := range in.Acceptance {
			b.WriteString("- " + a + "\n")
		}
	}
	section(reviewGaps, gaps)
	if hint := strings.TrimSpace(r.NextHint); hint != "" {
		b.WriteString("\n\n" + next + hint)
	}
	return kernel.RedactSecrets(strings.TrimSpace(b.String()))
}
