# Lever Browser 2.0 选型定稿（Phase 1 最小原型验证）

日期：2026-12-31。性质：Phase 1 原型验证 + 选型结论。**未改任何生产代码**；原型为独立 Go 程序（纯 stdlib，不 import Lever 生产包），位于 `/tmp/browser2-proto/`（`main.go` / `results.txt` / `shotA.png` / `shotB.png`，临时目录，不随包交付；复现方式见 §2.1）。前置文档：`browser2-audit.md`（现状审计）、`browser2-options.md`（三方案调研）。

## 0. 结论先行

1. **选 A0：现有手写 CDP 继续演进，不换引擎、不引 Node。** Phase 1 原型在真实 Chrome 上把 A0 路线最关键的未知数全部验掉：同一浏览器进程内 `Target.createBrowserContext` 双隔离 Session、独立导航、DOM/cookie/localStorage/HTTP cookie jar 互不串扰、关一保一、单 tab 崩溃不拖垮其他 Session、进程被杀后 CDP 快速失败、截图真 PNG、a11y 树可取。**多 Session 不需要 Playwright**——这是本次原型对选型最重要的一条证据。
2. **B（Go + Node Playwright Worker）不作 2.0 主线**，保留为「体积约束松动 / a11y 长尾成瓶颈」时的升级路径；Runtime Adapter 接口（§5）为它留插槽，但不为它预付实现成本。
3. **C（外部 playwright-mcp）只作可选外挂**（默认关、工具白名单、禁 extension 模式），用途是快速对照 a11y snapshot 对小模型的收益上限，反哺 A0 自研压缩层；不作内置核心。
4. **截图链修复可行、且与引擎无关**：MCP image content block 结构已原型验证（§3）；真正的未知数只剩 **dsh 对 MCP image block 的透传**（未验，三方案共同欠账），列为 Phase 2 第一件事、P0 风险。
5. 原型同时暴露三个必须写进 Phase 2+ 设计的真实行为：① `Page.crash` 本身不回响应、崩溃后该 Session 的调用**挂到超时**才报错，必须靠 `Inspector.targetCrashed` 事件做本地快速失效；② 关掉 target 后旧 sessionId 调用回 CDP 错误码 `-32001 Session with given id not found`（现生产代码丢弃 numeric code，见审计 §3）；③ `Target.getTargets` 含 service_worker 等非 page target（`--disable-extensions` 下仍有），多 Session 下必须按 `type=page` + `browserContextId` 双重过滤认领，不能再「取第一个 page」。

## 1. 原型环境与方法

| 项 | 实际值 |
|---|---|
| 浏览器 | Chrome for Testing 159.0.8154.59（`~/.cache/puppeteer/chrome/linux-159.0.8154.59/chrome-linux64/chrome`，显式路径，`--no-sandbox --disable-gpu --disable-dev-shm-usage`） |
| Go | `~/workspace/tools/go/bin/go` 1.23.4（与 `go.mod` 的 go 1.23 一致） |
| 页面 | 本地 `httptest` 服务（`/a` `/b` `/c` 标记页 + `/setcookie`），外网导航不可靠故不用；页面含标题/h1 标记、label+input、aria-label 按钮、链接、列表、cookie 回显 |
| CDP 客户端 | 原型内自写最小 WS+CDP（flatten 模式，请求带 `sessionId`，与生产 `cdpClient.call(ctx, sessionID, method, params)` 同线缆形态；生产代码本就支持 sessionId，`internal/tools/browser/cdp.go:94-116`） |
| 显示 | VM 无 `DISPLAY`；headed 分两段验：无 DISPLAY 直启（预期失败）+ Xvfb 虚拟显示 headed（见 #9） |
| 运行 | 单次全流程运行，`go vet` 通过，退出码 0，failures=0；无残留 Chrome/Xvfb 进程 |

**证据边界（诚实标注）**：Linux + Chrome for Testing ≠ Windows + Edge/Chrome 真机；本地页 ≠ 真实站点（无 iframe/shadow DOM/验证码/复杂表单）；单次运行非长稳/并发压测；headed 只验到 Xvfb 虚拟显示，Windows 真窗口、单例接管、Job Object、crashpad 均**未验**。这些不推翻选型结论（选型问题是「CDP 原语够不够」，已答），但 Phase 8 真机验收不可省。

## 2. 10 项原型验证实际结果

| # | 项 | 结果 | 实际证据 |
|---|---|---|---|
| 1 | 启动 | ✅ PASS | 显式路径 + `--no-sandbox` + `--headless=new`，随机回环端口轮询 `/json/version`，启动至 CDP 可用约 610ms；`Browser.getVersion` 回 protocolVersion 1.3 / Chrome/159.0.8154.59 |
| 2 | 双独立 Session（隔离 context） | ✅ PASS | `Target.createBrowserContext` 建两个 context（id 不同），各建 target 并 `Target.attachToTarget{flatten:true}` 得不同 sessionId；A 设 `document.cookie=who=ALPHA` + localStorage 后，B 读到空；B 设 BRAVO 后 A 仍 ALPHA；A 经 `/setcookie` 拿到的 HTTP cookie `sess=ALPHA` 在 B 的请求中不出现（服务端回显验证，cookie jar 真隔离）；默认 context（持久 profile 的 jar）读 cookie 为空，隔离 context 不泄漏进持久 profile |
| 3 | 独立导航 | ✅ PASS | A→`/a`、B→`/b`，各自 `Page.navigate` + 轮询 readyState/title 到达目标页，互不影响 |
| 4 | DOM 读取不串扰 | ✅ PASS | A 读 `Page A\|ALPHA-MARKER`，B 读 `Page B\|BRAVO-MARKER`，与各自页面一致 |
| 5 | 截图真 PNG 字节 | ✅ PASS | 两 Session 各 `Page.captureScreenshot{format:png}`：A=19276B、B=20298B，均 1280×657，PNG magic 正确，SHA256 不同（`0d6aebdcec2ed1b5…` / `d29b7321bf2e6084…`）；`file` 判定 PNG image data；人工看图确认 A 图为 ALPHA 页且 cookie 回显正确。注：`--window-size=1280,800` 下视口实得 1280×657，截图尺寸以实际视口为准，Phase 2 需显式定视口（`Emulation.setDeviceMetricsOverride` 或接受实际值并回 meta） |
| 6 | 关一保一 | ✅ PASS | `Target.closeTarget(A)` + `Target.disposeBrowserContext(A)` 后，B 仍可导航（B→`/a` 成功）、读 DOM、截图（18599B PNG 正常）；A 旧 sessionId 再调用立即回 `-32001 Session with given id not found`（快速失败，不挂起） |
| 7 | 崩溃处理 | ✅ PASS（带重要发现） | **单 tab**：第三 Session C `Page.crash`——该调用本身**不回响应**（5s 超时），但收到 `Inspector.targetCrashed` 事件（带 C 的 sessionId）；崩溃后对 C 的 `Runtime.evaluate` **挂满 4s 超时**才报错（无快速错误）；B 全程正常（标题仍 Page B）；事后 `closeTarget`+`disposeBrowserContext` 清理 C 成功。**整进程**：进程组 SIGKILL 后 23ms 内检测到退出，CDP 连接标记 closed，下一调用立即报错（0ms，不挂起）；profile 目录在强杀后保留（重启会话恢复治理是 Phase 5 的事） |
| 8 | headless | ✅ PASS | UA 含 `HeadlessChrome/159.0.0.0`，`visibilityState=visible`，视口 1280×657，无 DISPLAY 可跑全流程 |
| 9 | headed 可行性 | ⚠️ 部分验 | 无 DISPLAY 直启 headed：Chrome 快速退出（exit 1，stderr 明示 `Missing X server or $DISPLAY`）——失败形态干净、可诊断，不挂起。Xvfb（:99, 1280×800）下 headed 启动+建隔离 Session+导航+截图全通，UA 为普通 `Chrome/159.0.0.0`（无 Headless 字样），截图 18431B PNG 正常。**未验**：Windows 真窗口、窗口前台/最小化、用户手动操作与 agent 并存、Edge 策略。代码路径说明：生产 `buildLaunchArgs`（`discover.go:398-426`）headed/headless 仅差 `--headless=new --disable-gpu` 两个 flag，同一启动/attach 路径；原型证明该路径在有显示时成立，Windows 差异集中在窗口管理与单例/profile 锁（审计 §2），属 Phase 5/8，不影响选型 |
| 10 | a11y `Accessibility.getFullAXTree` | ✅ PASS | 两 Session 均 `Accessibility.enable` + `getFullAXTree` 成功：各 32 nodes（ignored 5、named 21），原始 JSON 约 12.9KB，耗时 5–14ms；role/name 质量可用（`RootWebArea "Page A"`、`heading "ALPHA-MARKER"`、`textbox "Search box"`、`button "Submit search"`、`link "link to A"`）；粗压缩（丢 ignored/none/generic/InlineTextBox，只留 role+name 一行一条）约 365B，压缩比约 35×。**体积警告**：原始树约 400B/node，小页 32 nodes 已 12.9KB；真实页数千 nodes 时原始 JSON 可达 MB 级，**绝不能原样进模型上下文**，压缩/过滤/分页是 Phase 4 的核心工作（可评估 `getPartialAXTree`/`queryAXTree` 按需取子树） |

### 2.1 复现

```bash
cd /tmp/browser2-proto && ~/workspace/tools/go/bin/go run .   # 输出逐项 PASS/FAIL，results.txt 为本次记录
```

原型与生产代码的关系：原型证明的是 **CDP 原语层**（createBrowserContext / flatten session / captureScreenshot / getFullAXTree / crash 事件）在目标 Chrome 上行为如预期；生产 `cdpClient.call` 已支持 sessionId、生产 ws 客户端已能承载截图级消息（32MiB 上限），故 A0 演进不需要换传输层，只需在 Manager 之上建 Session 表与所有权（审计 §13 的拆分建议）。

## 3. 截图链修复可行性

现状三处断裂（审计 §7）：① `browser_screenshot` 在工具层丢弃 PNG 只回 snapshot（`snapshot.go:603-608`）；② HTTP `snapshotDTO` 不输出 `image_base64`（`internal/app/browser/browser.go:78-98`）；③ MCP collaboration 只包 text + structuredContent，无 image block（`collaboration.go:279-297`）。

原型验证：

- **MCP image content block 结构**：`{"content":[{"type":"text","text":"…"},{"type":"image","data":"<base64>","mimeType":"image/png"}],"isError":false}` 构造→序列化→解析→base64 解码回 PNG 全通；19276B PNG 的 block JSON 为 25829B，base64 膨胀 1.34×。结构本身无障碍。
- **体积链路注意**：MCP 层 BrowserClient 现读上限 8MiB（审计 §7），普通截图上限 10MiB PNG 的 base64 约 13.3MiB，透传前必须先定截图体积策略（缩放/JPEG/质量/上限下调），否则修好 DTO 也会在 MCP 层被截成坏 JSON。原型小页 PNG 约 19KB 无此问题，真实页必须实测。
- **dsh 透传：未知，未验。** 本地代码侧的已知事实：dsh patch 已声明模型 `input: [text, image]`（`internal/agent/daemon/dsh.go:61-64`，注释称使 dsh/ACP 能把帧图传给模型），说明「模型输入侧」预留了 image 通道；但 **MCP tool result 的 image content block 是否被 dsh-mcp-client 转成模型 image 输入，本仓库无代码证据、原型也未验**（原型不经 dsh）。这是 Phase 2 的第一验证项：真 dsh + 真模型跑一句「打开本地页截图并描述」，通了再铺其余截图工作；不通则需评估 dsh 版本/配置或退路（截图落文件 + 路径引用等），且该风险三方案（A0/B/C）共同承担，换引擎不免考。

修复形态（Phase 2 实施要点）：截图结果独立类型（bytes+mime+meta）贯穿 ExecuteTool→DTO→MCP；text 通道剥离 base64 只留 meta；普通 screenshot 与 grid 统一回图；>上限时显式标志位告知模型「图被丢弃及原因」，禁止静默丢弃（审计 P1-1）。

## 4. 12 维对比表（定稿）

评分：● 强 / ◐ 中 / ○ 弱。A 指 A0（A1 chromedp / A2 rod 差异见 `browser2-options.md` §2：A2 排除、A1 备选，本次原型未改变该判断）。带 ★ 的行是 Phase 1 原型新增/强化的证据。

| # | 维度 | A. Go CDP（手写演进 A0） | B. Go+Node Playwright Worker | C. 外部 playwright-mcp |
|---|---|---|---|---|
| 1 | 实施成本 | ◐ 补四块增量（截图链/多 Session/a11y/恢复），无新运行时；原型证明四块的原语层全部现成 ★ | ○ 新进程+IPC+打包流水线+双份测试 | ● 接入最快；认真做过滤/代理后成本逼近 B 的控制面 |
| 2 | 维护 | ◐ 协议子集自维护（Page/Runtime/Input/Target/Accessibility/Network 子集）；无上游漂移 | ◐ Playwright 上游活跃，双栈+版本兼容窗口自担 | ◐ 微软活跃发版；npx 漂移或钉版本跟升级二选一 |
| 3 | 多 Session | ● `createBrowserContext` 多隔离 context + 持久主 Session，路由自有；原型实测 cookie/storage/HTTP jar 全隔离、关一保一 ★ | ● BrowserContext 原生、storageState 可移植 | ◐ per-connection 隔离，需 Lever 维护多连接；persistent 不可并发 |
| 4 | profile 隔离 | ● 持久/临时/按内核分目录全自控，已有占用回退；原型实测隔离 context 不污染持久 jar ★ | ● launchPersistentContext + 隔离 context 双模式 | ◐ persistent/isolated 二选一；extension 碰真实 profile 须禁用 |
| 5 | 并发 | ◐ 单进程多 target 可并行；单模型租约下模型侧串行，收益在「页面不互踩/登录态与匿名分离/人机并存」；原型双 Session 交错操作无串扰 ★ | ● context 并行成熟 | ◐ 连接级并行；共用连接则踩 tab |
| 6 | 截图 | ◐ 抓帧已实测真 PNG ★，补 DTO+MCP image block（结构已验 ★）+dsh 透传验证（未验） | ● 现成（仍需 dsh 透传验证） | ● image block 现成（仍需 dsh 透传验证） |
| 7 | a11y | ○→◐ `getFullAXTree` 原始树已实测可用、role/name 质量好 ★，但约 400B/node，紧凑 snapshot 自研（主要新增成本） | ● aria snapshot+locator+auto-wait 成熟 | ● 招牌能力，含增量 diff/browser_find |
| 8 | 恢复 | ◐ 孤儿/profile 锁自研治理（已部分有）；原型实测：进程被杀 CDP 快速失败、单 tab 崩溃有事件可快速失效、但崩溃 Session 调用挂超时须本地拦截 ★ | ◐ Worker 可重启，多一层进程/僵尸治理；profile 锁同 A | ○ idle 超时关浏览器、profile 冲突报错，恢复语义不受控 |
| 9 | human handoff | ● headed 真窗口+持久登录态（现状）；原型验到 Xvfb headed 全通、无显示失败干净 ★，Windows 真窗口未验 | ● headed 可做，同 A | ● 默认 headed；extension 最顺但安全冲突 |
| 10 | 部署 | ● 单二进制 17MB 量级、用本机 Edge/Chrome、零下载 | ○ SEA +70~140MB 或要求 Node；channel 模式免 Chromium 下载 | ○ 要求 Node 20+、npx 联网拉包；channel 免浏览器下载 |
| 11 | 安全 | ● 策略/审批/私网/密码门控已内建，fail-closed 天然 | ◐ 可做到同级，靠 Go 白名单自律、能力面大 | ○ 官方明示非安全边界；evaluate/run_code 须过滤；HTTP 无鉴权 |
| 12 | 扩展 | ◐ 长尾（iframe/shadow/download/dialog）逐个补 CDP | ● Playwright 生态全量（网络拦截/trace/video/pdf） | ● caps 分组现成，但每开一组涨小模型上下文税 |

## 5. 选型结论与取舍证据

**选 A0。** 证据链：

1. **决定性未知数已消除**：选 B/C 的主要理由本是「多 Session / a11y / 截图现成」。原型证明多 Session 与 a11y 的 CDP 原语在现有手写客户端形态下直接可用（§2 #2/#10），截图只差传输链（§3）。剩下 B/C 真正领先的只有 a11y 紧凑 snapshot 的成品质量与长尾（iframe/shadow/dialog/download/auto-wait）——这些是增量开发量问题，不是架构可行性问题，不值得为此支付 B 的 +70~140MB / Node 前置或 C 的安全边界与上下文税。
2. **已有资产不可弃**：约 4000 行浏览器代码中，安全策略、审批分类、profile 占用检测/回退、内核发现、错误收集已与 Lever 的 fail-closed 模型长在一起（审计 §13 可复用清单）；换引擎等于在 Windows 真机问题（单例/profile 锁/crashpad）上重付学费。
3. **约束匹配**：单二进制、双击即用、零下载、小模型工具面（现有 11 工具 vs C 默认约 25）——A0 全满足，B/C 各击穿至少一条硬约束。
4. **崩溃语义可控**：原型实测的崩溃行为（事件可达、清理可做、整进程死亡快速失败）说明 A0 的恢复治理有抓手；唯一坑（崩溃 Session 调用挂超时）有明确对策（事件驱动本地失效 + 短超时），已写入接口草案与 Phase 3/5 验收。

**B 的再议门槛**（满足任一再立项，先做 SEA+playwright-core 打包 spike 实测，不先写业务）：a11y 自研压缩被实测证明不够用（Phase 4 A/B 数据）；iframe/shadow/download 长尾成为高频阻塞；体积约束明确松动（如接受可选增强包）。

**C 的定位**：设置页可选外部 MCP（默认关、白名单过滤 evaluate/run_code/upload、禁 extension、明示 Node 前置与「非安全边界」），作 a11y 收益对照组与高级用户逃生口，与内置浏览器并存而非替代。是否做、何时做，由 Phase 4 的 A/B 需要决定，不阻塞 2.0 主线。

**A1/A2**：维持 options 结论——rod 排除（停滞+默认下载 Chromium）；chromedp 备选（Go ≥1.25 工具链 + API 大改观察期），仅当手写层被 CDP 协议变动反复咬时，以「只换 cdp/ws 传输、保留 manager/security」方式评估。

## 6. Runtime Adapter 接口草案

目的：把「浏览器运行时」收敛到一个内部接口后，Manager 的上帝对象按审计 §13 拆分；将来 B（Worker）或 C（外部 MCP）若立项，实现同一接口即可插槽，工具层/审批/策略不动。**克制原则**：接口只覆盖现有 11 工具 + 多 Session + 截图回图所需，不预造 Playwright 全量 API；当前只有一个实现（A0 CDP），不做多实现注册表/插件机制。

```go
package browser // internal/tools/browser 内，示意草案，非生产代码

// SessionKind 区分登录态语义：主 Session 用持久 profile（默认 context），
// 其余用隔离 context（createBrowserContext，不落盘、关即丢）。
type SessionKind int
const (
    SessionPersistent SessionKind = iota // 默认 context，cookie/登录态跨重启
    SessionIsolated                      // 隔离 context，匿名/临时
)

type SessionSpec struct {
    ID    string      // Lever 侧 session id（工具层可见，与 CDP sessionId 解耦）
    Kind  SessionKind
    Owner string      // owner 租约：chat/task/workflow/frontend 标识，多步序列原子性靠它
}

type SessionInfo struct {
    ID, Owner   string
    Kind        SessionKind
    URL, Title  string
    State       string // ready | crashed | closed | recovering
}

// ScreenshotResult 独立类型贯穿 ExecuteTool→DTO→MCP，text 通道只带 Meta。
type ScreenshotResult struct {
    PNG       []byte
    MIME      string // image/png
    Width     int    // 实际像素（原型实测视口可能≠请求窗口尺寸，必须回实际值）
    Height    int
    URL       string // 抓帧时刻的 URL（清洗后），禁止用陈旧 snapshot meta
    Title     string
    Truncated bool   // 超体积上限被丢弃/降级时显式置位，禁止静默丢图
}

// Runtime 是浏览器运行时的唯一入口。所有方法必须：
//  - 尊重 ctx 取消（等锁也要响应取消，修审计 §5）；
//  - Session 已崩溃/已关闭时本地快速失败（靠 targetCrashed/targetDestroyed
//    事件维护状态，禁止把调用发给死 Session 挂满超时——原型 §2 #7 实测）；
//  - 错误带结构化 code + retryable/needs_approval，且保留 CDP numeric code
//    （如 -32001 session not found）供上层区分瞬时/真错误。
type Runtime interface {
    // 生命周期
    Start(ctx context.Context) error          // 发现内核→启动→CDP attach（现有 launcher 逻辑）
    Stop(ctx context.Context) error           // Browser.close 优先，超时杀树；关全部 Session
    Status() RuntimeStatus                    // 不得被长动作阻塞（独立锁/原子快照，修审计 §5）

    // Session 管理（Phase 3）
    OpenSession(ctx context.Context, spec SessionSpec) (SessionInfo, error)
    CloseSession(ctx context.Context, sessionID string) error // closeTarget+disposeContext，关一保一
    ListSessions() []SessionInfo

    // 页面动作（sessionID 必填；工具层默认注入调用方 owner 的 Session，
    // 模型不可自选他人 Session，同现有 approved 剥离模式）
    Navigate(ctx context.Context, sessionID, url string) (*Snapshot, error)
    Snapshot(ctx context.Context, sessionID string, offset, limit int) (*Snapshot, error)
    Act(ctx context.Context, sessionID string, a Action) (*Snapshot, error) // click/type/press/scroll/wait/mouse/source
    Screenshot(ctx context.Context, sessionID string, grid bool) (*ScreenshotResult, error)

    // 事件（崩溃/新标签/dialog/下载/页面错误），带 sessionID 归属，
    // 修审计 §3「事件不带 sessionId 过滤」；回调不得阻塞 CDP readLoop。
    OnEvent(func(Event))
}

type Event struct {
    SessionID string
    Kind      string // target_crashed | target_created | target_destroyed | dialog | download | page_error
    Detail    string // 已脱敏（URL 去 query、不带输入内容/cookie）
}
```

与现有代码的映射：`Runtime` 的 A0 实现 = 现 Manager 拆出的 Launcher（discover+profile）+ CDPClient（现有 cdp/ws，补 onEvent 构造期注入、读超时、numeric code 保留）+ SessionTable（id→{browserContextId,targetId,cdpSessionId,snapshot,owner,state}）+ SnapshotStore + ToolExecutor。`app/browser` 的 DTO 改类型化结构（防手写 map 丢字段）；工具规格单源生成 MCP schema 与 workflow 枚举。B 实现若立项，`Runtime` 方法改为 IPC 到 Worker，接口不变；C 不实现此接口（它是外部 MCP，与内置并存）。

## 7. Phase 2–8 实施计划（每阶段验收）

顺序原则：先打通「模型看得见、Session 不互踩」（用户可感知），再 a11y 与恢复治理，最后前端与真机发布。每阶段独立可验收、可回滚；不跨阶段堆半成品。

### Phase 2 — 截图链打通（最小、最先）
- 内容：`ScreenshotResult` 独立类型贯穿 ExecuteTool→DTO→MCP image block；普通 screenshot 回图（修断点 1）；DTO 类型化并输出图（修断点 2）；MCP 发 image block 且 text 剥离 base64（修断点 3）；截图体积策略（上限/缩放/JPEG 评估）与 MCP 读上限对齐；超限显式 `Truncated`；截图 meta 用抓帧时刻 URL/title。
- **第一验证（门禁）**：真 dsh + 真模型，一句「打开某页截图」模型能描述图内容。dsh 透传不通则先解决透传/退路，不铺后续。
- 验收：主/子 agent 均能收到图并描述；grid 与普通截图都回图；大图降级有显式标志；text 通道无 base64 污染；前端截图不回归。

### Phase 3 — 多 Session 与所有权
- 内容：Manager 拆分（Launcher/CDPClient/SessionTable/SnapshotStore/ToolExecutor）；主 Session 持久 profile + 其余隔离 context；owner 租约（前端/agent/工作流各 Session 不互踢，多步序列绑定 owner）；工具层注入 session（模型不可自选，同 approved 剥离）；事件带 sessionId 路由；崩溃/关闭 Session 本地快速失败（targetCrashed/targetDestroyed 维护状态）；全局锁拆细，Status/Stop 不被长动作阻塞，等锁响应 ctx 取消；修 cfg/onEvent race。
- 验收：双 agent 交错 navigate/click 互不串扰（原型 §2 #2–#6 场景进自动化测试，真 Chromium）；关一 Session 其余无感；单 tab 崩溃后该 Session 调用快速报错（非挂满超时）且可重开；`go test -race` 浏览器包干净。

### Phase 4 — a11y snapshot
- 内容：`Accessibility` 域接入；AX 树压缩为紧凑编号文本（丢 ignored/generic、role/name/state 保留、ref→节点/坐标映射）；与现有 DOM snapshot 合并或 A/B 切换；大页体积控制（分页/子树按需取/上限截断显式标注）；iframe/shadow DOM 可见性评估。
- 验收：同站 A/B（DOM vs a11y）小模型任务成功率与 token 消耗有实测数据；真实复杂页 snapshot 体积有上限且不静默截断；ref 点击/输入在 a11y 模式下真机可用。数据决定是否触发 B 再议门槛。

### Phase 5 — 恢复治理
- 内容：profile 按内核分目录；会话恢复抑制 flag + 偏好；target 认领轮询 + 按 type/context 过滤（修双窗竞态）；孤儿检测附着/清理引导，临时 profile 降级显式透传前端；crashpad flag；`Browser.close` 优先的优雅关停；dialog/新标签/弹窗处理（setAutoAttach、dialog 策略）；启动 URL 门控（非 navigate 工具先报错引导，不再先开 blank 窗）；窗口尺寸/缩放固定（截图坐标可复现）。
- 验收：强杀 Lever 后重启无双窗、无恢复气泡、登录态在；profile 被占时降级有明确提示；点击开新标签时 Session 跟随或明确提示；alert 页不挂死工具调用。

### Phase 6 — 安全与审批闭环
- 内容：needs_approval 待批动作存储与恢复执行（MCP/前端批准后 agent 能继续那一下）；审批分类执行前对活节点重跑（修 TOCTOU），mouse 改 fail-closed；press Enter 提交纳入分类；参数校验显式化（类型错报错、未知字段拒绝、schema enum/范围）；私网拦截前移评估（请求拦截层 vs 事后复检）；snapshot 顶层 URL 去 query；extra_args 过滤补强。
- 验收：高风险点击全流程（拦截→主人批准→恢复执行→审计日志）真机通；改文案 TOCTOU 用例被拦；参数类型错返回可自纠的错误信息。

### Phase 7 — 前端浏览器页与设置
- 内容：浏览器页补停止/重启/刷新 snapshot/分页/状态（内核/headless/profile_fallback/Session 列表）/审批 UI/截图点击定位（DPR 坐标对齐）/blob URL 回收；URL 归一化去双维护；设置页「当前实际内核」文案修正、检测随选择预览；可选 C 外挂的设置入口（若决定做）。
- 验收：前端与 agent 并行使用不互踢且状态一致；截图坐标点击落点正确（DPR≠1 真机）；每页截图经 UI 评审。

### Phase 8 — 真机验收与发布
- 内容：Windows 真机全矩阵（Edge/Chrome、headed 真窗口、单例/profile 锁、Job Object/杀树、DPR、验证码人工介入、登录态跨重启）；长稳（72h/空闲关闭/反复启停）；全量回归（工具面、审批、安全策略、工作流节点）；发布包与 Release 说明。
- 验收：Windows 用户路径零配置可用；已知未验面清零或显式标注；版本号与包按既有发布纪律。

## 8. 风险清单（P0–P3）

| 级别 | 风险 | 证据/出处 | 对策与归属阶段 |
|---|---|---|---|
| P0 | dsh 不透传 MCP image block，截图链修好也到不了模型 | 原型未验；本地仅有模型 `input:[text,image]` 声明（dsh.go:61-64），无 MCP image 转发证据 | Phase 2 门禁先验真 dsh+真模型；不通则查 dsh 版本/配置或退路（落文件引用），三方案共同承担 |
| P0 | Windows 真机行为（单例接管/profile 锁/Job Object/crashpad/Edge 策略）与 Linux 原型不一致 | 原型为 Linux Chrome for Testing；审计 §2 多处标注 Windows 未真机验证 | Phase 5 治理 + Phase 8 真机矩阵；现有占用回退逻辑保留，不因原型通过而删减 |
| P1 | 崩溃 Session 调用挂满超时，拖住全局锁与模型租约 | 原型 §2 #7 实测：Page.crash 不回响应、崩溃后 evaluate 挂满 4s | Phase 3：targetCrashed/targetDestroyed 事件维护 Session 状态，本地快速失败；CDP 调用短超时分级 |
| P1 | a11y 原始树体积爆炸进上下文 | 原型 §2 #10：约 400B/node，小页 12.9KB | Phase 4：压缩/过滤/分页/子树按需，体积上限+显式截断；禁止原始树直达模型 |
| P1 | 多 Session 下 target 认领错误（service_worker/弹窗/用户手动标签被当成 agent 页） | 原型 getTargets 含 service_worker target；审计 §2.5 | Phase 3/5：按 type+browserContextId+owner 认领，setAutoAttach 跟踪新 target |
| P1 | 截图体积链：10MiB PNG base64 约 13.3MiB 超 MCP 8MiB 读上限，修链后被截成坏 JSON | 审计 §7；原型小页 19KB 未暴露 | Phase 2：体积策略与读上限对齐，超限显式 Truncated |
| P2 | 视口尺寸不可复现（请求 1280×800 实得 1280×657），网格坐标/截图 meta 漂移 | 原型 §2 #5/#8 实测 | Phase 2 回实际尺寸；Phase 5 固定窗口/缩放或 Emulation 覆盖 |
| P2 | 隔离 Session 无登录态，用户/agent 误以为「浏览器没登录」 | createBrowserContext 语义（原型 §2 #2） | Phase 3：Session Kind 在工具返回与前端明示；主 Session 持久为默认 |
| P2 | CDP 协议演进咬手写层（新 Chrome 改域/事件） | options §2-A1 | 只用协议子集；保留 chromedp 备选评估触发条件；Phase 8 覆盖本机 Edge/Chrome 当前版 |
| P3 | 原型结论外推过度（本地小页→真实站点长尾：iframe/shadow/dialog/上传） | §1 证据边界 | Phase 4/5 逐个补长尾并以真实站验收；B 再议门槛保留 |
| P3 | C 外挂被误当核心、工具面膨胀吃小模型上下文 | options §4 | 默认关+白名单+明示风险；仅作对照/逃生口（Phase 7 可选） |

## 9. 未验清单（不假装完成）

- dsh 对 MCP image content block 的透传（P0，Phase 2 门禁）。
- Windows 真机：headed 真窗口、Edge、单例/profile 锁、Job Object、crashpad、DPR 坐标（Phase 5/8）。
- 真实站点：外网导航、iframe/shadow DOM、验证码、复杂表单、下载/dialog 全流程（Phase 4/5 以真实站验收）。
- 并发压测与长稳：多 Session 高频交错、72h、反复崩溃恢复（Phase 3/8）。
- a11y 在真实大页的压缩质量与小模型收益（Phase 4 A/B 实测，不预判）。
