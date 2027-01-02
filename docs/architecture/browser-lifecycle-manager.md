# Browser Lifecycle Manager（fork 验证，2027-01-01）

## 背景与证据

用户 Windows 实测：Lever 手写 CDP 启动层频繁失败、空白窗口刷屏；
独立 Playwright 实验六项全 PASS（20 次启停无泄漏、三 Session
Profile 隔离、Target 隔离、强杀零孤儿、崩溃重连、三通道
Chromium 2.5s / Chrome 2.6s / Edge 9.0s）。结论：机器与系统
浏览器无问题，问题在 Lever 自己的生命周期管理。本 fork 按
Lifecycle Manager 架构重构，不合并主分支，真机验证后再议。

## 架构

```
Lever Agent（只调 18 个 browser_* 工具，不碰进程/CDP）
  -> Browser Manager（Go，唯一状态源）
       Session Manager   会话表/owner 租约/生命周期状态机
       Target Manager    Page ID 绑定（session_id -> pageId）
       State Manager     状态/事件/动作日志/错误收集
       Recovery Manager  崩溃标记、读重试、结果未知治理
       安全层            策略/审批/私网拦截/下载上传（不变）
  -> Playwright Adapter（Go workerClient，JSON-lines stdio）
  -> Playwright Worker（Node，playwright-core 内嵌随包解压）
  -> Chromium（自带缓存 / channel chrome / channel msedge）
```

页面级操作仍走 CDP 语义，但连接由 Playwright 的
`context.newCDPSession(page)` 持有并经 Worker 转发；Go 侧
snapshot/a11y/截图/审批代码不变。浏览器级 Target 操作
（createBrowserContext/createTarget/attach/close/dispose）在
Adapter 层翻译为 Worker 的 session_open/session_close，
Agent 与工具面无感知。

## 五原则落地

1. 一 Session 一独立 Profile：isolated = 共享 browser 的
   `newContext()`（非持久化）；persistent（main）=
   独立 `launchPersistentContext(profileDir/<kernel>)` 独占目录，
   绝不共享 User Data Dir，Chrome/Edge 按内核分目录。
2. 一 Session 一明确生命周期：Created(initializing) ->
   Starting -> Ready <-> Running(navigating) -> Closing ->
   Closed，异常 Failed；状态机在 Go 侧（session.go），
   Worker 只报事件不维护业务状态。
3. 禁止随意 Kill：关闭顺序 context.close() -> browser.close()
   -> Worker shutdown -> 进程监督器超时兜底 kill 进程树。
4. 操作绑定明确 Page ID：Go session_id 映射 Worker pageId，
   CDP 事件按 pageId 路由，不依赖活动窗口/模糊 Target。
5. 状态唯一数据源：Go Manager 持有会话/状态/日志；Worker
   无状态业务数据，崩溃后 Go 标记 Failed 并按恢复治理重建。

## 配置与包体积

- `browser.runtime = "playwright"`（fork 默认）| `"cdp"`（旧
  手写 CDP 回退）。设置页可选，config.toml 唯一源。
- `browser.kernel`：auto（Playwright Chromium 缓存优先，
  否则 channel chrome，再 msedge）| chrome | edge | chromium。
- Worker：playwright-core 1.66.1 压缩包约 3.3MB 内嵌 Go 二进制
  （10MB -> 约 13.5MB），首次启动解压到 data/browser-worker，
  双击即用、无需 npm。Chromium 本体不随包（+150MB 不可接受）：
  用 channel 系统浏览器兜底，或用户已装 Playwright Chromium
  缓存；设置页探活走 Worker probe 真启动验证。
- 需要 Node.js 运行时（Lever 本就依赖 dsh/Node 生态）；
  找不到 node 时结构化报错并指引，不静默回退。

## 阶段

1. 设计文档（本文）+ Worker 协议。
2. Worker 实现（session/cdp/download/probe/shutdown）。
3. Go Adapter + Manager 接线（ensureProcess 分流、状态/探活）。
4. 工具迁移验证：18 工具语义不变，VM 真 Chromium 集成测试
   + 模拟 Windows 序列回归（启动器退出/转发不再适用，改为
   Worker 崩溃/页面关闭/强杀恢复）。
5. 打包 fork 验证包，用户 Windows 真机验证矩阵：
   冷启动、连续 navigate 窗口计数、三 session 隔离、
   handoff 有头、下载、崩溃恢复。
