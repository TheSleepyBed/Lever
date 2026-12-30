# ADR-0015 数据所有权四项处置

日期：2026-12-30
状态：已接受（其中两项"统一事实源"待用户拍板，见下）

背景：迁移第三块（api 编排下沉）顺带处置 MIGRATION_PLAN M12/M13
登记的数据所有权问题。四项逐项写清现状、风险、本轮处置、建议与
需拍板点。原则不变：行为不变优先；涉及数据迁移、旧数据兼容、
状态机联动的，不擅自执行。

## 1. 审批双事实源（approvals.json vs storage.approvals）

### 现状

- Engine 卡：`policy/approval.Engine` + `registrystore` 落
  `dataDir/approvals.json`。写入方主要是 workflow handlers
  （workflow/node 卡），以及 scheduler-only 场景下由合并层补建的
  engine 卡。卡含 files/commands/hash/content_hash/scope/expiry/
  role/reversible/action/path/reason。
- Storage task 审批行：`storage.approvals` 表。写入方是
  `task/task` 的 `suspendForApproval`（dispatch task 挂起等审批，
  ID 形如 `approval-...`），含 task_id/workflow_id/level/subject/
  detail/status/decided_by/created/decided/expires；决策经 task
  service `Approve`，另有 `DecideApprovalsByTask` 批量决定。
- 两类卡总体是不同人群（workflow/node 卡 vs dispatch task 卡），
  但展示合并时可能同 workflow 关联。合并、去重
  （workflow_id/node_id/task_id，皆空时用 id）、四路决策解析
  （engine id / storage task id / `ap_<wf>_<node>` / wf+node）、
  历史与审计合并，原先散在 api 层。

### 风险

- 双写双读：同一审批语义两套字段、两套终态规则；engine 已决定/
  过期/取消卡为终态、不得被 fallback 复活（P1-6）这类约束只在
  合并层成立，新增写入方很容易绕过。
- 备份/恢复两处：approvals.json 与 state.db 需同点备份，否则
  恢复后卡与任务状态对不上。
- 审计口径靠合并层拼装，任一源字段变化都会静默改变审计形状。

### 本轮处置（已做）

- 合并点收口到唯一一处：`internal/app/approvals` 服务承接
  Merged/History/Decide/CancelFor/AuditEntries/CardActionPath/
  PendingApprovals，决策互斥锁随迁；storage 行经消费方接口
  `TaskApprovals` 访问（compose 适配）。api handler 只解码/写响应。
- **没有统一事实源**：两源的写入方、落盘格式、终态语义逐字保留。

### 建议与需拍板

统一涉及：字段语义合并（engine 的 hash/files/expiry vs storage
的 level/subject）、存量数据迁移、备份恢复、旧版本回退兼容、
task 状态机联动。两个方向供选，未拍板前不执行：

- A. 以 Policy & Approval engine 为唯一审批事实源：storage 行
  降为投影（或迁入 engine），task 挂起/恢复改走 engine 事件。
  优点：审批语义一处定义；代价：task 状态机改造面大。
- B. 以 DB 为唯一源：approvals.json 迁入 DB 表，engine 变为
  DB 之上的领域服务。优点：与 tasks 同库同备份、查询/审计简单；
  代价：engine 持久化层重写、跨进程（collaboration MCP）读写
  同库的既有约束要一并设计（见第 2 项）。

拍板时需一并定：历史审批保留期、迁移脚本与回滚、升级兼容测试
（旧 approvals.json + 旧 state.db 各一份 fixture）。

## 2. state.db 双句柄双 schema

### 现状

- 同一文件 `dataDir/state.db` 两个包各开一个句柄：
  `infrastructure/state.Open`（cmd/agent 打开，workflow/node_runs/
  workflow events 的写入方）与 `infrastructure/storage.Open`
  （agent/daemon core 打开，tasks/task 审批/task events/model
  lease 的写入方）。collaboration MCP 进程经 daemon core 打开同一
  文件，跨进程共享是既有设计约束。
- 两包共用 `infrastructure/sqlite.Durable` 预设（DELETE journal、
  FULL、FK、busy_timeout、单连接）。不用 WAL 是有意的：短命
  collaboration 进程关闭时 unlink `-wal/-shm` 会孤立 daemon 句柄
  的写入（2026-12-27 事故记录）。
- Schema 重叠：两边都建 `workflows`、`events`，定义不同
  （storage 版 workflows 多 definition_json/version，events 多
  task_id；storage 用 legacyColumns 给旧表补列）。events 表被两边
  共同写不同维度行。
- storage 有一批疑似死方法/死表：`UpsertWorkflow`、`UpsertTemplate`、
  `AddArtifact`、`UpsertMemoryIndex`、`UpsertMCP`、`UpsertSkill`、
  `UpsertSession`、`AddSnapshot`、`AddTaskStep` 生产代码无调用方
  （只有 storage 测试引用）；对应表 `task_steps`、
  `workflow_templates`、`artifacts`、`memory_index`、`mcp_registry`、
  `skill_registry`、`sessions`、`snapshots` 基本只有 schema。

### 风险

- 双 schema 所有者：任一边改表都要考虑另一边的 CREATE IF NOT
  EXISTS 与补列逻辑，升级顺序敏感；新字段加在哪边没有规则。
- 双句柄同文件：锁竞争靠 busy_timeout 兜底；任一边的长事务会
  拖住另一边（含跨进程 collaboration）。
- 死表/死方法误导后续开发以为有现成仓储，实际写入路径在别处。

### 本轮处置（已做 / 未做）

- 未合并句柄、未删死表/死方法：属 MIGRATION_PLAN M12 范围，
  需迁移脚本与升级兼容验证，不在本轮行为不变前提内。
- 本轮只把 api 侧对两者的直连全部下沉（app/tasks、app/workflows
  经登记例外持有 state.Store；storage 事件/审批行经消费方接口），
  为将来单所有者改造缩小触点。

### 建议与需拍板

- 单一 schema 所有者：一个包负责全部建表/迁移，另一包的类型
  （workflow/node_run 行）迁为领域类型 + 仓储接口；打开者唯一，
  collaboration 进程模型（直开同库 vs 经 daemon）一并定。
- 死表分阶段：先停写确认（已无写入）→ 备份说明 → 迁移脚本删表
  → 删死方法；每阶段带旧库 fixture 升级测试。
- 拍板点：是否接受一次带迁移脚本的版本（用户需备份 dataDir）、
  collaboration 是否继续直开 DB。

## 3. Gateway nil 直连后门

### 现状（调查发现三处，不止计划登记的两处）

1. 原 api/chat discuss：gateway nil 时直连 provider
   `ChatConversation`，绕过单模型租约与记账。
2. 原 api/settings 连接测试：gateway nil 时直连 `TestConnection`。
3. `workflow/handlers.chatWithLease`：deps 或 gateway nil 时直连
   `LLM.Chat`；且 deps 为 nil 时还会因 `a.LLM` panic（潜在 bug）。
4. 另：`agent/envreport` 在 LLM 非 nil 而 Gateway nil 时
   `s.Gateway.Probe` 会 panic（同类潜在 bug）。

生产装配事实：compose 中 provider client 非 nil 时必然
`gateway.New(llm, acquire)`，gateway nil 等价于 llm nil 或
partial/test assembly。因此 fail-closed 不改变生产行为，只改变
未完整装配/测试替身行为。

### 本轮处置（已做，行为不变 + 测试）

- chat discuss 下沉 `app/chat`：gateway nil 返回原 llm-nil 的
  503 `provider_unavailable` /「模型客户端未就绪」。
- settings 连接测试下沉 `app/settings`：gateway nil 返回
  `TestResult{OK:false, Error:"model gateway unavailable"}`，
  不再直连 provider。
- handlers `chatWithLease`：deps/gateway nil 返回明确错误
  `model gateway unavailable`，不直连、不 panic；调用方
  （llmViaProvider、dify 两处）原错误信封路径不变。
- envreport 改消费方接口 `ModelProbe`（Probe + Endpoint），
  compose 适配 gateway+client，任一 nil 即整体 nil；同时清掉
  envreport→gateway/provider 两条架构例外。
- 测试：`TestChatWithLeaseFailsClosedWithoutGateway`、
  `TestDiscussFailsClosedWithoutGateway`、
  `TestConnectionFailsClosedWithoutGateway`；既有 chat/settings
  测试装配改为注入 `gateway.New(llm, nil)`（nil acquirer 租约
  为空操作但仍记账，外部行为与原直连一致）。

结论：模型调用只剩 Gateway 一条路（ADR-0002 落实），无后门。

## 4. DSHAvailable 两处不一致

### 现状

- compose：`core.Executor.DSHAvailable = dshPath() != ""`
  （仅 core.Executor 与 llm 非 nil 时设置）。
- handlers wiring：`DSHAvailable = dshPath() != "" && core != nil`。
- 使用方：task scheduler collab executor（不可用则 direct chat
  fallback）、workflow handlers `dshAvailable()`（子 agent 路径）。

### 等价性

`dshPath()` 经 envreport `DSHPath()` 或 fallback
`core.DSH.DiscoveredPath()`；envreport 仅在 Core 与 Core.DSH
皆非 nil 时才可能返回非空。因此 `dshPath() != ""` 蕴含 core
非空，handlers 的 `&& core != nil` 冗余，两定义在可达状态下
等价——是写法不一致，不是行为不一致。

### 本轮处置（已做）

- 单一来源：`App.dshAvailable()`，两注入点共用同一方法值。
- 测试：`TestDSHAvailableSingleSource` 锁定无 core 时为 false
  且 handlerDeps 注入与 App 定义同源不分叉。

## 验证

每步 `go build ./...` + `go vet ./...` + `go test ./...` 全绿
（工具链 ~/workspace/tools/go/bin/go）。架构例外棘轮 59 → 47：
api 例外边清零、collaboration MCP 改走 app/tasks、envreport 与
policy 跨模块边清除，新增 app→state/storage 三条登记例外
（原 api 直连边下沉一层，M12 再评估）。
