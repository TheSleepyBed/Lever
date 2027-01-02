# Lever Browser 2.0 Phase 4 实施记录（任务 A：a11y + 恢复治理）

日期：2026-12-31。选型 A0（手写 CDP 演进）。本轮完成 a11y 观察层、
恢复治理、启动错误分类补全。未打包、未推 GitHub、原项目未动。
工具面 14 → 15（新增 `browser_a11y_snapshot`）。

## 1. a11y 观察层（`internal/tools/browser/a11y.go`）

- 与 DOM snapshot 明确区分：工具名 `browser_a11y_snapshot` vs
  `browser_snapshot`；结果字段 `observation="a11y"` vs `"dom"`；
  snapshot_id 前缀 `a11y-` vs `snap-`；a11y 节点在 `Snapshot.A11y`
  （DOM 的 `elements` 为空），DTO/Envelope/MCP/prompt 四处同步。
- 压缩：`Accessibility.getFullAXTree` 原始树绝不进模型。丢
  ignored/generic/none/InlineTextBox/presentation、空 LabelText、
  与父节点同名的 StaticText 回声；只保留白名单状态属性
  （disabled/checked/expanded/selected/required/readonly/focused/
  level）；**不解码 AX value**（textbox 的 value 是已输入内容，
  含密码，永不进模型/日志）。输出紧凑缩进文本
  `- button "Submit" [ref=3]` + 结构化节点；结果带
  raw_nodes/dropped/total/returned/raw_bytes/compressed_bytes，
  压缩比可观测。实测：原型形 32 节点纯函数 5025B→147B（34.2x，
  与原型 35x 一致）；真 Chrome 本地页 raw 11485B/25 节点 →
  270B/9 节点（约 42x）。
- 上下文控制：`offset/limit` 分页（默认 80、上限 200）、
  `roles`/`query`/`interactive_only` 过滤、`root_snapshot_id+
  root_ref` 子树部分快照（`getPartialAXTree`）、`max_depth`；
  文本硬上限 24KiB；截断一律 `truncated=true` 明示，filter
  回显在结果里，partial 标记明示不是全页。
- ref 动作：只有 actionable 角色（button/link/textbox/…且有
  backendDOMNodeId）给 ref，静态文本无 ref。click 走
  `DOM.scrollIntoViewIfNeeded`+`DOM.getBoxModel`+真实鼠标事件；
  type 走 `DOM.focus`+`Input.insertText`。审批分类与 DOM ref
  同规则：先 `DOM.resolveNode`+`callFunctionOn` 取活元素
  tag/type/label/href/is_password 再 classify（高风险词/密码
  字段 needs_approval），解析失败回退 AX role+name。
- stale 失效规则（全部实测）：新观察（a11y 或 DOM）取代旧
  a11y；导航失效；动作后 re-snapshot 失效；崩溃/进程死失效；
  click/type 前用新鲜 AX 树复核 backend 节点 role+name+URL，
  DOM 大变（同 backend 节点改名/消失）→ `browser_stale_snapshot`
  且不派发任何输入事件。

## 2. 恢复治理（`recovery.go` / `wait.go` / withSession）

- 崩溃检测：`Inspector.targetCrashed`/`Target.targetDestroyed`
  （Phase 3 已有）+ 浏览器进程退出 watcher（区分主动 Stop 与
  真崩溃，崩溃立即关 CDP 解阻塞 pending 调用、全部 session
  标 failed）+ CDP socket 断连 pending 错误改报
  `browser_cdp_closed`（此前误报 `browser_cdp_error`，治理
  识别不到，本轮修复并有回归测试）。
- 幂等重试：只读工具（snapshot/a11y/screenshot/source/wait）
  与 navigate 在连接中断后重建进程/target **只重试一次**；
  非幂等动作（click/type/press/mouse）中途断连**绝不盲重试**，
  返回 `browser_action_outcome_unknown`（retryable=false，
  明示可能已执行、先 re-snapshot 确认）。fake CDP 断连注入
  实测两条路径。
- 重启恢复：主 session 持久 profile/登录态跨进程重启保留；
  崩溃后只读工具自动重启并恢复最后 URL（等 URL 真正提交，
  不被 new-tab 页 readyState 骗；`chrome://new-tab-page` 不再
  误报 scheme 拦截）。隔离 session 进程死后 context 已丢，
  只读明确报 `browser_connection_lost` 说明无法恢复，不静默
  重开匿名页冒充；navigate 可在同 session id 重建。
- 孤儿治理（只清 Lever 自有）：启动时在 profile 写
  `.lever-launch.json`（pid/exe/profile/port/lever_pid，0600，
  干净停止删除）。占用判定 = 启动记录 + pid 存活 + 活进程
  命令行 `--user-data-dir` 精确等于本 profile（现 Chrome 不
  可靠写 DevToolsActivePort，真机实测无此文件，故不能只靠它；
  文件在时仍 honoured）。另一台仍存活的 Lever 拥有的浏览器
  不是孤儿，手不碰。证明成立才经 loopback CDP `Browser.close`
  优雅关闭并复用持久 profile；证明不了走既有临时 profile
  降级并明示。SingletonLock 启动失败也归 profile_locked 并
  触发临时 profile 降级（此前 exit 21 直接启动失败）。
  Windows 命令行经 CIM `Win32_Process`（交叉编译过，真机未验）。
- 等待条件（不用 fixed sleep）：`browser_wait`
  condition=text|selector（可 visible）|url|domcontentloaded|
  load|networkidle；networkidle = readyState complete + CDP
  Network 事件计数的在飞请求为零持续 500ms（Network 域常开，
  小 buffer、不读 body；错误收集 sink 为 nil 时不记录）。
  `browser_navigate wait_until=domcontentloaded|load|networkidle`。
  轮询的是真实条件，间隔只是检查节拍。

## 3. 启动错误分类补全（`launch_classify.go`）

每候选按自身 stderr 精确分类（具体先于泛化），带机器码 +
中文指引：`remote_debugging_blocked`（内核策略禁 CDP）/
`policy_blocked`（组策略/AppLocker/杀软）/`permission_denied`
（目录权限，与策略分开）/`missing_dependency`（shared
library/DLL/VCRUNTIME/并行配置/glibc）/`sandbox_failed`/
`profile_locked`（SingletonLock 优先于 sandbox/permission
泛化匹配）/`disk_full`/`port_in_use`/`gpu_failed`/
`bad_executable`（架构不匹配）/`no_display`（仅 headed 报
桌面会话；headless 报显示错误单独说明，不误报 headed）/
`empty_stderr`/`unknown`（不猜）。

## 4. 测试证据

- 单元新增 `browser_phase4_test.go`：压缩（34.2x）、a11y 与
  DOM 区分/过滤/分页/子树/stale 四规则/密码审批/密钥不泄漏、
  wait 六条件+坏参数、network tracker、幂等分类、主 session
  崩溃恢复、隔离崩溃明示、断连 outcome-unknown、只读重试
  一次、孤儿判定/cmdline 精确匹配；启动分类表扩至 14 例。
- 真 Chrome（Chrome for Testing 159，本地页）
  `browser_phase4_integration_test.go`：a11y 压缩 11485B→270B、
  a11y ref 输入+点击真达页面（clicked-hello-a11y）、六 wait
  条件、navigate networkidle、SIGKILL 浏览器进程后只读自动
  重启恢复 URL（pid 变化实测）、自有孤儿（模拟 Lever 死亡）
  被优雅清理且复用持久 profile（非临时降级、孤儿 pid 消失）。
- `go build/vet ./...` 过；`go test -race` 浏览器/MCP/app
  三包过；架构测试例外 baseline 32 不增；Windows 交叉编译过。
- 全量 `go test ./...` 仅 `internal/compose`
  TestIntegrationEndToEnd 失败（工作流 llm 节点 queued 超时）：
  该包本轮未改动、与浏览器无关，疑为树上既有状态，未追。

## 5. 未验项（如实标注）

- Windows 真机：headed、Edge 策略拦截 stderr 形态、CIM
  命令行孤儿判定、SingletonLock 形态。
- a11y 在真实大站/iframe/shadow DOM 的压缩质量与小模型收益
  （A/B 数据未做，不预判是否触发 B 再议门槛）。
- 长稳/反复崩溃压测（72h）属 Phase 8。
- 前端浏览器页未加 a11y 视图（工具面/DTO 已通，UI 属 Phase 7）。
