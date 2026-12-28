# Lever 审查报告 01：核心调度 / 工作流 / 租约

- 日期：2026-12-29
- 审查人：审查 agent 1（只读审查，未改任何代码/配置，未跑全量构建/测试）
- 基线：`HANDOVER.md`（v0.26，功能同 v0.25）
- 结论速览：**P0 2 条、P1 9 条、P2 10 条、P3 6 条，共 27 条。**
  最危险的三条：① 任务在 planning 等租约超过 TTL 会被回收逻辑误标 unknown；
  ② zombie 执行器未停就释放租约/派下一个，单模型串行与副作用不确定性同时被破；
  ③ llm 节点取消/超时不取消其子任务，孤儿子 agent 继续持有模型并可能写文件。

## 审查范围与方法

范围：`internal/scheduler/`、`internal/lease/`、`internal/workflow/`、
`internal/compose/`、`internal/queue/`、`internal/resource/`、`internal/task/`、
`internal/state/`、`internal/storage/`、`internal/obs/`、`internal/watchdog/`，
及 `internal/api/` 中调用上述模块的入口（只看调用关系，不深审 API 安全）。

方法：逐文件通读非测试代码；对每条疑似问题先查已有防护（状态机 CAS、租约心跳、
审批挂起、恢复逻辑、信封校验）与已有测试名/断言再下结论；用 `rg` 核对调用方
（如 compose 如何装配 Executor、API 如何 buildWorkflow、daemon 如何设 TTL/心跳）。
严重度：P0=正常使用即可破硬规则/丢任务/重复副作用；P1=常见路径真 bug；
P2=特定条件触发或语义不一致；P3=边缘/可观测性/健壮性。
每条标注分类：确认真 bug / 高度疑似 / 设计权衡（已实现且有测试背书、但与硬规则冲突）。

---

## 发现清单（按严重度）

### P0-1 planning 等租约超过 TTL，任务被自己的回收逻辑误标 unknown【确认真 bug】

- 位置：`internal/task/service.go:501-512`（先 queued→planning，再阻塞等租约）、
  `internal/task/service.go:463-467`（pollStore 每 300ms 回收）、
  `internal/storage/entities.go:205-212`（RecoverInterrupted 含 planning）、
  心跳 goroutine 在 `internal/task/service.go:554` 才启动（running 之后）。
- 证据：任务被 claim 为 planning 后在 `lease.Acquire` 阻塞；此期间无人 TouchTask，
  `updated_at` 不刷新。pollStore 以 `now-TTL`（默认 60s）为 staleBefore 回收
  planning/running。等租约期间任务既不是死进程、也不是已执行，却被标 unknown。
- 触发：对话中心长生成（chat 持租约 >60s，本地模型长输出很常见）或 collab 进程
  任务持租约时，用户/工作流派发一个子任务；任务进 planning 等租约，60s 后被标
  unknown；租约释放后 executeOne 拿租约、planning→running CAS 失败，任务以
  state_transition_failed 收尾（或停在 unknown 等人工），从未执行。
- 影响：正常排队被误杀，违反「排队不执行/终态必释放」预期；用户看到 unknown
  会以为副作用不确定，实际什么都没跑。
- 最小修复：等租约期间周期 TouchTask（planning 心跳），或 RecoverInterrupted
  只回收 running、planning 改为回 queued；二者取一并写明语义。推荐前者+后者兜底。
- 回归测试：fake lease 阻塞 2×TTL，断言任务仍 planning 且最终正常执行；
  另测真死进程 planning（无心跳）仍被回收。
- 置信度：高（代码路径闭合，默认 TTL/心跳见 daemon/core.go:87,161-162 与 config 默认 60s/10s）。

### P0-2 zombie 执行器未确认停止就释放租约并派下一个【设计权衡，与硬规则冲突】

- 位置：`internal/task/service.go:588-640,754`（grace 后 zombie→failed，
  finish 释放租约，Run 循环继续）；`internal/scheduler/scheduler.go:763-825,862-870`
  （zombie 后 applyResult，step 继续派其他工作流节点）；
  已有测试 `internal/task/failure_visibility_test.go:79-94` 明确断言此行为。
- 证据：executor 忽略 ctx 超过 grace（task 30s / scheduler 5s）后，系统不等其
  真正返回：task 标 failed（非 unknown）并释放模型租约，下一任务立即 acquire；
  scheduler 对 read_only 标 failed、副作用节点标 unknown 暂停本工作流，但其他
  工作流节点照常派发。原 goroutine 仍在跑，可能继续调用模型/写文件。
- 触发：dsh/模型卡死、工具进程不响应取消、handler 死循环后用户取消或节点超时。
- 影响：两个会话同时打单模型（破串行租约硬规则）；zombie 的迟到副作用与
  下一任务/重试并发，重复写、互相覆盖；task 标 failed 而非 unknown，下游/
  用户会以为可安全重试。
- 最小修复：zombie 后租约不释放给新模型工作，直到原 goroutine 真返回
  （单独 goroutine 等 resCh 后再 Release）；task 状态改 unknown；
  scheduler 至少对模型节点 zombie 全局暂停模型派发。UI 可先显示
  executor_unresponsive，但不能假装已停。
- 回归测试：executor 忽略 ctx 阻塞，取消后断言第二任务在原 executor 返回前
  不 acquire 租约、不进 running；原返回后租约才转移，状态 unknown。
- 置信度：高。

### P1-1 llm 节点取消/超时不取消其子任务，孤儿子 agent 继续跑【确认真 bug】

- 位置：`internal/compose/handlers.go:386-405`（llmViaTask Submit 后 Wait，
  ctx 结束直接 return ctx.Err()，无 Cancel）；对照
  `internal/compose/handlers_dispatch.go:148-152`（dispatch 有 Cancel）。
- 证据：llmViaTask 的 Wait(ctx) 因节点超时/工作流取消返回后，handler 返回错误，
  scheduler 标记节点 cancelled/failed 并继续；但 storage 里的 task 仍
  queued/planning/running，task service 会继续执行它、持租约、可能写文件。
- 触发：llm 节点设 timeout_ms 到期，或用户取消含 llm 节点的工作流（dsh 路径）。
- 影响：取消语义失效；孤儿任务与后续节点并发（非模型节点直接并发，模型节点
  在租约后排队但仍会执行已取消的工作）；结果无人接收，副作用照发生。
- 最小修复：Wait 出错且 ctx.Err()!=nil 时 `_ = Tasks.Cancel(t.ID)`，与 dispatch 对齐；
  若任务已 waiting_approval 一并取消其审批卡。
- 回归测试：fake task service 记录 Cancel；llm handler ctx 取消后断言 Cancel 被调用一次。
- 置信度：高。

### P1-2 dispatch 节点审批重跑新建任务，旧 waiting_approval 任务成孤儿【确认真 bug】

- 位置：`internal/compose/handlers_dispatch.go:116-145`（故意无 IdempotencyKey，
  每次 Submit 新任务；仅当本次执行已带 approved 时才 Approve 同一任务再 Wait）。
- 证据：正常审批流是第一次执行未 approved→子任务 waiting_approval→handler
  返回 needs_approval→scheduler 挂起节点→人工批准→节点重执行（config.approved=true）
  →dispatch 再次 Submit 一个**新**任务并执行；旧任务仍 waiting_approval，
  其审批卡还在，之后若有人在任务审批中心批准旧卡，旧子 agent 会再跑一遍。
- 触发：dispatch 节点角色权限高于 AutoMaxLevel（如 operator/coder 需审批）且人工批准。
- 影响：孤儿审批卡长期挂着；误批旧卡导致重复副作用；任务中心出现两个同目标任务，
  一新一旧，状态不一致。llmViaTask 用幂等键复用同一任务，dispatch 与之不一致。
- 最小修复：dispatch 也用稳定幂等键（workflow+node+objective hash，loop 轮次
  纳入 _iteration/_item hash 保持轮间隔离），重跑时复用并 Approve 旧任务；
  或重跑前 Cancel 旧 waiting 任务并关其审批卡。
- 回归测试：fake svc 两次执行（未批→已批）断言只 Submit 一次、第二次 Approve 同 id；
  loop 两轮断言仍是两个不同任务。
- 置信度：高。

### P1-3 仅靠 {{node.output}} 绑定、无 depends_on/连线时，调度器不认依赖且未解析绑定被静默保留【确认真 bug】

- 位置：`internal/scheduler/scheduler.go:1305-1334`（nextDispatchable 只看 DependsOn）、
  `internal/compose/handlers.go:193-216`（resolveString 查不到绑定原样返回字面量）、
  对照 `internal/workflow/dag.go:49-58`（Executor 的 Dependencies 含 BindingRefs，
  且 `executor.go` 绑定失败会报错）。API 入口 `internal/api/convert.go:318-390`
  buildWorkflow 只用 edges 补 DependsOn，不把 binding refs 补进 DependsOn，
  但 Validate 却按 binding refs 查环——校验与调度口径不一致。
- 触发：agent/API 提交节点 B 的 inputs 写 `{{A.output}}` 但没写 depends_on 也没连线
  （workflow_api_skill.md:61 只教写 inputs 引用）；或 A 在审批挂起/失败时 B 先跑。
- 影响：B 可能在 A 之前/失败后执行，拿到字面量 `{{A.output}}` 当 prompt/路径，
  还可能以 ok 收尾，错误被吞。画布连线路径不受影响，故真机不易发现。
- 最小修复：buildWorkflow/Submit 时把 BindingRefs 合并进 DependsOn；
  compose resolveBindings 查不到绑定时返回错误信封（与 workflow executor 对齐），
  不再原样透传（param/loop 占位符需白名单区分）。
- 回归测试：无边绑定 A→B，B 排在节点表前面，断言 A 先跑且 B 收到真值；
  A 失败时 B skipped；绑定不存在节点提交即报错。
- 置信度：高。

### P1-4 loop 容器审批/失败后重跑从第 1 轮重来，副作用重复；Executor 幂等存储根本没接线【确认真 bug】

- 位置：`internal/compose/compose.go:296`（Executor 只设 Handlers/MaxParallel，
  Lease/Effects/Approval 均 nil）、`internal/workflow/executor.go:115-120`
  （Effects nil 时每次 Run 新建 MemorySideEffectStore，跨 Run 不共享）、
  `internal/compose/handlers_loop.go:375-490`（runLoop 每轮 Run，无 PriorResults，
  审批挂起/失败后容器重执行从 i=0 开始）。
- 证据：子图内 file_write/code/http/dispatch 等副作用节点没有持久幂等记录；
  第 3 轮等审批或失败，人工批准/修复后容器节点重跑，前 2 轮全部重演。
  dispatch 每轮新任务（设计如此），llm 靠 task 幂等键部分兜底，但文件/代码/
  HTTP 副作用无兜底。HANDOVER 称 P1-09 幂等/断点续跑，实际装配未接。
- 触发：loop/each 处理文件列表，中途审批/失败后批准重跑；或容器节点被
  scheduler 重执行（审批流）。
- 影响：重复移动/覆盖文件、重复外部请求、重复派子 agent 烧模型时间。
- 最小修复：给 Executor 接持久 SideEffectStore（storage 实现）并在 compose
  装配；runLoop 保存每轮 PriorResults/已完成轮次，恢复时跳过已完成轮；
  至少对副作用子图在审批前一次性预检（已有 checkSubgraphPolicy）之外，
  记录轮次进度到节点 run 的 output 并在重跑时读回。
- 回归测试：3 轮 loop 第 2 轮 needs_approval，批准重跑断言第 1 轮 handler
  只调用一次；Effects Put 失败时节点不执行（见 P3-6）。
- 置信度：高。

### P1-5 workflow.Executor 取消后立即返回，goroutine 还在改结果/做副作用；modelMu 等待无视 ctx【确认真 bug】

- 位置：`internal/workflow/executor.go:190-201`（ctx 取消直接改 States 后 return，
  不等 running goroutine）、`executor.go:330-348`（nodeDone 后写 res.States/Results）、
  `executor.go:698`（modelMu.Lock() 无 ctx，节点 timeout 在等锁期间照样流逝且无法取消）。
- 证据：Run 返回 RunCancelled 后，调用方（runLoop）读 res 并继续/收尾，
  而在飞 handler 仍可完成副作用、nodeDone 仍写 res 的 map——与调用方读
  res.Results 构成 data race；等 modelMu 的模型节点在 ctx 取消后仍阻塞，
  直到前一模型节点返回才发现取消。
- 触发：loop 子图含并行/模型节点时取消工作流或容器超时（MaxParallel=1 时
  非模型节点仍有在飞 goroutine，模型节点等锁场景在子图多 llm 时出现）。
- 影响：取消后副作用照发生、结果 map 并发读写（race detector 可抓，极端
  concurrent map write fatal 又是 v0.22 那类全站 Failed to fetch）。
- 最小修复：取消时等 running==0（或 grace 后明确标 unknown 并隔离 res 拷贝）
  再返回；modelMu 改带 ctx 的信号量 channel。
- 回归测试：handler 阻塞，取消 Run，断言 Run 返回时 handler 已退出或
  res 不再被写；`go test -race` 覆盖取消路径。
- 置信度：高。

### P1-6 ACP 子 agent 瞬时失败/空回复自动重试，可能重复已发生的工具副作用【高度疑似】

- 位置：`internal/scheduler/collab.go:121-155`（attempt 0 且 empty 或
  isTransientACPError 时新会话重试一次）。
- 证据：重试判据只看错误码/空文本，不区分「模型还没干活就断」与「已用工具
  写完文件、回包时 tunnel 524/dsh_exit」。后者新会话会把整个目标重做一遍。
  子 agent 无幂等键、无副作用记录，系统无法判断第一遍做了什么。
- 触发：coder/operator 子任务写文件后 dsh 进程退出或端点 5xx；或干完活但
  最终文本为空。
- 影响：重复写/重复外部操作，与 unknown「不自动重跑」原则冲突；
  且第二遍上下文全新，可能覆盖第一遍的正确结果。
- 最小修复：仅对可证明未启动的错误重试（dsh_not_found 已走直连、连接建立前
  失败）；dsh_exit/空回复改为 failed/unknown 交人工，或先查 workspace 变更
  再决定。至少把重试限定在只读角色（researcher/reviewer/analyst/planner）。
- 回归测试：fake runTask 第一次模拟「已写文件后 dsh_exit」，断言不重试；
  只读角色瞬时失败仍重试一次。
- 置信度：中高（取决于 dsh 工具执行与错误时序，代码层无防护是确定的）。

### P1-7 单实例锁 stale 回收竞态：两个 daemon 可同时拿到锁【确认真 bug】

- 位置：`internal/state/lock.go:36-76`。
- 证据：O_EXCL 创建后才写 pid。并发启动时 B 可能在 A 写 pid 前读到空文件，
  pid 解析失败被当 stale，B 删除 A 的锁文件并自建；或 A/B 都读到旧 stale pid，
  A 先删旧建新写 pid，B 再无条件 `os.Remove(path)` 删掉 A 的新锁并自建。
  注释称 O_EXCL 仲裁，但 Remove 不校验文件是否还是刚才读到的那一个。
- 触发：自愈启动器重启与手动启动重叠、双击两次 start-lever.bat（main.go 有
  15s 等待重试，反而放大竞态窗口内的尝试次数）。
- 影响：两个 daemon 同写 state.db（正是锁要防的），调度器双派、租约靠 DB 行
  还能串行，但 workflow 节点会被两个 scheduler 重复执行。
- 最小修复：用真文件锁（flock/LockFileEx）替代 pid 文件；或回收时校验
  inode/mtime+内容未变且用 rename 原子抢占。pid 文件只作诊断。
- 回归测试：并发 50 次 AcquireInstanceLock 同目录，断言恰好一个成功；
  预置 stale 锁并发回收同断言。
- 置信度：高（竞态窗口小但启动重叠正是设计场景）。

### P1-8 timer/schedule 节点占住串行调度器，最长堵住所有工作流 7 天【设计权衡】

- 位置：`internal/compose/handlers_time_prompt.go:32-33,67-135`
  （timer 上限 24h、schedule 上限 7 天，handler 内 sleep）、
  `internal/scheduler/scheduler.go:340-380`（step 一次只派一个节点，
  executeNode 同步等 handler 返回）。
- 证据：审批挂起会让出队列，但 timer/schedule 是普通 handler 同步等待；
  它运行期间 scheduler 不派任何其他工作流的节点（模型租约是空的，任务队列
  还能跑，但所有画布工作流全停）。schedule 作为「定时触发入口」时，
  提交即冻结全部工作流直到触发时刻。
- 触发：任一工作流含 schedule 节点等明天 9 点，或 timer delay 1 小时。
- 影响：其他工作流排队不执行且无解释（节点显示 running）；用户易误判卡死。
- 最小修复：timer/schedule 改挂起语义（类似审批：节点 awaiting + 到期唤醒
  重新入队），或 scheduler 对等待型节点异步化。短期至少在 UI/事件里明示
  「等待中，阻塞调度」并给 schedule 节点默认短超时提示。
- 回归测试：工作流 A timer 5s、工作流 B 普通节点，断言 B 在 A 到期前完成。
- 置信度：高。

### P1-9 任务取消在 planning/等租约窗口被吞，取消后仍完整执行【确认真 bug】

- 位置：`internal/task/service.go:323-360`（Cancel：queued/waiting 立即迁移，
  running 靠 cancel func；planning 不在任一分支）、`service.go:501-540`
  （executeOne 等租约后不查 CancelRequested 就进 running 执行，
  fresh task 读了但只在结尾判 cancelled）。
- 证据：任务已被 claim 为 planning、等租约时用户取消：Cancel 读到 planning，
  只设 cancel_requested 标志、queue.Remove 无效、running map 里还没有
  cancel func，于是返回成功；executeOne 拿到租约后照常执行全程，
  结尾才标 cancelled 丢弃结果——副作用已发生。资源门等待期同理：
  `service.go:432-450` 出队后等 gate，取消的任务仍占队头堵住后面所有任务
  直到 gate 打开。
- 触发：租约被 chat 长占或资源 danger 时取消排队任务。
- 影响：取消语义失效、队头阻塞；与 P0-1 同窗口叠加时状态更乱。
- 最小修复：executeOne 拿租约后、执行前查 CancelRequested 并直接 cancelled；
  Cancel 对 planning 也做 CAS 迁移；gate 等待循环周期检查任务状态，
  已取消则跳过取下一个。
- 回归测试：阻塞租约→派任务→取消→释放租约，断言 executor 从未被调用；
  gate 关闭时取消队头，断言下一任务在 gate 打开后先行/队头被跳过。
- 置信度：高。

### P2-1 condition_loop 达 max_iterations/子图 unknown 仍报 ok，下游照常推进【确认真 bug】

- 位置：`internal/compose/handlers_loop.go:448-490`。
- 证据：runLoop 只把 `subgraph_failed`（且无 condMode 时）转 failed；
  condMode 下子图 failed 会继续轮，达 max 后 `stopped=max_iterations`
  仍返回 OKEnvelope；子图 RunUnknown/RunCancelled（非 ctx 取消时）同样
  不判失败，循环继续并最终 ok。until 条件始终未满足也报「完成」。
- 触发：condition_loop until contains:X，X 永不出现；或子图节点 unknown。
- 影响：下游拿到假成功继续写文件/发请求；用户看 summaries 才知没达成。
- 最小修复：max_iterations 未满足条件→failed（error_code=condition_not_met）；
  unknown/cancelled 子图立即停并透传失败/unknown 语义。
- 回归测试：until 永假断言 envelope failed；子图 unknown 断言容器不报 ok。
- 置信度：高。

### P2-2 _upstream / prompt_stack 注入全部已成功节点，无关分支串话【确认真 bug】

- 位置：`internal/compose/handlers.go:1078-1105`（upstream 是 scheduler 给的
  全部 succeeded 节点，nodeExecutor 把所有 prompt_stack 与 summary 注入）、
  `internal/scheduler/scheduler.go:695-700` 附近 upstream 构建（全部 succeeded）、
  `internal/workflow/executor.go:572-601`（loop 子图同样扫全部 prior）。
- 证据：注入范围不是「祖先/依赖」，而是「本工作流里恰好已跑完的任何节点」；
  prompt 栈还按节点表顺序而非依赖链顺序合并、按文本去重（两个相同 prompt
  节点只剩一份）。
- 触发：工作流有两条独立分支，一条含 prompt/敏感中间结果，另一条 llm 节点
  后跑；或节点表顺序与链顺序不一致。
- 影响：子 agent 上下文串话（与「一次性子 agent 全新记忆」精神冲突）、
  prompt 优先级错乱、结果不可复现（取决于哪条分支先跑完）。
- 最小修复：只注入传递祖先（DependsOn+BindingRefs 闭包）的 prompt_stack/
  summary，按拓扑序；去重按节点 id 不按文本。
- 回归测试：双分支工作流断言 llm inputs 不含无关分支 prompt/summary；
  链 A→B→llm 顺序与节点表逆序时栈序仍为 [A,B]。
- 置信度：高。

### P2-3 资源门漏掉 classifier/extractor/custom-prompt/loop 内模型节点；采样失败时零值 Decision 全堵【确认真 bug】

- 位置：`internal/scheduler/scheduler.go:654`（modelNode 只认 llm/dispatch，
  对照 `internal/workflow/workflow.go:91-104` IsModel 含 classifier/extractor/
  dispatch、custom prompt）；loop 容器 type=loop/condition_loop 也不算模型节点，
  内层 provider 直连（classifier/extractor/llmViaProvider/custom prompt）
  不经 task 队列的 gate；`internal/compose/compose.go:487-500`
  （dispatchGate：Last 为零值且 Sample 出错时 dec.AllowDispatch=false，
  以空 reasons 报 resource danger 全堵模型派发，直到后台采样成功）。
- 触发：内存 danger 时跑 classifier use_model / custom prompt / loop 内
  provider 节点；或启动时 Collect 失败（平台指标不可用）。
- 影响：资源门名义暂停、实际模型调用照跑（本地模型占满内存时雪上加霜）；
  反之采样故障时无原因全堵，排队不执行难排查。
- 最小修复：modelNode 判定复用 workflow.IsModelNode 语义（含 custom 快照
  kind、loop 子图含模型节点时按模型算或内层逐节点过 gate）；
  dispatchGate 采样失败时明确 fail-open 或 fail-closed 并带原因，不用零值。
- 回归测试：gate 关闭时 classifier/custom/loop 内 llm 不派发；
  collector 报错时 dispatchGate 返回带原因的确定结论。
- 置信度：高。

### P2-4 调度器恢复只看最近更新的 200 个工作流，老的非终态工作流永久不恢复【确认真 bug】

- 位置：`internal/scheduler/scheduler.go:401`（ListWorkflows(200)）、
  `internal/state/store.go:256-275`（ORDER BY updated_at DESC LIMIT）。
- 证据：恢复集是「最近更新 200 个」而非「全部非终态」；历史终态工作流
  超过 200 后，一个早先 awaiting_approval/paused 的工作流重启后不在
  scheduler 内存里，Approve/Cancel 报 unknown workflow，审批卡也消失，
  但 DB 里它还是非终态。任务侧同类：Approve 只查 pending approvals 前
  200 条（`internal/task/service.go:375-385`），超量时审批行不落决定。
- 触发：长期使用积累 >200 个工作流后重启，恰有旧审批挂起。
- 影响：工作流假死、无入口处理，只能改 DB。
- 最小修复：store 增加按状态过滤的 ListWorkflowsByStatus，恢复查全部
  ready/running/awaiting/paused；审批决定按 task_id 查询而非扫 pending 前 200。
- 回归测试：造 201 个终态 + 1 个旧 awaiting，重启恢复断言旧工作流可 Approve。
- 置信度：高。

### P2-5 审批存储 500 条截断只截文件不截内存；JSON 损坏静默清零【确认真 bug】

- 位置：`internal/compose/stores.go:264-290`（approvalStore.Put 写文件时
  截 last 500，但 items map 不删；open 时 readJSONFile 出错静默空表）、
  `stores.go:66,176` 与 `internal/compose/background.go:431`
  （skills/mcp/cron 同样 `_ = readJSONFile` 忽略损坏）。
- 证据：运行期内存有全部审批、文件只有 500，重启后旧 pending 审批卡消失
  （工作流还在 awaiting，scheduler PendingApprovals 能兜底一部分，
  但 engine 卡的 files/commands/hash 详情丢了）；任一 JSON 文件损坏
  （断电写一半、手动改错）启动时被当空表，下一次 save 直接覆盖，
  skill/mcp 开关与 cron 任务无声全丢且无日志。
- 触发：审批累计 >500 后重启；approvals.json/skills.json/cron.json 损坏。
- 影响：审批详情丢失、能力开关/cron 静默重置，难溯源。
- 最小修复：截断时同步删 map 且永不截 pending；readJSONFile 出错要 log
  并把损坏文件改名备份（.corrupt-<ts>）再空表启动。
- 回归测试：Put 501 条含 1 条最旧 pending，重启后 pending 仍在；
  损坏 JSON 启动后有备份文件且日志可见。
- 置信度：高。

### P2-6 aggregator/end 只连线无绑定时，scheduler 路径聚合为空还报 ok【确认真 bug】

- 位置：`internal/compose/handlers_dify.go:230-282,763-822`
  （end/aggregator 只收集 inputs 公共键）；对照
  `internal/workflow/executor.go:603-630`（loop 子图里 aggregator/end
  无绑定时按依赖收集 output）。顶层 scheduler 路径 nodeExecutor 不做此收集，
  inputs 里只有 `_upstream`（下划线键被 publicInputs 过滤）。
- 触发：画布上 A→aggregator→end 只连线、不写 {{A.output}} 绑定
  （HANDOVER 称模板/画布直载，边即数据流是用户直觉）。
- 影响：聚合结果为空 JSON、end 输出空，工作流却 completed，下游拿到空值。
- 最小修复：nodeExecutor 对 aggregator/end 做与 executor 相同的依赖收集，
  或 handler 接收 upstream 并在无公共输入时收集依赖 output。
- 回归测试：顶层工作流 A→aggregator（无绑定）断言 merged 含 A 的 output；
  与 loop 子图同图结果一致。
- 置信度：高。

### P2-7 子图未知边被静默丢弃；cloneSubgraph 浅拷贝 Config 共享 map【确认真 bug】

- 位置：`internal/compose/handlers_loop.go:183-220`（edges 的 from/to 不存在
  或自环直接 continue）、`handlers_loop.go:246-262`（clone 只换 Inputs，
  Config map 与原图共享）、`handlers_loop.go:428-439`（往 cloned Config
  写/删 approved，实际改的是原图节点 Config）。
- 证据：顶层 buildWorkflow 对未知依赖是 Validate 报错，子图却静默少一条
  依赖，节点可能提前跑/分支门丢失；approved 标记写进共享 Config 后，
  同一容器后续轮次/再次执行会带上旧 approved，checkSubgraphPolicy 的
  approved 判定与真实审批状态可能不一致。
- 触发：子图 JSON 手写/导入时边 id 写错；loop 审批后多轮运行。
- 影响：依赖语义悄悄改变；审批标记串轮。
- 最小修复：未知边/自环返回 bad_subgraph 错误；clone 深拷贝 Config
  （至少顶层 map 拷贝，嵌套 subgraph 递归或 JSON 往返）。
- 回归测试：子图含未知边断言报错；两轮 loop 第一轮 approved 注入不污染
  第二轮原图 Config。
- 置信度：高。

### P2-8 Scheduler.Submit 重复 ID 竞态可覆盖正在运行的工作流并重演节点【高度疑似】

- 位置：`internal/scheduler/scheduler.go:248-266`（查 dup 后解锁、
  CreateWorkflow、再 registerLocked 无条件覆盖 s.wfs 并 append queue）。
- 证据：两个并发 Submit 同 ID 同内容时 CreateWorkflow 幂等返回 nil，
  两者都 register，后者覆盖前者 rt 并在 queue 留重复项；若第二次 Submit
  发生在第一次运行中（同 ID 同内容），新 rt 节点全 pending，
  旧 rt 跑完后新 rt 会把全部节点再跑一遍。API 入口多为随机 ID，
  但 cron 模板 ID 是 `wf_cron_<job>_<unix秒>`（background.go:545），
  同秒重复触发/手动+定时重叠可撞；collab/agent 入口也可指定。
- 影响：节点重复执行、副作用重演；queue 重复项让 QueueDepth 虚高。
- 最小修复：register 前在同一临界区复查 dup 并拒绝/返回已有；
  cron ID 加随机后缀或纳秒。
- 回归测试：并发 Submit 同 ID 断言只有一个成功、节点只跑一遍。
- 置信度：中高（需同 ID 并发，cron 同秒是现实入口）。

### P2-9 租约 Acquire 无公平队列，chat 可反复插队饿死已 claim 的任务【设计权衡】

- 位置：`internal/lease/lease.go:103-120`（50ms 轮询抢占，无等待队列）、
  `internal/task/service.go:189-245`（chat AcquireModelLease 与任务同抢）。
- 证据：注释说 FIFO 是 queue 的事、只有队头应 Acquire；但 chat 不在任务
  队列里，每次释放瞬间 chat 与队头任务竞速，chat 连续对话时任务可被
  反复插队；多个 chat 之间也无序。叠加 P0-1，等待越久越先被误标 unknown。
- 触发：任务排队时用户在对话中心连续发消息（长生成）。
- 影响：任务饥饿、等待时间不可预期，timeline 无法证明 FIFO。
- 最小修复：lease 层加等待者 FIFO（ticket），或 chat 在有 queued/planning
  任务时排到任务之后；至少给等待任务优先权。
- 回归测试：任务先等租约、chat 后到，释放后断言任务先 acquire。
- 置信度：高（行为确定，是否算 bug 取决于产品预期，故标设计权衡）。

### P2-10 state/storage 跨进程迁移非 CAS，daemon 与 collab 进程可互相覆盖终态【高度疑似】

- 位置：`internal/state/store.go:285-310`（SetWorkflowStatus 先读后
  `UPDATE ... WHERE id=?`，无 status 谓词）、`store.go:402-450`
  （FinishNodeRun 同样先读后无谓词更新，且同状态直接 no-op 丢弃新 output）、
  `internal/storage/entities.go:66-95`（CreateTask 幂等先查后插、
  seq=MAX+1，mu 只在进程内；跨进程同幂等键会撞唯一索引返回原始约束错误
  而非已有任务，seq 可重复使 FIFO 顺序含糊）。
- 证据：storage.TransitionTask 是正确 CAS，说明跨进程竞争是已知模型
  （daemon + collab-mcp 同开一库）；但 state 侧两处迁移没跟上。
  FinishNodeRun 同状态 no-op 还会吞掉第二次的 output/error_code。
- 触发：collab 进程与 daemon 并发提交同幂等键任务；取消与完成并发迁移
  同一 workflow/node run。
- 影响：终态被覆盖（cancelled 变 completed）、回执 output 丢失、
  幂等提交报错而非复用。
- 最小修复：UPDATE 加 `AND status=?` 并查 RowsAffected；CreateTask 用
  INSERT ... ON CONFLICT(idempotency_key) DO NOTHING 后回查，seq 加唯一
  索引或用 AUTOINCREMENT 列。
- 回归测试：双 DB handle 并发迁移/同幂等键 CreateTask，断言一胜一负
  且结果一致、seq 不重复。
- 置信度：中高。

### P3-1 信封解析多处把「没说清」当成功【确认真 bug】

- 位置：`internal/scheduler/collab.go:285-313`（ParseSubAgentEnvelope：
  JSON 解析失败后任意非空纯文本都 OK，注释称短片段应失败但代码无长度/
  语义检查，「我做不到」也是 ok）、`internal/scheduler/scheduler.go:885-895`
  附近 applyResult（env.Status 为 ""/partial/succeeded 一律 succeeded）。
- 影响：子 agent 失败自述、handler 漏填 status 都变成功，下游推进。
- 最小修复：纯文本仅在明确完成语义/足够长度时 OK，否则
  subagent_bad_envelope；scheduler 只认 ok，其余未知 status 失败
  （legacy 归一化在入口做一次）。
- 回归测试：「无法完成」纯文本断言 failed；空 status 信封断言节点 failed。
- 置信度：高。

### P3-2 watchdog 队列检查永远测不到 stuck；healer 达上限后每轮刷通知【确认真 bug】

- 位置：`internal/compose/background.go:138-142`（QueueChecker 的
  oldestAge 恒返回 0）、`internal/watchdog/watchdog.go:418-470`
  （attempts 达上限/无 handler 时每轮 Heal 都 notifyFailed；
  attempts 只在 OK 时清零，Degraded 的 memory 达上限后永不再自愈直到 OK）。
- 影响：队列真卡死 watchdog 只报 degraded；通知刷屏；自愈悄悄失效。
- 最小修复：oldestAge 接 scheduler 最老非终态工作流年龄；
  notifyFailed 按组件节流（如同签名 1h 一次）；attempts 加时间窗衰减。
- 回归测试：队列深度>0 且 oldest 超阈值断言 Down；连续 5 轮达上限
  断言通知只发 1 次。
- 置信度：高。

### P3-3 cron 接受不存在的日期且 Next 暴力扫 5 年；RunDue 同步阻塞【确认真 bug】

- 位置：`internal/watchdog/cron.go:30-108,134-145,221-255`。
- 证据：`0 0 30 2 *`（2 月 30 日）Parse 通过，Next 逐分钟扫约 263 万次
  返回零值，job 永不触发但 Add 成功、UI 显示已启用；RunDue 同步执行
  全部到期 job，一个 Fn 卡住堵死所有 cron（当前 runCronJob 只是 Submit，
  风险低）；job 运行中被 Add 替换时新旧可重叠执行同 ID。
- 最小修复：Parse/Next 校验日期可达性（Next 为零即 Add 报错）；
  Next 按字段跳步而非逐分钟；RunDue 给每个 job 超时 ctx。
- 回归测试：`0 0 30 2 *` Add 应报错；`0 0 29 2 *` Next 正确且耗时有界。
- 置信度：高。

### P3-4 时间字符串比较与 DSN 路径未转义的边缘错误【高度疑似】

- 位置：`internal/storage/entities.go:411`（expires_at <= ? 字符串比较）、
  `entities.go:212`（updated_at < ?）、`internal/state/store.go:115-122` 与
  `internal/storage/storage.go:55-62`（DSN `"file:"+path` 未 URL 转义）。
- 证据：RFC3339Nano 去尾零，同一秒内 `...00.1Z` 字典序小于 `...00Z`
  （'.' < 'Z'），租约可在到期前 <1s 被判过期抢走，随后原持有者心跳失败
  被取消；dataDir 路径含 `?`/`#`/`%` 时 DSN 解析错位，DB 打开到别处或失败
  （Windows 用户名含特殊字符时更易踩）。
- 最小修复：时间统一格式化为定宽（如固定 9 位小数）或存 unixnano 整数；
  DSN 用 url.URL 构造并转义 path。
- 回归测试：expires=整秒+0.1s、now=整秒时 TryAcquire 应失败；
  路径含 `?#` 时 Open 后文件落在预期位置。
- 置信度：中（触发窗口小，但逻辑确定）。

### P3-5 调度器两个状态死角：全 skipped 恢复后假死；批一个 unknown 放行其他 unknown【高度疑似】

- 位置：`internal/scheduler/scheduler.go:614-645,1339-1375`
  （allSucceeded 要求至少一个 succeeded；全 skipped 且无 failed/awaiting
  时 scan 无动作、step 返回 false 永久轮询）、
  `scheduler.go:1010-1030` 附近 Approve unknown（ok 后 workflow
  paused→running，不查是否还有其他 unknown 节点）。
- 触发：skipPending 后崩溃、重启恢复出全 skipped 工作流；
  或一个工作流两个 unknown 节点，批一个后独立分支开始跑，
  第二个 unknown 的副作用未确认就被下游消费。
- 最小修复：全终态（含全 skipped）即收尾（completed 或 failed 按语义定）；
  Approve unknown 后仍有 unknown 时保持 paused。
- 回归测试：构造全 skipped 恢复断言工作流进终态；双 unknown 批一断言仍 paused。
- 置信度：中高。

### P3-6 Executor 副作用记录 Put 错误全被吞；声明幂等键跨工作流串扰【确认真 bug】

- 位置：`internal/workflow/executor.go:670-780`（所有 `effects.Put` 都是
  `_ =`，started 记录写失败仍执行副作用，committed 写失败重试会重演）、
  `internal/workflow/idempotency.go:140-146`（声明 IdempotencyKey 原样作
  全局键，不含 workflow/node 命名空间）、`idempotency.go:149-156`
  （InputHash 截断 64 bit，scheduler 的 inputHash 同样 64 bit 且只哈希
  节点静态 inputs/config，不含上游实际值，run 记录无法区分两次不同输入）。
- 影响：P1-09 的「先记 started 再做副作用」在存储故障时静默失效；
  两个工作流用同名幂等键互相 dedup/needs_human。
- 最小修复：started Put 失败则节点 failed 不执行；committed Put 失败标
  unknown；键加 workflowID+nodeID 前缀（声明键作后缀）；hash 用全长。
- 回归测试：Effects Put 注入错误断言 handler 未被调用；同声明键两工作流
  互不影响。
- 置信度：高（当前 Effects 未接线，见 P1-4，接线前应一并修）。

---

## 查过但确认没问题的关键点

- **租约本体**：`storage.LeaseTryAcquire/Heartbeat/Release` 是单行原子 UPDATE，
  holder 校验正确，释放别人的租约是 no-op；`lease.Current` 过期不报 stale
  holder；chat 的 AcquireModelLease 用唯一 holder 后缀+心跳上限 TTL/3，
  release 幂等。并发测试 TestConcurrentAcquireAtMostOne/TestBackendCrossManager 存在。
- **审批不占租约**：task suspendForApproval 后 executeOne defer 释放租约；
  scheduler 审批节点不进 executor、挂起只堵本工作流，其他工作流继续
  （TestApprovalSuspendsOnlyOwnWorkflow/TestApprovalDoesNotBlockQueueOrHoldLease）。
- **节点 run 先落盘后执行**：scheduler StartNodeRun 失败则节点 failed 不执行；
  succeeded/awaiting 回执落盘失败 park unknown 不推进下游
  （TestFinishPersistFailureDoesNotAdvanceDownstream），这块设计是对的。
- **崩溃恢复主线**：state.RecoverRunning 把 running 节点转 unknown 并 pause；
  scheduler restoreRuns 以最新 attempt 为准，read-only 已成功且下游已消费的
  对账逻辑有测试（TestRecoveryUnknownWithPriorSuccessAndDownstreamApproval）；
  task RecoverInterrupted 带 staleBefore 防第二进程抢活任务（但见 P0-1 的 planning 误伤）。
- **DAG/分支主线**：workflow.Validate 查环含 binding refs；condition/classifier
  branch 门、aggregator/end 容忍 skipped、失败传播在 executor 与 scheduler
  两条路径都有测试（TestConditionBranchSkipAndAggregator/TestExecutorFailureSkipsDependents）；
  直接依赖的分支语义本身没发现反转。
- **子 agent 全新记忆主线**：llm handler 不注入长期记忆（memCtx 只含节点输入/
  prompt 栈/upstream，串话问题见 P2-2）；dispatch 每轮新任务新会话；
  ACPExecutor 每次 RunTask 新会话，ctx 取消不重试有测试。
- **事件总线**：obs.Bus 每订阅者克隆 Data、非阻塞投递、drop 计数，
  v0.22 并发 map 问题已修且有并发测试；watchdog_report 节流在 bus 与
  compose 两层都有。
- **队列本体**：queue.Queue FIFO+去重+Remove+Close 语义简单正确；
  task 提交幂等键在同进程内复用已有任务；TransitionTask CAS 正确。
- **资源门本体**：Evaluate 分档、Gate 迟滞（3 个健康采样才恢复）有测试；
  未知指标 -1 跳过不伪造；compose 阈值已按本地模型占满内存调过
  （问题在 P2-3 的覆盖范围，不在分档逻辑）。
- **信封严格校验（workflow 路径）**：ValidateEnvelope 状态/摘要/artifact
  校验严格；handler panic 在 executor 与 scheduler 两层都有 recover
  转 failed，不会带崩 daemon（zombie 是另一回事，见 P0-2）。

## 未能核实项

- 未跑任何测试/构建（按任务约束，VM 内存紧）：所有结论为静态代码审查，
  行号以当前工作区文件为准；建议修复方对 P0/P1 先写失败测试再改。
- dsh/ACP 真机行为未核：P1-6 重试时第一遍是否已执行工具、ACP cancel 是否
  真停 dsh 子进程，需真机/真 dsh 验证；本报告只断言 Lever 侧无防护。
- Windows 真机未核：实例锁 processAlive、日志轮转 rename、RSS 采集、
  Job Object 均只读代码；P1-7 竞态在 Windows 上的窗口大小未实测。
- 前端画布是否总生成 depends_on/edges 未审（不在范围）：P1-3/P2-6 的
  触发概率取决于画布与 agent API 的实际产出，agent 路径已确认可触发。
- policy 审批分级本身未深审（另一路）：本报告只在调度语义处引用
  SideEffect/approved 标记；节点 SideEffect 可被提交方声明降级
  （normalizeNode 只在为空时填默认）对 unknown 判定的影响，
  建议与安全路报告交叉确认。
- 长跑/故障注入未做：events 表无保留策略的增长、metrics label 基数、
  72h 租约心跳漂移均未量化，未列入发现。
