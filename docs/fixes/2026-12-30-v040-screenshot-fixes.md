# v0.40 截图复查修复（同版本重打包）

用户指出两张测试截图的问题，逐项判定与修复：

## 1. 诊断页常驻内存原始浮点
`33.9921875 MiB` 直出后端 rss_mb。DiagPage 加 fmtMB 格式化 1 位小数；
顺查其他浮点展示（知识库 score 已 toFixed(3)、SystemPage fmtSize 已
1 位、诊断其余指标走 fmtMs/fmtNum），无其他原始浮点。截图复查 45.3 MiB。

## 2. fetch_failed / browser_blocked_scheme
判定：环境为主、提示误导为产品问题。复现证据：VM 直连 example.com
超时，经代理 200；DNS 返回 fake-IP 198.18.x；fetch 按设计不走环境
代理、Chrome 未配带认证代理，故外网抓取/导航在 VM 必失败，用户 PC
需复测。产品缺陷三处已修：
- 浏览器 Navigate 忽略 Page.navigate 的 errorText（net::ERR_*），
  只剩 chrome-error 页被策略误报 scheme forbidden。现读取 errorText
  返回 browser_navigation_failed + 网络/代理/DNS 提示；ValidateCurrentURL
  对 chrome-error 同样归类（重试标记），不再报 blocked_scheme。
- fetch 全失败只报"全部 URL 抓取失败"，现逐 URL 附具体错误。

## 3. Watchdog memory down / commit 139%
判定：口径误报。Linux CommitLimit = swap + RAM*overcommit_ratio
（默认 0.5），Committed_AS 超过它（139%）是常态、非内存压力；原代码
把 Linux commit 喂给 Windows pagefile-commit 语义的阈值。现 Linux
不采集 commit（-1 未知），只以 MemAvailable 判定；Windows 不变。
另 MemoryChecker Danger 由 Down 降 Degraded（与 DiskChecker 同口径：
本地模型旁低可用内存是预期，资源门已暂停派发，Down 每轮刷
watchdog_down）；heal 仍提前回收浏览器。

## 验证
go build/vet/全量测试过；新增 chrome-error 归类测试；隔离启动截图
docs/screenshots-v040/33-diag-fixed.png（45.3 MiB、无 memory 异常行）。
