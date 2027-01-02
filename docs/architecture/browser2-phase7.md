# Lever Browser 2.0 Phase 7 实施记录（浏览器页）

日期：2026-12-31。范围：只动浏览器页（`frontend-src/src/pages/BrowserPage.vue`）
+ 必要的只读端点；未动 `skills/`，未顺手改其他前端页面。未打包、未推 GitHub。

## 1. 后端盘点与补齐

已有端点足够覆盖写操作：`GET /api/browser/status`（sessions/approvals/
downloads/log）、`POST /api/browser/handoff`、`POST /api/browser/approvals/{id}/approve|reject`、
navigate/snapshot/screenshot/action/stop。本轮只补一处缺口：

- **新增只读端点 `GET /api/browser/a11y?session_id=&offset=&limit=&query=&interactive_only=`**
  （owner 会话专用，agent-token allowlist 不含它，有测试守卫）。
  此前前端只能用 action 工具看自己 session 的 a11y，agent 的隔离
  session 看不了。`Manager.A11ySnapshotForUser` 允许用户查看任意
  session，但不夺所有权：对非 frontend 拥有的 session 捕获后恢复其
  原 a11y 观察与 snapshot_id（agent 的 ref 不失效，返回的 ref 仅展示），
  也不清交回后的 re-observe 门（用户看过 ≠ agent 重新观察过）。
- 审批记录新增展示字段 `snapshot_id`/`ref`（绑定信息）；参数/活元素
  哈希仍不外露（args 哈希含输入文本，外露是离线猜测 oracle）。
- status DTO 补 `started_at`/`last_used_at`（结构体已有、此前被 DTO 丢弃）。

## 2. 浏览器页功能

去卡片化（留白 + 发丝线 + 字号层次，沿用全局 `.card` 令牌）、无紫色
（淡蓝/蓝 accent）、响应式（观察区宽屏双列、窄屏单列）、背景全覆盖
（全局 shell）。页面打开期间每 5 秒自动刷新状态（后台标签暂停），
handoff 请求与待批动作无需手动刷新即可见。

1. **Session 列表与状态**：id、主/隔离、生命周期状态、控制权、owner
   （kind/agent/task）、profile、标题、URL、创建/最后活动时间、
   needs_observe 标记、最后操作/错误（由 status.log 按 session 取最新）。
2. **控制权 handoff UI**：handoff_pending 确认/拒绝、agent_controlled
   请求接管、user_controlled 交回、paused 恢复、任意态暂停；每态附
   一行说明（谁被服务端拒绝、交回后 agent 先重新观察）。
3. **下载列表**：文件名、状态、大小/总量（进行中带进度条）、来源 URL、
   开始/结束时间、可执行/隔离标记；说明受控目录、从不打开执行。
4. **a11y 视图**：与 DOM 编号元素分 tab（observation=a11y/dom 两套 ref
   明示）；session 选择、名称过滤、仅可交互、分页；树形缩进展示
   role/name/状态标记/ref，元信息含原始/丢弃/返回节点数、压缩体积、
   partial/truncated 标记；自己 session 的 ref 可点击，他人 session
   只读展示。session 行有「看 a11y」直达。
5. **审批卡**：待批置顶，含工具、原因、目标元素、页面、session、
   发起 owner、绑定快照/ref、申请时间与过期倒计时，批准/拒绝走既有
   端点；无待批时显示最近决定。明示批准一次性绑定、参数只哈希不展示。

保留原有：URL 归一化导航、DOM 编号点击、截图/网格截图与坐标、模块
关闭横幅、停止浏览器、结构化动作日志（后端 log 优先）。

## 3. 验证

- 前端 `npm run build` 过；`go build ./...`、`go vet`（browser/app/api）过。
- `go test ./internal/tools/browser/ ./internal/app/browser/ ./internal/api/`
  全过（含新增 `browser_phase7_test.go`：用户看 agent session a11y
  非侵入、审批绑定字段不泄哈希；agent-token 拒绝 a11y/handoff/审批决定）。
- 架构测试过，例外基线 32 不增。
- 隔离真二进制 + 真 Chromium + 本地测试页种子真实数据（导航、普通链接
  点击、支付按钮触发待批、handoff_pending、导航触发真实下载完成
  200KiB、a11y 20/46 节点）：桌面 1440 + 手机 390 截图在
  `docs/screenshots-browser2-phase7/`，人工核看无溢出/遮挡，
  程序化溢出检查（scrollWidth 与逐元素右边界）两档均干净。
- 截图过程抓到并修复一个真 bug：a11y 获取函数给 const ref 直接赋值，
  点击后卡在「获取中」；已改 `.value` 并给 busy 加异常清理。

## 4. 未验/发现

- Windows 真机 headed 下的 handoff/下载/a11y 形态未验（同 Phase 4/5）。
- **发现（既有，非本轮引入）**：headless 真 Chromium 下点击带
  `download` 属性的链接，请求未发到服务器、无下载记录（普通链接
  点击正常，导航到文件 URL 的下载记录正常 completed）。疑似点击
  派发（无 mouseMoved）或 Fetch 拦截与下载激活的交互，属 Phase 5
  下载链路，建议单独排查；本轮范围只做浏览器页，未顺手改点击派发。
- 多 session 并排（agent 隔离 session 与主 session 同屏）未截图：
  种子只有主 session；隔离 session 的 a11y 非侵入已由单元测试覆盖，
  列表渲染与主 session 同代码路径。
