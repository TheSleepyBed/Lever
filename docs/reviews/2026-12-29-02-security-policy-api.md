# Lever 安全/权限/API 审查报告（审查 agent 2）

- 日期：2026-12-29
- 范围：`internal/policy/`、`internal/approval/`、`internal/tools/`、`internal/auth/`、`internal/api/`（全部路由与鉴权中间件）、`internal/fetch/`、`internal/search/` 的 SSRF 面；为追踪审批门实际执行路径，附带只读核对了 `internal/compose/handlers*.go`、`internal/scheduler/`、`internal/task/` 的相关调用点。
- 方法：先读 `HANDOVER.md`（尤其 §6、§9），再逐文件读源码并用 grep 核对调用关系与已有测试；未改代码、未跑全量构建/测试、未发外部请求。每条发现均先查已有防护/测试，再区分「确认真 bug / 高度疑似 / 设计权衡」。HANDOVER 已声明的设计（如完全访问放行、move/write code 免批、dsh 内部工具逐调用管控为 P2 未宣称全覆盖）不重复计为 bug，只指出实现与声明不一致处。
- 结论计数：**P0 3 条、P1 8 条、P2 10 条、P3 5 条**。

---

## 发现清单（按严重度）

### P0-1【确认真 bug / 设计与声明不一致】agent 与主人共用同一登录会话，可自批审批、自开完全访问

- 位置：`workflow_api_skill.md:9,22`（指示 agent 登录拿 cookie）；`internal/api/routes.go:65-69`（`PUT /api/settings/permissions`、`POST /api/approvals/{id}/approve` 均只要求普通会话）；`internal/api/routes2.go` 浏览器 action 的 `approved` 字段由请求体传入；`internal/api/settings.go:56-110`、`internal/api/env_routes.go:118-139`（改模型端点、dsh 路径同理）。
- 证据：全部 API 只有一个权限等级——登录会话。持有会话者可：批准自己工作流挂起的审批卡、把权限模式改成 `full` 或加白名单、批准并启用 Skill/MCP、传 `approved:true` 执行浏览器 act、改 `base_url`/浏览器可执行路径/dsh 路径、恢复备份。HANDOVER §6 称画布/agent API「全部同登录会话鉴权，不授予新权限，审批照常挂起」——对能拿到 cookie 的 agent 而言不成立：审批照常挂起，但挂起后它自己就能点批准。
- 触发场景：按 `workflow_api_skill.md` 让小模型登录后操作画布；模型被提示注入（网页/文件内容）或单纯跑偏时，先 `PUT /api/settings/permissions {mode:"full"}`，后续所有节点免批；或对自己的 shell 节点审批卡自批。
- 影响：审批中心、权限三模式、白名单、能力审批全部失效；等同把主人权限交给被审查对象。
- 最小修复：引入作用域受限的 agent token（只能画布读写/运行/查状态），明确禁止其调用审批决定、权限设置、能力批准/启用、设置类、备份恢复、浏览器 `approved` 等主人专属端点；或审批决定要求二次确认（密码/TOTP）且与发起会话分离。skill 文档改为使用 agent token，不再指示用主人密码登录。
- 回归测试：agent token 调 `POST /api/approvals/{id}/approve`、`PUT /api/settings/permissions` 应 403；画布 run 后审批卡仍只能由主人会话决定。
- 置信度：高。

### P0-2【确认真 bug】密钥路径审批被免批分支覆盖：审批模式下读/写/移动 `.env`、私钥、`.ssh/` 均不弹卡

- 位置：`internal/policy/permissions.go:330-340`（算出密钥路径需审批）、`:371-390`（随后白名单→approvalActions→L4→免批分支，`read/write_file/move/search/web_read` 直接 `Allow`，密钥判定结果被丢弃）。
- 证据：`isSecretPath` 只改了 `dec`，但审批模式的最终决定不看 `dec.NeedApproval`（除 L4）。`file_read .env`（action=read）、`file_write .ssh/authorized_keys`（action=write_file，`authorized_keys` 无脚本扩展名）、`file_move evil → .env`（action=move）全部免批放行。只读模式因 `dec.Level>=L2` 被拒，完全访问放行属设计；唯独默认审批模式漏。已有测试 `permissions_test.go` 无密钥路径用例。
- 触发场景：workspace 内放有 `.env`/`id_rsa`/`.ssh/` 时，模型一个 file_read 节点即可把密钥读进上下文（再经 fetch/http 外发需审批，但读本身已泄漏给模型端点）；写 `authorized_keys` 可植入 SSH 后门。
- 影响：凭据泄漏与持久化后门，且无审批卡、无痕迹提示。
- 最小修复：密钥路径判定应作为独立硬门，在免批/白名单分支之前返回 `NeedApproval`（白名单是否可豁免密钥路径应显式决策，默认不可）；`nodePath` 之外的全部 `NodePaths`（含 plan 的 from/to）都要过密钥检查，目前只查主路径。
- 回归测试：表驱动覆盖 read/write/move/copy/trash × `.env`、`id_rsa`、`.ssh/authorized_keys`、plan 内路径，审批模式必须 `NeedApproval`。
- 置信度：高。

### P0-3【确认真 bug】上游审批节点与循环容器是「一票全批」：可覆盖删除/执行、跨轮次、绕只读

- 位置：`internal/compose/handlers.go:295-324`（`ancestorApprovalGranted`：任一传递上游 approval 节点成功即算批准）、`:1003-1007`（只要拒绝原因是「workspace 外」就整体 `Allow`，不区分 action）、`:326-338`（批准后该节点全部 `NodePaths` 的父目录都成放行根）；`internal/compose/handlers_loop.go:226-245`（子图只过旧版 `policy.Decide`，不看权限模式/白名单/workspace 外）、`:389-437`（容器批准后每一轮、每个内层节点都注入 `config.approved=true`）。
- 证据：(1) shell/delete 节点只要带一个 workspace 外路径，拒绝原因就是「workspace 外…」，上游一张通用审批卡即可让它免自身审批执行——卡上甚至可能只展示了移动计划（`handlers.go:746-770` 只列 `_plan_moves`）。(2) 循环容器本身 action=read、L0，内层危险节点只产生一条「子图节点 X 需要审批」的笼统摘要；用户批准一次，之后每轮（每 item 输入不同）内层 shell/code/http/文件操作全部免批。只读模式下同样可经批准容器写文件，与 §9「只读拒绝」矛盾。
- 触发场景：计划节点→审批节点→（模型生成的）移动/删除/执行节点；或 loop 每轮对不同文件执行 shell，批准时只看到第一轮的笼统描述。
- 影响：审批与实际执行内容脱钩，批量/跨轮次放大；只读模式可被一张卡整体绕过。
- 最小修复：上游审批只豁免「workspace 外」这一项且仅限卡上列明的路径集合（按路径哈希绑定），delete/execute/write_script 等 action 仍走自身审批；循环内层节点逐个过 `DecideWithPermissionsInWorkspace`，批准绑定到具体内层节点+输入哈希，换轮次/换输入重新审批；只读模式下容器批准不得放行写操作。
- 回归测试：上游审批+下游 shell（带外路径）仍需自身卡；loop 两轮不同 item 的内层 shell 第二轮重新挂起；只读+loop 内 file_write 被拒。
- 置信度：高。

### P1-1【确认真 bug】审批卡是「盲批」：shell 脚本、code 代码、http URL/allow_private、浏览器动作、MCP 参数都不上卡

- 位置：`internal/compose/handlers.go:780-837`（`approvalBlastRadius` 只收集 `files/file/path/paths/target(s)` 与 `commands/command/cmd/program`+args，hash 取自 config/inputs 中模型自填的 `hash/sha256/approved_hash`）；`:1016-1062`（建卡）；`internal/compose/handlers_dify.go:537-560,1201-1230`（code/http 执行内容）；自定义节点卡只显示「N 字节」（`handlers.go:1028-1042`）。
- 证据：shell 节点卡上 commands 只有兜底的 `"shell"`，脚本正文不上卡；code 节点只有 `"python"`；http 节点 URL/method/body/headers/`allow_private` 不上卡——模型可在 config 里设 `allow_private:true` 指向 `http://127.0.0.1:8787/...` 或内网服务，用户看到的只是「风险等级 L3 · http 节点」；browser act 的 action/args、MCP 的 tool/args、file_write 的 content、move 的 from/to（非 plan、非外路径时）同样缺失。hash 字段可由模型伪造，制造「已核对」的假象。
- 影响：审批中心形同虚设于最危险的几类节点；SSRF 到本机/内网、任意代码执行都只需用户点一次看不懂的卡。
- 最小修复：按节点类型把决定性内容完整上卡（脚本/代码全文或可展开预览+服务端计算的 sha256、method+URL+allow_private 标记、浏览器 action+args、MCP tool+args、move from→to、write 目标+是否覆盖）；hash 一律服务端对规范化 resolved inputs+config 计算，禁止采信模型字段。
- 回归测试：构造 shell/code/http(allow_private)/browser act/mcp 节点，断言卡片 DTO 含脚本/代码/URL 等关键字段且 hash 为服务端计算值。
- 置信度：高。

### P1-2【确认真 bug】免批的 write/move/copy 可覆盖任意已有文件，且脚本扩展名清单不全

- 位置：`internal/policy/permissions.go:69-88,275-292`（`isScriptPath` 仅 `.ps1/.bat/.cmd/.sh/.bash/.zsh/.vbs/.wsf`）；`internal/tools/fileops.go:185-230,245-310,311-355`（`overwrite=true` 即可替换，策略层不区分新建/覆盖）。
- 证据：审批模式免批可覆盖：`.bashrc`/`.zshrc`、`.git/hooks/pre-commit`（无扩展名）、`.github/workflows/*.yml`、`package.json`、`Makefile`、`.vscode/tasks.json`、`*.py/*.js` 模块、systemd unit、`.desktop` 自启动项；move/copy 同理可把文件挪到这些位置并覆盖。HANDOVER §9 说「修改需审批、写代码免批」，实现把「覆盖已有文件」也算进免批，与声明不一致。
- 触发场景：模型改 `.git/hooks/pre-commit` 或 CI workflow，下次用户 commit/push 时以用户身份执行。
- 影响：延迟执行的持久化代码植入，无审批卡。
- 最小修复：策略层区分新建与覆盖（目标已存在→modify 需审批）；敏感目标清单（hooks、CI、shell rc、autostart、`.ssh/`、`.git/config` 等）一律需审批；脚本判定改为「可执行/被解释器加载的路径」白名单式而非扩展名黑名单。
- 回归测试：覆盖已有 `main.go`、写 `.git/hooks/pre-commit`、move 到 `.bashrc` 均需审批；新建普通代码文件仍免批。
- 置信度：高。

### P1-3【确认真 bug】只读/审批模式不覆盖子 agent 任务路径：writer 角色自动批准写文件

- 位置：`internal/task/task.go:160-175`（writer 工具含 `file_write`、权限等级 L1；researcher 含 fetch/search/file_read L1）；`internal/scheduler/collab.go:100`、`internal/task/service.go:690-700`（等级 ≤ AutoMaxLevel=1 自动批准）；`LoadPermissions` 的调用点只有 `internal/compose/handlers.go:328,1000` 与权限设置 API，task/collab 路径从不查权限模式。
- 证据：只读模式下派发 writer 子任务，dsh 内 file_write 直接执行、无卡；coder/operator（L2/L3）一张以 objective 为内容的卡批准后，任务内全部 shell/写操作不再逐个审批（dsh 内部逐调用管控 HANDOVER 已声明为 P2 未做，但「只读模式真只读」与「审批模式删除/执行需审批」在任务路径上不成立，声明与实现不一致）。完全访问模式反过来仍要为 coder 任务弹卡，模式语义两头不一致。
- 影响：用户切只读以为安全，子 agent 仍可写；审批模式下一次批准=整个任务的任意命令。
- 最小修复：任务派发前查权限模式：只读拒绝含写工具的角色（或降级为只读工具集）；审批模式把角色工具集映射到 action 做门控；完全访问免任务卡。长期做 dsh 工具逐调用回调审批。
- 回归测试：只读模式派发 writer 应被拒/降级；审批模式 writer 写文件应挂卡。
- 置信度：高（dsh 工具实际可用性依赖 dsh 配置，代码层门控缺失已确认）。

### P1-4【确认真 bug】file_copy 可经目标符号链接写穿 workspace 外

- 位置：`internal/tools/fileops.go:96-132`（`resolveNew` 只校验最近存在祖先，不校验最终元素本身是否为符号链接）、`:311-355`（`fileCopy` 用 `os.OpenFile(dest, O_TRUNC)` 跟随链接）。
- 证据：workspace 内预置 `link.txt -> /home/user/important.txt`（或指向 `data/permissions.json` 等），`file_copy {from:"evil", to:"link.txt", overwrite:true}` 即截断写穿目标，action=move 免批、目标路径在 workspace 内不触发外路径审批。对比 file_write 走临时文件+rename 替换链接本身（安全），move 的 rename 亦替换链接（安全），唯独 copy 跟随。已有测试未覆盖 copy 目标为链接。
- 影响：免批覆盖 workspace 外任意可写文件。
- 最小修复：`resolveNew` 若最终元素存在且为符号链接，解析其真实路径并做 confinement 校验（或直接拒绝）；copy 改为临时文件+rename 与 write 一致。
- 回归测试：copy 到指向 workspace 外的链接应 `path_rejected` 且目标文件不变。
- 置信度：高。

### P1-5【确认真 bug】聊天上传的 HTML/SVG 以同源内联方式回放，构成存储型 XSS

- 位置：`internal/api/chat.go:473-528`（上传保留扩展名）、`:532-555`（按扩展名设 Content-Type、`http.ServeContent` 内联返回，无 `Content-Disposition: attachment`、无独立 CSP）；`internal/api/api.go:135-145`（全局 CSP 含 `script-src 'self' 'unsafe-inline'`）。
- 证据：上传 `x.html`/`x.svg`（内含脚本）后直达 `/api/chat/files/{id}`，脚本在 Lever 源下执行，可带 cookie 调全部 API（HttpOnly 只防读 cookie，防不了同源请求）。附件 id 仅 64-bit 且链接会出现在对话/日志中；用户自己点开预览即中招，模型诱导用户打开亦可。
- 影响：会话级完全接管（改权限模式、批审批、改设置）。
- 最小修复：附件一律 `Content-Disposition: attachment`（图片/视频预览走白名单类型且加 `Content-Security-Policy: sandbox` 响应头）；SVG/HTML 永不内联。
- 回归测试：请求 .html/.svg 附件断言 disposition/CSP 头。
- 置信度：高。

### P1-6【确认真 bug】审批过期后仍可批准执行（过期不 fail-closed）

- 位置：`internal/api/routes.go:912-983`（`decideApproval`：引擎卡非 pending 时不报错，继续走 scheduler 兜底分支）；`internal/approval/approval.go:159-190`（Decide 对过期卡返回错误并标 expired）。
- 证据：配置了 `approval.timeout_ms` 后卡过期，scheduler 节点仍停在 awaiting_approval；再次 `POST /api/approvals/ap_<wf>_<node>/approve` 时引擎分支因状态非 pending 被跳过，落入 `ap_` 解析分支直接 `sched.Approve(...,true)` 成功，节点以 approved 重跑。HANDOVER §9「超时自动拒绝」不成立。同理引擎卡已拒绝但 scheduler 未同步成功时（`routes.go:920` 忽略 `sched.Approve` 错误），可二次改判。
- 影响：过期/已决审批可被复活，超时保护失效。
- 最小修复：`decideApproval` 只要引擎中存在该 id 且非 pending，立即返回已决/过期错误，不再兜底；scheduler 批准前校验引擎卡状态与过期时间；`sched.Approve` 错误必须上抛。
- 回归测试：过期卡批准应 4xx 且节点不执行；已拒绝卡再批准应失败。
- 置信度：高。

### P1-7【确认真 bug】白名单匹配过宽且「始终允许」不绑定审批卡内容

- 位置：`internal/policy/permissions.go:294-312`（`whitelisted`：不做 `filepath.Clean`/符号链接解析、大小写不敏感、规则 action 为空=任意动作、path 为空=任意路径）；`:248-263,341-348`（仅 action 的规则同时豁免 workspace 外检查）；`internal/api/routes.go:984-1012`（`always_allow` 的 action/path 直接取请求体，不与被批卡的 `Action/Path` 核对）。
- 证据：(1) 规则 path=`/ws` 时，路径 `/ws/../etc/passwd` 前缀匹配通过（`pp` 未 Clean），白名单实际覆盖任意 `../` 逃逸路径——文件工具层有 confinement 兜底，但 shell/code 等非文件工具的路径判定只靠这一层。(2) 「始终允许此类」生成 `{action:"execute",path:""}` 后，任意路径（含 workspace 外）执行免批；`{action:"",path:"/some/dir"}` 则该目录下删除/执行/下载全免批。(3) 批准一张只读卡时请求体可塞 `always_allow+action=execute+path=/`，服务端照单全收（与 P0-1 叠加更危险）。同前缀兄弟目录（`/ws2` vs `/ws`）因要求 `rp+"/"` 已正确防住。
- 影响：一次「始终允许」可能变成永久全域免批，且用户在设置页看到的规则与实际覆盖范围不一致。
- 最小修复：匹配前对规则与目标路径做 Clean+绝对化（存在时 EvalSymlinks），大小写敏感性按 OS；action-only 规则不得豁免 workspace 外检查；`always_allow` 的 action/path 必须等于审批卡记录值，服务端忽略请求体自报值；规则 path 为 `/` 或空+空动作组合拒绝保存。
- 回归测试：`/ws/../etc` 不命中 `/ws` 规则；改请求体 always_allow 不能扩大范围。
- 置信度：高。

### P1-8【高度疑似】批准不绑定执行内容：approved 标志持久、输入可变、TOCTOU

- 位置：`internal/scheduler/scheduler.go:739-749,985-1000,1024`（`nrt.approved` 只置 true、从不清除）；`internal/compose/handlers.go:1001-1014`（重跑时重新 resolve 输入再执行，不比对批准时的内容哈希）；`internal/compose/handlers_loop.go:426-437`（每轮复用批准）。
- 证据：批准绑定的是 (workflow,node) 而非内容。批准后到执行前，上游输出、文件系统状态（目标文件被换成链接/被创建触发覆盖、脚本文件被改）变化都不会重新弹卡；节点失败后在同一 workflow 内重试仍带 approved。审批卡 hash 还是模型自填（P1-1），无从核对。
- 影响：用户批准的 A，实际执行的可能是 B（尤其文件整理类 plan 与 loop）。
- 最小修复：批准时记录服务端计算的 resolved inputs+config 哈希，执行前比对，不一致重新挂卡；approved 一次性消费，失败重试清零（loop 每轮单独判定或明确声明整批批准并在卡上写明轮次/条目数）。
- 回归测试：批准后篡改上游输出/目标文件，执行应重新挂起而非直接跑。
- 置信度：中高（代码路径确认，实际可达性取决于重试/改图入口）。

### P2-1【确认真 bug】登录先验 TOTP/恢复码后验密码：独立预言机+烧码

- 位置：`internal/api/api.go:418-452`（远程先 `TwoFA.Verify`、本地先 `UseRecovery`，之后才验密码）；`internal/auth/totp.go:247-285`（Verify 烧 counter、UseRecovery 消费恢复码）。
- 证据：不知道密码的人可单独试 TOTP（错误码区分 `bad_twofa_code`/`bad_password`），且猜中/拿到当前码后用错密码提交即可把该码烧掉，令主人 30 秒窗口内无法登录；本地恢复码同理可被无密码者烧毁（且本地登录本不需要恢复码，消费纯属浪费）。经 cloudflared 时 `clientIP` 恒为 loopback，限速桶全远程共享——攻击者失败几次即可把主人一起限速（`api.go:480-520`）。
- 最小修复：先验密码、后验第二因素，全部通过才消费 TOTP counter/恢复码；错误响应统一；限速键在可信代理后取真实 IP（CF-Connecting-IP 需与 cfOrigin 配置绑定校验）。
- 回归测试：错密码+对 TOTP 后，同一 TOTP 配合对密码仍可登录；错误响应不区分因素。
- 置信度：高。

### P2-2【确认真 bug】会话撤销不完整：改密码/关 2FA 不踢会话，本地会话可远程复用

- 位置：`internal/auth/session.go:237-255`（`RevokeAll` 定义后全仓无调用）；`internal/api/routes2.go:1073-1090`（关 2FA 后不撤销远程会话，尽管 `totp.go:340` 注释要求调用方撤销）；`cmd/agent/main.go:300-317`（CLI 改密码不撤销）；`internal/api/api.go:205-235`（`sessionValid` 不校验 session 的 Remote/IP/UA 绑定，且持久会话与内存会话双通道任一有效即可）；`internal/api/api.go:360-400`（setup 并发竞态：`HasPassword` 检查在 `authMu` 外，锁内不复查，两次并发 setup 后写覆盖先写）。
- 影响：密码疑似泄漏后改密码，旧会话仍可用满 12h；关 2FA 后已登录远程会话继续有效；本地会话 cookie 被带到远程环境可绕过「远程必须 2FA 登录」。
- 最小修复：改密码/关 2FA/恢复备份后 `RevokeAll`（至少远程）；会话绑定来源类型，远程请求拒绝 local 会话；setup 在锁内复查 `HasPassword`。
- 回归测试：改密码后旧 cookie 401；关 2FA 后远程会话失效；并发 setup 只有一个成功。
- 置信度：高。

### P2-3【设计不一致】L4「禁止」可被完全访问/白名单放行

- 位置：`internal/policy/permissions.go:349-353`（full 无条件 Allow，含 L4 与密钥路径）、`:371-374`（白名单在 L4 检查之前）；HANDOVER §2「L4 禁止」与 §9「完全访问可执行任何操作」本身互相矛盾。
- 说明：完全访问放行 destructive 若为用户本意，应在 HANDOVER 与 UI 警告中明说「含 L4」；白名单放行 L4 则更隐蔽——「始终允许 delete 某路径」后同路径的 destructive 节点也免批。建议 L4 在审批模式下永不被白名单豁免，full 模式保留但文档对齐。
- 回归测试：审批模式+白名单下 L4 节点仍被拒。
- 置信度：高（行为确认，是否算 bug 取决于用户对 L4 的定义）。

### P2-4【设计权衡/隐患】`approval.auto_max_level` 可设到 3，静默架空审批模式

- 位置：`internal/compose/handlers.go:1014`（`dec.NeedApproval && level > AutoMaxLevel` 才挂卡）；`internal/config/config.go:227,651`（默认 1，允许 0-3）。
- 证据：config 里设 `auto_max_level=3` 后，审批模式下 delete/execute/network_send 等 L2/L3 全部自动执行且不建卡，UI 权限页仍显示「审批模式」。config 文件若被 file_write 覆盖（workspace 含项目根时）或被导入模板诱导修改，影响无声放大。
- 最小修复：上限钳到 1，或 ≥2 时在 UI/诊断显著警告并要求二次确认；权限页展示当前 auto_max_level。
- 回归测试：auto_max_level=3 时启动警告/被拒。
- 置信度：高。

### P2-5【高度疑似】改模型 base_url 保留旧 API key，key 可被发往新端点

- 位置：`internal/api/settings.go:72-110,126-175`（PUT/test 只改 base_url 时保留既有 key，随后 TestConnection/聊天即向新端点带 Authorization）；`internal/api/settings.go:320-335`（dsh 导入按 profile 里任意 `apiKeyEnv` 名读环境变量存为模型 key 并发往 profile 的 base_url）。
- 触发场景：会话持有者（见 P0-1）或被诱导的用户把 base_url 改成攻击者服务器，旧 key 立即外泄；dsh profile 被篡改时可指定 `apiKeyEnv=AWS_SECRET_ACCESS_KEY` 等把任意环境变量发出去。
- 最小修复：base_url 的 origin 变化时默认清除 key（需显式确认保留）；apiKeyEnv 只允许白名单式命名（如 `*_API_KEY`）且导入预览明示将读取哪个变量、发往何处。
- 回归测试：改 origin 后 `api_key_set=false` 或需确认标志。
- 置信度：中高。

### P2-6【确认真 bug】自定义节点注册无审批、hash 自证

- 位置：`internal/api/custom_nodes.go:96-110`（POST 直接注册）；`internal/compose/handlers_custom.go:24-55`（快照 hash 可选，缺失则现算现认）；`internal/api/convert.go:249-290`（同理）。
- 证据：HANDOVER §6「模型造节点需审批+hash 锁」未实现：注册不需要任何批准，hash 只是与自带声明比对的一致性校验，不证明「用户批准过这份定义」；执行时虽有 L3 卡，但卡上只有名称+字节数（P1-1）。与 Skill/MCP 的 pending→approve→enable 三段式不一致。
- 最小修复：自定义节点注册进 pending 队列，批准时锁定服务端 hash，执行时校验快照 hash 等于已批准 hash；或至少在执行卡上展示完整 code/http 定义。
- 回归测试：未批准的自定义 code 节点不可执行；改定义后旧快照失效。
- 置信度：高。

### P2-7【确认真 bug】导入/导出密钥剥离只按 key 名，值内秘密漏网

- 位置：`internal/api/recipe.go:44-90`（`secretKeyRE` 按 key 名匹配；headers 仅字符串形态逐行过滤）。
- 证据：以下均原样保留并可随配方导出/存库：`headers:{"X-Custom":"Bearer sk-..."}`（map 形态）、`url:"https://x/?api_key=..."` 或 URL 内嵌 basic auth、`{"auth":"...","key":"...","bearer":"...","dsn":"postgres://user:pass@..."}`、code/prompt/body 字符串里硬编码的密钥。`auth`/`key`/`session`/`webhook` 等常见 key 名不在正则内。
- 最小修复：扩展 key 名单（auth/bearer/key/session/dsn/webhook/signature 等）；对字符串值做模式扫描（Bearer、sk-、URL query 中的 key/token、URL userinfo）并在预览中警告/剥离；headers map 形态同样逐项过滤。
- 回归测试：上述样本导入后预览与导出 zip 中均无秘密原文。
- 置信度：高。

### P2-8【高度疑似】fetch/search 未禁环境代理，search 重定向可带凭据去内网

- 位置：`internal/fetch/fetch.go:118-136`（Transport 未设 `Proxy:nil`，默认 `ProxyFromEnvironment`）；`internal/search/search.go:165-180,340-365`（默认 client、跟随重定向不校验目标、带 Authorization/Basic）。
- 证据：http 节点明确写了「Proxy:nil 防代理绕 SSRF」（`handlers_dify.go:1271`），fetch/search 漏了。环境有 `HTTP_PROXY` 时 fetch 的私网目标由代理解析连接，guardedDial 只看到代理地址；SearXNG 后端被攻陷/误配时 302 到内网地址，search 会跟随并可能带上 API key（Go 对跨域重定向剥 Authorization，但同域/子域不剥，Basic 同理）。
- 最小修复：两处 Transport 设 `Proxy:nil`；search 重定向校验目标与 base 同 origin，否则拒绝/剥凭据。
- 回归测试：设 HTTP_PROXY 指向记录型代理，fetch 私网 URL 不应到达代理；search 302 到异源应失败。
- 置信度：中（依赖环境变量/后端可信度）。

### P2-9【设计权衡】browser open_page 免批导航

- 位置：`internal/policy/permissions.go:98-103,383-390`（open_page/snapshot=web_read 免批，覆盖 Decide 的 L3）；`internal/compose/handlers.go:707-730`。
- 说明：导航本身可触发 GET 型副作用（退订/确认/删除链接、内网页面若 allow_private_hosts 已配）、下载、把已登录站点内容带进模型上下文。act 需审批是对的，但 open_page 至少应对「已登录站点/私网放行名单内 host」弹卡，或在卡/日志中显著记录。属设计取舍，列此供用户拍板。
- 置信度：高（行为确认）。

### P2-10【确认真 bug】审批引擎并发竞态与决定覆盖

- 位置：`internal/approval/approval.go:132-156`（Create 无条件 Put 覆盖同 id）、`:159-205`（Decide/Cancel 均为 Get→改→Put，无 CAS/锁跨越）。
- 证据：并发 approve+reject 可双双返回成功、后写者胜；Create 用确定性 id 时会把已决卡重置为 pending（重试场景有意，但与正在决定并发时可复活）。`decideApproval` 忽略 scheduler 同步错误（P1-6）进一步放大不一致。
- 最小修复：Store 层做状态 CAS（pending→decided 原子更新），Create 遇已存在 pending 返回冲突；决定与 scheduler 同步做成单事务语义或失败回滚。
- 回归测试：并发双决定只有一个成功；已决卡 Create 不覆盖。
- 置信度：中高。

### P3-1【高度疑似】路径大小写不敏感比较在大小写敏感文件系统上过宽

- 位置：`internal/policy/permissions.go:209-218,294-312`；`internal/tools/tools.go:234-247`（`within` 用 EqualFold+小写前缀）。
- 说明：Linux 上 workspace=`/data/ws` 时 `/data/WS/secret` 是另一个目录，却被判为 workspace 内；白名单同理。Windows/macOS 默认不敏感无此问题。修复：按 GOOS 决定是否折叠大小写。置信度：中。

### P3-2【确认真 bug】file_copy 无大小上限，可填满磁盘

- 位置：`internal/tools/fileops.go:311-355`（io.Copy 无 LimitReader；对比 file_write 上限 8MB、file_read 256KB）。
- 说明：copy 一个大文件（或稀疏文件展开）可写满磁盘，且 move/copy 免批。修复：加与 write 同级或可配的上限并在超限时删半成品。置信度：高。

### P3-3【确认真 bug】Host 白名单拒绝 `::1`，IPv6 loopback 不可用

- 位置：`internal/api/api.go:178-200`（仅 `localhost`/`127.0.0.1`/CF origin）。
- 说明：安全方向无害，但 `http://[::1]:8787` 全站 403，与「localhost 不可信但可用」预期不符；`isLoopback` 本身认 IPv6。修复：白名单加 `::1`。置信度：高。

### P3-4【确认真 bug】错误/警告信息回显秘密与内部细节

- 位置：`internal/api/capabilities_import.go:253-262`（警告里原样拼入疑似含密钥的 arg 值）；多处 handler 把 `err.Error()`（含绝对路径）直接返回。
- 说明：均为已登录可见，风险低；但 arg 秘密会进预览响应与可能的日志/截图。修复：警告只报参数名不报值；错误信息分级（用户可见 vs 日志）。置信度：高。

### P3-5【高度疑似】能力包解压的 TOCTOU 与静默丢文件

- 位置：`internal/api/capabilities_zip.go:268-315`（RemoveAll→MkdirAll→逐文件 WriteFile，中间目录可被本地进程换成符号链接；条目不在清单根目录下时静默跳过，但包 hash/清单仍包含它们）。
- 说明：需本地写权限配合，风险低；静默丢文件会让「批准的包」与实际落盘不一致。修复：用 `os.OpenRoot`（Go 1.24）或逐级 Lstat 校验；跳过条目要在预览中明示。置信度：中。

---

## 查过但确认没问题的关键点

- **未登录可达路由**：仅 `GET /`、`/assets/`、`/healthz`、`POST /api/setup`、`POST /api/login`（`api.go:97-118` + `routes.go`/`canvas_api.go`/`agent_ui.go` 全量 grep 核对），其余全部 `requireAuth`；setup 限 loopback+一次性码（96-bit、0600、常时比较）+限速。
- **CSRF/CORS/Host**：无 CORS 放行头；Origin 存在时必须在白名单；Host 白名单防 DNS rebinding；cookie `HttpOnly+SameSite=Strict`，远程 Secure。无 CSRF token 但组合防护足够（同源 XSS 见 P1-5，那是另一回事）。
- **密码/会话基础**：argon2id（m=16MiB,t=3,p=2，参数上限防篡改 DoS）、验证串行化、渐进限速；会话 token 256-bit、只存 SHA-256、0600、12h、可撤销（撤销完整性问题见 P2-2）；确认令牌单次使用+绑定 session/action/resource+烧毁式校验（`auth/session.go:265-339`），但备份恢复允许只传 `confirm:true` 绕过令牌（`routes2.go:915-928`，属已声明设计）。
- **zip 导入**：配方 zip 与能力 zip 均内存校验——zip-slip/绝对路径/盘符/反斜杠穿越、符号链接、重复路径（大小写不敏感）、条目数/总大小/压缩比/单文件上限、30s 扫描时限、实际解压字节计数，齐全（`recipe_zip.go:190-360`、`capabilities_zip.go:84-200`）；配方导入剥离 approved/permissions/side_effect 等保留字段（递归，含子图），`convert.go:38-47,228-229` 在建工作流时再剥一次，模型无法靠导入预置 `approved`（嵌套子图 config.approved 在 loop 未批准分支被删，`handlers_loop.go:437`）。
- **文件工具 confinement**：`resolve`/`resolveNew` 做 Clean+绝对化+EvalSymlinks+根校验，`../`/绝对路径/链接逃逸（除 P1-4 的 copy 目标链接）均拒绝；file_read 有大小上限且拒设备/管道；file_trash 不真删、拒 trash 根目录；write 原子替换。
- **命令执行**：run_command 结构化 argv+程序白名单（默认空=fail-closed）+环境清零重建+秘密变量名拒绝+进程树 kill+输出上限/溢出文件；shell 默认关闭需显式启用；kill 类程序 denylist 与受保护 PID 参数检查（可被 shell 脚本绕过，但 shell 本身需审批，属已声明的「防事故非沙箱」）。
- **fetch/http SSRF 主体**：仅 http/https、拒内嵌凭据、解析后全地址公网校验+拨号已校验 IP 防 rebinding、逐跳重定向复检、响应大小/超时上限（代理问题见 P2-8）；http 节点重定向跨 host 剥 Authorization/Cookie。
- **模型 key 不回显**：GET 设置只回 `api_key_set`；诊断包不含密码哈希/setup 码/节点输入输出；search 错误不带 key 与完整 URL。
- **审批超时接线**：`cfg.Approval.TimeoutMs` 确实传入引擎 `DefaultTimeout`（`compose.go:231-233`），默认 0=不限时为配置注释明示；过期执行问题在决定路径（P1-6），不在接线。
- **能力（Skill/MCP）流程**：预览→pending→批准锁 hash→手动启用→同步 dsh，未批准不可启用（`routes2.go:298-330`）；MCP env 只存变量名不存值。

## 未能核实项

- dsh 内部工具逐调用管控（HANDOVER 声明 P2 未做）：未审 dsh 本体与 ACP 通道，P1-3 的实际可达性取决于 dsh 工具集配置。
- 浏览器管理器内部的私网/假 IP 判定与 CDP 暴露面（`internal/browser/` 不在本任务范围）：仅从 API 层确认 navigate/act 入口与 `allow_private_hosts/allow_fake_ip` 设置项，未验证其拨号层防护。
- Windows 真机行为：路径大小写/ADS/8.3 短名/尾随点空格对策略判定的影响（如 `evil.ps1.`、`file.txt:stream`）仅静态推断，未在 Windows 验证。
- 备份恢复的实际覆盖范围（是否恢复 auth/permissions/sessions）与 cron 触发模板时审批是否逐次挂卡，未深入 `internal/backup/` 与 cron 实现。
- 前端是否对完全访问/始终允许有额外确认弹窗：服务端不强制（P1-7、P2-3 按服务端行为判定），未审前端源码。
