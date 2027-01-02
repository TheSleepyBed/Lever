# EXECUTION_PROPOSAL_PROTOCOL — Phase 3 Proposal 与确认机制

日期：2026-12-30。对应审计：`AGENT_BUSINESS_AUDIT.md` §7 Phase 3；前置：
Phase 1 `CONTEXT_ARCHITECTURE.md`（Conversation/Canonical History/TaskPackage）、
Phase 2 `MAIN_AGENT_STATE_MACHINE.md`（10 阶段状态机、proposal_ready 不能直达
dispatching、waiting_for_approval、CAS/事件/恢复）。
结论：**主 Agent 先在对话中心给自然语言方案，再生成结构化 Execution
Proposal；未确认绝不创建执行任务、绝不派子 Agent、绝不创建 Workflow。**
确认是唯一执行入口，版本绑定、幂等、并发单赢家。

## 1. 模块落点（复用现有边界，无新上帝包）

| 层 | 位置 | 职责 |
|---|---|---|
| Domain | `internal/agent/conversation/proposal.go` | Proposal 实体/状态/版本语义、模型块提取、解析/规范化/校验（步骤依赖 DAG、角色与权限闭集词表、需求明确性）、`ProposalStore` 仓储接口、错误类型。不依赖 API/Infrastructure/Task 包 |
| Domain | `internal/agent/conversation/intent.go` | 确定性执行意图门控（讨论/执行/创建 Workflow/不明确）与文字确认识别。保守关键词安全网，不是 NLP 宣称 |
| Schema | `internal/infrastructure/database` migration **v8** | 唯一 schema 所有者，见 §5 |
| Infrastructure | `internal/infrastructure/conversationstore/proposal.go`、`proposal_confirm.go` | Proposal 仓储：创建版本（supersede+提案条目+阶段同事务）、查询、拒绝/取消、过期、确认 claim/finalize/release。无 DDL；复用 phase 事务 helper |
| Application | `internal/app/chat/proposal_round.go` | 生成门控：协议 prompt、意图、解析校验、Workflow 配方校验、流式 JSON 块过滤 |
| Application | `internal/app/chat/proposal.go` | 确认/拒绝/取消用例：claim 后经现有 Task Engine（`app/tasks.Create`+TaskPackage）派发，或经配方库创建 Workflow（不运行） |
| Application | `internal/app/chat/canonical.go` | 讨论/工作统一主 Agent 轮次（`mainRound`）：自然语言方案→提案门控；两模式都不建任务 |
| API | `internal/api/chat.go` + routes | HTTP/SSE 适配 only，新增 confirm/reject/cancel 端点（§6） |
| Compose | `internal/compose` | 仅装配：同一 Recipes 服务注入 Chat（Workflow 创建） |
| Frontend | `frontend-src/src/components/Chat.vue`、`style.css` | 提案卡片 + 绿色椭圆 `.btn.ok` 确认按钮 + 拒绝按钮，状态与后端同步 |

架构测试（`internal/architecture`）全量通过，例外未增。Domain 不依赖
API/Infrastructure；Application 只依赖 Domain 与同层 Application；
Infrastructure 只实现 Domain 仓储接口；compose 只装配。

## 2. 生成：先自然语言方案，再结构化提案

一轮主 Agent 回复（讨论与工作模式同一轮次、同一 canonical history）：

1. **自然语言方案**在回复正文：目标、做法、风险、如何验证。流式输出时
   结构化块被服务端过滤，原始 JSON 永不流给用户、永不进 canonical history。
2. **结构化块**（仅当下述门控全过时模型才应附，代码强制校验）：

   ````text
   ```lever-proposal
   {"kind":"execution","title":"...","objective":"...","summary":"...",
    "role":"coder","steps":[{"id":"step-1","title":"...","detail":"...",
    "depends_on":[],"acceptance":"..."}],
    "acceptance":["..."],"expected_output":"...","risks":["..."],
    "assumptions":["..."],"open_questions":[],"permissions":["workspace_write"]}
   ```
   ````

3. **门控（全部代码强制，不靠 prompt）**：
   - **意图**：讨论模式由确定性分类器判定最新用户消息；工作模式开关本身
     是明确执行意图（需求含糊时仍为不明确，先澄清）。普通问答/讨论/分析
     即使模型附了块也剥离、不生成提案、不出现按钮；需求不明确继续讨论。
   - **解析**：严格围栏标记提取（正文里普通 JSON 不算提案）、单块、JSON
     解码；身份/生命周期字段（id/version/status/过期）服务端赋值，模型
     给的一律丢弃。
   - **规范化**：kind/role/permission 别名折叠、步骤 id 补齐、列表清洗；
     planner（只规划不执行）规范化为 operator；所有改写记入 `warnings`。
   - **校验**：title/objective 必填；`open_questions` 非空即需求不明确、
     不生成；步骤 1–12、id 唯一、depends_on 只引用已有步骤、无自依赖、
     无环（DAG）；验收标准或预期输出必填；workspace 必须是绝对路径，
     且在会话工作区之外必须声明 `outside_workspace` 权限。
   - **权限**：闭集词表 `workspace_read/workspace_write/outside_workspace/
     network/browser/shell/workflow_create`。模型只能**请求**；词表外
     （admin/unrestricted/bypass_approval…）整份提案拒绝。确认是用户授予
     该范围，执行时仍走现有运行时权限/审批系统。
   - **类型匹配意图**：要求创建 Workflow 却给 execution 提案（或反之）
     拦截不生成——创建与执行/运行是两件事。
   - **状态**：已有任务执行中不生成新提案（一会话一活跃任务，Phase 2）。
   - Workflow 创建提案的定义另经配方校验器（节点类型、边/DAG、密钥与
     保留字段剥离），存的是消毒后的预览；校验不过不生成、不创建、不运行。
4. 门控不过时回复正文照常呈现，并附 `proposal_note` 说明为何未生成
   （未通过校验/需求不明确/模型未附块）；旧待确认提案不受影响。
5. 用户打字「确认执行」不是确认：回复指向绿色按钮，不生成新版本、
   不执行——确认只能走版本绑定的按钮/API。

确认后派发的子 Agent 只拿 Task Context Package（目标/背景蒸馏/用户
明确约束/已确认方案=该版本提案原文渲染/输入/资源/依赖/预期输出/
验收/禁止事项），不继承完整历史（Phase 1 隔离契约不变）。

## 3. Proposal 结构、状态与版本

`Proposal{id（血统）, conversation_id, version, kind, status, title,
objective, summary, role, workspace, steps[], acceptance[],
expected_output, risks[], assumptions[], open_questions[],
permissions[], inputs[], attachments[], timeout_ms,
workflow_name, workflow, warnings[], entry_id, result_kind,
result_id, expires_at, created_at, updated_at, decided_at}`

- `kind`：`execution`（确认后派发一个子 Agent 任务，步骤按依赖串行
  执行，单模型租约不变）/ `workflow_create`（确认后只创建保存
  Workflow 定义，**不运行**）。
- `status`：`pending → confirmed（claim）→ executed/created`；
  终态 `superseded/rejected/cancelled/expired/executed/created`。
- **版本**：修改提案（待确认时继续讨论并生成新块）同一血统
  `version+1`，旧 pending 版同事务置 `superseded`。旧确认按钮携带
  旧版本，确认时被拒（409），不能执行旧版。
- **过期**：默认 24h（`Service.ProposalTTL` 可调）。读/确认时惰性
  过期：置 `expired`、阶段回 idle、不建任务，会话可继续。
- **拒绝/取消**：置终态、阶段回 idle、不建任务不派发，会话可继续
  交流；之后新执行意图开启新血统 v1。
- 提案条目以 `kind=proposal` 进 canonical history（内容为人类可读
  方案渲染，meta 带 proposal_id/version/kind），阶段机
  `active_proposal_id` 绑定该条目 id（Phase 2 语义不变）。

## 4. 确认：唯一执行入口

`POST /api/chat/conversations/{id}/proposals/{proposalId}/confirm`
body `{version, idempotency_key}`。后端在 claim 事务内校验：
Proposal ID、Conversation ID、Version、Status=pending、未过期、
阶段绑定（`active_proposal_id` 正是该版本条目且阶段在
proposal_ready/waiting_for_approval）。用户权限：仅主人会话——
agent token 白名单不含 `/api/chat`，子 Agent 不能确认自己的提案。

- **单赢家**：`pending → confirmed` claim + 阶段
  `waiting_for_approval → dispatching` 同事务；并发点击恰一赢家，
  其余 409。
- **幂等**：已 executed/created 后重复点击返回已记录结果
  （`replayed=true`），不重复建任务/配方。任务创建本身以
  `proposal:<id>:v<version>` 为幂等键，claim 后崩溃、过期 claim
  （>2min）重复确认可安全续跑同一任务。
- **派发失败**（任务服务不可用/创建失败）：claim 释放回 pending +
  waiting_for_approval，用户可重试或取消，永不卡在 dispatching。
- **执行**：经 `app/tasks.Create`（现有 Task Engine/Application
  边界）派发，任务行绑 `conversation_id`，阶段
  `dispatching → running`，结论照常以 final_report 回会话。
- **Workflow 创建**：经配方库 `recipes.Create` 保存定义，阶段回
  idle，响应 `created=true, running=false`；运行是之后用户在
  画布/配方库的独立动作，本阶段不合并。
- 显式阶段 API 不能绕过：有 pending 提案时 `POST .../phase` 转
  dispatching/idle 被拒（409），只能走确认/拒绝/取消。
- 工作模式发送本身不再直接派发：它只生成提案。无
  `conversation_id` 的旧无状态 API 无会话可绑提案，保留旧直派
  行为（兼容 Phase 1 承诺）；前端始终绑会话，走提案门控。

## 5. Schema v8 与迁移/回滚

migration v8 `execution-proposals`（纯增量新表，预迁移快照为回滚
单位，旧二进制被版本门拒绝 v8 库）：

- `proposals(id, version, conversation_id FK→conversations CASCADE,
  kind CHECK, status CHECK, title, payload_json, entry_id,
  idempotency_key, confirm_key, result_kind, result_id,
  expires_at, created_at, updated_at, decided_at,
  PRIMARY KEY(id, version))`；`payload_json` 是规范化后的提案体，
  生命周期以列为准。
- 部分唯一索引：一会话至多一个 pending/confirmed 版本
  （跨进程强制）、生成幂等键唯一。
- 旧会话无提案行，行为不变；回滚恢复 snapshot 即可。

重启恢复：pending 提案与阶段绑定都是持久事实，重启后仍可确认/
拒绝；过期在读取时惰性处理；dispatching 崩溃沿 Phase 2 恢复
（采纳已建任务或回 waiting），提案 claim 续跑见 §4。

## 6. API

| 端点 | 说明 |
|---|---|
| `POST /api/chat`（带 conversation_id） | 讨论/工作统一主 Agent 轮次；响应新增 `intent/proposal/proposal_note/phase`，`reply` 为自然语言方案（无原始 JSON）。未确认响应无任务 id |
| `GET /api/chat/conversations/{id}` | 新增 `proposals`（全部版本）+ `active_proposal`（待确认者或 null） |
| `POST /api/chat/conversations/{id}/proposals/{proposalId}/confirm` | `{version, idempotency_key}` → 执行派发或 Workflow 创建；重复点击幂等返回原结果 |
| `POST .../proposals/{proposalId}/reject` | `{version, reason?}` → 拒绝，不建任务 |
| `POST .../proposals/{proposalId}/cancel` | `{version}` → 取消，不建任务 |
| `POST /api/chat/conversations/{id}/cancel-proposal` | 既有端点：取消当前 pending 提案（含提案行状态） |

错误：提案不存在/不属于该会话 404；版本不符/已失效/并发输家/
阶段绑定不符 409 `proposal_conflict`；已过期 409
`proposal_expired`；version 缺失 400。

## 7. 前端

- 新增 `.btn.ok`（复用 `--ok` 设计令牌，与 `.btn.primary/.danger`
  同构，椭圆 pill 形）：执行提案文案「确认并开始执行」，Workflow
  创建提案文案「确认创建 Workflow」，旁置「拒绝方案」次按钮。
- 提案卡片（标题/版本/状态/目标/步骤与依赖/验收/请求权限）跟在
  自然语言方案气泡后；**只在有效待确认提案显示按钮**：卡片
  id+版本与后端 `active_proposal` 一致、pending、未过期。旧版本/
  已拒绝/已取消/已过期/已执行卡片只显示状态。
- 状态同步：发送响应、确认/拒绝响应、`GET` 会话（切换/刷新）都
  以后端 `active_proposal` 为准；确认失败自动重新拉取同步，
  按钮随之消失或更新。刷新后运行中任务恢复轮询。
- 任务模式文案更新：先出方案和提案，确认后才执行。

## 8. 验收证据

- Domain `internal/agent/conversation/proposal_test.go`：块提取/
  剥离、规范化、DAG 环/悬空/重复、权限越界、open_questions、
  planner 规范化、意图分类表。
- Store `internal/infrastructure/conversationstore/proposal_test.go`：
  创建/改版 supersede/旧版 claim 拒绝、8 并发 claim 恰一赢家、
  finalize 后重复确认幂等、拒绝/过期回 idle、重启后 pending
  仍可 claim。
- Application `internal/app/chat/proposal_test.go`（真 state.db +
  Gateway 假 provider + 真 Task 服务 + 真配方库）：普通问答模型
  强行附块不生成、未确认不建任务、错版本/跨会话确认拒绝、6 并发
  确认恰一任务、重复确认不重复、改版旧按钮拒绝、拒绝后继续交流、
  含糊/无效/无块不生成、Workflow 创建与运行分离（创建后任务数
  0、重复确认不重复配方）、过期不建任务、重启恢复待确认提案。
- Phase 1/2 集成测试更新走提案→确认链路（守卫断言保留）；
  migration v8 测试；agent token 不能确认提案（API 测试）。
- 全量 `go build/vet/test ./...`（含架构测试）、前端 `npm run build`。
- 隔离真二进制截图：`docs/screenshots-phase3/`（自然语言方案 +
  绿色椭圆确认按钮、点击后状态）。

## 9. 未做 / 风险

- Workflow 适用条件判定与运行入口是 Phase 5；本阶段只保证创建
  提案、确认创建、创建≠运行。模型生成节点定义的可靠性取决于
  模型；校验失败时不生成并说明原因，不伪造。
- 意图分类是保守关键词门控：隐含执行意图可能被判讨论（用户说
  「执行/开始做」或开工作模式即可），明确动词的讨论句可能误判
  执行——但仍需模型附有效块且用户点确认才执行，误判不产生工作。
- 一次确认派发一个子 Agent 任务（步骤在其内串行）；多子 Agent
  编排/同会话任务队列不在本阶段（Phase 2 一活跃任务取舍不变）。
- 旧无状态 API（无 conversation_id）与任务中心手动建任务仍可
  直接派发：那是用户本人操作，不是主 Agent 提案路径；前端主
  链路已全走提案门控。
- 结果协议（信封正文/主 Agent 审核汇总）是 Phase 4，本阶段未动。
