# BUSINESS_REFACTOR_REPORT — 主 Agent 业务重构全阶段报告（Phase 1–5）

日期：2026-12-30。范围：`Lever_reconstruction`（原项目 `Lever` 未动）。
起点：Phase 0 只读审计 `AGENT_BUSINESS_AUDIT.md`（v0.40：无主 Agent
循环、上下文不共享、JSON 泄漏、Workflow 创建≈运行、计划链断裂）。
每阶段细节以各阶段文档为准，本报告只汇总与标注验证状态；
**未实际验证的事项一律列在 §8，不标记完成。**

## 1. 总览

| 阶段 | 解决什么 | 文档 |
|---|---|---|
| 1 统一上下文 | 后端 Conversation + Canonical History 为唯一事实源；讨论/工作同会话同历史，模式只切能力；子 agent 只拿 Task Context Package | `CONTEXT_ARCHITECTURE.md` |
| 2 双状态机 | Conversation 阶段（10 阶段）与 Task 状态严格分离；受控转换+CAS+事件同事务；失败不锁死、运行时可交流、重启恢复 | `MAIN_AGENT_STATE_MACHINE.md` |
| 3 Proposal 确认 | 先自然语言方案再结构化提案；绿色 `.btn.ok` 确认是唯一执行入口；版本绑定/幂等/并发单赢家；未确认不建任务不派发不建 Workflow | `EXECUTION_PROPOSAL_PROTOCOL.md` |
| 4 结果协议 | 模型响应分层（正文/思考/工具分离）、子 agent 结构化信封含 partial、主 Agent 确定性审核+自然语言报告、脱敏、流式 kind 分类 | `AGENT_RESULT_PROTOCOL.md` |
| 5 Workflow 决策 | Workflow vs 子 agent 代码门控；不需要时不建；确认创建只保存不运行；附带对话中心 markdown 段间距 0.618em | `WORKFLOW_DECISION_POLICY.md` |

## 2. 改动模块与文件（按阶段）

### Phase 1
- Domain `internal/agent/conversation`（Conversation/Entry、统一
  上下文构建、TaskPackage）；Infrastructure
  `internal/infrastructure/conversationstore`；Schema migration
  **v6**；Application `internal/app/chat`
  （`conversation.go`/`canonical.go`）；Task 绑定
  `conversation_id`；API 会话端点；前端 Chat.vue 历史迁移
  （localStorage 降为缓存）；CSS 三问题（focus/tap 重置、
  dismiss-x 圆角、发光节点 isolation）。

### Phase 2
- Domain `internal/agent/conversation/state.go`（阶段词汇/转换表/
  纯守卫）；Schema migration **v7**；Infrastructure
  `conversationstore/phase.go`（原子转换+事件）；Application
  `internal/app/chat/state.go` 接线与重启恢复；API 阶段端点；
  前端透出 `phase`。Task 状态机未改。

### Phase 3
- Domain `internal/agent/conversation/proposal.go`（提案实体/解析/
  DAG/权限闭集）、`intent.go`（确定性意图门控）；Schema migration
  **v8**（proposals 表）；Infrastructure
  `conversationstore/proposal.go`、`proposal_confirm.go`；
  Application `internal/app/chat/proposal_round.go`（生成门控）、
  `proposal.go`（确认/拒绝/取消）；API confirm/reject/cancel；
  前端提案卡 + `.btn.ok`；compose 注入同一 Recipes 服务。

### Phase 4
- 共享协议下沉 `internal/kernel`（`response.go`/`result_parse.go`/
  `redact.go` + Envelope 结构化字段）；provider/gateway 分层入口；
  ACP 结果分层；`internal/agent/conversation/result.go` 审核报告；
  task/scheduler 信封与 partial 终态；workflow llm/dispatch 节点
  可读化；`internal/app/chat/result_stream.go` 流式分类；任务 DTO
  结构化详情；collaboration MCP 聚合；前端 kind 路由/任务中心
  结构化详情；prompt 汇报合同（全英文）。**无 schema migration。**

### Phase 5（含 markdown 修复）
- Domain 新增 `internal/agent/conversation/workflow_decision.go`
  （213 行：信号/反信号/混合判定）+ `proposal.go` 增加服务器赋值
  的 `Decision` 字段（模型自带值解析时剥离、方案渲染带判定理由）；
- Application `internal/app/chat/proposal_round.go`（366 行：
  决策门控、改方案继承判定、Workflow 草稿结构门控 ≥2 节点+1 边、
  混合须 llm/dispatch 节点、prompt 方法指导）、`proposal.go`
  （341 行：DTO 带 `decision`、确认响应 `run_hint`；确认仍只调
  `recipes.Create`）；
- Prompt `prompt/main-chat.md` 路线方法一句；
- 前端 `Chat.vue`（1216 行，既有大文件）：提案卡「路线判定」行、
  已创建未运行文案；对话中心 markdown 节奏（`.chatwrap` 前缀，
  段距 0.618em，见 WORKFLOW_DECISION_POLICY §6）；
  `tokens.css` 新增 `--sp-0-618-em`/`--sp-0-309-em`；
- 文档 `WORKFLOW_DECISION_POLICY.md`、本报告；截图
  `docs/screenshots-phase5/`。
- 依赖方向：Domain 不依赖 API/Infrastructure；Application 只依赖
  Domain 与同层 Application（recipes/tasks 既有边）；无新包、
  无上帝包/Manager/Service Locator；架构例外基线仍 **32**。

## 3. 新增测试与通过情况

全仓现有测试函数 696 个（`go test ./... -list` 计数，含各阶段新增）。
Phase 5 验收时实际运行并通过：

- `go build ./...`、`go vet ./...`、`go test ./...` 全过
  （含 `internal/architecture`，例外 32 不增）；
- 前端 `npm run build`（vite）通过；
- 各阶段新增测试（均在全量运行内）：
  - P1：`app/chat/canonical_test.go` 真实构建路径集成、
    `conversation/context_test.go`、`conversationstore` 仓储、
    `migration_v6_test.go`；
  - P2：`app/chat/state_machine_test.go`、
    `conversationstore/phase_test.go`、`conversation/state_test.go`、
    `migration_v7_test.go`；
  - P3：`conversation/proposal_test.go`、
    `conversationstore/proposal_test.go`、`app/chat/proposal_test.go`
    （未确认不建任务、并发恰一任务、改版旧按钮失效、Workflow
    创建≠运行、过期/重启）、`migration_v8_test.go`、agent token
    不能确认提案（API 测试）；
  - P4：`kernel/result_protocol_test.go`、provider/scheduler/
    conversation/app-chat/app-tasks/modelnodes/collaboration 各
    `result_protocol_test.go`；
  - P5：`conversation/workflow_decision_test.go`（决策表+模型
    decision 剥离）、`app/chat/workflow_decision_test.go`
    （一次性审计拦截→子 agent 提案、复用信号→workflow 提案→
    确认后 DB tasks/workflows/node_runs 皆 0、混合缺分析节点拦截）。
- 隔离真二进制截图（脚本假模型，非真实模型/dsh）：
  P1 `docs/screenshots-phase1/`、P3 `docs/screenshots-phase3/`、
  P4 `docs/screenshots-phase4/`、P5 `docs/screenshots-phase5/`
  （01 提案确认按钮、02 已保存未运行、03/04 markdown 前/后；
  P5 独立运行经 API 实测：确认后 workflows/tasks 为空，载入画布
  手动 `POST /api/canvas/run` 201 后才出现运行记录；段距实测
  32.9px→8.6px≈0.618×14px）。

## 4. DB / API 变化

- DB：v6 conversations/conversation_entries + tasks.conversation_id；
  v7 conversations 阶段列；v8 proposals 表。均为纯增量，
  预迁移快照为回滚单位，旧二进制被版本门拒绝新库。
  P4/P5 无 schema 变化（P5 `decision` 存既有 `payload_json`，
  旧提案行无此字段、读作 nil，行为不变）。
- API：新增会话 CRUD/导入、阶段转换/取消、提案
  confirm/reject/cancel；`POST /api/chat` 响应增量字段
  （intent/proposal/proposal_note/phase/context 等）；任务 DTO
  增量结构化字段；P5 提案 DTO 增 `decision`、确认响应增
  `run_hint`。全部增量、旧字段不变。

## 5. 旧版兼容

- 无 `conversation_id` 的旧无状态 API 保留旧行为（讨论回放
  messages、任务直派）——前端始终绑会话走提案门控；任务中心
  手动建任务仍是用户本人操作。
- 前端 localStorage 旧会话经导入端点迁移（幂等），导入失败退回
  本地缓存+旧协议。
- 旧 tasks/workflows/approvals 行原样保留；legacy result_json
  信封在 DTO 层恢复可读字段；旧二进制忽略未知 JSON 字段
  （partial 信封在旧二进制降级为 failed，数据不丢）。
- 旧提案（无 decision）/旧配方/旧画布草稿不受 P5 影响；
  Workflow 保存/运行复用既有 recipes/画布/调度器。

## 6. 技术债

- 意图与 Workflow 决策均为关键词安全网：隐含意图漏检/误检可能
  多一轮澄清（不产生错误工作）；无语义分类器。
- 一会话一活跃任务（单模型串行租约取舍）：运行中再派发 409，
  无同会话任务队列。
- 主 Agent 审核为确定性代码，不独立复跑子 agent 自报的测试；
  脱敏为模式网（无标签随机串、跨 chunk 拆分秘密可能漏过）。
- agent token 可达的既有 Workflow 运行入口（画布 run、模板 run、
  agent-ui run_workflow、text2workflow confirm 自填布尔）语义未改，
  靠调度器策略/运行时审批卡约束；是否收紧另行决策。
- `reviewing -> completed` 无自动驱动；讨论模式模型 tool_call
  仅观测未执行；约束 pinned 识别为关键词。
- 既有大文件未拆：`Chat.vue` 1216 行、`acp.go` 1468 行、
  `scheduler.go` 1999 行等（本轮只小改，不借机重构）。
- llm 双审批卡等既有问题不在本轮范围。

## 7. 回滚方式

- 代码：各阶段独立提交面（本仓无 git 时以阶段文档文件清单为准），
  P5 回滚 = 还原 §2 Phase 5 文件 + 删除新增两文件与截图/文档，
  前端重新 `npm run build`。
- 数据：恢复 pre-migration snapshot（v6/v7/v8 升级前自动拍摄，
  保留最新 2 份）；P4/P5 无 schema 变化，旧二进制可直接读新数据
  （语义降级见 §5）。回滚前先停服务，避免双写。
- 前端 dist 为构建产物，随源码回滚后重建，不单独回滚。

## 8. 未验证项（不标记完成）

- 真实本地模型（qwen 等）与真实 dsh 全链路：各阶段均为脚本假
  provider/假模型 + 真 DB/真服务验证；模型是否稳定按协议选
  kind、附提案块、回报结构化信封，未在真模型上验证。
- Windows 渲染/触控/拖拽、Job Object：未验证（Linux 桌面截图 +
  构建验证）。
- 长时运行（72h）、故障注入、真实浏览器节点/搜索外部服务：
  未验证。
- P5 决策词表对真实用户措辞的命中率：只有构造用例表，未做
  真实语料评估。
- 打包与 GitHub 发布：本轮明确不做，未验证。
