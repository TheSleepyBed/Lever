# Agent Result Protocol（Phase 4）

执行结果协议：模型响应分层、子 agent 结构化结果、主 Agent 审核汇报、
流式事件分类、异常降级与脱敏。目标是聊天窗只出现自然语言，结构化
详情留在任务中心，部分成功不被向上/向下取整。

前置：Phase 1 统一上下文、Phase 2 双状态机、Phase 3 Proposal 确认
（见同目录 CONTEXT_ARCHITECTURE / MAIN_AGENT_STATE_MACHINE /
EXECUTION_PROPOSAL_PROTOCOL）。本阶段不改会话/提案合同，只改
「结果如何被解析、审核、呈现」。

## 1. 模块落点与依赖方向

共享协议类型与纯函数放 `internal/kernel` 叶子（只依赖 errcode +
标准库），所有模块可 import，不新增架构例外（基线仍 32）。

| 文件 | 职责 | 行数 |
|---|---|---|
| `internal/kernel/response.go`（新） | `ModelResponse` 分层类型、流 kind、think 分离 | 191 |
| `internal/kernel/result_parse.go`（新） | 结构化结果解析、可读文本提取 | 429 |
| `internal/kernel/redact.go`（新） | 全仓唯一脱敏网 | 119 |
| `internal/kernel/kernel.go` | Envelope 结构化字段、`StructuredResult`、partial 状态 | 371 |
| `internal/model/provider/response.go`（新） | provider 响应适配、tool_call 组装 | 118 |
| `internal/model/provider/conversation.go` | 流式/非流式统一解析、异常降级 | 564 |
| `internal/model/gateway/response.go`（新） | Gateway 分层入口（不绕租约/记账） | 77 |
| `internal/agent/runtime/runtime.go` | ACP 结果分层 `Result.Response()` | 167 |
| `internal/agent/acp/acp.go` | tool 活动记录（只记名/状态） | 1468（既有大文件，本阶段小改） |
| `internal/agent/conversation/result.go`（新） | 主 Agent 审核 + 自然语言报告渲染 | 200 |
| `internal/task/task/task.go` / `service.go` | 任务信封结构化字段、partial 终态 | 259 / 1278（既有） |
| `internal/task/scheduler/collab.go` | 子 agent 结果解析、data 附着、直连降级 | 570 |
| `internal/policy/policy/envelope.go` | 节点信封解析（含结构化字段） | 365 |
| `internal/workflow/workflow/workflow.go` | workflow 信封结构化字段、partial 合法 | 613（既有） |
| `internal/workflow/handlers/modelnodes/modelnodes.go` | llm 节点分层/降级 | 322 |
| `internal/workflow/handlers/dispatchnodes/dispatchnodes.go` | dispatch 输出可读化 | 250 |
| `internal/workflow/handlers/nodekit/{deps,envelope}.go` | 分层调用入口、信封转换保字段 | 256 / 724（既有） |
| `internal/app/chat/result_stream.go`（新） | 流式分类 emit、正文守卫 | 149 |
| `internal/app/chat/{canonical,chat,conversation,state,direct}.go` | 主轮次接线、审核 final_report、phase 映射、直连分层 | 472/685/489/533/101 |
| `internal/app/tasks/{tasks,dto}.go` | 结构化详情 DTO、legacy 恢复、审核 outcome | 601 / 749 |
| `internal/observability/notify/notify.go` | 脱敏委托 kernel | 286 |
| `internal/compose/compose.go` | DirectChatResponse 接线（一行） | 1001（既有） |
| `server/mcp/collaboration/collaboration.go` | 协作聚合 partial + 结构化字段 | 374 |
| `frontend-src/src/components/Chat.vue` | kind 路由、报告回填、partial 标签 | 1197（既有） |
| `frontend-src/src/pages/TasksPage.vue` | 结构化详情区、原始记录折叠 | 280 |
| `prompt/{subagent-task,subagent-direct,main-agent,node-llm}.md` | 英文汇报合同 | — |

无上帝包 / Manager / Service Locator；Domain 不依赖 API /
Infrastructure；所有模型调用仍走 Model Gateway（单模型租约不变）。

## 2. 模型响应分层（ModelResponse）

```go
type ModelResponse struct {
    Content     string          // 正文（唯一进聊天窗的字段）
    Reasoning   string          // 思考（独立渠道，永不进正文/历史 prompt）
    ToolCalls   []ToolCall      // {ID, Name, Arguments}，arguments 只内部记录
    ToolResults []ToolResult
    Status      string
    Artifacts   []string
    Metadata    ResponseMetadata // model/finish_reason/tokens/duration/degraded
    Error       *ErrInfo
    Raw         string `json:"-"` // capped+redacted 诊断记录，不序列化给用户
}
```

- `Normalize()`：inline `<think>…</think>` 从 Content 分离到
  Reasoning（未闭合 think 剩余部分按 reasoning 处理，不泄漏）；
  所有用户可见文本与 Raw 脱敏；status 归一、未知 fail-closed。
- `UserText()` 只返回脱敏 Content。
- provider：流式 tool_call 按 index 组装 id/name/arguments；
  事件只发工具名，arguments 片段永不下发前端。
- 只有 tool_calls、无正文是合法响应（不再当 empty 重试）；
  调用方处理空正文（主轮次给明确说明，子 agent 解析明确失败）。
- ACP/dsh 路径：tool 活动只记 title/kind/status（cap 200、去重），
  不记 arguments；`runtime.Result.Response()` 同样分层。
- 兼容：`provider.Client.Chat` / Gateway 旧入口保留，内部包装
  分层入口；Gateway 分层能力用可选接口，旧 fake client 不破坏。

## 3. 子 agent 结构化结果信封

```json
{"status":"ok|partial|failed|needs_approval",
 "summary":"一句话结论","body":"自然语言正文",
 "findings":[],"changed_files":[],"tests":[],"unresolved":[],
 "errors":[],"artifacts":[],"next_hint":""}
```

- `partial` 是一等状态：别名 `partial_success / partially_completed /
  partially_done / incomplete` 归一为 partial。任务机器落
  `completed` 终态（可返回），信封保留 `status=partial`，
  DTO outcome/progress 显示「部分完成」。
- prompt 合同（全英文，`prompt/subagent-task.md` 等）：简洁自然
  语言正文、不虚报测试（没跑就写未跑）、不贴内部 JSON/工具记录/
  思考过程、不含 secrets、partial 不向上取整、报告语言跟 objective。
- 解析（`kernel.ParseStructuredResult`）：平衡括号扫描取最后一个
  合法信封，周围 prose 在无 body 时成为 Body；字段别名
  （report/content/text、files_changed、test_results、open_issues…）；
  list 接受字符串/字符串数组/对象数组；尾逗号修复一次；
  自创 status fail-closed 为 failed 并记录错误；普通 JSON 不误判。
- 降级：纯文本 → ok + body=原文 + summary 摘录 + degraded 标记 +
  unresolved 说明「未返回结构化信封」；破损信封能提取可读文本 →
  同样降级保留；完全无法恢复 → 显式 failed（不静默丢弃）。
- 附着（scheduler `attachSubAgentData`）：`data.content/output`
  永远是可读 body/summary（截断+脱敏），不再是原始 JSON；
  `data.raw` 为 capped（8192）+脱敏原始记录；`data.reasoning`
  独立；`data.tool_calls` 只存工具名；degraded 原因记录在案。

## 4. 脱敏

`kernel.RedactSecrets / RedactValue / RedactData`，标记 `[redacted]`。
覆盖：PEM 私钥块、URL userinfo、Bearer/Basic、JWT、`sk-`、
GitHub token、AWS AKIA、Slack、Telegram bot token、
labelled `api_key/token/password/secret/cookie/session_id…` 的
`key=value` / `key: value` / `"key":"value"` / `password is …`。
Data map 中凭据名 key 整值脱敏并递归。普通 hash/id/路径/
`tokens_used=1234` 不误伤（有测试）。

应用点：summary/body/结构化列表、data、reasoning、stream 落盘前、
DTO、final_report、notify（委托同一实现）、raw 记录。
**局限**：这是模式网，不是证明——无标签的随机字符串、拆分到
多个流式 chunk 的秘密可能漏过；文档与汇报不宣称「保证不泄漏」。

## 5. 主 Agent 审核与最终报告

审核是确定性代码（`conversation.ReviewResult`），不额外消耗
单模型租约；它不能证明子 agent 报告的测试真跑过，所以报告写
「测试证据（子 agent 报告）」，不冒充独立验证。

输入：objective + 已确认提案的 acceptance/expected_output
（按 `Proposal.ResultID == taskID` 查找）+ 任务状态/错误码 +
结构化结果。判定：

- cancelled/unknown/needs_approval/partial 优先；
- failed 但有 artifacts/changed_files/findings → partial；
- ok 但 unresolved/errors 非空 → partial；
- 无 summary/body、验收无证据、验收含测试要求但无 tests、
  预期输出无交付、degraded 结构化缺失 → 记审核缺口，
  success 降为 partial；
- timeout 与 failed 区分。

报告（中文自然语言）：结论 lead + summary + body + 发现/改动
文件/产物/测试证据/未解决/错误/验收标准/审核缺口/下一步，
整体脱敏，无 JSON/tool/reasoning。写入 canonical history 的
`final_report`（meta 带 outcome/result_status，幂等键不变），
对话中心气泡以报告为正文；phase 映射：success/partial/unknown/
needs_approval → `reviewing`，failed/timeout → `failed`，
cancelled → `idle`（不自动 reviewing→completed，保持 Phase 2
合同，outcome 记录结论）。

## 6. 流式事件分类

wire 兼容：历史 `type` 保留，新增 `kind`：
`content_delta / reasoning_delta / tool_call / tool_result /
status / proposal / final_result / error`。前端按 kind 分渠道：
只有 content_delta 进聊天正文；reasoning 进思考框；tool_call
只更新工具名；status 更新活动指示；未知 kind 不进正文。

正文守卫（`streamContentFilter`）：提案 fence（Phase 3）+
回复以 `{` 开头疑似信封 JSON、或 `<think>` 开头时先 hold
流式文本，最终以 sanitized reply 替换——合法的用户所求 JSON
最终仍可显示，只是不逐字闪现。最终 reply 若是结果信封，
渲染 body/summary；两者皆无给明确中文说明，不贴原文。

## 7. 异常响应安全降级

- SSE malformed chunk：不再静默 `continue`——计数、保留首个
  raw excerpt、结果标 Degraded+DegradeNote；最终无正文无
  tool_calls 且有 malformed → 显式 malformed stream error。
- 非流式异常形状：先 `ExtractReadableText`（chat choices/
  message/delta/content parts、body/summary/content/text 等字段、
  嵌套容器递归、malformed JSON 残存 quoted 字段）降级提取，
  无法恢复才显式 error 且带 Raw。reasoning/tool/usage/id/model
  等字段不被误提取为正文。
- clean EOF 无 `[DONE]`/finish_reason = interrupted、partial
  保留的既有语义不变。

## 8. API / DTO 与任务中心

新增字段（全部增量、omitempty）：`body/findings/changed_files/
tests/unresolved/errors/artifacts/result_status/outcome/report`，
出现在任务 DTO、任务详情顶层、workflow DTO、节点 DTO。
`content/output` 优先级：Body > 纯文本 data.content/output >
Summary；legacy 行 data.content 里的原始信封 JSON 在 DTO 层
恢复为 body/findings/tests/unresolved/errors/artifacts；
普通 JSON object/array 不作 display text；前端删除
`JSON.stringify` 兜底。任务中心卡片有「结构化结果详情」区，
raw 只在折叠「原始记录（已脱敏）」中显示。workflow llm 节点
data 业务字段（moves/items 等 bindings）保留不变，结构化字段
是增量；纯文本模型回复降级为 partial 节点结果而非整节点失败。
collaboration MCP 聚合：partial 停链并保留 partial，
ok+unresolved 聚合 partial，结构化字段跨步合并。

## 9. Schema 与回滚

**无 schema migration**：新字段都在既有 `result_json` JSON 内，
旧行可读，旧二进制忽略未知 JSON 字段。回滚 caveat：旧二进制
会把 `partial` 信封 Normalize 成 failed——数据不丢、语义降级；
正式回滚仍是既有 pre-migration snapshot / 旧数据保留流程。

## 10. 验收证据

- 单元/集成测试（假模型/假 provider，均已注明，非真实模型/dsh）：
  - `internal/kernel/result_protocol_test.go`：脱敏、信封解析、
    prose→body、别名、自创 status、截断恢复、ExtractReadableText、
    ModelResponse 分离/Raw 不序列化、stream kind。
  - `internal/model/provider/response_protocol_test.go`：普通文本、
    reasoning 分离、tool_calls 组装且事件无 arguments、流式拼接、
    malformed chunk 降级+raw、异常形状提取、无法恢复显式错误。
  - `internal/task/scheduler/result_protocol_test.go`：结构化/
    partial/纯文本降级/破损恢复/脱敏/data.content 非 JSON/
    tool-only 显式失败。
  - `internal/agent/conversation/result_test.go`：审核判定矩阵、
    报告无 JSON/secret、测试证据归属措辞。
  - `internal/app/chat/result_protocol_test.go`：真实链路
    （state.db + canonical + Gateway + Task service，脚本假
    provider）：提案确认→partial 子结果→审核 final_report
    （phase=reviewing、outcome=partial）、信封回复不进聊天正文、
    流式 kind 分类、secret 脱敏。
  - `internal/app/tasks/result_protocol_test.go`：partial DTO、
    legacy raw JSON 恢复、脱敏、workflow partial 节点。
  - `internal/workflow/handlers/modelnodes/result_protocol_test.go`：
    结构化 partial 保 bindings、纯文本降级 partial、reasoning 分离。
  - `server/mcp/collaboration/result_protocol_test.go`：partial 聚合。
- 命令：`go build ./...`、`go vet ./...`、`go test ./...`
  （含 architecture，例外基线 32 不增）、前端 `npm run build`。
- 截图（隔离真二进制 + 脚本假模型 `fake-model-phase4`，
  非真实模型/dsh）：`docs/screenshots-phase4/`
  01-proposal / 02-chat-partial-report（自然语言报告、无 JSON、
  「部分完成」标签）/ 03-task-centre / 04-task-structured-detail。

## 11. 未做 / 风险

- 真实 dsh / 真实本地模型未验证（本环境无）；ACP tool 活动、
  provider tool_calls 均为假数据路径验证。
- Windows 渲染/触控未验证；前端只做了构建 + 桌面截图核对。
- 脱敏是模式网（见 §4 局限）；流式 chunk 拆分秘密可能漏过。
- 审核不独立复跑测试：tests 是子 agent 自报证据，报告已标注。
- phase 不自动 reviewing→completed（Phase 2 合同），如需自动
  收尾另行决策。
- llm 双审批卡等既有问题不在本阶段范围，未动。
