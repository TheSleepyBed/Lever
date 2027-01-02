# Lever Browser 2.0 三方案对比（调研，未实施）

日期：2026-12-31。性质：只读调研 + 联网查证，**未改任何代码**。本地事实来自本仓库源码；外部事实标注来源（见文末），第三方转述与官方文档已区分。体积/版本数字随发布变化，引用时注明出处日期。

三方案：
- **A. Go CDP**：A0 现有手写 CDP 继续演进 / A1 换 chromedp / A2 换 rod。
- **B. Go 控制面 + Node Playwright Worker**：Lever 自有 sidecar 进程，Go 做策略/审批/session 路由，Worker 只执行。
- **C. 外部 microsoft/playwright-mcp**：`@playwright/mcp` 作为外部 MCP server 接入（npx 拉起）。

背景约束（判据）：Go 单二进制 + Vue 嵌入、双击 exe 无启动脚本、包体积敏感；Windows 用户 PC、Edge/Chrome 已装；本地小模型（工具面/上下文/token 敏感）；单模型租约（模型调用串行）；fail-closed 安全（审批、私网拦截、密码字段门控已有）；需登录态与验证码人工介入。

---

## 0. 结论先行（推荐倾向）

1. **主线选 A0（手写 CDP 演进），不换引擎。** 理由：现有实现已不是玩具——`internal/tools/browser/` 非测试代码约 4,000 行（manager 1026 / snapshot 716 / source_mouse 479 / discover 457 / security 454 / error_collect 350 / ws 242 / cdp 182 等，本机 `wc -l`），且安全策略、审批、profile 占用检测/临时 profile 回退、内核发现、错误收集都已与 Lever 的 fail-closed 模型长在一起。Browser 2.0 真正缺的四件事——多 session、截图回模型、a11y snapshot、恢复——**没有一件需要换引擎**：多 session 用 CDP `Target.createBrowserContext`（incognito 式隔离 context）在同一浏览器进程内即可；截图是传输链问题（见 §1）；a11y 用 CDP `Accessibility.getFullAXTree`；恢复是 profile/孤儿治理问题，换 Playwright 同样存在（持久 profile 单例锁是 Chromium 本性，见 §4-C）。
2. **A2 rod 排除。** 最新 tag v0.116.2 停在 2024-07-12，之后只有零星/sponsor 提交；且 launcher 默认自动下载固定 revision 的 Chromium，与「用本机 Edge/Chrome、不下载」相悖（见 §2-A2）。
3. **A1 chromedp 只作备选，不现在换。** 它活跃（v0.25.0，2026-12-25），但 2026-10 刚经历 API 大改、要求 Go ≥1.25（Lever `go.mod` 现为 go 1.23），换它等于重写 cdp/ws/manager 三层且收益主要是「少维护协议绑定」——Lever 手写层只用了 CDP 的一小部分，维护面本就不大。若将来 CDP 协议变动频繁咬人，再评估只替换传输层。
4. **B 是能力上限最高、部署代价也最高的方案**，适合作为「Browser 3.0 / 可选增强包」立项，不适合作为 2.0 主线：Node 运行时塞进包里是 +70~140MB 量级（见 §3），直接击穿单二进制/体积约束；不塞则要求用户装 Node 20+，击穿双击即用。用 `channel: msedge/chrome` 可免下载 Chromium，这是 B/C 共同的关键事实。
5. **C 适合做「可选外部 MCP」快速验证，不适合做内置核心。** 官方明说「Playwright MCP is not a security boundary」；默认约 25 个工具、全开可达 72 个，对小模型是上下文灾难；含 `browser_evaluate` / `browser_run_code_unsafe` / 文件上传等必须在 Lever 侧过滤的工具——一旦认真做过滤+审批代理，你已经在做 B 的控制面了，只是执行层不受控、版本随 npx 漂移。

一句话：**2.0 = A0 补四块（多 session / 截图链 / a11y / 恢复），C 作可选外挂验证 a11y 体验，B 留作体积约束松动时的升级路径。**

---

## 1. 现状基线（本地源码事实）

- 工具面 11 个 `browser_*`（navigate/snapshot/click/type/press/scroll/wait/screenshot/source/mouse/screenshot_grid），经 collaboration MCP 暴露给主/子 agent，`approved` 参数在 MCP 层剥离、不可自批（`server/mcp/collaboration/browser.go`）。
- 单 Manager、单浏览器进程、单 target、单全局 snapshot：多 session 不存在，主/子 agent 与前端共用一页、互踢 snapshot（`docs/architecture/BROWSER_AND_SETTINGS_REQUIREMENTS.md` C4）。
- 持久 profile（登录态保留）+ 占用检测 + 临时 profile 回退且明示不静默（`manager.go` profileOccupied/ProfileFallback）；CDP 只绑 127.0.0.1；私网/危险 scheme/密码字段/高风险点击走 `security.go` + 审批。
- 截图：CDP 能抓帧，`snapshot.go` 已有 `ImageBase64` 且 grid 截图会填；但普通 screenshot 抓完丢弃、HTTP DTO 不输出、MCP 只回 text 无 image content block——**模型看不到图是传输链断裂，不是引擎问题**（需求文档 C4）。换 B/C 也要先验证 dsh 对 MCP image block 的透传，这一步三方案共同欠账。
- snapshot 是注入 JS 扫 DOM 的编号元素（1..200、snapshot_id 新鲜度校验、真实鼠标事件），不是 a11y tree；iframe/shadow DOM/复杂表单是已知弱项。
- 二进制约 17MB（本机 `lever-windows.exe`/`lever-linux` 实测 ls），这是体积判据的锚点。

---

## 2. 方案 A：Go CDP

### A0 现有手写演进（推荐主线）
- 多 session：一个浏览器进程内 `Target.createBrowserContext` 建多个 incognito 式 context（cookie/storage 隔离、不落盘），每 session 一个 target + 独立 snapshot 编号空间；持久 profile 作为「主 session」保留登录态，其余 session 用隔离 context。这正是 Playwright BrowserContext 的底层机制，CDP 原生支持，不需要 Playwright。
- a11y：`Accessibility.enable` + `getFullAXTree` 拿 role/name/state，与现有 DOM 编号合并或替代；AXNodeId 在 enable 后跨调用稳定（cdproto 文档语义）。工作量在「把 AX 树压成小模型吃得下的紧凑文本 + ref→坐标/节点映射」，这块 B/C 替你做了、A 要自己写——是 A0 的主要新增成本，估计是四块里最大的一块。
- 截图：补 DTO 输出 + MCP image content block + 验证 dsh 透传；与引擎无关。
- 恢复：profile 按内核分目录、孤儿检测附着/清理、target 复用轮询、抑制会话恢复——需求文档 C1–C3/C6 已列，与引擎无关。
- 代价：auto-wait、iframe/shadow DOM、dialog/download、文件上传等长尾要自己逐个补；CDP 协议演进自己跟（但实际用到的域很少：Page/Runtime/Input/Target/Accessibility/Network 子集）。

### A1 chromedp
- 维护：活跃。v0.15.1（2026-04）后 2026-10 起密集发版，v0.25.0 于 2026-12-25；cdproto 跟随新协议 [S7][S8]。
- 多 target/context：一等公民。子 context = 同浏览器新 tab；`WithNewBrowserContext`/`WithExistingBrowserContext` 建隔离 BrowserContext（类似 incognito、可多个）[S9]；ExecAllocator/RemoteAllocator 分离启动与连接。
- 截图/a11y：`CaptureScreenshot`/`FullScreenshot`/元素截图齐全；a11y 走 cdproto `accessibility.GetFullAXTree` 原始绑定，**没有**现成的紧凑 snapshot——A0 要写的压缩层，A1 一样要写。
- 成本/风险：① 要求 Go ≥1.25（v0.25.0 的 go directive），Lever 现 go 1.23，需先升工具链并全量回归；② 2026-10 的 generics/typed-command 大改使旧代码与网上资料大面积失效，API 稳定性待观察 [S8]；③ 换引擎要重接 discover/security/审批/错误收集，等于重写 manager 层，收益仅为协议绑定与 allocator 的成熟度。**结论：不值得为 2.0 换；若未来手写层被协议变动反复咬，再以「只换 cdp/ws 传输、保留 manager/security」方式评估。**

### A2 rod
- 维护：最新 tag v0.116.2（2024-07-12），2026 年无 release，提交以 sponsor/零星为主；多家 2026 年的对比文一致标注其停滞 [S10][S11]。
- 能力本身不差：`MustIncognito()` 隔离 context、PagePool/BrowserPool、auto-wait、iframe/shadow DOM 处理、线程安全 [S12]——但这些 A0 用 CDP 原语都能达到同等效果（pool 在单模型租约下价值低，见 §5 并发）。
- 致命项：launcher 默认自动下载固定 revision Chromium（snapshot r1321438，Google/NPM/Playwright 镜像竞速）[S13]；虽可 `launcher.LookPath()`/`Bin(path)` 指定本机浏览器 [S14]，但默认行为与 Lever「不下载、用本机 Edge/Chrome、fail-closed」相悖，且下载源/版本冻结在旧 revision。**结论：排除。**

---

## 3. 方案 B：Go 控制面 + Node Playwright Worker

形态：Go 仍是唯一对模型/用户暴露的控制面（工具面、审批、私网策略、session 路由、审计都在 Go）；Worker 是 Lever 自有 Node 程序，只收 Go 的结构化指令，用 Playwright 驱动浏览器。模型永远不直连 Worker。

能力收益（真实存在）：BrowserContext 隔离是 Playwright 的核心模型——incognito 式、便宜、单浏览器多 context 并存 [S15]；aria snapshot + role/label locator + auto-wait 成熟；iframe/shadow DOM/dialog/download/上传/网络拦截/ storageState 导入导出都是现成的；截图（viewport/full-page/element）现成。

部署是决定性问题，三条路都贵：
1. **Worker 打成 Node SEA 单文件**：SEA 把 Node 运行时嵌进二进制，实测体积 70–90MB 起、示例达 ~142MB [S16][S17]。Lever 现 17MB，包体积变 5–9 倍；且 SEA 只嵌单个 CJS bundle，playwright-core 的 driver 资产/注册表文件需额外处理（extract 到临时目录等），跨平台构建+签名（Windows/macOS）流水线新增。
2. **要求用户装 Node 20+**：击穿双击即用；小白用户第一步就卡死。
3. **随包带 node.exe + node_modules 目录**：不再是单二进制，杀毒误报/文件被删/路径问题全来。

Chromium 下载问题可避：Playwright 可用 `channel: 'chrome'|'msedge'` 驱动本机已装的品牌浏览器、不默认安装它们 [S18]；只有用自带 Chromium 时才需 `playwright install`，官方文档示例约 281MB（单 Chromium，macOS 例），近期实测 full+headless-shell 约 589MB、仅 shell 约 210MB [S19][S20]。**所以 B 的正确形态是 channel 模式零下载**，代价是 Playwright 版本与本机 Edge/Chrome 版本的兼容窗口（官方称支持 Stable/Beta channel [S18]，但企业策略可能影响启动 [S18]），且 Firefox/WebKit 能力在 channel 模式下用不上（Lever 也不需要）。

其他代价：双进程生命周期（Worker 崩溃重启、僵尸、端口/IPC 鉴权、Windows Job Object 绑定）、协议版本协商、两套日志/错误映射、发布流水线双倍。安全上 B 可以做到和 A 一样 fail-closed（Go 前置门控、Worker 不暴露 evaluate），但这是「自律」而非「天然」——Worker 能力面越大，Go 侧白名单越要严。

**结论：B 是「体积约束松动或 a11y/长尾能力成为瓶颈」时的正确升级，但不是 2.0 的。** 若立项，建议先做 SEA 打包 spike 实测体积与 playwright-core 资产处理，再拍板。

---

## 4. 方案 C：外部 microsoft/playwright-mcp

### 工具面与小模型适配
- 默认约 25 个工具，`--caps` 全开可达约 72 个（network/storage/devtools/testing/vision/pdf/config 等分组）[S1][S2]。每个工具的 schema 都进上下文——对本地小模型这是直接税；且工具命名/参数风格（ref=e5 等）与 Lever 现有编号体系不同，prompt 与小模型习惯要重训。
- 含高危工具：`browser_evaluate`、core 外的 `browser_run_code_unsafe`（执行任意 Playwright 脚本）、`browser_file_upload` 等 [S1]。Lever 若直通等于绕过审批/私网策略；若过滤代理，则自建控制面（=B 的一半工作量）但执行层版本不受控（`npx @playwright/mcp@latest` 漂移；钉版本则要自己跟升级）。

### Session / profile 隔离（重点查证）
- 三种 profile 模式：persistent（默认，`%LOCALAPPDATA%\ms-playwright-mcp\mcp-{channel}-{workspace-hash}`，登录态保留）、`--isolated`（内存 profile、关浏览器即丢、可 `--storage-state` 预载）、`--extension`（接管用户真实浏览器 tab 与登录态）[S3]。
- **多 session 的真实语义是「per MCP connection」**：HTTP 模式下 `--isolated` 时每个连接拿到自己的 browser context（单浏览器进程共享），各连接独立 idle 计时；`--shared-browser-context` 则所有连接共用一个 context（互相踩 tab）[S4][S5]。stdio 模式则是一连接一进程。persistent profile 同一时间只能被一个浏览器占用，并发客户端会冲突，官方建议额外客户端用 `--isolated` 或独立 `--user-data-dir` [S3][S5]。
- 对 Lever 的含义：主/子 agent 若共用一条 MCP 连接，仍是单「当前 tab」语义、互相踩——隔离必须靠 Lever 为每个 agent/session 维护独立 MCP 连接，session 路由逻辑照样要写在 Lever 侧；且 isolated 丢登录态、persistent 不能并发，二选一的张力与 A0 里「主 session 持久 + 其余隔离 context」相比更僵硬。`browser_tabs` 的 isolatedContext（0.0.84+）有第三方实测称并行下不可靠、当前 tab 归连接不归调用者 [S6]——单源实测，仅作风险提示。

### 截图 / a11y
- a11y 是其招牌：accessibility snapshot + ref 定位、增量 diff、`browser_find` 在 snapshot 内检索省上下文 [S1]——这正是 A0 要自研的那层，C 现成。
- 截图：`browser_take_screenshot` 返回 image content；`--image-responses allow|omit`（新版另有 only）控制是否回图 [S21]。但图最终进不进模型，仍取决于 dsh 对 MCP image block 的透传——与 A0 补链是同一道验证题，C 不免考。

### 部署 / 安全
- 前置：Node.js 20+ [S22]；标准接入是 `npx @playwright/mcp@latest`（首次联网拉包）。`--browser chrome|msedge` 用本机浏览器可免 Chromium 下载，`--executable-path` 可指定路径 [S21]；缺浏览器时需另行 install（chrome-for-testing 等）[S23]。
- 安全：官方明示 not a security boundary；`--allowed-origins/--blocked-origins` 不防重定向、可被刻意绕过；secrets 脱敏是便利非边界；文件访问默认限 workspace roots，`--allow-unrestricted-file-access` 放开 [S1][S21]。HTTP 模式默认绑 localhost、`--allowed-hosts` 防 DNS rebinding，但无鉴权概念——Lever 代理时必须自己补。
- human handoff：默认 headed 真窗口 [S21]，登录/验证码人工介入体验好；extension 模式直接用用户真实 profile，方便但与 Lever「永不碰日常 profile」的安全叙事冲突，应禁用。

**结论：C 的正确定位是「设置页可选外部 MCP（用户自备 Node、明示风险、工具白名单过滤）」，用来快速验证 a11y snapshot 对小模型的实际收益；验证结论反哺 A0 自研 snapshot 压缩层。不要把核心浏览器押在外部 npx 进程上。**

---

## 5. 12 维对比表

评分：● 强 / ◐ 中 / ○ 弱。A 指 A0（A1/A2 差异见 §2）。

| # | 维度 | A. Go CDP（手写演进） | B. Go+Node Playwright Worker | C. 外部 playwright-mcp |
|---|---|---|---|---|
| 1 | 实施成本 | ◐ 补四块增量开发，a11y 压缩层最大；无新运行时 | ○ 新进程+IPC+打包流水线+双份测试 | ● 接入最快；但认真做过滤/代理后成本逼近 B 的控制面 |
| 2 | 维护 | ◐ 协议子集自维护；无上游漂移 | ◐ Playwright 上游活跃，但双栈+版本兼容窗口自担 | ◐ 微软活跃发版；npx 漂移或钉版本跟升级二选一 |
| 3 | 多 Session | ● createBrowserContext 多隔离 context + 持久主 session，路由自有 | ● BrowserContext 原生、storageState 可移植 | ◐ per-connection 隔离，需 Lever 维护多连接；persistent 不可并发 |
| 4 | profile 隔离 | ● 持久/临时/按内核分目录全自控，已有占用回退 | ● launchPersistentContext + 隔离 context 双模式 | ◐ persistent/isolated 二选一；extension 碰真实 profile 须禁用 |
| 5 | 并发 | ◐ 单进程多 target 可并行抓取；但单模型租约下模型侧本就串行，收益在「后台页/人机并行」 | ● context 并行成熟 | ◐ 连接级并行；共用连接则踩 tab |
| 6 | 截图 | ◐ 抓帧已有，补 DTO+MCP image block+dsh 透传验证 | ● 现成（仍需 dsh 透传验证） | ● image block 现成（仍需 dsh 透传验证） |
| 7 | a11y | ○→◐ getFullAXTree 原始树有，紧凑 snapshot 自研 | ● aria snapshot+locator+auto-wait 成熟 | ● 招牌能力，含增量 diff/browser_find |
| 8 | 恢复 | ◐ 孤儿/profile 锁自研治理（已部分有）；单进程少一层崩溃面 | ◐ Worker 可重启，但多一层进程/僵尸治理；profile 锁同 A | ○ idle 超时关浏览器、profile 冲突报错，恢复语义不受控 |
| 9 | human handoff | ● headed 真窗口+持久登录态（现状） | ● headed 可做，同 A | ● 默认 headed；extension 最顺但安全冲突 |
| 10 | 部署 | ● 单二进制 17MB 量级、用本机 Edge/Chrome、零下载 | ○ SEA +70~140MB 或要求 Node；channel 模式免 Chromium 下载 | ○ 要求 Node 20+、npx 联网拉包；channel 免浏览器下载 |
| 11 | 安全 | ● 策略/审批/私网/密码门控已内建，fail-closed 天然 | ◐ 可做到同级，但靠 Go 白名单自律、能力面大 | ○ 官方明示非安全边界；evaluate/run_code 须过滤；HTTP 无鉴权 |
| 12 | 扩展 | ◐ 长尾（iframe/shadow/download/dialog）逐个补 CDP | ● Playwright 生态全量（网络拦截/trace/video/pdf） | ● caps 分组现成，但每开一组涨小模型上下文税 |

关于并发的一句校准：单模型租约意味着「多 agent 同时驱动浏览器」不是近-term 需求；多 session 的真实价值是 ① 主 agent 页面不被子 agent/前端踩、② 登录态 session 与匿名抓取 session 分离、③ 人工介入页与 agent 页并存。三方案都能满足，A 的成本最低。

---

## 6. 推荐路线（分期，每期可独立验收）

1. **2.0-a 截图链打通**（最小、最先）：普通 screenshot 回图、DTO 输出、MCP image content block、真 dsh 透传验证。验收：一句「打开某站截图」模型能描述图内容。
2. **2.0-b 多 session**：Manager 改 session 表（id→{browserContextId,targetId,snapshot,owner}）；主 session 持久 profile，其余隔离 context；工具加可选 session 参数（MCP 层注入剥离，同现有 approved 模式）；前端/agent 各自 session 不互踢。
3. **2.0-c a11y snapshot**：Accessibility 域接入，AX 树压缩为紧凑编号文本，与 DOM snapshot A/B（同站对比小模型任务成功率/token）。先用 C 作对照组快速测收益上限，再决定自研深度。
4. **2.0-d 恢复治理**：profile 按内核分目录、孤儿附着/清理、target 轮询、抑制会话恢复（需求文档 C1–C3/C6）。
5. **可选：C 作为设置页外部 MCP**（默认关、白名单过滤 evaluate/run_code/upload、禁 extension、明示 Node 前置与安全边界），与内置浏览器并存而非替代。
6. **B 立项门槛**（满足任一再议）：a11y 自研被实测证明不够用；iframe/shadow/download 长尾成为高频阻塞；体积约束明确松动（如接受可选增强包）。立项第一步是 SEA+playwright-core 打包 spike 实测，不先写业务。

风险提示：① dsh image 透传若不通，三方案截图都白搭，应最先验证；② Windows 真机（Job Object、profile 锁、Edge 策略）仍是所有方案共同的未验面，A 的现有回退逻辑是已付学费，换引擎等于重付；③ chromedp/rod/playwright 的版本数字为 2026-12 查证时点，引用前复核。

---

## 7. 来源

官方文档优先，第三方仅用于维护状态/体积实测并已标注。

- [S1] Playwright 官方 MCP 入门：a11y snapshot、工具/caps、安全声明。https://playwright.dev/docs/getting-started-mcp
- [S2] 第三方梳理（2026-12-18，称 0.0.88）：默认 25 工具、全开约 72。https://theaiengineering.com/articles/playwright-mcp
- [S3] Playwright 官方 MCP Profile & State：persistent/isolated/extension、profile 单占用。https://playwright.dev/mcp/configuration/user-profile
- [S4] Playwright 官方 MCP Configuration：--shared-browser-context、--isolated、--image-responses、--allowed/blocked-origins、headed 默认。https://playwright.dev/mcp/configuration/options
- [S5] 官方文档源码（getting-started-mcp.mdx）：isolated 每连接独立 context+独立 idle 计时、persistent 并发冲突建议。https://github.com/microsoft/playwright.dev/blob/HEAD/nodejs/docs/getting-started-mcp.mdx
- [S6] 第三方实测（0.0.84）：isolatedContext 并行不可靠、隔离是 per-connection。https://www.halmurattahir.com/blog/ai-testing/playwright-mcp-parallel-agents
- [S7] 第三方仓库雷达（2026-12-26 查证）：chromedp v0.25.0（2026-12-25）。https://grasppy.com/radar/repo/chromedp/chromedp/
- [S8] 第三方对比/历史（2026-11）：chromedp 2026-10 API 大改、Go ≥1.25、Edge 回退。https://magpiescraper.com/compare/chromedp-vs-go-rod/ ；https://hproxy.com/blog/history-of-chromedp
- [S9] chromedp PR #1269：WithNewBrowserContext/WithExistingBrowserContext 语义。https://github.com/chromedp/chromedp/pull/1269
- [S10] 第三方仓库雷达（2026-12-22 查证）：rod v0.116.2（2024-07-12）后无 release。https://grasppy.com/radar/repo/go-rod/rod/
- [S11] 同 [S8] 对比文：rod 2026 年 0 release、提交以 sponsor 为主。
- [S12] rod 官方文档（browsers-pages）：多浏览器/incognito/多 page/PagePool。https://raw.githubusercontent.com/kvii/go-rod.github.io/master/browsers-pages.md
- [S13] 第三方调研（2026-09-05）：rod launcher 自动下载 Chromium snapshot r1321438、多镜像。https://github.com/headlesslab/wand/blob/HEAD/docs/research/browser-acquisition.md
- [S14] rod 官方 custom-launch 文档：LookPath/Bin 指定本机浏览器、默认自动下载。https://raw.githubusercontent.com/kvii/go-rod.github.io/master/custom-launch.md
- [S15] Playwright 官方 Isolation：BrowserContext=incognito 式隔离、单浏览器多 context。https://playwright.dev/docs/browser-contexts
- [S16] Node 官方 SEA 文档 + 第三方实测：SEA 二进制约 142MB 示例。https://nodejs.org/docs/v27.0.0-alpha.0.3.0/api/single-executable-applications.html ；https://codewithnodejs.com/ship-a-node-js-app-as-a-single-executable/
- [S17] 第三方 SEA 实测：70–110MB 量级。https://www.markuspg.com/blog/node-22-sea-standalone-binary-cli
- [S18] Playwright 官方 Browsers：channel chrome/msedge 用本机品牌浏览器、不默认安装、企业策略提示。https://playwright.dev/python/docs/next/browsers
- [S19] 第三方对比引官方文档例：Chromium 约 281MB（macOS 例）。https://yrkan.com/blog/puppeteer-vs-playwright-comparison/
- [S20] 第三方近期实测：Chromium full+shell 约 589MB、仅 shell 约 210MB。https://www.toolsqa.com/playwright/install-playwright
- [S21] 同 [S4]（选项表：--browser/--executable-path/--image-responses/--allow-unrestricted-file-access 等）。
- [S22] 同 [S1]（前置 Node.js 20+）。
- [S23] 第三方 Docker 实测（2026-12-25，0.0.88）：install-browser chrome-for-testing、profile 冲突报错形态。https://pc.place/guides/playwright-mcp-docker

本地来源：`internal/tools/browser/*.go`、`server/mcp/collaboration/browser.go`、`go.mod`（go 1.23）、`docs/architecture/BROWSER_AND_SETTINGS_REQUIREMENTS.md`、本机二进制体积 ls。
