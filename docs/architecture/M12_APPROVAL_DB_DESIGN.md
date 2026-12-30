# M12 审批 DB 设计（第一阶段：只设计，不改生产代码）

依据：ADR-0015、用户拍板方案 B（SQLite DB 为唯一持久化事实源；保留
Policy & Approval Engine，改造为 DB Repository 之上的领域服务；不强制
不同审批领域模型合并为一张通用表；collaboration MCP 保留独立进程访问
SQLite；不切换 WAL，保留 DELETE journal / FULL / FK / busy_timeout）。
证据：当前代码 file:line（2026-12-30 快照）。

## 1. 结论：一个概念、两个聚合、一个伪装成卡的调度状态

Engine 卡与 Task 审批**不是同一领域实体**，是同一概念（人对风险操作的
批准）下的两个聚合；另有 scheduler 挂起摘要被合并层现拼成第三类"卡"，
它不是审批实体。统一的是**持久化事实源（DB）与决策原子性**，不是把
两类字段并集进一张通用表。

### 1.1 同概念证据

- 同一审批中心 UI/DTO/历史/审计：`internal/app/approvals/approvals.go:141-284,420-463`。
- 同一五状态词表，storage 明示为 engine 状态机的存储投影：
  `internal/infrastructure/storage/entities.go:358-364`，对齐测试
  `approval_state_test.go:15`。
- 同一决策入口四路解析：`approvals.go:298-302`；CancelFor 按同一 id
  跨两源撤卡：`approvals.go:396-415`。
- 字段语义重叠 id/workflow_id/detail/status/decided_by/created/decided；
  Risk 字符串与 Level 整数经 DTO 互转：`approvals.go:230,260`。

### 1.2 不同实体证据

- **人群不交**：engine 卡 = workflow 节点（workflow_id+node_id 必填
  `internal/policy/approval/approval.go:141-143`，带爆炸半径与 hash 钉）；
  storage 行 = dispatch task（task_id 恒有、无 node_id、level/subject，
  写入 `internal/task/task/service.go:1067-1070`）。同一 workflow 链上
  两者是先后两道门：节点 gate 卡批准后子任务 pre-approved 不再出
  storage 卡（`internal/workflow/handlers/handlers.go:638-657`），或节点
  未被 gate 而 task 权限门出 storage 卡（`service.go:843-854`）。
  storage 行的 workflow_id 只是冗余关联，无 node_id，无法与 engine 卡
  精确对应。
- **关联键不对称**：engine 自然键 (workflow_id,node_id)、ID 确定性派生
  `ap_<wf>_<node>`（`handlers.go:1274-1279`）；storage 键 task_id、ID 随机
  `approval-<16hex>`（`service.go:1066,179-183`）。两源间无任何外键/
  引用字段，合并靠三元组猜测去重（`approvals.go:148-151`），同 workflow
  的两类卡永不去重、可同屏两张。
- **生命周期不同**：engine 可刷新 pending（`approval.go:158-163`）、可过期、
  500 条截断（`internal/infrastructure/registrystore/registrystore.go:323-348`）、
  决定后靠 hash 钉约束重跑（`internal/policy/approval/pin.go:27-33,95-104`）；
  storage 只增行、按 task 批量决定（`entities.go:372-383`）、永不过期
  （expires_at 为死列 `storage.go:159`，无写入方）、无 hash 列、决定即
  消费（`service.go:1104-1109`）。
- **决定效力不同**：engine 决定须再同步 scheduler（`approvals.go:311-318`）；
  storage 行决定本身无效力，效力在 task 状态机（`service.go:531-574`）；
  scheduler 挂起无卡也能被决定、事后补历史卡（`approvals.go:371-387`）
  ——证明 workflow 侧"卡"是凭据/投影，挂起事实在 scheduler 内存 +
  node_runs 行（`internal/task/scheduler/scheduler.go:81-93,1322-1384`）。

### 1.3 设计建模

- 聚合一 **NodeApproval**（现 Engine 卡）：subject = (workflow_id,node_id)，
  所有者 Policy & Approval，表 `approval_cards`（新表）。
- 聚合二 **TaskApproval**（现 storage 行）：subject = task_id，
  所有者 Task Engine（审批语义借用 Policy 状态机），表沿用现有
  `approvals`（不改名，避免无谓迁移；文档与代码注释标明其为 task 审批）。
- scheduler 挂起与 unknown_review **不建审批表**：挂起事实归
  node_runs/workflow 状态（Workflow Engine 所有），审批中心读模型继续
  合成展示，但决策路径必须落到 NodeApproval 决策事务（见 §5），
  unknown_review 在 DTO 层与审批卡明确区分 kind（现状已区分
  `scheduler.go:1335-1338`，保留）。

## 2. 两类审批数据模型（现状 → 目标表）

### 2.1 NodeApproval（Engine 卡，22 字段 `approval.go:37-60`）

目标表 `approval_cards`，列与现 JSON 字段一一对应，不增删语义：

| 列 | 类型 | 来源/备注 |
|---|---|---|
| id | TEXT PK | §4 ID 规则 |
| workflow_id / node_id | TEXT NOT NULL | 自然键；索引 (workflow_id,node_id,status) |
| title / detail / scope / role / action / path / reason | TEXT NOT NULL DEFAULT '' | detail/scope 等现 omitempty，落库统一 '' |
| risk | TEXT NOT NULL DEFAULT '' | `L0..L4` 字符串保留，不与 task level 强行统一 |
| files_json / commands_json | TEXT NOT NULL DEFAULT '[]' | 现 Files/Commands 切片 JSON 编码 |
| hash / content_hash | TEXT NOT NULL DEFAULT '' | 现双写同值（`handlers.go:929-930,1506-1507`）；迁移期保留双列，待 hash 钉单源后再评估删 hash（不在 M12 内删） |
| budget | TEXT NOT NULL DEFAULT '' | 现生产无写入方；保留列保兼容，DTO 默认文案不变（`approvals.go:86`） |
| reversible | INTEGER NOT NULL DEFAULT 1 | |
| status | TEXT NOT NULL | 五状态，索引 (status,created_at) |
| created_at / decided_at | TEXT NOT NULL / TEXT NULL | RFC3339，与现有表时间格式一致 |
| expires_at | TEXT NULL | 仅 DefaultTimeout>0 时设（`approval.go:184-186`） |
| decided_by | TEXT NOT NULL DEFAULT '' | |

约束：`CHECK(status IN ('pending','approved','rejected','expired','cancelled'))`；
同一 (workflow_id,node_id) 至多一张 pending —— 用部分唯一索引
`UNIQUE(workflow_id,node_id) WHERE status='pending'` 把现 Engine 刷新
语义（`approval.go:158-163`）下沉为 DB 约束，跨进程也成立。

### 2.2 TaskApproval（storage 行，表 11 列 `storage.go:148-160`）

沿用 `approvals` 表，列不变（id/task_id/workflow_id/level/subject/detail/
status/decided_by/created_at/decided_at/expires_at），仅两点整理（各自
独立迁移步骤，不与建新表同批）：

- `expires_at` 死列：确认无读写后保留列、注释标死（删列属破坏性变更，
  不在 M12 首批；见 MIGRATION 文档死列处置）。
- 补 `CHECK(status IN (...))` 与索引 (task_id,status)（现仅
  idx_approvals_status `storage.go:160`）；加索引是加法变更，安全。
- level 整数保留，不改 risk 字符串；DTO 互转现状保留。

### 2.3 不合并的理由（防形式主义）

两表字段交集小、自然键不同、生命周期不同（刷新/过期/截断 vs 只增/
批量/永不过期）；并集表会产生大量恒空列与两套条件约束，且决定效力
路径不同。统一事实源的目标是"一个 DB、一个 schema 所有者、决策可
同事务"，两表同库已满足。

## 3. 状态机、ID 规则、终态语义（保持不变）

### 3.1 状态机

两聚合共用五状态词表与转换表 `pending → approved|rejected|expired|cancelled`，
决定态终态不可逆，identity 仅 pending→pending
（`internal/policy/approval/state.go:20-29,41-48`）。目标实现把转换表
保留在 Policy 领域层（Engine.transition 仍是唯一语义入口），DB 层用
CAS `UPDATE ... WHERE id=? AND status='pending'` 强制执行（storage 现
已如此 `entities.go:386-397`，engine 卡迁 DB 后同法）。非法转换返回
`ErrIllegalTransition`（`state.go:52`），语义不变。

保留现状差异（不在 M12 顺手改语义）：
- Engine Cancel 已终态幂等 no-op、Decide 已终态报错（`approval.go:218-282`）。
- 过期惰性触发（Decide/Wait 时，`approval.go:232,309-328`），无后台清扫；
  过期 pending 在列表以 `expired:true` 标记（`approvals.go:127-130`）。
  DB 化后过期判定仍在 Engine，不引入后台任务。
- TaskApproval expired 无写入方、永不过期；白名单保留 expired 保兼容。
- Engine pending 刷新保留原 CreatedAt/ExpiresAt（`approval.go:158-163`）：
  DB 实现为 `INSERT ... ON CONFLICT(id) DO UPDATE` 且仅当现行 pending，
  终态行冲突必须报错拒绝复活（`approval.go:164-173`），用
  `WHERE approval_cards.status='pending'` 条件 upsert + RowsAffected
  判定实现，禁止无条件 upsert 覆盖终态。

### 3.2 ID 规则（保持不变，冲突处理见 MIGRATION 文档）

| 形态 | 生成处 | 目标 |
|---|---|---|
| `ap_<wf>_<node>` | `handlers.go:1274-1279`；合并层合成 `approvals.go:184,379` | 保留确定性 ID；三处拼字符串收敛为 policy 包导出函数 `NodeApprovalID(wf,node)`，消除无共享常量现状 |
| `<原ID>-r<UnixNano>` | `handlers.go:1246` | 保留（终态占用时铸新卡） |
| `apr-<unix秒>-<seq>` | `approval.go:148-151` | seq 改为 DB 内单调计数或随机后缀，消除重启归零撞 ID；ID 形态不变 |
| `approval-<16hex>` | `service.go:1066` | 保留 |
| `ap_<node>`（wf 空） | `handlers.go:1275-1277` | 现恒创建失败（`approval.go:141`）；目标：出卡前校验 wf 非空并显式报错，不再回假信封（行为收紧，单独步骤+测试） |

### 3.3 终态与复活

终态不可逆、重决报错/Cancel no-op、复活须新 ID、批准后内容变化重新
挂起（`scheduler.go:908-917`）——全部保留。hash 钉三套 payload 不合并
（engine ContentHash `pin.go:95-104`、scheduler 内存钉
`scheduler.go:383-399`、task 内存钉 `service.go:151-155`）；M12 只把
engine 钉的存储从 JSON 换到 DB 列，校验链不变（`handlers.go:1257-1272`、
gate `internal/policy/policy/gate.go:75-83`）。

## 4. DB Repository 接口与事务边界

### 4.1 分层与所有权

- **Schema 所有者**：新建 `internal/infrastructure/database`（Infrastructure
  Database 模块），负责 state.db 全部 schema、migration、初始化、打开
  配置。state/storage 两包的建表代码迁入，之后只剩仓储实现。
- **领域层**：Policy & Approval Engine 保留状态机/hash 钉/过期语义，
  依赖消费方定义的 Repository 接口（接口在 policy/approval 包内声明，
  符合 ARCHITECTURE_RULES 的 Repository Interface 允许边；不建独立
  domain/repository 包，不为形式加抽象）。
- **Task 审批**：Task Engine 依赖其消费方接口（现 compose 适配器
  `internal/compose/compose.go:956,973,988` 是现成模板），实现落
  infrastructure。
- Domain 不 import infrastructure/database；compose 在最外层装配
  （创建 DB、注入 Repository 实现），符合 Composition Root 定位。

### 4.2 接口形状（设计稿，实施时以最小够用为准）

```go
// policy/approval 内声明
type CardRepository interface {
    // CreateOrRefresh: pending 同 ID 刷新（保 created/expires），
    // 终态同 ID 返回 ErrIllegalTransition。
    CreateOrRefresh(ctx context.Context, card *Request) error
    Get(ctx context.Context, id string) (*Request, error)
    ListPending(ctx context.Context, limit int) ([]*Request, error)
    ListHistory(ctx context.Context, limit int) ([]*Request, error)
    // DecideCAS: 仅 pending 可决，返回是否赢得决策。
    DecideCAS(ctx context.Context, tx Tx, id string, to Status, by, reason string, at time.Time) (bool, error)
}
```

事务句柄 `Tx` 为 infrastructure 提供的最小接口（Commit/Rollback 由
Application 层编排方持有），领域层不感知 *sql.Tx。是否引入 Tx 抽象
以 §5 原子性需求为准：跨聚合事务（卡+node_runs、行+task）必须有
共享事务边界，这是真需要，不是形式抽象。

### 4.3 事务边界原则

- 单聚合写（建卡/刷新/取消单卡）：单语句 CAS/upsert 自带原子性，
  不开显式事务。
- 跨聚合写（决策+挂起对象迁移）：一个 `BEGIN IMMEDIATE` 事务内完成，
  见 §5。事务内不做网络/模型/文件 IO；scheduler 内存状态在事务提交
  后更新，崩溃后以 DB 为准恢复。
- 读（Merged/History/Audit）：单连接池下逐表查询即可，不要求跨表
  快照一致；DTO 形状不变。

## 5. 审批决策与挂起/恢复原子性（现状缺口 → 目标）

现状全链无同事务（证据：engine 卡 JSON、storage 行与 task 行同库不同表、
scheduler 内存+node_runs 三次独立写）。已知非原子窗口：

1. 有卡决策：Engine.Decide 落盘后 Sched.Approve 失败，卡终态、节点仍
   awaiting，重试被终态 finality 挡死且列表隐藏该节点，只能取消
   workflow 解套（`approvals.go:200-204,307-318`）。批准后崩溃同理
   （`scheduler.go:1258-1260` 注释自认）。
2. Task 挂起：CreateApproval 错误被忽略后 CAS 迁移（`service.go:1067,1075-1076`），
   可产生 waiting 无卡或 pending 孤儿行。
3. Task 决策：DecideApprovalsByTask 错误/计数被忽略（`service.go:546`），
   双 Approve 交错时卡与 task 可不一致；内部 workflow Approve 绕过
   合并层锁（`handlers.go:655-657`）。
4. 取消与决定跨源竞态：CancelFor 不在 decideMu 内（`approvals.go:396-415`），
   可出现卡已取消、task 被 fallback 批准恢复（`approvals.go:364-369`）。

目标设计（同库后可达）：

- **NodeApproval 决策事务**：`BEGIN IMMEDIATE` 内依次
  ① DecideCAS 卡 pending→终态（0 行 = 已被他人决定，回滚并报首决结果）；
  ② node_runs 行 awaiting_approval→目标状态 CAS；
  ③ workflows 状态迁移 CAS。任一失败全回滚，卡保持 pending 可重试。
  提交后 scheduler 更新内存并派发；进程在提交后、派发前崩溃，恢复
  路径读 node_runs 已迁移状态继续，不再依赖内存 approvedHash 现算
  （批准钉 hash 随事务写入 node_runs 既有列或 approval_cards.content_hash
  已足够，实施时二选一并写测试）。
  scheduler-only/unknown_review 决策同样先在事务内补建并决定
  NodeApproval 卡再迁移 node_runs，消除现"先恢复后补历史、失败无历史"
  与有卡路径语义相反的问题（`approvals.go:371-387`）。
- **TaskApproval 挂起事务**：CreateApproval + task CAS
  running→waiting_approval 同事务；任一失败回滚，task 按现有失败路径
  finish，不留孤儿行。auto-approve 上限内不建行现状保留
  （`service.go:1052-1065`）。
- **TaskApproval 决策事务**：DecideApprovalsByTask + task CAS
  waiting→queued/failed + event 写入同事务；计数必须校验（0 行且
  task 仍 waiting = 异常，报错不静默）。Enqueue 在提交后，pollStore
  兜底现状保留（`service.go:601-604`）。
- **取消事务**：CancelFor 与 Decide 共用同一 CAS 原语与事务路径，
  取消卡/行与被挂起对象终态迁移同事务；合并层 decideMu 保留作
  进程内串行化（减少无谓 CAS 失败），但正确性不依赖它。

## 6. 多进程并发决策互斥

现状四层：busy_timeout=5000、DELETE journal+FULL+单连接池
（`internal/infrastructure/sqlite/sqlite.go:51-59,90-94,119`）、模型租约
CAS（`entities.go:493-507`）、任务 claim CAS（`entities.go:183-216`）；
无 BEGIN IMMEDIATE，进程内 mutex 跨进程无效。

目标：互斥全部下沉到 SQLite，不新增跨进程应用锁。

- 决策事务用 `BEGIN IMMEDIATE` 提前取写锁，busy_timeout 内排队；
  事务保持短小（仅 CAS 更新），避免长事务拖住 collab/daemon 另一方。
- 首决赢家由 CAS RowsAffected==1 判定；输家读回终态并返回明确
  "already <status> by <decided_by>"，与现 Engine.Decide 报错语义一致
  （`approval.go:218-255`），API 形状不变。
- 幂等：同一决策请求重试（网络/崩溃后）以卡/行终态为准返回既有
  结果，不重复迁移挂起对象（迁移 CAS 同事务保证至多一次）。
- approvals.json 的跨进程整文件覆盖风险（registrystore 无文件锁、
  内存 map 为权威 `registrystore.go:291-311`）随 DB 化消失；
  collab 进程届时可读 approval_cards（现不构造 ApprovalStore），
  但是否给 collab 决策权不在 M12 范围，默认只读/不接入。

## 7. collaboration MCP 共享 schema 与 DB 配置

现状：collab 是第二个全功能写者进程（自带 dispatch 循环+租约+迁移），
经 daemon core 直开同一 state.db（`internal/agent/daemon/core.go:87-92`），
不取 instance.lock（`cmd/agent/main.go:118-136` 仅 daemon），每次 Open
跑 Migrate（`storage.go:59-67`），Migrate 非原子、双进程首开 legacy 库
有 ALTER duplicate column 竞态（`storage.go:249-261`）。

目标（进程模型不变）：
- daemon 与 collab 共用 `infrastructure/database.Open(dataDir)` 同一
  入口、同一 Durable 预设（DELETE/FULL/FK/busy_timeout=5000/单连接，
  参数逐字保留 `sqlite.go:51-59`），label 区分日志前缀即可。
- Migration 由 database 模块统一执行：`BEGIN IMMEDIATE` 包裹单个
  migration 步骤 + schema_migrations 版本行同事务写入，双进程同时
  首开时后者排队后读到新版本跳过，消除 ALTER 竞态。
- 版本门：打开时读 schema_migrations 最大版本，库版本高于程序支持
  上限则拒绝打开并报明确错误（现 Version() 只写不读
  `storage.go:302-310`）；collab 与 daemon 版本不一致时旧进程拒绝
  写库而不是静默降级运行（见 MIGRATION 文档回退策略）。
- collab 触及表不变（tasks/model_lease/approvals/events），不新增
  approval_cards 写路径；schema 共享靠同一 database 模块代码，
  两入口（`cmd/agent/main.go:79-81` 子命令与
  `server/mcp/collaboration/cmd/main.go:20-56` 独立二进制）同源构建，
  不允许各自维护建表语句。

## 8. 保留期与容量

- NodeApproval：现 500 条截断（pending 永不丢 `registrystore.go:323-348`）
  改为 DB 保留策略：已决卡保留最近 500 条（或按天数，实施时与现行为
  对齐先取 500），清理在建卡事务外低频执行，pending 永不清理。
- TaskApproval：现只增不删、DeleteTask 保留历史（`storage.go:339-341`），
  M12 不改；保留期另行拍板，不在本设计擅自删除历史。
- History/Audit 查询上限现状保留（engine 50、storage 每状态 50/100，
  `approvals.go:241-284,420-463`），DB 化后改 SQL LIMIT，DTO 不变。

## 9. 非目标

- 不合并两聚合为一表；不统一 risk/level 表达；不合并三套 hash 钉 payload。
- 不切换 WAL；不改 collab 进程模型；不给 collab 新增审批决策权。
- 不引入后台过期清扫；不改审批 API/DTO 形状；不改状态机语义。
- 不为减少架构例外引入无用抽象：Repository 接口只在 §4 真需要处。
