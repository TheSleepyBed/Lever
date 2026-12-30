# M12 数据迁移与回滚（第一阶段：只设计，不改生产代码）

依据：ADR-0015、用户拍板（方案 B、schema 单一所有者、collab 保留独立
进程、不切换 WAL、不合并审批表、state 类型按所有权迁移）。
配套：M12_APPROVAL_DB_DESIGN.md、M12_STATE_OWNERSHIP_MAP.md。

## 1. 现状基线（迁移必须正视的事实）

- 版本标记只写不读：SchemaVersion 恒 1，Version() 无生产调用方，
  Migrate 不读版本分支/拒绝（`storage.go:39-40,267-310`）；无
  PRAGMA user_version、无迁移序列、无 down migration。
- Migrate 非原子：逐条 Exec、补列"先 PRAGMA 查后 ALTER"
  （`storage.go:239-271,249-261`），daemon 与 collab 双进程首开 legacy
  库有 ALTER duplicate column 竞态；每个 collab 进程启动都跑 Migrate
  （`storage.go:59-67`）。
- approvals.json 裸 JSON 数组、无版本信封（`registrystore.go:301-311`），
  全量重写（`:313-350`），损坏保留 .corrupt-<ts> 后空启动（`:32-71`），
  500 截断 pending 永不丢；只有 daemon 构造它（`compose.go:361`），
  collab 不触及。
- backup：生产口径含 state.db（VACUUM INTO `backup.go:335-393`）+
  approvals.json 字节拷贝（`compose.go:386-398`），但顺序拷贝非同一
  时刻截面；manifest 无格式/schema/应用版本（`backup.go:90-97`）；
  Restore 不停写者、OnRestore 生产未接线（`backup.go:120-125` 全仓仅
  测试赋值）、approvals.json 恢复后内存 store 不重载会被下次 Put 覆盖
  （`registrystore.go:301-350`）；DefaultSources 口径相反且含 secret，
  生产永不走（`backup.go:63-74,148-150`，唯一 backup.New 在
  `compose.go:399`）。迁移发生在 backup 组件构造之前，迁移前无自动
  快照点（`main.go:202` OpenCore 先于 `:210` compose.Build）。
- 旧版回退无路径：无 downgrade 代码；旧二进制开新库不被拦（加法
  schema 多余表/列被忽略），但 approvals.json 全量重写会静默丢新字段
  （json.Unmarshal 无 DisallowUnknownFields）。

## 2. 迁移机制设计（database 模块）

1. **版本化迁移序列**：schema_migrations 改为逐版本记录
   (version, applied_at, checksum)；每个 migration 步骤一个
   `BEGIN IMMEDIATE` 事务，DDL+版本行同事务。步骤只做加法
   （加表/加列/加索引）或经单独批准的表重建；禁止无迁移方案的
   破坏性变更。
2. **版本门**：Open 时读最大版本；库版本 > 程序支持上限 → 拒绝打开
   并报明确错误（含库版本与程序版本）；库版本 < 当前 → 顺序执行
   缺失步骤。daemon 与 collab 同门，版本不一致的旧进程拒绝写库。
3. **迁移前快照**：database.Open 执行任何 migration 前，先用
   VACUUM INTO 生成 `dataDir/pre-migrate-<from>-<to>-<ts>.db`（保留
   最近 2 份），并把 approvals.json 原样复制为
   `approvals.json.pre-migrate-<ts>`；快照失败则拒绝迁移（fail-closed，
   不带病升级）。快照点在 Open 内，不依赖 backup 组件构造顺序。
4. **双进程首开**：BEGIN IMMEDIATE + busy_timeout 排队，后开者读到
   新版本跳过；补列竞态消除。collab 在迁移期间启动只会等待或读到
   完成态，不写半成品 schema。
5. **配置不变**：Durable 预设逐字保留（DELETE/FULL/FK/busy_timeout
   5000/单连接 `sqlite.go:51-59,90-94,119`），不切换 WAL。

## 3. approvals.json → approval_cards 数据迁移

### 3.1 导入规则

- 触发：database migration 步骤内（建表同版本或紧随版本），检测
  `dataDir/approvals.json` 存在且 approval_cards 无导入标记时执行；
  导入标记写入 schema_migrations 同事务（专用版本行或
  migration_state 键值），保证只导入一次、崩溃可重跑。
- 逐卡映射：JSON 字段→列一一对应（APPROVAL_DB_DESIGN §2.1）；
  files/commands 数组 JSON 编码入 files_json/commands_json；
  时间字段原样保留字符串（解析失败的卡整卡隔离，见 §3.3）。
- **重复数据**：engine 卡与 storage 行是不同聚合，**不跨源去重**；
  scheduler 合成卡不落盘、无需导入。JSON 内同 ID 多条（理论不应
  发生，map 落盘已去重）：保留 created_at 最新一条，其余计入导入
  报告日志。
- **ID 冲突**：approval_cards 已有同 ID（重复导入/崩溃重跑）时，
  内容相同（全字段比对）跳过；内容不同以 DB 现行行为准、JSON 卡
  隔离到 `approvals-import-conflicts-<ts>.json` 并大声日志，绝不
  覆盖终态卡。`apr-<秒>-<seq>` 历史卡同法处理。
- pending 卡导入后保持 pending 与原 expires_at；已决卡保持终态与
  decided_by/reason。导入后 pending 部分唯一索引冲突（同 wf/node
  两张 pending，含 -r 卡与原卡并存）：保留 created_at 最新一张为
  pending，其余转 cancelled 并 reason 标注 `superseded-by-import`
  （与现刷新语义一致：同节点恒一张 pending），日志逐条记录。
- 校验：导入事务内断言导入数=JSON 卡数-隔离数；提交后抽样回读
  比对 hash/content_hash。校验失败整事务回滚，approvals.json 原样
  保留，程序以旧路径（JSON）继续运行并报错提示——**保留旧数据兼容
  路径直到迁移验证完成**。

### 3.2 导入后文件处置

- 验证通过后 approvals.json 改名为 `approvals.json.migrated-<ts>`
  保留在 dataDir（不删除），至少保留一个大版本周期；backup sources
  同步更新（新口径：state.db 为准，.migrated 文件仅作回退材料，
  不进日常备份或进备份但标注）。
- 兼容代码（registrystore ApprovalStore 读路径）保留到导入验证+
  一个版本周期后，单独步骤删除；**未经验证不删**。

### 3.3 损坏/异常数据

- approvals.json 损坏：沿用现状保留 .corrupt-<ts>；迁移步骤视为空
  导入并日志告警，不阻塞升级（与现空启动语义一致）。
- 单卡字段异常（时间解析失败/状态未知）：整卡隔离文件+日志，其余
  正常导入；未知状态不猜测映射。

## 4. 旧 state.db 兼容

- 旧库（双 schema 共存产物）是迁移输入的常态：workflows 可能窄表
  （state 先建）或宽表（storage 先建），events 可能缺 task_id。
  migration 步骤以 PRAGMA 探测实际表形后补齐，不假设建表顺序；
  现有 legacyColumns 三列补齐逻辑迁入 database 并纳入版本序列。
- 死表 8 张/死列（definition_json/version、approvals.expires_at）：
  首批只停写确认+注释标死，**不删表删列**；清理分阶段
  （停写确认→备份说明→表重建迁移删表→删死方法），每阶段旧库
  fixture 升级测试，单独版本执行。
- node_runs 可能不存在（collab 先开的新 dataDir）：migration 补建，
  与现 daemon state.Open 补建行为等价。

## 5. 备份与回滚

### 5.1 备份口径修正（随 M12）

- 生产 sources 以 state.db 单点为准（VACUUM INTO 一致截面）；
  approvals.json 迁移完成后移出日常备份（.migrated 材料除外）。
- manifest 增加 format_version/schema_version/app_version 字段
  （旧 manifest 无字段按 0 处理，恢复时告警不拒绝）。
- Restore 前置：校验 manifest schema_version 与当前程序兼容性；
  恢复后必须重启生效的现状写进 API 响应与文档，OnRestore 接线
  （reload/重启提示）作为 M12 配套步骤，不再是未接线钩子。
- DefaultSources 与生产口径不一致且含 secret：M12 内修正或删除，
  不留口径相反的"默认"。

### 5.2 回滚策略（分层）

1. **迁移步骤失败**：事务回滚，库停留在旧版本，程序以旧 schema
   继续运行或明确报错退出（视步骤是否必需）；pre-migrate 快照保留
   供人工恢复。approvals.json 未改名时旧路径可用。
2. **迁移成功但新版有 bug（同版本回退）**：恢复 pre-migrate 快照
   + approvals.json.pre-migrate 副本，回到迁移前一致截面；代价是
   迁移后新产生的审批/任务数据丢失，必须在升级说明中明示并建议
   升级前手动备份 dataDir。
3. **旧版本回退（降级运行）**：schema 只做加法，旧二进制可打开新库
   读旧表；但迁移后新产生的 NodeApproval 只在 approval_cards 表，
   旧版读 approvals.json（已改名）看不到新卡，pending 节点审批会
   "消失"。因此**不支持静默降级**：降级必须走 §5.2-2 快照恢复；
   若用户强行旧版开新库，版本门只保护新程序，旧程序无门——升级
   说明明示此风险。提供只读导出工具（approval_cards→approvals.json
   形状）作为降级辅助，导出后旧版可读，但导出时刻之后的 DB 决策
   不回流，属一次性搬运而非双写。
4. **双写过渡期**：不做 JSON+DB 双写（双写即双事实源，与方案 B
   目标相悖）；过渡靠"导入一次+保留 .migrated 文件+快照"。

## 6. 第二阶段实施顺序（每步独立提交、可回滚）

按完整业务能力逐步迁移，每次：保持现有 API 与业务行为；不同时改变
状态机语义和数据结构；保留旧数据兼容路径直到验证完成；旧数据
fixture+升级测试；审批并发/事务失败/任务恢复/跨进程测试。

1. **database 模块骨架**：Open/版本门/迁移序列/迁移前快照，schema
   仍为现状并集（行为不变，纯搬家+机制）。
2. **schema 所有权收口**：state/storage 建表迁入 database，进程内
   单句柄；死表标死不停写确认。
3. **kernel 叶包+类型对账**：值类型迁 kernel、三套 Envelope 常量
   收敛、Workflow/Node/NodeRun 字段对账后迁 workflow 域（不动 DB）。
4. **仓储接口收口**：5 处具体 Store 持有者收窄为消费方接口。
5. **approval_cards 建表+JSON 导入**：Engine 切 DB Repository，
   JSON 读兼容保留；决策事务（卡+node_runs）落地。
6. **TaskApproval 事务化**：挂起/决策/取消同事务，计数校验。
7. **清理批次**：死表/死方法/死列分阶段删、approvals.json 兼容代码
   删除、backup 口径修正收尾。每项单独版本。

禁止：一次性重写 state/storage；为减少文件/表数量强行合并领域模型；
未经验证删 approvals.json 兼容代码；擅自切换 journal 模式；为减少
架构例外引入不必要抽象；无迁移/回滚方案的破坏性 schema 变更。

## 7. 测试要求（实施阶段验收门）

- 旧数据 fixture：旧 approvals.json（pending/已决/过期/-r 卡/损坏）
  + 旧 state.db（窄表/宽表/缺 node_runs/legacy 列）各一份，升级后
  数据逐项断言。
- 导入幂等：重复启动、导入中崩溃重跑、ID 冲突隔离、pending 唯一
  索引冲突处置。
- 审批并发：双进程同卡决策单赢家、输家报错语义、Cancel 与 Decide
  竞态、内部 Approve 与 UI 拒绝竞态。
- 事务失败注入：决策事务中途失败卡保持 pending 可重试；挂起事务
  失败无孤儿行；任务恢复（批准后崩溃重启）不丢决策不重复执行。
- 跨进程：collab 与 daemon 同时首开 legacy 库、迁移期间 collab 启动、
  版本门拒绝旧进程。
- 回滚：迁移失败回滚、快照恢复、导出工具形状与旧版可读性。
- 全量 go test + 架构测试（例外棘轮只减不增）每步全绿。

## 8. 最终验收（用户定）

1. DB 是唯一审批持久化事实源（approvals.json 不再被生产读写）。
2. Schema 只有一个所有者（database 模块，state/storage 无建表代码）。
3. Domain 不依赖 Infrastructure（架构测试锁死，kernel 叶包例外登记）。
4. 审批与关联 Task/Node 的状态变化具有一致性保障（同事务+CAS，
   失败注入测试覆盖）。
5. 旧数据升级与失败回滚均有自动化测试（fixture+回滚用例进 CI）。

## 9. 实施记录：第 5-6 步（2026-12-30，行为不变）

第 5 步 approval_cards 建表 + JSON 导入：

- 迁移 v3 建 `approval_cards`（列与 approval.Request JSON 一一对应、
  五状态 CHECK、(workflow,node,status)/(status,created_at) 索引、
  pending 部分唯一索引）+ `migration_state` 导入标记表；v4 补
  `approvals(task_id,status)` 索引（status CHECK 需表重建，留清理步）。
- 导入在 `database.Open/Migrate` 迁移后执行：每份文件内容按 sha256
  标记只导入一次（标记与卡同事务，崩溃回滚后重跑）；合并永不覆盖
  DB 行——同 ID 内容相同跳过、不同隔离到
  `approvals-import-conflicts-<ts>.json`（终态卡绝不被 JSON 复活）；
  文件内重复 ID 保留 created_at 最新；pending 唯一冲突保留最新
  pending，其余转 cancelled + `superseded-by-import`；未知状态/坏
  时间/无 id 整卡隔离；损坏文件保留 `.corrupt-<ts>` 后空启动
  （保留失败则拒绝打开）；成功后原文件改名 `.migrated-<ts>` 保留。
  旧文件在已迁移库旁重新出现（如备份恢复）仍按内容哈希合并一次。
- Engine 切 DB Repository（`infrastructure/approvalstore`，消费方
  接口 `approval.AtomicStore` 在 policy 包声明）：CreateOrRefresh
  （pending 刷新保 created/expires、终态拒绝复活、一节点一 pending）、
  TransitionCAS（首决赢家，跨进程）；`apr-<秒>-<seq>` seq 改进程随机
  种子防重启撞 ID，形态不变；`approval.NodeApprovalID` 收敛三处拼串。
  JSON 读兼容代码（registrystore.ApprovalStore）保留未删，仅作无 DB
  部分装配的 fallback；backup 源含 approvals.json 时缺失源跳过，
  口径修正仍属第 7 步。
- 决策事务：scheduler `PlanApprove` 只读描述持久化迁移 → 审批中心经
  committer 在一个 `BEGIN IMMEDIATE` 内提交卡 CAS + node_runs CAS +
  workflows CAS（拒绝时含其他挂起 run 取消；scheduler-only/
  unknown_review 的历史卡同事务建卡并决定）→ scheduler 内存应用
  （其 DB 写对已提交状态幂等）。批准的 executor/unknown 节点 run 落
  `ready`：批准后崩溃重启恢复为 approved-pending 恰执行一次，
  approvedHash 由不可变节点定义+上游输出重算并在派发时复核。
  事务失败卡保持 pending 可重试；CancelFor 与 Decide 同锁同 CAS，
  取消赢家才动 run/workflow。过期卡仍惰性 fail-closed，不触 scheduler。

第 6 步 TaskApproval 事务化：

- `storage.Tx`/`DB.InTx`（BEGIN IMMEDIATE）为任务域事务原语；
  挂起（建行 + running→waiting_approval + 事件）、决策（决定行 +
  计数校验 + waiting→queued/failed + 事件；0 行且仍 waiting 报错
  回滚，不再静默 card-less 批准）、取消（行取消 + flag/取消迁移 +
  事件，状态在写锁内重读）、删除（行取消 + 删任务）均同事务。
  事件行同事务提交，bus/log 在提交后发布。
- 审批中心 CancelFor 对 waiting 任务走任务整体取消事务，行级 CAS
  只作已解决任务的孤儿清理。

测试门（均已进仓）：旧 approvals.json fixture（pending/已决/过期/
-r/损坏）逐项断言、导入幂等/崩溃重跑/ID 冲突隔离/pending 冲突保
最新、双进程导入与同卡决策单赢家、Cancel vs Decide 竞态（卡与
task 两域）、事务失败注入（卡保持 pending 可重试、无孤儿行、
批准后崩溃恢复不丢不重）、跨进程任务批准单赢家。每步
build + vet + 全量 go test 全绿；架构例外棘轮仍 32
（approvalstore→approval 为正式仓储允许边，非例外）。

第 7 步清理（2026-12-30，v0.40）：

- schema v5 迁移（`database/cleanup_v5.go`，单事务）：删 8 张死表
  （task_steps/workflow_templates/artifacts/memory_index/
  mcp_registry/skill_registry/sessions/snapshots）；`approvals`
  表重建去 `expires_at` 并加
  `CHECK(status IN ('pending','approved','rejected','expired','cancelled'))`；
  `workflows` 表重建去 `definition_json/version`。表重建走 SQLite
  标准流程（事务前关 FK、提交前 foreign_key_check）。迁移前先
  校验 approvals 无词表外状态：有则整步中止、库停留在 v4、快照
  保留，修好该行重开即继续——不静默改写未知状态。v1 仍建死表/
  死列保证旧库走同一迁移序列；已记录的 v1–v4 校验和不变。
- 回滚：迁移前快照 `pre-migrate-4-5-<ts>.db`（含 approvals.json
  副本，保留最近 2 份）即回滚点；不支持静默降级。旧库 fixture
  升级测试（`cleanup_v5_test.go`）覆盖：活行保留、FK/CHECK 强制、
  索引重建、快照为 v4 镜像、重开幂等、坏状态中止后修复再升。
- 死方法 9 个删除（UpsertWorkflow/UpsertTemplate/AddArtifact/
  UpsertMemoryIndex/UpsertMCP/UpsertSkill/UpsertSession/
  AddSnapshot/AddTaskStep）；DeleteTaskRows 不再删 task_steps。
- approvals.json 兼容读路径删除（registrystore.ApprovalStore）；
  一次性导入保留（跳版本直升的旧用户、备份恢复的旧文件仍按
  内容哈希合并）。只读导出工具 `lever export-approvals`
  （`approvalstore.ExportLegacyJSON`）：只读打开 state.db、不迁移
  不写库、拒绝覆盖已有文件、0600，导出后 DB 新决定不回流；
  导出文件可被导入路径回读（round-trip 测试）。
- backup 口径修正：`backup.DefaultSources` 为唯一生产口径
  （state.db 单点 VACUUM INTO + memory/knowledge/skills.json/
  mcp.json/cron.json/custom-nodes.json/templates/capabilities/
  recipes.json；approvals.json 与 auth/2FA/model-settings/
  config.toml/WAL 不入备份）。manifest 加
  format/schema/app version；Restore 在写任何东西前拒绝
  format/schema 正向更新的快照（旧 manifest 放行）；恢复响应
  `restart_required: true` 并接线 OnRestore 警告日志。

测试门：v4 fixture 升级/坏状态回滚、死表死列缺席 + CHECK 拒绝、
导出 round-trip、backup 口径/manifest 版本门，全部进仓；
build + vet + 全量 go test 全绿，架构棘轮仍 32。
