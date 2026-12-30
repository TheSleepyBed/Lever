# 模块依赖图（第一阶段，只读审计）

# Lever 依赖审计（只读）

> 范围：`~/workspace/Lever_reconstruction` 生产 Go 代码（`_test.go` 单独标注）。
> 方法：`GOCACHE/GOPATH/GOMODCACHE=~/workspace/.tmp-recon/* ~/workspace/tools/go/bin/go list -f '{{.ImportPath}}|{{join .Imports ","}}|{{join .TestImports ","}}|{{join .XTestImports ","}}' ./...`，再以源码 import 行补 `file:line` 证据；SQL/表名/回调/共享状态用 grep 复核。未改生产代码。
> 结果：62 个包（其中 `internal/infrastructure`、`internal/knowledge`、`internal/observability` 为仅测试文件包），生产代码 `lever/*` 包级边 260 条。

## 0. 分层映射（判定前提，先说清）

仓库里**没有**名为 `domain` 或 `repository` 的包，也没有 Repository Interface 层；若不先定义映射，规则表无法判定。本报告按任务规则 + `docs/architecture/ARCHITECTURE.md` 映射：

| 层 | 包 |
|---|---|
| API | `internal/api` |
| Application | `internal/app/{canvas,capabilities,convert,customnodes,recipes}`（convert 是转换工具、非 Service） |
| Compose | `internal/compose`（+ 入口 `cmd/agent`） |
| Domain（业务模块） | `internal/{agent,knowledge,model,observability,policy,task,tools,workflow}/*` |
| Infrastructure | `internal/infrastructure/*`；其中叶包 `{atomicfile,env,errcode,jsonstore,sqlite,zipguard}` 按 ADR-0011 是“零业务依赖技术能力、任何模块可依赖”，非叶包 `{state,storage,config,registrystore,backup,resource}` 含业务表/业务结构 |
| Repository Interface | **不存在独立层**；接口散在消费方：`policy/approval.Store`、`tools/mcp.Store`、`tools/skill.Store`、`model/lease.Backend`、`task/scheduler.storeIface`（未导出）、`knowledge/*/Service`、`agent/runtime.Runtime` 等 |

因此下文对 `Domain→Infrastructure` 给两个口径：**严格口径**（任务规则字面）与 **ADR 口径**（叶包例外）。两者都列，不偷换。

## 结论速览

| 规则 | 结果 | 边数 |
|---|---|---|
| API→Compose | ✅ 无（方向相反：Compose→API） | 0 |
| Compose→各模块 | ✅ 允许，但它不装配 Application（API 自己拼 Service） | 37 条 lever 边 |
| API→Application | ⚠️ 只有 5 条，且仅覆盖 canvas/recipes/customnodes/capabilities 导入；其余全绕过 | 5 |
| Application→Domain | ⚠️ 方向对，但多为具体类型而非接口 | 13 |
| Application→Repository Interface | ❌ 无此层；直连具体 `infrastructure/state` | 2 条非叶 infra 边 |
| Infrastructure→Repository Interface | ⚠️ `registrystore` 实现 domain 定义的 Store 接口（DIP 方向对、import 方向反） | 6 条 infra→domain |
| Domain→API | ❌ 1 条真违规 | 1 |
| Domain→Infrastructure | ❌ 严格 63 条；ADR 叶包例外后仍剩 20 条非叶 | 63 / 20 |
| Workflow→`agent/acp`、`agent/daemon` | ✅ 无（workflow 全模块零 agent import） | 0 |
| API 直操数据库 | ❌ 2 处裸 SQL + 具体 `*storage.DB`/`*state.Store` 全面直访 | 见 §3/§4 |
| 模块间摸内部实现 | ❌ 跨业务模块 35 条（其中 14 条指向 observability，多为可例外） | 35 |

最该先清的五件事：① `task/cron→api` DTO 归属倒置；② API 裸 SQL 改 tasks 表；③ 同一 `state.db` 被 `state`+`storage` 双句柄双 schema 打开；④ approvals 双事实源（`approvals.json` 引擎 vs `storage.approvals` 表，API 现场合并）；⑤ `workflow/handlers`（出边 19）与 `agent/daemon`（出边 15）两个次级上帝包。

---

## 1. 包级依赖图（逐条 + file:line）

### 1.1 api→compose：0 条

`internal/api` 不 import `internal/compose`。实际方向是 `internal/compose → internal/api`（`internal/compose/compose.go:24`），入口 `cmd/agent/main.go:32` import compose、`:31` import api。这一条干净。

但 api 的总出边 36 条为全仓第二（仅次 compose 37）：Application 5 + 非 Application 内部 29 + `lever/frontend` + `lever/prompt`。即“不依赖 compose”不等于“只依赖 Application”——它绕过 compose 直接握有几乎所有子系统（§4）。

### 1.2 compose→各内部包：37 条 lever 边（36 内部 + templates）

- `internal/compose -> internal/agent/daemon  [internal/compose/compose.go:21]`
- `internal/compose -> internal/agent/envreport  [internal/compose/compose.go:22]`
- `internal/compose -> internal/agent/runtime  [internal/compose/compose.go:23]`
- `internal/compose -> internal/api  [internal/compose/compose.go:24]`
- `internal/compose -> internal/infrastructure/backup  [internal/compose/compose.go:25]`
- `internal/compose -> internal/infrastructure/config  [internal/compose/compose.go:26]`
- `internal/compose -> internal/infrastructure/env  [internal/compose/compose.go:27]`
- `internal/compose -> internal/infrastructure/registrystore  [internal/compose/compose.go:28]`
- `internal/compose -> internal/infrastructure/resource  [internal/compose/compose.go:29]`
- `internal/compose -> internal/infrastructure/state  [internal/compose/compose.go:30]`
- `internal/compose -> internal/infrastructure/storage  [internal/compose/compose.go:31]`
- `internal/compose -> internal/knowledge/memory  [internal/compose/compose.go:32]`
- `internal/compose -> internal/knowledge/retrieval  [internal/compose/compose.go:33]`
- `internal/compose -> internal/knowledge/wiki  [internal/compose/compose.go:34]`
- `internal/compose -> internal/model/gateway  [internal/compose/compose.go:35]`
- `internal/compose -> internal/model/provider  [internal/compose/compose.go:36]`
- `internal/compose -> internal/observability/notify  [internal/compose/compose.go:37, internal/compose/handlers_wiring.go:9]`
- `internal/compose -> internal/observability/obs  [internal/compose/compose.go:38]`
- `internal/compose -> internal/observability/patrol  [internal/compose/compose.go:39]`
- `internal/compose -> internal/observability/watchdog  [internal/compose/compose.go:40, internal/compose/background.go:13]`
- `internal/compose -> internal/policy/approval  [internal/compose/compose.go:41]`
- `internal/compose -> internal/policy/auth  [internal/compose/compose.go:42]`
- `internal/compose -> internal/policy/policy  [internal/compose/compose.go:43]`
- `internal/compose -> internal/task/cron  [internal/compose/compose.go:44]`
- `internal/compose -> internal/task/scheduler  [internal/compose/compose.go:45]`
- `internal/compose -> internal/task/task  [internal/compose/compose.go:46]`
- `internal/compose -> internal/tools/adapter  [internal/compose/compose.go:47]`
- `internal/compose -> internal/tools/browser  [internal/compose/compose.go:48]`
- `internal/compose -> internal/tools/capabilities  [internal/compose/compose.go:49]`
- `internal/compose -> internal/tools/fetch  [internal/compose/compose.go:50]`
- `internal/compose -> internal/tools/mcp  [internal/compose/compose.go:51]`
- `internal/compose -> internal/tools/search  [internal/compose/compose.go:52]`
- `internal/compose -> internal/tools/skill  [internal/compose/compose.go:53]`
- `internal/compose -> internal/tools/tools  [internal/compose/compose.go:54]`
- `internal/compose -> internal/workflow/handlers  [internal/compose/compose.go:55, internal/compose/handlers_wiring.go:10]`
- `internal/compose -> internal/workflow/workflow  [internal/compose/compose.go:56, internal/compose/handlers_wiring.go:11]`
- `internal/compose -> templates  [internal/compose/compose.go:57]`

观察：
- compose **不** import 任何 `internal/app/*`：Application Service 由 API 在请求时自拼（§4），装配职责分裂在 compose 与 api 两处。
- compose 不直连 `agent/acp`、`agent/dsh`、`model/lease`、`task/queue`、`workflow/customnode` 及叶包 `{atomicfile,errcode,jsonstore,sqlite,zipguard}`——这些经 daemon/handlers/app 间接到达，边界尚可。
- `cmd/agent` 仍是第二装配根：`cmd/agent/main.go:148` 开 `state.Store`、`:192` 开 `provider.Client`、`:201` 开 `daemon.Core` 后才 `compose.Build`（`:209`）。compose 的 `Build` 签名因此收具体类型 `*state.Store`、`*daemon.Core`（`internal/compose/compose.go:127-128`）。

### 1.3 app→domain：13 条；app→infrastructure：8 条

Application→Domain（方向允许，具体类型问题见 §5）：

- `internal/app/canvas -> internal/observability/obs  [internal/app/canvas/canvas.go:28]`
- `internal/app/canvas -> internal/policy/policy  [internal/app/canvas/service.go:17]`
- `internal/app/canvas -> internal/task/scheduler  [internal/app/canvas/canvas.go:29]`
- `internal/app/canvas -> internal/workflow/workflow  [internal/app/canvas/service.go:18, internal/app/canvas/canvas.go:30]`
- `internal/app/capabilities -> internal/tools/mcp  [internal/app/capabilities/capabilities.go:30]`
- `internal/app/capabilities -> internal/tools/skill  [internal/app/capabilities/capabilities.go:31]`
- `internal/app/convert -> internal/policy/policy  [internal/app/convert/convert.go:24]`
- `internal/app/convert -> internal/workflow/customnode  [internal/app/convert/convert.go:25]`
- `internal/app/convert -> internal/workflow/workflow  [internal/app/convert/convert.go:26]`
- `internal/app/customnodes -> internal/workflow/customnode  [internal/app/customnodes/customnodes.go:28]`
- `internal/app/recipes -> internal/observability/obs  [internal/app/recipes/recipes.go:24]`
- `internal/app/recipes -> internal/workflow/customnode  [internal/app/recipes/service.go:19, internal/app/recipes/recipe.go:20, internal/app/recipes/recipes.go:25]`
- `internal/app/recipes -> internal/workflow/workflow  [internal/app/recipes/recipe.go:21]`

Application→Infrastructure（其中 `state` 为非叶、含 workflow 表结构）：

- `internal/app/canvas -> internal/infrastructure/errcode  [internal/app/canvas/service.go:15, internal/app/canvas/canvas.go:25]`
- `internal/app/canvas -> internal/infrastructure/jsonstore  [internal/app/canvas/canvas.go:26]`
- `internal/app/canvas -> internal/infrastructure/state  [internal/app/canvas/service.go:16, internal/app/canvas/canvas.go:27]`
- `internal/app/convert -> internal/infrastructure/state  [internal/app/convert/convert.go:23]`
- `internal/app/customnodes -> internal/infrastructure/zipguard  [internal/app/customnodes/customnodes.go:27]`
- `internal/app/recipes -> internal/infrastructure/errcode  [internal/app/recipes/service.go:18, internal/app/recipes/recipe_zip.go:34]`
- `internal/app/recipes -> internal/infrastructure/jsonstore  [internal/app/recipes/recipes.go:23]`
- `internal/app/recipes -> internal/infrastructure/zipguard  [internal/app/recipes/recipe_zip.go:35]`

另 app→app 4 条（canvas/capabilities/recipes→convert、recipes→customnodes），无环。app 总出边 25。

### 1.4 domain→api：1 条（真违规）

- `internal/task/cron -> internal/api  [internal/task/cron/cron.go:22]`

证据细节：`internal/task/cron/cron.go:22` import api，只为用 DTO `api.CronJob`——`cron.go:42` 字段 `jobs []api.CronJob`、`:79` `List() []api.CronJob`、`:101` `Add(job api.CronJob)`；而接口 `api.CronManager` 定义在 `internal/api/deps.go:53-58`、DTO 在 `deps.go:40-51`，cron 结构化实现它、compose 再塞回 `api.Deps.Cron`。接口反转做了一半：方法集反转了，**数据契约归属没反转**，于是形成逻辑环（§2 L1）。修法明确：`CronJob` 下沉到 `task/cron`（或 app 层），api 只留别名/转换，此边可清。

### 1.5 domain→infrastructure：63 条（叶包 43 + 非叶 20）

- `internal/agent/acp -> internal/infrastructure/config  [internal/agent/acp/acp.go:40, internal/agent/acp/discover.go:22]`
- `internal/agent/acp -> internal/infrastructure/env  [internal/agent/acp/discover.go:23]`
- `internal/agent/acp -> internal/infrastructure/errcode  [internal/agent/acp/acp.go:41]`
- `internal/agent/daemon -> internal/infrastructure/atomicfile  [internal/agent/daemon/dsh.go:11]`
- `internal/agent/daemon -> internal/infrastructure/config  [internal/agent/daemon/dsh.go:12, internal/agent/daemon/core.go:14, internal/agent/daemon/supervisor.go:23, internal/agent/daemon/env.go:35]`
- `internal/agent/daemon -> internal/infrastructure/env  [internal/agent/daemon/core.go:15, internal/agent/daemon/dsh_import.go:4]`
- `internal/agent/daemon -> internal/infrastructure/jsonstore  [internal/agent/daemon/supervisor.go:24]`
- `internal/agent/daemon -> internal/infrastructure/state  [internal/agent/daemon/daemon.go:24]`
- `internal/agent/daemon -> internal/infrastructure/storage  [internal/agent/daemon/core.go:16]`
- `internal/agent/dsh -> internal/infrastructure/errcode  [internal/agent/dsh/dsh.go:15]`
- `internal/agent/dsh -> internal/infrastructure/jsonstore  [internal/agent/dsh/sync.go:10]`
- `internal/agent/runtime -> internal/infrastructure/errcode  [internal/agent/runtime/runtime.go:12]`
- `internal/knowledge/memory -> internal/infrastructure/atomicfile  [internal/knowledge/memory/memory.go:32]`
- `internal/knowledge/memory -> internal/infrastructure/jsonstore  [internal/knowledge/memory/candidate.go:14]`
- `internal/knowledge/memory -> internal/infrastructure/sqlite  [internal/knowledge/memory/memory.go:33]`
- `internal/knowledge/retrieval -> internal/infrastructure/atomicfile  [internal/knowledge/retrieval/retrieval.go:32]`
- `internal/knowledge/retrieval -> internal/infrastructure/jsonstore  [internal/knowledge/retrieval/retrieval.go:33]`
- `internal/knowledge/wiki -> internal/infrastructure/atomicfile  [internal/knowledge/wiki/wiki.go:25]`
- `internal/knowledge/wiki -> internal/infrastructure/jsonstore  [internal/knowledge/wiki/wiki.go:26]`
- `internal/model/gateway -> internal/infrastructure/errcode  [internal/model/gateway/gateway.go:34]`
- `internal/model/provider -> internal/infrastructure/env  [internal/model/provider/provider.go:32]`
- `internal/model/provider -> internal/infrastructure/jsonstore  [internal/model/provider/store.go:9]`
- `internal/observability/obs -> internal/infrastructure/atomicfile  [internal/observability/obs/record_persist.go:46]`
- `internal/observability/obs -> internal/infrastructure/errcode  [internal/observability/obs/bus.go:4]`
- `internal/observability/patrol -> internal/infrastructure/backup  [internal/observability/patrol/patrol.go:21]`
- `internal/observability/patrol -> internal/infrastructure/errcode  [internal/observability/patrol/patrol.go:22]`
- `internal/observability/patrol -> internal/infrastructure/resource  [internal/observability/patrol/patrol.go:23]`
- `internal/observability/watchdog -> internal/infrastructure/resource  [internal/observability/watchdog/watchdog.go:27]`
- `internal/policy/auth -> internal/infrastructure/jsonstore  [internal/policy/auth/totp.go:33, internal/policy/auth/session.go:16]`
- `internal/policy/policy -> internal/infrastructure/errcode  [internal/policy/policy/envelope.go:9]`
- `internal/policy/policy -> internal/infrastructure/jsonstore  [internal/policy/policy/permissions.go:11]`
- `internal/policy/policy -> internal/infrastructure/state  [internal/policy/policy/policy.go:15, internal/policy/policy/envelope.go:10, internal/policy/policy/permissions.go:12]`
- `internal/task/cron -> internal/infrastructure/registrystore  [internal/task/cron/cron.go:23]`
- `internal/task/cron -> internal/infrastructure/state  [internal/task/cron/cron.go:24]`
- `internal/task/scheduler -> internal/infrastructure/errcode  [internal/task/scheduler/scheduler.go:44, internal/task/scheduler/collab.go:13]`
- `internal/task/scheduler -> internal/infrastructure/state  [internal/task/scheduler/scheduler.go:45]`
- `internal/task/scheduler -> internal/infrastructure/storage  [internal/task/scheduler/collab.go:14]`
- `internal/task/task -> internal/infrastructure/errcode  [internal/task/task/task.go:18, internal/task/task/service.go:15]`
- `internal/task/task -> internal/infrastructure/storage  [internal/task/task/service.go:16]`
- `internal/tools/adapter -> internal/infrastructure/errcode  [internal/tools/adapter/adapter.go:32, internal/tools/adapter/tools.go:17]`
- `internal/tools/adapter -> internal/infrastructure/state  [internal/tools/adapter/adapter.go:33, internal/tools/adapter/tools.go:18]`
- `internal/tools/browser -> internal/infrastructure/env  [internal/tools/browser/discover.go:5]`
- `internal/tools/browser -> internal/infrastructure/errcode  [internal/tools/browser/ws.go:13, internal/tools/browser/cdp.go:7, internal/tools/browser/discover.go:6, internal/tools/browser/security.go:14, internal/tools/browser/manager.go:22, internal/tools/browser/snapshot.go:13, internal/tools/browser/source_mouse.go:12]`
- `internal/tools/browser -> internal/infrastructure/jsonstore  [internal/tools/browser/settings.go:9]`
- `internal/tools/browser -> internal/infrastructure/state  [internal/tools/browser/snapshot.go:14]`
- `internal/tools/fetch -> internal/infrastructure/errcode  [internal/tools/fetch/fetch.go:35]`
- `internal/tools/fetch -> internal/infrastructure/state  [internal/tools/fetch/fetch.go:36]`
- `internal/tools/mcp -> internal/infrastructure/env  [internal/tools/mcp/mcp.go:21]`
- `internal/tools/search -> internal/infrastructure/errcode  [internal/tools/search/search.go:28]`
- `internal/tools/search -> internal/infrastructure/state  [internal/tools/search/search.go:29]`
- `internal/tools/tools -> internal/infrastructure/atomicfile  [internal/tools/tools/fileops.go:15]`
- `internal/tools/tools -> internal/infrastructure/env  [internal/tools/tools/exec.go:6]`
- `internal/tools/tools -> internal/infrastructure/errcode  [internal/tools/tools/tools.go:28, internal/tools/tools/fileops.go:16]`
- `internal/tools/tools -> internal/infrastructure/state  [internal/tools/tools/tools.go:29, internal/tools/tools/fileops.go:17]`
- `internal/workflow/customnode -> internal/infrastructure/errcode  [internal/workflow/customnode/customnode.go:42]`
- `internal/workflow/customnode -> internal/infrastructure/jsonstore  [internal/workflow/customnode/customnode.go:43]`
- `internal/workflow/handlers -> internal/infrastructure/env  [internal/workflow/handlers/handlers_dify.go:45]`
- `internal/workflow/handlers -> internal/infrastructure/errcode  [internal/workflow/handlers/handlers_dify.go:46, internal/workflow/handlers/handlers_loop.go:14, internal/workflow/handlers/handlers_custom.go:26, internal/workflow/handlers/handlers_dispatch.go:31, internal/workflow/handlers/handlers_time_prompt.go:10, internal/workflow/handlers/handlers.go:24]`
- `internal/workflow/handlers -> internal/infrastructure/jsonstore  [internal/workflow/handlers/handlers_loop.go:15]`
- `internal/workflow/handlers -> internal/infrastructure/state  [internal/workflow/handlers/handlers_dify.go:47, internal/workflow/handlers/handlers_loop.go:16, internal/workflow/handlers/handlers_dispatch.go:32, internal/workflow/handlers/handlers.go:25]`
- `internal/workflow/handlers -> internal/infrastructure/storage  [internal/workflow/handlers/handlers_dispatch.go:33, internal/workflow/handlers/handlers.go:26]`
- `internal/workflow/workflow -> internal/infrastructure/errcode  [internal/workflow/workflow/workflow.go:17, internal/workflow/workflow/contract.go:29]`
- `internal/workflow/workflow -> internal/infrastructure/jsonstore  [internal/workflow/workflow/idempotency.go:15]`

分类判定：
- **叶包 43 条**（`errcode` 入边全仓 21、`jsonstore` 16、`env` 14 为最高）：按 ADR-0011 是设计内例外，建议在规则表里正式写成“Domain→Infra 叶包允许”，而不是长期挂违规。`errcode/env/jsonstore/atomicfile/sqlite` 本身零业务依赖（已有 `internal/infrastructure/boundary_test.go` 锁定）。
- **非叶 20 条**是真问题，集中在三处：
  - `infrastructure/state` 被 10 个 domain 包依赖（daemon、policy、cron、scheduler、adapter、browser、fetch、search、tools、handlers）：`state.Workflow/Node/Envelope/NodeType` 已成事实上的共享内核，却住在 infrastructure 里，含状态机（`internal/infrastructure/state/types.go:207,234` 转换表）。这不是“用个工具包”，是领域模型放错层。
  - `infrastructure/storage` 被 daemon、scheduler、task、handlers 依赖：具体 `*storage.DB` + `storage.Task/Approval` 行结构外泄（§3）。
  - `infrastructure/config` 被 acp、daemon 依赖：agent 适配层读全局配置结构，可改为 compose 注入窄配置。
  - `observability/{patrol,watchdog}→infrastructure/{backup,resource}`、`task/cron→registrystore`：巡检/定时这类“应用服务”性质代码住在 domain 模块里，自然要碰 infra——归属问题多于依赖问题。

### 1.6 api→非 Application 内部包：29 条（绕行面，详见 §4）

- `internal/api -> internal/agent/runtime  [internal/api/deps.go:11]`
- `internal/api -> internal/infrastructure/atomicfile  [internal/api/agent_token.go:21]`
- `internal/api -> internal/infrastructure/backup  [internal/api/deps.go:13, internal/api/routes2.go:17]`
- `internal/api -> internal/infrastructure/config  [internal/api/api.go:31]`
- `internal/api -> internal/infrastructure/env  [internal/api/settings.go:9]`
- `internal/api -> internal/infrastructure/errcode  [internal/api/env_routes.go:10, internal/api/api.go:32, internal/api/settings.go:10, internal/api/routes.go:17, internal/api/routes2.go:18, internal/api/knowledge_routes.go:17, internal/api/chat.go:30, internal/api/recipes.go:20, internal/api/agent_ui.go:35, internal/api/tasks_dto.go:19, internal/api/permissions.go:6, internal/api/agent_token.go:22, internal/api/tasks_delete.go:7, internal/api/custom_nodes.go:28, internal/api/canvas_api.go:13, internal/api/capabilities_import.go:14]`
- `internal/api -> internal/infrastructure/jsonstore  [internal/api/auth.go:17]`
- `internal/api -> internal/infrastructure/resource  [internal/api/deps.go:14]`
- `internal/api -> internal/infrastructure/state  [internal/api/api.go:33, internal/api/routes.go:18, internal/api/tasks_dto.go:20, internal/api/tasks_delete.go:8]`
- `internal/api -> internal/infrastructure/storage  [internal/api/deps.go:15, internal/api/routes.go:19, internal/api/tasks_dto.go:21]`
- `internal/api -> internal/infrastructure/zipguard  [internal/api/recipes.go:21, internal/api/custom_nodes.go:29]`
- `internal/api -> internal/knowledge/memory  [internal/api/deps.go:16, internal/api/routes2.go:19]`
- `internal/api -> internal/knowledge/retrieval  [internal/api/deps.go:17, internal/api/knowledge_routes.go:18]`
- `internal/api -> internal/knowledge/wiki  [internal/api/deps.go:18, internal/api/knowledge_routes.go:19]`
- `internal/api -> internal/model/gateway  [internal/api/deps.go:19, internal/api/observability.go:16]`
- `internal/api -> internal/model/provider  [internal/api/api.go:34, internal/api/settings.go:11, internal/api/chat.go:31]`
- `internal/api -> internal/observability/notify  [internal/api/deps.go:20]`
- `internal/api -> internal/observability/obs  [internal/api/api.go:35, internal/api/deps.go:21, internal/api/agent_ui.go:36, internal/api/observability.go:17]`
- `internal/api -> internal/observability/watchdog  [internal/api/deps.go:22]`
- `internal/api -> internal/policy/approval  [internal/api/deps.go:23, internal/api/routes.go:20, internal/api/observability.go:18]`
- `internal/api -> internal/policy/auth  [internal/api/auth.go:18, internal/api/deps.go:24]`
- `internal/api -> internal/policy/policy  [internal/api/routes.go:21, internal/api/routes2.go:20, internal/api/permissions.go:7]`
- `internal/api -> internal/task/scheduler  [internal/api/api.go:36]`
- `internal/api -> internal/task/task  [internal/api/deps.go:25, internal/api/routes.go:22, internal/api/tasks_dto.go:22]`
- `internal/api -> internal/tools/browser  [internal/api/settings.go:12, internal/api/deps.go:26, internal/api/routes2.go:21]`
- `internal/api -> internal/tools/mcp  [internal/api/deps.go:27, internal/api/routes2.go:22]`
- `internal/api -> internal/tools/skill  [internal/api/deps.go:28, internal/api/routes2.go:23]`
- `internal/api -> internal/workflow/customnode  [internal/api/custom_nodes.go:30]`
- `internal/api -> internal/workflow/workflow  [internal/api/deps.go:29, internal/api/routes.go:23, internal/api/agent_ui.go:37]`

### 1.7 infrastructure→domain：6 条

- `internal/infrastructure/registrystore -> internal/observability/obs  [internal/infrastructure/registrystore/registrystore.go:21]`
- `internal/infrastructure/registrystore -> internal/policy/approval  [internal/infrastructure/registrystore/registrystore.go:22]`
- `internal/infrastructure/registrystore -> internal/tools/mcp  [internal/infrastructure/registrystore/registrystore.go:23]`
- `internal/infrastructure/registrystore -> internal/tools/skill  [internal/infrastructure/registrystore/registrystore.go:24]`
- `internal/infrastructure/state -> internal/observability/obs  [internal/infrastructure/state/store.go:15]`
- `internal/infrastructure/storage -> internal/observability/obs  [internal/infrastructure/storage/storage.go:31]`

`registrystore` 四条是实现 `approval.Store`/`mcp.Store`/`skill.Store` 接口所必需的类型引用（`internal/infrastructure/registrystore/registrystore.go:294,313,352,363` 用 `approval.Request` 等）——这是 DIP 的正常形状，但它同时兼任通用 JSON 读写（`registrystore.go:27-67`）与三类注册表持久化，一个包三职责。`state/storage→obs` 两条是日志接口引用，可例外或改用叶包式 logger 接口下沉。

### 1.8 跨业务模块：35 条

- `internal/agent/acp -> internal/observability/obs  [internal/agent/acp/acp.go:42]`
- `internal/agent/daemon -> internal/model/lease  [internal/agent/daemon/core.go:17]`
- `internal/agent/daemon -> internal/observability/obs  [internal/agent/daemon/daemon.go:25, internal/agent/daemon/core.go:18, internal/agent/daemon/supervisor.go:25]`
- `internal/agent/daemon -> internal/task/scheduler  [internal/agent/daemon/core.go:19]`
- `internal/agent/daemon -> internal/task/task  [internal/agent/daemon/core.go:20]`
- `internal/agent/daemon -> internal/tools/browser  [internal/agent/daemon/env.go:36]`
- `internal/agent/envreport -> internal/model/gateway  [internal/agent/envreport/envreport.go:18]`
- `internal/agent/envreport -> internal/model/provider  [internal/agent/envreport/envreport.go:19]`
- `internal/agent/envreport -> internal/observability/obs  [internal/agent/envreport/envreport.go:20]`
- `internal/model/gateway -> internal/observability/obs  [internal/model/gateway/gateway.go:36]`
- `internal/model/provider -> internal/observability/obs  [internal/model/provider/provider.go:33]`
- `internal/policy/policy -> internal/workflow/customnode  [internal/policy/policy/policy.go:16, internal/policy/policy/permissions.go:13]`
- `internal/task/cron -> internal/observability/obs  [internal/task/cron/cron.go:25]`
- `internal/task/cron -> internal/observability/watchdog  [internal/task/cron/cron.go:26]`
- `internal/task/cron -> internal/workflow/workflow  [internal/task/cron/cron.go:28]`
- `internal/task/scheduler -> internal/agent/runtime  [internal/task/scheduler/collab.go:12]`
- `internal/task/scheduler -> internal/observability/obs  [internal/task/scheduler/scheduler.go:46, internal/task/scheduler/collab.go:15]`
- `internal/task/task -> internal/model/lease  [internal/task/task/service.go:17]`
- `internal/task/task -> internal/observability/obs  [internal/task/task/service.go:18]`
- `internal/tools/adapter -> internal/observability/obs  [internal/tools/adapter/adapter.go:34]`
- `internal/tools/adapter -> internal/policy/policy  [internal/tools/adapter/tools.go:19]`
- `internal/tools/capabilities -> internal/agent/runtime  [internal/tools/capabilities/sync.go:32]`
- `internal/tools/capabilities -> internal/observability/obs  [internal/tools/capabilities/sync.go:33]`
- `internal/tools/tools -> internal/observability/obs  [internal/tools/tools/tools.go:30]`
- `internal/workflow/handlers -> internal/knowledge/memory  [internal/workflow/handlers/handlers.go:27]`
- `internal/workflow/handlers -> internal/knowledge/retrieval  [internal/workflow/handlers/handlers_dify.go:48, internal/workflow/handlers/handlers.go:28]`
- `internal/workflow/handlers -> internal/knowledge/wiki  [internal/workflow/handlers/handlers_dify.go:49, internal/workflow/handlers/handlers.go:29]`
- `internal/workflow/handlers -> internal/model/gateway  [internal/workflow/handlers/handlers.go:30]`
- `internal/workflow/handlers -> internal/model/provider  [internal/workflow/handlers/handlers.go:31]`
- `internal/workflow/handlers -> internal/observability/obs  [internal/workflow/handlers/handlers.go:32]`
- `internal/workflow/handlers -> internal/observability/watchdog  [internal/workflow/handlers/handlers_time_prompt.go:11]`
- `internal/workflow/handlers -> internal/policy/approval  [internal/workflow/handlers/handlers.go:33]`
- `internal/workflow/handlers -> internal/policy/policy  [internal/workflow/handlers/handlers_loop.go:17, internal/workflow/handlers/handlers_dispatch.go:34, internal/workflow/handlers/handlers.go:34]`
- `internal/workflow/handlers -> internal/task/task  [internal/workflow/handlers/handlers_dispatch.go:35, internal/workflow/handlers/handlers.go:35]`
- `internal/workflow/handlers -> internal/tools/adapter  [internal/workflow/handlers/handlers_dify.go:50, internal/workflow/handlers/handlers.go:36]`

其中指向 observability 14 条（`obs` 12 + `watchdog` 2）：日志/追踪横切，方向统一（业务→obs，obs 不回指业务，已有 `internal/observability/boundary_test.go` 锁定），建议列为例外类。剩余 21 条里真正摸内部实现的是：`agent/daemon→task/{scheduler,task}`+`tools/browser`+`model/lease`（daemon 兼任装配根，`internal/agent/daemon/core.go:89` 开 storage、组装 task 服务）、`workflow/handlers→{knowledge×3,model×2,policy×2,task,tools/adapter}`（节点 handler 天然要调各子系统，但应只经接口——现多为具体类型，见 §5）、`policy/policy→workflow/customnode`（策略层识自定义节点定义）、`task/task→model/lease`（租约归属在 task 与 model 两处）。

出边扇出 Top：compose 37、api 36、workflow/handlers 19、agent/daemon 15、tools/adapter 10。入边 Top：obs 22、errcode 21、jsonstore 16、state 15、env 14。

### 1.9 测试边（不计入生产违规，但架构测试须显式放行）

生产边之外的 test-only 边：`api→model/lease`、`infrastructure/storage→{state,policy/approval}`、`model/lease→infrastructure/storage`、`workflow/handlers→model/lease`、`knowledge/wiki→knowledge/retrieval`、`server/mcp/collaboration→model/lease`，及各包自引用 XTest。注意 `model/lease` 生产零出边、靠 `lease.Backend` 接口（`internal/model/lease/lease.go:27`）由 `storage.DB` 实现——这是全仓 DIP 做得最干净的一处，可作模板。

---

## 2. 逻辑循环（包级无环，运行时有环）

Go 编译器已防包级 import 环（`go list ./...` 成功即证）。以下为回调/接口反转/共享状态构成的逻辑环，按风险排序：

| # | 逻辑环 | 证据 | 风险/处置 |
|---|---|---|---|
| L1 | API↔Task/cron：api 定义 `CronManager`+`CronJob`，cron 实现并 import api，compose 把 cron 塞回 api | `internal/api/deps.go:40-58`；`internal/task/cron/cron.go:22,42,79,101` | DTO 归属倒置；下沉 DTO 即可断环（可清） |
| L2 | API→回调→daemon/core→scheduler/task→…：api 的 13 个 func 字段由 compose 闭包捕获 core/envreport | `internal/api/deps.go:88-108`；`internal/compose/compose.go:536-590` 一带赋值 | api 表面不 import daemon，运行时直达 dsh 监督/环境修复；闭包无类型契约、nil 降级散落。可清：收敛为 2-3 个 app 层接口 |
| L3 | 构造后晚绑定回填：`core.Executor.DSHAvailable/DirectChat/DirectChatStream`、`core.Tasks.SetDispatchGate/SetPermissionModeProvider`、`approvals.OnChange`、`bus.SetSink`、`gateway.SetObserver`、`core.Executor.Observe` | `internal/compose/compose.go:155,166,182-198,350,500,505` `compose.go:175` | 对象先以半成品存在、靠 compose 回填才完整；漏填即静默降级（如 `handlers.go:733-734` 无 Gateway 时直连 provider）。建议构造参数注入或 Build 后断言必填项 |
| L4 | handlers.Deps 晚绑定 func 集：Executor/ToolRegistry/Tasks/DSHAvailable/DispatchGate/NotifyApproval/ApprovalAutoMaxLevel 每次调用现读 compose 的 App | `internal/workflow/handlers/handlers.go:41-76`；`internal/compose/handlers_wiring.go:22-48` | handlers↔compose↔executor/scheduler 运行时互指；`Deps` 还自带共享 loop 状态（`handlers.go:73-75`）。属有意设计（注释明示），但应登记为例外并锁字段集 |
| L5 | workflow.Executor 钩子：`OnEvent/PolicyFor/TraceContext` + `Lease/ApprovalGate` 接口由外层注入 | `internal/workflow/workflow/executor.go:21-29,110-124`；`internal/compose/compose.go:482` TraceContext | 这是正确的接口反转（workflow 保持叶包），保留；仅需防钩子内回调 executor 造成重入 |
| L6 | 审批双写/双读环：handlers 与 api 写 `approval.Engine`（registrystore 文件），task 服务写 `storage.approvals` 表，api 列表时两边合并、删除时两边各取消一遍 | `internal/workflow/handlers/handlers.go:1228-1262`；`internal/task/task/service.go:475,525,1046`；`internal/api/routes.go:871-916`；`internal/api/tasks_delete.go:18-30` | 同一概念两事实源，靠 API 现场对账；状态所有权（小本本第 3 条）实际分裂。可清但需迁移，优先级高 |
| L7 | 共享 DB 文件双句柄：`state.Open` 与 `storage.Open` 打开同一 `state.db`，两套 schema 都建 `workflows`/`events` 表（列不同，靠 `IF NOT EXISTS`+补列迁移共存） | `cmd/agent/main.go:148`；`internal/agent/daemon/core.go:87-89`；`internal/infrastructure/state/store.go:57-90`；`internal/infrastructure/storage/storage.go:135-172,231-268` | 谁先开谁定表形；两包互不知对方列。必须合并为单一 schema 所有者或拆文件 |
| L8 | 全局/包级可变状态：`agent/daemon` 的 `profileMu`、discovery 缓存；`prompt`/`skills` 嵌入 FS 全局；多处包级 map（policy.Presets、workflow schema 等多为只读表） | `internal/agent/daemon/dsh.go:164`；`internal/agent/daemon/supervisor.go:74-99` | 只读表无碍；`profileMu`+缓存是 daemon 内部共享，跨 goroutine 顺序耦合，登记即可 |

另：`model/gateway` 的 observer、`tools/adapter` 的 Observer/Gate（`internal/tools/adapter/adapter.go:132,145`，Gate 当前未接线）同属 L3/L5 型，方向正确。

---

## 3. 直访其他模块内部 DB 表 / 结构

### 3.1 表清单与所有者

- `infrastructure/storage`（`storage.go:98-230` 建表）：`schema_migrations, tasks, task_steps, workflows, workflow_templates, approvals, events, artifacts, memory_index, mcp_registry, skill_registry, sessions, snapshots, model_lease`。
- `infrastructure/state`（`store.go:57-90`）：`workflows, node_runs, events`——与 storage 同文件、同名表、不同列（L7）。
- `knowledge/memory` 自有 `memory-index.db` 的 `memory_index` 表（`internal/knowledge/memory/memory.go:512-571`）——与 storage 的 `memory_index`（`storage.go:182-188`，列亦不同）同名不同库；storage 侧 `UpsertMemoryIndex`（`entities.go:413`）生产代码无调用方，属死表/死方法，建议删。
- 同理 storage 的 `UpsertWorkflow/UpsertTemplate/UpsertMCP/UpsertSkill/UpsertSession/AddArtifact/AddSnapshot/AddTaskStep`（`entities.go:385-476`）生产无外部调用——一整排“预留仓储方法”与真实所有者（workflow.TemplateStore、registrystore、memory）重复，误导边界。建议删或标注。

### 3.2 跨包裸 SQL：仅 API 两处（但性质最重）

全仓生产代码中，infrastructure 与 memory 之外出现 SQL 的只有：

- `internal/api/routes.go:449` `d.Storage.SQL().Exec("UPDATE tasks SET title=? WHERE id=?", ...)`
- `internal/api/routes.go:452` `d.Storage.SQL().Exec("UPDATE tasks SET context=? WHERE id=?", ...)`

根源是 `internal/infrastructure/storage/storage.go:80` `func (d *DB) SQL() *sql.DB` 把句柄公开（注释称供 sibling 窄查询，实际唯一生产调用方就是上面两处；lease/task claim 早已走方法）。删 `SQL()` + 给 task 服务加 `UpdateTitleContext` 即可清，且可由架构测试永久禁止（§6）。

### 3.3 经具体仓储类型直访（无裸 SQL、但摸表结构）

- API：`Deps.Storage *storage.DB`（`internal/api/deps.go:65`），调用 `ListApprovals/ListEvents/DecideApproval` 共十余处（`routes.go:394,881,916,1004`、`tasks_delete.go:18,21`、`observability.go:125`），并直接以 `storage.Task/Event` 行结构拼 DTO（`routes.go:157,239,392`、`tasks_dto.go:116,143`）。审批表归 policy、任务表归 task，API 两边都直读。
- API：`Server.store *state.Store`（`internal/api/api.go:63,92`），直读 `ListWorkflows/GetWorkflow/NodeRuns/Events`（`api.go:632-664,786`、`routes.go:265-357`、`agent_ui.go:179,337,411`），以 `state.Workflow/NodeRun` 拼 DTO（`tasks_dto.go:205-266`）。
- Task 服务：`*storage.DB` 为其仓储（`internal/task/task/service.go:69,163`），`storage.Task` 贯穿其公开签名（`service.go:26,188,253-255,356,402`），并外溢到 scheduler（`internal/task/scheduler/collab.go:181,342,378`）、handlers 的 `DispatchTaskService` 接口（`internal/workflow/handlers/handlers_dispatch.go:41-43`）、`server/mcp/collaboration/collaboration.go:30-33`。行结构即领域模型，无转换层。
- `state.Envelope/Node` 被 tools 全家当作结果类型（`internal/tools/tools/tools.go:125,160-176`、`browser/snapshot.go:643-697`、`search/search.go:478-509`、`fetch/fetch.go:492-527`、`adapter/adapter.go:113,226-254`、`adapter/tools.go:88`），policy 以 `state.Node` 为裁决输入（`internal/policy/policy/policy.go:66-92,114,151,285`）。这是 §1.5“共享内核住错层”的具体形状。
- 文件型注册表同理：`registrystore` 直存 `skill.Skill/mcp.Server/approval.Request` 结构（`registrystore.go:87-92,190-195,291-366`），文件格式即对方结构 JSON，无版本字段隔离（改结构即改存档格式）。

正面例子：knowledge 三接口（`memory.Service/wiki.Service/retrieval.Service`）、`agent/runtime.Runtime`、`model/lease.Backend`、`tools/adapter.Registry`——调用方不持有具体 store。已有 boundary 测试锁 knowledge/observability/infrastructure 叶包/workflow 叶包四处，是现成模板。

---

## 4. 绕过 Application Service 的路径

Application 层目前只有 4 个真 Service（canvas、recipes、customnodes、capabilities 导入）+ convert 工具。API 对它们的用法本身也有绕行：

1. **API 自拼 Service（迷你装配根）**：`internal/api/recipes.go:31-34`、`custom_nodes.go:38-39`、`canvas_api.go:18-19`、`capabilities_import.go:22-27` 在请求路径上现构造 Service 并塞具体依赖（`d.Skills/d.MCP` 等）。compose 不 import app（§1.2），装配职责因此双头。
2. **同域内绕 Service 直摸存储**：`internal/api/agent_ui.go:173-174,315-322,387-394` 直接 `recipes.Lock/Load/Find` 读配方库文件，绕过 `recipes.Service`；`custom_nodes.go:207,248,277` 直用 `customnodes.ZipBundle/ParseJSON` 包级函数（次要）。
3. **整域无 Application Service、API 直连 domain/infra**（主体）：`api.Deps` 握 20 个具体子系统字段（`internal/api/deps.go:61-86`：Gateway/Tasks/Storage/Templates/Approvals/Skills/MCP/Browser/Backup/Resource/Watchdog/Notify/Recorder/TwoFA/Sessions/Confirmer 等具体指针，仅 Runtime/Memory/Knowledge/Wiki/Toggles/Cron 为接口），加 `Server` 自有 `store/sched/llm`（`api.go:63-65`）。按字段引用计数（grep 非测试）：Tasks 30、Browser 24、Approvals 22、Memory 20、Skills 17、MCP 17、Storage 16、Sessions 15、TwoFA 14、Templates 12、Backup 12、Cron 11、Gateway 8……即任务/审批/技能/MCP/浏览器/知识/备份/设置/聊天等用例编排全在 handler 里。
4. **编排逻辑住在 API 的典型**：审批决定要串 engine+scheduler+task 三方（`internal/api/routes.go:940-1040`，含自建 `approvalDecideMu` 串行化 `api.go:86`）；任务删除要双取消审批（`tasks_delete.go:18-30`）；工作流提交在 handler 内做模板实例化+参数校验+转换+`sched.Submit`（`routes.go:543-584,694-719`）。这些正是 Application Service 应收的用例。
5. **模型直连兜底绕 Gateway**：`internal/api/chat.go:731-734` Gateway 为 nil 时 `s.llm.ChatConversation` 直连 provider；`internal/workflow/handlers/handlers.go:733-734` 同型。生产装配下 Gateway 非 nil，但“无例外经网关”（小本本第 2 条）在代码层留了后门，且 settings 读取遍地直摸 `provider.Client`（`api.go:857`、`chat.go:389,426`、`handlers.go:742`、`handlers_dify.go:260,544,1130`）。
6. **daemon 兼任装配/应用层**：`agent/daemon.OpenCore` 开 storage、建 task 服务、管 lease 与 collab 挂载（`internal/agent/daemon/core.go:29-31,87-110`），compose 再从 core 里掏 `Tasks/Store`（`compose.go:593-605`）。Agent Runtime 模块实际是第二组合根，与 ARCHITECTURE 表中其职责不符。
7. **cmd/agent 第三装配点**：见 §1.2。三个装配点（cmd、daemon、compose）+ API 自拼 Service，是当前依赖图扇出的总根源。

---

## 5. 对照规则表逐条判定（存量违规：能清 / 例外建议）

| # | 违规（边/路径，证据见上节） | 判定 | 处置建议 |
|---|---|---|---|
| V1 | `task/cron→api`（1 边） | 禁止 Domain→API | **能清**：`CronJob` 下沉 cron/app，api 留转换；小改 |
| V2 | API 裸 SQL 改 `tasks`（2 处）+ `storage.SQL()` 公开句柄 | 禁止 API 直操数据库 | **能清**：task 服务加更新方法，删 `SQL()`，架构测试禁 `.SQL()` 与 api 内 SQL 关键字 |
| V3 | API 直持 `*storage.DB`/`*state.Store` 并以行结构拼 DTO | API 直操数据库（经仓储）+ 摸内部结构 | **能清（分步）**：先收为 app 层只读查询接口（TasksQuery/ApprovalsQuery/WorkflowsQuery），DTO 转换下沉 |
| V4 | Domain→非叶 infra 20 边（state 10 包、storage 4、config 2、registrystore/backup/resource 等） | 禁止 Domain→Infrastructure（非叶部分） | **能清（大）**：`state` 的 Workflow/Node/Envelope 类型迁 `workflow` 域（或共享内核包），仓储实现留 infra 实现接口；config 改注入窄结构。过渡期登记例外清单逐条销账 |
| V5 | Domain→叶 infra 43 边 | 字面违规、ADR 设计内 | **例外（正式化）**：规则表改写为“叶包允许”，架构测试按叶包名单放行 |
| V6 | 跨模块 35 边中非 observability 的 21 边（handlers→各域、daemon→task/tools/model、policy→customnode、task→lease） | 模块间摸内部实现 | **部分能清**：handlers/daemon 改持接口（已有 DispatchTaskService、runtime.Runtime 等半成品）；daemon 装配职责移回 compose 后其 task/tools 边自然消失。`policy→customnode` 可改为 policy 定义窄接口 |
| V7 | 跨模块指向 observability 14 边 | 横切 | **例外**：方向统一且 obs 不回指；锁死“obs 不 import 业务”即可 |
| V8 | Application→Domain 13 边多为具体类型（canvas→`*scheduler.Scheduler`+`*state.Store` `internal/app/canvas/canvas.go:40-41`；capabilities→`*skill.Manager/*mcp.Manager` `capabilities.go:53-54`） | 方向允许、接口缺失 | **能清**：app 定义消费方接口，compose 注入；与 V3 同批 |
| V9 | Application→Repository Interface 不存在；app→`state` 具体仓储 2 边 | 规则无对应物 | **建层**：接口定义在 app/domain 消费方（学 lease.Backend），infra 实现；不要新建 `repository` 包堆接口 |
| V10 | Infrastructure→domain 6 边（registrystore 4 + state/storage→obs 2） | 允许（实现接口）但 registrystore 三职责 | **例外+拆分**：registrystore 按 skill/mcp/approval 拆回各自 infra 适配或至少拆文件包；obs 两条可例外 |
| V11 | Compose→各模块 37 边 | 允许 | **合规但不完整**：compose 应同时装配 app Service 并注入 api，消除 API 自拼（§4.1）与 cmd/daemon 双装配（§4.6-7） |
| V12 | Workflow→`agent/acp|daemon` 0 边；`workflow/workflow` 仅叶包 2 边 | 合规 | **保持**并入架构测试防回退；注意 `workflow/handlers` 不在此列（出边 19，是 V6 主体） |
| V13 | 审批双事实源（L6）、state.db 双 schema（L7）、storage 死表/死方法（§3.1） | 状态所有权违规（小本本 3） | **能清（需迁移）**：审批以 Engine 为唯一所有者、storage.approvals 降为投影或删除；schema 单一所有者；删死表前确认无存量数据依赖 |
| V14 | Gateway 兜底直连 provider（§4.5） | 模型统一网关（小本本 2） | **能清**：nil Gateway 改为明确报错/503，删直连分支；settings 读取收口 gateway/provider 接口 |

优先级建议：V1+V2（小、立刻）→ V11 装配收口（为其余铺路）→ V3/V8/V9 接口化 → V13 数据所有权 → V4 类型迁层（最大、最后）。V5/V7/V10 例外先写进规则与架构测试，避免“全红”导致测试被关掉。

---

## 6. 架构测试方案（go list 断言纳入 go test）

现状已有 3 个手写 boundary 测试（`internal/infrastructure/boundary_test.go`、`internal/knowledge/boundary_test.go`、`internal/observability/boundary_test.go`），均为字符串 grep 式、各自为政。建议新增一个集中式架构测试包，旧三处保留（或逐步迁入后删除，避免双维护）。

### 6.1 位置与实现方式

- 位置：`internal/architecture/architecture_test.go`，包名 `architecture_test`（与现有三处同型：目录下只有测试文件，不产生生产包）。例外清单同目录 `exceptions.go`（测试包内数据）或 `testdata/exceptions.txt`。
- 取图方式（二选一，推荐 A）：
  - **A. `go/parser` 静态解析**（零新依赖、快、无网络）：`parser.ParseFile(fset, path, nil, parser.ImportsOnly)` 遍历仓库根下全部 `.go`，按目录归包，区分生产/`_test.go`。优点：连 Windows 构建标签文件也一并检查（`go list` 在 Linux 上看不到 `proc_windows.go` 的 import——本仓此类文件目前只 import stdlib，但防回退需要全平台视角）。缺点：不解析别名到包路径的映射问题不存在（import 路径即字面量），足够。
  - **B. `os/exec` 跑 `go list -json ./...`**：与本报告口径完全一致，但测试内 exec 慢、依赖工具链在 PATH、CI 缓存问题；可作 CI 额外一步而非 go test 内。注意本机 go 在 `~/workspace/tools/go/bin/go` 且 cache 需放 `~/workspace/.tmp-recon/`——写进 CI 脚本时显式设 `GOCACHE` 等，勿假设系统 go。
- 断言失败信息必须含：规则名、违规边 `from -> to`、证据 `file:line`、处置提示（清边或登记例外）。只报包名会让修的人再查一遍。

### 6.2 规则编码（数据表驱动）

```go
type rule struct {
    Name string
    From string // 包路径前缀或精确包
    Deny []string // 禁止到达的前缀
    AllowOnly []string // 若非空，From 的 lever/* 出边只能落入这些前缀
}
var rules = []rule{
    {Name: "domain-no-api", From: "lever/internal/task", Deny: []string{"lever/internal/api"}},
    // …对每个 domain 模块生成：Deny api/compose/app + 非叶 infrastructure
    {Name: "api-only-app", From: "lever/internal/api",
      AllowOnly: []string{"lever/internal/app/", "lever/frontend", "lever/prompt",
        // 叶包例外（V5 正式化后）：
        "lever/internal/infrastructure/errcode", "lever/internal/infrastructure/zipguard"}},
    {Name: "workflow-no-dsh-internals", From: "lever/internal/workflow",
      Deny: []string{"lever/internal/agent/acp", "lever/internal/agent/daemon"}},
    {Name: "workflow-engine-leaf", From: "lever/internal/workflow/workflow",
      AllowOnly: []string{"lever/internal/infrastructure/errcode", "lever/internal/infrastructure/jsonstore"}},
    {Name: "infra-leaf-pure", From: "lever/internal/infrastructure/errcode", AllowOnly: nil /*零 lever 出边*/},
    // compose/cmd 不设限（装配根）；app: Deny api/compose/非叶 infra
}
```

配套非 import 断言（grep 型，沿用现有 boundary 测试手法）：
- `internal/api` 非测试文件禁止 SQL 关键字（`UPDATE .* SET|INSERT INTO|DELETE FROM|CREATE TABLE`）与 `.SQL()`；全仓禁止 `.SQL()` 定义外调用。
- 禁止 `database/sql` 出现在 infrastructure 与 knowledge/memory 之外。
- 具体类型黑名单（渐进）：`internal/api` 禁 `*storage.DB`、`*state.Store` 字段（V3 清完后启用，先以例外清单挂账）。

### 6.3 例外清单格式（棘轮，只许减少）

```go
type exception struct {
    From, To string // 精确包边，禁止通配
    Rule     string // 对应 rule.Name
    Reason   string // 一句话为何暂存
    Owner    string // 负责清的人/模块
    Expires  string // 日期或里程碑，如 "2027-01-31" / "v0.33 前"；到期未清测试变红
}
```

三条硬规矩：
1. **精确边**：例外只放行一条 `From->To`，新边不自动继承；同 From 新增同类边照样红。
2. **过期/失效即红**：边已消失但例外还在 → 测试失败（防清单腐烂）；`Expires` 过期 → 失败，逼重新评审而非默默续期。
3. **计数棘轮**：测试断言 `len(exceptions) <= baseline`，baseline 写在测试里、只许往下改；每清一条 V 项，同步删例外并降 baseline，PR diff 一目了然。

初始例外即本报告 V4/V6/V8 的存量边（约 20+21+若干条），V5/V7 不进例外清单、直接编码为规则内放行（叶包名单、obs 方向），否则清单会被 57 条“设计内”边淹没、失去信号。测试边单独一张 `testExceptions`（§1.9 六条），生产规则不适用于 `_test.go`，但 test 边新增同样要登记。

### 6.4 落地顺序

1. 先上测试 + 全量例外清单（当天全绿、锁住现状，防新增违规）；
2. 清 V1/V2 后删对应例外、降 baseline，并启用 SQL/`.SQL()` 断言；
3. 每完成一档 V 项重复上一步；`api-only-app` 的 AllowOnly 随 V3/V11 收紧；
4. CI 里加 B 方案 `go list` 全图快照 diff（边集变化必须在 PR 里显式出现），与 go test 内的 A 方案互补。

---

## 附：复现命令

```bash
mkdir -p ~/workspace/.tmp-recon/{gocache,gopath,gomodcache}
cd ~/workspace/Lever_reconstruction
GOCACHE=~/workspace/.tmp-recon/gocache GOPATH=~/workspace/.tmp-recon/gopath \
GOMODCACHE=~/workspace/.tmp-recon/gomodcache \
~/workspace/tools/go/bin/go list \
  -f '{{.ImportPath}}|{{join .Imports ","}}|{{join .TestImports ","}}|{{join .XTestImports ","}}' ./...
```
