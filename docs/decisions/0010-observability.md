# ADR-0010 Observability 收口（P2-2）

日期：2026-12-29
状态：已实施（Lever_reconstruction 增量重构，行为不变；新增只读查询面）

## 盘点（现状散落处）

- `obs/watchdog/notify` 已在 `internal/observability/` 下（前期
  归位完成，import 已机械更新；ARCHITECTURE.md 表格仍写旧路径，
  本刀修正）。旧路径 `internal/{obs,watchdog,notify}` 无残留
  （边界测试锁定）。
- 日志主体已是 `obs.Logger` JSONL（约 110 处结构化事件），但有
  两处旁路：compose/stores.go 三处 stdlib `log.Printf`（注册表
  损坏告警）、notify.Hub 的 `*slog.Logger` 默认走 slog 文本
  handler 到 stderr，不进 agent.log。cmd/agent 启动提示为面向
  用户的控制台输出，不属日志，保留。
- 追踪靠各记各的 id：task 事件把 task id 塞进 `Event.NodeID`，
  scheduler 事件带 workflow/node，gateway 只记 holder 标签与
  聚合 Stats，adapter 工具调用零记录（ADR-0007 未做项明示），
  agent session id 只在 envelope 里，审批审计散在 engine
  History + storage approvals 两处（api 各自合并）。bus 事件
  无保留、Stats 只有总量——一条链事后无法串联查询。
- 现有 id 体系已够用：task/parent、workflow、node、session
  （runtime.Result.SessionID）、approval 卡 id、lease holder
  标签（chat/direct-chat/workflow-<nodeID>/task id）。不造新 id。

## 决策

- **统一日志/追踪入口（obs 包，零业务依赖）**：
  - `obs.Trace{TaskID, ParentTaskID, WorkflowID, NodeID,
    SessionID, ApprovalID, Holder}` 全为既有 id；`Trace.ID()`
    派生展示用 trace_id（task>workflow>session>approval>
    holder），查询匹配任一 id 字段。ctx 传播
    `WithTrace/TraceFrom`（Merge 语义：子作用域细化不丢父 id）。
  - `obs.With/WithTraceLogger/LoggerFor(ctx, log)` 绑定日志
    （不扩 Logger 接口，旧实现/测试 fake 不变）；日志字段名
    稳定：trace_id/task_id/parent_task_id/workflow_id/node_id/
    session_id/approval_id/holder。
  - `obs.SlogLogger` 把 slog 桥进同一 JSONL；compose 装配时
    `notify.Logger = obs.SlogLogger(a.log)`。
  - stores.go 注册表告警改走 obs.Logger（结构化事件
    registry_read_failed/registry_corrupt_preserved/
    registry_preserve_failed）；无 logger 时 `NewWriterLogger
    (stderr)` 同形状 JSONL，绝不静默。旧 open*Store 签名保留
    （测试不变），生产走 open*StoreLog。
  - `obs.Event` 增 TaskID/SessionID/ApprovalID 字段并镜像进
    Data（既有键优先）；SSE 增 task_id/session_id/approval_id/
    trace_id 字段（纯增量）。task 事件 NodeID 塞 task id 的
    历史形状保留兼容，TaskID 同时正确填写。
- **调用链记录 `obs.Recorder`**：有界环（默认 2048，淘汰分块
  且计数 Dropped，nil 安全、并发安全、回调不阻塞）。五类
  记录 model/tool/agent/approval/event，字段仅身份/耗时/
  token/状态/错误码/简短 detail——无 prompt、无工具输入输出、
  无审批 detail/reason。进程内保留、重启丢失（JSONL 日志与
  task/approval 存储仍是持久记录），不新增持久化。
  - model：gateway `SetObserver`，chat/chat_conversation/
    probe/test_connection/external/busy 每请求一条，ctx trace
    + holder；回调在 gateway 锁外。Stats 记账逻辑零改动。
  - tool：adapter `Registry.Observer`，Invoke defer 记录，
    未知 kind/Gate 拒绝/panic/超时全覆盖恰一条。
  - agent：collab `ACPExecutor.Observe`，每 Dispatch attempt
    一条（session id/usage/耗时/错误码）；provider-direct
    降级不发 agent 记录（gateway model 记录覆盖）。
  - approval：compose 接 `Engine.OnChange`（此前未接线），
    每次卡状态迁移一条（risk/decided_by 入 detail）。
  - event：`Bus.SetSink`，节流后、扇出前每交付事件一条；
    watchdog 节流抑制与关 bus 丢弃不记录，慢订阅者丢弃仍
    有记录。bus 扇出/节流/丢弃计数语义不变。
- **trace 贯穿接线**：task executeOne 把 task/parent/workflow
  注入 execCtx；外层 nodeExecutor 注入 workflow/node；内层
  Executor 经新钩子 `TraceContext` 注入 workflow/node（钩子
  而非 import，workflow 包保持零内部依赖）；handler ctx 直达
  adapter/gateway/子任务创建，子任务 ParentID/WorkflowID 已有
  字段承接。chat 无 id 链，holder=chat 既有标签即身份。
- **一处查询**：`obs.Collect(Providers, Query) Report` 纯读
  汇聚——注入式 Providers（同 wiki.Indexer 模式）：gateway
  Stats 镜像为 obs.ModelUsage（字段对字段、不重算）、审批审计
  条目、metrics 快照、Recorder。`GET /api/observability`
  （requireAuth；trace_id/task_id/workflow_id/node_id/
  session_id/approval_id/kind/errors/limit 过滤）返回 model
  token/耗时/错误（含分模型）+ 审批审计（engine pending+
  全部 decided 与 storage 五状态合并，计数+最近 50，storage
  每状态上限 100 为既有调用形状）+ metrics/bus_dropped/
  queue_depth/pending_approvals + 记录链 + 记录摘要（按
  kind/错误码计数、保留/淘汰数）。诊断包增
  observability.json（limit 500）。前端零改动。

## 验证

- 新增测试：obs trace 合并/绑定日志/recorder 链查询与淘汰/
  Collect 汇聚/slog 桥/bus sink；gateway observer（chat/
  conversation tokens/probe/external holder 串联，Stats 不变）；
  adapter observer（ok/unknown/panic 恰三条）；collab agent
  session 记录（session/parent 串联）；api 端点（401、model/
  审批审计/记录链/metrics 汇聚）；compose 全装配链路（真实
  Build 后 model+tool+approval×2+event 同 workflow/node 经
  HTTP 一处查回）；observability 边界测试（无业务依赖、旧
  路径无残留、workflow 零内部 import）。
- `go build ./...`、`go vet`（observability/model/tools/
  adapter/api/compose/task/workflow）、`go test ./...` 全过。

## 小本本五查

1. 依赖：obs/notify 零内部依赖，watchdog 仅
   infrastructure/resource（资源门读取，P2-3 范畴）；gateway/
   adapter/task/scheduler/compose/api → obs（单向）；汇聚靠
   注入 Providers，observability 不反向 import 业务模块；
   workflow 仍零内部 import（TraceContext 钩子）。无循环，
   边界测试锁定。
2. 模型调用：未动调用点与租约，仍全经 Model Gateway + 单
   模型租约；observer 只在既有记账点旁路记录，probe 只读档/
   external 不占租约语义不变。已知例外同 ADR-0009
   （embedding 直连、cmd/agent 启动 Probe），本刀未改。
3. 状态所有权：Task/Workflow/Approval 状态机与存储零改动；
   Recorder 只读观察、不写业务存储，审批记录经 OnChange
   通知不参与裁决；storage approvals 仍是投影，审计查询
   只读合并两源不合并状态。
4. 节点契约：handler 仍纯执行单次尝试，RunHandler 生命周期
   不变；trace 注入在 executor 门层（外层 nodeExecutor/内层
   TraceContext 钩子），不进 handler 参数/信封/审批 hash
   （inputs 未动，配方与 hash 不受影响）。
5. 前后端一致性：既有接口/信封/SSE 字段不变（SSE 仅增 id
   字段，Data 镜像既有键优先）；新增端点为增量只读面，前端
   未接（见未做）；错误恢复不变（记录失败不影响执行：
   nil recorder/observer 全为 no-op，回调不阻塞、不 panic
   路径有测试）。

## 未做（有意）

- Recorder 不持久化：重启后链记录丢失，靠 JSONL 日志 +
  task/approval 存储回溯；若要跨重启审计，需先定保留/隐私
  策略再落盘，另记 ADR。
- dsh 内核内部工具调用不可见（内核边界 ADR-0005/0008）：
  只记 session 级（id/usage/耗时）；流式 tool 事件仍在任务
  持久事件里，未并入 Recorder。
- 前端无 observability 页面（端点与诊断包已备）；chat 链
  无会话 id 体系（holder=chat），未为聊天新造 id。
- watchdog→resource 依赖未拆（Infrastructure 归位 P2-3）；
  管理面直操（浏览器 UI、注册审批）不发记录，同 ADR-0007/
  0008 管理面边界。
- 审批审计 storage 侧每状态 100 条上限为既有形状，计数在
  超限时为下限；engine 侧为全量。
