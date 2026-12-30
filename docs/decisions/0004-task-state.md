# ADR-0004 Task Engine 状态统一

日期：2026-12-29
状态：已接受

## 盘点
- 现状状态：queued/planning/running/waiting_approval/completed/failed/cancelled/unknown。
  契约的 CREATED 对应 queued（创建即入队），WAITING_APPROVAL 已有 waiting_approval，
  WAITING_RESOURCE 无对应状态——等租约期间任务处于 planning（claim 后等租约、心跳保活），
  不硬造新状态，映射即 planning。
- 转换表与 ValidTransition 原本已定义在 internal/task/task/task.go 且有测试，
  但生产路径从未调用：全部 13 处状态变更在 service.go 直调 store.TransitionTask（CAS），
  合法性靠调用点自觉。表与实际路径还有两处不一致：running->queued（自动批准重排）
  不在表内；finish 兜底从任意非终态收尾（planning/waiting/unknown->completed）不在表内。
- 外部模块无直写任务状态（api 只有 title/context 更新）；Workflow/Approval 状态各自独立，
  耦合点仅 waiting_approval 与审批卡决定（DecideApprovalsByTask）。

## 决策
- 状态定义与转换表仍只在 Task Engine（task.go），补齐实际合法路径入表并注明原因。
- service 新增唯一入口 transition()：先 CheckTransition 校验，非法返回
  ErrIllegalTransition 并记日志，绝不静默写；再走存储 CAS。13 处调用全改走它。
- 终态 completed/cancelled 不可逆；failed->queued 仅显式重试；unknown 需人工处置。
- NoteExternal 接线：ACPExecutor 新增 OnExternalModelUse 回调，dsh 路径结束时
  上报 holder+耗时，compose 装配时接 gateway.NoteExternal。

## 后果
- 非法转换从"靠自觉"变成硬错误；新增状态变更必须先入表。
- WAITING_RESOURCE 若未来要独立展示，再从 planning 拆出并记新 ADR。
