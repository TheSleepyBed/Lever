# 架构规则与依赖检查

分层：API（HTTP 适配）→ Application（业务用例）→ Domain Modules（Task/Workflow/Agent/Model/Policy/Knowledge）与 Infrastructure（技术实现）并列，接口+依赖注入连接；Composition Root（compose）在最外层组装，不做 Application Layer。Domain Modules 不搞完整 DDD，不为形式加抽象。
现状映射与证据：MODULE_DEPENDENCY_MAP.md（仓库无 domain/repository 包，Repository Interface 不存在、接口散在消费方——规则按此现实编码）。

## 依赖表

允许：
- API → Application
- Application → Domain
- Application → Repository Interface（现状：消费方定义的接口）
- Infrastructure → Repository Interface
- Compose → 各模块（仅装配：创建对象、注入依赖、启动服务、管理生命周期）

禁止（禁止反向依赖）：
- Domain → API
- Domain → Infrastructure（例外：ADR-0011 叶包 errcode/jsonstore/env/atomicfile/sqlite/zipguard/instancelock + 共享 kernel 叶包（internal/kernel，M12 第3步）零业务依赖，正式登记为例外；非叶 state/storage/config 为存量违规，见依赖图 V 表）
- Workflow → dsh 内部实现（agent/acp、agent/daemon；现状 0 边，保持）
- API → 直接操作数据库（现状 routes.go:449,452 裸 SQL，待清 M2）
- 模块 A → 模块 B 的内部实现（只经公开接口/事件；observability 记录边登记为例外）

## 架构测试方案（自动检测，不靠自觉）

Go 包依赖是编译时依赖，规则必须机器可检：
1. 位置：`internal/architecture/architecture_test.go`，test-only 包，不进生产二进制。
2. 取图：`go/parser` ImportsOnly 解析全仓 import（全平台、无需 exec go list）；CI 另加 `go list ./...` 快照 diff 兜底。
3. 规则编码：表驱动 From/Deny/AllowOnly（如 domain 包 Deny api；workflow Deny agent/acp、agent/daemon；api Deny database/sql 与 infrastructure/sqlite、storage.SQL() 裸 SQL grep 断言）。
4. 例外清单：精确到边（from→to），每条带 Rule/Reason/Owner/Expires；失效例外（边已消失）或过期即红，逼清理；例外计数棘轮只许减少不许增加。
5. 初始挂账：存量违规边（依赖图 V1–V14）全部登记，落地当天全绿；每清一条删一条例外。
6. 纳入 `go test ./...`，与现有 boundary_test（knowledge/observability）并存，后续合并。

## 存量违规处置（摘要，详见依赖图 V 表与 MIGRATION_PLAN）
- 先清：V1 task/cron→api DTO（M1）、V2 API 裸 SQL（M2）。
- 正式例外：ADR-0011 叶包 43 边、observability 记录边、registrystore。
- 挂账待迁（2026-12-30 第三块后）：api 绕行边已清零、Deps 已删；例外棘轮 32 条（M12 第3-4步后，state 边清零），多为 domain→非叶 infra 与 handlers/daemon 结构性边；审批双事实源、state.db 双句柄见 ADR-0015（待拍板）。
