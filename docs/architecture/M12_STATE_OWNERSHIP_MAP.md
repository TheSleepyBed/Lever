# M12 State 所有权地图（第一阶段：只设计，不改生产代码）

依据：ADR-0015 §2、用户拍板（统一 state.db Schema 所有权归
Infrastructure Database 模块；state 类型按实际业务所有权迁移，不机械
搬引用）。证据：2026-12-30 快照实测计数。

## 1. 计数口径纠正：176 不可复现，以实测为准

"176 处"在当前快照下任何常见口径都对不上（最接近：生产代码
Workflow+Node+Envelope+Store 四符号 grep 命中 170）。本设计采用可复现
口径：真正 import `lever/internal/infrastructure/state` 的文件中
`state.<导出符号>` 代码引用次数，排除 state 包自身与注释提及。

| 口径 | 生产 | 测试 |
|---|---|---|
| import 边 | 25 文件 / 16 包 | 18 文件 / 8 包 |
| `state.X` 代码引用 | **515** | **395** |
| distinct 符号 | 65 | 47 |
| 包×符号组合 | 149 | 95 |

按符号类别（生产）：核心类型 Workflow/Node/Envelope/ErrInfo/NodeRun
193（37.5%）；NodeType+29 常量 128（24.9%）；NodeStatus+9 常量 80
（15.5%）；WorkflowStatus+8 常量 56（10.9%）；Envelope 状态常量+
Normalize 29（5.6%）；SideEffect+4 常量 19（3.7%）；Store/Open/
AcquireInstanceLock 10（1.9%）；Valid*Transition/Err* 0。

**结论：98% 是领域类型与枚举，只有 1.9% 是仓储/打开/锁。** 这是
"共享内核住错层"，迁类型与合句柄/删死表是两件可分离的事：前者不动
DB，后者动 schema，实施时分开排期。

## 2. 逐项分类与迁移归属（按引用方包，生产 515 处）

| 引用方包 | 次数 | 实际用途 | 所有权判断 | 迁移归属 |
|---|---|---|---|---|
| task/scheduler | 190 | Workflow/Node/Envelope/NodeRun+双状态机+Store 接口（已有消费方接口 storeIface `scheduler.go:71-79`） | workflow 运行时 | 类型→workflow 域/kernel；Store→消费方接口（已接口化，New 改收接口 `scheduler.go:187`） |
| policy/policy | 130 | Node+NodeType 常量 94+SideEffect+Envelope 裁决输入 | policy 裁决输入 | 只依赖 kernel 值类型（NodeType/SideEffect/Envelope）+ policy 自有 NodeSpec 输入，不依赖 workflow 聚合 |
| workflow/handlers | 76 | Envelope/Node/ErrInfo 执行契约；Store 字段实际只调 NodeRuns 1 处（`handlers_dify.go:185`） | 节点执行契约 | 类型→kernel/workflow；Store→单方法消费方接口 |
| app/tasks | 33 | NodeRun/状态映射 DTO 读模型；具体 Store（`tasks.go:72`） | 任务中心读模型 | 读接口（GetWorkflow/ListWorkflows/NodeRuns/Events/DeleteWorkflow） |
| app/convert | 21 | canvas/template↔持久化 workflow 翻译（`convert.go:417,432`） | 翻译层 | 随 workflow 类型走，翻译目标改为 workflow 域类型 |
| tools/adapter | 17 | Envelope 状态常量 14 | 工具结果信封 | kernel Envelope |
| tools/tools | 15 | Envelope/ErrInfo | 工具结果信封 | kernel Envelope |
| task/cron | 8 | 构造 Workflow/Node 触发 | 定时触发构造 | workflow 域类型（构造方） |
| tools/browser/search/fetch | 各 5 | Envelope/ErrInfo | 工具结果信封 | kernel Envelope |
| app/canvas | 3 | Store+Workflow/NodeRun 读（只调 GetWorkflow/NodeRuns） | 读模型 | 读接口 |
| app/workflows | 2 | Store+Workflow | 读模型 | 读接口 |
| compose | 2 | 仅 *state.Store 类型 | 纯装配 | 装配 database/仓储实现 |
| cmd/agent | 2 | Open+AcquireInstanceLock（`main.go:149,126`） | 进程入口 | database.Open + 锁叶包 |
| agent/daemon | 1 | AcquireInstanceLock 转发（`daemon.go:31`） | 与 workflow 无关的锁 | 锁叶包 |

测试侧 395 处随生产迁移同步改 import，不单独设计；api 生产代码已零
引用 state（仅测试 5 处）。

逐符号生产总数（Top）：Envelope 70、Node 58、Workflow 30、ErrInfo 19、
NodeRun 16、NodeStatusSucceeded 17、EnvelopeFailed 13、
NodeStatusAwaitingApproval 11、NodeStatusFailed 11、其余状态/类型常量
各 ≤9；Store 7、NormalizeEnvelopeStatus 7、AcquireInstanceLock 2、Open 1；
ValidWorkflowTransition/ValidNodeTransition/ErrNotFound/
ErrAlreadyExists/ErrInvalidTransition/IsTerminalNodeStatus/
InstanceLockFile/NodeStatusReady 生产+外部测试零引用（仅 state 自身
测试用），调用方不检查哨兵错误——迁层时保留定义随类型走，不删除
（删除是独立清理，需单独确认）。

## 3. 三套同名模型：迁层前必须先定分工

- `state.Node/Workflow/Envelope`（`types.go:100,174,155`）：持久化版，
  Workflow 带 Status/时间戳，Node.Role 是 string，Envelope 带 Error。
- `workflow/workflow.Node/Workflow/Envelope`（`workflow.go:203,221,230`）：
  契约版，Role 闭枚举、Workflow 无 Status、Envelope 无 Error；NodeType
  29 常量与 SideEffect 4 常量与 state 逐字重复（`workflow.go:25-55,137-143`）。
- `task/task.Envelope`（`task.go:73`）：任务版，多 TaskID、无 Error/Version。
  Envelope 状态常量三处重复定义。

且 scheduler/policy/tools 目前不 import workflow/workflow：类型全迁
workflow 域会新增 policy→workflow、scheduler→workflow、tools→workflow
跨模块边；全迁共享 kernel 叶包则 16 包只换 import，但 kernel 与
workflow/workflow 的重复定义仍需处置。

### 设计决定（按实际所有权，不机械搬）

1. **共享 kernel 叶包**（零业务依赖，登记为例外叶包，同 ADR-0011 先例）：
   Envelope/ErrInfo/Envelope 状态常量/NormalizeEnvelopeStatus、
   NodeType+29 常量、SideEffect+4 常量、NodeStatus/WorkflowStatus 枚举
   与常量。理由：policy/tools/handlers/scheduler 四方共用的值类型，
   无行为所有者争议；kernel 不 import 任何业务包，不新增业务边。
   workflow/workflow 与 task/task 的重复常量改为引用 kernel（值不变，
   线缆契约不变），三套 Envelope 状态常量收敛为一处定义。
2. **Workflow 域**（internal/workflow/workflow）：Workflow/Node/NodeRun
   聚合类型与 Valid*Transition。持久化版与契约版的差异（Status/时间戳/
   Role string vs 闭枚举/Error 字段）在实施第一步先做字段级对账表，
   决定合并为一套（Role 统一闭枚举、Status 为运行时字段）还是保留
   "定义版/运行版"两型并命名区分；**不允许**在未对账前批量改 import。
   app/convert 的 StateToWorkflow/WorkflowToState 随对账结果简化或保留。
3. **仓储实现**（infrastructure/database 之下）：Store 的 SQL 实现、
   Open。消费方接口在 scheduler/app 各服务侧声明（已有 storeIface 与
   compose 适配器两个现成模板）；具体 *Store 持有者 5 处
   （compose/handlers/app-canvas/app-tasks/app-workflows）逐个收窄为
   实际使用的方法集（handlers 只需 NodeRuns）。
4. **实例锁**（AcquireInstanceLock/InstanceLockFile）：与 workflow 类型
   无关，迁 infrastructure 叶包，可独立先行。
5. **Err***：随仓储接口走；现状无人检查，保留哨兵但不新增依赖。

## 4. Schema 所有权：state 与 storage 双包对照

### 4.1 现状

- state（`store.go:57-90`，Open 时 Exec 单条 schema，无版本/迁移）：
  workflows / node_runs（FK→workflows，UNIQUE(workflow_id,node_id,attempt)）
  / events 三表。
- storage（`storage.go:94-225` tables + legacyColumns `:227-237` +
  Migrate `:239-273`，SchemaVersion=1 `:39-40`）：14 表
  schema_migrations/tasks/task_steps/workflows/workflow_templates/
  approvals/events/artifacts/memory_index/mcp_registry/skill_registry/
  sessions/snapshots/model_lease。
- 重叠：workflows（storage 版多 definition_json/version
  `storage.go:136-137`，生产从不读写，唯一写者 UpsertWorkflow 零调用
  `entities.go:401`；state.Workflow.Template 不落库）；events（storage
  版多 task_id `:165`，**双写不同维度**：state 写 workflow_id/node_id
  `store.go:650`，storage 写 task_id/workflow_id `storage.go:334`；
  DeleteWorkflow 按 workflow_id 删 events 会连带删同 workflow 的 task
  事件行 `store.go:315`）。
- 打开顺序：cmd 先 state.Open 建窄表（`main.go:149`）后 storage.Open
  补列（`core.go:89`）；collab 先开 storage 建宽表时 state 的 CREATE
  IF NOT EXISTS 为 no-op，靠显式列名+默认值兜底。两句柄参数完全相同
  （Durable 预设 `sqlite.go:51-59`，仅 label 不同），单连接+各自 mutex+CAS。
- 死表 8 张（task_steps/workflow_templates/artifacts/memory_index/
  mcp_registry/skill_registry/sessions/snapshots，只有 schema+至多
  一个死方法）；死方法 9 个生产零调用（UpsertWorkflow/UpsertTemplate/
  AddArtifact/UpsertMemoryIndex/UpsertMCP/UpsertSkill/UpsertSession/
  AddSnapshot/AddTaskStep，`entities.go:401-474`）；死列
  approvals.expires_at、workflows.definition_json/version。

### 4.2 目标所有权

| 对象 | Schema 所有者 | 数据/业务所有者 | 备注 |
|---|---|---|---|
| 全部表 DDL/migration/初始化 | infrastructure/database（唯一） | — | state/storage 建表代码迁入后删除 |
| workflows/node_runs | database | Workflow Engine | definition_json/version 死列处置见下 |
| tasks/approvals(task)/model_lease | database | Task Engine / Model Gateway 租约 | approvals 表语义标明 task 审批 |
| approval_cards（新） | database | Policy & Approval | 见 APPROVAL_DB_DESIGN |
| events | database | 双维度共写保留 | 删除交叉语义显式决定（下） |
| schema_migrations | database | database | 版本门只读校验启用 |
| 死表 8 张/死方法 9 个 | database | 无 | 分阶段清理（MIGRATION 文档） |

进程内单句柄：daemon 进程内 database.Open 一次，state/storage 仓储
共用同一 *sql.DB（单连接池）；collab 进程各自 Open 同一文件（进程
模型不变）。双句柄同进程的锁竞争与 schema 顺序问题随之消失。

### 4.3 必须显式决定的语义（实施前拍板点，设计给出建议）

1. **events 删除交叉**：DeleteWorkflow 连带删 task 事件行——建议保留
   现语义（删 workflow 即删其全部事件，含 task 维度），在仓储接口
   文档写明并加测试锁定；若要改变属行为变更，单独版本。
2. **definition_json/version 死列**：建议保留列、停写确认后随死表
   清理批次评估删列（删列需表重建迁移，不与首批同做）。
3. **Template 不落库**：现状保留，类型对账时标注内存字段。
4. **events 双写维度**：保留单表双维度（拆表收益低、迁移面大），
   索引补齐 (workflow_id) 与 (task_id) 两路（现 idx_events_workflow/
   idx_events_task 分别由两包建，统一归 database）。

## 5. 依赖方向验收

- Domain（task/workflow/policy/tools）不 import infrastructure/state、
  storage、database；只依赖 kernel 叶包与消费方接口。
- 架构测试新增规则：domain→infrastructure 非叶包边棘轮只减不增，
  本设计涉及的 state/storage 边清零后锁死（现例外 47 条中相关边
  逐条删除登记）。
- 换数据库验收：仓储实现只在 infrastructure/database 之下，
  Domain 与 Application 只见接口与 kernel/域类型；换引擎只改
  database 包与仓储实现，不改 Domain（对应用户验收标准三）。

## 6. 实施记录：第 3-4 步（2026-12-30，行为不变）

第 3 步 kernel 叶包+类型对账：

- 新叶包 `internal/kernel`（只依赖 errcode 叶包，架构测试登记为正式
  叶例外）：Envelope/ErrInfo/Envelope 状态常量/NormalizeEnvelopeStatus、
  NodeType+29 常量（Valid/IsModel/NodeTypes 随迁）、SideEffect+4 常量、
  NodeStatus/WorkflowStatus 枚举。workflow.NodeType/SideEffect 改为
  kernel 别名；三套 Envelope 状态常量（kernel/workflow.Status*/
  task.Envelope*）收敛为 kernel 一处定义，值不变。
- 三套 Envelope 结构体不合并：kernel.Envelope（运行/持久化，带
  Error、data 恒输出）、workflow.Envelope（契约版，无 Error）、
  task.Envelope（任务版，带 TaskID）是不同形状，合并会改线缆 JSON。
- Workflow/Node/NodeRun 字段对账结论：**Node 合并为一套**
  （workflow.Node；Role 统一闭枚举 workflow.Role，JSON 拼写不变；
  字段序取持久化版，nodes_json 字符串比对与旧行字节一致）；
  **Workflow 保留定义版/运行版两型**——workflow.Workflow（定义，
  ParseWorkflow 严格解析不变）与 workflow.WorkflowRun（运行/
  持久化，ex-state.Workflow，Status/时间戳/Template 内存字段原样），
  app/convert 桥改名 RunToDefinition/DefinitionToRun（后者保留
  EffectiveSideEffect 填充语义）。NodeRun 与双状态机
  （ValidNodeRunTransition/ValidWorkflowRunTransition/
  IsTerminalNodeStatus）迁 workflow 域；不动 DB。
- policy 不依赖 workflow 聚合：新增 policy 自有输入 NodeSpec
  （只含 policy 实际读的 10 字段），调用方投影；policy 只依赖 kernel。
- 实例锁迁叶包 `internal/infrastructure/instancelock`
  （Acquire/FileName；错误字符串 "state:" 前缀原样保留）。
- infrastructure/state 只剩仓储实现（Store/Open/New/Err* 哨兵），
  生产代码仅 compose/cmd 引用；state→workflow/workflow 为仓储
  实现域聚合的正式允许边；task/scheduler、task/cron→
  workflow/workflow 登记为精确契约边（运行时/触发方构造聚合，
  workflow 不反向依赖），policy/tools 无此待遇。

第 4 步仓储接口收口（消费方接口，方法集=实际调用集）：

- scheduler.Store（7 方法，New 改收接口）、handlers.NodeRunReader
  （仅 NodeRuns）、canvas.WorkflowReader（GetWorkflow/NodeRuns）、
  app/workflows.WorkflowStore（List/Get/NodeRuns/Events）、
  app/tasks.WorkflowStore（同上+DeleteWorkflow）。
- compose 仍是装配根持有具体 *state.Store，经 storeAs[T] 收窄
  注入；typed-nil 陷阱在装配根消除（nil store→真 nil 接口，
  消费方未接线语义不变，有回归测试）。
- 架构例外棘轮 47→32（第 3 步删 10 条含 cron→workflow 转契约边，
  第 4 步删 5 条 state 边）；state 相关边清零。storage 相关边
  （scheduler/handlers/task/app-tasks/daemon）不在第 3-4 步范围，
  随第 5-6 步审批/任务事务化处理，例外保留。
