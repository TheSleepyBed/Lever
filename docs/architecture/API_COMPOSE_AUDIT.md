# API / Compose 审计（第一阶段，只读）

审计对象：当前工作树（拆分已部分进行：internal/app 已有 canvas/capabilities/convert/customnodes/recipes；api 非测试 7958 行、compose 生产 952 行）。未改任何生产代码。行号为审计时行号。

<!-- 审计中间文件：internal/api 只读审计（脚本+grep 取证，未改任何源码）。行号为审计时工作树行号。 -->
<!-- 方法：find/wc -l 统计；python 正则提取 import lever/internal/*、导出符号、func 清单；grep 包外 lever/internal/api 引用、HandleFunc 注册、d./s.store/s.sched/s.llm 调用、os/exec/http.Client/SQL。 -->

## internal/api 审计

### 0. 总览与判读口径

- 规模：`internal/api` 共 36 个 Go 文件、11023 行；非测试 19 文件 / 7958 行，测试 17 文件 / 3065 行（`wc -l internal/api/*.go`）。
- 包外引用（`grep -rn 'lever/internal/api' .`，排除 `internal/api/` 自身）：仅 `cmd/agent/main.go:31`、`internal/compose/compose.go:24`、`internal/compose/compose_test.go:24`、`internal/task/cron/cron.go:22`，及两个 boundary_test 的禁止名单字符串（`internal/knowledge/boundary_test.go:60`、`internal/observability/boundary_test.go:38`）。下表「被谁调用」中「包内」= 未导出符号只能被同包 handler/注册表调用，无包外调用者；导出符号的真实包外调用者单列。
- 直接内部依赖列省略 `lever/internal/` 前缀（如 `app/recipes` = `lever/internal/app/recipes`）；`lever/frontend` 为非 internal 依赖，单注。
- 「业务规则」= 状态机/权限/配额/去重合并/安全门等决定结果的逻辑，不含纯解码/DTO/错误码映射；「HTTP/存储/进程/运行时」分别指 net/http 处理、文件/DB 读写实现、子进程/外部进程控制、goroutine/全局状态/SSE/定时等运行时实现。`grep -rn 'exec\.Command|os/exec|http\.Client|http\.Get|http\.Post' internal/api/` 无命中：api 不直接起子进程、不直接发外网 HTTP；进程与外部服务一律经 `Deps` 注入对象/函数钩子（dsh、浏览器、模型、搜索）间接触达。
- 总判读：api 是「HTTP 适配层 + 一批未迁移的用例编排」混合体。已迁移四域（canvas/recipes/customnodes/capabilities-import）基本只剩解码/错误映射/服务装配；其余域（tasks/workflows/templates/approvals、capabilities 注册与决策、browser、memory、knowledge/wiki、chat、settings、backup/cron/2FA/sessions、agent-ui、auth/agent-token、permissions）没有对应 `internal/app/*` 服务，handler 直接编排 domain/infrastructure 对象，业务规则散落在 handler 与 DTO 里。`deps.go` 的 `Deps` 是事实上的服务定位器：20 个具体类型字段 + 12 个函数钩子，全部可选、nil 时 handler 自行回 503。

### 1. 非测试文件逐文件记录（19）

| 路径 | 行数 | 主要职责 | 导出符号 | 直接内部依赖 | 被谁调用 | DB 表 / 状态 / 外部服务 | 业务规则（例） | HTTP/存储/进程/运行时 |
|---|---:|---|---|---|---|---|---|---|
| `internal/api/agent_token.go` | 259 | scoped agent token 生成/落盘/轮换、请求识别、fail-closed 路由白名单 | 无 | `infrastructure/atomicfile`、`infrastructure/errcode` | 包内：`api.go:103` New 时 ensure、`:129-130` 注册 get/rotate、requireAuth 查白名单 | 文件 `dataDir/agent-token`（0600）；`Server.agentToken`+`agentTokenMu` 内存态；无 DB/外部服务 | 是：白名单决定 agent 可达面，如 tasks 只读 `agent_token.go:190-193`、approvals 只读 `:194-196`、agent-ui report 禁止 `:239` | HTTP 有（2 handler+header 解析）；存储有（`os.ReadFile:45`、`atomicfile.WriteFile:68`）；进程无；运行时：mutex 保护的内存 token |
| `internal/api/agent_ui.go` | 643 | agent 图形界面操控：manifest/state/commands/report、SSE 下发 UI 命令、load/run/cancel 服务端动作 | 无 | `app/convert`、`app/recipes`、`infrastructure/errcode`、`observability/obs`、`workflow/workflow` | 包内：`routes.go` registerIntegratedRoutes 调 registerAgentUIRoutes；`canvas_api.go:30` pushCanvasToUI 调 dispatch | 全局内存态 `agentUICommands/agentUIClients/agentUIDesired`（`:82-88`）；经 `s.store` 读 workflows 表；经 recipes 库文件；外部：浏览器页面桥接、scheduler | 是：load 不执行、run 走校验的编排在 handler，如 run_current 占位符拦截 `:437`、BuildWorkflow 后 Submit `:442-447`；no_client 意图记录 `:238-239` | HTTP 有（6 路由注册 `:106-113`，含 2 条 recipe-zip 路由借住于此）；存储间接（store/recipes）；进程无（经 sched）；运行时：全局 map/slice+`sync.Mutex:83`、bus Publish `:256`、等待 ack 轮询 |
| `internal/api/api.go` | 1049 | Server 构造、顶层路由、Host/Origin 中间件、session 鉴权、setup/login/logout/me、workflows 读、metrics/diagnostics、workflow DTO | `Server:61`、`New:92`、`(s *Server).Handler:109` | `app/convert`、`infrastructure/config`、`infrastructure/errcode`、`infrastructure/state`、`model/provider`、`observability/obs`、`task/scheduler`；另 `lever/frontend`（embed UI） | 包外：`internal/compose/compose.go:109,529`（New+WithDeps）；其余包内 | state DB 表 workflows/node_runs/events（经 `s.store:632,641,658,663-664`）；内存 sessions/attempts map；文件 `dataDir/agent.log` 尾读 `:841`；外部：模型 settings 只读 `:857` | 是：Host/Origin 白名单 `:188,202`、session TTL 12h/上限 32 `:44-45,310`、登录限流指数退避 `:526,557-562`、setup 一次性码校验 `:401-437` | HTTP 有（24 处 HandleFunc `:111-135`、middleware、CSP 头）；存储有（store 直读、diagnostics zip 打包 `:734` 起、readTail `:866`）；进程无；运行时：3 把 mutex、内存 session/限流态、runtime 指标采集 |
| `internal/api/auth.go` | 204 | 密码哈希（argon2id）、auth.json/setup-code 文件、session token 生成、吊销全部 session 文件 | `HasPassword:109`、`SetPassword:128`、`RevokeAllSessionsFile:201` | `infrastructure/jsonstore`、`policy/auth` | 包外：`cmd/agent/main.go:265,334,337` 三函数；包内：api.go setup/login/New | 文件 `dataDir/auth.json`、`setup-code.txt`（0600）；经 `auth.NewSessions` 触 session 存储 `:202`；无 SQL 表直访 | 是：最小密码长度与哈希参数 `:128-129` 起、setup-code 一次性语义 `:154-170` | HTTP 无（纯函数，被 handler/CLI 共用）；存储有（`jsonstore.Read:116/Write:142`、`os.MkdirAll/Remove/OpenFile:135,146,170`）；进程无；运行时无（无状态函数） |
| `internal/api/canvas_api.go` | 265 | Canvas HTTP 适配：12 路由注册、解码、错误码→status 映射、push 到 UI | 无 | `app/canvas`、`infrastructure/errcode` | 包内：routes.go 注册表调 registerCanvasRoutes；agent token 白名单放行 | 无直访；经 app/canvas 服务落 canvas 草稿文件、读 state workflows（WorkflowRun）；外部：scheduler（经服务 Sched 字段） | 基本无：仅错误分类映射 `canvas_api.go:38-55` 与 problems 响应组装 `:106-113`；规则在 app/canvas | HTTP 有（注册 `:57-70`）；存储无直访（服务装配注入 DataDir/Store/Sched `:18-26`）；进程无；运行时：Push 回调 `pushCanvasToUI:30-35` 转 agent-ui 命令 |
| `internal/api/capabilities_import.go` | 92 | Capability import/preview 两 handler、32MB 体上限、错误映射、sync 转发 | 无 | `app/capabilities`、`infrastructure/errcode` | 包内：`routes.go:81-82` 注册 preview/import；`routes2.go` 多处调 syncCapabilities | 无直访；经 app/capabilities 写 skill/mcp 注册表与托管目录；外部：dsh 同步钩子（Deps.SyncCapabilities） | 基本无：仅 extract 类错误→500 的映射 `:76-84`；解析/注册/pending 规则在 app/capabilities | HTTP 有（MaxBytesReader+读截止 `:41-45`）；存储无；进程无；运行时无。注意服务装配把 `s.snapshotBeforeChange`（routes2.go 的备份快照）注入 `:30` |
| `internal/api/chat.go` | 735 | 对话中心：task/discuss 双模式、SSE 流式、智能搜索注入、附件上传/下载/校验、历史裁剪与上下文减半重试 | 无 | `infrastructure/errcode`、`model/provider` | 包内：`routes.go:38-41` 注册 chat/meta/upload/files；chatCreateTask 复用 routes.go createTask | 文件 `dataDir/chat-uploads/`（`:98,501,514`）；外部：模型（provider 直调或 Gateway 租约 `:730-734`）、ChatSearch 钩子 `:258`；无 DB 表 | 是（重）：模式/thinking 判定 `:83-94`、错误轮过滤+历史裁剪 `:230,684,713`、上下文过长减半重试≤2 `:367`、附件真实性校验 `:601`、类型判定 `:457`、200MB 上限 `:36` | HTTP 有（SSE `:154-186`、multipart 上传、文件下载）；存储有（上传落盘/Stat/ReadFile `:501-646`）；进程无；运行时：heartbeat goroutine `:186`、emit mutex、Gateway Acquire 租约 `:329` |
| `internal/api/custom_nodes.go` | 303 | Custom Node HTTP 适配：CRUD/instantiate/approve/export/import、actor 判定、导入形状分发与计数 | 无 | `app/customnodes`、`infrastructure/errcode`、`infrastructure/zipguard`、`workflow/customnode` | 包内：`routes.go:59-67` 注册 9 路由；复用 recipes.go readRecipeZipRequest | 无直访；经 app/customnodes 落 custom-nodes 库文件；无 DB/外部服务 | 少量残留：actor=agent/user 决定 pending 与否 `:45-50`、清 ApprovedHash 防自批 `:80`、导入形状分发（multipart/raw zip/base64/JSON）`:225-287`、单次≤100 `:282`、imported/pending 计数 `:289-301` | HTTP 有（MaxBytesReader、zip 下载头 `:206-213`）；存储无直访（仅 zipguard 上限常量）；进程无；运行时无 |
| `internal/api/deps.go` | 124 | Deps 服务定位器：20 具体字段+12 函数钩子、CronJob/CronManager 定义、CapabilityToggles 别名、WithDeps/dep() | `CapabilityToggles:36`（别名）、`CronJob:39`、`CronManager:53`（接口）、`Deps:61`、`(s *Server).WithDeps:114` | `agent/runtime`、`app/capabilities`、`infrastructure/backup`、`infrastructure/resource`、`infrastructure/storage`、`knowledge/memory`、`knowledge/retrieval`、`knowledge/wiki`、`model/gateway`、`observability/notify`、`observability/obs`、`observability/watchdog`、`policy/approval`、`policy/auth`、`task/task`、`tools/browser`、`tools/mcp`、`tools/skill`、`workflow/workflow` | 包外：`compose.go:529` 构造 Deps；`internal/task/cron/cron.go:44,52,62,74,98,175` 以 `api.CronJob` 为其存储类型（反向依赖）；包内全部 handler 经 dep() | 本身不访 DB；字段含 `*storage.DB:65`（把 DB 句柄直接暴露给 handler 层）；钩子指向 dsh/env/search/cap-sync 外部系统 | 无规则，但定义了耦合形状：全字段可选、nil→503 由各 handler 自判（文件头注释 `:3-6`） | HTTP 无；存储无（仅类型）；进程无（钩子类型）；运行时无 |
| `internal/api/env_routes.go` | 140 | 环境向导与 dsh 监督 7 handler：env/fix、dsh status/auto-start/install/decline/path | 无 | `infrastructure/errcode` | 包内：`routes.go:122-128` 注册 | 无 DB/文件；外部：Deps 函数钩子背后的 dsh 进程监督与环境修复（compose 注入） | 少量：install 需 confirm 门 `:87-97`、nil 钩子→503 判定 | HTTP 有；存储无；进程间接（DSHInstall 后台启动钩子 `:97`，api 不持有进程）；运行时无 |
| `internal/api/knowledge_routes.go` | 347 | Knowledge（BM25 索引）与 Wiki CRUD、候选 propose/confirm/reject | 无 | `infrastructure/errcode`、`knowledge/retrieval`、`knowledge/wiki` | 包内：`routes.go:108-118` 注册 11 路由 | 经 Deps.Knowledge/Wiki 服务访索引与 wiki 存储（不在 api 内）；无 SQL 直访 | 少量：tags 规范化 `normTags:67` 并在 4 处写入路径应用 `:164,247,277,315`、top_k 解析 `:198`、体上限 | HTTP 有（MaxBytesReader `:53-61`）；存储无直访；进程无；运行时无 |
| `internal/api/observability.go` | 143 | /api/observability 聚合：Recorder 查询、gateway 用量 DTO、approval 审计条目合并 | 无 | `model/gateway`、`observability/obs`、`policy/approval` | 包内：`api.go:134` 注册 | storage 表 approvals（经 `d.Storage.ListApprovals:125`）；内存 metrics/bus/Recorder；外部：gateway stats | 少量：五种 approval 状态枚举合并去重 `:116-125`、pending 计数取 mergedApprovals `:64` | HTTP 有（单 handler）；存储间接读 approvals；进程无；运行时：读 bus dropped/metrics snapshot |
| `internal/api/permissions.go` | 26 | 权限模式 GET/PUT | 无 | `infrastructure/errcode`、`policy/policy` | 包内：`routes.go:72-73` 注册 | 文件：policy 权限文件（经 `policy.LoadPermissions/SavePermissions(s.dataDir):12,20`）；无 DB | 无（校验在 policy 包）；但 handler 直调 policy 文件函数、无 app 服务 | HTTP 有；存储间接（policy 文件读写）；进程/运行时无 |
| `internal/api/recipes.go` | 396 | Recipes HTTP 适配：CRUD/duplicate/export-zip、zip 三形状请求归一化、错误映射 | 无 | `app/customnodes`、`app/recipes`、`infrastructure/errcode`、`infrastructure/zipguard` | 包内：`routes.go:46,50-57` 注册 import/CRUD/export；`agent_ui.go:108-109` 注册 zip preview/save；custom_nodes.go 复用 readRecipeZipRequest | 无直访；经 app/recipes 落 recipes.json 库、经 app/customnodes 注册捆绑节点；无 DB | 少量残留：text 优先于 recipe 对象 `:55-60`、rename 缺名自造错误 `:166-174` 附近、zip 形状归一化与 20MB 上限 `:257-328`、select 解析 `:330`、saved=0 时 200+hint 而非 201 `:373-396` | HTTP 有（multipart/raw/base64 三入口、读截止 `:258-266`、zip 下载头）；存储无直访；进程无；运行时无 |
| `internal/api/routes.go` | 1153 | 集成路由注册表（106 处 HandleFunc）+ tasks/workflows/templates/approvals handler 与 DTO、审批决策编排 | 无 | `app/convert`、`infrastructure/errcode`、`infrastructure/state`、`infrastructure/storage`、`policy/approval`、`policy/policy`、`task/task`、`workflow/workflow` | 包内：`api.go:136` registerIntegratedRoutes；chat.go 复用 createTask；tasks_dto.go 供 DTO | state 表 workflows/node_runs/events（`s.store:265,270,354-357,471`）；storage 表 tasks（裸 SQL 更新 `:449,452`）、events（`:394`）、approvals（`:881,916,1004`）；外部：scheduler 提交/取消/批准 | 是（最重）：审批三源合并 mergedApprovals `:797`、decideApproval 跨 engine/scheduler/task/storage 四路分发 `:952-1040`、always-allow 白名单落盘 `:1042` 起（路径相对 workspace 判定 `:1078-1081`、Load/SavePermissions `:1088,1097`）、patch task 仅 queued 可改 `:437`、retry 复制旧任务 `:489-512`、workflow 构建/占位符拦截 `:513-586` | HTTP 有（注册表+handler）；存储有（裸 SQL、store/storage 直读）；进程间接（sched Submit/Cancel/Approve `:576,593,965,1025`）；运行时：approvalDecideMu 串行化（api.go 字段） |
| `internal/api/routes2.go` | 1165 | capabilities 列表/注册/安装/决策、browser、memory、system、SSE events、backup、cron、2FA/sessions/confirm handler 大杂烩 | 无 | `app/convert`、`infrastructure/backup`、`infrastructure/errcode`、`knowledge/memory`、`policy/policy`、`tools/browser`、`tools/mcp`、`tools/skill` | 包内：routes.go 注册表引用其全部 handler；capabilities_import.go 注入 snapshotBeforeChange | 经 Deps 访 skill/mcp 注册表、memory 文件、backup 快照、cron 注册表、2FA/session 存储；无 SQL 直访 | 是（重）：capability 决策分发 approve/reject/toggle/delete+快照时机 `:244-352`、install 命名/注册分流 `:187-243`、agent 不得自带 approved 浏览器动作 `:486-490`、backup restore confirm 门 `:921-932`、memory 偏好追加 preferences.md `:617`、cron job 构造 `:957-976` | HTTP 有（SSE events `:790-831`、截图 PNG）；存储间接；进程间接（browser ExecuteTool/Stop、backup Restore、2FA）；运行时：snapshotBeforeChange 起 goroutine `:352`、bus Subscribe、心跳 ticker |
| `internal/api/settings.go` | 423 | 模型/浏览器设置 GET/PUT/test、dsh 配置导入预览与导入、key 脱敏与 origin 变更清 key | 无 | `infrastructure/env`、`infrastructure/errcode`、`model/provider`、`tools/browser` | 包内：`api.go:122-128`、`routes.go:129-130` 注册 | 文件 model-settings.json/browser-settings.json（经 `provider.SaveSettings:137,210,402`、`browser.SaveSettings:304`）；外部：模型端点连通性测试、dsh profile 导入（Runtime.ImportProfile `:330`）、OnModelSettingsChanged 钩子同步 dsh `:144-145` | 是：origin 变更清 API key `clearKeyOnOriginChange:48`（三处应用 `:129,204,394`）、先落盘后热换 `:135-142`、env 名校验 `:62`、导入时 key 来源裁决 `:383-406` | HTTP 有；存储间接（settings 文件）；进程间接（热换 llm.Update、dsh 同步钩子）；运行时无 |
| `internal/api/tasks_delete.go` | 82 | 任务/工作流删除：先取消关联审批、终态门、ForgetWorkflow | 无 | `infrastructure/errcode`、`infrastructure/state` | 包内：`routes.go:34-35` 注册 DELETE 与 POST delete | storage 表 approvals（List+Decide `:18,21`）；state 表 workflows（Get/Delete `:55,68`，连带 node_runs/events 由 store 删） | 是：删除前双路取消审批（storage+engine）`:15-38`、工作流非终态拒绝删 `:55-64`、task 与 workflow 同 id 空间分流 `:40-82` | HTTP 有；存储有（直访 storage/state）；进程间接（sched.ForgetWorkflow `:63`）；运行时无 |
| `internal/api/tasks_dto.go` | 409 | 任务中心 DTO：进度推导、workflow→task 状态映射、token/时长解析、排序 | 无 | `infrastructure/errcode`、`infrastructure/state`、`infrastructure/storage`、`task/task` | 包内：routes.go taskDTO/enrich 调用；tasks_dto_test.go 直测 | 无访存（纯变换，输入 storage.Task/state.Workflow）；无外部服务 | 是（呈现层规则）：状态→进度百分比 `taskProgress:116-141`、workflow 状态映射 `:205-224`、终态/错误节点挑选 `:226-330` 附近、token 多键解析 `:27-78` | HTTP 无；存储无；进程无；运行时无（纯函数） |

### 2. 测试文件逐文件记录（17，单列）

共同点：全部 `package api` 白盒测试，经 httptest 打 Handler 或直调未导出函数；包外无调用者（go test 入口）；不含生产业务规则，但断言即规则规格，下表「规则」列指被断言的规则。导出符号仅 Test 函数（及个别 fake 的导出方法）。

| 路径 | 行数 | 主要职责 | 导出符号（Test） | 直接内部依赖 | DB/状态/外部 | 断言的规则（例） | HTTP/存储/进程/运行时 |
|---|---:|---|---|---|---|---|---|
| `internal/api/agent_token_test.go` | 262 | agent token 作用域、canvas rev 冲突、chat 文件 XSS、审批过期与 always-allow 绑定 | TestAgentTokenScope、TestCanvasPutRevConflict、TestChatFileAttachmentXSSGuard、TestDecideApprovalExpiredAndAlwaysAllowBinding | `infrastructure/config`、`observability/obs`、`policy/approval`、`policy/policy` | 临时 dataDir 文件；内存 approval engine | 白名单 fail-closed、过期审批不可决、always-allow 绑定路径 | HTTP httptest；存储临时目录；无进程 |
| `internal/api/agent_ui_test.go` | 133 | agent-ui manifest/state/命令 ack/快照、load recipe 与 run 守卫 | TestAgentUIManifestStateAndValidation、TestAgentUICommandAckAndSnapshot、TestAgentUILoadRecipeAndRunGuards | 无 | 全局 agentUI 态（resetAgentUI 清理） | 无 eval 动作、load 不执行、run 守卫 | HTTP httptest；运行时全局态重置 |
| `internal/api/api_test.go` | 257 | 测试脚手架（newTestServer/doReq/setupAndLogin）+ setup/login/Host-Origin/metrics 鉴权 | TestSetupRequiredBeforePasswordSet、TestSetupThenLogin、TestBadHostAndOriginRejected、TestMetricsRequiresAuth（另 stubLogger 三导出方法） | `infrastructure/config`、`observability/obs` | 临时 dataDir、auth 文件 | 未设密码先 setup、坏 Host/Origin 拒绝 | HTTP httptest；存储临时目录 |
| `internal/api/browser_settings_test.go` | 86 | 浏览器设置与 recipe import 端点冒烟 | TestBrowserSettingsAndRecipeImportEndpoints | `infrastructure/config`、`observability/obs`、`tools/browser` | browser settings 文件 | 设置往返、import 预览形状 | HTTP httptest |
| `internal/api/canvas_api_test.go` | 70 | Canvas API 全流程 | TestCanvasAPIFlow | 无 | canvas 草稿文件（临时目录） | 节点/边/params/problems 往返 | HTTP httptest |
| `internal/api/capabilities_import_test.go` | 126 | capability import 全流程与审批卡、fakeToggles | TestCapabilityImportFlowAndApprovalCard（fake 六导出方法） | `infrastructure/config`、`observability/obs`、`policy/approval`、`tools/mcp`、`tools/skill` | skill/mcp 注册表（临时）、toggles fake | 导入为 pending、批准后才可启用 | HTTP httptest；存储临时目录 |
| `internal/api/chat_test.go` | 451 | chat discuss/thinking/搜索/上传/历史图片不重发/错误轮过滤/上下文减半/SSE 状态 | 8 个 Test（Discuss×6、Upload、Meta） | `infrastructure/config`、`model/provider`、`observability/obs` | chat-uploads 临时文件、mock 模型 | thinking off 不思考、历史图片不重发、过长减半 | HTTP httptest+SSE；存储临时上传 |
| `internal/api/custom_nodes_import_test.go` | 154 | 自定义节点导入 pending、zip 批量、recipe 捆绑节点注册 | TestCustomImportOwnerFileStillPendingReview、TestCustomImportZipBatch、TestRecipeBundlesCustomNodes、TestSaveRecipeRegistersBundledCustomNodesPending | `app/recipes`、`workflow/customnode` | custom-nodes/recipes 库文件 | owner 文件导入仍 pending、捆绑节点 pending | HTTP httptest；存储临时目录 |
| `internal/api/custom_nodes_package_test.go` | 113 | package 节点嵌套导入、recipe 提取 package/loop 节点 | TestImportPackageRegistersNestedPendingReview、TestRecipeExtractsPackageAndLoopCustomNodes | `app/recipes`、`workflow/customnode` | 同上 | 嵌套定义仍 pending review | HTTP httptest |
| `internal/api/custom_nodes_test.go` | 172 | 自定义节点 CRUD/instantiate 与校验错误 | TestCustomNodeCRUDAndInstantiate、TestCustomNodeValidationErrors | `app/convert` | custom-nodes 库文件 | pending 不可 instantiate、校验错误码 | HTTP httptest |
| `internal/api/observability_test.go` | 142 | observability 聚合与重启后存续、fake 模型 client | TestObservabilityEndpointAggregates、TestObservabilityEndpointSurvivesRestart（fake 五导出方法） | `infrastructure/config`、`model/gateway`、`model/provider`、`observability/obs`、`policy/approval` | Recorder/approvals 存储 | 聚合口径、重启不丢 | HTTP httptest |
| `internal/api/p2_security_test.go` | 67 | origin 变更清 key、自定义节点审批门 | TestClearKeyOnOriginChange、TestCustomNodeApprovalGate | `model/provider`、`workflow/customnode` | 无（纯函数+handler） | 换 origin 不带旧 key、未批节点不可用 | HTTP httptest |
| `internal/api/recipe_zip_test.go` | 154 | recipe zip preview/批量 save、multipart/raw/鉴权 | TestRecipeZipPreviewAndBatchSave、TestRecipeZipMultipartAndRawAndAuth | `app/recipes` | recipes 库文件、构造 zip 字节 | select 批量存、未鉴权拒绝 | HTTP httptest multipart |
| `internal/api/recipes_test.go` | 445 | recipes CRUD/rename/duplicate 命名/密钥不落盘/持久化重读/损坏文件不清空/校验上限/并发创建 | 7 个 Test | `app/recipes`、`infrastructure/config`、`observability/obs` | recipes.json 临时文件 | 密钥永不存储、损坏库不被清空、并发不丢 | HTTP httptest；存储临时文件；并发 goroutine |
| `internal/api/settings_test.go` | 196 | 模型设置鉴权/保存脱敏持久化热换/连通性测试、mock 模型 | TestModelSettingsRequiresAuth、TestModelSettingsSaveMaskPersistHotSwap、TestModelSettingsTestConnection | `infrastructure/config`、`model/provider`、`observability/obs` | model-settings.json | key 脱敏回显、保存即热换 | HTTP httptest |
| `internal/api/tasks_dto_test.go` | 200 | 任务中心 DTO 字段、workflow DTO 进度/错误/token、exposed 默认、列表含 workflows | TestTaskDTOCenterFields、TestWorkflowTaskDTOProgressErrorTokens、TestExposedMissingDefaultsTrueExplicitFalseKept、TestListTasksIncludesWorkflows | `app/convert`、`app/recipes`、`infrastructure/state`、`infrastructure/storage`、`model/lease`、`task/task` | 构造 storage/state 对象 | 进度/token 推导、exposed 缺省 true | 直调 DTO+httptest |
| `internal/api/workflow_dto_test.go` | 37 | workflow DTO 节点 timing | TestWorkflowDTOCarriesNodeTiming | `infrastructure/state` | 构造 state 对象 | started/finished/duration_ms 透传 | 纯函数直测 |

注：测试与生产同包，`api_test.go` 的 newTestServer/setupAndLogin 被其余多数测试复用；`agent_ui_test.go:resetAgentUI` 直接摸全局态，说明 agent-ui 全局状态无隔离注入点。

### 3. 重点四域：已迁移什么、残留什么在 api

`internal/app` 现有 `canvas`（canvas.go 342 + service.go 443）、`capabilities`（513+zip.go 303）、`convert`（497）、`customnodes`（330）、`recipes`（recipe.go 505+recipes.go 371+service.go 416+recipe_zip.go 278），合计非测试约 4000 行。api 侧对应 handler 文件均已自述「decoding + response writing only」（recipes.go:3-6、capabilities_import.go:3-5、custom_nodes.go:5 附近），取证基本属实，残留如下：

| 域 | 已迁移到 app（证据） | 残留在 api | 残留性质 |
|---|---|---|---|
| Recipes / Recipe ZIP | 校验/脱敏/预览 `app/recipes/recipe.go:122 Validate`；库 Load/Save/Find/命名 `recipes.go:98-255`；用例 PreviewImport/List/Create/Get/Rename/Update/Delete/Duplicate/ExportZip/ZipPreview/ImportZipSave `service.go:24-315`；zip 扫描 `recipe_zip.go:75 ScanZip`；捆绑 custom node 注册 `recipes.go:354` | `recipes.go` 396 行：服务装配 `:31-37`、解码与 text 优先 `:40-76`、错误映射 `:78-98`、9 个薄 handler、zip 三形状归一化 `readRecipeZipRequest:257-328`+`parseSelectField:330`、saved=0 的 200/hint 分支 `:373-396`；路由注册借住 `agent_ui.go:108-109`（zip 两条）与 `routes.go:46,50-57`；agent-ui 绕过 Service 直用 `recipes.Lock/Load/Find`（见 §5） | 适配层残留合理；但 readRecipeZipRequest 被 custom_nodes.go 跨域复用（`custom_nodes.go:225` 起三处调用），是事实上的共享上传归一化器，命名仍绑 recipes |
| Canvas API | 草稿/问题检测/View `app/canvas/canvas.go:37-405`、用例 Get/Put/AddNode/PatchNode/DeleteNode/AddEdge/DeleteEdge/SetParams/Run/WorkflowRun `service.go:26-436`、NodeTypes `service.go:405` | `canvas_api.go` 265 行：装配（注入 DataDir/Workspace/Sched/Store/Metrics/Push）`:18-26`、pushCanvasToUI 转 agent-ui 命令 `:30-35`、错误映射 `:38-55`、12 路由注册+薄 handler；`handleWorkflowNodes:236` 额外拼 pendingApprovals 进响应 `:263` | 适配层残留合理；Push 回调使 app/canvas 反向依赖 api 的 agent-ui 全局态（经函数值注入，无 import 环） |
| Custom Node | 用例 List/Create/Get/Update/Delete/Approve/Instantiate/Export/ImportDefinitions/ImportZip `app/customnodes/customnodes.go:41-262`、ZipBundle `:145`、ParseJSON `:241` | `custom_nodes.go` 303 行：actor 判定 `:45-50`、解码+清 ApprovedHash `:52-84`、错误映射 `:86-100`、导入形状分发与计数 `:225-303`（含≤100 上限 `:282`、PK 魔数判定、base64 信封复用 recipes 归一化器）、export zip 响应头 | 形状分发是四域中残留最厚者：同一导入用例的三种入口编排在 handler，app 只收已归一的 defs/zip bytes |
| Capability Import | 解析 ParseImport `app/capabilities/capabilities.go:230`、Preview/Import/SyncCapabilities `:76-162`、zip 解包与托管目录 `zip.go:47-303`、Toggles 接口定义 `:37`（api 侧仅别名 `deps.go:36`） | `capabilities_import.go` 92 行：装配（Skills/MCP/Toggles/SyncHook/Snapshot 注入）`:22-32`、32MB 解码 `:41-49`、两 handler+错误映射；**但** capabilities 的其余面未迁移：列表/注册 skill/注册 MCP/install/approve-reject-toggle-delete 全在 `routes2.go:57-352` 直调 skill/mcp Manager 与 Toggles | import 已迁移、注册与决策未迁移，同一域两套风格并存；snapshotBeforeChange（备份）由 api 注入 app 服务，变更前快照时机一半在 routes2.go 手工调用（`:152,180,205,284,335`）一半经注入 |

`app/convert`（NormalizeNode/BuildWorkflow/StateToWorkflow/WorkflowToState/NewID/Slugify 等 `convert.go:79-493`）是被 api 多处直用的共享转换库而非用例服务：`api.go:698-709`、`routes.go:552-718,1119-1129`、`agent_ui.go:233,366,437-442`、`routes2.go:200,968`。它使 handler 能自行拼装 workflow 再交 scheduler，是 §5 多条绕行路径的工具。

### 4. api → compose 调用

- **api 不 import compose**：`grep -rn compose internal/api/` 仅注释提及（deps.go:33,35,52,90,92；capabilities_import.go:35）。方向是 compose → api：`internal/compose/compose.go:529` `api.New(...).WithDeps(&api.Deps{...})` 一次性注入全部子系统与钩子（Gateway/Runtime/Tasks/Storage/Templates/Approvals/Skills/MCP/Toggles/Browser/Memory/Knowledge/Wiki/Backup/Resource/Watchdog/Notify/Cron/Recorder/TwoFA/Sessions/Confirmer 及 CoreStatus/OnModelSettingsChanged/Env*/DSH*/SearchStatus/ChatSearch/SyncCapabilities 函数钩子）。
- api 对 compose 的反向触达全经函数钩子字段，典型：settings 保存后 `s.dep().OnModelSettingsChanged(...)`（settings.go:144-145,215-216,407-408）、env/dsh 七钩子（env_routes.go:20,36,50-52,70,97,107,131）、chat 搜索 `d.ChatSearch`（chat.go:258）、capability 同步 `SyncCapabilities`（capabilities_import.go:24-38 装配进 app 服务）。
- 例外耦合：`internal/task/cron` 反向 import api 只为 `api.CronJob` 类型（cron.go:22,44），即 cron 的持久化 DTO 定义在 api 层（deps.go:39-50），形成 task→api 的层间倒置；`cmd/agent/main.go:265,334,337` 直用 api 的密码文件函数，auth 用例与 HTTP 层同包。

### 5. api 直访 DB/存储 与 绕过 Application Service 直调 domain

#### 5.1 直访 DB / 存储（file:line 证据）

| 路径 | 证据 | 说明 |
|---|---|---|
| 裸 SQL 写 tasks 表 | `routes.go:449` `d.Storage.SQL().Exec("UPDATE tasks SET title=? WHERE id=?",...)`；`routes.go:452` 同式更新 context | 全 api 唯一裸 SQL；`Deps.Storage *storage.DB`（deps.go:65）+ `storage.DB.SQL()` 把 *sql.DB 暴露到 handler，patch 任务绕过 task.Service 的写路径 |
| storage 读/写 approvals、events | `routes.go:394` ListEvents；`routes.go:881,916,1004` ListApprovals；`observability.go:125` ListApprovals；`tasks_delete.go:18,21` ListApprovals+DecideApproval | approvals 有三套来源（approval.Engine、storage 表、scheduler PendingApprovals），合并逻辑在 api（routes.go:797 mergedApprovals、api.go:617 pendingApprovals） |
| state store 直读/删 workflows | `api.go:632,641,658,663-664,786`；`routes.go:265,270,354-357,471`；`agent_ui.go:179,337,411`；`tasks_delete.go:55,68` DeleteWorkflow | 表 workflows/node_runs/events（state/store.go:58,66,81）；handler 自行组 DTO，canvas 的 WorkflowRun 已有 app 服务但 api.go/routes.go/agent_ui.go 仍直读 |
| 文件直读/写 | `agent_token.go:45,64-68` agent-token；`auth.go:116,135-170,183` auth.json/setup-code；`chat.go:501,514,522,549,610,646` chat-uploads；`api.go:841,867` agent.log 尾读 | auth/agent-token/chat 附件三域的存储实现就在 api 包内，无 app/infrastructure 服务承接（仅借 atomicfile/jsonstore 原语） |
| 经 domain 文件函数落盘 | `permissions.go:12,20,25` policy.Load/SavePermissions；`routes.go:1088,1097` 同；`settings.go:137,210,402` provider.SaveSettings、`:304` browser.SaveSettings | 权限/设置文件路径与格式由 domain 包持有，但调用时机与编排（先落盘后热换、origin 清 key）在 api |
| 经 app 服务落盘（正常路径） | recipes/customnodes/canvas/capabilities 四域 handler 只传 dataDir 装配服务，如 `recipes.go:31-37`、`canvas_api.go:18-26` | 对照组：这四域 api 不碰文件格式 |

#### 5.2 绕过 Application Service 直调 domain（无 app 服务承接的域）

以下域在 `internal/app` 无对应服务，handler 即用例层（Deps 字段为具体 domain 类型，deps.go:61-85）：

- **Tasks**：`routes.go:243` Tasks.List、`:321,500` Tasks.Submit、`:349` Tasks.Result、`:432,458,495` Tasks.Get、`:468` Tasks.Cancel、`:1010,1017` Tasks.Approve；`tasks_delete.go:44-45` Tasks.Get/Delete；chat 任务模式复用同一 createTask（chat.go:115 起）。
- **Workflows/Templates/Scheduler**：`routes.go:547,667,679,698` Templates.Get/List、`:552,710` tpl.Instantiate、`:570,638-640,719,576` convert.BuildWorkflow/WorkflowToState 后 `s.sched.Submit`、`:593,472` sched.CancelWorkflow、`:615` workflow.DraftFromText；`agent_ui.go:355` Templates.Get、`:442-447` BuildWorkflow+Submit、`:466` CancelWorkflow。workflow 拼装（模板实例化/占位符/convert）在 handler 完成，scheduler 只收成品。
- **Approvals**：`routes.go:853,871,905,961,974,998,1030-1034,1064` Approvals.Get/Pending/History/Decide/Create 与 `s.sched.Approve:965,1025`、Tasks.Approve 三路汇合于 decideApproval（`:952`）；`observability.go:116,119`、`tasks_delete.go:27-30` Approvals.Pending/Cancel。审批决策的跨子系统一致性（engine+scheduler+task+storage+白名单落盘）全在 api。
- **Capabilities 注册/决策**（import 之外）：`routes2.go:72-98` Skills/MCP.List+Toggles 读、`:139-149,172-180,216-238` Register/Update+SetSkillContent、`:286-339` Approve/Reject/SetEnabled/Uninstall/Unregister；`api.go:818,828` diagnostics 直列 Skills/MCP。
- **Browser**：`routes2.go:364-530` Browser.Status/Navigate/Snapshot/Screenshot/ExecuteTool/Stop/ActionLog；`settings.go:247-308` BrowserSettings 读写+热应用。
- **Memory**：`routes2.go:545-717` Memory.Search/List/Read/Write/Append/Delete/Candidates/Confirm/Reject（接口类型来自 knowledge/memory，但编排与 preferences.md 追加规则在 handler）。
- **Knowledge/Wiki**：`knowledge_routes.go:75-347` 全 handler 直调 retrieval/wiki 服务接口（Deps.Knowledge/Wiki），含 normTags 与候选决策分发。
- **Chat/模型**：`chat.go:329` Gateway.Acquire、`:732` Gateway.ChatConversationLeased、`:734` 无 gateway 时直调 `s.llm.ChatConversation`（绕过 gateway 租约的降级路径）；`settings.go:142,214,406` llm.Update 热换、`:420-422` Gateway/llm.TestConnection；`observability.go:52` Gateway.Stats；`api.go:725-726` Tasks.Lease/QueueSnapshot。
- **Backup/Cron/2FA/Sessions/Confirm**：`routes2.go:839-932` Backup.List/Snapshot/Verify/Restore+Confirmer.Verify、`:954-1002` Cron.List/Add/Remove/SetEnabled、`:1039-1159` TwoFA/Sessions/Confirmer 全套；`api.go:256-288,492-509,588-605` Sessions.Validate/Create/Revoke、TwoFA.Verify/UseRecovery 与内存 session 双轨并存。
- **Env/dsh/Search/Core**：经函数钩子直达 compose 背后的 core（env_routes.go 全文件、settings.go:330 Runtime.ImportProfile、chat.go:258 ChatSearch、routes2.go:729-777 handleSystem 聚合 CoreStatus/SearchStatus/Resource/Watchdog）。
- **已迁移域的旁路**：agent-ui 不走 recipes.Service，`agent_ui.go:173-174,315-322,387-394` 直用 `recipes.Lock/Load/Find` 读库文件再自行 previewToRunInput（`:503`）拼运行输入；custom_nodes 导入在 handler 做形状分发后才调 app（custom_nodes.go:225-287）；canvas 的 Push 回调把 app 变更送回 api 全局态（canvas_api.go:25,30-35）。

### 6. 结论（供架构文档引用）

1. api 的真实边界 = HTTP 适配 + 鉴权/白名单 + agent-ui 全局态 + 未迁移域的用例编排；7958 行非测试中，routes.go+routes2.go+api.go+chat.go 四文件占 4216 行（53%），是编排与规则的主要沉积处。
2. 已迁移四域证明目标形态可行（handler 薄、错误映射集中、服务 per-request 装配以保留 WithDeps 晚绑定）；残留主要是上传形状归一化、actor/计数等适配细节，以及 agent-ui 对 recipes 库的旁路直读。
3. 最硬的层间问题三处：`Deps.Storage` 暴露 DB 句柄且有裸 SQL（routes.go:449,452）；`api.CronJob` 被 task/cron 当持久化类型（层倒置）；审批决策跨四子系统的一致性逻辑只存在于 handler（routes.go:952-1153）。
4. api 无直接子进程/外网 HTTP 实现，进程与外部服务全经 Deps 注入——迁移用例时注入面已现成，缺的是把 Deps 的具体类型收窄为 app 层接口、并把 routes/routes2/chat/agent_ui 的编排逐域下沉。

# Audit: `internal/compose`（只读）

> 范围：`internal/compose` 全部 Go 文件（生产 3 + 测试 7，共 2115 行）。未改生产代码。
> 方法：逐文件读源码 + 全仓 grep 调用方（`compose.`）+ 核对迁移目标包是否存在/承接符号。
> 行号均为审计时源码行号。

## 0. 结论先行

- **compose 已瘦身为组合根（composition root）**：生产代码只剩 `compose.go`(835) + `background.go`(44) + `handlers_wiring.go`(73) = **952 行**；测试 1163 行。
- 任务点名的旧文件**均已不存在于 compose**，且已在目标包找到承接实现（见 §3 迁移表）：`handlers*.go`（实现）→ `internal/workflow/handlers`；`stores.go` → `internal/infrastructure/registrystore`；`builtin_skills`/`capability_sync` → `internal/tools/capabilities`；`env` → `internal/agent/envreport` + `internal/infrastructure/env`；background 巡逻/cron 逻辑 → `internal/observability/patrol` + `internal/task/cron`。
- **唯一生产调用方是 `cmd/agent/main.go`**：`compose.Build`(:209)、`app.Close`(:213)、`app.Handler`(:221)、`go app.Run`(:239)。全仓再无其他包 import compose（仅 `knowledge/boundary_test.go:60`、`observability/boundary_test.go:38` 把它列为禁止依赖、及几处注释提及）。
- **残留不是“业务模块没搬”，而是组合根内的决策型胶水**：`Build` 一个 465 行函数（`compose.go:126-590`）里混着配置翻译、降级策略、阈值覆盖、状态解释闭包、以及少量真业务逻辑（direct-chat、chatSearch 格式化、dispatchGate fail-open/closed、模板合并、备份白名单）。详见 §6 分级。
- 无包级全局变量/单例（只有 `const Version`）；共享状态全部收在 `*App` 实例 + 注入的 `handlers.Deps` 单例（`sync.Once`）里，见 §5。

---

## 1. 生产文件逐个审计

### 1.1 `internal/compose/compose.go` — 835 行

| 项 | 内容 |
|---|---|
| 职责 | 组合根主体：定义 `App`（全系统子系统句柄的持有者）、`Build` 装配全部子系统并注入 `api.Deps`、工具注册表组装、chat 搜索适配、资源门 `dispatchGate`、模板加载合并、生命周期 `Close`、对外 `Handler/Scheduler/Executor` |
| 导出符号 | `Version` const(:61)、`App` type(:64，字段全未导出)、`Build`(:126)、`(*App).Handler`(:728)、`(*App).Scheduler`(:731)、`(*App).Executor`(:734)；另 `Run/LastWatchdog` 在 background.go |
| 未导出 | `coreTasks`(:593)、`coreStorage`(:600)、`parsePrograms`(:607)、`envVal`(:620)、`loadTemplates`(:622)、`toolRegistry`(:668)、`chatSearch`(:690)、`searchStatus`(:718)、`logGateSampleError`(:740)、`dispatchGate`(:760)、`dshPath`(:796)、`closeLocked`(:813)、`coreRuntime`(:830) |
| 直接内部依赖 | 37 个内部 import（见 §4 清单）：agent/{daemon,envreport,runtime}、api、infrastructure/{backup,config,env,registrystore,resource,state,storage}、knowledge/{memory,retrieval,wiki}、model/{gateway,provider}、observability/{notify,obs,patrol,watchdog}、policy/{approval,auth,policy}、task/{cron,scheduler,task}、tools/{adapter,browser,capabilities,fetch,mcp,search,skill,tools}、workflow/{handlers,workflow}、`lever/templates` |
| 被谁调用 | `Build/Handler/Close` ← `cmd/agent/main.go:209/221/213`；`Scheduler()/Executor()/Version` 全仓**无生产调用方**（Version 经 `api.Deps.Version` 字段传值 :588，非外部读 `compose.Version`；Scheduler/Executor 仅注释称 cmd/tests，实际测试也未用——测试直接读 `app.gateway/toolRegistry/dispatchGate` 等未导出字段） |
| 涉及表/状态/外部服务 | 本身**不定义表、不写 SQL**；持有并打开：`state.Store`(state.db，由 cmd 传入)、`storage.DB`(经 core)、memory/knowledge/wiki 目录、registrystore 三 store（skills.json/mcp.json/approvals.json）、cron、side-effects.json、observability.jsonl、templates/、backups/、browser-profile/、downloads/、tool-output/；外部：模型 provider/gateway、embedding API、search(local/VPS)、fetch、Chromium browser、Telegram notify、dsh/ACP（经 core）、MCP/skill |
| 含业务规则？ | **是**（多处，见 §6）：direct-chat 校验+事件映射 :184-218、资源阈值覆盖 :396-400、备份白名单 :370-382、chatSearch 格式化 :690-716、dispatchGate 语义 :760-793、模板覆盖合并 :622-659 等 |
| 含 HTTP/存储/进程/运行时实现？ | HTTP：**仅** `net/http` 类型出现在 `Handler() http.Handler`(:728)，无 Listen/Serve/路由（在 cmd + api）。存储：**有文件系统实现**——`loadTemplates` 直接 `os.ReadDir/os.ReadFile`(:637-646)、大量 `filepath.Join(dataDir,…)` 路径拼装、打开各 store/manager；无 SQL、无自有序列化格式。进程：无 `os/exec`；仅 `browser.Stop/mcp.Close/memory.Close` 的关闭编排(:813-828)。运行时：goroutine 不在此文件启动（background.go）；但有回调注入改写 core 运行时行为（`core.Executor.*` :175-218、`core.Tasks.SetDispatchGate/SetPermissionModeProvider` :500-507、bus/gateway/approvals observer :155/166/350） |

**`Build` 装配顺序（调用链主干，:126-590）**：
recorder(持久化 JSONL，失败降级内存 :140-154) → bus sink(:155) → gateway+lease+observer(:161-167) → envSvc(:170) → core.Executor 观测/direct-chat 回退(:174-218) → tools runner/controlled/shell(:220-235) → search(:238-257) → fetch/browser(:258-301) → memory(:303-308) → knowledge+wiki(:314-324) → registrystore+skills+mcp+capSync+`SeedBuiltinSkills`(:326-344) → approvals+审计回调(:345-359) → templates(:362) → backup(:365-388) → resource gate(:391-408) → notify(:411-423) → patrol(:429-476) → workflow executor+side-effect store(:481-496) → scheduler+core.Tasks 门/权限(:497-508) → cron(:516-520) → watchdog(:521) → api.New+Deps 注入(:528-588) → `capSync.Sync()`(:589) → return。
注意：`Build` 签名带 `error` 但**全程从不返回非 nil error**（唯一 return 在 :590 `return a, nil`）——所有子系统失败都是 Warn + 字段留 nil 降级。这是一个未写进签名的装配策略，调用方 `main.go:210-212` 的错误分支实际不可达。

**数据所有权**：`App` 是唯一“全知”持有者（约 40 个字段 :64-122），但**不拥有业务数据**：state.db 归 cmd 打开后传入、core 归 daemon、loop-progress 归 `handlers.Deps`、各 registry 文件归 registrystore。App 自有状态只有：`started`、关闭/Deps 的两个 `sync.Once`、`mu`+`gateSampleLogAt`（日志节流 :112-122）。

### 1.2 `internal/compose/background.go` — 44 行

| 项 | 内容 |
|---|---|
| 职责 | 后台生命周期胶水：`Run` 用 `patrol.SafeGo` 启动 scheduler/core/notify/resource/watchdog/backup/cron 并阻塞到 ctx 结束；`LastWatchdog` 转发 |
| 导出符号 | `(*App).Run`(:18)、`(*App).LastWatchdog`(:39) |
| 直接内部依赖 | 仅 `observability/watchdog`（`Report` 类型）；其余经 `a.patrol/a.sched/a.core/a.cron` 字段间接 |
| 被谁调用 | `Run` ← `cmd/agent/main.go:239`（`go app.Run(ctx)`）、`compose_test.go:97`；`LastWatchdog` 全仓**无调用方**（死导出，或预留） |
| 涉及表/状态/外部服务 | 无自有状态；启动的循环各自触达 state/notify/resource/backup/cron（实现都在 patrol/cron/scheduler/daemon） |
| 含业务规则？ | 轻微：条件启动策略——watchdog 需 `cfg.Watchdog.Enabled && a.watchdog != nil`(:28)、backup 需非 nil(:34)、core 可 nil(:21)；间隔取 `cfg.Watchdog.IntervalMs`(:30)。属生命周期策略，非领域规则 |
| 含 HTTP/存储/进程/运行时实现？ | 运行时：**是其本职**——goroutine 启动编排 + `<-ctx.Done()` 阻塞(:37)；但 panic 恢复在 `patrol.SafeGo`，本文件无 ticker/loop 本体。HTTP/存储/进程：无。注释明示 HTTP serving 是 cmd 的事(:7) |

**迁移标注**：✅ 已迁移——巡逻/自愈/通知桥/资源采样/备份循环在 `observability/patrol/patrol.go`(469 行)，cron 触发在 `task/cron/cron.go`(227 行)；本文件只剩启动清单。⚠️ 隐含耦合：`Run` 无条件解引用 `a.patrol/a.sched/a.cron`(:19/25/36)，部分装配（未走 Build 的 `&App{}`）调用 `Run` 必 panic；`LastWatchdog` 却做了 nil 防护(:40)——防御不一致。

### 1.3 `internal/compose/handlers_wiring.go` — 73 行

| 项 | 内容 |
|---|---|
| 职责 | 节点 handler 的接线：`handlerDeps()` 一次性组装 `handlers.Deps`；`registerHandlers/nodePolicy/newNodeExecutor` 三个薄转发 |
| 导出符号 | 无（全部未导出方法） |
| 直接内部依赖 | `observability/notify`、`workflow/handlers`、`workflow/workflow` |
| 被谁调用 | `registerHandlers/nodePolicy` ← `compose.go:481`（executor 构造）；`newNodeExecutor` ← `compose.go:497`（scheduler 构造）；测试：`handlers_contract_test.go:18/30/33`、`approval_chain_test.go:31`、`p2_subset_b_test.go:117/250/269` |
| 涉及表/状态/外部服务 | 无自有；把 store/approvals/memory/knowledge/wiki/llm/gateway 等句柄 + 7 个迟绑定闭包塞进 Deps。**关键共享状态**：Deps 指针单例持有 loop-progress（见 §5） |
| 含业务规则？ | 轻微但真实：`DSHAvailable = dshPath()!="" && core!=nil`(:42-44)——与 `compose.go:182` 给 core.Executor 的版本（仅 `dshPath()!=""`）**判定不一致**，同一概念两处定义；`NotifyApproval` 硬编码通知类型+标题“需要审批”(:48-52)；`ApprovalAutoMaxLevel` 直读 cfg(:53-55) |
| 含 HTTP/存储/进程/运行时实现？ | 无。纯依赖组装 + `sync.Once` 单例构造 |

**迁移标注**：✅ handler 实现已全量迁出（见 §3.1），本文件是迁移后留下的接线层，定位正确。⚠️ 时序契约靠注释维系：`handlerDeps` 必须在所有子系统字段赋值后首次调用（:14-22），`sync.Once` 使“首次调用时机”成为隐式不变量——若将来有人在 Build 中段提前调用，Deps 会永久捕获 nil 句柄（迟绑定闭包只覆盖 executor/toolRegistry/tasks/dsh/gate/notify/ceiling，普通字段 LLM/Store/Approvals 等是快照）。

---

## 2. 测试文件（单列，7 个 / 1163 行）

全部为同包白盒测试（`package compose`），直接构造 `&App{...}` 部分装配、读未导出字段——这是 compose 内部结构变更的摩擦面。无导出符号（仅 `Test*` + 辅助类型）。

| 文件 | 行数 | 职责/覆盖 | 直接内部依赖 | 备注 |
|---|---|---|---|---|
| `compose_test.go` | 333 | 全装配集成：mock OpenAI 模型、dsh 缺席走 provider 回退、auth/workflow 多节点/审批挂起恢复/memory/capabilities/backup/templates/cron/system；含 `testEnv/setupEnv/do/mustJSON/waitWorkflow` 脚手架 | agent/daemon、api、infrastructure/{config,state}、model/provider、observability/obs | 唯一真正走 `Build+Run+Handler` 的测试(:90/97/99)；含 HTTP client 实现（httptest）——仅测试。`var _ = api.New`(:333) 保活 import |
| `p2_subset_b_test.go` | 372 | P2 回归：dispatchGate 采样失败(:51)、loop 每轮重查门(:93)、损坏 registry JSON 保留(:133)、审批 store 截断(:181)、aggregator/end 边依赖(:224)、builtin skill 首次播种(:286) | infrastructure/{registrystore,resource,state}、observability/obs、policy/approval、task/cron、tools/{capabilities,skill}、workflow/workflow | ⚠️ 一半用例测的已是 registrystore/capabilities/cron 的行为，却仍住在 compose 包（迁移后未跟随被测代码搬家）；`dispatchGate` 两例是真 compose 残留逻辑的守卫 |
| `capability_sync_v027_test.go` | 114 | 篡改的 skill/MCP 包被 sync 排除并标 needs_review(:22) | infrastructure/registrystore、observability/obs、tools/{capabilities,mcp,skill} | ⚠️ 被测对象是 `capabilities.Syncer`，借 `&App{}`+手工装 capSync 驱动——应随迁至 tools/capabilities |
| `observability_chain_test.go` | 103 | ADR-0010 链路：模型/工具/审批/bus 事件同 trace 聚合查询(:20) | observability/obs、policy/approval、tools/adapter | 复用 `setupEnv`；测的是装配后的观测接线，留 compose 合理 |
| `handlers_contract_test.go` | 84 | 每个 NodeType 都有 handler(:16)；handlers 不 import 工具内部包（源码扫描 :47） | workflow/workflow | 契约/边界测试，留 compose 合理（守的是接线完整性） |
| `approval_chain_test.go` | 81 | ADR-0008 外层节点门：审批后参数被替换则拒绝执行并重新发卡(:17) | infrastructure/{config,state}、policy/approval、workflow/workflow | 经 `app.newNodeExecutor()` 驱动 handlers 实现；边界在 handlers，留/迁皆可 |
| `background_test.go` | 76 | watchdog heal 不得对活 daemon 跑 crash recovery(:22)；cron workflow ID 秒内唯一(:67) | infrastructure/state、observability/{obs,patrol,watchdog}、task/cron | ⚠️ 两例被测对象分别是 patrol 与 cron，本文件不测 `background.go` 的 `Run` 本身——名实不符，应随迁 |

测试层面的业务规则：无生产规则，但 `p2_subset_b`/`capability_sync_v027` 把 registrystore/capabilities 的规则以 compose 名义锁定，掩盖了真实所有权。HTTP/存储实现仅测试脚手架（httptest、TempDir、state.db），不计入生产。

---

## 3. 重点迁移核查（已迁移 / 未动）

### 3.1 `handlers*.go` → `internal/workflow/handlers` ✅ 已承接

- compose 内**已无 handler 实现文件**，只剩 `handlers_wiring.go`(73 行接线)。
- 承接方：`workflow/handlers/` 6 个生产文件共 5653 行——`handlers.go`(1633，Deps/Handlers/Register/NodeExecutor/NodePolicy)、`handlers_dify.go`(1702)、`handlers_loop.go`(1078)、`handlers_custom.go`(743)、`handlers_dispatch.go`(264)、`handlers_time_prompt.go`(233)。包注释明示分工：“composition root only builds Deps and registers the table”（handlers.go:3-4）。
- 调用链：`Build → a.registerHandlers() → handlers.New(a.handlerDeps()).Register()` 挂到 `workflow.Executor.Handlers`(compose.go:481)；`a.newNodeExecutor() → handlers.NewNodeExecutor(deps, log)` 挂到 scheduler(compose.go:497)；`a.nodePolicy → deps.NodePolicy` 作 `Executor.PolicyFor`。
- 数据所有权转移干净：loop-progress 状态随 Deps 迁到 handlers（`Deps.loopMu/loopProgress`），compose 只保证 Deps 单例（§5）。
- 残留：仅 §1.3 的三处小判定（DSHAvailable 不一致、通知标题、审批上限直读）。

### 3.2 `background.go` ✅ 逻辑已迁移，只剩启动清单

巡逻/watchdog/notify 桥/资源/备份循环 → `observability/patrol`(469 行，`patrol.New/Deps/SafeGo/NotifyBridge/ResourceLoop/BackupLoop/RunWatchdog/BuildWatchdog/PublishNotify/LastWatchdog`)；cron 触发 → `task/cron`(227 行，`cron.Open/Run/WorkflowID`)。compose 侧残留：`Run` 的条件启动策略 + `Build` 中 patrol 的状态解释闭包（§6-B5）+ `a.watchdog = a.patrol.BuildWatchdog()`(compose.go:521)。

### 3.3 `stores.go` → `internal/infrastructure/registrystore` ✅ 已承接

compose 内无 stores 文件。承接方 `registrystore.go`(391 行)：`OpenSkillStoreLog/OpenMCPStoreLog/OpenApprovalStoreLog`、`SkillStore/MCPStore/ApprovalStore`、`Toggles`、JSON 原子写/损坏保留。compose 只做打开+注入（compose.go:326-328/345）并把 `Toggles` 分发给 capSync/adapter/api。⚠️ 相关测试未跟随（§2）。

### 3.4 `builtin_skills` + `capability_sync` → `internal/tools/capabilities` ✅ 已承接

`capabilities/sync.go`(257 行，`Syncer.Sync`) + `builtin_skills.go`(68 行，`Syncer.SeedBuiltinSkills`)。compose 残留三处调用点：构造 Syncer 并注入 Runtime/LeaseBusy 闭包(compose.go:329-343)、Build 中 `SeedBuiltinSkills()`(:344)、装配末尾 `Sync()`(:589) 及 `api.Deps.SyncCapabilities = a.capSync.Sync`(:549)。LeaseBusy 闭包（core.Lease 持有者非空 :339-342）是 compose 侧的状态解释，属接线。

### 3.5 `env` → `internal/agent/envreport` + `internal/infrastructure/env` ✅ 已承接

环境报告/DSH 安装 → `envreport.Service`(135 行，`Report/InstallStatus/DSHPath/StartDSHInstall`)，compose 构造并注入 api.Deps（compose.go:170/550/579-580）；env 变量读取 → `infrastructure/env.Get`，compose 只剩一行转发 `envVal`(:620)。残留：`dshPath()` 的部分装配回退(compose.go:796-805)、api.Deps 中 DSH* 五个闭包的 nil 检查与错误文案(:551-587，§6-B6)。

### 3.6 `compose.go` 装配本身 ⚠️ 未动（且不应整体搬，但内含可剥离块）

`Build` 仍是 465 行单函数、37 个内部 import、约 40 字段的 `App`。作为组合根这是预期形态；问题不在“没迁移”，而在函数内混入了本应归各模块的决策（§6）。可独立剥离而不动装配骨架的块：direct-chat 回退闭包、chatSearch/searchStatus、dispatchGate+阈值、loadTemplates 合并、备份白名单、patrol 状态闭包。

---

## 4. compose → 内部包调用清单

`compose.go` 直接 import 37 个内部包（`handlers_wiring.go`/`background.go` 的 4 个均为其子集）。按层：

- **agent**：daemon(Core 类型/Tasks/Executor/DSH/ACP)、envreport(Service)、runtime(Runtime 接口)
- **api**：`api.New(...).WithDeps(&api.Deps{...})`——compose 是 api 的唯一装配者，Deps 共约 30 个字段/闭包(compose.go:528-588)
- **infrastructure**：backup、config、env、registrystore、resource、state、storage
- **knowledge**：memory、retrieval、wiki
- **model**：gateway、provider
- **observability**：notify、obs、patrol、watchdog
- **policy**：approval、auth(TwoFA/Sessions/Confirmer 在此构造 :545-547)、policy(LoadPermissions :506)
- **task**：cron、scheduler、task
- **tools**：adapter、browser、capabilities、fetch、mcp、search、skill、tools
- **workflow**：handlers、workflow；外加 `lever/templates`(embed FS)

反向依赖：**无任何内部包 import compose**（boundary 测试显式禁止 knowledge/observability 依赖 api/compose）。依赖方向健康：compose 是汇点（sink），不是被依赖的库。

典型调用链（运行时）：
`main → compose.Build → (api.Deps 闭包 / handlers.Deps 闭包 / patrol.Deps 闭包) → 各模块`；请求期 compose 代码只在闭包被回调时执行（dispatchGate、chatSearch、toolRegistry、DSH*、状态 provider），无 compose 自有请求处理路径——`Handler()` 直转 api。

---

## 5. 共享状态（全局变量 / 单例）

- **包级全局变量：无。** 唯一包级符号是 `const Version = "1.0.0-integration"`(compose.go:61)。无 `init()`、无包级单例注册表。
- **实例级共享（`App`，进程内单例由 main 保证）**：约 40 个子系统指针字段(compose.go:64-122)被 api.Deps、handlers.Deps、patrol.Deps、cron.Deps 以指针/闭包共享——同一 `approvals/skills/mcp/toggles/templates/gate/notify/cron/recorder` 实例多处引用，状态一致性靠指针共享而非拷贝。单实例性由 cmd 的 instance lock 保证，不在 compose。
- **`handlers.Deps` 单例**：`nodeDepsOnce sync.Once` + `nodeDeps` 字段(compose.go:116-117，handlers_wiring.go:27)——保证 loop-progress 跨 executor/scheduler 两条驱动路径共享。这是迁移后最关键的共享状态，契约见 §1.3 时序警告。
- **关闭单例**：`closeOnce`(compose.go:118/809-811) 保证 `Close` 幂等；但 Close 只关 recorder/browser/mcp/memory(:813-828)，不关 scheduler/cron/patrol/api（靠 ctx 取消 + main 的 httpSrv 关闭）——所有权分散，属现状记录。
- **节流状态**：`mu + gateSampleLogAt`(compose.go:112-122) 被 dispatchGate 与 patrol 采样器共享（经 `LogGateSampleError` 注入 patrol :475）。
- **回调改写共享对象**：Build 直接给外部对象装回调——`bus.SetSink`(:155)、`gateway.SetObserver`(:166)、`core.Executor.Observe/DSHAvailable/OnExternalModelUse/DirectChat/DirectChatStream`(:175-218)、`approvals.OnChange`(:350)、`core.Tasks.SetDispatchGate/SetPermissionModeProvider`(:500-507)、`notify.Logger`(:423)。这些是隐式共享状态：core/bus 在 compose 之外被使用时行为已被 compose 改写，排查时需回溯此处。
- **`toolRegistry()` 每次新建**(:668-684)：无状态值组装，`Observer` 每次重绑 recorder；注释明示为保真旧字段直读语义。代价是每次工具调用重建 Registry，收益是迟绑定——有意取舍，非泄漏。

---

## 6. compose 内业务逻辑残留证据（分级）

### A. 真业务/领域逻辑（建议归模块所有）

| # | 证据 | 规则内容 | 应归 |
|---|---|---|---|
| A1 | `compose.go:184-218` | DirectChat/DirectChatStream：模型配置完整性校验+中文错误文案、租约名 `"direct-chat"`、Thinking=`"medium"`、provider 事件→sink kind 映射（text_delta→message 等） | agent/daemon 或 model/gateway 的 chat 用例 |
| A2 | `compose.go:690-716` | chatSearch：未启用错误文案、语言硬编码 `zh-CN`、结果编号格式化、空结果文案“（无搜索结果）” | tools/search 或 api chat 用例 |
| A3 | `compose.go:760-793` + `:740-751` | dispatchGate：20s 新鲜度、采样失败 fail-open（无历史）/fail-closed（有 danger 历史）、reason 拼接、日志 1min 节流 | infrastructure/resource（Gate 自身）或 task/scheduler 准入 |
| A4 | `compose.go:622-659` | loadTemplates：embed 与 data-dir 模板按 ID 覆盖合并、跳过目录/非 .json、解析失败跳过 | workflow（TemplateStore 旁） |
| A5 | `compose.go:718-725` | searchStatus 响应 map 形状（mode/enabled/circuit_*） | api 或 tools/search |

### B. 决策型胶水（组合根可保留，但应显式化/去重）

| # | 证据 | 内容 |
|---|---|---|
| B1 | `compose.go:396-400` | 资源阈值硬覆盖 DefaultThresholds（WarningAvail 8/DangerAvail 1/WarningCommit 92/DangerCommit 99，理由：本地模型占满内存）——产品决策埋在装配里，未进 config |
| B2 | `compose.go:370-382` | 备份源白名单 11 项 + “secrets 不备份”决策（auth/model-settings/2fa 排除靠不在名单）——安全相关清单应与 backup 模块同住 |
| B3 | `compose.go:216-235,238-257,260-301,411-420` | 配置翻译群：controlled executor 环境白名单、shell 启用条件、search mode→URL/密钥 env 选择、browser 路径默认+绝对化+持久化设置优先于 config+ExtraArgs 分号解析、Telegram 启用条件 |
| B4 | `compose.go:140-154,481-496` 及全 Build | 降级策略群：recorder 持久化失败降级、side-effect store 损坏降级为进程内、knowledge 打开失败双 nil、executor `MaxParallel:1`（单模型串行租约的产品约束） |
| B5 | `compose.go:440-474` | patrol 状态解释闭包：ACP 三态编码、search 熔断、browser 状态——把各子系统内部状态翻译成 patrol 的元组协议 |
| B6 | `compose.go:551-587` | api.Deps 的 DSH*/EnvFix 闭包：nil 检查、"core 未就绪"文案、SetAutoStart 改用 `context.Background()` 的生命周期决策 |
| B7 | `compose.go:350-357` | 审批审计记录形状（kind/name/detail 拼接、trace 相关 ID）——观测语义定义在装配处 |
| B8 | `handlers_wiring.go:42-55` | DSHAvailable 与 compose.go:182 定义不一致；通知标题硬编码；审批上限直读 cfg |
| B9 | `background.go:21-36` | 条件启动清单（watchdog/backup/core 可选性） |
| B10 | `compose.go:607-617,813-828` | parsePrograms 配置解析；Close 关闭顺序与 browser 5s 超时 |

### C. 纯装配（无残留问题）

构造+注入本体：gateway/lease/observer 绑定(:161-167)、envSvc/capSync/patrol/cron/scheduler/api 的 Deps 组装、registrystore 打开、auth 三件套构造(:545-547)、`SeedBuiltinSkills/Sync` 调用时机、handlers_wiring 的转发三件套、background 的 SafeGo 清单本体。

---

## 7. 风险与建议（仅记录，未实施）

1. **DSHAvailable 双定义**（compose.go:182 vs handlers_wiring.go:42-44）：core 为 nil 时两条路径判定不同，建议收敛为一处。
2. **`Build` 的 error 永不返回**：要么去掉 error，要么把真正致命的装配失败（如 side-effect store）升级为 error；现状让 main 的错误处理成死代码。
3. **死导出**：`Scheduler()/Executor()/LastWatchdog()` 无调用方——删或注明预留，避免误以为有外部契约。
4. **测试未随迁**：`background_test.go`、`capability_sync_v027_test.go`、`p2_subset_b_test.go` 的 registrystore/capabilities/cron/patrol 用例应搬到被测包，compose 只留装配/契约/链路测试；否则所有权图景被测试位置误导。
5. **`handlerDeps` Once 时序契约**靠注释：可考虑在 Build 末尾显式预热调用并断言关键字段非 nil，把隐式不变量变显式。
6. **A 类残留**（direct-chat、chatSearch、dispatchGate、loadTemplates）是下一轮可剥离清单；B1 阈值/B2 备份白名单至少应移到所属模块的默认定义处，compose 只传 config。
