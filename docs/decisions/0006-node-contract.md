# ADR-0006 Workflow 节点契约（P1-1）

日期：2026-12-29
状态：已实施（Lever_reconstruction 增量重构，行为不变）

## 盘点（两条执行路径、两份 schema）
- 节点实际有两条驱动路径：外层 scheduler（Task Engine）→
  compose.nodeExecutor（policy 门 + 审批卡）→ 直调 handler；
  内层 workflow.Executor.Run（loop / custom package 子图轮次）
  自带绑定/幂等/租约/状态。超时外层归 scheduler ctx、内层归
  Executor；重试只有 custom handler 自己做（定义 timeout/retries
  在 handler 内循环）；错误码散落 data.error_code 字面量，
  executor 自产失败无码（外层兜底 node_failed）；信封无版本。
- 参数 schema 双份手写：前端 nodeSchema.js（28 类字段/选项/范围）
  与后端 param_validation.go / knownPresets 字面量镜像，无锁定。

## 决策
- **统一尝试生命周期** `workflow.RunHandler`（contract.go）：
  单次尝试超时、失败重试（needs_approval 与确定性拒绝不重试、
  父取消不重试）、panic 恢复、信封版本盖章、错误分类盖章
  （error_code + retryable）。两条路径都调它：外层
  compose.nodeExecutor 在 policy 门后调，内层 Executor 在
  绑定/幂等/租约后调。handler 只做纯执行（inputs→envelope，
  单次尝试），尝试序号经 inputs["_attempt"] 告知（custom agent
  每重试新任务身份）。
- **所有权不变**：外层节点状态+整体超时归 scheduler（unknown/
  grace 语义不动，整体超时仍以 ctx 错误上抛、不转重试信封）；
  内层节点状态归 Executor，新增状态迁移表
  ValidNodeTransition，全部状态写入走 transition() 守卫；
  审批状态归 Policy & Approval（policy 门/审批卡位置不动）。
  模型租约不变：内层 Executor 模型门+Lease、外层任务租约，
  重试全程在同一租约内（与原 custom handler 内重试一致）；
  模型调用仍全经 Model Gateway（本刀未动调用点）。
- **重试策略** ExecutionPolicy：custom 定义 timeout_ms/retries
  从 handler 移到 executor 策略（compose.nodePolicy 解析快照或
  节点库定义，id-only 同样生效；超时信封 custom_node_timeout
  文案/身份字段/custom_attempts 形状不变）。通用节点默认
  0 重试（行为不变）；config.retries 为新增 executor 策略入口
  （钳制 0..5，非画布参数）。确定性拒绝码集中为
  workflow.RetryableCode（原 customNonRetryable + custom 解析
  失败码，后者原在重试循环前返回、同样不重试）。
- **错误分类集中**：executor 自产失败带稳定码（no_handler /
  binding_unresolved / invalid_envelope / handler_panic /
  model_lease_unavailable / approval_rejected /
  approval_wait_failed / side_effect_uncertain /
  side_effect_store_error / policy_denied / node_timeout /
  node_failed），与外层既有码对齐；handler 自产码保留原词汇。
- **信封版本化**：workflow.Envelope 与 state.Envelope 加
  version（当前 1，omitempty）；构造器与 executor 盖章；
  ValidateEnvelope 接受 0（历史持久化）与 1、拒绝更高；
  compose 双向转换透传 version。
- **参数 schema 单一来源（契约测试锁定，选低成本真锁定）**：
  后端声明表 internal/workflow/workflow/schema.go（28 类
  字段 key/kind/store/required/options/min/max、默认 preset、
  roles）驱动 knownPresets 与 param_validation 的枚举/范围
  （后端独有安全上限如 delay≤24h、max_entries≤2000 保留为
  收紧项；aggregator mode=merge 旧拼写保留）。前端
  nodeSchema.js 保留呈现（label/help/when）。两边由
  frontend-src/src/nodeSchema.snapshot.json 锁定：前端测试断言
  nodeSchema.js 投影 == 快照，Go 契约测试断言后端表 == 快照；
  改字段须跑 node scripts/dump-node-schema.mjs 并同步另一边，
  否则测试红。custom 节点参数由定义声明、动态渲染，同走
  RunHandler 生命周期。

## handler 纯执行边界（有意保留的例外）
- loop/condition_loop/custom-subgraph 是容器节点：内层走同一
  Executor 契约递归执行，轮次是语义不是重试。
- llm/dispatch/skill 创建子任务（Task Engine 所有状态）、
  code/http 的 config.timeout_ms、search 客户端重试是资源
  边界，不是节点级超时/重试，留在 handler/工具层。
- approval 节点由 executor 挂起（内层）/ policy 门出卡（外层），
  handler 不参与等待。

## 验证
- 新增契约测试：schema 快照锁定、RunHandler 重试/超时/取消/
  panic/分类、PolicyForNode、信封版本、29 类节点同一 Executor
  生命周期、compose handler 注册全覆盖；custom 超时/重试旧
  测试改走 RunHandler+nodePolicy 真实路径。
- go build ./...、go test ./... 全过；node --test
  frontend-src/src/nodeSchema.test.mjs 过。

## 未做
- 前端 schema 未改为后端生成（呈现层留在 JS，靠快照锁定；
  若将来字段频繁变动再评估生成）。
- 通用节点重试无画布 UI（config.retries 仅程序/配方可写）；
  节点级重试与副作用的更细策略（按 SideEffect 分级）未做，
  当前显式声明 retries 即作者接受重跑，与 custom 原语义一致。
- 外层 scheduler 节点状态表（state.nodeTransitions）与内层表
  未合并（所有权不同，形状已对齐）。
