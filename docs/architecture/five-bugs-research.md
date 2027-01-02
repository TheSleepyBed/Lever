# Five Bugs Research — 根因 / 业界做法 / 推荐改法 / 风险

研究先行，未改代码。2027-01-01。

## 1. chrome-error 页截图不可用

**根因**：底层 `captureScreenshot` 已对 chrome-error 特判跳过 URL 校验（screenshot.go:70-89），但 Agent 工具入口先强制 `snapshotSession`（snapshot.go:1008-1021），其 `enforceCurrentURL` 对 chrome-error 返回 `browser_navigation_failed` 并导航 about:blank 销毁错误页（security.go:351-358、snapshot.go:162-180），截图特判执行不到。前端直达路径不先 snapshot，理论可用。次要：location.href evaluate 错误被忽略。

**业界**：CDP 协议无 chrome-error 截图禁令。Puppeteer 实践：导航异常+响应+`page.url()` chrome-error 前缀三重判定。chromedp 直调 captureScreenshot 无错误页降级；Playwright 截图层做稳定等待/超时。成熟做法：先用 Network.loadingFailed/Page 事件判定页面状态，截图只是可选证据，结构化返回 capture_status+net_error。

**推荐改法**：截图工具与 DOM snapshot 解耦——先判 final_url/net_error，错误页直接 viewport 截图（captureBeyondViewport:false）+结构化状态，不再清页；snapshot 失败不阻断截图。回归矩阵：DNS/连接拒绝/TLS/404/about:blank/弹窗/crash。

**风险**：低。注意不放松私网拦截：错误页截图不等于放行目标。

## 2. 脱敏残留 session_id=[redacted]]]]]]]]]]]

**根因**：`RedactSecrets` 不幂等。kernel/redact.go:31 值正则 `[^\s"',;}\]]+` 含 `[` 排 `]`，二次脱敏把 `[redacted` 当新秘密替换，留一层 `]`，多层调用逐层累积。调用层很多（adapter/信封/collab/DTO/result_stream）。且自有浏览器 session_id 是 agent 必须复用的标识，自由文本却当凭据抹，结构化 secretKeyName 又不含它，口径不一致。

**业界**：OWASP：session ID 不入日志；结构化字段白名单为主、正则为安全网（pino redact、slog ReplaceAttr）。嵌套结构先解析整值替换，脱敏须幂等，残留检查。

**推荐改法**：①幂等豁免：已是 `[redacted]` 不再匹配（值模式排除 `[redacted]` 或负向检查）；②自有 session_id 从敏感标签移除或改名区分（browser_session 标识非凭据），与 secretKeyName 统一口径；③加幂等属性测试（脱敏两次=一次）。长期：结构化脱敏为主。

**风险**：低。移除 session_id 脱敏前确认无外部凭据型 session id 混入同一字段。

## 3. 画布横幅泄漏内部 API 文案

**根因**：problems[].fix 是给小模型自修复循环的 copy-pasteable API 指令（canvas.go:1-9,121-123,145-238），与用户横幅共用同一 View，前端 App.vue:681-688 原样渲染 message+fix，无受众分层。

**业界**：RFC 9457 Problem Details：稳定 code/type 供客户端分支，detail 不直接展示；前端中央 mapper code→i18n 文案，未知码通用文案+request_id；原始异常只进脱敏日志。

**推荐改法**：problems 加 code+user_message（或前端按 code 映射），fix 仅 agent 通道下发/前端不渲染 fix；契约测试断言 UI 无 /api/ 文案。

**风险**：低。注意 agent 自修复循环依赖 fix，不能删字段只分受众。

## 4. 资源门被 VM 全局 commit 误伤

**根因**：collect_linux.go 读 /proc/meminfo 全局 Committed_AS/CommitLimit，resource.go:152-196 多指标 OR 一票否决，commit≥99% 即暂停派发，不看自身 RSS/available 健康/cgroup；阈值为用户 PC 本地模型场景调，commit/avail 不可配置，恢复迟滞 3 样本。

**业界**：cgroup v2 memory.current/max/high，working_set=current-inactive_file（Docker/K8s 口径）；K8s 节点 available 排除 inactive_file，硬驱逐 <100Mi。全局 MemAvailable 回答整机、cgroup 回答配额，两者不可互替。commit 是虚拟承诺账，与物理缺内存弱相关。

**推荐改法**：commit 从一票否决降为参考/需与 available 低交叉印证；读 cgroup working_set+祖先 max；阈值可配置（至少 commit 开关）；预留绝对值+百分比双条件；面板展示口径。Windows 用 Job Object+commit available+物理可用。

**风险**：中。用户 PC 本地模型占满场景是原设计目标，放宽 commit 后须保证真缺内存仍保护（available danger 1% 保留）。

## 5. 子 agent 思考流全文对话中心可见

**根因**：整链按设计接通：acp agent_thought_chunk→collab 只脱敏不过滤→durable task event→任务 API 拼接 stream.thought（尾部 120000 字）→Chat.vue 轮询写入派发消息并首次自动展开全文。与 result.go:146-149「reasoning 只在任务中心详情」设计意图冲突；thinking=off 开关子链不查。

**业界**：Anthropic summarized/omitted，摘要非原始 CoT；Claude Code 默认折叠；OpenAI 只给 summary_text；Codex 摘要/显示/raw 三开关分离；Cursor 默认折叠一行。渐进披露：progress 可见、summary 折叠、tool 独立、raw 默认隐藏显式开启。

**推荐改法**：对话中心只给状态/字数/折叠摘要不自动展开，全文只任务中心；任务 DTO 分受众（对话轮询不带 thought 全文）；尊重 thinking 开关；raw 落盘单独开关。

**风险**：低。用户可能想看思考——折叠可展开保留，不全删。

## 实施顺序建议

2 脱敏幂等（最小）→3 横幅分受众→1 截图解耦→5 思考流分层→4 资源门（需 PC 场景回归）。每条带回归测试，4 需用户 PC 本地模型占内存场景验证不误放。
