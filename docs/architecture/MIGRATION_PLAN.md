# API / Compose 迁移计划（第一阶段产出，待拍板后实施）

依据：API_COMPOSE_AUDIT.md、MODULE_DEPENDENCY_MAP.md（证据 file:line 在彼，不在此重复）。
原则：搬家不重写；每步 build+全量测试、行为不变；不为形式加抽象，接口只在真替换/测试需要处；compose 只做 Composition Root，不做 Application Layer。

## 已迁移（核查确认，不再动）
- Recipes/Recipe ZIP → internal/app/recipes（残留见下表 M3）
- Canvas → internal/app/canvas；Custom Nodes → internal/app/customnodes；Capability Import → internal/app/capabilities
- 节点 handlers → internal/workflow/handlers（5653 行）；stores → infrastructure/registrystore
- builtin_skills/capability_sync → tools/capabilities；env → agent/envreport + infrastructure/env
- background 巡逻/cron → observability/patrol + task/cron，compose 只剩 SafeGo 启动清单
- compose 生产代码剩 952 行（compose.go 835 + background.go 44 + handlers_wiring.go 73），唯一调用方 cmd/agent/main.go

## 待迁移逐项

| # | 当前文件/符号 | 目标模块/文件 | 新建 App Service | 定义接口 | 改调用方 | DB/API 兼容 | 风险 | 对应测试 |
|---|---|---|---|---|---|---|---|---|
| M1 | task/cron→api.CronJob（cron.go:22，domain→api 唯一真违规） | CronJob 类型下沉 task/cron 或 app/cron，api 只做 DTO 转换 | 否 | 否 | api cron handler、compose 装配 | cron.json 形状不变 | 低 | cron 现有测试 + 架构测试 |
| M2 | api 裸 SQL routes.go:449,452（Deps.Storage 暴露 *sql.DB 改 tasks 表） | Task Engine 提供方法，api 调 app/tasks | 是（app/tasks 薄服务） | 否（具体类型先行） | routes.go 两处 | tasks 表不变 | 低 | tasks API 测试 |
| M3 | api/recipes.go:257-328 zip 三形状归一化（被 custom_nodes 跨域复用） | app/recipes 导出归一化，customnodes 调之 | 否（已有） | 否 | recipes.go、custom_nodes.go | zip 形状不变 | 低 | recipe_zip_test、custom_nodes_import_test |
| M4 | api/custom_nodes.go:225-303 导入形状分发、actor 判定、清 ApprovedHash | app/customnodes 承接全部分发 | 否（已有，扩） | 否 | custom_nodes.go handler 变薄 | API 不变 | 中（审批语义） | custom_nodes_*_test |
| M5 | api/routes2.go:57-352 capability 注册/决策直调 Manager（与 import 已迁移两套风格） | app/capabilities 扩注册/决策用例 | 否（已有，扩） | 否 | routes2.go | API 不变 | 中 | capabilities_import_test + 新增决策测试 |
| M6 | agent_ui.go:173,315,387 直用 recipes.Lock/Load/Find 绕 Service | 经 app/recipes.Service；agent-ui 全局态留 api（UI 适配）或 app/agentui | 视 M7 | 否 | agent_ui.go、canvas Push 回调 | 无 | 中（SSE 时序） | agent_ui_test |
| M7 | api 未迁移域编排：tasks/workflows/templates/approvals（routes.go:797,952 审批三源合并四路决策）、chat 历史裁剪重试、browser/memory/knowledge/settings/backup/2FA/sessions/permissions | 按域建 app/{tasks,approvals,chat,browser,knowledge,settings}，handler 只解码/映射 | 是（逐域） | 仅 Deps 收窄处 | routes*.go、chat.go、settings.go | API 逐域不变 | 中-高（审批双事实源 approvals.json vs storage.approvals 先定所有权再搬） | 各域现有测试随迁 + 新增服务测试 |
| M8 | api/deps.go Deps 20 具体字段+12 钩子（服务定位器）；compose 不装配 Application、API 请求时自拼 Service | compose 装配 app 服务并注入，Deps 收窄为 app 接口集 | 随 M7 | 是（app 服务接口） | compose.go、api.go New/WithDeps | 无 | 中 | api_test、compose_test |
| M9 | compose 真业务残留 5 处：direct-chat 校验/事件映射 compose.go:184-218、chatSearch 格式化 :690-716、dispatchGate fail 语义 :760-793、loadTemplates 覆盖合并 :622-659、searchStatus :718-725 | 分别归 app/chat、tools/search、policy、workflow/templates | 随域 | 否 | compose.go 闭包注入点 | 无 | 低-中 | compose_test + 域测试 |
| M10 | compose 决策胶水显式化：资源阈值硬覆盖 :396-400、备份白名单 :370-382、DSHAvailable 两处不一致（compose.go:182 vs handlers_wiring.go:42-44） | 阈值/白名单进 config 或域模块常量；DSHAvailable 单一来源 | 否 | 否 | compose.go、handlers_wiring.go | 无 | 低 | 新增一致性测试 |
| M11 | 死代码：Build 永不返回 error、Scheduler()/Executor()/LastWatchdog() 无调用方；compose 测试测已迁出模块未随迁 | 删除/随迁（实施阶段单独确认） | 否 | 否 | cmd/agent/main.go | 无 | 低 | 全量测试 |
| M12 | state 包共享内核住错层（Workflow/Node/Envelope 被 10 包依赖）；storage 死表/死方法；同 state.db 双句柄双 schema | 类型迁 workflow/workflow 或共享 kernel 包；死表清理单独 ADR | 否 | Repository 接口在此评估 | 10 个依赖包 | DB schema 兼容须迁移脚本 | 高，最后做 | state/storage 测试 + 升级兼容测试 |
| M13 | Gateway nil 直连 provider 后门两处 | 删除后门，fail-closed 或 compose 保证非 nil | 否 | 否 | 两处调用点 | 无 | 低 | gateway 测试 |
| M14 | workflow/handlers 出边 19、agent/daemon 出边 15（次级上帝包） | 本阶段只登记，下一轮审计 | — | — | — | — | — | 架构测试棘轮 |

## 顺序建议
1. M1+M2（真违规清零，低风险）→ 架构测试落地挂账存量（见 ARCHITECTURE_RULES.md）。
2. M3–M6（已迁移域残留收尾）。
3. M8 装配收口与 M7 逐域下沉交替（先 approvals 定事实源，再 tasks/chat，其余域）。
4. M9–M11 compose 瘦身至纯装配。
5. M12 数据所有权最后，单独 ADR。

## 实施状态（2026-12-30，第二块：M3–M6 + M8 部分 + M11 部分）

架构例外棘轮 baseline：71 → 59。每步 build+vet+全量测试（含架构测试）通过，行为不变。

- M3 ✅ zip 归一化收进新建 `internal/app/upload`（未放 app/recipes：recipes→customnodes 已有边，customnodes 再调 recipes 成环；multipart/raw 字节读取留 api 适配层）。新增 upload 测试。
- M4 ✅ 导入形状分发/actor 判定/清 ApprovedHash 收进 `app/customnodes.ImportPayload`；api 不再直连 workflow/customnode。新增 customnodes app 层测试（此前无）。
- M5 ✅ capability 注册/安装/决策收进 `app/capabilities`（manage.go）；快照时机逐项保留原行为。新增决策流测试。注：Install 的 skill 路径存量即被 ValidateManifest 拒绝（manifest 缺 capability），行为未改、无测试覆盖。
- M6 ✅ agent-ui 三处直读 recipes 库改经 `recipesSvc().Lookup/Count`（Lookup 不触发捆绑节点注册副作用）；zip 路由注册移回 routes.go recipes 段。canvas Problems/Compact、convert.Edge 命名类型一并收口。
- M7 部分 ✅ 已下沉域：knowledge（memory/retrieval/wiki）、browser、system（backup/cron/聚合/诊断）、policy（权限文件/白名单）、env（env/dsh 钩子）、auth（密码文件由 api/auth.go 整体迁入 app/auth + 会话/2FA/确认令牌用例）。未下沉：tasks/workflows/templates/approvals（审批事实源未定）、chat、settings、observability 聚合。
- M8 部分 ✅ compose 装配并注入 10 个 app 服务（recipes/canvas/customnodes/capabilities/knowledge/browser/system/policy/auth/env），api 新增 `Services`+`WithServices`，nil 时 dataDir-only fallback 保部分装配/旧测试。`api.Deps` 20 字段+12 钩子 → 7 字段（Gateway/Runtime/Tasks/Storage/Templates/Approvals/Recorder）+2 钩子（OnModelSettingsChanged/ChatSearch），剩余皆核心域。api 例外边剩 10 条（agent/runtime、infrastructure/config|state|storage、model/gateway|provider、policy/approval、task/scheduler|task、workflow/workflow）。
- 例外净变化说明：删除 api 边 14 条，新增 `app/system -> infrastructure/backup|resource` 2 条（app-no-nonleaf-infrastructure，按 canvas→state 先例登记，M12 评估消费方接口）——这两条是下沉一层而非消除。
- M11 部分 ✅ 删除 compose 死导出 Scheduler()/Executor()/LastWatchdog()；测试随迁：capability sync+builtin seeding → tools/capabilities、corrupt registry+approval truncation → infrastructure/registrystore、patrol heal → observability/patrol、cron ID 唯一性 → task/cron。未做：Build 永不返回 error 的签名（影响 cmd/agent/main.go，待单独确认）；aggregator/end 测试仍在 compose（测 registerHandlers 装配表）。

## 实施状态（2026-12-30，第三块：M7 核心域 + M8 收尾 + M10/M13 + 数据所有权 ADR-0015）

架构例外棘轮 baseline：59 → 47。每步 build+vet+全量测试（含架构测试）通过，行为不变。

- M7 核心域 ✅ tasks/workflows/templates/approvals/chat/settings/observability 聚合全部下沉：新建 `app/approvals`（三源合并/四路决策/历史/审计收口唯一处）、`app/workflows`（含 templates 与 agent-ui 服务端动作）、`app/chat`（历史裁剪/重试/搜索注入/上传/文件解析）、`app/settings`（模型设置/dsh 导入）、`app/observability`（聚合）；`app/tasks` 由薄服务扩为任务中心全用例 + collaboration dispatch 面，DTO 随迁。api handler 只解码/写响应（SSE framing、multipart、file serving 留适配层）。
- M8 ✅ 收尾：`api.Deps`（7 字段+2 钩子）整体删除；`api.Server` 不再持有 cfg/store/sched/llm，改 `api.New(Options{...})` 值对象 + compose 注入全部 app 服务。api 例外边清零（10 条全删）。
- collaboration MCP ✅ 改依赖 `app/tasks` 消费方接口，删 storage/task 两条例外；两个 cmd 调用方传 `&apptasks.Service{Tasks: core.Tasks}`。
- 例外净变化：删 api 10 + collaboration 2 + envreport→gateway/provider 2（消费方接口 ModelProbe）+ policy→customnode 1（本地快照解析、fail-closed）= 15；新增 app/tasks→state、app/tasks→storage、app/workflows→state 3 条（原 api 直连边下沉一层，登记 M12 再评估）。59 − 15 + 3 = 47。
- M10 部分 ✅ DSHAvailable 单一来源 `App.dshAvailable()`（两定义可达状态等价，见 ADR-0015 第 4 项）+ 一致性测试。资源阈值/备份白名单未动。
- M13 ✅ Gateway nil 直连后门全删（实际三处：chat discuss、settings 连接测试、handlers chatWithLease，另 envreport 潜在 nil panic 同修）：fail-closed，生产行为不变（compose 中 gateway 与 llm 同生同灭），新增三处 fail-closed 测试。见 ADR-0015 第 3 项。
- 数据所有权（ADR-0015）：审批双事实源只收口合并点、未统一；state.db 双句柄双 schema 未合并、死表未删——两项均需拍板（迁移脚本/备份/回滚），现状/风险/建议/拍板点已登记 ADR-0015。M12 仍未做。
- 未做：M9 compose 业务残留、M12 数据所有权统一、M14 次级上帝包（handlers/daemon 出边）；剩余 47 条例外多为 domain→非叶 infra 与 handlers/daemon 结构性边。

## 实施状态（2026-12-30，第四块：M12 第 7 步 + M9/M10 清尾 + M14 handlers 拆分 + v0.40）

架构例外棘轮 baseline：32（不变）。每块 build+vet+全量测试通过，行为不变。

- M12 第 7 步 ✅ schema v5：8 死表 + 3 死列删除、approvals status CHECK 表重建（坏状态中止不静默改写）、9 死方法删除；approvals.json 兼容读路径删除（一次性导入保留），只读导出工具 `export-approvals`；backup 口径收敛 `backup.DefaultSources` + manifest format/schema/app version + Restore 版本门 + restart_required。旧库 v4 fixture 升级/回滚测试进仓。详见 M12_MIGRATION_AND_ROLLBACK.md 第 7 步记录。
- M9 ✅ compose 五处业务残留清出：direct-chat 校验/事件映射 → `app/chat.DirectChat`；chatSearch 格式化/searchStatus → `tools/search.FormatDigest/StatusOf`；dispatchGate fail 语义 → `resource.Gate.DispatchAllowed`；loadTemplates 覆盖合并 → `workflow.LoadMergedTemplates`。compose 只装配。
- M10 ✅ 收尾：资源阈值 → `resource.LeverThresholds`（本地模型占 ~30/31.8GB 的理由保留在域模块）；备份白名单 → `backup.DefaultSources`；DSHAvailable 单一来源此前已完成。
- M14 ✅ handlers 次级上帝包按节点类别拆分：facade（81 行）+ nodekit 共享契约/接缝（deps/envelope/approval/tool/subgraph/facade）+ 十个类别包（model/tool/approval/knowledge/flow/data/dispatch/time/loop/custom）+ executor。类别包只依赖 nodekit+workflow/kernel，跨模块边收敛到 nodekit 单一接缝：handlers 子树例外边 11 → 11（nodekit），baseline 不升。测试随类别迁移，跨类别集成测试留 facade。daemon 出边未动（下一轮）。
- v0.40 ✅ 单一版本源 `internal/infrastructure/version`（叶包）；compose.Version、backup AppVersion、CLI `-version`、README 中英、package.json/lock、RELEASE_NOTES、release.yml、package.sh 全部同步，一致性测试防漂移。历史文档（fixes/reviews/HANDOVER）不改。
- 未验证：Windows 真机、真实旧用户库升级（fixture 覆盖形状，未覆盖真实数据分布）；本轮不打包、不发布。
