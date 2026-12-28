# v0.28 画布底部审批卡审查（v0.30 轮）

审查对象：`docs/fixes/2026-12-29-v028-审批卡不显示.md`、
`frontend-src/src/App.vue` approval dock（约 1205–1221 行）与
`decide()`（约 665–690 行）、`frontend-src/src/style.css`
`.approval-dock/.approval-card`（约 349–359 行）、
`internal/api/routes.go` `mergedApprovals`（791 行起）/
`decideApproval`（946 行起）/ `handleDecideApproval`。
对照截图 `your_files/lever-screenshots/44-v028-approval-dock.png`。
只读审查，未改代码。行号为审查时快照，主 agent 并行改动后可能漂移。

## 结论先行

方向对：审批卡就地出现在画布底部、与审批中心共用同一份
`S.approvals` 数据和同一个 `decide()`，没有第二套状态，这是最
重要的正确决定。轮询补 `/api/approvals` 也确实修了根因。

但 dock 目前是审批中心的**信息阉割版**：中心有的命令、范围、
可逆性、内容哈希、过期时间、代码/diff，dock 全没有；高风险
批准按钮在中心是红色危险样式、dock 里是普通主按钮；「始终
允许此类」在无 action/path 的卡上点了等于没点（后端静默不写
白名单，用户却以为已生效）。这三条是本轮必改的真问题。其余
是多卡排队、决定后同步竞态、移动端遮挡与美术统一问题。

无 P0。P1 共 5 条，P2 共 8 条。

---

## 1. 合理性审查

### 1.1 数据流与轮询时序

- 单一数据源：dock 与审批中心都渲染 `S.approvals`，`decide()`
  共用（App.vue:1206 与 1288 两处 `v-for="a in S.approvals"`，
  同一 `decide(a,...)`），不存在两处状态不一致的可能。拒绝
  原因 `rejectReasons[a.id]` 也是共享的，在 dock 写一半切到
  中心不丢。这一点设计正确，不要拆。
- 轮询：`refreshStatus` 4 秒一轮带 `/api/approvals`
  （App.vue:316–336），切到审批/任务中心立即刷（:243）。
  审批挂起后最迟 4 秒弹卡，可接受；但 `statusBusy` 守卫会
  **丢弃**忙时触发的刷新（:317），且 `document.hidden` 时
  整轮跳过——切回标签页后要等下一个 4 秒 tick 才弹卡。建议
  `visibilitychange` 回前台时立即 `refreshStatus()`（这也是
  用户说的「前端更新时序」类 bug 的同类修法）。
- **P2 竞态**：`decide()` 成功后 `loadLive()` 不 await
  （App.vue:686），`finally` 立即清 `decideBusy`。卡在
  loadLive 完成前仍可点，二次点击会发出第二次 decide，
  后端返回 already-decided 错误 toast，用户困惑。更糟：
  决定前已在途的 `refreshStatus` 若在 loadLive 之后返回，
  会把旧的待审批列表写回 `S.approvals`，已决卡「复活」
  最多 4 秒。修法：decide 成功后先本地乐观移除该卡
  （`S.approvals=S.approvals.filter(x=>x.id!==a.id)`），
  再 `await refreshStatus(true)`；给 approvals 写入加单调
  序号守卫（请求发起时取 seq，返回时只接受最新 seq 的
  结果），loadLive 与 refreshStatus 共用同一 seq。
- decide 成功走全量 `loadLive()`（17 个接口）只为刷新一张
  卡，慢且会连带重置一堆列表；改 `refreshStatus(true)`
  足够（system/tasks/approvals/workflows 都在里面）。

### 1.2 与审批中心去重一致性

- 后端 `mergedApprovals` 三源合并：scheduler 待审批节点、
  engine 卡、storage 任务行，去重键
  `workflow_id/node_id/task_id`（routes.go:795–807）。
  scheduler 派生卡与 engine 卡同 wf/node 时只留 scheduler
  版并 enrich 详情——正确。
- **P2**：去重键不含 id，同 wf/node 的两张不同 engine 卡
  （如重跑生成新卡、旧卡未决）会被静默吞掉一张；storage
  任务行带 `workflow_id` 且 `task_id` 非空时与同 wf 的
  engine 卡键不同，可能同屏出现两张语义重复的卡。建议键
  改为优先 id、scheduler 派生卡才用 wf/node 键。
- **P2**：合并结果无统一排序（scheduler 按队列序、engine
  按创建序、storage 按创建序拼接）。多卡时顺序不等于
  「谁先挂起谁先批」。建议按 `created_at/since` 升序排，
  dock 只展示队首（见 1.6）。

### 1.3 决定后状态同步

- 后端 `decideApproval` 串行锁 + 已决卡不可复活
  （routes.go:946–952），前端重复点击不会重复执行，
  安全底线在。问题只在 1.1 的 UI 竞态。
- 批准后工作流继续跑，画布节点状态靠 pollWorkflow/轮询
  更新，与卡消失不在同一帧，可能出现「卡没了但节点还
  显示等审批」数秒。建议 decide 成功后同时触发一次
  workflows 刷新（`refreshStatus(true)` 已含）。

### 1.4 过期 / 已决卡

- **P2**：dock 不显示过期时间。`a.expired` 只有 engine 卡
  经 `enrichApprovalDTO` 才有（routes.go:776–779）；
  scheduler 派生卡与 storage 任务卡无 `expires_at/expired`
  字段。已过期 engine 卡仍留在 dock，按钮全灰、无任何
  说明，用户不知道为什么点不了、也不知道该去哪处理
  （中心同样灰但至少有过期文案 `expiryText`）。修法：
  dock 显示 `expiryText(a)` 一行；`a.expired` 时卡面
  加「已过期（fail-closed）」chip 并提供「知道了」本地
  隐藏（或后端 merged 时直接把过期卡移入 history 不再
  进 pending 列表——更干净，但要确认 Wait 语义）。
- 已决卡不会进 pending 列表（后端保证），前端无残留问题，
  除 1.1 的复活竞态。

### 1.5 always_allow / 拒绝原因 / 风险信息完整性

- **P1 always_allow 假生效**：dock 对所有卡无条件显示
  「始终允许此类」（App.vue:1215），但后端仅当卡上记录了
  action/path 才写白名单（routes.go `handleDecideApproval`
  中 `cardAction/cardPath` 为空则跳过且不报错）。scheduler
  派生卡、storage 任务卡、多数 approval 节点卡 action/path
  为空，点了和「批准一次」完全一样，用户却以为已设永久
  放行。修法：`v-if="a.action||a.path"` 才显示该按钮；
  或后端在未写白名单时返回 `whitelist_skipped` 让前端
  toast 说明。前者一行，后者更诚实，建议都做。
- **P1 风险信息阉割**：dock 只有标题、风险 chip、detail、
  文件清单。中心有的**命令清单、范围、可逆性、内容哈希、
  发起/过期时间、代码/diff**（App.vue:1293–1313）dock
  全缺。审批的本质是「看清再批」，在画布上顺手批一张
  没显示命令的删除/执行卡，等于把 v0.27 辛苦补上的
  detail/hash 又藏起来。且风险 chip 本身有 bug：scheduler
  卡的 risk 是 `side_effect` 原值（routes.go:841
  `fmt.Sprint(p["side_effect"])`），截图 44 里显示
  「风险 read_only」——不是 L0–L4，`riskChip` 落到默认
  warn 黄色，只读卡反而显黄。修法：后端把 side_effect
  映射为风险等级或单独字段 `side_effect`，前端 chip
  显示「只读/写文件/执行」人话；dock 至少补：命令
  （有则列）、可逆 chip、过期一行、hash 短码，detail
  改折叠（见美术节）。
- **P1 高风险按钮不危险**：中心 L3 批准是 `btn danger`
  红底文案「批准一次（高风险）」（App.vue:1312），dock
  永远 `btn primary` 紫底「批准一次」（:1214）。同一动作
  两处危险度表达不一致，dock 又是更容易顺手点的那个。
  修法：dock 与中心共用同一套按钮逻辑（抽组件或至少
  复制条件），L3/L4 红底 + 文案带「高风险」，且
  always_allow 在 L3+ 应隐藏或二次确认。
- 拒绝原因：必填校验前后端都有（App.vue:669、
  routes.go reason_required），dock 输入框与中心共享
  状态，好。但 dock 输入框无 label（仅 placeholder），
  见无障碍。拒绝后原因反馈给 agent 的链路不在本次范围。
- unknown_review 卡（服务中断后节点结果待确认）在 dock
  与普通审批长得一样，批准语义其实是「确认后重跑」，
  只有 detail 里写了。建议 dock 对 `a.kind==='unknown_review'`
  换标题图标与按钮文案「确认并重跑/标记失败」。

### 1.6 多卡排队

- **P2**：所有卡纵向全展开堆在 dock 里（App.vue:1207
  v-for 全渲染），dock `max-height:55vh;overflow:auto`
  （style.css:351）。3 张卡就遮住大半画布，且每张的
  detail 无高度上限（`<p>` 全文，:1210），一张长 detail
  就能把批准按钮顶出可视区，要在 dock 里滚动找按钮。
  Muse 式做法是**一次一张**：只展示队首卡 + 「还有
  N 张待审批」计数与「下一张」或处理完自动进下一张。
  建议：dock 只渲染 `S.approvals[0]`，头部加计数 chip
  `1/N`，其余去审批中心；或折叠成手风琴。detail 限高
  120px 内滚或默认折叠两行「展开」。
- 卡出现动画每张都播 pop，多卡同时挂起时齐跳；只给
  队首播即可。

### 1.7 画布外页面是否该弹

- 现状：仅 `S.view==='canvas'` 弹（App.vue:1206），其他
  页靠导航徽标（:1178）+ 状态栏计数（:1689）。用户在
  对话中心派任务、工作流在后台挂起审批时，对话页无任何
  提示，要自己发现徽标。对「主 agent 派发后睡觉」的
  用法，审批恰恰常在用户看对话/任务中心时发生。
  建议：不要把完整 dock 搬到所有页（遮挡聊天输入框），
  做**全局瘦身提示条**：非画布页顶部/右下出现一条
  毛玻璃小条「⏳ N 个审批等待处理 → 查看」，点击跳
  审批中心（或画布）；新卡到达时 toast 一次（按 id
  去重，只提示新增）。画布页保持完整 dock。
- 另外 dock 渲染的是**全部**审批（含子任务 storage 卡、
  非当前画布工作流的卡），在画布上弹一张与当前工作流
  无关的任务审批会让人误以为是当前图挂起。建议 dock
  优先/只显示 `workflow_id` 与当前运行工作流相关或
  kind 为 scheduler/engine 的卡，任务类卡只进计数提示；
  至少在卡上标明来源（工作流名/节点或任务标题）——
  现在 dock 连 workflow_id/node_id 都不显示（中心有，
  :1292）。

### 1.8 移动端遮挡

- **P2**：dock `position:fixed;bottom:18px;width:min(680px,
  100vw-32px)`（style.css:349–351）。移动端底部有 rail
  导航（order:2 + safe-area，style.css:84）与状态栏，
  dock 直接压在导航和状态栏上（截图 44 桌面版已压住
  minimap、图例、状态栏大半）。iOS 键盘弹起时 fixed
  bottom 不随键盘上移，拒绝原因输入框会被键盘盖住。
  修法：`bottom:calc(18px + env(safe-area-inset-bottom))`，
  ≤820px 时 `bottom:calc(76px + env(safe-area-inset-bottom))`
  给底部导航让位，`max-height:55dvh`（dvh 随键盘/地址栏
  变化），宽度 `calc(100vw - 24px)`；桌面端考虑给
  minimap/图例让位或 dock 右偏（见美术节定位建议）。
- z-index 60：高于画布 dock(30)/picker(41)、低于 modal
  (90)/toast(99)，层级合理；但能力面板 cappanel(27) 打开
  时审批卡压其上，两者同时出现会互相遮挡，属可接受
  （审批优先），美术上用毛玻璃区分层级即可。

### 1.9 键盘 / 无障碍

- **P2**：`role="alertdialog"`（App.vue:1207）但无
  `aria-label/aria-labelledby`、无焦点管理：屏幕阅读器
  不知道弹了什么；键盘用户 Tab 顺序要穿过整个画布才
  到卡。反过来也不要自动聚焦「批准」按钮（回车误批）。
  建议：卡容器 `tabindex="-1"` + `aria-labelledby` 指向
  标题 id，新卡出现时把焦点移到卡容器（不是按钮）；
  另设 `aria-live="polite"` 隐藏区播报「有新的审批
  等待处理」。Esc 不应关闭（审批不能被随手关掉），但
  应能把焦点送回画布。
- 拒绝原因输入框无 `<label>`（中心有），placeholder
  不能代替 label；补 `aria-label="拒绝原因（拒绝时必填）"`。
- 标题里的 ⏳ emoji 与项目「不用 emoji 做 UI 图标」的
  既有风格不一致（导航全是 SVG），且读屏会念出。换
  内联 SVG 时钟/盾牌图标 + 风险色点。
- 已有 `prefers-reduced-motion` 全局兜底（style.css:234），
  pop 动画会被压到 .01ms，好。

### 问题清单汇总

| 级别 | 问题 | 证据 |
|---|---|---|
| P1 | dock 风险信息阉割：无命令/范围/可逆/hash/过期/code | App.vue:1207–1219 vs 1288–1313 |
| P1 | always_allow 无 action/path 时假生效 | App.vue:1215；routes.go handleDecideApproval |
| P1 | L3 高风险批准 dock 非危险样式 | App.vue:1214 vs 1312 |
| P1 | 风险 chip 显示 side_effect 原值（read_only 显黄） | routes.go:841；截图 44 |
| P1 | detail 无限高，批准按钮可被顶出可视区 | App.vue:1210；style.css:349–351 |
| P2 | decide 后卡残留/复活竞态、无乐观移除 | App.vue:686、316–336 |
| P2 | 多卡全展开堆叠，无排队/计数 | App.vue:1207 |
| P2 | 过期卡灰按钮无说明、无出路 | App.vue:1214–1216；routes.go:776 |
| P2 | 非画布页无提示；dock 混入无关任务卡且不标来源 | App.vue:1206 |
| P2 | 移动端压导航/状态栏、键盘遮输入框 | style.css:349–351、84 |
| P2 | alertdialog 无 label/焦点/播报，输入框无 label | App.vue:1207、1211 |
| P2 | 合并去重键吞卡/重复卡、无统一排序 | routes.go:795–807 |
| P2 | unknown_review 与普通审批同貌同文案 | App.vue:1207–1219 |

---

## 2. 美术改进（对照现有设计语言）

现有语言：石墨灰 `--bg/--surface/--ink`、毛玻璃
`--glass + blur(18px)`（rail/topbar/statusbar）、画布
液态玻璃 dock（Canvas.vue:1164 起，blur(24px) saturate(1.8)
+ 内高光 + 渐变面）、苹果灵动弹簧 `--spring:
cubic-bezier(.22,1.32,.36,1)`（style.css:132）、开关绿
`#22c55e`、按钮按下内阴影、圆角 14–18px、chip 胶囊。

现状 dock 的问题：`background:var(--surface)` 实心白卡
（style.css:352），与画布上所有毛玻璃浮层（titlepill、
dock、cappanel）不是一个材质，像贴上去的系统弹窗；
阴影 `0 18px 50px rgba(0,0,0,.28)` 比项目 `--shadow`
重一档；无风险色标识，整卡素白，扫一眼分不清轻重；
⏳ emoji 破坏图标体系；按钮区与正文无分隔。

### 2.1 材质：液态玻璃（直接可落地的 CSS）

```css
.approval-dock{position:fixed;left:50%;transform:translateX(-50%);
 bottom:calc(18px + env(safe-area-inset-bottom));z-index:60;
 width:min(640px,calc(100vw - 32px));
 display:flex;flex-direction:column;gap:10px;
 max-height:min(55dvh,560px);overflow:auto;scrollbar-width:thin}
.approval-card{position:relative;border-radius:20px;padding:16px 18px 14px;
 color:var(--ink);
 background:linear-gradient(150deg,
  color-mix(in srgb,var(--surface) 72%,transparent),
  color-mix(in srgb,var(--surface) 52%,transparent) 55%,
  color-mix(in srgb,var(--surface) 62%,transparent));
 backdrop-filter:blur(24px) saturate(1.8);
 -webkit-backdrop-filter:blur(24px) saturate(1.8);
 border:1px solid color-mix(in srgb,var(--ink) 13%,transparent);
 box-shadow:inset 0 1px 0 color-mix(in srgb,#fff 55%,transparent),
  inset 0 -1px 0 color-mix(in srgb,var(--ink) 8%,transparent),
  0 22px 50px rgba(10,10,25,.22);
 animation:approval-pop .5s var(--spring) both}
@keyframes approval-pop{
 from{opacity:0;transform:translateY(28px) scale(.96)}
 60%{opacity:1}
 to{opacity:1;transform:none}}
```

与 Canvas `.dock` 同配方（blur 24 / saturate 1.8 / 内高光），
只是不透明度略高（审批要读字，72/52/62 vs dock 的
58/30/44），保证 detail 长文本可读。暗色模式下
`color-mix` 自动跟随 `--surface`，无需单独写。

### 2.2 风险色带与图标

卡左缘 3px 风险色带 + 标题前风险色点，一眼分级：

```css
.approval-card::before{content:"";position:absolute;left:0;top:14px;
 bottom:14px;width:3px;border-radius:99px;background:var(--warn)}
.approval-card.risk-ok::before{background:var(--ok)}
.approval-card.risk-err::before{background:var(--err)}
.approval-card.risk-err{border-color:color-mix(in srgb,var(--err) 45%,transparent)}
```

模板：`:class="'risk-'+riskChip(a.risk)"`。标题去掉 ⏳，
换 18px 内联 SVG 盾牌（复用导航 approvals 图标 path，
App.vue:24），颜色 `var(--warn)`，L3+ 用 `var(--err)`。
风险 chip 文案人话化：「只读」「写文件」「执行命令」
「删除」优先于 L 等级；等级保留为次要信息
`风险 L2 · 写文件`。

### 2.3 结构与信息层级

建议卡内结构（自上而下）：

1. 头行：盾牌图标 + 标题（15px/700，单行省略）+
   计数 chip `1/N`（多卡时）+ 风险 chip。
2. 来源行（muted 12px）：`工作流名 · 节点 node_id` 或
   `子任务 · role`，右端过期倒计时。
3. detail：默认限高两行半（`max-height:3.9em;overflow:hidden`
   + 「展开」按钮切换 `.open{max-height:160px;overflow:auto}`），
   mono 字体仅用于命令/路径段。文件清单与命令合并为
   一个「影响范围」小节：文件每行一个（mono 12px、
   muted），命令带 `$` 前缀；超过 4 行折叠「还有 N 项」。
4. 元信息行：可逆 chip、hash 短码（mono，点击复制）、
   范围一句话。没有的字段不占位。
5. 分隔线 `border-top:1px solid color-mix(in srgb,var(--ink) 8%,transparent)`
   后是拒绝原因输入（高度压到 36px，`padding:7px 12px`）
   与按钮行。

按钮行：批准一次（primary；L3+ danger 红底文案
「批准一次（高风险）」）、始终允许（仅 action/path
存在时，ghost 样式）、拒绝（danger-o）、审批中心
（sm 文字按钮靠右）。按钮高 34px、圆角 999px 与全站
`.btn` 一致；批准按钮可加开关绿点缀？不建议——绿在
本项目是「开关开/成功」语义，批准用 accent 紫、高风险
红、拒绝描边红，三色已够。决定中（decideBusy）按钮
文案换「处理中…」并加 spinner，避免用户以为没点上。

### 2.4 定位与遮挡

- 桌面：居中没问题，但给底部图例/minimap 让位——
  `bottom:64px` 或 dock 出现时给画布容器加 class 让
  legend 淡出（`opacity:0;pointer-events:none;transition:.3s`）。
  推荐后者，审批时图例无用。
- 移动 ≤820px：`bottom:calc(84px + env(safe-area-inset-bottom))`，
  `width:calc(100vw - 20px)`，`max-height:60dvh`，
  按钮行允许换行且每按钮 `flex:1 1 40%` 保证触控面积
  ≥40px 高。
- 退出动画：决定后卡先播 `approval-out .3s var(--ease)`
  （translateY(12px) scale(.97) opacity 0）再移除，
  配合乐观移除，用户能感知「批掉了」；下一张卡以
  pop 动画补位。需要前端给移除加 300ms 延迟状态，
  或用 Vue `<TransitionGroup name="approval">` 实现
  enter/leave——推荐后者，顺带解决多卡增删动画。

### 2.5 非画布页提示条（配合 1.7）

```css
.approval-nudge{position:fixed;right:18px;
 bottom:calc(52px + env(safe-area-inset-bottom));z-index:60;
 display:flex;gap:10px;align-items:center;padding:10px 14px;
 border-radius:999px;cursor:pointer;
 background:var(--glass);backdrop-filter:blur(18px) saturate(1.6);
 border:1px solid color-mix(in srgb,var(--warn) 45%,transparent);
 box-shadow:var(--shadow);animation:approval-pop .5s var(--spring) both}
```

文案「⏳→SVG N 个审批等待处理」+ 箭头，点击跳审批中心。
与 toast 同为胶囊毛玻璃，不抢戏。

---

## 3. 本轮必改最小清单（建议主 agent 实施顺序）

1. **always_allow 条件显示**：dock 与中心都
   `v-if="a.action||a.path"`；后端未写白名单时返回标记
   并 toast 说明。（P1，一行级）
2. **dock 信息补齐**：命令清单、可逆 chip、过期一行、
   hash 短码、来源行（工作流/节点或任务）；L3+ 批准
   按钮 danger + 「高风险」文案，与中心共用条件；
   unknown_review 换按钮文案。（P1）
3. **风险 chip 人话化**：后端 scheduler 卡 risk 不再
   塞 side_effect 原值（映射等级 + 单独 side_effect
   字段），前端 chip 显示「只读/写文件/执行」。（P1）
4. **detail 限高折叠**：默认两行半 + 展开，按钮永远
   可见；多卡只展示队首 + `1/N` 计数。（P1+P2）
5. **decide 同步**：乐观移除 + `await refreshStatus(true)`
   替代 loadLive；approvals 写入序号守卫防复活。（P2）
6. **材质统一**：换 2.1 液态玻璃 CSS + 风险色带 +
   SVG 图标去 emoji + 移动端 bottom/dvh 让位。（美术）
7. **过期卡出路**：dock 显示过期文案；过期卡移入
   history 或给「知道了」隐藏。（P2）
8. **无障碍**：aria-labelledby、焦点移卡容器、
   aria-live 播报、输入框 aria-label。（P2）

可延后：非画布页提示条（2.5）、合并去重键与排序
（routes.go:795）、TransitionGroup 退出动画、图例淡出。

验证建议：真模型跑 llm→approval 工作流复现截图 44
场景对比新旧；构造 L3 删除卡、长 detail 卡、3 卡排队、
过期卡、移动端 390px 宽各截一张；决定后立刻再点
同卡确认无二次错误 toast。
