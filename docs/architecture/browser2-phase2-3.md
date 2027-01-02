# Lever Browser 2.0 Phase 2+3 实施记录

日期：2026-12-31。选型 A0（手写 CDP 演进，见 `browser2-selection.md`）。
本轮完成 Phase 2（截图链）+ Phase 3（多 Session/所有权）+ 独立 MCP
模块开关。未打包、未推 GitHub、原项目 `~/workspace/Lever` 未动。

## 1. 独立 MCP 模块开关（用户新增要求）

- config 新增 `browser.enabled`（bool，默认 `true`，内置 Lever）。
  config.toml 仍是唯一事实源；旧 config 无此键 = 默认开（已测）。
  设置页「极简浏览器」组第一项「启用 agent 浏览器（MCP 模块）」，
  中文标签 + 说明，生效标注为**立即生效**（无 chip，页首规则说明），
  帮助文案注明已运行的 agent 会话需新开会话刷新工具列表。
  设置键总数 81 → 82，目录/字段/页面三方由 schema 单源派生。
- 关闭行为（全部实测，见 §5）：
  - 保存后立即停浏览器进程、关闭全部 session（持久 profile 不删）；
  - collaboration MCP `tools/list` 不再注册任何 `browser_*` 工具
    （MCP 客户端向主进程查 `enabled`，2s 缓存）；
  - 旧会话硬调工具 → 结构化 `browser_disabled` 错误（中文说明去哪开），
    不静默、不堆栈；HTTP 入口 403 + 同码；工作流节点同码失败；
  - 状态接口 `enabled:false`、`tools:[]`；浏览器页显示已关闭横幅并
    禁用打开/截图按钮。
- 重新开启：入口立即恢复，浏览器仍按需启动；新 dsh 会话工具列表恢复。

## 2. Phase 2 截图链（全通）

链路：CDP `Page.captureScreenshot` → `ScreenshotResult`（真 PNG
bytes + MIME + 实际宽高 + 抓帧时刻 URL/title，URL 去 query）→
`Snapshot.ImageBase64/ImageMIME/Screenshot` → HTTP DTO 不再剥图
（同时补回 `checked/has_value/captured_at/session_*`，顶层 URL
清洗）→ MCP 层转成真 image content block
`{type:"image",data,mimeType:"image/png"}`，base64 从 text 与
structuredContent 双剥离（只留 `image_bytes/image_mime` 元信息）。

- 普通 `browser_screenshot` 与 `browser_screenshot_grid` 统一回图
  （此前普通截图在工具层被丢弃、网格图在 DTO 被剥）。
- 体积策略：抓帧上限 10MiB；交付模型上限 3MiB，超限先逐级
  降采样（最近邻，纯标准库），仍超限则 `screenshot.truncated=true`
  + `truncate_reason` 明示，图不静默丢；抓帧失败同样把原因附在
  snapshot 上返回，文本模型仍可继续。MCP 读上限 8MiB → 16MiB
  且超限显式报错，不再截成坏 JSON。MCP 层校验 MIME 白名单 +
  canonical base64 + 解码大小，非法图给显式 diagnostic 文本。
- 文本模型：snapshot 文本照常返回；dsh 对无 image 输入的模型会把
  image block 降级为 `[image unavailable: ...]` 文本（源码确认）。

### dsh 透传门禁（P0）：已真验通过

真 dsh 0.3.0-rc.5（`~/dsh-spike`）+ 隔离 Lever 二进制 + 假
OpenAI 兼容模型（捕获请求体）+ 本地测试页，全链路实测：

1. Lever 生成的 cordis patch 声明模型 `input: [text, image]`，
   collaboration MCP 挂载指向隔离二进制；
2. 假模型依次发 `browser_navigate`、`browser_screenshot` tool call；
3. 第 3 次模型请求体中出现 `image_url`，值为
   `data:image/png;base64,...`，解码 15603 字节、PNG magic 正确；
4. 假模型据此回 `IMAGE_SEEN`，ACP 会话正常 end_turn。

dsh 源码侧条件（`dsh-mcp-client/src/tools.ts`）：image block 需
canonical base64、MIME ∈ png/jpeg/webp/gif、模型声明 image 输入、
attachment store 已挂载（acp profile 的 dsh-base 含
attachment-local）。四条在本链路均满足。未验：真视觉模型对图的
理解质量（假模型只证明字节到达）、Windows 真机。

## 3. Phase 3 多 Session / 所有权 / 隔离

- Session 表（`internal/tools/browser/session.go` + manager 会话层）：
  `session_id / owner_task_id / owner_agent_id / kind / profile /
  state / url / title / navigated / created_at / last_used_at`。
  - `main`：持久 session，默认 browser context + 独立持久 profile
    （登录态保留），**租约制**：同一时刻一个 owner 持有（10 分钟
    空闲过期），前端（人类）可抢占；其他 agent 撞租约得显式
    `browser_session_busy` + 隔离 session 逃生提示，绝不静默换页；
    租约转移清页（`navigated=false`），前任页面内容不泄漏。
  - `sess-N`：隔离 session，`Target.createBrowserContext` 私有
    context（cookie/localStorage/HTTP jar 隔离、不落盘、关即
    dispose），不跨浏览器/profile 复用；状态明示
    `profile:"isolated-context"`，不会被误认成「浏览器没登录」。
- 所有权服务端强制：owner 身份由调用层注入（MCP 客户端从自身
    环境/深度派生 task/agent id，模型参数里的 `owner_*`/`approved`
    被剥离；前端固定 frontend；工作流固定 workflow）。显式
    `session_id` 必须属于调用者，否则 `browser_session_forbidden`；
    不存在 `browser_session_not_found`；已关闭
    `browser_session_closed`。正确性不靠 prompt。
- 生命周期状态机：`initializing/ready/navigating/waiting_user/
  recovering/closing/closed/failed`，合法转换表强制（非法转换
  拒绝且状态不变，单测覆盖）。`needs_approval` → `waiting_user`，
  下一操作回 `ready`；tab 崩溃/`targetDestroyed` 事件本地快速
  失效（`failed`），不把调用发给死 session 挂超时；CDP numeric
  code 保留（`-32001` 可重试）；`failed` 后 navigate 走
  `recovering` 重建 target/context。
- 并发：进程启动单飞（生命周期信号量 + double-check，并发
  OpenSession 实测 8 路）；每 session 独立操作锁（等锁响应 ctx
  取消）；关一 session 只 dispose 自己的 target/context，不影响
  其他；`Status` 走原子缓存 + session 表快照，不被长
  navigate/wait 阻塞（实测 wait 3s 期间 Status <1s 返回）。
  单模型租约现实：session 可多存、页面互不踩，但 agent 执行仍
  串行，不假装并行推理。
- 无随机 target：main 只认领自己记录的 target，或启动后轮询到
  的唯一 default-context page（过滤 service_worker 等非 page、
  过滤隔离 context）；多个未知标签绝不随机认领，改为新建。
- 无 about:blank 裸窗：非 navigate 工具在无页面时直接
  `browser_no_page` 拒绝，**不启动浏览器进程**（假 CDP 实测零
  调用）；session 未 navigate 时同理。navigate 才启动/建 target。
- 工具面 11 → 14：新增 `browser_session_open`（kind=
  isolated|persistent）/`browser_session_close`/
  `browser_session_list`；其余 11 工具加可选 `session_id`
  （省略 = 自己的默认 session：有隔离 session 用隔离，否则申领
  main 租约）。工具清单三处（manager/MCP/prompt）同步，镜像测试守卫。

架构边界：无新增架构例外（architecture 测试绿，baseline 32 不变）；
无上帝包/Manager 扩张——Manager 拆为进程生命周期 / session 表 /
页面动作三层文件内聚，session 状态机与截图类型独立成文件；
Domain 不依赖 API/Infrastructure 的既有边不变；私网安全边界未
放松（策略检查逐 session 执行，截图/源码同样复检当前 URL）；
密钥不进日志/响应（owner id 非密钥，token 仍只走请求头）。

## 4. 前端

- 设置页：开关自动渲染（schema 驱动），中文标签/说明如 §1。
- 浏览器页：模块关闭横幅 + 按钮禁用；session 列表（id/种类/
  状态/owner/URL）；刷新状态/刷新快照/停止浏览器按钮；运行状态
  与临时 profile 提示；截图失败显示后端真实错误；blob URL 回收。
- 无紫色（沿用现有设计令牌）。截图：
  `docs/screenshots-browser2/settings-browser-module-switch.png`、
  `browser-page-sessions.png`（隔离真二进制 + 真 Chrome 截取，
  人工核看：开关为开、main session ready 列表正确）。

## 5. 测试证据

- 单元（新增）：状态转换表、所有权/隔离（假 CDP 双 owner）、
  main 租约 busy/前端抢占、非 navigate 不启动、截图工具回图、
  降采样/截断明示、模块开关、Status 不阻塞、并发开 session、
  waiting_user；MCP image block 构造/剥离/非法图 diagnostic/
  关模块工具消失/owner 注入剥离；app DTO 不剥图/禁用 403；
  config 旧文件默认开/显式关/写入往返。
- 集成（真 Chrome for Testing 159，本地测试页）：
  双隔离 session cookie jar 互不串扰（ALPHA/BRAVO/none 三方
  回显）、跨 owner 拒绝、截图真 PNG（5917B，780×437）、关 A 保
  B、main 与隔离 jar 分离。`TestRealChromiumMultiSessionIsolation`
  无 Chromium 时 skip（`LEVER_BROWSER_TEST_EXE` 可指定）。
- 隔离真二进制：设置 API 关模块 → status `enabled:false,
  running:false, tools:[]`，collab-mcp `tools/list` 只剩 6 个
  协作工具、零 `browser_*`；再开启恢复。dsh 透传见 §2。
- 全量：`go build ./...`、`go vet ./...`、`go test ./...` 全过；
  `go test -race ./internal/tools/browser/ ./server/mcp/collaboration/`
  全过；前端 `npm run build` 过；架构测试例外不增。

## 6. 未验项（如实标注）

- Windows 真机：headed 真窗口、Edge、单例/profile 锁、Job
  Object、DPR 坐标、隔离 context 在 headed 下的窗口形态。
- 真视觉模型理解截图的质量；真实站点长尾（iframe/shadow DOM/
  dialog/下载/验证码）属 Phase 4/5。
- 子 agent 身份粒度：MCP 客户端以深度区分 main/sub-agent，
  task id 靠 `LEVER_TASK_ID` 环境注入（daemon 尚未逐任务注入），
  连续子 agent 默认共享 sub-agent 身份的 session；服务端所有权
  强制本身已实测，逐任务隔离待 daemon 注入后自动生效。
- 长稳/并发压测（72h、反复崩溃恢复）属 Phase 8。

## 7. 回滚

- 模块级：设置页关 `browser.enabled` 即完全停用新工具面，
  无需回滚代码；config 删键恢复默认开。
- 代码级：本轮改动集中在 `internal/tools/browser/`（manager/
  snapshot/source_mouse 重构 + 新增 session.go）、
  `internal/app/browser`、`server/mcp/collaboration`、
  config/catalog/compose 接线、前端 BrowserPage、prompt 一行。
  无数据迁移（profile 目录结构不变、config 只新增可选键），
  回退到上一版二进制即可，旧 config 含 `browser.enabled` 时
  旧版会因未知键报错——回退前删该键。
