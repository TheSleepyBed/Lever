# AGENT_BUSINESS_AUDIT — Phase 0 只读审计（v0.40）

日期：2026-12-30。范围：当前 `Lever_reconstruction` 源码，未改任何生产代码。
目标业务模型：单主 Agent + 阶段状态机。结论均带 file:line 证据。

## 0. 总结论

1. **产品内没有主 Agent 运行循环。** 讨论模式=无工具直连模型一问一答；任务模式=用户原文直接建一个 planner 子任务。`prompt/main-agent.md` 零调用方、从未注入（`internal/agent/daemon/dsh.go:281-284`）。
2. **上下文不共享根因：后端没有 Conversation 实体。** 前端单会话单历史，payload 两模式同形含完整 messages；后端讨论用历史、任务丢历史只取当前 text（`frontend-src/src/components/Chat.vue:535-541`、`internal/app/chat/chat.go:319-354,360-382`）。
3. **JSON 泄漏主责在代码。** 信封无正文字段+prompt 压 summary 是源头；`collab.go:101-103` 原始 JSON 冒充 `data.content`、`dto.go:226-227` 提升顶层、`Chat.vue:343-345` 优先显示 content，是放大器。任务中心已解析信封，聊天页没同步。
4. **Workflow 创建≈立即运行**，无方案级确认；text2workflow 的 confirm 是调用方自填布尔，agent 可自填 true。
5. **计划链断裂**：planner 产出即终点；Proposal 纪律层与 ParseRestrictedDraft 是死代码。

## 1. 会话与上下文

- 前端会话 `{id,title,msgs,opt}` 存 localStorage `pa-chat-sessions-v1`，注释"后端无历史接口"（`Chat.vue:140-153`、`storage.js:17-19`）；模式=`opt.taskMode` 布尔（`Chat.vue:713-714`）。后端请求无 conversation_id（`internal/app/chat/chat.go:56-84`），SQLite 无 conversations/messages 表，Task 无 conversation_id（`entities.go:14-35`）。
- 双存储双组装器：前端 localStorage UI 历史；后端仅任务落 SQLite tasks/events/result_json，讨论不落库。组装器：`Discuss()` 多轮 messages vs `CreateTask()+buildSubAgentPrompt()` 单 prompt。
- 工作模式有效输入=当前 text（引用+原文）+当前附件路径摘要+workspace 文本+planner 模板；历史/历史附件/reasoning/工具/搜索/thinking 全丢弃；messages 仅兜底取最后一条 user（`chat.go:324,331-349`）。
- 无主 Agent 会话实体：讨论无状态重放历史（请求无 tools 字段 `conversation.go:102-111`）；任务每次新建一次性 ACP session（`acp.go:815-855`），无 session/load/resume。模式切换不建 session，执行任务才建。
- 子 agent 只拿 objective+context，不继承历史（`collaboration.go:76-81`）；聊天任务 context 连历史摘要都没有。共享单向：成功任务结论进后续讨论，讨论进不了任务（`Chat.vue:287-298`）。
- 截断无压缩：前端存 60 条/发 40 条，后端 40 turn/120KB 字节硬截，超长砍半重试不回写（`chat.go:38-44,293-317`）。附件：讨论历史附件只给路径、末轮图片内联≤4 张；任务只当前附件路径，ACP 纯 text。
- 恢复丢失面：讨论刷新无法重接 SSE、重试可能重复生成（无幂等）；任务后端恢复完整（queued 重入队、running 过期 unknown 不重跑），但聊天回填只恢复 active 会话最后一条未完成派发（`Chat.vue:433-444`）；只读角色重试 stream 事件可能重复；message/thought/tool 交错顺序丢失。

## 2. 主 Agent 与任务执行

实际调用链：

```
Chat.vue:535 POST /api/chat → api/chat.go:21 分发
├─ discuss → app/chat:360 Discuss → Gateway → provider /chat/completions（SSE，无 tools）→ {reply,reasoning}
└─ task → app/chat:323 CreateTask(role=planner,无历史) → app/tasks Create → task Submit(queued)
   → task Run FIFO → executeOne(认领/租约/权限门) → ACPExecutor
   → dsh 一次性会话 或 直连降级 → Envelope → result_json
前端 pollTask 轮询回填
```

- 子 agent 三入口：聊天任务、collaboration MCP dispatch、workflow dispatch/llm 节点。结构问题：Depth 守卫环境变量只读不写（防线失效）；子 agent 嵌套 dispatch 与父任务模型租约死锁；MCP 派发丢 ParentID；工具白名单仅 prompt 级，runtime 不限制。
- Task 生命周期状态机与权限门/审批卡/hash 绑定是真机制（`service.go:777-1221`）。
- 无自动审核：ok 信封直接 completed；reviewer 只是可选角色无人自动派。
- 现有确认全是执行途中权限审批，无执行前方案确认。planner 只计划无后续；discipline.go Proposal、ParseRestrictedDraft 生产零引用。

## 3. JSON 问题全链

- Provider：讨论路 reasoning/content/tool_calls 分离（tool 只观测不执行）；单轮 Chat 路丢 reasoning；dsh 路 ACP message/thought 分开累积。源头不混。
- 归并三步：① 信封无 body 字段、prompt"只输出 JSON summary 一句话"（`subagent-task.md`、`task.go:73-80`，summary 截 2000）；② `ParseSubAgentEnvelope` 贪婪截取（`collab.go:409-437`）；③ `attachSubAgentData` 原始 JSON 全文写 `data.content/output/raw`（`collab.go:89-106`）。
- 展示：DTO 提升顶层 content（`dto.go:226-227,267-269`）；聊天优先 content、summary 第四（`Chat.vue:343-345,379,659`）→ 裸 JSON；且污染后续讨论历史。任务中心已解析信封只显 summary（`TasksPage.vue:167-182`），折叠区仍显原文。workflow llm 节点同病，解析失败整节点 failed。
- 定性：prompt/契约源头 + 代码放大器，主责代码；三处任一改对即可止血，完整修复需结果协议（Phase 4）。

## 4. Workflow 现状

- 只存不跑：画布草稿 canvas.json、配方库 recipes.json、模板载入画布、agent-ui load_*。
- 创建即跑：POST /api/workflows、画布 run、模板 run、agent-ui run_workflow/run_current、cron。Submit 本身就是启动，无 draft/ready 两段式。
- 主 Agent 调用：讨论模式无工具不能；子 agent 纸面能力齐全（workflow-api skill+agent token 白名单），但 token 未注入 dsh 会话环境，链大概率断。collaboration MCP 无 workflow 工具。
- 确认：text2workflow confirm 自填非人类确认；其余运行入口无确认，刹车只有途中审批卡/权限模式。

## 5. CSS 盘点

- 圆形按钮方形框：全局 button 无 outline/tap-highlight 重置（`style.css:5`），默认 focus outline 与移动 tap highlight 按矩形盒绘制；全局 button:active inset 阴影叠加（`style.css:48`、`tokens.css:70`）。
- ❌ 大方块：`.dismiss-x` 40px 透明方形命中盒无 border-radius，可见圆仅内部 22px span，全局按下阴影画满 40px 方盒（`style.css:387-395`）。
- 发光节点层叠：`.node.run::before` z-index:-1 整块渐变，平时沉祖先被卡面盖；hover/选中/抖动 transform 新建堆叠上下文，负层级翻到卡面之上洗白正文（`NodeCard.vue:77-122`）。run::after 继承 tooltip 的 z-index/width/transform 未重置。
- 绿色按钮：无现成实心绿类；.btn 变体 primary 紫/dark/danger。可用令牌 `--ok`（浅 #1c8a54/深 #3fb97c），建议新增同构 `.btn.ok`。

## 6. 可复用能力与兼容风险

复用：Task Engine 状态机/租约/审批卡/hash 钉、Model Gateway、Agent Runtime Adapter、Workflow 画布/配方/模板、collaboration MCP 同步派发（需解租约死锁与 Depth）、observability、架构测试棘轮。
风险：后端新增 Conversation/Proposal 持久化需 migration+回滚；前端 localStorage 历史迁移；API 兼容（mode 空默认任务 legacy）；信封格式变更影响 result_json 存量与 workflow 节点 data；单模型租约下主 Agent 规划与子 agent 执行串行时序。

## 7. 分阶段迁移方案

- Phase 1 统一上下文：后端 Conversation 实体+Canonical History（migration），统一上下文构建服务，模式只切能力；子 agent 任务上下文包；前端历史迁移。验收：讨论→工作引用前文，真实构建路径测试。
- Phase 2 阶段状态机：Conversation State 与 Task State 分离，受控转换+事件+重启恢复。
- Phase 3 Proposal 与确认：Proposal 结构/持久化/版本/幂等，绿色椭圆 `.btn.ok` 确认按钮，后端校验，未确认不建任务。
- Phase 4 结果协议：信封加正文/结构化结果，content 不再冒充原文，前端 summary 优先，主 Agent 审核汇总自然语言报告，密钥脱敏。
- Phase 5 Workflow 决策：适用条件、创建提案、创建与运行分离、保存后用户自行运行。
- CSS 三问题随 Phase 3/4 前端一并修（全局 focus/tap 重置、dismiss-x 圆角、节点 isolation/光晕结构）。

每阶段：编译+单测+集成+架构边界+数据兼容，独立可回滚，不新增上帝包，不以 prompt 代替代码修复。
