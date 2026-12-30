# ADR-0012 前端整理（设计令牌 / Canvas 拆分 / App 拆分与客户端层）

日期：2026-12-29
状态：已实施（Lever_reconstruction 增量重构，行为/视觉不变；
下述超时与错误文案两处失败路径细节统一）

## 背景

前端原为三个巨型文件加散落样式：`App.vue` 1836 行（壳 +
10 个页面 + 全部页面逻辑）、`Canvas.vue`（画布 + dock +
全部面板）、`style.css` 与各组件里散落的颜色/间距/圆角/
阴影字面量；后端请求约 97 处（`lib.js` 的 `api()` 约 87
处调用 + 10 处直连 `fetch`），流式/zip/blob/健康检查/上传/
SSE 各写各的 header、cookie 与错误处理；`localStorage`
33 处、`sessionStorage` 8 处，键名字面量散在 8 个文件。
分三块整理，每块构建 + 测试 + 截图核对后才进下一块。

## 第一块：设计令牌 tokens.css

- `frontend-src/src/tokens.css`（114 行）为颜色/间距/字号/
  圆角/阴影/z-index/时长/缓动/玻璃配方的单一事实源，取值与
  令牌化前逐字一致；组件 CSS 只引用令牌。
- 例外明示在文件头：data-URI chevron（SVG 读不了 CSS 变量，
  两色镜像 `--chevron*`）、JS 里持久化的自定义节点颜色
  （喂 `<input type=color>`，镜像 `--cat-custom`）、第三方
  katex.css。动态局部变量（`--cat`/`--glow`/`--dockscale`/
  `--fs`）保留局部。
- JS 定时器与 CSS 动画共用时长令牌：panelManager 的
  `durationMs()` 运行时读 `--dur-*`，镜像值作非 DOM 回退。

## 第二块：Canvas 拆分 + panelManager

- `Canvas.vue` 只留画布装配（Vue Flow、节点/连线、导入、
  子图）；dock 与面板拆为 `CanvasDock` / `NodeLibraryPanel`
  （节点库二/三级）/ `CustomNodePanel`（自定义节点表单）/
  `RecipesPanel` / `CapabilityPanel`，领域逻辑拆为
  `useRecipes` / `useCustomNodes` composable。
- `canvasStore.js`：每次挂载画布新建的 per-mount store
  （dock 几何、picker、recipes/custom 领域 API），经
  provide/inject 共享，离开画布即丢弃，与拆分前组件局部
  状态的生命周期一致；`sideOpen` 与子图栈仍在全局层。
- `panelManager.js`：dock 次级面板的唯一协调者——组内互斥
  （先缩回兄弟面板再弹出）、closing 状态与每面板独立定时器
  （旧共享定时器会互相取消）、锚点与几何。加面板 =
  一次 `register()`，协调者不改。`panelManager.test.mjs`
  锁定互斥/动画/锚点语义。

## 第三块：App 拆分 + API 客户端 + storage + 全局 store

### 页面组件（src/pages/）

`App.vue` 1836 → 680 行，只留壳：登录、导航栏、顶栏/状态栏、
后端健康横幅、画布草稿同步/运行/模板、状态轮询 + SSE、
agent-ui 桥。10 个页面各独立组件，页面局部表单/筛选状态
随页走，模板与逻辑逐字搬运（根节点去掉 `v-else-if`，
scoped 样式随页）：

| 页面 | 行数 | 页面 | 行数 |
|---|---|---|---|
| TasksPage | 251 | SettingsPage | 172 |
| ApprovalsPage | 53 | SkillsPage（含导入 modal） | 154 |
| MemoryPage | 43 | BrowserPage | 79 |
| KnowledgePage | 158 | EnvPage | 42 |
| DiagPage | 82 | SystemPage（系统/备份） | 73 |

对话中心（`Chat.vue`）与画布（`Canvas.vue`）此前已是组件，
不重复拆。两处接线方式随拆分调整、语义不变：设置页 agent
token 改为页面挂载时载入（壳一次只挂一个页面，挂载=进入，
替代原 view watcher + 登录/demo 特判）；任务页流式输出刷新
改由页面向 store 注册 hook，壳轮询时调用，卸载注销。

### 全局 store（src/store.js，218 行）

状态所有权三层，不重复造：

- 全局 store：会话/视图、画布文档（nodes/edges/params/子图
  栈）、服务端数据列表、toast/modal/后端健康、主题/字体/
  dock 缩放偏好、能力面板开关、画布 epoch/冲突。App 创建
  并 provide，页面 `useAppStore()` 注入，不再 props 钻取。
- canvasStore（第二块）：per-mount 画布 UI 状态。
- panelManager（第二块，canvasStore 内）：dock 面板协调。

跨页共享动作在 store 里以工厂存在一份：`createApprovals`
（画布底部审批卡 + 审批中心共用 busy/拒绝原因/fail-closed）、
`createEnvActions`（dsh 向导 modal + 环境/设置/系统页）、
`createBackupActions`（系统页快照/恢复 + Skills 页修改前
快照）。壳专属动作（loadLive/refreshView/refreshStatus：
轮询、SSE、草稿同步只有壳能拥有）由 App 在挂载前挂到
store 上，页面经 store 调用。诊断日志归一化拆为纯函数
模块 `logFormat.js`（store 持有 S.logs，DiagPage 用筛选）。

### API 客户端（src/api.js，162 行）

全部后端请求单一出口：直连 `fetch` 10 处 → 1 处（api.js
内部）；`api()` 调用 89 处全部经客户端（含原直连的 zip
导入、自定义节点导入、agent-ui 上报改走 `api()`）。

- 鉴权 cookie：fetch `credentials:'same-origin'`、上传 XHR
  `withCredentials`、SSE `openEvents()` 同一约定。
- 错误格式：`api()` 恒 resolve `{ok,status,data,error}`，
  `error` 为归一化 `{code,message}`（取 `data.error` 对象/
  字符串或 `data.message`），`data` 原样保留；调用方 40 余处
  `r.data?.error?.message` 改读 `r.error?.message`。网络失败
  仍 throw（与旧 helper 一致），调用方据此区分 HTTP 错误。
  细节变化：后端只回 `{message}` 时现在能显示该文案，
  此前落到各调用方兜底文案。
- 超时统一：一套机制。无调用方 signal 时默认 120s；
  调用方传 signal 表示其自有截止（画布导入分阶段超时、
  对话等待看门狗），不叠加默认；`timeoutMs:0` 关闭、显式
  值与调用方 signal 合成。超时 throw
  `{name:'TimeoutError',code:'timeout'}` 且不触发
  backend-down（慢端点 ≠ 守护进程死了）；调用方 abort
  原样透传 reason。长请求在调用点显式 `timeoutMs:0`：
  模型测试连接、浏览器导航/截图、环境补全、备份/恢复、
  能力与知识库导入、zip 导出——由其服务端截止或用户
  配置的 `request_timeout_ms` 治理。健康检查 `/healthz`
  静默+不缓存+10s 截止（此前无截止）。
- backend up/down 事件契约不变（壳横幅）；历史上静默的
  路径（健康检查、agent-ui 上报、blob 下载）传
  `notify:false` 保持静默。
- 流式对话、blob 下载走 `apiRaw()`；附件上传走
  `apiUpload()`（XHR 进度，无超时，与原行为一致）；
  诊断包下载是普通 `<a href>`（同源 cookie），非 fetch，
  不收口。`lib.js` 不再导出 `api`，只留节点/端口元数据、
  demo 数据与配方解析。

### storage（src/storage.js，71 行）

全部键名集中声明（local 13 + session 3，字符串与历史
逐字一致，不孤立已有用户状态），安全读写：配额/隐私模式/
损坏 JSON 返回兜底不 throw；`storageSetJSON` 返回布尔，
对话会话保存的「配额失败→缩小重试」分支据此保留。
`localStorage`/`sessionStorage` 代码引用 41 处 → 0
（仅 storage.js 内部；余 3 处为注释）。

## 验证

- 每块 `cd frontend-src && npm run build` 通过；node 测试
  `node --test src/*.test.mjs` 33/33（原 18 + api 10 +
  storage 5，锁定 cookie/错误归一/超时合成/abort 透传/
  键名字符串/配额分支）。
- 隔离目录构建 Go 二进制（内嵌新 dist）启动，headless
  chromium 截图 17 张存 `docs/screenshots-recon/`：登录
  （首次初始化）、真实画布、demo 画布/对话/任务/审批/
  记忆/知识库/诊断/设置/Skills-MCP/浏览器/环境/系统、
  节点库二级/三级、自定义节点表单。逐张看图无明显破版，
  各页 console 无 JS 错误（登录前 agent-ui/me 未登录响应
  的资源错误为既有行为）。截图过程抓到并修复一处漏
  import（App 的 `ref`）。
- 交互冒烟（真实服务）：初始化→登录→12 页导航、设置页
  agent token 载入（掩码）、Skills 导入 modal、demo 任务
  流展开、demo 审批批准后徽标 2→1，均无 pageerror。

## 未做 / 后续

- `Chat.vue`（972 行）与 `Canvas.vue`（716 行）仍是最大
  组件；`lib.js` 的 DEMO 数据与 `style.css` 全局样式未动。
- 附件上传无超时（大文件慢链路，与原行为一致）；如需
  上限应在 apiUpload 加可配 timeout 并在 Chat 给重试。
- 前端无类型检查（纯 JS + SFC）；页面/store 契约靠测试与
  截图锁定，后续可考虑 JSDoc 类型或 TS 渐进迁移。
