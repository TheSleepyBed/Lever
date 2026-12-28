# Lever 审查报告 04：运行时集成（provider / acp / daemon / browser / knowledge / memory / skill / mcp / customnode / builtinskill / notify / backup / config）

- 日期：2026-12-29
- 审查 agent：4（运行时集成）
- 基线：HANDOVER.md（v0.26）§2 双运行时、§5 模型端点、§8 验证状态
- 结论速览：**P0 0 条，P1 8 条，P2 17 条，P3 9 条**。最危险的三类问题是：①单模型串行租约可被 ACP 取消路径打破（旧 turn 未结束就释放）；②审批 hash 锁只锁注册表里的字符串，不复核磁盘上的包内容，批准后篡改脚本仍会执行；③浏览器只校验初始导航 URL，点击/重定向可把浏览器带进私网并把页面内容回给模型。

## 1. 审查范围与方法

只读审查，未改任何代码/配置，未跑全量构建/测试，未连接用户模型端点，未启动服务。方法：逐文件阅读目标包源码，用 `rg` 核对调用方与已有测试（先查防护再下结论），重点对照 HANDOVER 的硬规则：单模型串行租约、一次性子 agent 全新记忆、`max_tokens` 默认不传、dsh 缺失降级直连、fail-closed 默认、设置热刷新、模型目录过期自愈。

覆盖：`internal/provider/`、`internal/acp/`、`internal/daemon/`、`internal/browser/`、`internal/knowledge/`、`internal/memory/`、`internal/skill/`、`internal/mcp/`、`internal/customnode/`、`internal/builtinskill/`、`internal/notify/`、`internal/backup/`、`internal/config/`、`cmd/agent/main.go` 启动顺序；为核对调用方连带读了 `internal/compose/`（handlers_custom、capability_sync、builtin_skills、handlers_dify 的 code/http 委托）、`internal/api/`（capabilities_import/zip、settings、knowledge_routes）、`internal/tools/runlimited.go`、`internal/watchdog/` 保护名单、`internal/state/lock.go`。

每条发现标注分类：**确认真 bug**（代码路径可直接推出）/ **高度疑似**（依赖外部进程行为，未实测）/ **设计权衡**（有意取舍但代价未被标注或与文档宣称不符）。

## 2. 发现清单（按严重度）

### P1

#### R04-01【确认真 bug】ACP Prompt 取消 5 秒后即返回，旧 turn 可能仍在占用模型，串行租约被打破

- 文件：`internal/acp/acp.go:629-652`
- 证据：`session/prompt` 用 `context.Background()` 发起；ctx 取消后发 `session/cancel`，最多等 5 秒就返回 `cancelled`，底层 goroutine 与 pending call 不等待、不强杀。`RunTask` 的 defer 还会删 session builder，迟到 chunk 可重新建表泄漏（`acp.go:995-1048` 任意 session ID 建表）。
- 触发：用户取消/任务超时，而 dsh 未在 5 秒内确认取消（本地模型长生成时很常见）。
- 影响：调用方释放模型租约并派发下一任务，两个 turn 并行打同一个本地模型——直接违反 HANDOVER 的单模型串行硬规则；显存/内存已占满的机器上可能 OOM 或双倍延迟。
- 最小修复：取消后等 pending call 真正结束才返回；超时未确认则杀 dsh 进程（走 supervisor 重启）并把该 session 标记为毒化，租约在确认前不释放。
- 回归测试：fake ACP 对 cancel 延迟 10 秒才回，断言 Prompt 不提前返回、下一 Prompt 不与旧 turn 重叠。
- 置信度：高（代码路径确定；dsh 实际取消延迟未实测）。

#### R04-02【确认真 bug】浏览器只校验初始导航 URL，点击/重定向进私网不复检，页面内容照样回给模型

- 文件：`internal/browser/snapshot.go:228-257`（`afterActionLocked` 只查下载、不查当前 URL）；`ValidateNavigationURL` 全仓仅在 Navigate 路径调用（`snapshot.go:240`）。
- 证据：Click/Type/Press/Scroll/Mouse 全部经 `afterActionLocked` 直接 snapshot，不对动作后的当前 URL 做策略校验；页面自身 redirect、meta refresh、JS 跳转同样无拦截（无 CDP Fetch/Network 域拦截）。
- 触发：模型打开一个公网页面，页面重定向或诱导点击到 `http://127.0.0.1:8787/...`、路由器管理页、云元数据地址等私网目标。
- 影响：初始 SSRF 策略被绕过，私网页面 DOM 文本进入 snapshot 回给模型；隔离 profile 只防 cookie 串号，不防读私网。
- 最小修复：`afterActionLocked` 对当前 URL 复检，违规时导航到 about:blank 并返回策略错误；更彻底的是开 CDP Fetch 域在请求层拦截私网（注意 fake-IP 放行规则要同步）。
- 回归测试：fake CDP 让 click 后 URL 变为 127.0.0.1，断言返回策略错误且 snapshot 不含该页内容。
- 置信度：高。

#### R04-03【确认真 bug】Skill/MCP 审批 hash 不复核磁盘包内容，批准后篡改脚本仍以已批准身份执行

- 文件：`internal/compose/capability_sync.go:157-202`（`materializeSkill` 直接整目录拷贝 `data/capabilities/skill-<id>/`，marker 里写的是注册表 hash，未对文件重算）；`internal/mcp/mcp.go:50-55,83-88`（`PackageHash` 只是配置字段、纳入 ConfigHash，但 `approvedServer`/`startProc` 从不重算 managed 目录内容）；`internal/skill/skill.go:303-323`（`CheckLoadable` 只对传入 content 字符串算 hash）；非 zip skill 物化时用 `toggles.SkillContent(id)` 的内容，也不与批准 hash 比对（`capability_sync.go:191-198`）。
- 证据：导入时 package hash 确实折进 skill content（`internal/api/capabilities_import.go:127-134`，且仅当 zip 内文件数 >1），但同步/启动时没有任何一处重新校验磁盘文件与批准 hash 一致。
- 触发：批准后 managed 目录里的 scripts/ 或 MCP server.js 被替换（恶意包自更新、其他程序写入、用户误覆盖）。
- 影响：hash 锁形同虚设——执行的是未审内容，UI/marker 却显示已批准 hash。HANDOVER 宣称的"hash 锁"在此断裂。
- 最小修复：sync 物化前与 MCP startProc 前重算包目录 hash 并与批准值比对，不符则拒绝并把状态打回 needs_review；skill content 物化前同样比对。
- 回归测试：批准后改 managed 目录任一文件，断言 sync/start 拒绝且状态变 needs_review。
- 置信度：高。

#### R04-04【确认真 bug】MCP `tools/call` 超时/断连后自动重发，非幂等工具会重复执行

- 文件：`internal/mcp/mcp.go:528-564`
- 证据：call 超时或连接断开后 stop、restart 并重发同一 tool call，无幂等键、无"已发送未确认"状态区分。
- 触发：工具已在服务端执行成功（发消息、删文件、写库）但响应丢失/超时。
- 影响：副作用执行两次；对发送/删除/付款类工具是实际损害。已有测试 `MCPCrashRestart` 只覆盖崩溃恢复的 happy path。
- 最小修复：只对 `tools/list` 等只读方法自动重试；`tools/call` 失败返回"结果未知"结构化错误，由上层/用户决定是否重发。
- 回归测试：fake MCP 收到 call 后不回响应，断言服务端只收到一次 call 且错误码为 outcome_unknown。
- 置信度：高。

#### R04-05【确认真 bug】知识库 index 损坏时静默清空且保存非原子，一次崩溃可丢全部索引

- 文件：`internal/knowledge/knowledge.go:105-136`（`index.json` 读/解析失败静默以空库启动，candidates 解析失败同样忽略）；`knowledge.go:139-155`（`saveLocked` 直接 `WriteFile` 截断重写，非 tmp+rename、无 fsync、无备份）。
- 触发：进程在写 index 中途被杀/断电 → index 半写损坏 → 下次启动空库 → 下一次保存把空状态覆盖原文件。
- 影响：docs/chunks/candidates 索引关系全丢（原文件可能还在但检索不到）；用户无任何告警。与 customnode 包"损坏不自动清空"的正确做法（`customnode.go:580-612`）不一致。
- 最小修复：解析失败时报错并保留损坏文件（改名 .corrupt-<ts>）拒绝启动该库；save 改 tmp+rename+fsync。
- 回归测试：写入截断的 index.json 后 Open，断言报错且原文件未被覆盖。
- 置信度：高。

#### R04-06【确认真 bug】code 节点超时只杀解释器：子进程成孤儿，且持 pipe 时 `cmd.Run` 可无限阻塞

- 文件：`internal/compose/handlers_dify.go:598-607`（`exec.CommandContext` + 直接 `cmd.Run()`，无进程组/Job Object、无 `WaitDelay`）；对照 `internal/tools/runlimited.go:141-238` 已有带树杀与 WaitDelay 的 `RunLimited`，code handler 没用它。
- 触发：自定义/普通 code 节点脚本 spawn 子进程后超时或被取消；子进程继承 stdout pipe 不退出。
- 影响：①孤儿进程继续跑（占 CPU/写文件）；②`cmd.Run` 等 pipe EOF 无限阻塞，工作流节点永不返回，超时形同虚设。Windows 上同样无 Job Object。
- 最小修复：改走 `tools.RunLimitedOpts`（stdin 需扩展支持），或至少设置进程组/Job + `cmd.WaitDelay`。
- 回归测试：脚本 spawn `sleep` 子进程并继承 stdout，超时后断言 handler 在限时内返回且子进程已死。
- 置信度：高（Go exec 语义确定）。

#### R04-07【确认真 bug】模型流无 `[DONE]`/finish_reason 干净 EOF 时，截断回复被当完整成功

- 文件：`internal/provider/provider.go:325-378`；对话路径同型 `internal/provider/conversation.go:380-457`。
- 证据：scanner 正常结束且正文非空即返回成功，不要求 `[DONE]` 或 finish_reason；`finish` 变量收了却不校验。
- 触发：服务端/隧道（Cloudflare）干净关闭连接但生成未完成——正是 HANDOVER 记录过的长生成场景。
- 影响：截断文本作为完整结果进入工作流/任务信封，后续节点基于半截结论继续跑，且不触发已有重试逻辑。
- 最小修复：EOF 时若未见 `[DONE]` 且 finish_reason 为空，按 `errStreamInterrupted` 处理（保留 partial 供上层决定）；对已知不发 DONE 的端点做显式兼容开关并记录。
- 回归测试：mock SSE 发半截后直接关连接，断言返回 interrupted 而非成功。
- 置信度：高。

#### R04-08【高度疑似】ACP/MCP/daemon 子进程只杀直接进程，Windows 上 dsh 经 cmd.exe 拉起时 Node 子进程成孤儿

- 文件：`internal/acp/acp.go:274`（启动未设进程组/Job Object），多处 `cmd.Process.Kill()`（约 255-257、742-744、776-778、906-908）；`internal/daemon/proc_windows.go:8-16`、`internal/mcp/proc_windows.go` 只杀直接进程，注释亦承认 Job Object 未完成。对照浏览器 Windows 路径用 `taskkill /T /F` 是完整的。
- 触发：Windows 上 dsh 以 `dsh.cmd` 经 cmd.exe 启动，supervisor 重启/关停时只杀 cmd.exe。
- 影响：孤儿 Node 继续占模型连接/端口/文件锁，新 dsh 与旧进程并存，模型目录自愈重启也清不干净；与 R04-01 叠加可长期双占模型。
- 最小修复：Windows 给子进程套 Job Object（KILL_ON_JOB_CLOSE，tools 包已有实现可复用），Unix 设 Setpgid 并杀 -pid；ACP/MCP/daemon 三处统一。
- 回归测试：Windows 真机验证（HANDOVER §8 本就未验证）；Unix 侧 fake 子进程 spawn 孙进程后断言全树被杀。
- 置信度：中高（机制确定，Windows 真机未实测）。

### P2

#### R04-09【确认真 bug】ACP stdin 写入持锁且无写超时，dsh 不读时全局卡死

- 文件：`internal/acp/acp.go:810-836`（`callLocked` 持 `c.mu` 写 stdin）、`acp.go:851-862`（notify 同样）。
- 触发：大 prompt 填满 pipe 且 dsh 卡住不读。
- 影响：`Running/PID/Cancel/Close/SetModel` 全部堵在同一把锁上，ctx 取消也打不断写——连"杀掉它"的路径都进不去。
- 最小修复：写移出锁外或用独立 writer goroutine + 有界队列；写失败/超时即杀进程并 fail pending。
- 回归测试：fake dsh 不读 stdin，发超大 prompt，断言 Cancel/Close 仍可返回。
- 置信度：高。

#### R04-10【确认真 bug】dsh supervisor：Stop 超时后与旧 loop 并行、重启计数永不清零、Status 持锁做 discovery

- 文件：`internal/daemon/supervisor.go:198-219`（Stop 最多等 8 秒，但 version 检查可达 15 秒、`proc.Start` 可达 60 秒）、`supervisor.go:302-315`（Relaunch 调 Stop 后立即 Start）、`supervisor.go:358-414`（`restarts` 只增不减，长期健康运行不清零）、`supervisor.go:480-486,250-258`（Status/DeclineDownload 持 `s.mu` 调用可能跑包管理器命令的 discovery）。
- 触发：慢启动时点重启；数天内分散崩溃累计耗尽 MaxRestarts；dsh 未安装时频繁查 Status（RestartAndWait 每 100ms 轮询）。
- 影响：新旧 loop 竞争启停同一 ACP client；健康跑了几周的 dsh 一次崩溃后不再自动拉起；状态接口秒级阻塞。
- 最小修复：loop 带代次号，Stop 等旧 loop 真正退出（或 Start 前确认）；运行超过阈值（如 10 分钟）清零 restarts；discovery 移出锁并缓存（含空结果，见 R04-26）。
- 回归测试：慢 Start 的 fake proc 下 Relaunch，断言任一时刻只有一个 loop；模拟 uptime 后崩溃断言计数已清零。
- 置信度：高。

#### R04-11【确认真 bug】collab-mcp 子进程 OpenCore 重写 patch 时抹掉用户 MCP 挂载

- 文件：`internal/daemon/core.go:121`（`OpenCoreWithMount` 每次 `WriteDSHProfile(cfg, dataDir, mount)` 不带 extraMCP）；`cmd/agent/main.go:366-367` collab-mcp 子进程同样走 OpenCoreWithMount。
- 证据：已有测试只防了"空模型抹掉模型"（`core_test.go:73-118`），没防 extraMCP 被抹。主进程靠 `syncCapabilitiesToDSH`（启动时 `compose.go:373` 及每次变更）写回，但 dsh 每次拉起 collab-mcp 子进程都会再抹一次。
- 触发：用户启用了 MCP 挂载后 dsh 重启/新会话拉起 collab-mcp。
- 影响：下次 dsh 启动时用户 MCP 挂载消失，直到有人再触发一次 capability sync；表现为"挂载时有时无"。
- 最小修复：collab-mcp 子进程不要重写 patch（只读采用），或 WriteDSHProfile 合并保留已有 extra mounts。
- 回归测试：写含 extra mount 的 patch 后以 collab 方式 OpenCore，断言 mount 仍在。
- 置信度：高。

#### R04-12【确认真 bug】设置热刷新：UI 填的 API key 不同步给 dsh，且同步失败仍报保存成功

- 文件：`internal/api/settings.go:92-110`（保存后 `OnModelSettingsChanged(next.BaseURL, next.Model)` 只传 URL/模型，同步错误仅 log，响应仍 `ok:true`）；`internal/daemon/core.go:141-152`（dsh env 只看环境变量，无则给 `placeholder`）；`core.go:290-320` UpdateModel 不同步 key。
- 触发：用户在 UI 为云端点填 API key 后跑子 agent 任务。
- 影响：直连 chat 正常，dsh 子 agent 拿 placeholder 401；且保存接口假装全成功，用户无从定位。违反"启动/保存失败不假装成功"。
- 最小修复：key 通过 env 注入 dsh 子进程（不落 patch 文件），或明确提示"dsh 需环境变量"；同步失败时响应带 warning 字段。
- 回归测试：保存带 key 设置后断言 dsh env 含该 key（或响应含 warning）。
- 置信度：高。

#### R04-13【确认真 bug】配置热刷新无锁 + patch 非原子写，并发保存可互相覆盖/写出半截 YAML

- 文件：`internal/daemon/core.go:263-320`（`SyncMCPMounts`/`UpdateModel` 无 Core 级 mutex，直接改 `Cfg.Model`/`extraMCP`/`DSHPatch`）；`internal/daemon/dsh.go:211`（`os.WriteFile` 截断重写 `cordis.patch.yml`）；`internal/compose/capability_sync.go:34-152` 整个 sync 无锁，并发调用可同时 RemoveAll 同一 skill 目录、多发 Relaunch。
- 触发：设置保存与 capability 变更/列表刷新并发；collab 子进程同时 OpenCore 写 patch（R04-11）。
- 影响：patch 内容互相覆盖或半写，dsh 读到损坏配置启动失败；skill 物化目录被并发删写。
- 最小修复：Core 加 mutex 串行化 patch 写；patch 改 tmp+rename；syncCapabilitiesToDSH 加单飞锁。
- 回归测试：并发调 UpdateModel+SyncMCPMounts 多轮，断言 patch 始终是合法完整 YAML 且为最后一次写入。
- 置信度：高。

#### R04-14【确认真 bug】dsh 发现会执行当前工作目录下的候选程序

- 文件：`internal/acp/discover.go:126-137`（候选含相对路径 `data/tools/dsh/...`、cwd 下 `dsh/node_modules/.bin`、cwd 下 `node_modules/.bin`）。
- 触发：用户在含预置 `node_modules/.bin/dsh` 的目录（如解压的他人项目）里启动 Lever，auto-start 直接执行该程序。
- 影响：本地代码执行入口；相对 `data/...` 还依赖 cwd 而非配置 dataDir，换目录启动行为漂移。
- 最小修复：候选只用绝对路径（配置路径、dataDir/tools、PATH、包管理器全局 bin）；去掉 cwd 相对候选。
- 回归测试：在含假 dsh 的 cwd 下 discovery，断言不选中 cwd 候选。
- 置信度：高。

#### R04-15【确认真 bug】浏览器下载事件回调无锁改 action log（数据竞态）；关窗自愈在 target 为空时误判健康

- 文件：`internal/browser/manager.go:264-269` 设置 `cdp.onEvent` 回调直接调 `appendLogLocked`，而 `internal/browser/cdp.go:74-77` 在 readLoop goroutine 调用它，未持 Manager.mu；`manager.go:218-245` 自愈判断 `found := len(list.TargetInfos) == 0`，target 全关时反而判健康，JSON 解析失败也可能保持 found=true 返回 nil；`manager.go:550-568` Status 只看 `m.cdp != nil`，进程已死仍报 running。
- 触发：下载事件与用户操作并发；用户手动关掉所有标签页后继续用浏览器工具。
- 影响：slice 竞态可致 panic/日志损坏；假健康导致后续操作在无 target 上失败且状态页误报。
- 最小修复：onEvent 回调内加锁（或投递到 Manager 串行队列）；found 初始 false、解析失败视为不健康并重开 target；Status 结合 cdp closed/进程存活。
- 回归测试：`go test -race` 下并发触发下载事件与操作；fake CDP 返回空 target 列表断言触发重开。
- 置信度：高。

#### R04-16【确认真 bug】备份不含 WAL、恢复不删多余文件也不重载内存状态、prune 可删掉正在恢复的快照

- 文件：`internal/compose/compose.go:244-254`（源清单只有 `state.db`，无 `state.db-wal/-shm`，且 capabilities managed 目录、recipes 等不在清单）；`internal/backup/backup.go:401-425`（apply 只覆盖写，不删除快照中不存在的文件）；恢复后运行中进程的内存注册表（skills/mcp/knowledge）不重载，下一次保存即覆盖恢复结果（API 仅提示"数据库类需重启"，`routes2.go:927-940`）；`backup.go:379-399,427-451`（Restore 先 snapshotLocked(PreRestore) 触发 prune，恢复最旧的 pre-restore 快照时它会被 prune 删掉，随后 apply 失败走 rollback）。
- 触发：WAL 中有已提交未 checkpoint 数据时备份；恢复旧快照后继续使用不重启；恢复保留上限边缘的 pre-restore 快照。
- 影响：备份静默缺数据/不一致；恢复"成功"后被内存状态回滚；边缘恢复直接失败。
- 最小修复：备份前做 SQLite checkpoint 或用 backup API，并补齐源清单；恢复做全量对齐（删多余）且要求/触发重启或重载；prune 豁免正在恢复的 id。
- 回归测试：WAL 有数据时备份恢复断言数据在；恢复含删除的快照断言文件被删；恢复最旧 pre-restore 断言成功。
- 置信度：高。

#### R04-17【设计权衡/确认】自定义节点 snapshot hash 可省略、可自算，"hash 锁定"不是安全边界

- 文件：`internal/compose/handlers_custom.go:25-42`（仅当 `custom_hash` 存在且非空才比对；snapshot 不与节点库比对，未注册定义也可执行）；hash 是无密钥 sha256，篡改者改完 snapshot 重算 hash 即可（`customnode.go:391-405`）。
- 触发：导入他人配方，节点内嵌任意 code/http 定义，删掉或改对 custom_hash。
- 影响：文档宣称的"hash-pinned、篡改拒绝"只防手滑不防恶意；真正的防线只剩 code/http 的 L3 审批与 prompt 节点的只读定位。若审批 UI 不展示完整代码/URL，风险放大（审批 UI 不在本审查范围，未核实）。
- 最小修复：custom_hash 缺失即拒绝；或明确降级宣称并确保审批卡展示完整执行内容。
- 回归测试：snapshot 无 custom_hash 时断言拒绝执行。
- 置信度：高。

#### R04-18【设计权衡】provider 重试无幂等保护；任意 400 都触发 plain retry

- 文件：`internal/provider/provider.go:166-182`、`conversation.go:136-166`、`retry.go:68-120`（流中断/409/5xx/空回复直接重新生成，无 idempotency key）；`conversation.go:145-151`（非 context-too-long 的任意 400 都假设 thinking 字段不兼容并重试，模型名/图片/参数错误也多发一次）；空回复且原本已关思考时仍可能同条件重试。
- 触发：服务端旧生成未真正停止时重试。
- 影响：与旧生成并行/排队，削弱单模型串行假设，重复消耗生成；错误配置被重试掩盖一层。
- 最小修复：重试前确认旧请求已终止（连接关闭≠服务端停止时至少加退避并标注）；400 plain retry 只对疑似 thinking 字段的错误信息触发。
- 回归测试：mock 返回模型名错误 400，断言只发一次请求。
- 置信度：中高。

#### R04-19【确认真 bug】MCP 请求读无单行上限、写无 deadline，故障/恶意 server 可 OOM 或永久阻塞

- 文件：`internal/mcp/mcp.go:464-518`（`ReadBytes('\n')` 无上限；stdin Write 在 p.mu 下且超时计时在写成功后才开始）；`mcp.go:382-399,436-445`（getProc 持 Manager.mu 做最长 30 秒 initialize，期间 Close/stop/Update 全堵）。
- 触发：MCP server 输出超长无换行数据，或不读 stdin。
- 影响：内存耗尽（模型已占满的机器上尤甚）或 Manager 全局卡死。
- 最小修复：限行长（如 8MiB）超限杀进程；写加 deadline（writer goroutine）；initialize 移出 Manager.mu（per-server 锁）。
- 回归测试：fake server 发 64MiB 无换行，断言进程被杀且内存有界、其他 server 不受影响。
- 置信度：高。

#### R04-20【确认真 bug】单实例锁是 PID 文件，stale 回收竞态可双实例，PID 复用可误判

- 文件：`internal/state/lock.go:35-76`（`cmd/agent/main.go:115-127` 使用）。
- 触发：两个进程同时发现 stale PID，一个删锁建新锁，另一个仍删掉新锁建自己的；或旧 PID 被无关长驻进程复用。
- 影响：双实例同开一份 dataDir，DB/租约/浏览器 profile 互相踩；或明明没实例却拒绝启动。
- 最小修复：改 OS 文件锁（flock/LockFileEx）持有 fd 全程，PID 文件仅作信息展示。
- 回归测试：并发启动两进程抢 stale 锁，断言只有一个成功。
- 置信度：高。

#### R04-21【确认真 bug】启动假成功：HTTP 未 bind 就打印"已启动"；dsh profile 写失败仍继续拉起

- 文件：`cmd/agent/main.go:222-251`（goroutine ListenAndServe 后立即打印启动成功，端口占用时先报成功再退出）；`internal/daemon/core.go:121-126`（WriteDSHProfile 失败仅 Warn，supervisor 照常拉起 dsh，可能用旧 patch/官方路由）。
- 影响：用户/自愈启动器被日志误导，形成重启循环或"UI 正常但子 agent 走错模型"的隐性故障。
- 最小修复：先 net.Listen 成功再打印并启动其余组件；profile 写失败时 dsh 状态明确报 degraded 且不拉起（或拉起但状态页红字）。
- 回归测试：占住端口启动，断言无"已启动"日志且退出码非零。
- 置信度：高。

#### R04-22【设计权衡】dsh 下载信任链：integrity 与 URL 同源、npm install 执行 lifecycle scripts

- 文件：`internal/daemon/env.go:331-444`（tarball URL 与 sha512 都来自同一 registry metadata，本地未固定期望 hash；校验后 `npm install` 拉依赖未见 `--ignore-scripts`；tarball 全量入内存上限 256MiB；Windows 上 npm.cmd 直接 exec 未走 ACP 的 wrapArgv）。
- 影响：registry 被攻破/中间人时 hash 校验不构成独立防线；依赖脚本在用户确认下载后静默执行；256MiB 内存峰值与本地模型共存有压力。HANDOVER 要求"下载固定版并校验 sha512"——版本固定了，hash 未固定。
- 最小修复：把期望 sha512 固定在代码里；npm install 加 `--ignore-scripts`（确认 dsh 不依赖 postinstall 后）；流式落盘校验。
- 回归测试：mock registry 返回不同 hash，断言拒绝；断言 install 命令含 --ignore-scripts。
- 置信度：中高（npm.cmd 行为未在 Windows 实测）。

#### R04-23【确认真 bug】内置 skill 每次启动强制 Update+Approve，覆盖用户拒绝；同 id 用户 skill 被顶替

- 文件：`internal/compose/builtin_skills.go:13-48`（启动即 Update 并 Approve，仅 enabled 开关保留用户选择）。
- 触发：用户在 UI 拒绝 workflow-api 后重启；或用户自建 id 同为 workflow-api 的 skill。
- 影响：拒绝被静默撤销（批准状态），与"批准+启用才可用"的企业流宣称冲突；用户 skill 内容被内置版覆盖。
- 最小修复：仅首次注册自动批准；已存在且被拒绝/内容为用户版时不覆盖，升级走 needs_review 或明确提示。
- 回归测试：拒绝后重启（重新 seed）断言状态仍为 rejected。
- 置信度：高。

#### R04-24【确认真 bug】notify：发送失败也消耗冷却且调用方吞错；Telegram wake 配置了却未接线

- 文件：`internal/notify/notify.go:136-159`（lastSent 在发送前记录，sender 失败同样进冷却；`lastSent` 无界增长）；调用方普遍 `_, _ = Publish(...)`（`compose/background.go:300-305` 等）；`notify.telegram_wake` 配置存在（`config.go:129,332`）但全仓无 Wake 接线；Telegram 文本超 4096 字符直接被拒、无截断（`notify.go:207-217`）。
- 影响：关键告警（自愈失败/备份失败）发送失败后 5 分钟内同类被吞且无人知晓；用户开 telegram_wake 以为生效，实际无入口。
- 最小修复：发送成功才记冷却（或失败短冷却重试一次）；Publish 错误至少落日志；wake 未接线前配置校验报错或 UI 标注未实现；文本截断到 4096。
- 回归测试：sender 先失败后成功，断言第二次 Publish 不被冷却吞。
- 置信度：高。

#### R04-25【确认真 bug】config 校验漏洞：dsh.profile=".." 合法、URL 带 query/fragment 合法、listen 端口 0 合法

- 文件：`internal/config/config.go:758-768`（validID 允许 "."、".."，而 `dsh.go:160-164` 直接 Join profiles/<profile>，".." 逃出 profile 根）；`config.go:727-742`（validateHTTPURL 不拒 query/fragment，后续拼 `/chat/completions` 形成错误 URL；provider settings 同型 `settings.go:30-53`）；`config.go:538-541`（端口 0 通过，实际随机端口与 UI 宣称不一致）。
- 影响：profile 写到预期目录外；模型/搜索/embedding URL 静默拼错；启动端口漂移。
- 最小修复：validID 拒绝纯点串；URL 拒绝 RawQuery/Fragment；端口下限 1。
- 回归测试：三组非法配置断言 Validate 报错。
- 置信度：高。

### P3

#### R04-26【确认真 bug】一串"小泄漏/小假象"：discovery 空结果不缓存、ACP 文本静默截断、session builder 泄漏

- 文件：`internal/acp/discover.go:266-301`（包管理器 bin 查询无结果时 mgrCache 仍 nil，每次 discovery 重跑 npm/pnpm/yarn 查询，每项最长 4 秒）；`internal/acp/acp.go:1040-1048`（session/thought builder 256KiB 后静默丢 chunk，Result 无 truncated 标记，长输出被当完整）；`acp.go:592-603`（session/new 成功后 set_config_option 失败不删 builder）。
- 影响：dsh 未装时状态接口反复秒级延迟；子 agent 长结论被截断无提示；反复失败积累内存。
- 最小修复：缓存空结果（带 TTL）；Result 加 Truncated 标记并在信封中透出；失败路径删 builder。
- 回归测试：各一（discovery 计数、超长 chunk 断言标记、失败后 builder 表为空）。
- 置信度：高。

#### R04-27【确认真 bug】provider 细节：非流式 JSON 前空白/BOM 识别失败、Chat 丢弃 partial、Probe 假 reachable

- 文件：`internal/provider/provider.go:301-319` 与 `conversation.go:328-373`（只 Peek 首字节判 `{`，注释说有服务发 leading whitespace 却没跳过，JSON 行被 SSE scanner 忽略后变 empty content 无意义重试）；`provider.go:273-276`（Chat 出错丢弃已收 partial，与 ChatConversation 保留最长 partial 不一致）；`provider.go:476-487`（/models 返回 200 但 JSON 无效/列表为空仍 reachable=true，TestConnection 可能报成功）。
- 最小修复：跳过空白/BOM 再判；Chat 与 conversation 统一 partial 语义；Probe 要求解析出至少一个模型才算 OK（或区分 reachable/configured 两级状态并在 UI 透出）。
- 回归测试：三组 mock 响应各一。
- 置信度：高。

#### R04-28【确认真 bug】对话流式 O(n²) 字符计数与 reasoning 上限不严

- 文件：`internal/provider/conversation.go:413-441`（每个 delta 都 `len([]rune(全文))` 反复复制扫描；reasoning 写入前检查，单个大 delta 可越界；正文与 reasoning 各可近 64MiB）。
- 影响：长思考时 CPU/内存压力显著，与本地模型抢资源。
- 最小修复：增量计数 rune 数；写入后截断到上限。
- 回归测试：构造多 delta 流断言计数正确且不越界（性能用 benchmark 防回归）。
- 置信度：高。

#### R04-29【确认真 bug】embedding 降级不诚实：不查 HTTP status、Wiki 不生成向量、换模型旧向量不重建

- 文件：`internal/knowledge/knowledge.go:499-532`（embedTexts 不查 status，401/500 的 error JSON 解成空 Data 返回全 nil vecs 且 err=nil）；`knowledge.go:585-589`（WikiPut 新 chunks 不生成 Vec，Wiki 不参与 embedding 融合）；维度变化时 cosine 静默 0；Import 持锁做最长 60 秒 embedding（`knowledge.go:350-360`），期间 Docs/Search 全堵；Search 每次全量重算 TF/DF（`knowledge.go:411-455`）。
- 影响：用户以为 embedding 生效实际是 BM25-only 或半失效，无任何提示；大库导入/搜索卡顿。
- 最小修复：查 status 并把降级状态透出到导入结果/状态接口；WikiPut 补向量；记录 embedding 模型指纹，变化时提示重建；embedding 移出锁。
- 回归测试：mock embeddings 返回 401，断言导入结果标注降级。
- 置信度：高。

#### R04-30【设计权衡】记忆 Inject token 估算系统性低估；symlink 可把记忆目录外文件注入

- 文件：`internal/memory/inject.go:23-43`（一个 ASCII word 不论多长估 1.3 tokens，长 URL/hash/代码标识符低估，预算只是估算预算）；`inject.go:64-68`（按 index 路径直接 ReadFile，projects/workflows 下 symlink 的 .md 可指向目录外）。
- 说明：主路径隔离已确认无误（见 §3），此条仅估算精度与本地自放文件场景，威胁模型弱。
- 最小修复：按字符数给下限估算；Reindex/Inject 做 EvalSymlinks 后校验仍在记忆根内。
- 回归测试：长无空格文本断言估算不低于字符下限；symlink 指向外部断言不注入。
- 置信度：高。

#### R04-31【确认真 bug】skill hash 未覆盖 description/dependencies 等行为相关字段

- 文件：`internal/skill/skill.go:134-144`（hash 只含 content/version/capabilities/permissions，不含 id/name/description/dependencies/source）。
- 影响：description 决定触发条件、dependencies 决定依赖，改这两项不触发复审，与"变更即复审"宣称有缺口。
- 最小修复：hash 纳入全部 manifest 字段。
- 回归测试：只改 description 断言状态变 needs_review。
- 置信度：高。

#### R04-32【确认真 bug】浏览器其余：下载上限非实时强制、profile symlink 绕过日常 profile 检查、killLocked 可无限等

- 文件：`internal/browser/snapshot.go:230`（checkDownloads 只在动作后跑，大文件可在下个动作前填满磁盘；`security.go:383-410` 只处理顶层文件，quarantine 同名覆盖/失败留原地）；`internal/browser/discover.go:266-291`（profile 路径不做 EvalSymlinks，指向日常 Edge/Chrome profile 的 symlink/junction 可绕过字符串检查）；`internal/browser/manager.go:641-653`（kill 后无条件 `<-done` 且持 Manager.mu，进程杀不掉则所有浏览器操作永久阻塞）；`manager.go:513-520` CDP 端口先占后放的 TOCTOU；`manager.go:179-186` executable 热设置锁不一致且不重启现实例。
- 最小修复：下载目录轮询/配额实时检查；profile EvalSymlinks 后再判；kill 等待加超时并释放锁；端口用 DevToolsActivePort 为准。
- 回归测试：symlink profile 断言拒绝；kill 不返回的 fake 断言操作超时而非挂死。
- 置信度：高（TOCTOU 为低概率）。

#### R04-33【确认真 bug】通用 daemon Supervisor 竞态（当前无生产调用，属死代码风险）；Unix 延迟 SIGKILL 的 PGID 复用

- 文件：`internal/daemon/daemon.go:92-164`（子进程刚 Start 未置 running 时 StopAll 可漏杀；backoff 睡眠后不查 stopping 可重新 spawn）——全仓仅测试调用 `NewSupervisor`，生产未用；`internal/daemon/proc_unix.go:17-27`（SIGTERM 进程组 2 秒后无条件对 -pid SIGKILL，PGID 被复用时误杀无关进程组）。
- 最小修复：删死代码或修竞态并标注未启用；延迟 SIGKILL 前确认进程组仍属原进程（或用 pidfd）。
- 回归测试：若保留则补 StopAll 时序测试。
- 置信度：高（死代码判断基于全仓 rg）。

#### R04-34【高度疑似】模型目录自愈重启整个 dsh，模型名打错也触发，可能误伤在途会话

- 文件：`internal/acp/acp.go:542-563`（新 session 遇 model_option_unknown 即调 restart hook，不区分"目录过期"与"模型名写错"）。
- 影响：打错模型名导致 dsh 全量重启；在途其他 session 被 fail（受租约串行约束时概率低，但 chat task mode/多 session 场景存在）。
- 最小修复：先比对目标模型是否在新目录中、且无在途 Prompt 时才重启；打错名直接报错不重启。
- 回归测试：fake ACP 返回 unknown 且目录无此模型，断言不重启。
- 置信度：中。

## 3. 查过但确认没问题的关键点

- **max_tokens 默认不限制未被违反**：请求体 `omitempty`，`MaxOut<=0` 不传（`provider` 请求构造与 `conversation.go:244`）；`TestConnection` 用 maxOut=1 是有意 ping；`RequestTimeoutMs` 是 idle 超时不是总时限，持续流式不被杀（已有测试 `IdleTimeoutDoesNotKillLongStream`）。
- **reasoning_content 分离**：对话路径 reasoning 与正文分开捕获、空回复有关思考重试（测试 `ChatConversationEmptyContentRetriesThinkingOff`、`ChatEmptyContentRetriesNoThink`）。
- **记忆不串一次性子 agent**：dispatch 明确不注入长期记忆（`compose/handlers_dispatch.go:18-20`），llm 节点不注入（`handlers.go:359-361`），chat task mode 不注入对话历史（`api/chat.go:129-131`）；显式 memory 节点读记忆是用户主动行为（`handlers.go:864-873`），不算串话。
- **浏览器工具名对齐**：`Tools()` 11 个工具与 `ExecuteTool` case 一一对应，未发现名称漂移；profile 隔离有绝对路径 + 日常 profile 拒绝 + sentinel（symlink 例外见 R04-32）；导航初始 URL 策略含 fake-IP 放行、私网拦截、allowlist（测试齐全）。
- **zip 导入前半程扎实**：内存解压、zip-slip/symlink/重复路径/压缩比/大小上限、清单歧义报错、预览不落盘（`api/capabilities_zip.go:72-268`）；问题只在批准后不复核（R04-03）。
- **customnode 持久化**：损坏不自动清空、tmp+rename+fsync、0600（`customnode.go:580-653`），是全仓正确范式；code/http 委托的审批与 SSRF（dial 时复检、重定向复检、Proxy=nil，`handlers_dify.go:1270-1415`）本身扎实，问题在 code 进程回收（R04-06）与 snapshot 信任（R04-17）。
- **watchdog 保护名单**：GuardKill 拒 self/parent/PID≤1/空名/保护名子串匹配，fail-closed（`watchdog.go:477-515`，测试 `TestGuardKillProtected`）；但注意 GuardKill 在 watchdog 包外无生产调用方，实际杀进程路径（浏览器 taskkill、ACP Kill）并不经过它——保护名单目前更多是声明而非强制，建议接线或删宣称。
- **config fail-closed 主干**：未知键/重复键/类型错误即报错，max_llm_jobs 强制 1，approval on_timeout 禁 auto-approve，dsh 版本钉死，密钥只存 env 名、Summary 脱敏（测试 `ValidateFailClosed`、`SummaryRedactsKey`）。
- **backup 恢复前验证**：manifest 路径校验、hash 全量复核、pre-restore 快照、失败 rollback（`backup.go:352-399`，测试覆盖篡改拒绝与路径逃逸）；问题在源清单完整性与恢复对齐（R04-16）。
- **notify 脱敏与 wake 白名单**：Redact 覆盖 token 形态、Telegram 错误不带 URL/token、Wake 鉴权先于解析且空 allowlist 全拒（`notify.go:169-241`、`telegram_wake.go:48-99`）；问题在接线与冷却语义（R04-24）。
- **dsh 缺失降级**：OpenCore 不因 dsh 缺失失败，dispatch 返回结构化 dsh_not_found（测试 `CoreMissingDSHStructuredFailure`）；collab-mcp 子进程不递归拉 dsh（`supervisor.go:167-168`）。

## 4. 未能核实项

- **Windows 真机行为**（HANDOVER §8 未验证区）：Job Object 缺失的实际孤儿情况（R04-08）、npm.cmd 直接 exec（R04-22）、taskkill 树杀完整性、bat/exe 启动与单实例锁表现——均需真机。
- **dsh 真实行为**：session/cancel 的实际确认延迟（R04-01 的 5 秒是否够）、模型目录过期时 restart 的真实影响面（R04-34）、patch 半写时 dsh 的报错形态。
- **用户模型端点**：按任务约束未连接；SSE 是否发 `[DONE]`/finish_reason、reasoning_content 形态、空回复频率均按代码与 HANDOVER 推断（R04-07 的兼容开关需以真实端点为准）。
- **审批 UI 展示完整性**：R04-17 中 code/http 审批卡是否展示完整代码/URL，属前端范围未核实。
- **embedding 服务端行为**：维度/批量上限/错误格式未实测（R04-29）。
- **并发竞态类发现**（R04-10/13/15/20）为静态分析结论，未跑 `-race` 或压力复现；建议修复时以所列回归测试为准。
- 本报告未跑全量构建/测试（任务约束），已有测试引用均为阅读确认其存在与覆盖意图，未验证其当前是否通过。
