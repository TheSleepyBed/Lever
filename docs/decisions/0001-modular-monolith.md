# ADR-0001 模块化单体与 8+1+1 模块划分

日期：2026-12-29
状态：已接受

## 决策
Lever 采用模块化单体：8 个核心业务模块（Task/Workflow/Agent Runtime/Model Gateway/Tool Integration/Policy & Approval/Memory & Knowledge/Observability）+ 1 基础设施层 + 1 前端 + 统一 API/Application 入口。不拆微服务、不上分布式队列/复杂插件框架。

## 理由
瓶颈是架构边界不清（巨型组件、上帝包、CSS 混用、导入漏注册），不是部署规模。单体部署简单、调试方便；内部低耦合高内聚靠依赖规则与契约保证。

## 后果
- 现有包按 ARCHITECTURE.md 映射表逐步归位，compose/api 拆分是主要工作。
- 涉及模块边界的修改先写 ADR 再动手。
- 重构分 P0/P1/P2 三期，每期独立成版、行为不变验收。
