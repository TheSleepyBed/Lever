# ADR-0003 Model Gateway 可扩展接口（多模型/多并发预留）

日期：2026-12-29
状态：已接受（只留接口，不做策略）

## 背景
未来可能：本地模型 + 大模型 API 并发、或多并发本地模型。ADR-0002 的网关是全局单租约写死，届时要改所有调用点。现在先把接口形状定下来，默认行为不变。

## 决策
- **模型注册表**：`Model{ID, Client, MaxConcurrent, LeaseDomain}`，`RegisterModel` 注册，`Models()` 列举。`New` 只注册一个 `default` 模型、并发 1。
- **租约域**：同一 LeaseDomain 内按 MaxConcurrent 串行/限流，不同域可并发。默认模型的域由 Task Engine 租约背书（与 dsh/ACP 同一把，行为不变）；新增域用进程内计数信号量。多个模型可共享同一域（如同 GPU 上的两个模型）。
- **模型选择**：调用方传 `Selection{ModelID, TaskKind, NodeType}`，不传 = 默认模型。现有 `Chat/ChatConversation/Acquire/Probe` 签名不变，内部委托 `ChatModel/ChatConversationModel/AcquireModel/ProbeModel`。
- **路由钩子**：`Router` 接口 `Route(Selection) string`，`SetRouter` 注入。默认实现只认显式 ModelID。未来策略（按任务类型分本地/云端、成本/延迟路由）实现此接口即可，不动调用点。
- **分账**：`Stats.Models[modelID]` 按模型记调用/探测/外部占用/token/耗时/错误；扁平字段保留为全模型聚合（旧形状不变）。`NoteExternalModel` 按模型记 dsh 等外部占用。
- 未知模型 ID 直接报错（model_not_configured），不静默回落默认——选错模型比报错更危险。
- 重复注册非默认 ID 报错；重注册 default 允许（换 client/限流，域不变）。

## 未做（有意）
- 不做路由策略、不做模型配置 UI/持久化、不接第二个真实模型。
- 默认域 MaxConcurrent 即使改大，外部租约仍串行（保单模型保证）；真要多并发本地模型，给它独立域。
- 跨进程租约仍只有默认域（Task Engine）；新域是进程内信号量，多实例部署前需升级。
