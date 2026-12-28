# Lever 前端审查报告（审查 agent 3：前端 / 画布 / 对话）

> 日期：2026-12-29（Asia/Shanghai）
> 范围：`frontend-src/src/` 全部源码（App.vue、components/Canvas.vue、Chat.vue、NodeCard.vue、NodeParams.vue、lib.js、markdown.js、nodeSchema.js、agentUi.js、main.js、i18n.js、style.css），对照 `internal/api/` 契约核对字段（chat.go、routes.go、api.go workflowDTO、canvas_api.go、settings.go、convert.go buildWorkflow），未深审后端。
> 方法：只读静态审查（rg + 逐文件读），未跑 npm install/build，未改任何代码。先查已有防护再下结论；每条标注「确认真 bug / 高度疑似 / 设计权衡」。
> 结论速览：**P0 0 条 / P1 8 条 / P2 14 条 / P3 5 条**。无 XSS 直达问题（Markdown 先转义、链接白名单、KaTeX trust:false 均属实）；最重的问题集中在画布状态被覆盖、假成功 ack、任务重试幂等与等待超时被 heartbeat 击败。

---

## 发现清单（按严重度）

### P1-1 确认真 bug：loadLive 用 workflows[0] 覆盖画布，且 currentRecipe 不失效，保存会覆盖错配方
- 严重度：P1
- 文件：`frontend-src/src/App.vue:199-215`（loadLive 的 /api/workflows job）、`App.vue:220-226`（restoreCanvasDraft 只跑一次）、`components/Canvas.vue:394,576-595`（currentRecipe/saveCurrent）
- 证据：loadLive 每次成功拉到 workflows 且 `l[0].nodes` 非空，就无条件 `S.nodes=l[0].nodes.map(...)`、`S.edges=l[0].edges`、`S.workflowParams=l[0].params||[]`。loadLive 的调用点很多：登录、健康恢复（App.vue:66,78）、Chat 任务完成 emit refresh（Chat.vue:377 → App.vue:913）、审批/技能/备份等一堆操作后。restoreCanvasDraft 有 `canvasRestored` 一次性守卫，救不回后续覆盖。Canvas 的 `currentRecipe` 只在点模板/示例按钮时手动置 null（Canvas.vue:795,812），loadLive/agent-ui load 后不失效。
- 触发场景：用户在画布编排未保存节点 → 切到对话发任务，任务完成触发 refresh → 回画布发现节点变成 workflows[0]（通常是最近提交的工作流）；若此前载入过配方 A，点保存图标会把这批节点 PUT 覆盖配方 A。随后 canvas sync（见 P1-2）还会把覆盖后的画布 PUT 到服务端草稿，原始草稿一并丢失。
- 影响：未保存编排丢失 + 已保存配方被静默覆盖，属数据丢失级。
- 最小修复：loadLive 不再写 S.nodes/S.edges/S.workflowParams（任务中心用 S.workflows 已足够）；画布只由 restoreCanvasDraft/模板/配方/agent-ui 显式载入。任何外部载入画布时同步重置 Canvas 的 currentRecipe（可经 prop 或事件）。
- 应补测试：编排节点后触发 loadLive（mock /api/workflows 返回另一工作流），断言画布不变；载入配方后 loadLive 再保存，断言不覆盖原配方。
- 置信度：高（代码路径直读）。

### P1-2 确认真 bug：画布草稿同步无 rev 校验、不查 HTTP 状态、并发 PUT 可乱序覆盖 agent/多标签编辑
- 严重度：P1
- 文件：`frontend-src/src/App.vue:227-231`；对照 `internal/api/canvas_api.go:232-268`（PUT 无条件覆盖，rev 只递增不校验）
- 证据：2 秒 interval 把 `{name,nodes,edges,params,source:'ui'}` 整体 PUT；`canvasSyncHash=body` 在 await 前赋值，`await api(...)` 后不查 `r.ok`——HTTP 401/500 时 hash 已记为已同步，永不重试，agent 读到的是旧草稿而 UI 无任何提示。interval 是 async 的，PUT 超过 2 秒时下一轮会并发发出第二个 PUT，先发后到时服务端最后写入的是旧 body。前端完全不用后端返回的 `rev` 做乐观并发控制：agent 经 /api/canvas 改草稿并 push load_canvas（canvas_api.go pushCanvasToUI），但 UI 在处理 SSE 前的 2 秒窗口内可能先 PUT 旧画布把 agent 的编辑盖掉；两个标签页同理互盖。另 restoreCanvasDraft 把 `canvasRestored=true` 设在 await 之前（App.vue:221），GET /api/canvas 若慢于 2 秒，interval 会先把当前 S.nodes（demo/首个 workflow）PUT 上去覆盖服务端草稿，再被 GET 结果覆盖回来，竞态下草稿内容取决于时序。
- 触发场景：agent 用画布 API 改节点的同时用户开着页面；或后端短暂 500 后恢复；或双开标签页编辑。
- 影响：agent 编辑丢失/草稿静默不一致，与 HANDOVER §6「agent 看到真实画布」目标直接冲突。
- 最小修复：PUT 带上次 rev，服务端 rev 不符返回 409，UI 收到 409 先 GET 合并/提示；查 r.ok，失败清 hash 下轮重试；同一时刻只允许一个在飞 PUT（in-flight 标志）；restore 完成前禁止 sync PUT。
- 应补测试：mock PUT 返回 500 后断言下一轮重发；慢 PUT + 期间编辑，断言服务端最终为最新 body；agent 改草稿后 UI 不回滚。
- 置信度：高。

### P1-3 确认真 bug：子图编辑中离开画布即丢父图，且子图会被当顶层草稿同步/运行
- 严重度：P1
- 文件：`components/Canvas.vue:293-303`（enter/exitSubgraph，stack 是组件内 ref）、`Canvas.vue:1060`（表单模式运行按钮不查 stack）、`App.vue:903,227-231`（Canvas v-if 卸载、草稿同步）
- 证据：enterSubgraph 把父 nodes/edges 只存在组件内 `stack`，并 emit 子图节点为顶层 S.nodes。Canvas 是 `v-if="S.view==='canvas'"`，切到任何其他页即卸载，stack 随之销毁；S.nodes 仍是子图节点，父图无处恢复。期间 App 的草稿同步把子图 PUT 成服务端顶层草稿。图模式运行按钮查 stack（Canvas.vue:830），但表单模式运行按钮（1060）直接 emit run，可把子图当独立工作流提交。onSaveClick 查 stack（578），但 exportCurrent 不查。
- 触发场景：双击 loop 节点进子图编辑 → 点左侧导航去任务中心看一眼 → 回画布，父工作流没了，只剩子图节点。
- 影响：父图编排丢失（除非已保存配方/服务端草稿未被同步覆盖，实际已被覆盖）。
- 最小修复：stack 提升到 App 状态或进入子图时把父图快照存 localStorage/服务端；离开画布前若 stack 非空自动 exitSubgraph 保存回容器；表单运行/导出同样查 stack。
- 应补测试：进子图→切页→回画布，断言父图完整且子图改动已保存回容器。
- 置信度：高。

### P1-4 确认真 bug：任务模式失败后点「重试」复用同一 idempotency_key，永远拿回已失败的旧任务
- 严重度：P1
- 文件：`components/Chat.vue:547-559`（retryMsg 复用 u.idemKey）、`Chat.vue:496-517`（dispatchSend 带 idempotency_key）；对照 `internal/api/chat.go:75-79`、`internal/storage/entities.go:64-78`（重复 key 返回既有任务，不看状态）
- 证据：retryMsg 只在 `!u.idemKey` 时生成新 key。任务终态失败时派发消息标 error 且带重试按钮（Chat.vue:360-366,615-618），点重试 → 同 key POST /api/chat → 后端返回既有 failed 任务 → pollTask 立刻 finishTask 再次失败。讨论模式后端忽略该 key 所以没事；任务模式下「重试」按钮实际是死循环。注意：创建响应丢失时复用 key 是对的（找回已建任务），问题只在已知终态失败/取消后仍复用。
- 触发场景：任务模式提问失败 → 点重试 → 秒回同一失败，再点还是同一失败。
- 影响：核心重试路径失效，用户只能新发一条（且历史里多一条重复提问）。
- 最小修复：retryMsg 区分情形：上一轮是已知终态（taskDone 且 failed/cancelled）时生成新 idemKey；仅在结果未知（网络错误/超时）时复用。
- 应补测试：mock 任务 failed 后点重试，断言第二次请求 idempotency_key 不同且新建任务；模拟创建响应丢失重试，断言 key 相同。
- 置信度：高。

### P1-5 确认真 bug：后端 heartbeat 使讨论模式 2 分钟等待看门狗永不触发
- 严重度：P1
- 文件：`components/Chat.vue:41-42,85-94,488-494`；对照 `internal/api/chat.go:182-200`（每 10 秒 emit heartbeat）
- 证据：看门狗条件是等待阶段且 `Date.now()-Math.max(live.lastAt,sendStart)>=120000`；onLiveEvent 对任何事件都 `live.lastAt=Date.now()`（含 heartbeat，type 不过滤）。后端注释明说 heartbeat 就是要让「UI 的 2 分钟看门狗把任何事件当存活」——与 HANDOVER §6「2 分钟无首 token 报错」及 Chat.vue:488-489 自述「等待阶段无任何事件超 2 分钟即中断」互相矛盾，实际效果是排队等租约/等首 token 可以无限等，busy 永不释放、会话不可切换（switchSession 被 busy 挡）。
- 触发场景：长任务占租约时发讨论消息，或模型端点挂起但连接不断：界面永远「等待模型空闲/首 token」，无超时无重试入口，只能刷新（刷新恢复路径有自己的 2 分钟计时，反而能报错）。
- 影响：假活状态，违背「深度思考真状态/不许假动画」与禁止虚假完成。
- 最小修复：heartbeat 只更新连接存活指示，不更新 lastAt；或看门狗改按 phaseAt/首 token 计时：等待阶段累计超 120 秒即中断（与 phase 切换无关地从 sendStart 起算等待总时长）。
- 应补测试：mock SSE 只发 queued+heartbeat，推进时钟 121 秒断言出现超时错误消息且 busy 释放。
- 置信度：高。

### P1-6 确认真 bug：agent-ui 多个动作无条件 ack 成功（run_current / load_canvas / refresh），且命令在执行前就标已执行
- 严重度：P1
- 文件：`frontend-src/src/App.vue:844-856`、`agentUi.js:17-22,70-91`
- 证据：run_current 调 runWorkflow 后无条件 `ack(true,'已提交运行')`，但 runWorkflow 在缺参数/缺能力时只 toast 就 return（App.vue:274-278），提交失败也只 toast（289），返回值恒 undefined——agent 收到「已提交」实际没跑。load_canvas 在 params.nodes 非数组时什么都不做仍 ack(true)。refresh 在 loadLive 全部接口失败时仍 ack(true)（loadLive 内部 allSettled 吞错）。agentUi.execute 在 askApp 前就 markExecuted 并写入 sessionStorage，执行失败/超时后 hello 重放也不会再试（agentUi.js:72-73,114-116）；snapshot 在 App 无 ack 时兜底 ok=true（87）。
- 触发场景：小模型按 API.md 流程 load→run，画布缺参数，收到 ok 继续等结果，永远等不到且无错误可修（problems/fix 闭环被假 ack 打断）。
- 影响：对 agent 的假成功，正是 HANDOVER §6/§10 明令禁止的。
- 最小修复：runWorkflow 返回 {ok,reason}，ack 透传；load_canvas 参数不合法 ack(false)；refresh 汇总失败数；markExecuted 移到 ack 成功后，失败允许重放（或记录失败态）。
- 应补测试：缺参数画布发 run_current，断言 ack ok=false 且 detail 含缺失项；load_canvas 传非法 nodes 断言 ack false。
- 置信度：高。

### P1-7 确认真 bug：后端不可达时前端自动进 demo 模式并置 authed，假数据冒充真实状态
- 严重度：P1
- 文件：`frontend-src/src/App.vue:858-865`
- 证据：onMounted 里 `api('/api/me')` 抛网络异常即 `catch{S.demo=true;S.authed=true}`。daemon 没起/崩了/端口不对时，用户看到的是完整的演示数据界面（仅顶部一个「演示数据模式」chip），健康横幅因 demo 被抑制（App.vue:69,75），所有操作走 mock 并 toast 成功。HANDOVER §8 已记录 demo 绕过登录与真实后端的血泪教训；?demo=1 显式进入可保留，但网络失败自动进 demo 是把「后端死了」伪装成「一切正常」。
- 触发场景：双击 start-lever.bat 后 daemon 秒退，刷新页面 → 进 demo，以为任务/审批都是真的。
- 影响：误判系统状态，可能在假界面上做决定；也掩盖崩溃（lever-crash.log 提示永不出现）。
- 最小修复：/api/me 网络失败显示登录页 + 后端断开横幅 + 重试按钮；demo 只允许 ?demo=1 或 file: 显式进入。
- 应补测试：mock /api/me 连接拒绝，断言出现断开提示且不渲染 demo 数据。
- 置信度：高。

### P1-8 确认真 bug：运行工作流不校验连线类型不匹配/成环/悬空边，且无防重复提交
- 严重度：P1
- 文件：`frontend-src/src/App.vue:274-290`（runWorkflow 只查 missingParams/validateNodeParams/missing 能力）；`components/Canvas.vue:166-167,785`（mismatched 只显示计数）；对照 `internal/api/convert.go:347-355`（悬空/自环边静默跳过）、`routes.go:489-501`（edges 只收 from/to/branch/source_port/sourceHandle，kind/targetHandle 被丢弃）
- 证据：导入/模板/agent 载入的画布可以带红虚线不匹配边、环、指向不存在节点的边，点运行照常提交：后端把悬空边跳过、类型信息根本不进 depends_on，实际执行的图与画布所见不一致，用户无任何拦截提示。runWorkflow 也没有 busy 守卫/幂等键，连点两次或 agent run_current 与手动点击并发会提交两个相同工作流，副作用节点跑两遍。
- 触发场景：导入一个带不匹配边的配方（红虚线已提示），点运行 → 以降级图执行；或手抖双击运行按钮。
- 影响：执行语义与所见不符 + 重复副作用（写文件/发请求类节点）。
- 最小修复：runWorkflow 增加边校验（复用 Canvas 的 resolveEdge/mismatched + createsCycle + 悬空检查），有问题 toast 拦截；提交期间禁用运行按钮并带客户端幂等键。
- 应补测试：构造不匹配边/环/悬空边画布点运行，断言不发 POST 且提示具体边；连点运行断言只提交一次。
- 置信度：高。

### P2-1 确认真 bug：对话生成中切页卸载 Chat，回复与恢复计时双写，回来可能看到假超时错误
- 严重度：P2
- 文件：`components/Chat.vue:274-275`（onUnmounted 只置 alive=false）、`Chat.vue:472-534`（dispatchSend 闭包继续写 msgs/save）、`App.vue:912-914`（Chat v-if）
- 证据：busy 只挡会话切换，不挡导航切页。生成中切到画布，Chat 卸载但 streamChat 继续，finally 里用旧组件的 sessions/msgs 调 save() 写 localStorage；切回对话新组件 restore 后若 pending 还在，restorePendingGeneration 置 busy+restored 并起 2 分钟 fail 计时（Chat.vue:412-435），旧组件随后完成并 clearPending、保存回复，但新组件的 msgs 里没有这条回复，计时器到点仍 push「等待超过 2 分钟」错误——回复其实已落盘。thinkTimer/leaseTimer/railTimer/restoreTimer 卸载时均不清理（Chat.vue:71-98,111-113），leaseTimer 会以旧 busy 状态持续每 4 秒打 /api/system，多次进出对话页累积。
- 触发场景：发消息后切页看任务中心再切回；或生成中反复切页。
- 影响：假错误消息、回复延迟可见、定时器泄漏。
- 最小修复：生成状态提升到 App 层或 Chat 用 KeepAlive；onUnmounted 清理全部 timer；restore 计时触发前重读 localStorage 确认回复未落盘。
- 应补测试：生成中切页再切回，断言只出现一条回复、无超时错误；卸载后断言无 /api/system 轮询。
- 置信度：高（时序细节需真机复现确认，代码路径明确）。

### P2-2 确认真 bug：pollWorkflow 单例变量使第二个工作流永不轮询，瞬时失败即永久停更，状态会串到别的画布
- 严重度：P2
- 文件：`frontend-src/src/App.vue:294-313`
- 证据：`wfPolling` 是单个字符串，pollWorkflow(B) 在 A 轮询期间直接 return 且不再补跑；任一次请求 !ok/无 workflow 即 break，无重试无提示，节点状态冻结；terminal 集合不含 unknown/paused/waiting_approval，审批挂起超 3600 秒（循环上限）后静默停止；合并状态只按 node id 匹配当前 S.nodes，用户已载入另一工作流（节点 id 常用 n1/n2 重名）时把旧运行状态写进新画布。
- 触发场景：连续提交两个工作流；轮询中后端重启一次；运行中载入模板。
- 影响：画布状态假死/串话，违背真状态要求。
- 最小修复：按 workflow id 维护 Map 并发轮询；失败退避重试并在连续失败后提示；合并前校验当前画布对应的 workflow id；unknown 视为终态。
- 应补测试：并发提交两个工作流断言两者状态都更新；轮询中注入一次 500 断言恢复后继续。
- 置信度：高。

### P2-3 确认真 bug：审批决定无防重复、失败自动回退旧接口、过期审批「始终允许」按钮未禁用
- 严重度：P2
- 文件：`frontend-src/src/App.vue:445-457,977-979`
- 证据：decide 无 busy 守卫，连点两次发两次决定；首选接口任何失败（除 reason_required）都自动再打 /api/approve 旧接口——首选若已在服务端生效但响应异常，第二次决定报错，toast 显示失败而实际已批准；回退请求不带 always_allow/action/path，用户点「始终允许此类」在回退路径下白名单静默不生效。模板里批准按钮 `:disabled="a.expired"`，但「始终允许此类」和「拒绝」没禁用，decide 本身也不查 expired（后端是否拦截不在本审查范围，前端不应把过期卡呈现为可批）。
- 触发场景：审批卡连点；后端抖动时点始终允许。
- 影响：假失败提示、白名单假成功、过期审批误操作入口。
- 最小修复：decide 加 per-id busy；只在明确的 404/未实现错误码时回退；三个按钮统一禁用 expired，decide 入口再查一次。
- 应补测试：连点批准断言只发一次请求；模拟首选接口 500 断言不回退且提示失败；过期卡三按钮均禁用。
- 置信度：高。

### P2-4 设计权衡/高度疑似：「测试连接」实际保存设置且 UI 不告知；保存/测试网络异常无提示
- 严重度：P2
- 文件：`frontend-src/src/App.vue:579-599`；对照 `internal/api/settings.go:118-177`（test 接口带 body 时先 SaveSettings+Update 再测）
- 证据：testSettings 把整个表单（含 api_key、clear_api_key）POST 到 /test，后端直接落盘生效；UI 文案只说「测试中（只查 /models，不生成）」，用户以为没保存，其实 base_url/model/key 已切换，勾了清除 key 点测试也会真清。saveSettings/testSettings 都没有 catch，api 抛网络异常时 finally 只复位 busy，setResult 保持旧文案，用户看不到失败（只有后端断开横幅可能出现）。
- 触发场景：改 base_url 想先测再决定，点测试后旧端点已被替换；断网点保存无反馈。
- 影响：设置被意外持久化；失败被吞。
- 最小修复：文案明示「测试会先保存」或后端拆分纯测试；两者补 catch 写 setResult。
- 应补测试：点测试后断言 UI 提示已保存；断网保存断言出现失败文案。
- 置信度：高。

### P2-5 确认真 bug：配方库请求网络异常时 busy 标志永不复位，面板卡死
- 严重度：P2
- 文件：`components/Canvas.vue:424-453,532-607`
- 证据：recipesCall 对非 demo 直接 `await api(...)`，api 在网络层失败时 throw（lib.js:108-115）。loadRecipes/useRecipe/renameRecipe/deleteRecipe/duplicateRecipe/saveCurrent/confirmSaveName 均无 try/finally，throw 后 recipesBusy/recipeBusyId/saveBusy 保持 true：列表永远「载入中」、保存按钮永远 busy，只能刷新页面。导入路径有完整的 importBegin/importEnd 守卫（Canvas.vue:619-642），配方库路径没有，属同文件内不一致。
- 触发场景：打开配方库瞬间后端重启；保存配方时断网。
- 影响：功能卡死且无错误提示。
- 最小修复：recipesCall 内部 catch 转 {ok:false,err}，或各调用点 try/finally 复位 busy。
- 应补测试：mock fetch reject 后打开配方库，断言出现错误与重试按钮而非无限载入。
- 置信度：高。

### P2-6 确认真 bug：导入预览后改文本不失效预览；确认导入存库超时后服务端可能已存，产生重复配方
- 严重度：P2
- 文件：`components/Canvas.vue:1083-1084`（importText textarea 无 @input 清预览）、`Canvas.vue:710-739`（confirmImport）
- 证据：解析预览后继续编辑粘贴的 JSON，importPreview 仍是旧内容，「确认导入」导入的是旧预览，用户以为导入了改后的版本（capImport 那边每个输入都清 preview，App.vue:1366-1375，此处漏了）。confirmImport 用 Promise.race 做 30 秒超时，但 recipesCall 的请求没传 AbortSignal，超时后请求仍在服务端执行，可能已存入配方库；前端 toast「存入失败/超时」且 currentRecipe=null，用户再保存一次得到重复配方。
- 触发场景：预览后改一个节点参数再确认；存库慢于 30 秒。
- 影响：导入内容与所见不符；配方库重复条目。
- 最小修复：textarea @input 时清 importPreview/zipItems；存库请求传 signal 真取消，或超时后 GET 配方库核对是否已存再决定提示。
- 应补测试：预览后改文本断言确认按钮禁用/需重新预览；模拟存库超时但服务端成功，断言不产生重复。
- 置信度：高。

### P2-7 确认真 bug：同源同目标的并行多类型连线被判重复；工作流 DTO 回读时边降级为 envelope 且丢 branch
- 严重度：P2
- 文件：`components/Canvas.vue:168-184`（onConnect 重复判定只看 from/to/branch，custom 例外）；对照 `internal/api/api.go:934-936`（workflowDTO edges 恒为 kind:envelope、无 branch/handle）
- 证据：HANDOVER §6 要求 text/image/file/url/json/code/envelope 分离端口同类型相连，但 llm→dispatch 先连 text 再连 json，第二条因 from/to/branch 相同被 toast「这条连线已存在」拒绝（只有 custom 源豁免）。parseRecipeLocal 的去重 key 同样不含 kind/handle（lib.js:290-296），导入时并行边被丢弃只留 warning。另一头，loadLive 用 DTO edges 覆盖画布时 condition/classifier 的 branch 全部丢失、kind 全变 envelope，resolveEdge 只能按类型猜端口，红虚线/分支闸门与提交前不一致（与 P1-1 叠加）。
- 触发场景：给同一对节点连 text+json 两条线；提交含条件分支的工作流后刷新/触发 loadLive。
- 影响：多端口设计名存实亡；分支语义在 UI 层丢失。
- 最小修复：重复判定 key 加入 sourceHandle/targetHandle/kind；DTO edges 带回 branch/sourceHandle/targetHandle/kind（或 loadLive 不覆盖画布，见 P1-1）。
- 应补测试：同对节点连 text 与 json 两条边均成功；导入含并行边的配方不丢边；分支工作流回读后 branch 保留。
- 置信度：高。

### P2-8 确认真 bug：模板参数一处填参不完整——name/edges 里的占位符不替换，workflowParams 定义不回写，NodeParams 任意编辑可清掉全部 missing 标记
- 严重度：P2
- 文件：`components/Canvas.vue:507-517`（fillParam 只扫 objective/config/inputs）、`lib.js:301-324`（templateToCanvas 只替换 nodes 内字符串，edges 原样传入；missingByNode 以原 id 为键）、`components/NodeParams.vue:41`（onValue 在 validate 通过时 delete 全部 missingParams）
- 证据：占位符出现在节点 name、edge branch 里时 fillParam 不替换，但 missingParams 照样被清，runWorkflow 的拦截（App.vue:275）随之失效，字面 `{{param.x}}` 被提交（后端 unresolvedParamPlaceholders 会拦，routes.go:540-544，表现为运行被拒而 UI 已显示参数齐全）。fillParam 也不更新 props.workflowParams 的定义（value/default），导出时 exportParams 优先用旧定义（Canvas.vue:345-346），已填值只存在节点字符串里。反过来在 NodeParams 里改任意字段，只要 validateNodeParams 无错就删掉该节点全部 missingParams——validate 不查占位符（nodeSchema.js:424-441），占位符在 objective 里且字段非空时 validate 通过，红框消失但占位符还在。
- 触发场景：模板参数用在节点名/分支上；或在缺参节点上随手改个字段。
- 影响：红框/缺失计数与真实可运行状态不一致，假就绪。
- 最小修复：fillParam 扫全部节点字段+edges，并回写 workflowParams 对应项的 value；missingParams 只在占位符确实消失后清除（按 name 逐个核对）；validateNodeParams 增加占位符检查。
- 应补测试：参数在 name/edge 中填参后断言占位符消失；缺参节点改无关字段断言红框保留。
- 置信度：高。

### P2-9 确认真 bug：节点参数校验与字段语义多处不一致（search query 必填却写可留空、数字范围不查、JSON 草稿非法静默保留旧值、custom json 字段显示 [object Object]）
- 严重度：P2
- 文件：`frontend-src/src/nodeSchema.js:55,424-441`、`components/NodeParams.vue:29-41`、`nodeSchema.js:400-404`
- 证据：search 的 query 标 req:1，placeholder 写「留空则用上游输入作搜索词」，validate 会因空 query 报错，runWorkflow 直接拦截——上游喂词的用法走不通。validate 不查 number 的 min/max（loop count 填 1000、timer 负数、top_k 999 都能过前端）。kv/json 草稿解析失败时 onDraft 直接 return 保留 last good 且无任何错误提示（NodeParams.vue:38-39），用户以为改了 JSON，运行用的是旧值。custom 节点 type=json 的输入字段 kind 给 textarea，值是对象时 `:value` 渲染成 `[object Object]`，编辑后变字符串写回。drafts 只按 f.k 存、watch 只看 node.id，载入同 id 的新节点时旧草稿覆盖新值显示。
- 触发场景：search 节点接上游不填 query 点运行；改 mcp args JSON 写错一个逗号；custom 节点带 json 输入。
- 影响：合法用法被拦 / 非法值放行 / 参数假保存。
- 最小修复：search query 去 req；validate 查 min/max 与整数；草稿解析失败显示行内错误并阻止运行；custom json 用 json 草稿 kind；drafts 以 node 对象引用变化为失效条件。
- 应补测试：search 空 query 可运行；count=1000 被拦；JSON 写错出现错误提示且运行被拦；custom json 字段正确回显。
- 置信度：高。

### P2-10 设计权衡/高度疑似：normalizeNodeParams 静默改写节点语义（shell→python、清 objective、preset 兜底），custom 定义缺 execution 时卡片渲染崩溃
- 严重度：P2
- 文件：`frontend-src/src/nodeSchema.js:280-349`（syncNodes 每次替换 nodes 时全量调用，Canvas.vue:100-102）、`components/NodeCard.vue:11-13`
- 证据：normalize 是破坏性迁移且无提示：code preset=shell 被改成 python（nodeSchema.js:310，测试甚至固化了这一行为 nodeSchema.test.mjs:41-43），旧 shell 脚本会按 python 执行；非 llm/skill/custom/dispatch 节点的 objective 被清空（348），导入配方里写在 objective 的信息若没被各 case 搬进 config 就丢；preset 不在选项内静默换成默认（341-342），llm 的 preset=researcher 被当 role 搬走。NodeCard headLabel 直接取 `cdef().execution.kind`，导入的 custom 节点 config.custom_definition 缺 execution 时渲染抛错，整块画布白屏（visibleFields 那边用了可选链，nodeSchema.js:397，卡片没有）。
- 触发场景：导入旧版/手写配方含 shell 节点或残缺 custom 定义。
- 影响：执行语义被静默改变；单个坏节点拖垮画布渲染。
- 最小修复：迁移改动至少在导入预览 warnings 里列出；shell 明确报错而非转 python；NodeCard 对 execution 做可选链并给坏定义占位卡。
- 应补测试：导入 shell 节点断言出现警告/拦截；custom_definition 缺 execution 时画布仍渲染其余节点。
- 置信度：中高（shell 转 python 是否有意需产品确认，但静默无提示属实）。

### P2-11 确认真 bug：Markdown 每 250ms 全量重渲染全部消息；占位符控制字符可被用户文本伪造
- 严重度：P2
- 文件：`components/Chat.vue:95-98,600,608`（thinkTimer 250ms 触发重渲染，模板内 v-html="renderMd(m.text)" 无缓存）、`frontend-src/src/markdown.js:8-20,52-60,102`
- 证据：busy 期间 thinkNow 每 250ms 变，整个消息列表重渲染，每条消息都重新跑 renderMd（含 KaTeX）。60 条历史+长 reasoning 时这是持续的 CPU 占用，与本地模型抢机器（HANDOVER §1 资源约束）。另 renderMd 用 `\u0001N\u0001`/`\u0002N\u0002` 做代码/公式占位，用户或模型文本里若含字面控制字符序列，会被替换成第 N 个代码块/公式或字符串 "undefined"（maths/codes 越界时 replace 回调返回 undefined 被拼成文本）。非 XSS，但内容可被伪造错位。
- 触发场景：长对话中发新消息，界面卡顿；粘贴含控制字符的日志。
- 影响：可用性/性能；极少数内容错乱。
- 最小修复：renderMd 结果按消息对象缓存（WeakMap 或消息上挂 _html+版本）；占位符改用随机哨兵并在入口剥离 \u0001/\u0002。
- 应补测试：60 条含公式消息 busy 期间帧率/渲染次数断言；含 \u00020\u0002 的文本原样显示。
- 置信度：高（性能量级需真机测）。

### P2-12 设计权衡：聊天历史明文存 localStorage（含附件绝对路径/工作区/reasoning），登出不清理，配额失败静默，多标签互盖
- 严重度：P2
- 文件：`components/Chat.vue:133-155,176-199`、`App.vue:270-272`（logout 不清本地历史）
- 证据：pa-chat-sessions-v1 存最近 50 会话×60 条消息全文、附件 path/url、opt.workspace；pa-chat-pending-v1 存 sessionId/idemKey/taskId。没有过期与登出清理，同一浏览器换人登录仍能看到上一人的全部对话与本机路径。save() 配额超限时降级存 20 会话，再失败就 catch 吞掉（153-155），用户以为历史已保存，刷新即丢且无提示。两个标签页各存一份 sessions 快照，后保存者整表覆盖先者，无 storage 事件同步。
- 触发场景：共用电脑；长对话把 localStorage 塞满；双开标签聊天。
- 影响：隐私残留 + 历史静默丢失/互盖。
- 最小修复：登出时提供清理选项或默认清 pending；save 失败 toast 提示并裁剪 reasoning；监听 storage 事件合并会话。
- 应补测试：登出后 localStorage 无会话内容；模拟配额满断言出现提示。
- 置信度：高（是否接受明文历史是产品取舍，但静默失败是 bug）。

### P2-13 确认真 bug：导出剥离秘密靠字段名正则——字符串值里的秘密漏剥，max_tokens 等正常字段被误剥；导出当前画布配方名恒为 workflow
- 严重度：P2
- 文件：`components/Canvas.vue:318-327,353-367`、`lib.js:259-270`（parseRecipeLocal 同款正则）
- 证据：stripSecrets 只按 key 名匹配 `token|secret|password...`：objective/prompt/url 查询串里写的 `?api_key=xxx`、headers 对象里非敏感名的自定义头值、config 里以普通 key 存的令牌都原样导出。反过来 `max_tokens`、`tokens_used`、`tokenizer` 等含 token 的正常配置被删，导出再导入参数丢失。exportCurrent 的配方名写死 `'workflow'`（Canvas.vue:364），不带当前工作流名，多个导出文件无法区分。
- 触发场景：http 节点 url 带签名参数导出分享；llm 节点设了 max_tokens 导出再导入。
- 影响：秘密可能随配方外泄（HANDOVER §9 秘密不明文）；参数静默丢失。
- 最小修复：对字符串值也扫常见秘密模式（api_key=/Bearer /sk- 等）并在导出前提示；字段名改精确匹配集合；导出名用 workflowName。
- 应补测试：含 ?api_key= 的 url 导出后不含原值；max_tokens 导出导入往返保留；导出文件名含工作流名。
- 置信度：高。

### P2-14 确认真 bug：能力缺失判定不完整且「跳转搜索」假复制、「一键安装」恒禁用
- 严重度：P2
- 文件：`frontend-src/src/App.vue:351-357`（computeMissing 只查 skill/mcp preset）、`components/Canvas.vue:920-927`
- 证据：computeMissing 只核对 skill/mcp 的 preset 是否在已批准清单，custom 节点定义缺失、模型未配置、search/browser/dsh 不可用都不进 missing，能力面板却显示「所需能力均已加载/运行已解锁」（Canvas.vue:908,919），HANDOVER §6 亦记录「capability panel doesn't check search/browser availability」未修。missing 项的 source 恒为 ''（App.vue:356），「一键安装」按钮 `:disabled="!m.source"` 永远禁用；「跳转搜索」只 toast「已复制名称，去市场搜索」但根本没写剪贴板（Canvas.vue:925），假成功。
- 触发场景：画布含未注册 custom 节点或搜索未部署时看能力面板；点跳转搜索去粘贴。
- 影响：开箱规则（模板只引用自带能力、缺失要汇总报错）被假绿灯破坏。
- 最小修复：computeMissing 纳入 custom 定义、模型、search/browser/dsh 可用性；跳转搜索真写剪贴板或改文案；install 无 source 时隐藏而非禁用占位。
- 应补测试：含缺失 custom 节点的画布断言面板报缺失；点跳转搜索断言剪贴板有内容。
- 置信度：高。

### P3-1 确认真 bug：事件/定时器多处不清理（Canvas dock-scale 监听、App 双 health interval、agentUi 与 App 双 SSE）
- 严重度：P3
- 文件：`components/Canvas.vue:51`（addEventListener 无 remove，Canvas 反复挂载累积）、`App.vue:62-80,227,234-243`、`agentUi.js:92-126`
- 证据：Canvas 每次进画布都加一个 pa-dock-scale 监听从不移除，旧闭包对已卸载组件调 measureDock。App 同时有 probeHealth 的 3 秒 interval 和独立 5 秒 health interval，功能重叠。App 与 agentUi 各开一条 /api/events EventSource（每标签 2 条长连接），App 的 onerror 无条件 close+3 秒重连并 dispatch backend-down：登录过期 401 时也会无限重连并误报后端断开；logout 后已排队的 setTimeout 仍会把事件流重开（App.vue:240-242,270-272）。
- 影响：长会话资源泄漏、误报横幅、服务端连接数翻倍。
- 最小修复：监听在 onBeforeUnmount 移除；health 只留一条；SSE 合并为一条分发；重连前查 authed 且对 401 停重试转登录。
- 应补测试：进出画布 10 次后 dispatch pa-dock-scale 断言只处理一次；401 时断言不无限重连。
- 置信度：高。

### P3-2 确认真 bug：URL 参数被持久化且非法 view 白屏
- 严重度：P3
- 文件：`frontend-src/src/App.vue:11-20,33`、`i18n.js:5-8`
- 证据：?theme/?font/?fs/?lang 在初始化时经 setTheme/setFont/setFontSize/setLang 写进 localStorage，点一次带参链接永久改偏好；?fs=abc 使 fontSize=NaN 写进 --fs。?view=任意值使 S.view 不匹配任何 v-if，内容区白屏（导航还在，可点回）。?side=open 注释说能力面板「Available on every page」（App.vue:48-50），实际只在 Canvas 渲染，与 HANDOVER 硬开关规格的注释不一致，易误导后续维护。
- 影响：偏好被链接污染；白屏困惑。
- 最小修复：URL 参数只作当次覆盖不落盘，数值做校验钳制；view 不在 NAV 内时回落 canvas；修正注释。
- 应补测试：带 ?theme=dark 打开后刷新（无参）断言恢复原主题；?view=x 断言回落默认页。
- 置信度：高。

### P3-3 设计权衡：点连线即删、无撤销；Delete 键在部分弹窗打开时仍可删节点
- 严重度：P3
- 文件：`components/Canvas.vue:752-759,772-773,1036,1043`
- 证据：edge-click 直接删边（图例有写「点连线删除」），node 删除无确认，全画布无 undo，误点即丢且草稿同步立刻落盘。Delete/Backspace 防护做了输入框/contenteditable/修饰键（这点是对的），但只豁免 saveNameOpen/importOpen 两个弹窗；自定义节点表单、配方菜单等打开且焦点在按钮上时按 Delete 仍删选中节点。无选中节点时也 preventDefault，吞掉 Backspace。
- 影响：误操作不可恢复。
- 最小修复：加简单 undo 栈（节点/边删除与载入前快照）；任一弹窗打开时禁用删除键；无选中不 preventDefault。
- 应补测试：删节点后 undo 恢复；弹窗打开按 Delete 断言节点不删。
- 置信度：高。

### P3-4 确认真 bug：附件上传无大小预检/不可取消，失败附件发送时被静默丢弃
- 严重度：P3
- 文件：`components/Chat.vue:105-106,200-210,221-242,535-545`；对照 `internal/api/chat.go:429`（meta 已给 upload_max_bytes，前端未读）
- 证据：addFiles 不查大小（meta 的 upload_max_bytes 被忽略），大文件整传到服务端才失败；removePending 只从列表移除，XHR 不 abort，上传继续占带宽且完成后 toast 可能迟到；canSend 允许带 error 附件发送，send 时 atts 只取有 id/localUrl 的，失败附件被静默丢弃，用户以为文件发了。loadMeta 无 catch，网络失败时 onMounted 抛错、meta 全空且无提示。
- 影响：大文件白传；附件假发送。
- 最小修复：按 upload_max_bytes 预检；保存 xhr 引用并在移除/切会话时 abort；发送前若有 error 附件先确认。
- 应补测试：超限文件断言不发请求并提示；移除上传中附件断言请求中止；带失败附件发送断言有确认提示。
- 置信度：高。

### P3-5 确认真 bug：杂项假状态/过期测试——强制滚底、新会话继承任务模式、aggregator 端口测试与实现脱节
- 严重度：P3
- 文件：`components/Chat.vue:85-94,156-159,253-256`、`nodeSchema.test.mjs:57` vs `lib.js:88`
- 证据：onLiveEvent 每个 delta 都 scrollBottom，用户上翻看历史会被拽回底部（pollTask 那边做了近底判断，Chat.vue:393-395，流式这边没做）。newChat 的 blankSession opt=null，applySession 在 s.opt 为空时不重置 opt，新对话继承上一会话的 taskMode/workspace/smartSearch，可能误发成任务。nodeSchema.test.mjs:57 断言 aggregator 首个输入端口 label 为「多入」，但 lib.js NODE_PORTS 给的是 text 端口（label「文本」），测试与实现脱节（未运行验证，按代码直读该断言应失败）。
- 影响：阅读体验；模式串话风险；测试可信度。
- 最小修复：流式滚动同样做近底判断；blankSession 给完整默认 opt；修正测试或端口定义并跑通。
- 应补测试：上翻后收到 delta 断言不滚底；新对话断言 taskMode 为关；node --test 全绿。
- 置信度：高。

---

## 查过但确认没问题的关键点

- **Markdown XSS**：renderMd 先 esc 全文再套子集语法（markdown.js:6-7,65），raw HTML/script 进不了 DOM；链接只允许 http/https/mailto 且 rel=noopener noreferrer（12-15），`javascript:`/`data:` 不生成链接；图片语法不渲染外链图片，无跟踪像素；KaTeX trust:false（56）。v-html 只有 5 处（App.vue:948,961,1022；Chat.vue:600,608）全部经 renderMd。审批 detail、任务 output、知识库命中同理。未发现净化绕过（属性内 &quot; 实体不终止属性值）。
- **超长文本/JSON 横滚**：.md overflow-wrap:anywhere、pre 预换行、mdtable 容器横滚、math-block 横滚（style.css:299-334）；humanizeText 把信封 JSON 美化进代码块（markdown.js:30-51），任务输出有 max-height 滚动（style.css:334）。长 JSON 不会撑爆页面（性能问题见 P2-11）。
- **Delete 键输入框防护**：isEditable 覆盖 input/textarea/select/contenteditable 且修饰键放行，Vue Flow 内置删除已禁用防状态分叉（Canvas.vue:752-759,1033）。残余问题只有弹窗场景（P3-3）。
- **能力面板硬开关**：无 backdrop、点画布/节点/其他 dock 按钮不关闭、离开画布卸载关闭、只在 Canvas 内渲染（Canvas.vue:21-34,902-943,760-769），符合 HANDOVER §6；参数面板默认打开。配方面板与之叠放不互关。
- **模板直载与红框**：templateToCanvas 默认值填充、必填无默认留占位符+missingParams、runWorkflow 与后端双重拦截未填占位符（lib.js:301-324；App.vue:274-277；routes.go:540-544）。缺口在 fillParam 覆盖面（P2-8），主路径成立。
- **导入导出主路径**：zip 导入有超时/取消/阶段提示/代际令牌防旧请求覆盖（Canvas.vue:619-684）；配方预览剥离秘密与保留字段（lib.js:253-299，后端为权威）；导出多选 zip、导出带 params/inputs/role/timeout（Canvas.vue:353-386）。capImport 预览后改输入会清预览（App.vue:1366-1375）。
- **任务轮询绑定会话**：pollTask 以 sessionId 绑定、结论回原会话、waiting_approval 只提示一次、终态只回一次（Chat.vue:274-399），切会话不串话（删除会话的边缘情况：pollTask 发现 sessionMsgs 为空直接 return，pending 不清理，属小漏，未单列）。
- **历史过滤**：错误消息/任务通知不进模型历史，任务成功结论才进（Chat.vue:258-269），与后端 filterErrorTurns 双保险。
- **localStorage 秘密**：未发现 api_key/password/token 存 localStorage；存的是主题/字体/语言/dock/图例/聊天历史/演示配方与自定义节点（demo）。聊天历史明文问题见 P2-12。sessionStorage 只存 agent-ui clientId/已执行命令/dsh 提示标志。
- **端口类型连线校验主路径**：isValidConnection 在拖线时就拒同节点/成环/类型不匹配，onConnect 再 toast 原因（Canvas.vue:153-184）；resolveEdge 对只有 kind 的后端边按同类型端口对齐，避免误报红虚线（110-124）。缺口是并行边与运行前复检（P2-7、P1-8）。
- **SSE 聊天解析**：按 \n\n 分块、逐行 data: 解析，与后端 emit 格式一致（Chat.vue:460-471；chat.go:166）；done/error 事件形状与 JSON 模式一致。残余：流末尾无空行时最后一块不解析、error 优先于 done 会丢已生成正文，概率低未单列。
- **刷新恢复主路径**：pending 落盘、任务模式凭 taskId 续轮询、讨论模式恢复等待态并 2 分钟报错给重试、回复已落盘时清 pending 不假等待（Chat.vue:129-141,402-435）。问题在切页卸载场景（P2-1）与 heartbeat 看门狗（P1-5）。

## 未能核实项（需真机浏览器验证）

- Windows 真机：bat/exe 启动、光晕帧率、触摸拖拽节点/dock、Delete/Backspace 在中文输入法组合态下的行为、iPhone Safari 下历史竖栏与 composer 布局——静态审查无法确认，HANDOVER §8 亦标注未验证。
- P2-1 切页/切回的实际时序（旧组件 save 与新组件 restore 谁先谁后）需真机或集成测试复现，代码路径已确认存在双写窗口。
- P2-11 长对话流式渲染卡顿量级需真机 performance 面板实测（60 条消息+公式）。
- Vue Flow 在节点数多（100+）时的拖拽/连线性能、MiniMap 开销，未测。
- 后端对过期审批、重复决定、canvas PUT 并发写入的实际拦截强度不在本审查范围，P2-3/P1-2 的前端修复不应依赖后端兜底假设。
- nodeSchema.test.mjs 是否当前全绿未运行（遵任务约束未跑构建/测试），P3-5 的 aggregator 断言按代码直读判断脱节，建议修复时先跑一遍确认。
