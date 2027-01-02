# CONTEXT_ARCHITECTURE — Phase 1 统一上下文

日期：2026-12-30。对应审计：`AGENT_BUSINESS_AUDIT.md` §1/§7 Phase 1。
结论：后端 Conversation 实体 + Canonical Conversation History 是讨论/工作
两种模式的**唯一事实源**；模式只改变能力/权限，不新建会话、不复制/丢弃
历史。子 agent 只拿独立的 Task Context Package，不继承完整历史。

## 1. 模块落点（复用现有边界）

| 层 | 位置 | 职责 |
|---|---|---|
| Domain (Agent) | `internal/agent/conversation` | Conversation/Entry 实体与条目分类、统一上下文构建服务（`BuildMainContext`）、子 agent 上下文包（`BuildTaskPackage`/`TaskPackage.Render`）、`Store` 仓储接口。纯域逻辑，不依赖 API/Infrastructure/模型供应商类型 |
| Infrastructure | `internal/infrastructure/conversationstore` | SQLite 仓储实现（借用共享 `database.DB` 句柄，无 DDL）；`state.Store.Conversations()` / `storage.DB.Conversations()` 暴露，原始句柄不逃出 Infrastructure |
| Schema | `internal/infrastructure/database` migration v6 | 唯一 schema 所有者，见 §3 |
| Application | `internal/app/chat`（`conversation.go`/`canonical.go`） | 会话 CRUD/模式切换、canonical discuss/work 用例、任务结论同步、legacy 导入。模型调用仍只经 Model Gateway（ADR-0002） |
| Task | `internal/task/task` + `internal/app/tasks` | `SubmitRequest.ConversationID` 绑定派发与会话；`TaskOutcome` 供结论同步。任务状态机/租约/审批不变 |
| API | `internal/api/chat.go` + routes | HTTP/SSE 适配 only，新增会话端点（§6），旧端点不变 |
| Compose | `internal/compose` | 仅装配：把 conversationstore 注入 chat 服务 |
| Frontend | `frontend-src/src/components/Chat.vue` | localStorage 降为缓存+迁移源；发送带 `conversation_id`，不再回放本地 messages |

架构测试守边界：`conversationstore -> agent/conversation` 登记为
Infrastructure→Repository Interface 正式边（与 approvalstore 同类）；
无新上帝包、无 Service Locator、Domain 不依赖 API/Infrastructure。

## 2. Conversation 实体与条目分类

`Conversation{id, title, mode(discuss|task), workspace, legacy_id,
entry_count, created_at, updated_at}`。`mode` 是最后使用的能力模式
（UI/能力提示），不是另一个会话；切换 = 同一行 PATCH。
`legacy_id` 是迁移前的 localStorage 会话 id，保证重复迁移幂等。

Canonical History 是按 `seq`（会话内单调序）排列的条目流，条目分类
（schema CHECK 与域词汇表一致）：

| kind | 含义 | 进 prompt |
|---|---|---|
| `user_message` | 用户消息（含附件引用；明确约束自动 `pinned`） | 是 |
| `assistant_message` | 主 Agent 回答（reasoning 单独存，**不回放**） | 是（仅正文） |
| `tool_call` / `tool_result` | 工具调用与结果，`tool_call_id` 配对 | 是，成对渲染 `[工具调用 name id=…]` / `[工具结果 name id=…]` |
| `proposal` | 方案提案（Phase 3 生产） | 是，标 `【方案提案】` |
| `final_report` | 任务最终结论（`task_id` 绑定） | 是，标 `【最终报告】` |
| `internal_event` | 内部状态事件（mode_switch、task_dispatched…） | **否**（审计/恢复用，不无差别进 prompt） |

未知 kind 在构建时 fail-closed 排除、写入时拒绝。

## 3. 历史存储与 schema v6

migration v6 `conversations-canonical-history`（纯增量）：

- `conversations` + `legacy_id` 部分唯一索引 + `updated_at` 索引；
- `conversation_entries`（FK→conversations `ON DELETE CASCADE`，
  `UNIQUE(conversation_id, seq)`，kind CHECK，
  `(conversation_id, idempotency_key)` 与 `(conversation_id, client_id)`
  部分唯一索引，`task_id` 索引）；
- `tasks.conversation_id TEXT NOT NULL DEFAULT ''`（legacy 列机制 +
  部分索引）。旧任务读作 `''` = 未绑定，行为不变。

写入原子性：`AppendEntry` 在 `BEGIN IMMEDIATE` 事务内先按
idempotency_key、再按 client_id 去重，再以 `MAX(seq)+1` 分配 seq——
daemon 与 collaboration MCP 两进程共享同一文件也不会重复拼接。
用户消息幂等键 `user:<send-key>`、主 Agent 回答 `assistant:<send-key>`
（重试且回答已落库时直接回放已存回答，不再调模型）、任务派发
`task-dispatch:<task-id>`、任务结论 `task-report:<task-id>`。

### 迁移与回滚

- 升级：既有机制先拍 pre-migration snapshot（`pre-migrate-<from>-6-*.db`，
  保留最新 2 份），再单事务跑 v6；失败整步回滚，库停在旧版本。
- 回滚：恢复 snapshot 文件即可（旧二进制遇 v6 库被版本门拒绝打开，
  不会静默降级写坏）。v6 纯增量，无旧数据改写；也可手工
  `DROP TABLE conversation_entries/conversations` 并忽略
  `tasks.conversation_id` 列，但正式回滚路径是 snapshot。
- 兼容旧数据：旧 tasks/workflows/approvals 行原样保留；
  前端 localStorage 旧会话经导入端点迁移（§5），旧客户端不带
  `conversation_id` 时走 legacy 无状态路径（讨论回放 messages、
  任务只取当前 text），API 不破坏。
- 附带修复：migration 机制 ensure-style 重跑早期步骤时，v2 的 legacy
  列会被重新加回 workflows 再由 v5 rebuild 删掉；此前 v5 是最后一步
  靠自身 `disableForeignKeys` 覆盖，v6 暴露了该潜伏问题。现
  `applyMigration` 在任一被重跑步骤需要时关 FK 并在提交前
  `foreign_key_check`。

## 4. 统一上下文构建服务

`conversation.BuildMainContext(entries, mode, WindowPolicy)` 是两种
模式**唯一**的构建入口；同一历史在 discuss/work 下构建出逐字节相同
的消息（测试锁定），模式差异只在 system prompt 的能力说明与执行路径
（直答 vs 派发）。

规则：

- `internal_event` 与 reasoning 不进 prompt；
- tool_call/tool_result 按 `tool_call_id` 配对为原子单位，窗口截断
  整对保留/丢弃；孤儿调用/结果打标保留（“结果未回”“调用记录缺失”），
  不静默丢弃、不伪造；
- proposal/final_report 标类渲染；
- 窗口策略默认 40 turn / 120k chars（历史讨论上限）：超限丢最旧的
  非 pinned 单位，插入一条显式 `[上下文压缩：中间 N 条…]` 标记；
  **首条用户消息（目标）与 pinned 明确约束永远原文保留**，哪怕单独
  超预算（约束优先于窗口）；
- 构建结果带统计（dropped/pinned/excluded_internal/tool_pairs/chars），
  随 discuss 响应 `context` 字段返回，不静默截断；
- 附件：条目只存引用（id/名/mime/kind/size），绝对路径由应用层按 id
  重新推导（不信客户端路径）；图片仅最新用户条目内联（≤4 张，历史
  附件只给路径摘要），与旧行为一致；
- 模型上下文超限仍走既有砍半重试（保留当前轮）。

明确约束识别：用户消息含「必须/不要/禁止/约束/must/never…」等标记
时自动 pinned（确定性安全网，非 NLP 宣称）；应用层也可显式 pinned。

## 5. 子 Agent Task Context Package

`conversation.BuildTaskPackage(priorEntries, objective, opts)` 由主
Agent 侧从 canonical history **蒸馏**，子 agent 在一次性新会话里只
拿到渲染后的包：

```
【子 Agent 任务上下文包】
## 目标 / ## 背景（目标+最近结论+近期摘要，预算封顶，默认 6000 chars）
## 用户明确约束（原文） / ## 已确认方案（最新 proposal）
## 输入（附件路径/引用） / ## 资源（工作区绝对路径）
## 依赖 / ## 预期输出 / ## 验收标准 / ## 禁止事项
```

- 不继承完整历史：背景是封顶蒸馏，tool_call/internal_event/reasoning
  不进包；当前指令单独作目标，不从历史读回冒充背景；
- 禁止事项恒含隔离契约：只拿到本包、不臆测包外上下文、不假设其他
  子 agent 会话状态、结论必须自包含；
- 包是值拷贝，多个包互不共享可变状态（测试锁定）；
- 派发记录为 internal_event（task_dispatched），任务行带
  `conversation_id`；任务终态后 `syncTaskReports` 把结论以
  final_report 写回同一会话（幂等键防重复），切回讨论时主 Agent
  在上下文里看到结论。同步时机：每次 resolve 会话（发送前）与
  GET 会话时，前端任务完成时也会主动 GET 一次。

## 6. API（新增，旧端点兼容）

| 端点 | 说明 |
|---|---|
| `POST /api/chat` | 新增可选 `conversation_id`/`client_message_id`。带 id 走 canonical 路径；不带走 legacy 路径。discuss 响应新增 `conversation_id/entry_seq/context/replayed`；task 响应新增 `conversation_id/context_package`。其余字段不变 |
| `GET /api/chat/conversations` | 列表（新→旧） |
| `POST /api/chat/conversations` | 创建/ensure（`legacy_id` 幂等） |
| `POST /api/chat/conversations/import` | legacy localStorage 批量导入（幂等，返回 legacy→conversation 映射与 imported/duplicates/skipped） |
| `GET /api/chat/conversations/{id}` | 会话 + canonical entries（先同步任务结论） |
| `PATCH /api/chat/conversations/{id}` | title/mode/workspace；模式切换即此调用 |
| `DELETE /api/chat/conversations/{id}` | 删除会话（条目级联） |

未知 `conversation_id` 返回 404（不静默新建，避免已删会话复活）；
会话服务未装配（partial assembly）且请求带 id 时 503 fail-closed，
不假装落库。

## 7. 前端历史迁移

- 首次打开：`restore()` 读 localStorage（缓存）→
  `POST …/import` 导入全部旧会话 → 以后端 entries 渲染当前会话
  （后端为准）；本地有未完成派发/报错重试时不覆盖 UI 状态，
  但模型上下文始终走后端。
- 导入去重：会话按 `legacy_id`，条目按前端稳定 `client_id`
  （发送幂等键派生）或后端内容哈希+同文出现序派生——前端只存
  最近 60 条导致窗口滑动也不会把旧消息重编号成重复。问候语、
  任务通知、报错消息不导入；已完成任务结论导入为 final_report。
- 发送：绑定 `conversation_id` 后不再回放本地 messages（历史以
  后端为准）；首次发送前若未绑定先导入再发送，本条消息由后端
  canonical append 入历史，不重复拼接。导入失败（后端不可达）
  退回本地缓存 + 旧协议，下次打开/发送再试。
- 模式切换：同一 session 的 `conversationId` 不变，只 PATCH mode；
  不复制历史。新对话先建后端会话再绑定；删对话同步删后端。
- localStorage 仍写缓存（离线/降级与刷新恢复 pending 状态），
  但不再是事实源。

## 8. CSS 三问题（随本阶段修）

- 全局 `button` 加 `-webkit-tap-highlight-color:transparent` 与
  outline 重置（`:focus:not(:focus-visible)` 无 outline，
  `:focus-visible` 保留键盘焦点环）：圆形按钮按下无方形半透明框。
- `.dismiss-x` 命中盒改圆形（`border-radius:50%`），`:active`
  取消全局 inset 阴影/位移：按下无大半透明方块，只有内部圆缩放。
- 发光节点：`.node{isolation:isolate}` 固定堆叠上下文，hover/
  选中/抖动的 transform 不再把负层级光晕翻到卡面之上；
  `.head/.body` 以不透明底色 `z-index:1` 盖住卡面内光晕（光晕只
  在卡外），端口标签/Handle 提到 `z-index:3` 防被 body 底色盖住；
  `.node.run::after` 重置继承自 tooltip 的
  left/bottom/width/transform/transition 并定 z-index。

## 9. 验收证据

- 真实构建路径集成测试 `internal/app/chat/canonical_test.go`：
  真 state.db + 真仓储 + 真 Task 服务（假 executor 捕获上下文包）+
  Model Gateway 到假 provider（捕获真实 prompt）：讨论多轮（客户端
  只发新文本）→ 切工作模式同 conversation_id、包引用目标/约束/
  已确认方案 → 任务完成切回讨论，prompt 含 final_report 与目标/
  约束、无 internal_event/reasoning → 重启重开同一 db 历史不重复、
  幂等重放不调模型 → smart_search 工具对完整入历史并在下一轮
  prompt 成对出现 → legacy 导入两次不重复且导入后可直接讨论。
- 域构建器测试 `internal/agent/conversation/context_test.go`：
  模式不变性、条目分类、窗口保目标/约束/工具对原子性、孤儿打标、
  上下文包蒸馏封顶与隔离。
- 仓储测试 `conversationstore_test.go`：seq/去重/模式切换/
  级联删除/重开持久/未知 kind fail-closed。
- migration 测试 `migration_v6_test.go` + 既有 v4 fixture 全程
  升到 v6：旧行保留、snapshot 回滚点、重开 no-op。
- 隔离真二进制冒烟与截图：`docs/screenshots-phase1/`。

## 10. 未做 / 风险

- Proposal 的生产与确认流程是 Phase 3；本阶段只有条目分类、构建
  与上下文包支持（测试以直接落库的 proposal 验证）。
- 主 Agent 阶段状态机（Phase 2）、结果协议（Phase 4）、Workflow
  创建/运行分离（Phase 5）不在本阶段。
- 讨论模式模型 tool_call 仅观测未执行：历史里记录为完整配对并
  注明未执行，不伪造结果。
- 约束识别是关键词安全网，可能漏检隐含约束；pinned 机制已就位，
  后续可由主 Agent 显式标记。
- 前端 entries→气泡映射不展示 tool/internal 条目（后端历史完整，
  UI 折叠展示留待后续）；本地缓存与后端不一致时以后端为准，
  未完成派发/报错重试期间 UI 暂保留本地状态。
