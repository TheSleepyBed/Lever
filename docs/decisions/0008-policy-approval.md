# ADR-0008 Policy & Approval 收口（P1-3）

日期：2026-12-29
状态：已实施（Lever_reconstruction 增量重构，行为不变；一处执行时校验补齐，见下）

## 盘点（现状审批路径）

风险操作实际有五条链，审批逻辑散在各处各自折叠
「决策 + 自动批准上限 + 已批准标志」：

- **画布节点（外层）**：scheduler 派发 → compose.nodeExecutor
  `policy.DecideWithOutsideExempt` → L4 拒绝 / NeedApproval 出卡
  （approval.Engine）挂起 → api.decideApproval 唯一入口决定 →
  scheduler.Approve 记录内容 hash（节点定义+上游输出）→ 重跑派发
  时校验 hash、消费批准。卡片上的 ContentHash
  （resolved inputs+config）此前**只展示、从未在执行时校验**。
- **内层子图（loop/package）**：scanInnerPolicy 逐轮逐节点
  `innerNodeDecision`（含写角色批量严格性）→ 容器出批量卡 →
  批准后内层节点 config.approved 注入；batchHash（loop）/
  定义 hash（package）+ scheduler 内容 hash 绑定。per-round
  执行前复查模式变化。
- **子任务**：task.Service 权限模式门（readonly 拒写角色 /
  approval 出卡 / full 放行）+ collab L3 挂起；批准绑定
  role+objective+context hash，执行时校验，无记录（重启）重出卡。
  storage approvals 表是其投影（Decide* CAS pending）。
- **工具层**：节点门之后 Adapter 执行；skill/mcp 注册表
  approved+包 hash 锁在加载/启动时校验，file 根范围、command
  白名单、browser 高风险动作分类（needs_approval 信封回挂起）、
  code/http/knowledge 的 difyApproved 复查。Registry.Gate
  （ADR-0007 注入点）未接线。
- **管理面（主人直操，非 agent 风险操作）**：skill/mcp/自定义
  节点审核、能力导入、浏览器 UI 直操、知识候选确认、权限设置。
  均为主人会话动作；agent token 不能自带 approved
  （routes2 拒绝）、导入只登记 pending、自定义节点外部定义
  一次审核后 hash 锁定。此类不走审批卡，靠 auth + hash 锁。

Approval 状态此前无转换表：Engine 的 Create/Decide/Cancel/
Wait 过期各自直写 Status，合法性靠各点自觉（与 ADR-0004 前的
Task 同病）。

## 决策

- **Approval 状态机收口**（同 Task 模式）：转换表只在
  `internal/policy/approval/state.go`——
  pending → approved|rejected|expired|cancelled，决定态全终态
  不可逆，identity 只许 pending（刷新待批卡），未知状态不转换。
  `Engine.transition` 唯一变更入口，Create/Decide/Cancel/过期
  全路由至此，非法返回 `ErrIllegalTransition`（保留原错误文案
  前缀）。Cancel 已决定卡保持幂等 no-op。storage Decide* 是
  状态机的存储投影（CAS pending + 同一目标集），不反向依赖
  policy 模块，由 storage 测试与转换表对齐锁定。
- **统一调用链**：请求 → Policy 检查（Decide*）→
  `policy.Gate` 裁决 → allow 执行 / need_approval 出卡等人 /
  deny 永不执行。Gate 是唯一折叠处：Allow 放行（含 full 模式、
  白名单）；L4（含 readonly 拒绝的 L4 表达）拒绝且批准不能
  覆盖；NeedApproval 时已批准则校验 hash 钉、未批准则看
  自动批准上限。外层节点门与内层扫描/逐轮复查共用 Gate，
  差异只在参数（内层 AutoMaxLevel=-1：批量批准覆盖全部轮次，
  内层不自动批准；容器批准即覆盖钉）。
- **批准参数 hash 钉住、执行时校验**：机制收口
  `approval.VerifyPinned` + `NodeContentHash`（卡片 hash 算法
  原样迁入，剥离批准标记与模型伪造 hash 字段，hash 值不变）。
  外层节点批准重跑时，nodeExecutor 以最近一张 approved 卡的
  ContentHash 为钉、当前 resolved inputs+config 重算比对：
  不一致 → 拒绝执行并重新出卡（此前只靠 scheduler 的
  定义+上游 hash；两钉 payload 不同、互补）。无 approved 卡
  （scheduler-only / unknown 复核批准）不设卡钉，仍由
  scheduler 内容 hash 守派发。空钉/空当前值 fail-closed。
  scheduler/task/loop batch/custom 定义/skill/mcp 包等既有
  hash 锁 payload 与校验点不变——它们是各自模块的状态所有权
  （scheduler 明示不 import policy、customnode 明示零内部依赖），
  本刀不为统一而破边界，盘点表即其登记。

## 验证

- 新增测试：转换表穷举（5×5+未知状态）、Engine 非法转换拒绝
  且状态不动（双决/取消后决定/Create 复活）、VerifyPinned
  （匹配/替换/空钉）、NodeContentHash 绑定与标记剥离、Gate
  全分支 + Decide 链（approval 出卡/readonly 拒/full 放行）、
  compose 节点审批链端到端（未批出卡不执行→批准同参执行→
  批准后换参拒绝执行并重出卡→新卡批准后执行）、storage
  Decide* 与转换表对齐。
- go build ./...、go vet（policy/compose）、go test ./... 全过。

## 小本本五查

1. 依赖：policy → approval（叶包，零内部依赖）；compose →
   policy/approval；storage 仅测试 import approval。无循环，
   scheduler/task/customnode 边界未动。
2. 模型调用：未动调用点，仍全经 Model Gateway + 单模型租约；
   审批等待不持租约（既有语义）。
3. 状态所有权：Approval 状态归 Policy & Approval（转换表+
   唯一入口）；Task/Workflow 状态未动；storage 行是投影。
4. 节点契约：handler 仍纯执行；Gate 在 executor 门层，
   RunHandler 生命周期不变。
5. 前后端一致性：接口/卡片形状/信封不变，前端零改动；错误
   恢复（重出卡、过期 fail-closed、拒绝原因必填）不变。

## 未做（有意）

- Registry.Gate 工具级二次复查未接线：Request 不携带节点决策，
  接线需先扩 Request 形状并处理容器批准向内层工具的传递；
  当前链为节点门 + 执行时 hash 钉 + 工具注册表 hash 锁。
- 管理面直操不并入审批卡链（主人动作，auth+hash 锁，见盘点）。
- 批准卡与 scheduler 内容 hash 两套 payload 未合并（绑定对象
  不同：卡面参数 vs 定义+上游输出）；合并需改持久化卡片语义。
- dsh 内核内部工具调用不在本链内（内核适配层边界，ADR-0005）；
  其风险面靠角色权限级别与任务级审批。
