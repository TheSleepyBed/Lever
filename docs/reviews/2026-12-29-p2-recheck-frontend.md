# P2 复核（前端，v0.30 当前代码）

> 日期：2026-12-29。范围：`2026-12-29-03-frontend-canvas-chat.md` 全部 14 条 P2，
> 对照当前 `frontend-src/src/`（含 v0.27 前端修复、v0.30 时序/流式/审批卡改版）。
> 只读复核，未改代码。
> 计数：**已修 2 / 仍存在真 bug 11 / 设计权衡影响小 1**。

## 已修（2）

- **P2-3 审批决定**：已修。`App.vue:743-768` per-id busy、expired 入口拦截、
  回退旧接口仅限 404/405/501；三按钮均禁用 expired/busy（`App.vue:1331-1334,1432-1434`）。
  残留小点：回退请求不带 always_allow，但仅在主路由未实现时触发，影响极小。
- **P2-5 配方库 busy 卡死**：已修。`Canvas.vue:458-460` recipesCall 内 catch 转
  `{ok:false,err}`，各调用点 try/finally 复位（`Canvas.vue:463,547-612`）。

## 设计权衡 / 影响小（1）

- **P2-12 聊天历史明文 localStorage**：仍如此（`Chat.vue:181-186`，登出
  `App.vue:410` 不清）。单人本地工具场景下属产品取舍；配额失败静默吞掉
  （`Chat.vue:185` 二级降级后仍 catch）是其中唯一真小 bug，建议顺手加 toast。

## 仍存在真 bug（11）

### P2-1 生成中切页：Chat 卸载后旧闭包双写 + 定时器泄漏
- 证据：`Chat.vue:307` onUnmounted 只置 `alive=false`；thinkTimer（129）、
  leaseTimer（99-102）、restoreTimer（173,471）卸载均不清理；`App.vue` Chat 为 v-if。
- 触发：生成中切页再切回，旧组件 save 与新组件 restorePendingGeneration
  2 分钟计时竞态，可能出现假超时错误；多次进出累积 lease 轮询。
- 修法：onUnmounted 清全部 timer；restore 计时触发前重读 localStorage
  确认回复未落盘；或生成状态提升 App 层 / KeepAlive。

### P2-2 pollWorkflow 状态串话（主体已修，残留两点）
- 已修部分：失败退避重试上限 30 次（`App.vue:497-500`）、800ms 间隔、
  localStorage 恢复轮询（518-522）；双工作流实际可并发（wfPolling 只挡同 id）。
- 残留：合并状态只按 node id 写当前 `S.nodes`（`App.vue:503-513`），运行中
  载入另一画布（节点 id 常用 n1/n2）会把旧状态写进新画布；terminal 集合
  不含 `unknown`，unknown 工作流轮询满 7200 轮（约 96 分钟）才停。
- 修法：合并前校验当前画布 workflow id；unknown 视为终态。

### P2-4 「测试连接」实际保存设置且无告知；保存/测试网络异常无提示
- 证据：`App.vue:914-923` testSettings 无 catch，文案只说「只查 /models」；
  后端 `internal/api/settings.go:158-162` test 带 body 先 SaveSettings+Update。
  saveSettings 同样无 catch（`App.vue:903-913`）。
- 触发：改 base_url 点测试，旧端点已被替换（含 clear_api_key 真清）；断网保存无反馈。
- 修法：文案明示「测试会先保存」或后端拆纯测试；两者补 catch 写 setResult。

### P2-6 导入预览后改文本不失效；存库超时可能已存导致重复配方
- 证据：`Canvas.vue:1096` importText textarea 无 @input 清 importPreview；
  `Canvas.vue:737-745` Promise.race 超时但 recipesCall 未传 AbortSignal，
  请求仍在服务端执行。
- 触发：预览后改 JSON 再确认，导入旧预览；存库超 30 秒后用户再保存得重复配方。
- 修法：textarea @input 清预览；存库传 signal 真取消，或超时后 GET 核对。

### P2-7 并行多类型连线被判重复；DTO 回读边降级丢 branch
- 证据：`Canvas.vue:173-175` 重复判定只看 from/to/branch（custom 例外）；
  `lib.js:255` 导入去重 key 同样不含 kind/handle；
  `internal/api/api.go:966` DTO edges 恒 kind:envelope、无 branch。
- 触发：同对节点连 text+json 第二条被拒；含分支工作流回读后 branch 丢失。
- 修法：判定 key 加入 sourceHandle/targetHandle/kind；DTO 带回 branch/handle。

### P2-8 模板填参不完整
- 证据：`Canvas.vue:519-529` fillParam 只扫 objective/config/inputs，不扫
  name/edges、不回写 workflowParams；`NodeParams.vue:45` validate 通过即删
  全部 missingParams，而 validate 不查 `{{param.x}}` 占位符。
- 触发：参数在节点名/边分支上，填后占位符残留但红框消失；缺参节点改
  无关字段红框消失。运行被后端拦，UI 显示假就绪。
- 修法：fillParam 扫全部字段+edges 并回写参数定义；missing 只在占位符
  确实消失后按名清除；validate 增加占位符检查。

### P2-9 节点参数校验与字段语义不一致（部分被服务端校验缓解）
- 证据：`nodeSchema.js:55` search query req:1 但 placeholder 写可留空；
  validate（nodeSchema.js 约 424-441）不查 number min/max；
  `NodeParams.vue:42-44` JSON 草稿解析失败静默保留旧值无提示；
  custom json 字段对象值渲染 `[object Object]`；drafts 只按 f.k 存。
- 缓解：v0.30 服务端 canvas problems 已查范围/路径，运行前有拦截；
  但 search 空 query 仍被前端 validate 拦（合法上游喂词走不通），
  JSON 假保存仍在。
- 修法：search query 去 req；validate 查 min/max；草稿错误行内提示并阻止运行。

### P2-10 normalizeNodeParams 静默改写语义；custom 缺 execution 渲染崩溃
- 证据：`nodeSchema.js:310` code preset shell→python 静默；
  `nodeSchema.js:348` 非 llm/skill/custom 清 objective；
  `NodeCard.vue:12` `cdef().execution.kind` 无可选链，custom_definition
  缺 execution 时整块画布白屏。
- 修法：迁移改动进导入预览 warnings；shell 明确报错；NodeCard 可选链+坏定义占位卡。

### P2-11 Markdown 全量重渲染；占位符控制字符可伪造
- 证据：`Chat.vue:129` thinkTimer 250ms 触发整列表重渲染，模板 v-html
  renderMd 无缓存；`markdown.js:11,20,51,102` `\u0001N\u0001`/`\u0002N\u0002`
  占位，用户文本含字面序列会被替换或拼出 "undefined"。
- 修法：renderMd 按消息缓存；入口剥离 \u0001/\u0002 或随机哨兵。

### P2-13 导出剥离秘密靠字段名正则
- 证据：`Canvas.vue:324-333` stripSecrets 只按 key 名匹配：字符串值里
  `?api_key=xxx`、Bearer 令牌漏剥；`max_tokens` 等含 token 的正常字段被误剥；
  `Canvas.vue:369-374` 导出名恒 `recipe.json`、配方名恒 workflow。
- 修法：字符串值扫常见秘密模式并导出前提示；字段名精确集合；导出名用工作流名。

### P2-14 能力缺失判定不完整 + 假复制/恒禁用按钮
- 证据：`App.vue:560-566` computeMissing 只查 skill/mcp preset，custom
  定义缺失/模型未配置/search/browser/dsh 不可用不进 missing；
  source 恒 '' 使「一键安装」恒禁用（`Canvas.vue:935`）；
  「跳转搜索」只 toast 已复制、未写剪贴板（`Canvas.vue:936`）。
- 修法：missing 纳入 custom/模型/search/browser/dsh；真写剪贴板或改文案；
  无 source 时隐藏安装按钮。

## 建议修复顺序

1. P2-14 假复制 + P2-4 测试保存告知（假成功类，改动小）
2. P2-1 定时器清理 + P2-6 预览失效（时序/数据类）
3. P2-7/P2-8/P2-9（画布语义类，配合服务端校验）
4. P2-10/P2-11/P2-13/P2-2 残留
