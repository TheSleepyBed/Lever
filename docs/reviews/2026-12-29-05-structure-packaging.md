# Lever 审查报告 05：项目结构 / 打包 / 文档一致性

> 审查日期：2026-12-29。审查方式：只读（find/du/rg/python 校验 JSON 与键表），未跑构建、未移动/删除任何文件。
> 基准：`HANDOVER.md` 全文（尤其 §3 目录地图、§4 构建打包、§12 相关文件）。
> 结论速览：**P0 ×0、P1 ×4、P2 ×9、P3 ×5**。源码分层本身合理，主要风险在「打包靠手工排除清单、无脚本兜底」「CI release 包与交付包规格两套标准」「个别模板违反开箱规则」。

---

## 1. 审查范围与方法

- 全树盘点：`find`/`du` 统计顶层目录体积与文件数；对照 `.gitignore` 与 HANDOVER §4 打包排除清单。
- `templates/*.json` 13 个逐个用 python 校验：JSON 合法性、节点 type/preset 对照 `internal/workflow/workflow.go` 的 `knownPresets` 注册表、role 闭集、goal 长度、timeout 上限、edges 与 depends_on 一致性、`{{param.x}}` 定义/使用对齐、节点引用完整性；外部能力依赖对照内置 skill 注册（`internal/compose/builtin_skills.go`）与默认配置。
- `API.md` / `workflow_api_skill.md` / `skills/workflow-api/SKILL.md` 端点抽查对照 `internal/api/*.go` 全部 144 条 `HandleFunc` 路由注册。
- `config.example.toml` / `configs/default.toml` 键表与 `internal/config/config.go` 的 `setters()` 键表做集合 diff，并比对三方默认值（两文件 + 代码 `Default()`）。
- README 双语 / RELEASE_NOTES / frontend README 版本与功能宣称对照代码现状；全树 grep `private-agent` 旧名残留。
- `start-lever.bat/.sh`、`.github/workflows/release.yml`、`go.mod`、vite 构建产物路径逐项核对。
- 测试覆盖按包统计源文件/测试文件/行数。

全树规模：4092 个文件，其中 `frontend-src/node_modules/` 占绝大部分；排除 node_modules/data/screenshots 后源码树 439 个文件（Go 202、md 35、json 17）。本地目录不是 git 仓库（无 `.git/`），GitHub 同步靠外部快照机制——这意味着 `.gitignore` 在本地并不实际拦截任何东西，打包排除完全靠人/agent 手工执行清单。

---

## 2. 文件存放总评

### 2.1 合理的部分（保留）

| 路径 | 评价 |
|---|---|
| `cmd/agent/`、`internal/`（31 个包） | 标准 Go 分层，HANDOVER §3 目录地图与实际目录逐一对应，无地图外野包 |
| `frontend-src/` → `frontend/dist` → `//go:embed` | vite.config.js 的 outDir `../frontend/dist` 与 `frontend/frontend.go` embed 路径对齐；dist 时间戳（12-28 18:28）晚于 App.vue/Canvas.vue 修改，当前不 stale |
| `templates/*.json` + `templates.go` embed | 模板随二进制出厂，另可被 exe 旁目录覆盖，设计自洽 |
| `skills/workflow-api/`、`dsh/`、`deploy/`、`mcp-servers/collaboration/` | 职责清晰；dsh 固定版 0.3.0-rc.5 在 package.json/config 代码/HANDOVER 三处一致 |
| `docs/fixes/` 13 份修复报告 | 符合用户「每次修复留报告随包交付」规则 |
| `configs/roles.yaml` | 真被读：`internal/daemon/core.go` 按 `configs/roles.yaml` → data 目录顺序发现，缺失用内置默认；测试也读它 |
| 旧名清理 | `private-agent` 全树仅剩 4 处：watchdog 保护名单（故意保留，HANDOVER §9 已说明）+ 其测试、RELEASE_NOTES/HANDOVER 的改名说明。无应改未改 |

### 2.2 不合理的部分（详见发现清单）

| 路径 | 问题 | 体积 |
|---|---|---|
| `data/` | 运行时数据在源码树内，含 `setup-code.txt`（一次性初始化码，秘密类）、`state.db` 及两份备份副本、`agent.log`、dsh-home | 564K |
| `frontend-src/node_modules/` | 依赖残留在树内（.gitignore 已排除，但打包靠手工） | 81M |
| `screenshots/` + `screenshots-v2/` | 62 张测试截图在树内，**.gitignore 未排除**，HANDOVER 只说不进交付包 | 2.2M + 18M |
| `lever-linux` + `lever-windows.exe` | 双平台二进制同放根目录（.gitignore 已排除；打包须手工剔除另一平台） | 15M + 16M |
| `frontend/dist/` | 构建产物在树内且 .gitignore 未排除——事实上是 CI 不构建前端、靠提交 dist 的隐含约定，但无任何文档写明 | 1.3M |
| skill 三副本 | `workflow_api_skill.md`、`skills/workflow-api/SKILL.md`、`internal/builtinskill/workflow_api_skill.md` 内容 md5 完全相同，三处手工同步 | 各 4.5K |
| 根目录过期契约 | `CONTRACT.md`、`BUILD-CONTRACT.md` 为 12-27 并行开发期契约，节点类型只列 10 类，与现状 28/29 类脱节，无「历史文档」标记 | — |
| `docs/TODO-user.md` | 2 行，事项（Skills-MCP 导入/开关、项目名）均已完成，属已过期待办 | — |

---

## 3. 发现清单（按严重度）

### P1

#### F-01【确认】无打包脚本，排除清单靠手工；秘密文件就在源码树内
- 证据：全树无 Makefile/打包脚本（`find` 无 pack/build 脚本，HANDOVER §4 只有文字清单）；`data/setup-code.txt`（秘密类型：一次性初始化码，未抄录值）、`data/state.db`、`data/backups/*/files/state.db`×2、`data/agent.log` 均在树内；本地无 `.git/`，`.gitignore` 不实际拦截。
- 影响：一次手工 zip 漏排除 = 初始化码+全部状态库随包外发（P0 级事故），或 node_modules（81M）+截图（20M）+双二进制把包撑爆。HANDOVER §4 的「打包后验」是事后检查，没有事前强制。
- 建议：写一个打包脚本（PowerShell 纯 ASCII + sh 双版或 Go 小工具）把排除清单代码化，脚本内断言：无 `data/`、无 `node_modules`、无 `screenshots*`、只含目标平台二进制、顶层 `Lever/`、文件名带版本号；打包后自动验 zip 清单。置信度：高。

#### F-02【确认】`.github/workflows/release.yml` 产出的包与交付规格是两套标准
- 证据：release.yml 打出的 zip 名为 `lever-windows.zip`/`lever-linux.zip`（无版本号，违反 HANDOVER §4「包文件名必须带版本号」硬规则）；zip 内无顶层 `Lever/` 文件夹；内容只有二进制+config.example+双 README+`templates/`（含 `templates.go` 源码文件），**缺** `start-lever.bat/.sh`（自愈启动器）、`configs/roles.yaml`、`skills/`、`API.md`、`HANDOVER.md`、`docs/`、`dsh/`；workflow 不跑 `npm run build`，前端靠仓库里提交的 `frontend/dist`，源码改了忘提交 dist 就会发旧 UI 且无任何校验；`workflow_dispatch` 默认 tag `v2.0.0`、`frontend-src/package.json` version `2.0.0`，与当前 v0.26 版本线脱节；setup-go 1.24 与 go.mod 1.23 不一致（能编，但口径漂移）。
- 影响：用户按 HANDOVER §13 手动 draft 或点 Actions 发的 Release 包，用户解压后没有启动器、没有 agent API 文档、文件名还会触发聊天附件「找不到」问题；与本地手工双包内容完全不同，排障时无法判断对方拿的是哪种包。
- 建议：二选一并写进 HANDOVER——(a) 把 release.yml 改到与交付包同规格（版本化文件名、顶层 Lever/、补齐文件、CI 内构建前端或校验 dist 与 src 同步）；(b) 明确 release.yml 只是瘦包且改名区分。置信度：高。

#### F-03【确认】4/13 模板引用非自带能力，违反开箱规则；其中 2 个未在描述中披露
- 证据：内置 skill 只有 `workflow-api`（`internal/compose/builtin_skills.go` 只注册这一个，`skills/` 下也只有它）。
  - `templates/video-analysis.json`：skill 节点 preset=`video-understanding`，该技能**不随包出厂**，新用户必缺；描述只说「用视频理解技能」，未声明需自备。
  - `templates/research.json`：search 节点依赖 SearXNG，而默认 `[search] mode="off"`（fail-closed），新用户直跑必在第一步 `search_off` 失败；描述未提需先部署/开启搜索。
  - `templates/folder-video-summary.json`、`folder-video-tag.json`：需 dsh + video-understanding 或 ffmpeg，描述已披露（有 ffmpeg 兜底话术），但仍非开箱即跑。
  - `templates/loop-dispatch-demo.json`：需 dsh，描述已披露。
- 影响：与用户 2026-12-27 开箱规则（模板只引用自带能力）直接冲突；HANDOVER §6 称「缺失能力汇总报错」，但画布 problems 校验（`internal/api/canvas_api.go`）只查 missing_param，不查 skill/search/dsh 能力缺失，用户要跑起来才在节点上吃失败。
- 建议：给模板加机器可读的 `requires` 字段（skill/search/dsh），载入时汇总提示+运行拦截；或把 video-analysis/research 移到「需额外能力」分组并在描述首句声明。置信度：高（能力缺失部分）；problems 不查能力为代码抽查结论，置信度中高。

#### F-04【确认】`scheduled-patrol` 模板的 `interval_minutes` 是死参数
- 证据：`templates/scheduled-patrol.json` 把 `{{param.interval_minutes}}` 填进 fetch 节点 `config.interval_minutes`，但全仓 Go 代码无任何地方读节点 config 的 `interval_minutes`（grep 仅命中测试对模板实例化的类型断言）；模板内也没有 schedule/timer 节点。描述宣称「按间隔抓取…调度由定时器触发本模板」，实际填了间隔也不会重复执行，跑一次就结束。
- 影响：真 bug（结构层）：用户设 60 分钟以为在巡检，实际只查一次且无任何报错，属静默失效。
- 建议：模板加 schedule 节点或改为由 cron 任务引用模板并在描述中说明；删掉死参数或接通读取。置信度：高。

### P2

#### F-05【确认】`.gitignore` 与排除清单不一致，多处缺口
- 证据：现 .gitignore 只有 `.gocache/ .gopath/ frontend-src/node_modules/ data/ *.log lever-linux lever-windows.exe agent-linux agent-windows.exe tmp/`。缺：`screenshots/`、`screenshots-v2/`（HANDOVER 说不进包，但 git 层不拦，推 GitHub 时会把 20M 截图推上去）；`config.toml`（用户按 README 复制 example 改的真配置，可能含 proxy_url 凭据、telegram_chat_id，误提交即泄漏）；`workspace/`（默认 workspace_dir，在树内运行时生成）；`.env`（`deploy/searxng/.env.example` 引导用户 `cp .env.example .env` 填随机密钥，.env 不在 ignore 里，误提交即泄漏部署密钥）；`*.zip`、`dist/`。
- 建议：补齐上述条目；`frontend/dist` 是否入库单独决策并写明（见 F-02）。置信度：高。

#### F-06【确认】配置默认值三方漂移；config.example 缺 16 个键
- 证据：键表 diff 结果——两份 toml 的键都在代码 `setters()` 内（无「写了没人读」）；`configs/default.toml` 71 键与代码全对齐；`config.example.toml` 55 键，缺整个 `[approval]` 段（3 键）、`dsh` 的 version/home/profile/provider/api_key_env/context_window/collab_command（7 键）、`limits` 的 lease/heartbeat/task_timeout/max_queue/tool_call（5 键）、`browser.extra_args`。
- 默认值不一致（example / default.toml / 代码 Default()）：`model.max_output_tokens` 0 / **2000** / 0——default.toml 的 2000 与「max_tokens 不要限制」硬规则相悖，用户若照 default.toml 抄会把长生成截断；`model.request_timeout_ms` 0 / 300000 / 0；`model.max_input_tokens` 6000 / 8192 / 8192；`limits.normal_task_hard_mb` 400 / 512 / 512；`search.timeout_ms` 两文件 8000 vs 代码 10000；`search.max_results` 两文件 8 vs 代码 10；`model.provider` example 写 `openai_compatible`，其余两处 `openai-compatible`（该值仅展示/透传，未发现分支判断，暂无功能影响）。
- 影响：README.zh-CN 让用户「完整键说明见 configs/default.toml」，而 default.toml 恰是带截断风险的那份；example 缺 approval 段，用户无从知道审批超时/等级可调。
- 建议：以代码 Default() 为唯一真相源生成/校验两份 toml，加一个测试断言 example/default 与 Default() 关键键一致；example 补齐 approval 段或注明见 default。置信度：高。

#### F-07【确认】README 双语与现状多处不一致
- 证据：README.md 当前版本 v0.26，README.zh-CN.md 仍 v0.25；zh 称「模板库 12 个模板」，实际 13 个；README.md 称 Releases 包名为 `lever-windows.zip`/`lever-linux.zip`（无版本号，与 RELEASE_NOTES 的 v0.26 带版本名、HANDOVER 硬规则矛盾）；README.md 称 Build 需 Go 1.24+，go.mod 写 1.23、HANDOVER 写「以能编过为准」——三处口径不一，新贡献者无所适从。
- 建议：发版 checklist 里加双语 README 同步项；Go 版本统一以 go.mod 为准。置信度：高。

#### F-08【确认】workflow-api skill 三副本手工同步，无防漂移机制
- 证据：`workflow_api_skill.md`（根，人读版）、`skills/workflow-api/SKILL.md`（随包）、`internal/builtinskill/workflow_api_skill.md`（embed 进二进制，运行时真正注册的是这份）三文件 md5 相同。改任何一处忘改另两处，二进制内技能与随包文档即分叉，且无测试/脚本校验一致性。HANDOVER §3 把根目录那份描述为「同上的人读版」，但没说谁是源头。
- 建议：定一份为源头（如 skills/ 下），其余由脚本/构建同步，或加测试断言三文件哈希一致。置信度：高。

#### F-09【确认】API.md 缺 v0.23 导出多选端点，覆盖面无声明
- 证据：`POST /api/recipes/export-zip` 已注册（`internal/api/routes.go:48`）且为 v0.23 主打功能，但 API.md、workflow_api_skill.md 均未收录；API.md 自称「接口汇总」，实际只覆盖画布/agent-ui/自定义节点/zip 导入/配方/工作流子集（全仓 144 条路由，tasks/chat/memory/knowledge/browser/settings 等 agent 可能用到的均未提）。抽查的已收录端点（canvas 全套、agent-ui、custom-nodes、recipes、templates、approvals）与路由注册逐一对齐，无写错路径——问题只是缺漏与定位声明。
- 建议：补 export-zip；API.md 开头注明「agent 子集，非全量路由表」。置信度：高。

#### F-10【确认】自愈启动器无条件重启，无退避/上限
- 证据：`start-lever.bat` / `start-lever.sh` 对**任何**退出码都 3 秒后重启，包括配置错误、单实例锁冲突（已有一个实例在跑时新实例退出→无限重试）、exe 缺失（bat 里命令不存在也进 loop）。无最大次数、无指数退避、无日志落盘（只 echo 到窗口）。
- 影响：配置写错时用户看到窗口每 3 秒刷一行、进程反复拉起，掩盖真实错误（与 v0.22「不许隐藏报错」原则相悖）；双开时后开的窗口永久空转。
- 建议：区分退出码（正常退出/配置错误不重启）、加退避与上限（如 1 分钟内崩 5 次停下并提示看 lever-crash.log）。置信度：高（逻辑层面）；Ctrl+C 能否干净停下 sh 版未在真机验证。

#### F-11【确认】公开仓库无 LICENSE
- 证据：根目录无 LICENSE/COPYING/NOTICE，README 宣称 full source code 在 GitHub 公开。无许可证 = 默认保留所有权利，他人无权使用/分发，与「源代码必须包含、包发 Releases」的公开发布意图不匹配。前端字体 `frontend-src/src/assets/press-start-2p-LICENSE.txt` 倒是带了。
- 建议：用户拍板许可证（MIT/Apache-2.0/GPL 等）后补 LICENSE 并在 README 注明。置信度：高。

#### F-12【确认】二进制无版本号，版本标识三处脱节
- 证据：`cmd/agent/main.go` 无 version 变量/flag，构建命令（README/HANDOVER/release.yml）均不注入 ldflags 版本；`/api/system` 只报 go_version/os/arch。用户报 bug 时无法确认对方跑的到底是哪版二进制（只能看 zip 名，解压后即丢失）。`frontend-src/package.json` 与 release.yml 默认 tag 停在 2.0.0，与 v0.26 线无关。
- 建议：加 `-version` flag + ldflags 注入，打包脚本与 release.yml 同步传版本号；package.json version 跟随或注明无关。置信度：高。

#### F-13【确认/设计权衡】过期文档无历史标记，且个人基础设施信息随包交付
- 证据：`CONTRACT.md`（节点类型只列 P0 的 8+预留）、`BUILD-CONTRACT.md`（10 类节点、API 清单为 12-27 版）、`docs/功能对照清单.md`/`docs/测试报告.md`（1.0.0-integration、8 模板、29 包）均停留在 12-27，无「历史快照」字样，新接手者易当现状引用；`docs/TODO-user.md` 两项均已完成未清。`BUILD-CONTRACT.md` 与 `HANDOVER.md` 内含用户模型端点域名、Windows 本机路径等个人基础设施信息，而 RELEASE_NOTES 明说 HANDOVER 随包交付、源码推 GitHub——端点无 API key（HANDOVER §5 自述），公开后等于把无鉴权端点地址广而告之，与「正式部署前必须加认证」的提醒叠加风险。
- 建议：过期文档移 `docs/history/` 或加首行历史标记；HANDOVER/BUILD-CONTRACT 中个人端点与本机路径在公开版中脱敏（本地版保留）。置信度：高（事实）；是否脱敏属用户拍板。

### P3

#### F-14【疑似】节点类型计数口径 28 vs 29
- 证据：README/HANDOVER 称 28 类；`internal/workflow` 注册表有 29 个 NodeType（含 `custom`）。zh README 六分类列举正好 28 类，custom 是第七类「自定义」未计入。对外宣称时易被挑刺，建议写「28 类内置 + 自定义节点」。置信度：高。

#### F-15【确认】frontend/README.md 数字过期
- 证据：称 JS bundle ~350KB（gzip ~119KB），实际 dist JS 852KB + CSS 471KB（KaTeX 字体内联，assetsInlineLimit 设为 1 亿）；称截图在 `../screenshots-v2/` 属实但该目录不进包，包内读者找不到。置信度：高。

#### F-16【确认】测试覆盖结构性缺口（总体健康）
- 证据：31 个 internal 包中仅 `internal/builtinskill`（12 行 embed 声明）零测试，可接受；`cmd/agent`、`frontend`、`templates` 三个 embed/入口包无测试（templates 无「13 模板全部可解析+preset 合法」的回归测试，本报告的手工校验应固化为测试，正好防 F-03/F-04 类问题复发）；前端只有一个 `frontend-src/src/nodeSchema.test.mjs`，且 `package.json` 无 test script，未接线到任何流程；`tests/` 下只有手动跑的 `windows-verify.ps1`（241 行，纯 ASCII 合规），无自动化集成测试目录。`internal/workflow` 2860 行仅 1 个测试文件（601 行），`internal/api` 9939 行/14 测试文件相对健康。
- 建议：补 templates 校验测试 + 前端 test script。置信度：高。

#### F-17【确认】体积与空目录清理项
- 证据：`screenshots*` 合计 20M、`data/backups` 两份 state.db 副本与主库同大小（159744B×3）；空目录 `screenshots-v2/dock-cap/`。均不影响功能，属仓库卫生。置信度：高。

#### F-18【设计权衡】命名与分层小项
- `frontend/`（embed 壳+dist）与 `frontend-src/`（源码）并列易混，靠 frontend/README 解释；可接受，但 HANDOVER §3 应点明 dist 入库约定。
- `internal/api/routes.go` + `routes2.go`（36K+32K）命名无语义，路由注册散在 api.go/routes.go/routes2.go/agent_ui.go/canvas_api.go 五处，查端点要 grep 全包；建议至少 routes2 按域改名。
- `configs/`（default.toml+roles.yaml）与根 `config.example.toml` 双轨：example 是用户入口、default 是完整键表，职责靠 README 一句话区分，易漂移（已漂移，见 F-06）。
- `dsh/cordis.patch.yml` 是「参考渲染」而非运行时文件（dsh/README 已说明），但与 data 里生成的同名文件易混改。置信度：中。

### 模板校验通过项（无问题，记录备查）
13 个模板 JSON 全部合法；节点 type 全部在注册表内，preset 全部在 `knownPresets` 内（skill 的 `video-understanding` 为注册表外引用，见 F-03）；role 全部在七角色闭集内且 llm 节点都有 role；goal 均 ≤500 字；timeout 均 ≤30 分钟上限；edges 与 depends_on 完全一致；`{{param.x}}` 引用与 params 定义一一对应（无未定义引用、无定义未用）；节点 id 无重复；`{{node.output}}` 引用均指向真实节点。`daily-memory-digest` 的 schedule/at_time、`knowledge-search` 的 start/template/end 等新节点用法与注册表对齐。

---

## 4. 建议的整理方案

### 4.1 可立即做（不改变产品行为，低风险）
1. 写打包脚本固化排除清单+断言（F-01），替代手工 zip。
2. `.gitignore` 补 `screenshots*/`、`config.toml`、`workspace/`、`.env`、`*.zip`（F-05）。
3. 同步 README.zh-CN 版本号 v0.26、模板数 13；README.md zip 名带版本号；Go 版本口径统一（F-07）。
4. API.md 补 `POST /api/recipes/export-zip` 并注明子集定位（F-09）。
5. config 三方默认值对齐：default.toml 的 max_output_tokens 改 0、request_timeout 改 0（或注明差异理由），加一致性测试（F-06）。
6. skill 三副本加哈希一致性测试（F-08）；templates 加解析/preset/param 校验测试（F-16）。
7. 过期文档加「历史快照（2026-12-27）」首行标记，删/归档 TODO-user（F-13）。
8. frontend/README bundle 数字更新或删数字（F-15）。

### 4.2 需用户拍板
1. release.yml 与交付包统一规格还是明确定位瘦包（F-02）；frontend/dist 是否继续入库。
2. 模板开箱策略：video-analysis/research 是补 `requires` 拦截提示、移出默认模板库、还是把 video-understanding 技能随包出厂（F-03）；scheduled-patrol 接通间隔还是改描述（F-04，修法需定）。
3. LICENSE 选型（F-11）。
4. HANDOVER/BUILD-CONTRACT 公开版是否脱敏个人端点与本机路径（F-13）。
5. 启动器重启策略（退出码区分+退避上限）是否接受行为变化（F-10）。
6. 二进制版本号注入方案（F-12，可与打包脚本一并做）。

### 4.3 明确保留不动
- watchdog 保护名单中的 `private-agent` 旧名（故意保留）。
- `frontend/dist` 在决策前不要删（CI 与 embed 都依赖它）。
- `data/`、`screenshots*/`、双二进制在本地树内的存在本身不是 bug——问题只在排除机制，靠 F-01/F-05 解决，不要为「干净」删掉用户的运行时数据与测试证据。

---

## 5. 未能核实项

- GitHub 远端实际内容（main 停在 v0.16 为 HANDOVER 自述，本次未联网核对；截图/dist 是否已推上去未知）。
- 打包历史包（your_files 下各版本 zip）是否曾误含 data/——不在审查范围内，未解包检查，建议父 agent 抽查最近一包清单。
- start-lever.sh 在真机 Ctrl+C/关窗时的实际停止行为、bat 在 exe 缺失时的表现（逻辑推断，未真机验证）。
- `model.provider` 下划线写法在 dsh 侧是否有分支影响（Go 侧未发现判断，dsh 侧未查）。
- 模板在真模型/真 dsh 下的实际运行结果（本次只做静态对齐校验；F-03/F-04 为静态可证问题）。
- `deploy/cloudflare/README.md` 称 ui.mode=cf 尚未接线，与当前 config 校验的实际状态未逐行核对。
