# Lever Architecture

模块化单体（Modular Monolith）：一个 Go 后端、清晰模块边界、低耦合高内聚。
不做微服务。边界由职责和依赖决定，不由目录名决定。

## 模块划分（8 业务 + 1 基础设施 + 1 前端 + API 入口）

| 模块 | 职责 | 当前代码位置 | 不负责 |
|---|---|---|---|
| 01 Task Engine | 任务生命周期、队列、串行调度、取消/超时/重试、状态持久化、结果收集 | internal/task/{task,queue,scheduler} | 直接调模型、执行工具、解析节点 |
| 02 Workflow Engine | DAG、节点注册/契约、连线校验、执行计划、分支循环、导入导出 | internal/workflow/{workflow,customnode} | dsh 内部结构、工具实现细节 |
| 03 Agent Runtime | dsh/ACP 适配、子 agent 生命周期、角色/prompt/上下文、结果回收 | internal/agent/{runtime,dsh,acp,daemon} | 重写 Agent Loop、Workflow 数据结构 |
| 04 Model Gateway | 模型注册表/路由钩子、按租约域并发控制、超时、token 分账（ADR-0002/0003） | internal/model/{gateway,provider,lease} | 前端、工作流 |
| 05 Tool Integration | MCP/Skills/浏览器/搜索/文件/Shell 统一 Adapter：参数校验、超时、权限、结果标准化（ADR-0007） | internal/tools/adapter（统一接口）+ internal/tools/{mcp,skill,browser,search,fetch,tools}（实现） | Task 内部状态 |
| 06 Policy & Approval | 权限、风险评估、人工审批、安全策略、审计；批准后参数不可替换（ADR-0008） | internal/policy/{policy,approval,auth}（Gate 裁决+状态机+hash 钉） | 浏览器内部实现 |
| 07 Memory & Knowledge | Memory（经验/偏好/历史）与 Knowledge（文档/Wiki/检索）分开，共享存储目录、接口分开（ADR-0009） | internal/knowledge/{memory,wiki,retrieval} | Agent Runtime 内部状态 |
| 08 Observability | 日志、调用链追踪、token/耗时、错误追踪、审批审计、资源监控（ADR-0010） | internal/observability/{obs,watchdog,notify} | 业务模块内部实现 |
| Infrastructure | SQLite、原子文件/JSON 存储、环境变量、错误码、配置、备份、资源。只放技术能力，不做公共垃圾桶（ADR-0011） | internal/infrastructure/{storage,state,config,backup,resource} + 叶包 {sqlite,atomicfile,jsonstore,env,errcode} | 业务规则 |
| API/Application | HTTP API、请求校验、用例编排、权限检查 | internal/api（待拆三层） | 业务规则本体 |
| Frontend | 对话/画布/任务/审批/管理界面；不拥有后端业务规则 | frontend-src（pages/ 页面组件 + store.js 全局状态 + api.js 客户端 + storage.js + tokens.css，ADR-0012） | 业务规则 |

compose 是当前装配层（上帝包，待按上表拆分归位）。

## 依赖规则
- 模块间只通过接口和事件通信；禁止直接访问其他模块内部变量、数据库表、内部结构。
- Workflow 需要建任务 → 调 Task Engine 接口，不直写任务库。
- 所有模型请求经 Model Gateway + 其租约域，无例外（探测走只读档记账）；默认单模型串行，多模型并发只经注册表/Router 扩展。
- 工具调用统一经 Policy 检查；审批逻辑只在 Policy & Approval 一处。
- 节点遵循统一执行契约（见 CONTRACTS.md），executor 管生命周期，handler 只做纯执行。
- 基础设施叶包（atomicfile/jsonstore/env/errcode/sqlite）零业务依赖，任何模块（含 Workflow）可依赖；叶包不反向依赖业务模块，边界测试锁定（ADR-0011）。SQLite 只经 infrastructure/sqlite 打开、配置环境变量只经 infrastructure/env 读、错误码只在 infrastructure/errcode 定义。

## 重构优先级
- P0：Model Gateway、Task Engine、Agent Runtime（模型/任务/Agent 三统一）。
- P1：Workflow Engine、Tool Integration、Policy & Approval（节点/工具/审批契约）。
- P2：Memory & Knowledge、Observability、Infrastructure。
- 每阶段测试+回归+截图对比，行为不变才算完成；不与功能改动混版。

## 小本本（每轮审查必查）
1. 模块依赖关系与循环依赖。
2. 模型调用是否统一经过 Model Gateway 和单模型租约。
3. Task、Workflow、Approval 的状态所有权。
4. 工作流节点是否遵循统一执行契约。
5. 前后端数据一致性、错误恢复和测试覆盖。

## 变更纪律
涉及模块边界的修改，先提架构变更方案（ADR）再动手。Agent 改代码前先读本文件、CONTRACTS.md、docs/decisions/。
