# P2 复核报告（core + runtime，2026-12-29）

范围：`2026-12-29-01-core-workflow-lease.md` P2-1~10 与
`2026-12-29-04-runtime-provider-acp.md` R04-09~25，共 27 条。
对照 v0.30（含同日补丁）当前代码逐条核实，只读未改代码。

**汇总：仍存在真 bug 21 条**（P2-1、2、3、4、5、6、8、10；
R04-09、10、11、12、13、14、15、16、17、19、21、23、24，
其中 P2-1/3/10、R04-19/21 为部分已修、残留子项）；
**已修 3 条**（P2-7、R04-20、R04-25）；
**不是 bug / 影响极小 3 条**（P2-9、R04-18、R04-22）。

优先建议：P2-4（工作流假死无入口）、P2-1/P2-6（假成功推进下游）、
P2-2（分支串话）、R04-14（cwd 代码执行入口）、R04-09（ACP 写卡死全局）。

---

## Core（01）仍存在真 bug

### P2-1 condition_loop 达 max_iterations 仍报 ok（已收窄）
- 证据：子图 unknown/cancelled 已转失败（`internal/compose/handlers_loop.go:797-822`）；
  但达上限只设 `stopped="max_iterations"`（:802-803），失败判定不含它，最终返回 OK（:827）；
  condMode 下子图 failed 继续轮（:793），到上限同样报 ok。
- 触发：until 条件永不满足，或 condMode 下子图轮轮失败。
- 修法：until 未满足达上限 → failed（error_code=condition_not_met）；
  while 跑满语义明示；最后一轮 failed 不报 ok。

### P2-2 _upstream / prompt_stack 注入全部已成功节点（串话）
- 证据：`internal/scheduler/scheduler.go:925-930` upstream=全部 succeeded；
  `internal/compose/handlers.go:1516-1537` 按节点表顺序收集全部 prompt_stack/summary；
  去重按文本（`handlers_time_prompt.go:218-230`）；loop 子图同样
  （`internal/workflow/executor.go:378,606-635`）。
- 触发：双独立分支，一条含 prompt/敏感中间结果，另一条 llm 后跑。
- 修法：只注入传递祖先（DependsOn+BindingRefs 闭包），按拓扑序，去重按节点 id。

### P2-3 资源门（主漏已修，残留零值全堵）
- 已修：isModelNodeType 已含 classifier/extractor/loop/custom prompt
  （`internal/scheduler/scheduler.go:369-382,820-844`）。
- 残留：`internal/compose/compose.go:538-546` dispatchGate 采样出错时零值
  Decision 全堵且原因空白；后台采样出错静默（`background.go:365-392`）；
  loop 中途转 danger 内层不复检。
- 修法：采样失败明确 fail-open/closed 并带原因+日志节流；loop 每轮复检 gate。

### P2-4 恢复只看最近 200 个工作流
- 证据：`internal/scheduler/scheduler.go:518` ListWorkflows(200) 后筛非终态；
  `internal/state/store.go:254-265` 按 updated_at 排序无状态过滤；
  任务审批同样只扫 pending 前 200（`internal/task/service.go:522`）。
- 触发：历史工作流 >200 后重启，旧 awaiting/paused 排在 200 名外。
- 影响：Approve/Cancel 报 unknown workflow，DB 仍非终态，假死只能改 DB。
- 修法：store 加按状态全量查询；审批决定按 task_id 直接查。

### P2-5 审批 500 截断只截文件；JSON 损坏静默清零
- 证据：`internal/compose/stores.go:272-286` 写文件截 last-500 但 map 不删；
  open 出错静默空表（:260-269）；skills :66、mcp :176、cron
  `background.go:438` 同样忽略损坏，无 corrupt 备份/日志。
- 触发：审批 >500 后重启；approvals/skills/mcp/cron JSON 损坏。
- 修法：截断同步删 map 且永不截 pending；损坏文件改名 `.corrupt-<ts>` 备份+日志。

### P2-6 aggregator/end 只连线无绑定时顶层聚合为空还报 ok
- 证据：`internal/compose/handlers_dify.go:801,828,846-848` 只合并 public inputs，
  为空也 OK；end 同理（:233,255）；loop 子图有依赖收集兜底
  （`internal/workflow/executor.go:640-668`），顶层 nodeExecutor 没有。
- 触发：画布 A→aggregator→end 只连线不写绑定。
- 修法：顶层与 executor 共用依赖收集逻辑。

### P2-8 Scheduler.Submit 重复 ID 竞态
- 证据：`internal/scheduler/scheduler.go:263-279` 查 dup 后解锁再 register，
  registerLocked 无条件覆盖+append 队列（:463-464）；cron ID 秒级
  （`internal/compose/background.go:552`）。
- 触发：同 ID 并发 Submit（cron 同秒、agent 重提且第一次还在跑）。
- 影响：节点重演、副作用重复。
- 修法：同一临界区复查 dup；cron ID 加随机后缀。

### P2-10 跨进程迁移非 CAS（已收窄）
- 仍真：`internal/storage/entities.go:66-86` CreateTask 先查后插、锁仅进程内，
  daemon 与 collab-mcp 双进程同幂等键并发一方撞唯一索引拿原始错误。
- 已不可达：state 两处无谓词 UPDATE（`internal/state/store.go:325-333,444-473`）
  当前只有 daemon 打开 state 库，属双 daemon 潜在隐患。
- 修法：CreateTask 用 ON CONFLICT DO NOTHING 后回查；state UPDATE 加 status 谓词。

## Core 已修 / 影响极小
- P2-7【已修】子图未知边报错（`handlers_loop.go:191-198`），clone 深拷贝（:467-487）。
- P2-9【影响极小】租约无公平队列仍在（`internal/lease/lease.go:101-115`），
  但 chat 用户优先、串行未破，属可接受取舍。

---

## Runtime（04）仍存在真 bug

### R04-09 ACP stdin 写入持锁无超时
- 证据：`internal/acp/acp.go:959-960` callLocked 持 c.mu 写 stdin；notify 同样（:982-991）；
  Running/PID/SetModel/Close 全抢同一把锁。
- 触发：大 prompt 填满 pipe 且 dsh 不读。影响：Cancel/Close 全堵，杀进程路径进不去。
- 修法：照 MCP writeWithDeadline（`internal/mcp/mcp.go:612-637`）加 deadline+超时杀进程树。

### R04-10 dsh supervisor 三子问题
- 证据：Stop 等 8 秒返回（`internal/daemon/supervisor.go:199-219`），loop 内
  version 检查 15 秒（:343）、proc.Start 60 秒（:364），Relaunch 立即 Start（:303-315）
  新旧 loop 并行；restarts 健康运行不清零（:369,401）；Status 持锁 discovery（:480-486）。
- 修法：loop 代次号、Stop 等旧 loop 真退出；运行超阈值清零 restarts；discovery 移出锁缓存。

### R04-11 collab-mcp 子进程抹掉用户 MCP 挂载
- 证据：`internal/daemon/core.go:121` OpenCoreWithMount 写 profile 不带 extraMCP；
  防抹逻辑只保 model（`internal/daemon/dsh.go:196-211`）；collab 入口同样走它
  （`cmd/agent/main.go:382`）。
- 影响：挂载时有时无。修法：子进程不重写 patch，或合并保留 extra mounts。

### R04-12 UI API key 不同步给 dsh、同步失败仍报成功
- 证据：`internal/api/settings.go:102-112` 只传 URL/模型、错误仅 log 仍 ok:true；
  dsh env 无 key 给 placeholder（`internal/daemon/core.go:142-146`）。
- 影响：云端点子 agent 401 且无从定位。修法：key 经 env 注入；失败响应带 warning。

### R04-13 配置热刷新无锁 + patch 非原子写
- 证据：Core 无 mutex（`internal/daemon/core.go:24-42,274-307`）；
  patch os.WriteFile 截断重写（`internal/daemon/dsh.go:212`）；
  syncCapabilitiesToDSH 无单飞锁、含 RemoveAll（`capability_sync.go:114-199`）。
- 修法：Core mutex 串行化；patch tmp+rename；sync 单飞锁。

### R04-14 dsh 发现执行 cwd 下候选程序
- 证据：`internal/acp/discover.go:126-137` 候选含 cwd 下 node_modules/.bin 等相对路径，
  排在包管理器全局 bin 之前。
- 触发：在含预置假 dsh 的目录启动 Lever。影响：本地代码执行入口。
- 修法：候选只用绝对路径，删 cwd 相对候选。

### R04-15 浏览器下载回调竞态 + 关窗自愈误判
- 证据：`internal/browser/manager.go:265-269` 回调改 log slice 未持锁，
  在 CDP readLoop 执行（`internal/browser/cdp.go:75-77`）；
  found 在 Unmarshal 前求值（manager.go:223），target 全关判健康；
  Status 只看 cdp!=nil（:550-556）。
- 修法：回调加锁/串行队列；found 初始 false；Status 结合进程存活。

### R04-16 备份/恢复完整性（WAL 子项已不成立）
- DB 已用 journal_mode(DELETE)（`internal/state/store.go:110`），无 WAL 问题；
  但源清单缺 capabilities managed/recipes（`internal/compose/compose.go:272-282`）；
  apply 不删多余文件（`internal/backup/backup.go:401-425`）；恢复不重载内存；
  prune 可删正在恢复的最旧 pre-restore 快照（backup.go:386,427-451）。
- 修法：补齐源清单+checkpoint；恢复全量对齐并触发重启/重载；prune 豁免恢复中 id。

### R04-17 自定义节点 snapshot hash 可省略可自算
- 证据：`internal/compose/handlers_custom.go:35-40` 仅 hash 非空才比对；
  导入同样（`internal/api/convert.go:268-276`）；无密钥 sha256 可自算。
- 影响："hash-pinned"只防手滑。修法：hash 缺失即拒绝，或降级宣称+审批卡展示全文。

### R04-19 MCP 读/写无界（主体已修，残留 getProc 持锁）
- 已修：8MiB 行上限（`internal/mcp/mcp.go:576-597`）、写 deadline（:612-637）。
- 残留：getProc 持 Manager.mu 做最长 30 秒 initialize（:460-524），其他操作全堵。
- 修法：initialize 移出 Manager.mu，per-server 锁。

### R04-21 启动假成功（bind 已修，profile 残留）
- 已修：先 Listen 成功才打印已启动（`cmd/agent/main.go:227-263`）。
- 残留：WriteDSHProfile 失败仅 Warn 继续拉起 dsh（`internal/daemon/core.go:121-126`）。
- 修法：profile 失败 dsh 状态 degraded 且不拉起，或状态页红字。

### R04-23 内置 skill 每次启动强制 Update+Approve
- 证据：`internal/compose/builtin_skills.go:33-45` 已存在也无条件 Update+Approve。
- 影响：用户拒绝被静默撤销；同 id 用户 skill 被覆盖。
- 修法：仅首次自动批准；被拒绝/用户版不覆盖。

### R04-24 notify 失败消耗冷却、wake 未接线、超长文本
- 证据：lastSent 发送前记录（`internal/notify/notify.go:141-147`），失败进 5 分钟冷却；
  调用方吞错；telegram_wake 配置存在无接线；Telegram 文本无 4096 截断（:207-217）。
- 修法：成功才记冷却；错误落日志；wake 未接线前校验报错；文本截断。

## Runtime 已修 / 影响极小
- R04-18【影响极小】provider 重试有界（最多 3 次+退避），任意 400 plain retry 只多发一次。
- R04-20【已修】单实例锁已改 OS 文件锁（`internal/state/lock.go:41` 等）。
- R04-22【影响极小】dsh 下载同源 hash/npm scripts 仍在，但 HTTPS 官方源+版本钉死+用户确认。
- R04-25【已修】config 校验三处全修（端口下限、URL 拒 query/fragment、validID 拒纯点串）。
