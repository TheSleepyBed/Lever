# ADR-0002 Model Gateway 收口

日期：2026-12-29
状态：已实施（Lever_reconstruction 增量重构第一刀）

## 决策
所有模型请求经 internal/model/gateway 统一入口：全局单模型租约、token 统计、错误分类一处实现。provider/lease 移入 internal/model/。

## 接口形状
- Chat / ChatConversation：网关自取租约（onQueued 回调供 UI queued 阶段）。
- ChatLeased / ChatConversationLeased：调用方已持租约（task executor DirectChat 降级、chat 上下文砍半重试），绝不重复获取——租约不可重入，重复获取自死锁。仍记账。
- Acquire：多段调用共用一次获取时用，仍经网关不直连 Task Engine。
- Probe / TestConnection：只读档，不占租约、记账。
- NoteExternal：dsh/ACP 子 agent 流量在 task 租约内、网关无法拦截 HTTP，用它记录占用保统计真实，不重复拿租约。
- Classify：统一错误类（context_too_long/model_busy/timeout/cancelled/model_not_configured/model_error）。
- Stats：调用/探测/外部记录/错误/token/耗时/最近 holder。

## 调用方迁移
api/chat 直连、compose DirectChat/DirectChatStream、llm 节点与自定义节点（chatWithLease）、设置页 TestConnection、环境 Probe。cmd/agent 启动 Probe 在网关构建前，暂保留直连（启动期无并发，记为已知例外）。

## 验证
go build ./... 过；go test ./... 全过（含新增 gateway 测试：租约串行、探测不占租约、统计记账、错误分类）。顺带修搬家遗留的 templates 测试相对路径。
