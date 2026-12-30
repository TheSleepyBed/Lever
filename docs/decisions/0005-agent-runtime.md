# ADR-0005 Agent Runtime 边界

日期：2026-12-29
状态：已实施（Lever_reconstruction 增量重构第三刀）

## 盘点（dsh 专有假设散落处）
- ACP 协议与事件形状：internal/agent/acp（session/update、tool_call 渲染、模型目录解析、发现/下载提示）。
- profile 补丁：internal/agent/daemon/dsh.go（cordis.patch.yml 生成/写/保留用户 MCP 块）、dsh_import.go（读 profile 导入设置，api/settings.go 直调）。
- 模型设置同步：daemon.Core.UpdateModel 重写补丁 + 重启 supervisor；compose/api 经回调触发。
- skills/MCP 挂载：compose/capability_sync.go 直写 DSHProfileDir/skills、拼 daemon.MCPMount、读 daemon.DSHRunning。
- 发现/下载/监督：acp/discover.go、daemon/supervisor.go、env.go。
- 越界点：Task 层（scheduler/collab.go）直连 *acp.Client、解析 acp.Error 码与 rpc_error 文本判瞬时失败——换内核必改 Task。

## 决策
- 新增 internal/agent/runtime：Runtime 接口（Name/Capabilities/Available/Start/Close/Dispatch/Cancel）、
  kernel-neutral Request/Result/Usage/Event/Error（Code 稳定、Transient 标记、NotFound()）。
- 新增 internal/agent/dsh Adapter：包装 acp.Client，事件/结果/错误码转换在此
  （dsh_not_found→runtime_not_found、dsh_exit→runtime_exit、rpc_error 文本瞬时分类移入适配层）。
- scheduler.ACPExecutor.Client 改为 runtime.Runtime；Task/Workflow 不再 import acp/daemon 内部结构
  （grep 验证：internal/task、internal/workflow 无 agent/acp 引用）。
- daemon.Core 装配时注入 dsh.New(client, nil)；acp/daemon 代码暂留原位（改什么移动什么），
  profile/supervisor/discovery 已在 agent 模块内，属适配层实现细节。

## 验证
build 过；go test ./... 全过；新增 fake runtime 测试驱动任务全流程
（派发→流式事件→信封）与 runtime_not_found 降级直连。

## 未做
- compose/capability_sync 与 api/settings 仍直调 daemon 的 profile/skills 路径与 MCPMount 类型；
  收进适配层（SyncCapabilities/ImportProfile 接口）留下一刀，避免一次动装配层太多。
- DSHAvailable 回调仍由 compose 注入（发现逻辑在 acp/discover），后续并入 Adapter.Available。
- thincoder 等替代内核未接；接口已备，写新 Adapter 即可。

## 收尾（2026-12-29 同日）
runtime 接口扩展 SyncCapabilities/ImportProfile/Status/Restart，类型全 kernel-neutral
（CapabilityMount/SkillRef/ProfileImport/RuntimeStatus/EnvItem）。dsh Adapter 实现转换：
skills 物化目录/prune/index 在 adapter，mounts/profile 读取经 daemon 注入 Hooks
（daemon import adapter 建 executor，adapter 反向 import daemon 会循环，故 hooks 解耦；
neutral→MCPMount 字段拷贝在 daemon 装配闭包内）。
compose/capability_sync、compose/env、api/settings 改调 runtime 接口；
grep 验证 compose/api 对 agent/daemon 直接引用仅剩 compose.go 装配处一处。
