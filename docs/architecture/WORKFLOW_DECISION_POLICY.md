# WORKFLOW_DECISION_POLICY — Phase 5 Workflow 决策

日期：2026-12-30。对应审计：`AGENT_BUSINESS_AUDIT.md` §4/§7 Phase 5；
前置：Phase 3 `EXECUTION_PROPOSAL_PROTOCOL.md`（Proposal 确认链，
Workflow 提案确认只创建不运行的基础已在）。
结论：**主 Agent 只在工作本身是固定、可重复的流程时才提 Workflow；
一次性/探索性/灵活工作派子 agent。判定由代码门控从用户原话计算，
prompt 只作方法指导；「确认创建 Workflow」只保存到配方库，绝不
自动运行，运行是用户之后在 Workflow 页的独立动作。**

## 1. 选择规则

| 路线 | 适用条件 | 确认后发生什么 |
|---|---|---|
| 子 agent（`execution` 提案） | 一次性、探索性、单文件、临时研究、路径不确定、需要灵活推理 | 派发一个子 agent 任务（Phase 3 链） |
| Workflow（`workflow_create` 提案） | 固定顺序、重复执行、稳定输入输出、长期复用、用户想在画布查看/调整 | 只创建保存到现有配方库（recipes），**不运行** |
| 混合（`workflow_hybrid`） | 固定流程中含开放分析环节 | 保存为 Workflow，分析环节由 `llm`/`dispatch` 节点调用模型/子 agent；确认只创建、不运行 |

不需要 Workflow 时不创建：一次性审计、单文件修改、临时研究不建，
不为显得复杂而建。主 Agent 判断本轮先派子 agent 时，即使命中复用
信号也允许走 `execution`，判定记录会如实说明。

## 2. 代码门控（不靠 prompt）

`internal/agent/conversation/workflow_decision.go`（213 行，纯领域，
无 API/Infrastructure 依赖）`DecideWorkflowRoute(text, intent)`：

- **复用信号**（加权）：`repeat`（每天/每周/定期/定时/每次运行…，2）、
  `reuse`（长期复用/保存下来/以后还要用/存成配方…，2）、
  `canvas`（画布上/节点图/可视化调整…，2）、
  `fixed_order`（固定流程/固定顺序/流水线…，1）、
  `stable_io`（输入输出固定/格式固定…，1）。
  总权 ≥2 才允许 Workflow（如 repeat 单独、或 fixed_order+stable_io）。
- **反信号**：`no_workflow`（不要 workflow/直接派子 agent，明确拒绝
  永远赢）、`one_off`（一次性/临时/这次就，压过零散复用词）、
  `exploratory`（探索/调研/审计/排查）、`single_file`（这个文件/
  单文件）、`flexible`（走一步看一步/视情况）。
- **明确要求**：意图为 `workflow_create`（用户明说创建 Workflow）
  始终允许——用户要的就是这个产物本身。
- **混合判定**：允许 Workflow 且含开放分析词（分析判断/研判…）或
  探索反信号 → `workflow_hybrid`。
- 这是保守关键词安全网，不是 NLP 宣称（与 Phase 3 意图门控同类）：
  隐含复用意图可能漏检，用户明说「创建 Workflow」即可；误检也不会
  产生工作——仍需模型附有效提案块且用户点确认。

应用层接线 `internal/app/chat/proposal_round.go`：

- 模型给 `workflow_create` 但门控不允许 → 整份提案拦截不生成，
  回复附 `proposal_note` 说明判定理由与出路（明说创建 Workflow）；
  指标 `chat_proposal_rejected_total{stage=workflow_decision}`。
- 判定结果服务器赋值到 `Proposal.Decision`（模型块里自带的
  `decision` 在 `ParseProposal` 被剥离，模型不能自记理由），随
  `payload_json` 持久化、进提案 DTO 与提案卡「路线判定」一行、
  进 canonical proposal 条目的方案渲染。
- 改方案轮次（「改方案…」文本本身无信号）继承待确认提案的判定，
  同 kind 才继承；明确拒绝（`no_workflow`）不继承、直接生效。
- Workflow 草稿结构门控（`validateWorkflowDraft`，在既有配方校验器
  之上）：至少 2 节点 + 1 边（单步工作派子 agent）；混合路线必须
  含 `llm`/`dispatch` 节点，否则拦截并说明缺失环节。
- Prompt（`proposalProtocolPrompt` + `prompt/main-chat.md`）只教
  方法：何时选哪种 kind、混合节点、确认只创建。删掉 prompt 门控
  依然成立。

## 3. 创建与运行边界

- 确认入口只有 Phase 3 的绿色「确认创建 Workflow」按钮/API
  （版本绑定、幂等、并发单赢家、agent token 不能确认）。
- 确认处理 `confirmWorkflowCreate` 只调用现有配方库
  `recipes.Create` 保存定义，响应 `created=true, running=false`
  + `run_hint`；阶段回 `idle`；重复点击幂等返回同一配方。
  本路径不调用调度器、不建任务、不写 workflow/node_run 记录
  （集成测试以 DB 计数断言三者皆 0）。
- 运行是独立动作：用户去 Workflow 页（工作流画布）从配方库载入
  画布（载入不自动运行），检查/调整后点运行，走既有
  `POST /api/canvas/run` → 调度器。隔离真二进制验证：确认后
  `/api/workflows` 为空、`/api/tasks` 为空；载入画布后手动
  `POST /api/canvas/run` 返回 201，此时才出现 workflow 记录。
- 不造第二套 Workflow 系统：保存复用 recipes、运行复用画布/
  调度器、节点复用既有节点类型（含 `dispatch` 子 agent 节点）。
  无新上帝包/Manager/Service Locator；架构例外基线仍 32。

## 4. 滥用防护

- 模型在一次性工作上强行附 `workflow_create` 块 → 门控拦截，
  用户看不到确认按钮，只看到判定说明。
- 模型自带 `decision` 字段 → 解析时剥离，理由只能由服务器从
  用户原话计算。
- `workflow_create` 提案权限闭集不变：只能请求
  `workflow_create`/`workspace_read`，执行类权限（shell/network/
  workspace_write…）整份拒绝——创建确认不能夹带运行权限。
- 单节点/无边「假流程」、混合路线缺分析节点 → 结构门控拦截。
- 未确认不创建、拒绝/取消/过期不创建（Phase 3 保证不变）；
  确认后不运行（本阶段 DB 级断言）。
- 既有独立运行入口（画布运行、模板运行、agent-ui
  `run_workflow`、text2workflow confirm）是用户/已确认任务的
  显式运行动作，不属于提案确认路径，本阶段未改其语义；其中
  agent token 可达的运行入口仍受调度器策略/运行时审批卡约束。
  如需收紧 agent 自行运行 Workflow 的权限，另行决策（见报告
  技术债）。

## 5. 验收证据

- 领域 `internal/agent/conversation/workflow_decision_test.go`：
  决策表（一次性审计/临时调研/单文件/灵活→子 agent；每天+复用/
  固定+稳定 IO/画布→Workflow；每天审计+分析→混合；明确要求/
  明确拒绝/一次性压复用词/单个弱信号不足）+ 模型 decision 剥离。
- 应用 `internal/app/chat/workflow_decision_test.go`（真 state.db +
  Gateway 假 provider + 真 Task 服务 + 真配方库）：一次性审计模型
  强行 workflow 块被拦截（无提案、无配方）→ 同工作 execution
  提案带 `decision.route=subagent`；复用信号（无「创建 workflow」
  字样）生成 workflow_create 提案 → 确认后配方 1 条、
  `created/running=false`、DB 中 tasks/workflows/node_runs 皆 0、
  重复确认不重复不运行；混合路线缺 llm/dispatch 节点拦截、
  补齐后 `route=workflow_hybrid`。
- 全量 `go build/vet/test ./...`（含架构测试，例外 32 不增）、
  前端 `npm run build`。
- 隔离真二进制 + 脚本假模型 `fake-model-phase5`（非真实模型/dsh）
  截图 `docs/screenshots-phase5/`：01 Workflow 提案卡（路线判定 +
  绿色「确认创建 Workflow」）、02 确认后已创建未运行、
  03/04 markdown 段间距修复前/后（见 §6）。独立运行经 API 验证
  （载入画布 → `POST /api/canvas/run` 201，运行记录此时才出现）。

## 6. 附带修复：对话中心 markdown 段间距

根因：气泡/思考区 `white-space:pre-wrap`，而 `renderMd` 以 `\n`
拼接块级 HTML，块间换行被渲染成一整行空白（line-height 1.65），
叠加段落 margin 后段距约 32.9px（14px 字号下约 2.35 个字符）。

修复只作用于对话中心（`.chatwrap` 前缀，写在 Chat.vue 既有非
scoped 样式块——scoped 编译会把 `[data-v]` 加到末段选择器，
v-html 节点无此属性永不命中；任务中心/知识库共用的全局 `.md`
未动）：

- `.chatwrap .md`、`.chatwrap .thinkbody` 回到 `white-space:normal`
  （代码 `<pre>` 保留自身规则）；
- 同一节奏：块间 0.618em（新令牌 `--sp-0-618-em`），段落
  `margin:0 0 .618em`；标题上 .618em/下 .309em（`--sp-0-309-em`，
  与正文收紧）；列表整体 .618em、项间 .309em；代码块/引用/表格/
  分隔线上下 .618em（相邻 margin 折叠，实际间隔仍 .618em）；
  首尾块去边距。
- 实测（隔离真二进制，14px 字号）：修复前段距 32.9px，修复后
  8.6px ≈ 0.618×14=8.65px。修复前截图为注入旧规则复现。

## 7. 未做 / 风险

- 信号词表是安全网：隐含复用（「这个以后经常要用」未命中词表）
  会走子 agent，用户明说创建 Workflow 即可；反之命中信号但用户
  本意一次性的，明说「不要 workflow」或拒绝提案即可。
- 真实本地模型是否稳定按判定选 kind 未验证（假模型路径验证）；
  门控保证选错 kind 时不产生错误产物，但可能多一轮澄清。
- Windows 渲染/触控未验证；前端只做构建 + 桌面截图。
