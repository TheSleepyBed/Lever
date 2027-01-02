# MAIN_AGENT_STATE_MACHINE — Phase 2 主 Agent 阶段状态机

日期：2026-12-30。对应审计：`AGENT_BUSINESS_AUDIT.md` §7 Phase 2；前置：Phase 1
`CONTEXT_ARCHITECTURE.md`（Conversation 实体 + Canonical History）。
结论：**Conversation 阶段（主 Agent 前台阶段）与 Task 状态（子 agent 任务机器）
严格分离**，阶段转换受控（合法表 + 绑定守卫 + CAS + 事件同事务落库），任务
失败/取消/超时不锁死 Conversation，运行时可交流问进度，重启恢复到正确阶段。
Proposal 生产与确认按钮是 Phase 3、结果协议是 Phase 4，本阶段只把
`proposal_ready`/`waiting_for_approval` 状态与转换守卫就位（可用落库 proposal
条目驱动），不提前做完整 Proposal 机制。

## 1. 模块落点（复用现有边界，无新上帝包）

| 层 | 位置 | 职责 |
|---|---|---|
| Domain | `internal/agent/conversation/state.go` | `Phase` 词汇表、合法转换表、`PlanPhaseTransition` 纯守卫（绑定/一活跃任务/不跳确认）、`PhaseStore` 仓储接口、错误类型。不依赖 API/Infrastructure/Task 包 |
| Schema | `internal/infrastructure/database` migration **v7** | 唯一 schema 所有者，见 §3 |
| Infrastructure | `internal/infrastructure/conversationstore/phase.go` | `TransitionPhase` 原子实现（BEGIN IMMEDIATE + CAS + 事件条目同事务）、`LatestBoundTask` 恢复查询。无 DDL |
| Application | `internal/app/chat/state.go` + `canonical.go`/`conversation.go` 接线 | discuss/dispatch 真实路径驱动阶段、任务结论同步、重启恢复、显式阶段 API 用例（转换/取消方案/取消任务）。模型调用仍只经 Model Gateway |
| Task | `internal/task/task`（**未改**）+ `internal/app/tasks.TaskState` | 任务状态机/租约/审批不变；app 层只观测 status/error_code |
| API | `internal/api/chat.go` + routes | HTTP 适配 only，新增 3 个端点（§6） |
| Frontend | `frontend-src/src/components/Chat.vue` | 最小接线：会话对象透出后端 `phase`，无新 UI 设计 |

架构测试（`internal/architecture`）全量通过，例外未增。

## 2. Conversation 阶段 vs Task 状态边界

- **Conversation Phase** = 主 Agent 在这个会话里的前台阶段（在想、在等确认、
  已派发、正在看结果……）。一会话一个阶段，落 `conversations.phase`。
- **Task Status** = 被派发子 agent 任务自己的机器状态
  （`queued/planning/running/waiting_approval/completed/failed/cancelled/unknown`，
  `internal/task/task` 的 `transition()` 唯一入口，本阶段未动）。
- 两者只通过绑定相连：`active_task_id`（当前阶段跟踪的任务）、
  `active_proposal_id`（待确认方案的 proposal 条目 id）。阶段机**观测**任务
  状态做映射（§5），从不写任务状态；取消任务走任务机器自己的 `Cancel`。
- 任务的 `waiting_approval`（执行途中权限审批卡）≠ Conversation 的
  `waiting_for_approval`（执行前方案确认，Phase 3 按钮）。前者发生时
  Conversation 保持 `running`。
- 一个 Conversation 同时最多跟踪一个活跃（非终态）任务：单模型串行租约下
  第二次派发会被守卫拒绝（409），先取消或等完成；其它会话/任务中心派发不受影响。
- `mode`（discuss/task 能力模式）与 `phase` 正交：切模式不改阶段，阶段推进不改模式。

### 阶段定义

| Phase | 含义 | 绑定 |
|---|---|---|
| `idle` | 空闲，可讨论/派发 | 无（或已关闭） |
| `thinking` | 主 Agent 一轮生成中（含等模型租约）；运行时问进度、改方案也进这里 | 保留 active_task / active_proposal |
| `responding` | 首 token 已出，流式回复中 | 同上 |
| `proposal_ready` | 方案已产出待呈现/确认（Phase 3 生产） | active_proposal |
| `waiting_for_approval` | 方案已呈现，等用户确认 | active_proposal |
| `dispatching` | 派发临界区（守卫已过、任务创建中） | proposal 待消费 |
| `running` | 子 agent 任务执行中（任务机器状态以 `active_task_status` 为准） | active_task |
| `reviewing` | 任务结束（成功/部分成功/unknown），主 Agent 待读 final_report 继续 | active_task |
| `completed` | 本轮工作已收尾确认 | 无 |
| `failed` | 任务失败/超时或讨论轮模型失败；**不锁死**，可继续讨论或重新派发 | 无 |

## 3. Schema v7

migration v7 `conversation-phase-state-machine`（纯增量默认列，预迁移快照为
回滚单位，旧二进制被版本门拒绝 v7 库）：

- `conversations.phase TEXT NOT NULL DEFAULT 'idle' CHECK (phase IN (…10 阶段…))`
- `conversations.phase_version INTEGER NOT NULL DEFAULT 0`（CAS 计数）
- `conversations.active_proposal_id / active_task_id TEXT NOT NULL DEFAULT ''`
- `conversations.phase_updated_at TEXT NOT NULL DEFAULT ''`
- `idx_conversations_active_task` 部分索引。

旧会话读作 `idle/0/无绑定`。阶段事件不另建表：每次转换在同一事务里往
`conversation_entries` 写一条 `internal_event`
（`meta={event:phase_transition, from, to, transition_event, outcome, proposal_id, task_id}`，
`idempotency_key=phase:<key>`），进 canonical history 审计/恢复，上下文构建器
默认排除、不进 prompt。

## 4. 转换表与守卫

合法转换（`state.go: phaseTransitions`，恒等转换 = 幂等 no-op）：

| From | To |
|---|---|
| idle | thinking, dispatching, running（恢复重连） |
| thinking | responding, proposal_ready, idle, running, reviewing, failed, dispatching |
| responding | proposal_ready, idle, running, reviewing, failed |
| proposal_ready | waiting_for_approval, thinking（改方案）, idle（拒绝/取消） |
| waiting_for_approval | dispatching（确认）, thinking（改方案）, idle（拒绝/取消） |
| dispatching | running, waiting_for_approval（派发失败回确认）, idle（中止）, failed, reviewing |
| running | thinking（运行时交流）, reviewing, failed, idle（取消任务） |
| reviewing | completed, failed, idle, thinking（聊结果，关闭 review）, dispatching（后续工作） |
| completed | thinking, idle, dispatching |
| failed | thinking, idle, dispatching, running（恢复重连）, reviewing |

守卫（`PlanPhaseTransition` + store 事务内事实核查）：

1. **合法性**：不在表内 → `ErrIllegalPhaseTransition`（API 409 `phase_conflict`）。
2. **提案绑定**：`proposal_ready` 必须带本会话的 proposal 条目 id；
   `waiting_for_approval`/确认派发必须与 `active_proposal_id` 一致；
   别的会话的 proposal 条目拒绝。**`proposal_ready -> dispatching` 非法**，
   且有待确认方案时直接派发被拒——执行必须过确认阶段。
3. **任务绑定**：`running/reviewing/completed/failed` 的 task_id 必须是
   `tasks.conversation_id` = 本会话的任务；结果转换的 task 必须等于 active_task；
   终态任务不能再进 `running`。
4. **一活跃任务**：active_task 非终态时再派发/attach 另一任务被拒；
   讨论轮结束时任务还在跑必须恢复 `running`、不许落 `idle` 孤儿化任务。
5. **不锁死**：`failed/completed` 永远可 `thinking`（继续讨论）/`dispatching`（重试）；
   讨论轮模型失败进 `failed`，但若任务还在跑则恢复 `running` 且不丢绑定。
6. **并发原子**：`TransitionPhase` 在 `BEGIN IMMEDIATE` 事务内重读行、核事实、
   `UPDATE … WHERE phase_version=?` CAS、写事件条目，一起提交；
   `expected_version` 不符 → `ErrPhaseConflict`。并发转换只有一个赢家。
7. **幂等**：重复 `idempotency_key` 返回当前状态 `applied=false`，不重复写事件、
   不涨版本；恒等转换同理。任务结论同步用 `task-finished:<task_id>` 键，
   重启重放不重复推进。

真实路径接线：

- **讨论轮**：`idle/running/reviewing/completed/failed/proposal_ready/
  waiting_for_approval -> thinking`（CAS 领取，一会话一轮，输家 409）→ 首
  delta `responding` → 轮末按绑定恢复：任务还在跑 `running`、任务已结束
  结果阶段、方案待确认 `proposal_ready`、模型失败 `failed`、否则 `idle`。
- **派发**：`-> dispatching` 是单赢家守卫（从 `waiting_for_approval` 即确认；
  方案待确认未确认/任务运行中在此被拒且不建任务）→ 建任务 → `running`
  绑定 task_id；建任务失败回 `waiting_for_approval`（方案保留）或 `idle`。
  同一 send 幂等重放返回已派发任务，不撞守卫。
- **取消方案**：`proposal_ready/waiting_for_approval -> idle`，清绑定，条目留史。
- **取消执行中任务**：先走任务机器 `Cancel`，Conversation 立即回 `idle`
  （不被任务终态落库时机绑架），final_report 随后同步。

## 5. 任务结论映射与运行时交流

任务终态 → Conversation 阶段（`syncTaskReports` + `syncPhaseWithTask`，
读取/解析会话时同步；讨论轮进行中不抢阶段，轮末恢复）：

| Task status | Phase | outcome |
|---|---|---|
| completed | reviewing | success（部分成功由 Phase 4 协议标记 `partial`，同落 reviewing） |
| unknown | reviewing | unknown（待主 Agent/用户确认，不自动重跑） |
| failed（error_code=timeout） | failed | timeout |
| failed | failed | failure |
| cancelled | idle | cancelled |

- **问进度**：`GET /api/chat/conversations/{id}` 的 DTO 带
  `phase/phase_version/active_task_id/active_task_status/active_proposal_id`，
  不需要模型轮次即可读进度。
- **运行时交流**：`running -> thinking` 合法且保留绑定，轮末恢复 `running`
  （或任务已结束的结果阶段）。注意单模型串行租约：生产环境讨论轮的模型调用
  会在租约上排队到任务让出模型为止（阶段如实记录 thinking→running）；
  状态/进度读取不受租约影响。
- **结束后继续**：final_report 进 canonical history，`reviewing -> thinking`
  时主 Agent 上下文含结论；聊完落 `idle`。

## 6. API（状态层，Phase 3 在此之上做确认 UI）

- `POST /api/chat/conversations/{id}/phase`
  `{to, proposal_id?, task_id?, event?, outcome?, idempotency_key?, expected_version?}`
  → `{conversation:{…,phase,active_task_status}, applied}`；非法/冲突/绑定不符 409。
  注意：显式转 `dispatching` 只是状态层动作，不建任务；执行仍走工作模式派发
  （从 `waiting_for_approval` 派发即确认）/ Phase 3 确认流。
- `POST /api/chat/conversations/{id}/cancel-proposal` → 取消待确认方案。
- `POST /api/chat/conversations/{id}/cancel-task` → 取消 active 任务并回 idle；
  任务已终态则同步结果阶段、`cancelled=false`。
- 会话 DTO（create/list/get/patch/phase 响应）统一带阶段字段；
  discuss 响应带 `phase`，派发响应带 `phase=running`。

## 7. 重启恢复规则

阶段+绑定是持久事实，重启后读回即可；只回收"进程死了留下的进行中阶段"。
恢复在会话读取/解析时懒执行（`recoverPhase`），且**本进程有 live round
（discuss/dispatch 进行中登记）时绝不回收**：

| 重启后读到的阶段 | 恢复动作 |
|---|---|
| thinking/responding（无 live round） | 任务还在跑→running；任务已终态→结果阶段；方案待确认→proposal_ready；否则 idle（`recovery_interrupted_round`，用户条目已在史、重试安全） |
| dispatching + active_task | 按任务状态 → running/结果阶段 |
| dispatching 无 active_task | 采纳本次派发期间已创建的绑定任务（`created_at >= phase_updated_at`，补 dispatch 事件）→ running/结果阶段；没建出任务 → waiting_for_approval（方案保留）或 idle |
| running | 任务终态同步结果阶段；无 active_task → idle |
| idle + active_task 非终态 | 重连 running |
| proposal_ready/waiting_for_approval | 原样保留（重启后仍可确认/取消）；绑定条目已不存在 → idle |
| reviewing/completed/failed | 原样保留 |

前提：chat 服务单进程（daemon）持有 live round 登记；collaboration MCP
进程只共享 state.db 做任务派发，不驱动 Conversation 阶段。跨进程阶段转换
本身由 BEGIN IMMEDIATE + CAS 保证原子。

## 8. 验收证据

真实路径集成测试（真 state.db + canonical store + Gateway 假 provider +
真 Task service 可控 executor），非辅助函数单测：

- `internal/app/chat/state_machine_test.go`
  - 讨论→规划（proposal 条目）→waiting→取消方案→继续交流；新方案→确认派发
    →running→reviewing→讨论读 final_report→idle；跳确认派发 409；非法转换 409。
  - 任务失败→failed→继续讨论（失败报告进上下文）；超时→failed+outcome=timeout 事件→继续。
  - 运行时：进度 DTO（running/running）、第二次派发 409、幂等重放返回原任务、
    问进度讨论轮末恢复 running、取消执行中任务→idle→继续。
  - 重启恢复：waiting 保留、thinking 回收 idle、C 任务完成未同步→reviewing、
    D 派发中崩溃采纳已建任务→reviewing；二次读取版本不变。
  - 并发显式转换 6 抢 1：恰一赢家、版本只涨 1。
- `internal/infrastructure/conversationstore/phase_test.go`：转换+事件同事务、
  非法/外来 proposal/外来 task 绑定拒绝、重复事件幂等、恒等 no-op、8 并发一赢家。
- `internal/agent/conversation/state_test.go`：转换表、绑定守卫、部分成功
  →reviewing、改方案保留绑定、讨论失败不丢运行中任务。
- `internal/infrastructure/database/migration_v7_test.go`：v4 夹具升级 v7、
  默认 idle/0、phase CHECK、索引、预迁移快照、重开 no-op。
- 全量：`go build ./...`、`go vet ./...`、`go test ./...`（含架构测试）通过；
  前端 `npm run build` 通过。

## 9. 未做 / 风险

- Proposal 生产、确认按钮、方案版本/幂等是 Phase 3；本阶段 proposal 靠
  落库条目+显式转换驱动，工作模式直接派发（无方案时）保持 Phase 1 行为。
- 部分成功的结果标记依赖 Phase 4 结果协议；状态层已接受
  `running -> reviewing (outcome=partial)`，但任务结论同步暂只能按
  completed/failed/cancelled/unknown/timeout 映射。
- 一会话一活跃任务是本阶段的明确取舍：运行中再派发返回 409（以前可排队
  第二个任务）。如需同会话任务队列，需在阶段机外另行设计。
- 运行时讨论的模型调用受单模型租约排队（硬规则），阶段机只保证状态可读、
  可交流入队、轮末正确恢复，不承诺与子 agent 并行推理。
- `reviewing -> completed` 暂无自动驱动（主 Agent 审核汇总是 Phase 4）；
  用户继续讨论或显式转换关闭 review。
