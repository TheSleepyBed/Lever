# ADR-0011 Infrastructure 收口（P2-3）

日期：2026-12-29
状态：已实施（Lever_reconstruction 增量重构，行为不变；下述三处失败路径细节统一）

## 盘点（现状散落处）

- `storage/state/config/backup/resource` 已在
  `internal/infrastructure/` 下（前期归位），旧路径 import
  零残留；ARCHITECTURE.md 表格仍写旧路径，本刀修正（含
  Task/Workflow/Agent 三行过期路径）。
- SQLite 打开四处手拼 DSN：storage 与 state 逐字相同
  （DELETE journal/FULL/FK），memory 索引 WAL/NORMAL，
  backup 只读 VACUUM 源；驱动 import 四处。
- 原子写约十五处手写 tmp+rename 且细节漂移：固定 `.tmp`
  名跨进程相撞、无 fsync、权限不强制、只有部分带
  Windows rename-over-existing 直写回退。knowledge 两包
  （wiki/retrieval）各一份 `writeFileAtomic`+`preserveCorrupt`
  小拷贝（ADR-0009 明示待收），daemon 另有一份。
- JSON 存储各写各的 marshal+tmp+rename 与各自的锁：
  recipesMu/canvasMu/loopProgressFileMu/customnode 包级 mu
  等全局锁（与具体文件无关地串行），permissions.json 甚至
  直写非原子。损坏/缺失的错误文案各站不同，须保留。
- `os.Getenv` 配置读取散在 cmd/api/compose/daemon/
  provider/browser 发现/prompt/skills/collaboration 等
  16 个文件，变量名内联拼写；动态名（config 的
  *_api_key_env、MCP/命令 env 白名单）与固定名混杂。
- 错误码字面量约 760 处：writeErr、信封 error_code、
  工具 Error.Code、custom 节点 verr、画布 problem code、
  配方导入 item code……同一码多处拼写（如 not_found ×26、
  bad_request ×17、canvas_error ×17、dsh_exit ×16），
  CONTRACTS「集中定义，禁止散落字面量」未落地。

## 决策

基础设施只放技术能力：新增五个叶包，零业务依赖
（jsonstore 仅依赖 atomicfile），任何模块可依赖、
叶包不反向依赖，边界测试锁定。Workflow 包原「零
internal import」放宽为「零业务模块依赖、仅基础设施
叶包」——原子写/错误码正是它需要的技术能力，为此
复制 helper 或破边界都不对；trace 仍走钩子不 import obs。

- **`infrastructure/sqlite`**：驱动唯一 import 处。
  `Open(path, Options)` 单连接池；三预设 Durable
  （storage/state，Label 保住 `storage: open sqlite:`
  错误文案）/ Index（memory）/ ReadOnlySource（backup）。
  DSN 与历史逐字一致（测试钉住）；schema/迁移归各存储包。
- **`infrastructure/atomicfile`**：唯一 tmp（同目录）+
  chmod + write + fsync + close + rename + 目录 fsync
  （best-effort）；rename 失败直写回退（原 auth/settings/
  recipes 的姿势，现全站统一）。`WriteFileStrict`/
  `CopyFileStrict` 无回退：file_write/file_copy 的 dest
  可能是 symlink，rename 须替换链接本身而非跟随到工作区
  外（P1-4 语义保留）。`PreserveCorrupt` 统一损坏保留
  （.corrupt-<ts>，重名加后缀，不再覆盖上一份）。
  父目录创建仍归调用方（权限各站不同）。
- **`infrastructure/jsonstore`**：Read/Write/Lock/Update。
  `DecodeError` 区分损坏与读错误，各站损坏文案逐字保留；
  `Format`（Indented/IndentedNewline/Compact）钉住各文件
  历史字节形状（indent、尾换行、0600 不变）。`Lock(path)`
  按规范路径串行读改写，替代 recipesMu/canvasMu/
  loopProgressFileMu/customnode mu 四把全局锁（同文件
  仍串行，不同文件不再互堵）；`Update[T]` 打包常见
  读改写（损坏不静默重置）。有内存副本的 store
  （skill/mcp/cron 注册表、knowledge、auth sessions、
  幂等记录）保留自有 mu（同时护内存副本），只借 Write
  落盘、Read 加载。
- **`infrastructure/env`**：配置环境变量唯一读处。
  Get/Lookup/IsSet/First + 已知变量名常量；动态名原样
  传入。实时读不缓存（settings 导入在请求时查 key、
  测试用 t.Setenv）。子进程环境透传（os.Environ 三处：
  acp/daemon spawn）是进程管理不是配置读取，留原地；
  测试辅助变量（FAKE_ACP 等）留测试。
- **`infrastructure/errcode`**：405 个机器码集中定义
  （值即历史线缆串，逐字不变）。机械扫除 763 处字面量
  （50 文件：writeErr/fail/failed/failedWF/failedWithCode/
  errCode/verr 调用、Code/ErrorCode/RejectCode 字段、
  error_code 盖章、code 赋值与比较、nonRetryable 表、
  画布 add、dsh/collab case 等）；既有 workflow ErrCode*
  （13）、gateway Class*（6）、三处 EnvelopeNeedsApproval
  改为别名，再收 9 个仅定义处出现的码。改常量名自由，
  改值即契约变更（关键值测试钉住）。

迁移面：原子写/JSON 站点全部收口（auth、agent token、
recipes、canvas、compose 注册表、loop progress、幂等
记录、custom 节点库、daemon profile/settings、provider/
browser settings、permissions、totp、sessions、memory
内容与候选、knowledge index/candidates/wiki 条目、
file_write/file_copy、dsh skills index）；手写拷贝删除
writeFileAtomic×3、preserveCorrupt×3（含 knowledge 两包
小拷贝）。env 读取 30 处收口、非测试 os.Getenv/
LookupEnv 清零（边界测试锁定）。

## 行为差异（有意统一，均在失败/边缘路径）

- 原无回退站点（canvas/agent token/dsh settings/loop
  progress/幂等/knowledge/daemon profile/memory）在
  Windows rename-over-existing 失败时现走直写回退，
  保存不再丢失；文件内容/权限不变。固定 `.tmp` 名改
  唯一 tmp，跨进程不再相撞；补 fsync。
- permissions.json 由直写改原子写；preserveCorrupt
  重名不再覆盖旧保留件。
- 错误文案三处合并：幂等记录 commit 失败与 write 失败
  同报 `workflow: write side-effect store`（原 commit
  专属文案）；provider settings 同理只报 write；
  file_copy 建 tmp 失败由 write_failed 改 copy_failed。
  错误码与成功路径不变。
- 全仓 gofmt 一次：约 14 个未触及文件仅格式规范化。

## 验证

- 新增测试：atomicfile（替换/权限/无 tmp 残留/缺目录
  报错/损坏保留两份）、jsonstore（三种字节形状/缺失与
  损坏区分/32 并发 Update 无丢失/损坏不重置）、env
  （Get/Lookup/IsSet/First/实时读）、sqlite（三预设 DSN
  逐字/耐久+只读往返）、errcode（关键值钉住）、
  infrastructure 边界（叶包零业务依赖、旧路径无残留、
  驱动唯一 import、env 唯一读处）；observability 边界
  测试更新为 workflow 仅基础设施叶包。
- `go build ./...`、`go vet`（infrastructure/knowledge/
  workflow/api/compose/agent/model/policy/task/tools/
  observability/cmd/prompt/skills/server）、
  `go test ./...` 全过。前端零改动；接口/信封/落盘
  形状不变。

## 小本本五查

1. 依赖：叶包 atomicfile/env/errcode/sqlite 零内部依赖，
   jsonstore→atomicfile，config→env，storage/state→sqlite，
   各业务模块→叶包单向；workflow/customnode 新增依赖仅
   errcode/jsonstore。无循环，边界测试锁定。
2. 模型调用：未动调用点与租约，仍全经 Model Gateway +
   单模型租约；env 收口只换 key 的读取方式（embedding/
   OPENAI_API_KEY 动态名原样），已知例外同 ADR-0009/0010
   （embedding 直连、cmd/agent 启动 Probe），本刀未改。
3. 状态所有权：Task/Workflow/Approval 状态机与存储形状
   零改动；jsonstore.Lock 只串行文件读改写，不拥有业务
   状态；storage approvals 仍是投影。SQLite 预设不改
   journal 姿势（state.db DELETE 的跨进程理由见 state 包）。
4. 节点契约：handler 仍纯执行单次尝试，RunHandler
   生命周期不变；错误码改常量引用、值不变，
   nonRetryable 集合与 retryable 盖章不变。
5. 前后端一致性：API 路径/响应/错误码值/信封不变，前端
   零改动；错误恢复增强（原子回退、损坏保留不覆盖、
   JSON 损坏文案保留）且有测试；落盘字节形状由 Format
   钉住并有字节级测试。

## 未做（有意）

- 错误码剩：动态拼接 1 处（obs 事件 `watchdog_<overall>`，
  值域是 watchdog 状态不是错误码表）；状态词
  （needs_approval 作 Status、awaiting_approval 等历史
  别名）、节点 preset/type 名、日志事件名、JSON 键、
  notify 事件类型——不同词汇、各自有主，不并入 errcode。
  测试文件中的字面量保留（断言线缆值本就该写字面量）。
- 非存储直写保留：能力包解压、code 节点临时脚本、
  capability 物化、浏览器截图/sentinel、memory 版本
  快照、retrieval 文档文本、backup manifest（随目录
  rename 原子）——一次性产物/物化文件，非读改写存储，
  原子化收益低且可能改物化语义。
- compose/api 上帝包拆分、jsonstore.Update 推广到
  有内存副本的 store、跨进程文件锁：不在本刀。
- watchdog→resource 依赖（ADR-0010 未做项）仍在：
  resource 已归位 infrastructure，依赖方向已合规，
  不再单列。
