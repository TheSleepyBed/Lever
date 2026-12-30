# P2 复核（安全/策略/API，2026-12-29）

范围：`2026-12-29-02-security-policy-api.md` 全部 10 条 P2，对照 v0.30 当前代码（含工作区内免批、绝对路径审批一次记住补丁）。只读复核，未改代码。

计数：**已修 2 / 仍存在真 bug 5 / 设计权衡待拍板 3**。

## 仍存在真 bug（详细）

### P2-2 会话撤销不完整
- 证据：`internal/auth/session.go:238` `RevokeAll` 全仓无调用方；`cmd/agent/main.go:316-333` CLI 改密码不撤销；关 2FA 路径无 `RevokeAllRemote` 调用（仅手动端点 `internal/api/routes2.go:1135`）；`internal/api/api.go:242-262` `sessionValid` 不校验会话来源，本地会话可远程复用；`internal/api/api.go:385,414-417` setup 的 `HasPassword` 检查在 `authMu` 外、锁内不复查，并发 setup 后写覆盖先写。
- 触发：密码疑似泄漏后改密码，旧会话仍可用满 12h；关 2FA 后远程会话继续有效；本地 cookie 带到远程绕过「远程必须 2FA」。
- 建议修法：改密码/关 2FA/恢复备份后 `RevokeAll`（至少远程）；远程请求拒绝 local 会话；setup 锁内复查 `HasPassword`。

### P2-5 改模型 base_url 保留旧 API key
- 证据：`internal/api/settings.go:63-64,130-131` PUT/test 只改 base_url 时保留既有 key，无 origin 变化清除/确认；dsh 导入按 profile 的 `apiKeyEnv` 读环境变量（`settings.go:264` 起）无变量名白名单。
- 触发：会话持有者或被诱导的用户把 base_url 改到攻击者服务器，旧 key 随下一次请求外泄；dsh profile 被篡改可指定任意环境变量名发往 profile 的 base_url。
- 建议修法：base_url origin 变化默认清 key（显式确认才保留）；`apiKeyEnv` 只允许 `*_API_KEY` 类命名，导入预览明示读取变量与目标。

### P2-6 自定义节点注册无审批、hash 自证
- 证据：`internal/api/custom_nodes.go:96-110` POST 直接注册 201，无 pending/approve；执行卡信息量问题同原报告。
- 触发：agent token 或被诱导流程注册含 code/http 的自定义节点，定义本身未经用户批准，hash 只证明与自带声明一致。
- 建议修法：注册进 pending 队列，批准时锁定服务端 hash，执行校验快照 hash 等于已批准 hash；或执行卡展示完整定义。

### P2-7 导入/导出密钥剥离只按 key 名
- 证据：`internal/api/recipe.go:47` `secretKeyRE` 不含 auth/bearer/key/session/dsn/webhook/signature；`:70-85` headers 仅字符串形态逐行过滤，map 形态逐项递归但值内 `Bearer sk-...` 不扫描；URL query/userinfo、code/prompt/body 内硬编码密钥原样保留。
- 触发：配方导出/分享时值内秘密随文件外泄；导入的配方存库后秘密落盘。
- 建议修法：扩展 key 名单；字符串值模式扫描（Bearer、sk-、URL query 的 key/token、URL userinfo）并在预览警告/剥离；headers map 同样逐项过滤。

### P2-8 fetch/search 未禁环境代理
- 证据：`internal/fetch/fetch.go:123-134` Transport 未设 `Proxy:nil`（对比 `internal/compose/handlers_dify.go:1308` http 节点已设）；`internal/search/search.go:168-177` 默认 client 跟随重定向不校验目标 origin。
- 触发：环境有 `HTTP_PROXY` 时 fetch 私网目标由代理解析，guardedDial 只看到代理；SearXNG 后端误配/被攻陷时 302 到内网，search 跟随并可能带凭据。
- 建议修法：两处 Transport 设 `Proxy:nil`；search 重定向限同 origin，否则拒绝/剥凭据。

## 已修（一句话）
- P2-1 登录顺序：已先验密码后验第二因素、错误统一 `bad_credentials`（`internal/api/api.go:448-496`）；仅 cloudflared 下限速桶共享（`clientIP` 取 RemoteAddr，`api.go:351-356`）仍在，属部署层小问题。
- P2-10 审批竞态：引擎 `decideMu` 串行化 Create/Decide/Cancel，已决卡 Create 不复活（`internal/approval/approval.go:113-176`），API 层另有 `approvalDecideMu`（`internal/api/routes.go:948`）。

## 设计权衡待拍板（一句话）
- P2-3 L4 可被完全访问/白名单放行：仍在（`internal/policy/permissions.go:720` full 无条件 Allow、`:774` 白名单在 L4 检查 `:783` 之前）；建议审批模式下 L4 不被白名单豁免，full 保留但文档对齐，等用户定 L4 定义。
- P2-4 `auto_max_level` 可设到 3：仍在（`internal/config/config.go:651` 允许 0-3，`internal/compose/handlers.go:1444`）；建议钳到 1 或 ≥2 时 UI 显著警告。
- P2-9 browser open_page 免批导航：仍在（`internal/policy/permissions.go:135,786` web_read 免批）；属设计取舍，可对已登录站点/私网名单 host 弹卡，等用户拍板。
