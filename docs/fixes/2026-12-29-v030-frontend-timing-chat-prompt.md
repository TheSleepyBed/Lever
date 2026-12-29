# v0.30 前端更新时序 / 对话流式 / prompt 目录

## 1. 前端更新时序（审批中心不实时是同一类 bug）

根因盘点与修复（frontend-src/src/App.vue）：

- SSE `/api/events` 以前只写诊断日志，不触发任何状态刷新。
  现在事件（除 watchdog/heartbeat）300ms 防抖触发
  refreshStatus + 当前页 refreshView，审批/任务/节点卡
  ~300ms 内出现/消失，不再等轮询。
- 状态轮询只覆盖 system/tasks/approvals：能力、记忆、知识库、
  cron、备份、浏览器、环境、设置等页面切过去是旧数据。
  现在 LIVE_JOBS 统一定义，VIEW_JOBS 按页映射，切页立即刷新
  当前页 + 状态；轮询 4s→2.5s。
- refreshStatus 在途时新请求被直接丢弃（force 丢失）：改为
  pending 队列，当前轮结束立即补跑。
- loadLive 每次先清空全部数组（闪烁/失败变空）且并发 loadLive
  旧响应可覆盖新响应：只首次清 demo 占位，加 generation 守卫。
- 隐藏标签页回来不补刷：visibilitychange 立即 refresh。
- 画布草稿只推不拉：agent/其他标签改了画布，本地无编辑时
  2s 同步 tick 拉取 rev 变化并载入（有本地编辑仍走 409 冲突）。
- pollWorkflow 首个请求失败就停、刷新页面不恢复：失败退避
  重试（上限 30 次），last workflow id 存 localStorage，
  loadLive 后恢复轮询；间隔 1s→800ms。
- decide() 后全量 loadLive 且不 await，卡残留可二次点击：
  乐观移除 + refreshStatus。

## 2. 画布审批卡审查整改

子 agent 只读审查报告：
docs/reviews/2026-12-29-v030-canvas-approval-review.md
（无 P0，P1×5/P2×8）。本轮按其最小清单实施：

- dock 补齐范围/命令/哈希/过期/可逆/来源，detail 折叠限高；
- 「始终允许此类」只在有 action+path 时显示（以前假生效）；
- L3/L4 批准按钮红色危险样式与审批中心一致；
- 风险 chip 人话化（read_only→只读 绿色，不再黄色警告）；
- 多卡只展示队首 + 1/N 计数；过期卡给出路说明；
- 液态玻璃材质（blur24/saturate1.8/内高光）+ 左缘风险色带，
  ⏳ emoji 换 SVG 盾牌；移动端 bottom 让位导航 + dvh；
- 非画布页毛玻璃提示条（N 张审批卡等你决定）；
- aria-label。

## 3. 对话中心全流式 + 词汇动画（Chat.vue）

- 讨论模式主 agent 本就是 SSE：live 思考/正文改为 Markdown
  渲染（以前纯文本），StreamMd rAF 匀速揭示（按积压比例
  追赶）+ 呼吸光标 + 淡入模糊动画，词汇流动不跳块。
- 任务模式子 agent：taskSnapshot 接入 v0.29 的
  stream{thought,message,tool}，思考/工具/正文在派发消息内
  流式显示；轮询 3s→800ms。最终 JSON 信封不糊在正文里。
- 深度思考（讨论与任务）同走 StreamMd。

## 4. prompt/ 目录（主/子 agent 提示词整理）

根目录 `prompt/` 收齐全部 Markdown 提示词：main-agent.md、
main-chat.md、subagent-task.md（包装模板，含节点错误日志
位置）、subagent-direct.md、subagent-<role>.md ×7、
workflow-api-skill.md、node-llm/classifier/extractor.md。
`prompt/prompt.go` 用 go:embed 嵌入，运行时优先读磁盘
`prompt/*.md`（LEVER_PROMPT_DIR 可指定），改文件不用重编译，
删文件回退嵌入版。代码改动：daemon.AgentsMD()、api/chat
system、task.DefaultRoles、scheduler buildSubAgentPrompt/
executeDirect、compose builtin skill 全部改读 prompt 包；
internal/builtinskill 删除；configs/roles.yaml 只留工具/权限
（system_prompt 可选覆盖）；dsh/AGENTS.md 与
skills/workflow-api/SKILL.md 与 prompt/ 同步；根
workflow_api_skill.md 改为指针。

子 agent 知道节点错误日志位置：subagent-task.md、
main-agent.md、workflow-api-skill.md 均写明
GET /api/canvas problems[]、GET /api/workflows/{id}/nodes、
GET /api/tasks/{id} stream/events、GET /api/approvals、
诊断页与 data/logs/dsh.log。

## 5. 节点参数校验（前端部分）

nodeSchema.validateNodeParams 新增路径自然语言启发式
（句子标点/指令句式且无路径形状才报，binding 占位与真实
中文路径不误报）+ number 校验，节点卡上即时红字；
后端 problems 校验见
docs/fixes/2026-12-29-v030-node-param-validation.md。

## v0.30 同版修订（用户反馈）

- 审批框缩小一半（680→400px）放页面正中间，材质与右侧工具栏
  dock 同配方液态玻璃（渐变 surface/blur24/saturate1.8/内高光），
  盾牌改反色方块与 dock 添加按钮一致。
- 提示词瘦身去污染：主/子 prompt 只留骨干+方法，对用户态度
  （自然易懂专业）与对代码态度（先读后改/根因/自测）分开写；
  workflow-api-skill 6.1KB→3.1KB，main-agent 英文规则改中文骨干。
- 路径规则（用户）：agent 拿到工作区绝对路径（子 agent prompt/
  直连/对话中心注入），文件一律绝对路径；工作区内免批（含覆盖）；
  工作区外绝对路径审批一次后自动记住 action+path，不再弹卡。
- 目录归类（用户）：skills 正源 skills/workflow-api/SKILL.md
  （删 prompt 副本+根指针），MCP 进 server/mcp/，dsh/deploy 进
  server/，契约/API/Release 进 docs/，删 dsh/AGENTS 同步副本、
  双份配置、启动脚本；相对路径锚定 exe 目录，双击 exe 即可。
