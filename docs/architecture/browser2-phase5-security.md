# Lever Browser 2.0 Phase 5 安全审批闭环实施记录

日期：2026-12-31。选型 A0（手写 CDP 演进）。本轮先修 compose
集成测试 flaky 根因，再完成安全审批闭环。未打包、未推 GitHub。
工具面 15 → 18（新增 `browser_upload` / `browser_downloads` /
`browser_handoff_request`）。架构例外基线 32 不增（architecture
测试绿）。

## 0. compose TestIntegrationEndToEnd flaky 根因（先行修复）

- 复现：单跑/20 连跑/GOMAXPROCS=1/race/全量均过；用内存压力
  （hog 占 ~1.4GB，整机 available ~2.8%、commit ~97.5% 并在
  测试期间越过 danger 线）**精确复现**：file_read 成功、
  llm 节点 `think` queued 满 20s，`waitWorkflow` 超时——与
  Phase 4 报告形态一致。
- 证据链：compose 把生产资源门（`resource.Gate`，整机
  available<1% / commit≥99% / disk<3% / RSS 超限 → danger）
  接到 scheduler 准入（`dispatchGate`）；danger 时**只暂停
  模型节点派发**（file 节点照常），llm 节点保持 queued；
  恢复滞回需 3 次健康巡检采样（15s/次）≈ 最长 45s >
  测试 20s 等待。全量并行跑（浏览器包真 Chrome）时宿主
  内存被推过 danger 线即触发。测试此前只隔离了 RSS
  （DaemonRSSHardMB=8192），未隔离整机指标——是测试环境
  耦合，不是 Phase 4 回归（compose 文件时间 12-30，Phase 4
  未改 compose；生产门行为本身符合设计且有单测）。
- 修复（不掩盖）：`setupEnv` 与既有 HOME/PATH/RSS 隔离同理，
  注入确定性健康 collector 的 gate（全部派发路径经
  `app.dispatchGate` 动态读取）；`waitWorkflow` 超时诊断带
  gate 原因；新增回归测试断言 gate 指标来自假 collector。
  压力条件下 3/3 通过（修复前同条件稳定失败）。

## 1. 威胁模型

攻击者/不可信输入：网页内容（prompt injection、改文案
TOCTOU、重定向/子资源 SSRF、恶意下载名）、小模型被诱导的
工具调用（自批、伪造 owner/session、上传任意文件）、本地
其他进程（CDP 端点窃取）、日志/DTO 泄漏（query token、
cookie、proxy 凭据、密码）。信任边界：服务端（Go）做全部
判定；模型只提议；用户在浏览器页做审批/handoff 决定；
agent token 不能触达决定端点。

## 2. 逐项完成情况

- **prompt injection**：所有页面派生结果带结构化
  `untrusted=true` + `content_source=web_page_untrusted` +
  `<<<UNTRUSTED_WEB_CONTENT>>>` 边界标记（DOM/a11y/source/
  envelope/DTO/MCP 描述/prompt 同步）；页面字符串统一
  `cleanPageText` 压平换行/控制符，不能伪造指令块/日志行。
- **跨 session 隔离**：owner 服务端注入；`ExecuteToolAs`
  剥离 args 内 `approved/owner_*` 伪造字段，agent owner 的
  `approved` 强制 false；新工具（upload/downloads/handoff）
  同走 ownership 校验，跨 owner 伪造 session_id →
  `browser_session_forbidden`（含 a11y/wait 实测）。
- **cookie/凭据隔离**：隔离 session 独立 browser context
  （Phase 3 实测 jar 隔离）；无 getCookies/document.cookie
  路径；snapshot/a11y 不回输入值（a11y 不解码 AX value）；
  密码不进日志/DTO/审批记录（类型绑定只存 hash+长度）。
- **下载**：受控目录钉死（setDownloadBehavior）；结构化
  记录（净化 basename、去 query URL、字节、状态；guid 只露
  前 8 位）；超限**中途取消**+隔离；完成时校验普通文件/
  非符号链接/不超限；目录扫除隔离符号链接（不跟随目标）；
  可执行扩展名标记；从不打开/执行。`browser_downloads`
  工具 + 状态 DTO + 前端列表。
- **上传**：新 `browser_upload`，永远需审批；路径限工作区
  （UploadRoot=workspace，符号链接解析后仍须在根内）；
  敏感文件名/扩展名（.env、*.pem/*.key、agent-token、
  config.toml 等）直接拒绝；50MiB 上限；目标须活
  `input[type=file]`；审批绑定 path+size+内容 sha256，
  派发前复验，换文件即失效。
- **localhost/私网前置拦截**：每 session target 启用 CDP
  Fetch 拦截，http/https/ws/wss 请求（主框架、**每跳
  重定向**、子资源、fetch/XHR）在**发出前**暂停校验，
  不合格 `Fetch.failRequest`——不再事后复检。判定与导航
  同策略：精确 allowlist、字面私网/loopback/link-local/
  CGNAT 拦截、DNS 混合答案拦截、fake-IP 公网域名放行
  （allow_fake_ip 可关）、hosts 钉 127.0.0.1 不自动放行。
  决策缓存 30s、并发校验有界、饱和 fail-closed。
  **残余风险（如实）**：CDP Fetch 不暂停 WebSocket 握手、
  service worker fetch 可能绕过页面 session——WS 创建经
  `Network.webSocketCreated` 监控，私网目标立即杀 session
  （fail-closed，连接尝试后）；落地 URL 复检保留为纵深。
  Chromium 二次解析 DNS 的 rebinding TOCTOU 被逐请求校验
  收窄但非数学消除。
- **CDP 端点**：仅 127.0.0.1 随机端口、进程内持有；Status
  只报 "loopback only, port withheld"，ws URL 不进日志/
  DTO/错误（redact 覆盖 devtools URL）。
- **敏感日志**：`redactSensitive` 统一 scrub URL
  query/fragment、凭据 URL、Bearer/Basic、authorization/
  cookie/token/password 等键值、CDP ws URL；动作日志、
  error_collect、审批记录、下载记录全走脱敏；proxy 凭据
  仍只经 Fetch auth 回答给配置的 proxy origin。
- **审批 TOCTOU 闭环**：高风险动作注册待批记录，绑定
  owner/session/tool/参数 hash（文本只 hash+长度）/
  snapshot+ref/**活元素身份 hash**/页面 URL；用户在浏览器
  页批准/拒绝（owner 会话端点，agent token 不可达）；
  agent 原样重试时重新探活元素+页面，全部匹配才一次性
  消费执行；参数/元素/页面变化 → 旧批准失效 + 新待批。
  DOM click/type 改为派发前活探针分类（此前按旧 snapshot
  分类）；a11y 同绑定；press Enter/Space 按活焦点元素+
  表单分类（此前绕过）；mouse 探不到元素 fail-closed
  （此前 fail-open）；type 到 file input 拒绝并指引 upload。
- **handoff**：`agent_controlled/handoff_pending/
  user_controlled/paused` 状态模型+合法转换表；agent 只能
  `browser_handoff_request`，完成需用户确认；pending/
  user/paused 时 agent 页面操作服务端拒绝（状态查询可）；
  交回恢复原 agent 租约、失效全部 ref、强制重新观察后
  才可变更操作；SessionInfo/DTO/前端显示控制权并提供
  确认/拒绝/暂停/交回按钮。
- **模块开关**：`browser.enabled` 独立 MCP 模块默认内置、
  关闭零工具行为不变（新工具同注册表同步：manager/MCP/
  prompt/前端状态）。
- **extra_args**：新增禁止关闭 TLS 校验/web security、
  host-resolver-rules 改 DNS、proxy bypass、扩展加载、
  下载目录改向等；单横线拼写同样拦截。

附带修复：进程被杀但 watcher 未标记时 target 在
ensureSessionTarget 内重建、wasDead 采样过早导致恢复
跳过（Phase 4 恢复测试在负载下 flaky）——以 target 变更
判定重建并恢复。

## 3. 测试证据

- 新增 `browser_phase5_test.go`：审批闭环一次性消费/自批
  拒绝、活元素变异 TOCTOU（Search→支付、text→password）、
  参数绑定（secret-a≠secret-b、记录/日志无明文）、press/
  mouse fail-closed、netguard 16 例判定（私网/localhost/
  hosts 钉回环/混合 DNS/fake-IP 开关/allowlist/ws/凭据）、
  Fetch paused 私网 fail+公网 continue（fake CDP 线缆）、
  跨 session 新工具 forbidden、下载穿越名/超限隔离/
  符号链接扫除、上传穿越/逃逸/敏感名/换文件失效/批准
  执行、handoff 全流程+非法转换、脱敏 6 类+不可信边界+
  CDP 不暴露+extra_args。
- 真 Chrome（Chrome for Testing 159）新增
  `TestRealChromiumPrivateGuardPreRequest`：allowlist 本地
  页正常加载；img 子资源 + fetch + 302 重定向到非
  allowlist 私网 origin **全部发出前拦截，私网服务器
  命中 0 次**，request_blocked 记录 3 条。
- `go build ./...`、`go vet ./...` 过；相关包 `-race`
  （browser/compose/collaboration/app-browser/api）过；
  前端 `npm run build` 过；架构测试例外 32 不增；
  `go test ./... -timeout 900s` 全量 73 包 ok（exit 0）；
  compose `TestIntegrationEndToEnd -count=20` + compose
  包全量过。

## 4. 未验/风险

- Windows 真机：headed handoff 交互、Edge Fetch 拦截行为、
  下载事件形态、上传文件选择器——未验。
- WebSocket/service-worker 私网路径为监控杀 session，
  非握手前拦截（CDP 能力限制，已明示）。
- Fetch 全请求拦截对真实大站的性能/兼容（长轮询、流式
  响应、range 请求）未做真实站压测；校验缓存+有界并发
  已做，饱和 fail-closed 可能误伤极端并发页。
- 审批记录为内存态：Lever 重启后待批失效（fail-closed，
  需重新请求），不持久化——有意取舍。
- 下载记录为浏览器级（CDP 事件无 session 归属），模型只
  见 basename/状态/字节，不见路径/guid。
