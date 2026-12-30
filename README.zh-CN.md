# Lever

**Small agents. Big tasks. One coordinated system.**

[English](README.md) | [中文](README.zh-CN.md)

当前版本：**v0.40** — 见 [RELEASE_NOTES.md](RELEASE_NOTES.md)。

让能力有限的本地模型，在严格资源限制下，通过可靠的工具调用、任务拆解、状态管理和错误恢复，完成原本需要大模型才能完成的复杂工作。

设计要点：主 agent 派单后休眠；子 agent 串行执行、独立上下文、结构化信封回收后销毁上下文；同一时刻只有一个会话调模型（租约）；写文件/联网/装扩展等动作先审批（fail-closed，挂起不占租约）；Go 单二进制 + Web UI，Linux/Windows 同一份代码，常驻约 20MiB。

整站 Vue 3 + Vue Flow 前端，构建产物 `frontend/dist` 静态嵌入 Go 二进制，运行时单二进制；前端源码在 `frontend-src/`，`npm run build` 重建）。73 项功能对照见 `docs/功能对照清单.md`，测试证据见 `docs/测试报告.md`，界面截图在本地 `screenshots/`（不进交付包、不进 Git）。


- **对话历史竖栏**：对话中心左侧悬浮竖栏，收起为窄 icon 列、悬浮展开标题，新建对话在栏最下面；贴左侧导航栏 10px，图标/文字蓝色；多会话本地存储。

## 快速开始

### 1. 准备模型与 dsh

- 本地模型：任意 OpenAI 兼容端点（Strata / llama.cpp / Ollama 等），记下 `base_url`（一般以 `/v1` 结尾）和准确的模型 id。
- dsh（子 agent 执行体，固定版本 `0.3.0-rc.5`）：**启动时自动拉起**（监督器：生成 profile、ACP initialize 健康检查、崩溃有限重启退避、退出优雅关闭、stderr 落 `data/logs/dsh.log`；`config.toml` 的 `dsh.auto_start` 或设置页开关可关，`dsh.max_restarts` 默认 3）。启动先本地检测已有 dsh（PATH、npm/pnpm/yarn 全局目录含自定义 prefix、nvm/fnm/volta/bun/scoop/chocolatey、Program Files\nodejs、用户目录），检测到直接用、不弹窗；环境检测页也可手动填 dsh 路径（验证 --version 后持久化，优先于自动检测，清空恢复自动）。全都找不到才首跑向导弹窗询问是否下载固定版到 `data/tools/dsh`（下载 tarball 并校验 npm 注册表 sha512 integrity，确认才下）；拒绝或 dsh 未就绪时进入**降级直连模式**并明确标注：主对话与 llm 节点自动 provider 直连模型（无工具/子 agent，信封带受限说明），不报错阻断；dsh 装好/路径填好后自动切回，之后可在「环境检测」页再装。也可以手动按 `dsh/README.md` 安装或设 `dsh.path`。

### 2. 配置

复制 `config.example.toml` 为 `config.toml`，至少改 `[model]` 的 `base_url` 与 `name`。完整键说明见 `configs/default.toml`（未知键会报错，fail-closed）。`data_dir`/`workspace_dir` 可填相对路径（默认 `data`/`workspace`，按启动目录解析）：启动时统一转绝对路径再传给 dsh ACP 会话（`session/new` 的 cwd 必须是绝对路径）。

### 3. 启动

```bash
./lever-linux -config config.toml        # Linux
lever-windows.exe -config config.toml    # Windows
```

浏览器打开 `http://127.0.0.1:8787`。首次启动未设密码时，数据目录生成 `setup-code.txt` 一次性码，在登录页输入该码 + 新密码完成初始化（防本机其他程序抢注）。也可以先 `./lever-linux -config config.toml -set-password` 在控制台设密码。

从安装目录运行可自动发现 `configs/roles.yaml`；换目录运行时把 `roles.yaml` 复制到数据目录，否则用内置默认角色。

## 模型 API 设置（Web UI，立即生效）

左侧栏「设置」：`base_url`、`model_name`、`api_key`（只写不读，留空=保持原 key，勾选才清除）、`temperature`（滑到最左 -1 = 服务端默认）、token 上限（`max_output_tokens` 默认 0 = 不限，不传 max_tokens，推理+正文跑到工作完成为止；填正数才封顶）、超时（默认 0 = 无截止）。模型请求走流式输出，长生成不撞 Cloudflare 524。设置页还有界面选项：语言下拉（中文/English）、字体滑块（默认↔Minecraft 像素风，开源 Press Start 2P 本地打包、中文回退系统字体）、字号滑块，均持久化。保存后立即生效，不用重启；「测试连接」只查 `/models`，不生成。

注意 dsh 与 Web UI 的关系：dsh profile 由 `config.toml` 的 `[model]` 生成。若 Web UI 里改的 base_url/model 与 config 不一致，工作流 llm 节点自动改走 provider 直连（保证设置立即生效）；任务中心的子 agent 仍经 dsh 用 config 的端点。建议两边保持一致。api_key 同理：Web UI 的 key 只进 provider 直连；dsh 用环境变量 `STRATA_API_KEY`（无 key 的本机端点会自动填占位）。

## 使用

- **对话中心**：DeepSeek 式输入框（圆角框、深度思考/智能搜索/任务模式胶囊、回形针附件、圆形发送、工作区/模式下拉、模型+思考档位显示）。任务模式关=与模型多轮讨论拍板（不建任务）；开=发送即建工作流任务串行派发，结论回对话，讨论背景与附件一并进任务上下文。拖放/选文件/粘贴上传图片、视频、文件（单文件 ≤200MB，存 `data/chat-uploads/`），模型拿到本机绝对路径，图片 ≤8MB 还以多模态附上。思考档位 low/medium/high/max（`reasoning_effort`+`thinking_budget`+提示词三重传达，严格服务端 400 时自动降级重试），深度思考胶囊可关。智能搜索需先启用 SearXNG（`[search] mode=local|vps`），未启用时胶囊禁用并说明，不假装联网。
- **工作流画布**：28 类内置节点 + 自定义节点，按 触发/推理/控制流/数据处理/执行/存储 分类添加（点类别标签只显示该类）：start/schedule/timer、llm/dispatch/classifier/extractor/prompt、condition/loop/condition_loop/approval/end、template/aggregator/assigner/doc_extract、tool/code/http/browser/skill/mcp/search/fetch、knowledge/memory/file。拖拽连线，或表单模式只填关键参数；「导出配方/导入配方」对称：导入支持文件/粘贴 JSON/拖放，校验版本（v1）/节点类型/连线与 DAG，剥离密钥与 approved 等保留字段，预览确认后才载入画布（不自动执行）并自动存入「已保存配方」库（dock 图层 icon 旁 5px 等高展开面板，点击即用，… 菜单改名/删除/副本；保存 icon 首次命名、之后覆盖，存于 data/recipes.json，密钥剥离后落盘）；「一键示例工作流」可直接载入检查；「模板库」13 个模板预览后运行（需额外能力——dsh、未随包技能、SearXNG——的模板在描述首句声明需自备什么）。缺失的 skill/mcp 会在右侧提示补齐，补齐前运行禁用。新增三类节点：**定时器**（延时指定秒数后放行下游，上限 24h）、**定时任务**（cron 表达式或指定时间 HH:MM/RFC3339，到点放行，复用 watchdog cron 引擎，上限 7 天，不占模型租约）、**Prompt**（节点框内写 prompt，执行流经过时按串联顺序叠加进下游模型输入，多 prompt 串联顺序明确，画布参数与表单模式均可编辑）。**循环容器**（固定次数/遍历列表）与**条件循环**（until/while 条件，最大轮次防死循环）：一整块子图打包成容器节点，对外只暴露输入/输出与循环参数，画布双击进子图编辑、返回上层保存，可导出子图配方复用；外层保持 DAG，每轮串行执行不占额外租约，子图内需审批的节点不会被容器绕过（声明 read_only 不能降级写操作，approved 等保留字段导入时剥离，容器批准才下传）。**Dify 式节点**：条件分支（config.branch 门控下游、未走分支自动跳过）/问题分类器（规则或模型）/代码执行（python/javascript 受控执行：审批+超时+无密钥环境，非强沙箱）/模板转换/变量聚合（容忍被跳分支）/变量赋值/参数提取器/文档提取器（txt/md/pdf）/HTTP 请求（审批+SSRF 防护）/开始/结束。**派发子 Agent（dispatch）**：每次执行向任务服务提交一个全新子任务（新 ACP 会话、独立上下文、串行模型租约）并同步等信封，目标可用 `{{_item}}`/`{{iteration}}` 模板、角色可选（默认 researcher）；放进循环/条件循环容器即每轮一个一次性子 agent、互不知情（模板库「循环派发子 Agent（演示）」；「文件夹视频逐个总结」即遍历文件夹视频、每视频派一个子 agent 用 video-understanding 技能看完总结、最后汇总报告，loop/each 的 `config.extensions` 按扩展名过滤 file_walk 条目）。节点本身 L1 自动执行，子 agent 内的危险动作仍在任务内挂起等审批；需要 dsh 执行体（无 dsh 时任务会失败信封，不走 provider 直连）。
- **任务中心**：队列、状态、耗时、token、人话动作；可取消、失败可重试。
- **审批中心**：批准/拒绝；参数只读展示（改参执行未实现，要改范围请拒绝后重发）。
- **记忆管理**：Markdown 记忆 + 模型候选（确认才写入，冲突需强制确认）。
- **知识库 / Wiki**：导入 txt/md/pdf（单文件上限 10MB，扫描版 PDF 无文本层会明确报错）分块建索引，BM25 检索（中文二元分词）带来源（文档/分块/分数）；`config.toml` 的 `[knowledge]` 两键都填可再接 OpenAI 兼容 embedding 端点做向量召回融合，key 只存环境变量名（`embedding_api_key_env`），不填即纯 BM25。Wiki 是分类+标签的条目页，与文档同一索引可搜；模型经 `knowledge` 节点（search/read/write_candidate）写入的只进候选队列，你确认后才成为 Wiki 条目，拒绝即丢弃。数据在 `data/knowledge/`，随备份快照。
- **Skills-MCP**：导入支持粘贴/单文件（SKILL.md、MCP JSON）与 **.zip 包**（包内含 SKILL.md 或 mcp.json 即可，可带一层包裹文件夹；后端内存解包校验：大小/文件数上限、防 zip-slip 与符号链接，包内其余文件只登记清单与哈希、不解包不执行）；预览后待审批，批准锁定哈希、手动开开关才同步 dsh；更新哈希变化自动待复审；环境快照可恢复。
- **极简浏览器**：有头窗口 + 编号元素，不推流；截图只在你点按钮时抓一张。登录/验证码由你在有头窗口处理。地址可只填域名（自动补 https://，localhost/私网补 http://）。独立 profile 强制绝对路径 `data/browser-profile` + 全新窗口，拒绝日常 Edge/Chrome profile，不接管日常浏览器；Windows 自动检测 Edge/Chrome（注册表 App Paths、Program Files (x86)/Program Files、%LOCALAPPDATA%、PATH），逐个尝试，失败报错带尝试过的路径与 stderr 尾部。Clash fake-IP DNS（198.18.0.0/15）默认放行（`browser.allow_fake_ip`，设置页可关），真私网仍拦截，局域网目标在「设置 → 极简浏览器」的 `allow_private_hosts` 精确放行（持久化、立即生效）。模型共 11 个浏览器工具：原 8 个（browser_navigate/browser_snapshot/browser_click/browser_type/browser_press/browser_scroll/browser_wait/browser_screenshot）+ `browser_source`（按 CSS 选择器或可见文本查 DOM，返回标签/文本/属性摘要与中心坐标，限量截断、内容标不可信）+ `browser_mouse`（move/click/double_click/drag 到绝对视口坐标，越界拒绝，高风险目标仍需审批）+ `browser_screenshot_grid`（截图叠加每 100px 坐标网格与标签，视觉模型看图报坐标再用 browser_mouse 点）。前端浏览器页有「网格截图（坐标）」按钮，悬停图片显示坐标。浏览器用独立持久 profile（默认 `data/browser-profile`，cookie/登录态重启保留，不碰日常浏览器 profile），有头模式使用真实 Edge/Chromium 默认 User-Agent（无 Headless 标识、不做指纹伪装）；状态接口返回 profile 路径与实际 UA。
- **环境检测**：检测 dsh / Node（dsh 要求 ^24.22.3 || >=26.13.1）/ Edge-Chromium / 模型端点连通 / 目录权限 / dsh profile；能自动补全的一键补全（建目录、重生成 profile），需手动的给出确切指引；dsh 缺失可在此下载固定版（哈希校验）或选择直连模式。
- **系统/备份**：DeepSeek Harness 状态卡（状态/PID/版本/重启次数/日志路径/自动拉起开关）、状态、快照、定时任务（cron）、TOTP 注册、踢远程会话、配方导出。
- 演示模式：`http://127.0.0.1:8787/?demo=1`（示例数据，页面有横幅明示）。

## 联网搜索（SearXNG）完整步骤

默认 `search.mode=off`，搜索节点会明确报错（不假装有结果）。要启用，先部署 SearXNG 后端（部署包在 `deploy/searxng/`：SearXNG + Caddy Bearer 鉴权网关，SearXNG 本身不暴露端口，Caddy 只代理 `/search`），再改 Agent 配置。三种形态：VPS Docker / 本地 Docker / VPS 原生（无 Docker 小机器）：

### 方式一：VPS 部署（推荐，出口 IP 干净）

1. 把 `deploy/searxng/` 整个目录拷到 VPS（`scp -r deploy/searxng user@vps:~/`），VPS 需装 Docker + compose 插件。
2. 生成密钥并启动：

```bash
cd ~/searxng
cp .env.example .env
openssl rand -hex 32   # 填入 .env 的 SEARXNG_SECRET
openssl rand -hex 32   # 填入 .env 的 SEARCH_API_TOKEN（Agent 侧要用同一个）
chmod 600 .env
docker compose up -d
docker compose ps
```

3. 在 VPS 本机验证（带 token 应返回 JSON；无 token 应 401；访问 `/` 应 404）：

```bash
TOKEN=<redacted>
curl -s -H "Authorization: Bearer $TOKEN" "http://127.0.0.1:8888/search?q=test&format=json" | head -c 500
```

4. 让 Agent 能安全访问（Caddy 默认只绑 VPS 的 `127.0.0.1:8888`，**不要**把 8888 明文 HTTP 发布到公网，token 会明文传输，Agent 客户端也拒绝非回环的 `http://` vps 地址）。三选一：
   - **SSH 隧道**（最简单）：在本机 `ssh -N -L 8888:127.0.0.1:8888 user@vps`，然后按下面 local 方式配置（地址 `http://127.0.0.1:8888`）。
   - **Cloudflare Tunnel / Tailscale**：把 VPS 的 `127.0.0.1:8888` 暴露为 https 域名或 tailnet 地址。
   - **公网 HTTPS**：有域名指向 VPS 时，把 `deploy/searxng/Caddyfile` 的 `:8888` 改成你的域名、删掉 `auto_https off`，compose 里 caddy 端口改 `"80:80"` + `"443:443"`，Caddy 自动签证书；防火墙只开 80/443。
5. 配置 Agent（`config.toml`，改完重启 Agent；token 只走环境变量，config 里只写变量名）：

```toml
[search]
mode = "vps"
vps_url = "https://search.example.com"   # 你的 https 域名（隧道回环则用 local 方式）
api_key_env = "SEARXNG_API_KEY"          # 环境变量名，不是 token 本身
timeout_ms = 10000
retries = 1
max_results = 10
```

```bash
# Linux/macOS：启动 Agent 前在同一终端设置（值 = VPS .env 里的 SEARCH_API_TOKEN）
export SEARXNG_API_KEY='<SEARCH_API_TOKEN 的值>'
./lever-linux -config config.toml
```

```powershell
# Windows PowerShell（纯 ASCII 命令；token 值照填）
$env:SEARXNG_API_KEY = "<SEARCH_API_TOKEN value>"
.\lever-windows.exe -config config.toml
```

可选 Basic Auth（网关前还有一层用户名密码时）：`username = "..."` + `password_env = "SEARXNG_PASSWORD"`，密码同样只放环境变量。

### 方式二：本地部署

本机/家庭服务器有 Docker 时，同样在 `deploy/searxng/` 里 `cp .env.example .env` 填密钥、`docker compose up -d`，然后：

```toml
[search]
mode = "local"
local_url = "http://127.0.0.1:8888"   # 默认值，可省略
api_key_env = "SEARXNG_API_KEY"
```

并按上面方法 `export SEARXNG_API_KEY=...` 后启动 Agent。经 SSH 隧道访问 VPS 时也用这个形态。

### 方式三：VPS 原生安装（无 Docker，2 核 2GB / 50GB 够用）

VPS 没 Docker 时用这条：venv pip 装 SearXNG + gunicorn + systemd，省掉 Valkey
（`settings-native.yml` 里 `limiter: false`，靠 Caddy Bearer token 或 SSH 隧道保护），
Caddy 用单二进制。内存预算：SearXNG 2 worker 约 300–500MB + Caddy 约 20–40MB，
2GB 机器合计占用 < 1.2GB。完整命令（依赖、建用户、venv、settings 开 JSON、
两个 systemd unit、验证 curl、更新/卸载回滚）在 `deploy/searxng/README.md` 的
「原生安装」一节，示例文件 `settings-native.yml` / `Caddyfile-native` 就在同目录，照抄改密钥即可。

装完后 Agent 侧连接与方式一相同：SSH 隧道 `ssh -N -L 8888:127.0.0.1:8888 user@VPS`
后按 local 配置（`mode="local"`，token = VPS `/etc/searxng/caddy.env` 的
`SEARCH_API_TOKEN`，放进 Agent 的 `SEARXNG_API_KEY` 环境变量）；或给 Caddy 绑域名
走 HTTPS 后按 vps 配置。8080/8888 都只绑回环，不要明文开公网。

### 故障与回滚

- 401：token 不一致，核对 VPS `.env`（原生版 `/etc/searxng/caddy.env`）的 `SEARCH_API_TOKEN` 与 Agent 环境变量；改 token 后重启 caddy（`docker compose up -d` / `systemctl restart searxng-caddy`）。
- 403/空结果：部分搜索引擎对 VPS IP 有验证码/风控，在 `deploy/searxng/settings.yml` 禁用被墙引擎，不要关 limiter 硬扛。
- `search_bad_response`：`settings.yml` 的 `formats` 没启用 json，或地址填了非根路径（应填根地址，不要带 `/search`）。
- 后端挂掉：客户端超时后重试 1 次、连续失败熔断 5 分钟，搜索节点结构化报错，不堵任务队列。回滚 = `search.mode="off"` 重启 Agent + VPS 上 `docker compose down`（原生版 `systemctl disable --now searxng searxng-caddy`，卸载命令见 `deploy/searxng/README.md`）。
- 镜像默认 `:latest`，首次拉取后建议按 `docker-compose.yml` 注释 pin 到 digest。

## 知识库本地配置

**零配置即可用**：知识库数据在 `data/knowledge/`（随备份快照），默认纯 BM25 检索（中文二元分词），不依赖任何外部服务、不需要填任何键。

- 导入：在 Web UI「知识库/Wiki」页导入 txt/md/pdf（单文件上限 10MB，扫描版 PDF 无文本层会明确报错）或粘贴文本，自动分块（约 800 字）建索引。
- 检索：同页搜索带来源（文档/分块/分数）；工作流 `knowledge` 节点 search 召回 TopK 片段带来源喂下游（模型先给关键词再模糊搜，不是全库塞上下文）；read 读 Wiki 条目；write_candidate 写候选，你确认后才成为 Wiki 条目。
- Wiki：分类+标签条目，与文档同一索引可搜。

### 可选：接 embedding 向量召回

有 OpenAI 兼容 `/embeddings` 端点时，在 `config.toml` 填 `[knowledge]` 两键（**两键必须都填，只填一个会报错 fail-closed**），向量召回与 BM25 融合；key 只存环境变量名：

```toml
[knowledge]
embedding_base_url = "http://127.0.0.1:8080/v1"  # OpenAI 兼容端点（/v1 结尾）
embedding_model = "your-embedding-model-id"
embedding_api_key_env = "EMBEDDING_API_KEY"       # 环境变量名；无 key 的本地端点可不设该变量
```

改完重启 Agent 生效。embedding 端点不可用时自动回退纯 BM25，不影响检索。不要 embedding 就保持两键为空。

## 默认状态（开箱即是）

| 项 | 默认 |
|---|---|
| 监听 | `127.0.0.1:8787`，仅本机；未设密码时除 healthz/login/setup 外全部拒绝 |
| 搜索 | `search.mode=off`（节点明确报错，不假装）；改 `local`/`vps` 后接 SearXNG，部署包在 `deploy/searxng/` |
| 浏览器 | 有头、独立 profile、按需启动、闲置 5 分钟关闭；不推流 |
| 命令执行 | `tools.allowed_programs` 为空 = run_command/shell 禁用（fail-closed）；shell 默认关 |
| 审批 | L0/L1 自动，L2/L3 需批准，L4 禁止；超时默认拒绝 |
| 备份 | 开启，每日+每周+修改前快照到 `data/backups` |
| 看门狗 | 开启巡检+有限自愈；资源危险（可用内存 <3% 等）暂停派单，不杀宿主/模型 |
| 通知 | 关闭；开启需 Telegram token 环境变量名 + chat_id（唤醒入口未实现） |
| 远程 | 关闭。开 CF Tunnel 前必须先在本机注册 TOTP，否则远程登录被拒绝 |

## 安全说明

- 密码 Argon2id 存储；会话 cookie HttpOnly/SameSite Strict，持久会话可撤销；登录限流；Host/Origin 白名单。
- 秘密不进日志、诊断包、备份：备份明确排除密码文件、模型设置（含 api_key）、一次性码、2FA 文件。快照仍含任务/记忆等敏感内容，按秘密文件对待。
- 恢复备份需传确认，恢复前自动快照当前状态；恢复后**需重启服务**才完全生效；密码与模型 key 不随备份恢复。
- Skill/MCP 未批准或哈希变化不可用；工具/网页/MCP 返回一律按不可信内容处理。
- 模型端点正式部署前必须加认证或来源限制，不要无 key 裸奔公网。
- 远程访问走 Cloudflare Tunnel 时，Go 自身认证不被 CF Access 替代；危险操作有二次确认令牌。

## 构建与测试

前端（改 UI 时）：`cd frontend-src && npm install && npm run build`（产物写入 `frontend/dist` 并随 Go embed 打包）。

```bash
go build -trimpath -ldflags="-s -w" -o lever-linux ./cmd/agent
GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o lever-windows.exe ./cmd/agent
go vet ./... && go test ./...
```

直接依赖并锁版本：modernc.org/sqlite（纯 Go SQLite）、golang.org/x/crypto、golang.org/x/sys、golang.org/x/text（见 `go.mod`，Go 1.23+）。
PowerShell 脚本纯 ASCII（`tests/stress/windows-verify.ps1` 为 Windows 真机验证用；打包用 `scripts/package.ps1` / `scripts/package.sh v0.40`，产出带版本号、顶层 `Lever/` 的双包并断言无 data/秘密/node_modules/截图混入）。

## 已知限制

见 `docs/功能对照清单.md` 汇总：完成 39、部分 29、未做 5。主要是 Windows/手机真机、真隧道、真 VPS 搜索、72h 长跑与全量故障注入未验证；Playwright MCP 以 Go CDP 编号快照替代；Telegram 唤醒、dsh 升级回归、更新验签未做。
