# Lever 现有浏览器实现只读审计（browser2 前置）

日期：2026-12-31。范围：`~/workspace/Lever_reconstruction` 当前工作树源码静态审计，未改代码、未跑真机浏览器。Windows 行为（单例接管、taskkill 杀树、Job Object 缺失、crashpad）均标注为代码推断/未真机验证。既有 `BROWSER_AND_SETTINGS_REQUIREMENTS.md` 的部分结论已被后续改动部分缓解，本文以当前代码为准重新核对。

## 0. 结论先行

现有实现不是「没有浏览器」，而是四层都已存在、但每层各断一截：

1. **启动层**：能发现 Edge/Chrome/Chromium、隔离 profile、候选回退、profile 被占时换临时 profile；但启动 URL 写死 `about:blank`、target 复用只查一次、无会话恢复抑制、所有内核共用同一持久 profile。
2. **控制层**：手写裸 CDP + 手写 WebSocket，零第三方 CDP/WS 依赖；编号 snapshot 链完整。但只有一个全局 target/session/snapshot，**没有所有权/租约模型**——前端、工作流节点、MCP 主/子 agent、agent-token HTTP 调用者共用同一页面，靠一把全局锁串行单步动作，多步序列可被互相打断。
3. **工具层**：MCP 11 个 `browser_*` 工具已挂载并代理到主进程，`approved` 被强制剥离（不能自批）；但参数校验基本只有 MCP schema 的 `required`，服务端是静默类型强转/钳制；高风险动作返回 `needs_approval` 后**没有可恢复的待批动作**，MCP 路径是死胡同。
4. **截图层**：CDP 能抓 PNG、网格图也能画；但普通截图在工具层被丢弃、网格图的 `image_base64` 在 HTTP DTO 被剥掉、MCP 只回 text block。**模型至今看不到任何一张图**，这是三处断点叠加，不是单点 bug。

已知问题核对：

| 已知问题 | 当前状态 | 证据 |
|---|---|---|
| `--new-window about:blank` 写死 | **仍在**，`buildLaunchArgs` 无 URL 参数 | `internal/tools/browser/discover.go:398,424` |
| 双窗口竞态 | **仍在**：`openTargetLocked` 只查一次 `Target.getTargets`，无轮询等待；候选回退与会话恢复两条副线也未堵 | `internal/tools/browser/manager.go:645-671` |
| profile 接管 | **部分缓解**：启动前查 `DevToolsActivePort` 是否应答、被占换临时 profile、启动后校验端口一致、拒绝日常 profile；但孤儿窗口本身不处理、临时 profile 丢登录态且前端不显式提示 | `manager.go:366-446,504-524,617-643`；`discover.go:367-396` |
| crashpad | **未处理**：无 `--disable-crash-reporter` 类 flag，所有候选内核共用同一 profile 目录，stderr 只留尾部 300 字符进错误信息 | `discover.go:398-426`；`manager.go:547,605-615` |
| 截图丢弃 | **仍在**，且是三段断裂（见 §7） | `snapshot.go:603-608`；`internal/app/browser/browser.go:78-98`；`server/mcp/collaboration/collaboration.go:279-297` |
| 内核选择进设置 | **已做**：`browser.kernel` 进 config.toml + 设置页选择器 + 实际检测路径/搜索路径展示；但检测语义是「下次启动会选谁」，与正在运行的内核可能不一致，UI 文案称「当前实际内核」易误读 | `config.example.toml [browser]`；`frontend-src/src/pages/SettingsPage.vue:416-437`；`internal/app/browser/browser.go:224-253` |

## 1. 依赖图

```mermaid
flowchart TD
  subgraph FE["前端 (Vue)"]
    BP["BrowserPage.vue<br/>极简浏览器页 79 行"]
    SP["SettingsPage.vue<br/>内核选择/检测"]
  end
  subgraph API["internal/api"]
    R["routes.go / routes2.go<br/>/api/browser/* /api/settings/browser"]
    AT["agent_token.go<br/>agent 允许名单"]
  end
  subgraph APP["internal/app/browser"]
    SVC["Service<br/>超时/approved 守卫/DTO/设置持久化"]
  end
  subgraph TOOLS["internal/tools/browser (核心, ~4100 行非测试)"]
    MGR["Manager (manager.go 1026 行)<br/>进程+target+session+snapshot+锁+日志"]
    DISC["discover.go<br/>发现/启动参数/profile"]
    CDP["cdp.go 手写 CDP 客户端"]
    WS["ws.go 手写 RFC6455 客户端"]
    SNAP["snapshot.go 编号元素+11 工具分发"]
    SEC["security.go URL 策略/高风险分类/下载隔离"]
    SM["source_mouse.go 源码定位/坐标鼠标/网格图"]
    EC["error_collect.go 页面错误→obs"]
    SET["settings.go 设置结构/旧 JSON 迁移"]
  end
  subgraph CALLERS["其他调用方"]
    MCP["server/mcp/collaboration<br/>browser.go: 11 工具定义+HTTP 代理"]
    WF["workflow 节点 → tools/adapter<br/>open_page/snapshot/act"]
    ENV["agent/daemon/env.go 环境检测"]
  end
  COMPOSE["internal/compose<br/>组装 Manager/热应用设置/关停"]
  CFG["config.toml [browser]<br/>+ LEVER_BROWSER 环境变量"]
  BROWSER["Edge/Chrome/Chromium 进程<br/>CDP ws://127.0.0.1:port"]
  DSH["dsh 主/子 agent"]

  BP --> R
  SP --> R
  R --> SVC
  AT -.守卫.-> R
  SVC --> MGR
  DSH --> MCP
  MCP -->|"POST /api/browser/action<br/>agent token, approved=false"| R
  WF -->|"直连 Manager<br/>绕过 app/browser"| MGR
  ENV --> DISC
  COMPOSE --> MGR
  COMPOSE --> SVC
  CFG --> COMPOSE
  MGR --> DISC & CDP & SNAP & SEC & SM & EC & SET
  CDP --> WS
  WS --> BROWSER
  MGR -->|"exec 启动/杀树"| BROWSER
  SEC --> FETCH["tools/fetch<br/>IsFakeIP/IsPublicIP 共用判定"]
  SNAP --> KERNEL["internal/kernel<br/>Envelope"]
  EC --> OBS["observability/obs<br/>browser_error 记录"]
```

依赖要点：

- `go.mod` 无 Playwright/Puppeteer/chromedp/gorilla-websocket 等任何浏览器/CDP/WS 依赖；直接依赖只有 `golang.org/x/crypto|sys|text` 与 `modernc.org/sqlite`。浏览器包内唯一第三方 import 是 Windows 注册表 `golang.org/x/sys/windows/registry`（`registry_windows.go`）。
- 内部依赖：`tools/browser → infrastructure/errcode|env|jsonstore`、`tools/fetch`（私网/fake-IP 判定）、`kernel`（Envelope）、`observability/obs`。`app/browser → tools/browser`；`api → app/browser`；MCP 层不 import 浏览器包（仅测试 import 做工具清单镜像校验），靠 HTTP 代理——这条边界是干净的。
- 例外：工作流节点经 `tools/adapter` **直连 Manager**，绕过 `app/browser` 的超时与 approved 守卫，approved 来自工作流审批流（`internal/tools/adapter/tools.go:300-341`）。同一 Manager 因此有两条入口、两套超时/错误包装。
- `agent/daemon/env.go:171` 环境检测用 `FindBrowser(executable)`，**忽略 kernel 选择**：选了 Chrome 但只装 Edge 时，环境页报「已找到 Edge」，浏览器实际启动却会因 kernel 过滤失败。架构例外表里已登记这条跨模块依赖（`internal/architecture/exceptions_test.go:69`）。

## 2. 启动器：参数 / profile / 窗口管理

### 2.1 发现顺序（`discover.go:41-95,195-217`）

1. `browser.executable` 显式路径：存在才用，不存在直接报错（不回退）；**且完全绕过 kernel 过滤**。
2. `LEVER_BROWSER`（兼容旧名 `PRIVATE_AGENT_BROWSER`）：存在则独占；不存在则**静默回退**自动检测（与显式路径行为不对称）。隐藏问题：环境变量候选**仍受 kernel 过滤**——`LEVER_BROWSER=chrome 且 kernel=edge` 会报找不到所选内核，而显式路径不会。
3. Windows 注册表 App Paths（msedge→chrome，HKLM/HKCU，含 WOW6432Node）→ 已知安装目录（厂商优先：Edge 全部位置 → Chrome → Chromium → Edge Beta → Chrome Beta，含 `Program Files (x86)` 字面回退）→ PATH（msedge…chrome）。kernel 过滤在完整候选表上做，失败时错误带全部搜索路径。
4. 内核分类靠路径子串（`ClassifyKernel`）：路径里含 `chromium` 即判 Chromium——如 `C:\Users\chromium\chrome.exe` 会误判；Beta 版与正式版同类。

### 2.2 启动参数（`buildLaunchArgs`，`discover.go:398-426`）

固定：`--remote-debugging-address=127.0.0.1`、随机空闲回环端口、`--user-data-dir=<绝对路径>`、`--profile-directory=Default`、`--no-first-run`、`--no-default-browser-check`、`--no-service-autorun`、`--disable-extensions`、`--disable-sync`、`--disable-background-networking`、`--mute-audio`；条件：`--headless=new --disable-gpu` / `--no-sandbox` / `--proxy-server=`；最后恒定 `--new-window about:blank`。

缺失（与已知问题直接相关）：

- **无 URL 参数**：navigate 的 URL 是启动后 `Page.navigate` 才传。任何非 navigate 工具先被调用（snapshot/screenshot/click…）都会先拉起一个 blank 窗口；代码层无「未导航先报错引导」的门控，只靠 prompt 写 navigate first。
- **无会话恢复抑制**：没有 `--disable-session-crashed-bubble`/`--hide-crash-restore-bubble` 类 flag，也不写 profile 的 `restore_on_startup` 偏好。持久 profile 上次崩溃/被强杀后，旧标签恢复 + `--new-window` 叠加 = 双窗副线之一。
- **无 crashpad 抑制**：没有 `--disable-crash-reporter`/`--disable-breakpad`。
- **无窗口尺寸/位置/缩放**：headed 视口由 profile 上次窗口状态决定，headless 用浏览器默认；截图网格坐标因此不可复现，也无 `--force-device-scale-factor=1` 保证 CSS 像素=图片像素（见 §7 前端坐标问题）。
- `extra_args` 过滤只禁 7 个前缀（user-data-dir/profile-directory/remote-debugging-*/headless/proxy-server，`discover.go:428-457`），且只认 `--name=value` 的 name 精确匹配。`--disable-web-security`、`--ignore-certificate-errors`、`--app=`、`--kiosk` 等都能透传——extra_args 是用户自己的 config，风险等级低，但「隔离 profile/CDP 绑定不可覆盖」的不变式只防住了列出的几项，单横线/下划线变体是否被 Chromium 接受未验证。

### 2.3 profile（`discover.go:367-396`，`manager.go:366-446`）

- 默认 `<data_dir>/browser-profile`（compose 拼绝对路径），持久化：cookie/登录态跨重启保留，这是与 Strata 临时 profile 路线的根本取舍。
- 绝对路径强制（相对路径在 Windows 可能被 Chromium 忽略而落入日常 profile——已有真实教训注释）；日常 profile 根目录（Edge/Chrome/Chromium/Brave 的 User Data）拒绝启动，含形状匹配兜底。
- `.lever-profile` 哨兵文件只写不读：注释说「供后续区分我们的 profile 与外来 profile」，但全仓无读取点。指向一个非日常的外来 profile 目录不会被发现。
- **所有内核共用同一 profile 目录**，不按 edge/chrome/chromium 分目录——crashpad「Settings version is not 1」与 profile 版本互斥的土壤仍在；设置页切换内核后下次启动直接拿新内核开旧 profile。
- 占用自愈（近期新增，方向对）：启动前读 `DevToolsActivePort` 并探活 `/json/version`，应答=孤儿实例占着 profile → 跳过直接启动、改用临时 profile 并在 Status.Note 里说明；端口已死则删陈旧标记文件；全部候选都「干净退出无 CDP」（单例转交特征）也触发临时 profile 重试。残留问题：
  - 探活只认「该端口 HTTP 200」，端口被别的本地服务复用会误判占用（后果只是降级临时 profile，可接受）；孤儿活着但标记文件被删/CDP 已死时探活失败，靠转交特征兜底。
  - 转交发生时，`--new-window about:blank` 已被转交给孤儿实例，**孤儿窗口会多开一个 blank 标签**——自愈的副作用。
  - `profile_fallback` 字段在 Manager.Status 里有，但 `app/browser` 的 Status DTO 手写白名单**没透传**它（也没有 kernel/actual_kernel/kernel_path/profile 之外的内核字段，`browser.go:52-76`）；前端浏览器页不显示 Note，用户只会感到「登录态没了」。
  - 临时 profile 的下载目录随之漂移；下次启动重试持久 profile，无自动回收孤儿、无提示用户关哪个窗口（错误信息里有文字提示，但走临时 profile 成功时不报错）。
- 无跨进程锁：两个 Lever 进程指向同一 data_dir 时，两个 Manager 抢同一 profile，靠 Chromium 单例仲裁，结果是其中一个降级临时 profile 或转交，代码层无检测。`limits.max_browser_instances` 配置存在但**全仓无消费点**（只有定义/校验/设置页展示），改它不产生任何效果。

### 2.4 候选回退与进程管理（`manager.go:448-615,853-912`）

- 逐个候选启动：分配空闲回环端口（先 listen 再关的 TOCTOU 窗口，端口可能被抢；抢占者若是别的 Chromium，靠 profile 端口校验兜底，若是普通 HTTP 服务则等到启动超时）→ exec → 100ms 轮询 `/json/version` 拿 WS 地址 → 校验 profile 内 `DevToolsActivePort` 与本次端口一致（2s 轮询，防接管日常浏览器）。
- 全部候选共享一个 40s 启动总超时（`StartupTimeout` 默认，config 不可调）：第一个候选慢启动吃掉预算，后面的候选可能没机会试满。
- 失败候选 `killLocked` 杀树：Unix 进程组 SIGKILL；Windows `taskkill /T /F`，无 Job Object（注释自认未真机验证）。杀不干净时残窗与下一候选并存——双窗副线之二。Lever 自身被强杀时浏览器成孤儿（Windows 无父死子亡机制），即 profile 占用问题的源头。
- `killLocked` 是硬杀：不走 `Browser.close`（只有 `Stop` 走，3s 超时后同样杀树）。自愈重开、候选失败都硬杀，profile 每次都以「崩溃」状态收尾，喂给会话恢复气泡与 crashpad。
- stderr 只保留尾 4KB，错误信息再截 300 字符；无落日志文件，crashpad 类诊断信息基本丢失。
- 空闲关闭：默认 5 分钟，`touchLocked` 在动作成功后重arm。长动作（wait 30s、navigate 等待）期间定时器到期会阻塞在 `Stop` 的锁上，动作一结束立即关浏览器——空闲语义是「距上次 touch」而非「距上次动作完成」。Status/日志读取不 touch（合理）。

### 2.5 窗口/target 管理（`manager.go:645-709`）

- `openTargetLocked`：`Target.getTargets` 查一次，取**第一个** `type=="page"` 的 target 复用（不看 URL、不看是否前台），没有才 `Target.createTarget about:blank`。启动窗口稍晚出现 → 先建一个、启动窗后到 = 双 target，且后到者永不关闭、永不跟踪。恢复的旧标签、用户手动开的标签都可能被选为「我们的页面」。
- 无 `Target.setAutoAttach`/`setDiscoverTargets`：点击打开新标签/弹窗时 Manager 仍盯着旧 target，snapshot 显示旧页，模型会以为点击无效；用户手动切标签 Manager 无感知。无 `Target.activateTarget`/`Page.bringToFront`，headed 窗口可能在后台/最小化。
- 自愈探活：每次动作前 `ensureStartedLocked` 查进程存活 + CDP 未关 + target 仍在（3s 探活）；target 没了就重开（可能附着到用户手动开的标签上，随后 navigate 直接覆盖它）。
- 只启用 `Page`/`Runtime` 域（错误收集开时加 `Log`/`Network`）。无 dialog 处理：JS alert/confirm、beforeunload、HTTP 认证弹窗、证书拦截页在 headless 下会挂住 evaluate 直到超时；headed 下靠用户手动处理但工具层无提示。

## 3. CDP 实现方式

**手写**，两文件：`ws.go`（242 行 RFC6455 客户端）+ `cdp.go`（182 行请求/响应配对）。无依赖的理由写在 ws.go 头注释：依赖预算 + CDP 只是 JSON 文本。

- WS：只连 loopback（ws scheme、IP loopback 或 localhost；`localhost` 靠 DNS 解析，未校验解析结果）、校验 `Sec-WebSocket-Accept`、客户端帧掩码、分片组装、ping→pong、单消息上限 32MiB。缺失：握手后无读超时/心跳（半开连接 readLoop 永久阻塞，`isClosed` 为假，靠下次动作的探活超时才发现；Status 会报 running）；写无超时，写阻塞时调用方 ctx 超时也救不回来，`close()` 还要抢同一把写锁——`killLocked` 理论上可被卡死；服务端掩码帧、RSV 位、控制帧合法性不校验；分片中途来新数据帧会覆盖已组装内容。
- CDP client：单 WS、flatten 模式 session、pending map 按 id 配对、事件同步回调 `onEvent`。隐藏问题：
  - `newCDPClient` 先起 readLoop，`ensureStartedLocked` 之后才赋 `m.cdp.onEvent`（`manager.go:322-323`）——事件若在赋值前到达会被丢，且这是对同一字段的无同步读写（data race，`go vet`/race 检测应能抓）。
  - 事件不带 sessionId 过滤：任何 target/session 的事件都进 error collector，弹窗页面的 console 错误会记到主页面头上。
  - `call` 的超时：ctx 已有 deadline 就用 ctx 的（app 层 60s），没有才补 30s。单个 CDP 调用可挂满 60s 且全程持有 Manager 全局锁（见 §5）。
  - CDP 错误只保留 message，原始 numeric code 丢弃，统一 `browser_cdp_error` 且不可重试——瞬时错误与真错误不可区分。
  - `evaluate`：脚本恒为自有常量 + JSON 编码参数（模型文本不进代码，这点干净）；页面异常只取 `exceptionDetails.text`（常是无信息的 "Uncaught"），description/行号丢弃。
- 实际用到的 CDP 方法面很小：Target.getTargets/createTarget/attachToTarget、Page.enable/navigate/captureScreenshot、Runtime.enable/evaluate、Input.dispatchMouseEvent/dispatchKeyEvent/insertText、Browser.setDownloadBehavior/getVersion/close、Log/Network.enable（仅错误收集）。无 DOM/Accessibility 域——snapshot 完全靠注入 JS `querySelectorAll`，因此 iframe、shadow DOM、canvas 内容不可见，元素可见性判断只有尺寸+display+visibility（不查 opacity、遮挡、视口外）。

## 4. Session / 所有权模型

**没有所有权模型。** Manager 是 compose 组装的进程级单例（`compose.go:305-314`），内部恰好一份：`cmd/cdp/sessionID/targetID/snapshot`。工具调用不带 owner/chat/task 身份（ctx 里只有可观测性 trace 用于错误归因），无租约、无「谁开的页面谁用」、无多 session。

后果：

- 前端浏览器页、工作流 browser 节点、MCP 主 agent、MCP 子 agent、直接拿 agent token 的调用者，全部操作同一页面。单步动作被全局锁串行，但**多步序列不原子**：A navigate → B navigate → A click，A 的 snapshot_id 已失效（click/type 有新鲜度校验兜底），但 press/scroll/wait/mouse/source/screenshot 无任何新鲜度/归属校验，会直接作用在 B 的页面上。
- 全局单 snapshot：任一方 snapshot/动作后生成新 snapshot，其他方手里的 snapshot_id 立即变 stale。前端与 agent 互踢是设计内行为，无提示。
- `approved` 是调用方自报布尔：app 层只拦「agent token 自带 approved」（`browser.go:166-175`），主人会话请求可对任意动作直接 `approved=true`，不绑定具体动作内容、无审批卡核对；工作流路径的 approved 来自节点审批。MCP 路径恒 false，高风险动作只回 `needs_approval`，**没有待批动作的存储与恢复执行**——主人批准后也无法让 agent 继续那一下，只能人工在 headed 窗口里做或改走工作流。prompt 只写「stop and wait」，等待之后无下文。
- 审批分类基于 snapshot 时的元素文本（`classifyClick/classifyType`），click 执行时按 ref 取的是**活 DOM 节点**重新算坐标：页面脚本在 snapshot 后改掉按钮文案（如改成「支付」）或把普通输入框改成 password，分类不会重跑——审批判定与实际被点元素之间存在 TOCTOU。坐标鼠标路径的 `elementAtLocked` 是 best-effort，取不到元素时返回空 Element、分类放行（fail-open）。
- CDP session 是 flatten 单 session；target 被关后 session 失效靠探活重建。无 session 级的页面状态隔离，cookie/登录态是 profile 级共享（这正是持久 profile 的目的，但也意味着任何调用方都能用已登录态）。

## 5. 并发锁

- `Manager.mu` 一把大锁串行所有动作，且**持有期间做网络与 CDP 等待**：启动（最长 40s）、navigate+waitReady（10s+）、wait（30s）、每次动作前的当前 URL 策略复检含 DNS 解析。连带：
  - `Status()` 也要拿 `mu`：浏览器忙时状态接口阻塞，前端状态刷新、设置页 DTO（内部调 Status）一起挂；`Stop` 同样排队，无法在动作挂死时从 UI 强停。唯一不阻塞的是 ActionLog（独立 `logMu`，为下载事件回调防死锁而拆，注释完整）。
  - 等锁不响应 ctx 取消：HTTP 客户端已断开、MCP 已超时，排队中的动作拿到锁后仍会执行。无队列公平性/深度上限。
- `policyMu` 与 `mu` 分工不一致（隐藏 race）：`SetBrowserSettings`/`ApplyNextLaunch` 在 `policyMu` 下改 `cfg.Executable/Kernel/Headless/ProxyURL/ExtraArgs/IdleTimeout/DownloadDir`，而启动/Status 在 `mu` 下读这些字段。设置保存与浏览器启动并发时是无同步读写。
- `errorCollector`、`tailBuffer`、CDP pending map 各有小锁，设计上避开了 readLoop 拿 `mu` 的死锁；但 `onEvent` 同步跑在 readLoop 上，sink 若阻塞则所有 CDP 响应停摆（靠约定「sink 不得阻塞」，compose 接的是 Recorder.Add）。
- 锁顺序目前无反转（mu→policyMu/logMu/collector.mu），未见死锁环。

## 6. MCP browser_* 工具清单与参数校验

11 个工具在三处各维护一份清单：`tools/browser.Tools()`（snapshot.go:550-564）、`server/mcp/collaboration/browser.go:100-145` 的 schema、workflow schema 的 action 枚举。测试只校验前两者**名字与顺序**一致，参数/描述漂移测不出来。

| 工具 | MCP 必填 | 服务端实际校验/钳制 | 审批 | 返回 |
|---|---|---|---|---|
| browser_navigate | url | URL 归一化（裸域名补 https、私网补 http）+ scheme/凭据/私网/DNS 策略 | 无 | snapshot（≤60 元素） |
| browser_snapshot | —（offset/limit 可选） | offset<0→0，limit≤0→60，超界钳制，全静默 | 无 | snapshot 分页 |
| browser_click | snapshot_id, ref | snapshot 新鲜度、ref 存在、未 disabled；坐标取活节点 | 高风险文案/submit 无标签 | 新 snapshot |
| browser_type | snapshot_id, ref, text（clear 可选） | 同上；text 静默截断 10000 runes；不校验目标是文本字段 | password/OTP/支付字段 | 新 snapshot |
| browser_press | key | 白名单 14 键（Enter/Tab/Escape/Backspace/Delete/方向/Page/Home/End/Space） | 无（Enter 提交表单不查高风险） | 新 snapshot |
| browser_scroll | dy | 静默钳制 ±5000，0→600；只滚主窗口 | 无 | 新 snapshot |
| browser_wait | text（timeout_ms 可选） | timeout≤0 或 >30s → **重置为 10s**（不是钳到 30s）；只查 body innerText | 无 | 新 snapshot/超时错误 |
| browser_screenshot | — | 当前 URL 策略复检；PNG ≤10MiB | 无 | **只有 snapshot，图被丢弃** |
| browser_source | —（selector/text 均可选） | 至少一个非空（服务端报错）；selector≤500、text≤200、limit 钳 1..20；任意 CSS selector | 无 | snapshot+source |
| browser_mouse | action, x, y（to_x/to_y 可选） | action 枚举 move/click/double_click/drag；坐标须在视口内；无 snapshot 绑定 | click 类查坐标下元素（fail-open） | snapshot+mouse |
| browser_screenshot_grid | — | 同 screenshot + 服务端画 100px 网格 | 无 | snapshot+grid 元信息，图在 DTO 被剥 |

参数校验总评：

- MCP schema 只有 `type/required/description`：无 `additionalProperties:false`、无 enum（key/action）、无 minimum/maximum。未知字段一路透传到 `ExecuteTool` 后被忽略。
- 服务端 `ExecuteTool` 是静默强转：`str/num/boolean` 类型不符一律取零值（`snapshot.go:569-581`）。`ref:"3"`→0 报 bad ref；`dy:"600"`→0→实际滚 600（巧合正确）；`text:123`→空串真的输入空；`clear:"true"`→false。错误信息不会指出是参数类型错，小模型难以自纠。
- MCP 层 `callTool` 忽略 arguments 的 JSON 解析错误，args 为 nil 时以空参数继续执行，靠下游报「URL 为空」类错误。
- HTTP 层 `decodeBody` 不禁未知字段，body 上限 1MiB（type 的 10000 runes 在此之内）。
- 工具别名：`ExecuteTool` 接受裸名（click/scroll…，前端/工作流用），MCP 层只认全名。
- 每个动作后自动 snapshot 并重置分页到前 60 个元素：元素总数上限 200（DOM 顺序前 200，非视口优先），默认页 60——小模型容易漏看后段元素，且动作后无法保持原分页位置。
- snapshot 元素文本/label/href 已清洗（href 去 query/fragment），但 **snapshot 顶层 URL 未清洗**：DTO 里 `url` 是原始 `location.href`，带 token 的 query 会进 MCP text 返回给模型（Envelope 路径反而清洗了，`snapshot.go:659-688` vs `app/browser/browser.go:78-98`）。截图 meta 的 URL/title 取自上次 snapshot，用户手动导航后是陈旧值。

## 7. 截图链：capture → DTO → MCP image block

```text
Page.captureScreenshot (PNG, ≤10MiB, manager.go:923-973)
  ├─ 前端: GET /api/browser/screenshot[?grid=1] → PNG blob 直出 ✅ 人能看
  ├─ ExecuteTool browser_screenshot: png,meta 被 `_` 丢弃 → 再 Snapshot ❌ 断点1
  ├─ ExecuteTool browser_screenshot_grid: png≤3MiB 时进 Snapshot.ImageBase64
  │     └─ 工作流 Envelope: data.image_base64 + image_mime ✅(仅网格图, 且是 JSON 文本)
  │     └─ HTTP snapshotDTO: 不输出 image_base64 ❌ 断点2 (app/browser/browser.go:78-98)
  └─ MCP BrowserClient: 读响应上限 8MiB → collaboration 只包 text+structuredContent
        无 {type:"image",data,mimeType} block ❌ 断点3 (collaboration.go:279-297)
```

细节：

- 断点1：`snapshot.go:603-608` 注释写「records the frame」但实际不存档（`SaveScreenshot` 存在却无任何调用方），抓完再做一次 Snapshot——多一次 CDP 往返、刷新 snapshot_id、且 Snapshot 失败时截图成功也报失败。
- 网格图 >3MiB 时 `ImageBase64` 静默不填，无标志位告知模型「图太大被丢了」。
- 断点2：DTO 手写 map 白名单，`image_base64`、`checked`、`has_value`、`captured_at` 都不在内；`source/mouse/grid` 元信息在。Status DTO 同类问题（丢 kernel/profile_fallback 等，见 §2.3）。
- 断点3：即使 DTO 透传，MCP 也只会把 base64 塞进 text/structuredContent——前者污染上下文，后者 dsh 是否转成 image 块无代码保证。正确形态应是剥离 text 中的 base64、单独发 image content block；同时注意 BrowserClient 8MiB 读上限：普通截图 10MiB PNG 的 base64 约 13.3MiB，透传后会被截断成坏 JSON。
- 截图本身：`captureBeyondViewport=false` 只截视口；无 JPEG/质量/缩放选项，PNG 体积对视觉模型不友好；网格绘制是纯标准库手写（含 3x5 数字字体），按 DPR 缩放标签、坐标标 CSS 像素，这部分可复用。
- 前端截图：objectURL 从不 revoke（每次截图泄漏一个 blob URL）；悬停坐标用 `naturalWidth`（设备像素）换算，DPR≠1 时与 `browser_mouse` 的 CSS 像素坐标对不上；截图不可点击定位。

## 8. headless / headed

- 默认 headed（`headless=false`），理由明确：用户能看见、能接管验证码/登录。headless 是同一启动路径加 `--headless=new --disable-gpu`，无独立实现。
- 切换只影响下次启动（`ApplyNextLaunch`），运行中不重启、不提示「需关浏览器才生效」之外的动作；浏览器页无停止/重启按钮（API 有 `/api/browser/stop`，前端没接）。
- headed 的代价即已知问题全家桶：真窗口、单例转交、会话恢复、孤儿、用户手动操作与 agent 抢同一页面。headless 下这些大半消失，但当前代码没有为 headless 做 target 语义适配（`--new-window` 在 headless 下的行为、初始 target 存在与否都靠同一套单次查询逻辑）。
- 无 screencast/推流（明确的设计决定，注释多处声明）：用户看页面靠真窗口或手动截图。browser2 若走 headless+推流路线，这是新增子系统而非改参数。

## 9. 错误归一

- 结构化错误类型 `browser.Error{Code,Message,Retryable,NeedsApproval}` + `errcode` 里约 41 个 `browser_*` 代码，覆盖面好：not_found/launch_failed/profile_reused/profile_is_daily/blocked_private/blocked_scheme/dns_failed/navigation_failed/needs_approval/stale_snapshot/bad_ref/element_gone/coords_out_of_viewport/screenshot_too_large 等。
- 归一在层间漏气：
  - app 层：Navigate/Action 透传 code（但 message 是 `err.Error()`，含「code: 」前缀与 code 字段重复）；Snapshot/Screenshot 把**所有**错误压成 `browser_failed`（`browser.go:122-152`），launch_failed/needs_approval 等在 HTTP 层丢失；Stop 压成 500+browser_failed。
  - HTTP 状态码几乎全是 400（策略拦截、未找到浏览器、需审批、启动失败同码），`retryable/needs_approval` 字段不进 HTTP 错误体（`writeErr` 只有 code+message）。MCP 把整个 HTTP 错误 JSON 当文本抛给模型，code 靠字符串包含传递。
  - 工作流 Envelope 路径保留 code 与 needs_approval 状态，adapter 另传 Retryable——三条入口三种错误形态。
  - 原始错误泄漏点：`dialWS` 部分路径返回裸 err、CDP 参数 marshal、evaluate 结果反序列化、SaveScreenshot 的 os 错误；`launchOneLocked` 的 fmt.Errorf 靠上层拼进 launch_failed 的长消息。
  - 启动失败消息把全部候选尝试+搜索路径+提示拼成一条长文本（对小模型不友好，但对人诊断有用）；无结构化 per-candidate 字段。
  - 页面 console/network/HTTP 错误走 error_collect 进可观测性（去重+限流+trace 归因，设计扎实），但不回给模型：页面 JS 报错导致元素不存在时，模型只看到空 snapshot。
  - 前端：navigate/click 错误有展示；截图失败只 toast「截图失败」，丢 code/message；needs_approval 在浏览器页无审批 UI（clickEl 恒 `approved:false`），高风险元素在前端也点不动且无解释入口。

## 10. 配置项

config.toml `[browser]` 为唯一事实源（A1 统一后），设置页可改全部 11 项，标注生效方式。旧 `browser-settings.json` 仅启动迁移时读一次。

| 配置 | 默认 | 生效 | 备注 |
|---|---|---|---|
| kernel | auto | 下次启动 | auto/edge/chrome/chromium；executable 非空时被绕过 |
| executable | "" | 下次启动 | 保存时不校验存在性，靠检测区报错 |
| headless | false | 下次启动 | 设置页有头/无头分段开关 |
| idle_timeout_ms | 300000 | 下次启动 | 校验 10s..1h；ApplyNextLaunch 只接受 >0 |
| profile_dir | ""→data/browser-profile | 需重启 | 不按内核分目录 |
| download_dir | ""→workspace/downloads | 下次启动 | Manager 注释写 profile/downloads，与 compose 实际默认不一致；下载 allow+50MiB 上限，超限事后隔离，检查只在动作后（screenshot/source 不查） |
| allow_private_hosts | "" | 立即 | 精确 host[:port]；与 fetch 共用；启动时解析失败只 warn 并清空（fail-closed 但静默丢配置） |
| allow_fake_ip | true | 立即 | Clash fake-IP 段放行；与 fetch 共用 |
| no_sandbox | false | 下次启动 | 设置页标危险项 |
| proxy_url | "" | 下次启动 | 与 fetch 共用；无格式校验，含凭据时出现在进程命令行 |
| extra_args | "" | 下次启动 | 分号分隔；过滤见 §2.2 |
| limits.max_browser_instances | 1 | — | **无消费点，死配置** |
| LEVER_BROWSER 环境变量 | — | 启动时 | 见 §2.1 的不对称与 kernel 过滤问题 |

代码内不可配置：StartupTimeout 40s、MaxDownloadBytes 50MiB、CDPEndpoint（attach 模式，仅测试用）、Candidates 钉选。设置保存路径有两条（统一 config 设置页 + 旧 `/api/settings/browser`），都写 config.toml 并热应用；旧接口的 kernel 传空字符串无法清回 auto（靠传 "auto"）。

安全策略附带结论（`security.go`）：scheme 白名单、凭据 URL 拒绝、私网/loopback/link-local 拦截+精确放行名单、DNS 解析复检、fake-IP 特例、动作后当前 URL 复检（重定向进私网会导回 about:blank）。边界：复检是**事后**的——私网 GET 已经发出、页面已加载，只是内容不回给模型；DNS rebinding 的 TOCTOU 注释里自认是纵深防御。cookie 从不读出（无 getCookies/document.cookie 路径），输入值不进 snapshot/日志（只记长度），动作日志 URL 去 query——这些是干净的。

## 11. 前端极简浏览器页

`BrowserPage.vue` 79 行：URL 输入（前端复刻了一份 URL 归一化逻辑，与后端 `NormalizeNavigationURL` 双维护）、打开、截图/网格截图、编号元素列表（仅点击）、本地动作日志。

- 无：停止/重启/刷新 snapshot/分页（只显示前 60 且不显示总数/truncated）、type/press/scroll/wait/source/mouse 入口、运行状态/内核/headless/profile_fallback 展示（status 数据已拉取但页面只用了 profile_dir/executable_path 两项）、后端动作日志（status 里有 log，页面用的是本地数组）、needs_approval 处理、截图点击定位。
- 状态刷新靠 App 层进页/SSE 拉 `/api/browser/status`，但**不拉 snapshot**：agent 在后台导航后进页面，元素列表是旧的或空的，URL 输入框不与 current_url 同步。
- 元素行只显示 role/tag+text/label/href，不显示 disabled/password/checked 状态（DTO 里部分有）；高风险元素与普通元素外观无区别，点了才在日志里看到失败。
- 设置页浏览器区相对完整：内核选择、实际检测名称+路径+复制、失败时搜索路径折叠列表、headless 分段开关、extra_args/allow_private_hosts 文本域、no_sandbox 危险标记。缺：检测不随未保存的选择实时预览（保存后才刷新）、「当前实际内核」文案与运行中内核可能不符、无 profile 占用/临时 profile 状态。

## 12. 问题清单（按严重度，含隐藏问题）

### P1 — 影响可用性/正确性/安全边界

1. **截图链三段断裂**，模型看不到图（§7 断点 1/2/3）；网格图 >3MiB 静默丢弃。
2. **无所有权/租约**：多调用方共页互踢，多步序列不原子，非 ref 类动作无新鲜度校验（§4）。
3. **needs_approval 无恢复路径**：MCP 与前端浏览器页都是死胡同（§4、§9、§11）。
4. **双窗竞态未堵**：target 单次查询无轮询、会话恢复无抑制、候选回退杀树不保证（§2.2/2.4/2.5）。
5. **启动无 URL 门控**：非 navigate 工具先开 blank 窗；navigate-first 只靠 prompt（§2.2）。
6. **profile 共用+crashpad**：不按内核分目录、无 crashpad flag、硬杀收尾喂恢复气泡（§2.2/2.3/2.4）。
7. **审批 TOCTOU + mouse fail-open**：分类基于旧 snapshot 文案、执行取活节点；坐标点击取不到元素就放行（§4）。
8. **私网拦截是事后复检**：重定向/点击进私网的请求已发出（§10）。
9. **全局锁持有期过长**：Status/Stop/设置 DTO 被长动作阻塞；等锁不响应取消，超时动作仍会执行（§5）。
10. **cfg 并发读写 race**：policyMu 改、mu 读（§5）；`cdp.onEvent` 赋值 race（§3）。

### P2 — 隐藏/一致性问题

11. `limits.max_browser_instances` 死配置；`SaveScreenshot`、`.lever-profile` 哨兵只写不用（§2.3、§7）。
12. Status/snapshot DTO 手写白名单丢字段：kernel 系列、profile_fallback、image_base64、checked/has_value（§2.3、§6、§7）。
13. snapshot 顶层 URL 未去 query，token 可进模型上下文；截图 meta URL/title 陈旧（§6）。
14. 参数静默强转/钳制：类型错不报错、wait 超时重置为 10s、type 截断、scroll 0→600（§6）。
15. 工具清单三处维护，测试只对名字（§1、§6）；环境检测忽略 kernel（§1）。
16. LEVER_BROWSER 与 executable/kernel 的优先级不对称（§2.1）；内核分类子串误判。
17. 端口分配 TOCTOU、候选共享 40s 总超时、stderr 截断丢诊断（§2.4）。
18. WS 无读超时/心跳、写阻塞不可取消；CDP 错误丢 numeric code；evaluate 异常信息贫乏（§3）。
19. snapshot 盲区：iframe/shadow DOM/canvas 不可见，200 上限按 DOM 顺序，分页默认 60 且动作后重置（§3、§6）。
20. 无 dialog/新标签/弹窗处理；click 坐标 (0,0) 哨兵误判、click 不查视口、不发 hover；press 的 Space key 值不规范、Enter 绕审批；type 不校验字段类型（§2.5、§6）。
21. 错误归一三入口三形态，HTTP 全 400、retryable/needs_approval 不透传，Snapshot/Screenshot 压成 browser_failed（§9）。
22. 前端：无停止/状态/分页/审批 UI，元素列表不刷新，截图 blob 泄漏+DPR 坐标错位，URL 归一化双维护（§11）。
23. 下载：allow 直下、超限事后隔离、检查时机不全、默认目录注释与实现不一致（§10）。
24. 临时 profile 降级对用户近乎无感（登录态丢失无显式提示），孤儿窗口无清理引导（§2.3）。

## 13. 可复用部分（browser2 应保留）

- **发现与内核选择**：注册表+已知目录+PATH 候选表、kernel 过滤、搜索路径诊断、设置页检测展示（修文案语义即可）。
- **profile 安全底线**：绝对路径、日常 profile 拒绝、启动后端口一致性校验、占用探活+临时 profile 降级思路（需补：按内核分目录、fallback 显式透传、哨兵真校验或删除）。
- **URL/私网策略**：归一化、scheme/凭据/私网/DNS/fake-IP、放行名单解析、动作后复检（需评估是否前移到请求拦截层）。
- **编号 snapshot 模型**：ref+snapshot_id 新鲜度、元素清洗（不回值/密码标记/href 去 query）、动作后自动 snapshot——小模型友好的核心资产；补 iframe/分页保持/顶层 URL 清洗。
- **高风险分类器**：中英文词表+password/OTP/支付字段判定（需执行前对活节点重跑、mouse 改 fail-closed）。
- **手写 CDP/WS 内核**：体积与依赖优势真实存在；补读超时、onEvent 构造期注入、错误 code 保留后可继续用，不必引 Playwright。
- **网格截图绘制**：纯标准库、DPR 感知、CSS 坐标标签。
- **MCP 代理边界**：工具挂 collaboration MCP、HTTP 代理回主进程、approved 强制剥离、agent token 允许名单——边界干净，缺的是 image block 与参数校验。
- **错误码体系与 error_collect**：browser_* 代码表、页面错误分类/去重/限流/trace 归因、动作日志脱敏（不记输入内容）。
- **设置统一**：config.toml 单一事实源、生效方式标注、热应用分工（立即/下次启动/重启）。

建议重构而非修补的部分：Manager 上帝对象（进程/target/session/snapshot/日志/设置全在一把锁后）应拆 Launcher/ProfileStore/CDPSession/Page/SnapshotStore/ToolExecutor 并引入 owner 租约；手写 map DTO 改类型化结构防丢字段；工具规格单源生成 MCP schema 与 workflow 枚举；截图结果独立类型（bytes+mime+meta）贯穿 ExecuteTool→DTO→MCP image block，text 通道剥离 base64。

## 14. 测试现状

浏览器相关测试约 39 个：URL 归一化/私网/fake-IP、启动参数隔离、日常 profile 拒绝、候选回退诊断、profile 占用与临时 profile 回退、snapshot/stale ref、高风险审批、截图单帧、source/mouse/grid、错误收集分类与限流、kernel 分类/检测、MCP 工具镜像与 approved 剥离、设置持久化。真 Chromium 集成测试存在（`TestRealChromiumExample`）。

盲区：截图到 MCP image block 的端到端（断点 1/2/3 无一被测）、多调用方并发/所有权、target 迟到出现的双窗竞态、会话恢复、Windows 单例转交/crashpad/taskkill（平台相关，CI 覆盖不到）、参数类型错误、DTO 字段完整性、race 检测下的 cfg/onEvent 并发、dialog/新标签、前端浏览器页交互。
