# 浏览器与设置需求方案（A1+B+C6 已实施 2026-12-31，见 docs/fixes/settings-unification.md；C 其余待拍板）

日期：2026-12-31。来源：用户问题清单 A/B/C + 内核设置补充；Strata 公开源码调研（Niko1221/Strata main 03bfd7f）；Lever v0.41 源码只读审计（文件:行号见各节）。

## 一、Strata 的 agent 浏览器怎么做（调研结论）

Strata 有两套，不要混：

### A. 内置极简浏览器 Live Sidebar Visual Browser（用户说的那个）
- **恒 headless**：`--headless=new` 写死，无 headed 开关。用户看到的「窗口」是侧边栏贴的实时画面（CDP `Page.startScreencast` JPEG 推流+虚拟光标/高亮动画），不是真窗口。所以它永远不会弹窗口、不会双窗口、不会被日常浏览器接管。
- **手写裸 CDP**，不用 Playwright/Puppeteer：spawn 本机 Chrome→Edge→Chromium（探测固定路径，不下载），`--remote-debugging-port=0 --user-data-dir=<临时目录> --window-size=1280,800 --no-first-run --disable-sync --disable-extensions`，stderr/DevToolsActivePort 拿 WS 地址。
- **懒启动+单窗口复用**：模型首次调 browser_* 才拉起；每 chat 一个 session 一个 page target（单标签语义，新标签只提示 URL）；全局最多 2 session，空闲 5 分钟自动关；同 session 动作串行队列+owner 防主/子 agent 抢页面。
- **profile 临时隔离**：每次 mkdtemp 全新空 profile，关闭删除，不复用用户 profile、无登录态。天然无单例接管、无跨浏览器 profile 污染。
- **模型看文本不看图**：snapshot 注入 JS 扫交互元素上限 75 个，编号 `@e3 button "Save" (120,340 80x32)` 文本行+可见文本摘录；点击按 ref 重新查元素取最新中心坐标再 CDP 鼠标事件。截图默认只给人看，仅 design 审计+vision 模型才附图。
- **工具面 11 个**：search/open/snapshot/click/hover/type/press/scroll/set_viewport/inspect_design/update_html；open 直接带 url 参数。MCP 路径 sessionId 由框架注入剥离，不暴露模型。密码字段拒绝输入，禁下载，metadata/自身端口拦截。

### B. 可选 Playwright MCP（设置里手动开，默认关）
`@playwright/mcp --browser chromium --isolated --executable-path <本机浏览器>`，默认 headed 真窗口，`STRATA_BROWSER_HEADLESS=1` 才无头。

### 未查到
A 的 headed/持久 profile/登录态/多标签/文件上传/拖拽/iframe 编号均无；官方用户文档未查到，以上以源码为准。

### 对 Lever 的启示
Lever 选了 headed 真窗口+持久 profile 路线，正是双窗口/接管/crashpad 三个问题的土壤。Strata 路线（headless+临时 profile+侧边栏推流+文本 snapshot）从根上避开。Lever 要保留登录态/验证码人工介入（原设计），需在两条路线间取舍，见 C 方案选项。

## 二、Lever 现状根因（审计证据）

### C1 agent 开出 about:blank 没传参数
启动参数写死 `--new-window about:blank`（discover.go:322），buildLaunchArgs 无 URL 参数；URL 只在启动后 Page.navigate 传。agent 先调 snapshot/screenshot 等任一工具就先开 blank 窗口；工具描述没拦，prompt 写了 navigate first 但小模型不遵守。

### C2 一次开两个窗口
1. target 复用竞态：openTargetLocked 只查一次 getTargets，无 page 就新建，无等待重试（manager.go:476-510），启动窗口稍后出现即双窗。
2. 候选回退：Edge 判失败 kill 不干净再试 Chrome，两窗并存。
3. 会话恢复：持久 profile 无抑制恢复 flag，旧窗恢复+new-window 叠加。

### C3 手动开报错/同 profile 接管/crashpad
Chromium 单例：同 user-data-dir 已有实例（残留孤儿，Lever 崩溃/强杀后浏览器成孤儿，Windows 无 Job Object 未真机验证）时新进程转交旧实例 code 0 退出，CDP 永不开。启动前无残留检测（不查 SingletonLock/DevToolsActivePort）。crashpad Settings version is not 1：所有候选浏览器共用同一 profile，Edge 建的被 Chrome 打开版本不兼容；无 --disable-crash-reporter；stderr 只留尾 300 字符。

### C4 agent 无法截图/控制
CDP 能抓帧，但：普通 screenshot 抓完丢弃只回 snapshot（snapshot.go:603-608）；HTTP DTO 不输出 image_base64 图被剥（app/browser/browser.go:68-91）；MCP 只回 text 无 image content block。模型永远看不到图，坐标链只剩文本。编号控制链本身完整（1..200、snapshot_id 新鲜度、真实鼠标事件、审批），弱点：全局单 snapshot 前端/agent 互踢、分页默认 60 小模型漏看。

### A 设置双事实源
设置页存六处（model-settings.json/permissions.json/browser-settings.json/dsh-settings.json/agent-token/localStorage），从不回写 config.toml。config 独有项一大批（search 全部、approval、limits、security、browser.headless 等）设置页没有。一旦设置页保存过，改 config 对应项静默无效，UI 不显示来源。approval 等级与权限模式是两套并行机制 UI 无说明。api_key_env 三处前端零引用、无提示，用户填真 key 致 401。

### B 响应式/背景
设置页根卡 max-width:640px 靠左（SettingsPage.vue:88），宽屏大片空白；聊天列 880、画布表单 760+300 固定；断点只有 820/480 两档。背景只有 body 纯色，html 无 background overscroll 露白，glass 栏下无内容可透，卡面与背景对比极弱放大「盒子没铺满」观感。

## 三、需求与方案

### A 设置统一
需求：设置页补齐全部配置；单一事实源；密钥密码框直填；每项标注来源与生效方式（立即/重启）。
方案选项：
- A1（推荐）config.toml 为唯一事实源，设置页读写 config 本身（保留注释的 TOML 编辑），密钥存独立 0600 secrets 文件、设置页密码框直填脱敏显示，env 仅作可选覆盖并在 UI 明示。六处 JSON 迁移后删除，localStorage 界面项迁服务端。
- A2 设置页 JSON 为事实源，config 只做首次种子，UI 明示「config 已失效」并提供导出。改动小但 config 文件变摆设，服务器部署改文件习惯被打破。
验收：任一配置项设置页可改；改后来源/生效方式可见；SearXNG key 密码框填入即通（不再 401）；旧 JSON/config 数据迁移不丢；未知键仍 fail-closed。

### B 响应式与背景
需求：按窗口大小不同排版，背景完全覆盖，全站检查。
方案：设置页去 640 固定卡，改响应式双栏/流式网格（宽屏多列、窄屏单列）；断点补 1280/1024 档；html+body+shell 背景层全覆盖（含 overscroll、深色）；glass 下垫真实背景层；聊天列/画布表单宽屏利用率评估（限宽可保留但居中+背景铺满）。各页截图矩阵（1920/1280/820/480/手机）验收。

### C 极简浏览器
需求清单：
1. agent 开浏览器必须带目标 URL，不出现 about:blank 裸窗；非 navigate 工具在未导航时明确报错引导先 navigate（代码门控不靠 prompt）。
2. 单窗口：target 复用轮询等待、候选回退不留残窗、抑制会话恢复。
3. 启动前 profile 占用检测：能附着旧实例则附着，孤儿提示/清理，不再只报错让用户手动关。
4. profile 按浏览器分目录（edge/chrome/chromium），加 crashpad 抑制 flag，stderr 完整落日志。
5. 截图链打通：screenshot 回图、DTO 输出、MCP image content block，验证 dsh 透传；模型能看图+编号双通道。
6. 内核选择设置（用户补充）：设置页选 Edge/Chrome/Chromium/自动检测，显示当前实际内核与路径，检测失败明确提示（查了哪些路径）。
7. 路线取舍（需拍板）：
   - C-a 修 headed 路线：保留真窗口+持久 profile（登录态/验证码人工），修 1-6。风险：Windows 真机行为仍需实测，孤儿/接管只能缓解。
   - C-b Strata 路线：headless+临时 profile+Lever 内推流画面（screencast），无真窗口。根治双窗/接管/crashpad，但丢登录态持久、验证码需在推流画面里人工点（可做），工作量大（推流 UI+输入转发）。
   - C-c 混合（推荐评估）：默认 headless 推流（agent 用），需要登录/验证码时一键切 headed 同 profile 真窗口，完事切回。兼顾可靠与人工介入，复杂度中高。
验收：agent 一句「打开某站截图」全链通（带 URL、单窗、图回模型）；手动开不报错；杀 Lever 后重启浏览器不残留接管；内核设置切换生效且显示真实路径。

## 四、实施顺序建议
1. C1/C2/C3/C4/C6（浏览器可用性，独立小步）→ 2. A 设置统一（动存储需迁移设计）→ 3. B 响应式（纯前端）→ 4. C7 路线若选 b/c 单独立项。
每步 build+全量测试+真二进制截图；浏览器 Windows 真机项标注未验，等用户 PC 实测。

## 五、待用户拍板
1. A1 还是 A2？
2. C 路线 a/b/c？
3. 实施顺序是否按上？
