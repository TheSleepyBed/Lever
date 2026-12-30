# v0.40 实测修复：旧二进制进包 + agent 无极简浏览器工具 + planner

## 1. 交付包二进制是旧的
根因：package.sh 只校验二进制存在，不重编译也不查新旧；上次重打包
没重编译，browser_navigation_failed 修复没进包（包内 strings 计数 0）。
修复：package.sh/package.ps1 加防呆——有 Go 工具链时打包前强制
-trimpath -ldflags="-s -w" 重编译双平台；无工具链（或
LEVER_SKIP_BUILD=1）时校验二进制不旧于最新源码，旧则拒绝打包。
验证：新二进制 strings 含 browser_navigation_failed，包内同验。

## 2. agent 自主任务没调用极简浏览器
根因：11 个 browser_* 工具只在 HTTP API（internal/app/browser）
暴露，dsh profile 唯一内置挂载 collaboration MCP 只有
dispatch/wait/status/cancel/get_result/run_collaboration，子 agent
会话里根本没有 browser 工具。
修复：browser_* 进 collaboration MCP（主/子 agent 同 profile
挂载），经 scoped agent token 代理到主进程 POST /api/browser/action，
共用单一 Browser Manager 的策略检查（私网/scheme/高危审批）、
动作日志与可观测。approved 恒 false 且剥离模型自带值，agent
不能自批；app/browser Action 保留 browser.Error.code，
needs_approval/browser_navigation_failed 原样到模型。
researcher/operator 工具白名单加 browser，子 agent 提示词说明用法。
实测：隔离实例 + 本地模型 + dsh，researcher 子 agent 用
mcp__collaboration__browser_navigate/snapshot/source 打开本地页，
提取标记 LEVER-BROWSER-OK-2026、价格 42、库存 7，completed
（12356 tok），浏览器动作日志有 navigate/source 记录。
截图 docs/screenshots-v040/36-agent-browser-fixed.png。
备注：本地测试页无 charset 头，中文在工具返回里 Latin-1 乱码，
标记/数字明文，子 agent 对照本地文件核实；真实站点带 charset
不受影响。

## 3. planner 只规划报 completed
判定：设计如此（prompt/subagent-planner.md「不执行」、权限 L0、
工具仅 file_read），但 completed 易被误读为已执行。
修复：dispatch 工具描述、主 agent 提示词明示 planner 只交付
计划；planner 任务 ok 信封强制追加 next_hint「未执行任何步骤」。

## 验证
go vet + go test ./... 全过（新增 collaboration browser 代理/
审批剥离/needs_approval 透传/工具清单镜像测试）；隔离实测如上；
v0.40 同版本重打包 your_files 双 zip，包内二进制验新错误码。
