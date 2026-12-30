# Lever Contracts

模块接口、数据结构、状态转换、错误语义的单一事实源。改契约先改这里并记 ADR。

## 任务状态（Task Engine 所有，其他模块不得直接改）
CREATED → QUEUED → RUNNING → {WAITING_APPROVAL, WAITING_RESOURCE, FAILED, CANCELLED, COMPLETED}
只允许合法转换；终态不可逆（重试 = 新建尝试记录）。
实现映射（ADR-0004）：CREATED=queued，WAITING_RESOURCE=planning（等租约），
另有 unknown（副作用后中断、人工处置）。唯一变更入口 Service.transition，
非法转换返回 ErrIllegalTransition。

## 节点执行契约（Workflow Engine，ADR-0006 已实施）
- 统一尝试生命周期 workflow.RunHandler：单次尝试超时、失败重试
  （needs_approval/确定性拒绝/父取消不重试）、panic 恢复、信封
  版本+错误分类盖章（error_code + retryable，码集中定义于
  contract.go）。外层 scheduler 路径与内层子图 Executor 都调它，
  28 内置 + custom 全走同一生命周期。
- handler 只做纯执行：inputs → envelope（单次尝试），不自理
  调度/审批/恢复/节点级超时重试；尝试序号 inputs["_attempt"]。
  容器节点（loop/package）内层递归同一契约；资源边界
  （code/http timeout、search 重试）留在工具层。
- 整体超时与状态所有权不变：外层 scheduler（unknown/grace）、
  内层 Executor（ValidNodeTransition 守卫）、审批 Policy。
- 参数 schema 后端声明表 workflow/schema.go 驱动校验，与前端
  nodeSchema.js 由 nodeSchema.snapshot.json 契约测试双向锁定
  （改字段跑 scripts/dump-node-schema.mjs 并同步另一边）。
- 输出信封版本化：version=1（0=历史，>1 拒绝）。

## 模型调用（Model Gateway）
- 一切模型请求经网关：租约、超时、token 统计、错误分类一处实现。
- 模型注册表（ADR-0003）：默认一个模型、并发 1、Task Engine 租约背书；同租约域串行/限流，不同域可并发。调用方传 Selection（不传=默认），Router 钩子决定路由（暂无策略）。Stats 按模型分账，扁平字段为聚合。
- dsh/ACP、直连聊天、llm 节点、自定义节点 agent/prompt 都是网关的调用方，不许绕过。
- 探测类（测试连接/环境检测）走只读档：不占租约，但记账。

## 工具调用（Tool Integration + Policy，ADR-0007 已实施）
调用链：请求 → Policy 检查 → 需审批？→ 等待人工批准/拒绝 → 执行/终止。
- 统一 Adapter 接口 internal/tools/adapter：Registry.Invoke(ctx,
  Request) Result，Kind 九类（file/command/shell/search/fetch/
  browser/mcp/skill/process）。节点 handler 只组 Request、收
  标准化 Result，不直知工具内部结构（grep+契约测试锁定：
  handler 文件只 import adapter，workflow 零工具 import）。
- 参数校验、工具级权限检查（启用开关/批准哈希锁/文件权限范围/
  未配置 fail-closed）、超时解释、结果标准化、错误分类统一在
  Adapter 层；command/shell/process 超时归其执行器（树 kill），
  其余 Kind 由 Registry 施加协作式 ctx deadline。
- 节点级 policy 决策与审批卡仍只在 Policy & Approval 一处；
  Registry.Gate 为工具级复查注入点，当前未接线。

## 审批（Policy & Approval，ADR-0008 已实施）
调用链：请求 → Policy 检查（Decide*）→ policy.Gate 裁决 →
allow 执行 / need_approval 出卡等人 / deny 永不执行（L4 与
readonly 拒绝批准不能覆盖）。外层节点门与内层子图扫描共用
Gate，差异只在参数（内层无自动批准上限）。
- Approval 状态机：pending → approved|rejected|expired|
  cancelled，决定态终态不可逆，identity 只许 pending；
  转换表与唯一入口 Engine.transition 在
  internal/policy/approval，非法转换 ErrIllegalTransition。
  storage approvals 行是其投影（CAS pending），测试对齐。
- 批准参数 hash 钉住：卡片 ContentHash（NodeContentHash，
  标记/伪造字段剥离）在批准重跑执行时重算校验，不一致拒绝
  执行并重出卡；scheduler 内容 hash（定义+上游）、task hash、
  loop batch、custom 定义、skill/mcp 包 hash 锁为各自模块的
  补充钉，payload 不合并。
- skill 在 Adapter 只做加载检查与指令包解析，执行仍走
  llm/Model Gateway 路径。管理面（注册/审批/浏览器 UI 直操）
  直连保留，见 ADR-0007 未做项。
- 审批通过后执行参数与批准参数必须一致（hash 钉住），不可替换。

## Memory & Knowledge（ADR-0009 已实施）
- 三接口分开、共享存储目录：memory.Service（经验/偏好/历史，
  Markdown 事实源+候选队列+Inject）、wiki.Service（Wiki 条目+
  候选，确认后才生效）、retrieval.Service（文档导入/BM25+
  embedding 检索）。调用方只依赖接口，不持有具体 Store、
  不直访存储路径/文件。
- 所有权：Memory 文件归 memory，Wiki 条目/候选归 wiki，
  文档/检索索引归 retrieval；Wiki 经 wiki.Indexer 接口请
  retrieval 索引（kind=wiki），不直写 index。memory 与
  wiki/retrieval 互不 import。
- 损坏存储文件（index.json/candidates.json）保留为
  .corrupt-<ts> 并使 Open 失败（API 503），绝不静默清空。

## Observability（ADR-0010 已实施）
- 统一日志入口 obs.Logger（JSONL）；ctx 携带 obs.Trace（既有
  task/parent/workflow/node/session/approval id + holder，不造新
  id，trace_id 为派生查询别名），obs.LoggerFor(ctx, log) 盖章；
  slog 经 obs.SlogLogger 桥入同一流；散落 log.Printf 已收口。
- 调用链记录 obs.Recorder（有界环，进程内、重启丢失，淘汰计数）：
  model（gateway observer）/tool（adapter Observer）/agent
  （collab Observe）/approval（Engine.OnChange）/event（bus sink）
  五类，字段只含身份/耗时/token/状态/错误码，无 prompt/载荷。
- 一处查询 GET /api/observability（auth）：gateway Stats
  token/耗时/错误（权威记账不重算）+ 审批审计（engine+storage
  合并计数/最近）+ metrics/bus_dropped + 按任一既有 id 过滤的
  记录链；诊断包含 observability.json。汇聚经注入 Providers，
  observability 不 import 业务模块（边界测试锁定）。
- 状态所有权不变：Recorder 只读观察，不写任何业务存储；审批
  等待/租约/节点契约均未动。dsh 内核内部工具调用不可见（内核
  边界），只记 session 级。

## 状态所有权
- Task 状态：Task Engine。Workflow/节点状态：Workflow Engine。Approval 状态：Policy & Approval。
- 其他模块通过接口请求变更，不直写对方存储。

## 错误语义
- 错误带稳定机器码（集中定义于 internal/infrastructure/errcode，禁止散落字面量；workflow ErrCode*/gateway Class*/EnvelopeNeedsApproval 为别名）+ 人话消息 + 可重试标记。码值是线缆契约，改名自由、改值即契约变更。
- 失败必须 failed + error_code，禁止假成功推进下游。
- 不在 errcode 的词汇：状态串（ok/failed/running…）、节点 preset/type 名、日志事件名、JSON 键、动态拼接码（如 watchdog_<overall>）。

## Infrastructure（ADR-0011 已实施）
- SQLite 只经 infrastructure/sqlite 打开（驱动唯一 import 处）：Durable（state.db：DELETE journal/FULL/FK）/ Index（memory：WAL/NORMAL）/ ReadOnlySource（backup VACUUM）三预设，DSN 与历史逐字一致；schema/迁移归各存储包。
- 原子写只经 infrastructure/atomicfile（唯一 tmp+chmod+fsync+rename+目录 fsync；Windows rename 失败直写回退，Strict 变体无回退供 symlink 安全场景）；损坏文件保留 atomicfile.PreserveCorrupt（.corrupt-<ts>，重名加后缀）。
- JSON 存储经 infrastructure/jsonstore：Read（DecodeError 区分损坏/读错误）/Write（Format 钉住 indent/尾换行字节形状）/Lock(path) 按路径串行读改写/Update；有内存副本的 store 保留自有 mu，只借 Write 落盘。
- 配置环境变量只经 infrastructure/env 读（Get/Lookup/IsSet/First，实时读不缓存）；子进程环境透传（os.Environ）与测试辅助变量不在此列。
- storage/state/config/backup/resource 已在 internal/infrastructure/ 下，旧路径无残留（边界测试锁定）。

## 前后端一致性
- 前端不拥有业务规则；校验规则后端为准，前端 schema 由后端同源生成。
- 接口变更同步更新本文件与契约测试。
- 前端请求只经 frontend-src/src/api.js（cookie 鉴权、错误
  {ok,status,data,error}、超时合成）；浏览器存储键只在
  storage.js 声明。页面组件在 src/pages/，全局状态
  store.js、画布 per-mount 状态 canvasStore.js、dock 面板
  panelManager.js（ADR-0012）。

## Agent Runtime（ADR-0005）
- Task/Workflow 只依赖 internal/agent/runtime 接口，不 import 内核内部结构。
- 内核专有假设（profile 补丁、事件形状、工具名、发现/下载、错误码文本）只在适配层
  （internal/agent/dsh）转换；错误统一 runtime.Error（Code/Transient/NotFound）。
- 换内核 = 写新 Adapter，不动 Task/Workflow。
