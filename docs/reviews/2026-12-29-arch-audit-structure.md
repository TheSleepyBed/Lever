# 架构审计 · 项目结构与工程化（2026-12-29，只读）

范围：目录结构、构建/打包、文档、版本管理、依赖、dist 产物、配置样例、CI、发布流程。每条带证据（文件/行数/命令输出）。

## 一、版本管理：本地无 git，靠快照推送（最大风险）

- `git status` → `fatal: not a git repository`。本地源码唯一在 `~/workspace/Lever/`，没有提交历史、没有分支、没有 diff、没有 blame、不能回滚到任意中间状态。
- 同步靠 `~/workspace/Lever.muse-github-snapshot-sync.json` 记录快照推送。快照只能加/改不能删：GitHub 上至今残留 44 个已搬家/已删除的旧文件（旧 `mcp-servers/`、`dsh/`、`deploy/`、根目录旧文档、`start-lever.*` 等），仓库与本地不一致且无法靠推送收敛。
- 二进制字体 `frontend-src/src/assets/press-start-2p.woff2` 因快照只支持文本未上 GitHub，但 `frontend-src/src/style.css:1` 引用它——clone 后前端构建缺字体，仓库不是自洽的。
- `.github/workflows/release.yml` 因 GitHub App 无 workflows 权限也未上 GitHub，CI 实际不存在于远端（见第五节）。
- workspace 里散落旧快照：`lever-upload/`、`lever-pkg/`、`lever-sandbox-test-2026-12-28/`、`lever-backup-v026-src-2026-12-29.tar.gz`，靠口头约定“勿改”，无标记文件说明哪个是正源，新人/新 agent 容易改错副本。

## 二、构建与打包：双脚本双真相源

- `scripts/package.sh`（188 行）与 `scripts/package.ps1`（128 行）两份打包逻辑并存，排除清单/断言要改两处，已经靠注释互相提醒。CI 只用 sh 版，ps1 版是否还与 sh 等价无人验证。
- 打包只校验二进制“存在”，不校验新鲜度：`package.sh` 检查 `lever-linux`/`lever-windows.exe` 文件存在即打包，旧二进制配新源码能直接出包（本次审计时根目录两个二进制与源码同日，但流程上无防呆；历史上出过未 strip 包大小异常、demo 假验证）。
- 版本号多处手写且已漂移：`README.md:7` 写 v0.31，`frontend-src/package.json` version 仍 `0.30.0`，`docs/RELEASE_NOTES.md` 标题仍 v0.30，`release.yml` 默认 tag `v0.27`。没有单一版本源，也没有构建时注入（`-ldflags -X version`），二进制自身报不出版本。
- 前端构建产物 `frontend/dist/`（906KB JS + 481KB CSS）提交进仓库靠约定保鲜：`.gitignore` 注释明说 dist 故意不忽略、`go build` 无 Node 也能编。代价是 dist 与源码是否同步全靠人记得 `npm run build`，本地打包路径不重建前端，改了 Vue 忘构建就发旧 UI 且无任何检查拦截。
- Go 工具链不在 PATH、cache 位置靠口头约定（`~/workspace/tools/go`、cache 不放 /tmp），新机器/新 agent 无法照 README 一条命令复现构建；无 Makefile/Taskfile 统一入口，构建命令散落在 HANDOVER.md（363 行，本地专有、不上 GitHub）里——公开仓库的构建说明与内部真相分离。

## 三、目录结构：根目录混杂运行态与源码

- 根目录同时放源码（`cmd/`、`internal/` 30 个包、54,200 行 Go）、运行态（`data/` 含 state.db/setup-code、`lever-linux`、`lever-windows.exe` 两个 16MB 二进制）、证据（`screenshots/` 2.2MB + `screenshots-v2/` 18MB）、文档与配置。靠 `.gitignore`+打包排除清单兜底，任何一次手工压缩/同步漏排除就泄漏 data 里的密钥与数据库。
- `frontend/`（embed 壳+dist）与 `frontend-src/`（源码+82MB node_modules）命名相近职责相反，新人必混；`frontend/README.md` 只有 1.1KB 解释。
- `server/` 下 `dsh/`（只有 README+cordis.patch.yml+package.json）、`deploy/`（cloudflare/playwright-mcp/searxng 三套部署样例）、`mcp/collaboration/` 三种性质完全不同的东西同层；`configs/` 只剩 `roles.yaml` 一个文件，与根目录 `config.example.toml` 并列，配置入口不统一。
- `tests/` 只有一个 `tests/stress/windows-verify.ps1`，与 internal 里 103 个 `*_test.go` 不成体系；压力/真机验证脚本无入口文档。

## 四、文档：多、散、互相漂移

- 文档面：README.md（96 行英文）与 README.zh-CN.md（210 行中文）内容量差一倍以上，英文版明显滞后；`docs/` 下 API.md、agent-ui-api.md、custom-nodes.md、CONTRACT.md、BUILD-CONTRACT.md、功能对照清单.md、测试报告.md、TODO-user.md、RELEASE_NOTES.md 共 9 份 + `docs/fixes/` 28 份 + `docs/reviews/` 10 份。契约类文档三份（CONTRACT/BUILD-CONTRACT/API）边界靠标题猜。
- `release.yml` 发布步骤引用根目录 `RELEASE_NOTES.md`（`--notes-file RELEASE_NOTES.md`），但该文件已搬到 `docs/RELEASE_NOTES.md`，根目录不存在——CI 真跑起来会在发布步失败。注释还写着已删除的 “start-lever launchers”。
- HANDOVER.md（363 行）是事实上的工程手册（构建、打包、同步规则）但被规则禁止上传 GitHub，公开仓库缺构建/贡献说明；LICENSE 暂定 MIT 待定，README 无截图（转化率问题，之前已提）。
- `docs/TODO-user.md` 已清零仍保留，`docs/测试报告.md` 等一次性报告与长期文档同层，无归档规则，fixes/reviews 只增不减。

## 五、CI 与发布：有文件、无流水线

- 唯一的 workflow 是 `release.yml`，且未上 GitHub（权限问题），等于没有 CI：没有 push/PR 时的 `go test`、前端 build、vet、lint。37 条 P2 bug 全靠本地手工跑测试发现。
- 发布全手工：本地构建→打包→快照推送→网页手填 Release。tag、notes、资产三者无校验绑定，notes 写 v0.30、包是 v0.31 也没人拦（当前正是此状态）。
- 无产物校验和发布：zip 的 sha256 只出现在聊天记录里，Release 页不附 checksums 文件，用户下载无法验完整性。
- 无依赖更新机制：`go.mod` 4 个直接依赖（x/crypto、x/sys、x/text、modernc sqlite）版本停在 2026 年初的锁定值，无 Dependabot/renovate；前端 `package.json` 用 `^` 范围 + lock 文件，但 `puppeteer-core` 作为 devDependency 常驻（截图工具混进产品依赖树）。

## 六、配置与依赖细节

- `config.example.toml` 与代码 `Default()` 双写，靠注释声明“代码是唯一真相源”+未知键报错兜底；样例值（如 dsh 固定版 0.3.0-rc.5、context_window 131072）与代码漂移时无测试拦截。
- dsh 版本硬钉死在配置校验里（改其他版本拒绝启动），内核可替换（已有用户换 thincoder 跑通）但工程上没有适配层/兼容矩阵，换内核是未支持路径。
- `prompt/` 13 个 md + prompt.go embed、skills embed、templates embed、frontend dist embed，四套 embed+磁盘优先逻辑各写一份，优先级规则不统一（环境变量名各异）。

## 小结

后端包结构是健康的（30 包、103 个测试文件），工程化欠账集中在仓库层：无 git、无 CI、双打包脚本、版本多源、dist 靠约定、文档漂移。每一项单独看都不致命，合起来是“只有原作者+原 agent 能正确发版”的单点风险。
