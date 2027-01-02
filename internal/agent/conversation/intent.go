package conversation

// Deterministic execution-intent gate (Phase 3). A structured
// proposal is persisted only when BOTH the model emitted a
// valid proposal block AND this gate sees explicit execution
// intent in the user's latest message. Ordinary questions,
// discussion and vague/unclear requests keep discussing —
// the model cannot force a proposal (and its confirm button)
// onto a conversation the user only wanted to talk in, and a
// prompt alone never decides. This is a conservative keyword
// safety net, not an NLP claim: ambiguous text defaults to
// discussion, and the user can always say 执行/开始做 or use
// work mode to make intent explicit.

import "strings"

// Intent is the classified intent of one user message.
type Intent string

const (
	IntentDiscuss        Intent = "discuss"
	IntentExecute        Intent = "execute"
	IntentWorkflowCreate Intent = "workflow_create"
	IntentUnclear        Intent = "unclear"
)

// Explicit reports whether the intent may produce a proposal.
func (i Intent) Explicit() bool {
	return i == IntentExecute || i == IntentWorkflowCreate
}

var workflowNouns = []string{"workflow", "工作流", "画布配方", "配方"}
var workflowCreateVerbs = []string{
	"创建", "新建", "生成", "建一个", "做一个", "搭建", "设计一个",
	"create", "build", "make", "generate",
}

// Strong execution phrases: unambiguous "do it" signals that
// win even inside a longer sentence.
var strongExecute = []string{
	"开始执行", "执行吧", "按方案执行", "按这个方案", "就按这个",
	"就这么做", "动手吧", "开始做", "帮我执行", "确认执行",
	"直接执行", "马上执行", "派发子", "派子 agent", "派子agent",
	"go ahead", "execute it", "start executing",
}

// Imperative work verbs: "帮我写/改/修/…" or a sentence
// starting with the verb. Deliberately excludes analyse /
// explain / look verbs — those are discussion the main agent
// answers directly.
var workVerbs = []string{
	"写", "改", "修", "创建", "实现", "生成", "搭建", "部署",
	"运行", "删除", "添加", "更新", "整理", "重构", "迁移",
	"打包", "安装", "配置", "做",
}
var englishWork = []string{
	"please implement", "please fix", "please create",
	"please build", "please write", "please run",
	"implement ", "fix the", "create a", "build a",
	"write a", "run the", "deploy ",
}

// Discussion/question markers.
var discussMarkers = []string{
	"什么", "为什么", "怎么", "如何", "是否", "能不能", "可不可以",
	"你觉得", "讨论", "聊聊", "聊一下", "分析", "解释", "区别",
	"原理", "建议", "方案吗", "哪个好", "想想", "看看", "了解一下",
	"what", "why", "how does", "how do", "explain", "discuss",
}

// Vague requests: an execution-ish verb with no object. The
// requirement is not clear enough to propose; keep talking.
var vaguePhrases = []string{
	"弄一下", "搞一下", "处理一下", "做一下", "弄弄", "搞搞",
	"这个呢", "那个呢", "然后呢", "继续吧", "嗯", "好吧",
}

func containsAny(s string, needles []string) bool {
	for _, n := range needles {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}

// ClassifyIntent classifies one user message. Work mode is
// handled by the caller (the toggle itself is explicit
// intent); this gate is for discuss-mode text and for the
// workflow-create distinction in both modes.
func ClassifyIntent(text string) Intent {
	s := strings.ToLower(strings.TrimSpace(text))
	if s == "" {
		return IntentUnclear
	}
	// Workflow creation: noun + create verb, unless it is a
	// question about workflows. Running an existing workflow
	// is execution, not creation.
	if containsAny(s, workflowNouns) && containsAny(s, workflowCreateVerbs) &&
		!containsAny(s, []string{"什么是", "怎么创建", "如何创建", "能不能创建"}) {
		return IntentWorkflowCreate
	}
	if containsAny(s, strongExecute) {
		return IntentExecute
	}
	// "改一下方案/把第二步换成…" while a proposal is pending
	// is a modification request: explicit, produces v+1.
	if containsAny(s, []string{"改方案", "修改方案", "换个方案", "调整方案"}) {
		return IntentExecute
	}
	question := strings.HasSuffix(s, "?") || strings.HasSuffix(s, "？")
	// 帮我 + work verb (+ object) is an imperative. 帮我分析/
	// 解释/看看 stays discussion (those verbs are not in
	// workVerbs). A trailing question mark with 帮我…做吗 is
	// still a question.
	if strings.Contains(s, "帮我") && !question {
		rest := s[strings.Index(s, "帮我")+len("帮我"):]
		for _, v := range workVerbs {
			if strings.HasPrefix(rest, v) {
				if containsAny(s, vaguePhrases) && len([]rune(s)) <= 8 {
					return IntentUnclear
				}
				return IntentExecute
			}
		}
	}
	if containsAny(s, englishWork) && !question {
		return IntentExecute
	}
	// Sentence-initial imperative verb with an object.
	if !question {
		for _, v := range workVerbs {
			if strings.HasPrefix(s, v) && len([]rune(s)) >= len([]rune(v))+3 &&
				!containsAny(s, discussMarkers) {
				return IntentExecute
			}
		}
	}
	if containsAny(s, vaguePhrases) && len([]rune(s)) <= 10 {
		return IntentUnclear
	}
	// Everything else — questions, discussion, analysis,
	// ambiguous text — keeps discussing. No proposal is
	// forced.
	return IntentDiscuss
}

// IsConfirmText reports whether the message is just the user
// typing "confirm" — confirmation is the button (id+version
// checked), never free text, so the chat replies by pointing
// at the button instead of generating a new proposal version.
func IsConfirmText(text string) bool {
	s := strings.TrimSpace(text)
	switch s {
	case "确认", "确认执行", "确认并开始执行", "确认创建", "确认创建 workflow",
		"确认创建 Workflow", "就这样执行", "开始吧", "执行":
		return true
	}
	return false
}
