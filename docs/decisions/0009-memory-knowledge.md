# ADR-0009 Memory & Knowledge 边界（P2-1）

日期：2026-12-29
状态：已实施（Lever_reconstruction 增量重构，行为不变）

## 盘点（现状混杂处）

- Memory（经验/偏好/历史）已在 `internal/knowledge/memory`：
  Markdown 文件为事实源 + SQLite 可重建索引 + 候选队列 + Inject。
  但调用方持有具体 `*memory.Store`，且 api/routes2 删除记忆时
  直访存储：`filepath.Join(d.Memory.Dir(), path)` + `os.Remove`
  + `Reindex`——绕过包边界改文件。
- Knowledge 全挤在一个包 `internal/knowledge/knowledge`（734 行
  单文件）：文档导入/分块/BM25+embedding 检索、Wiki 条目 CRUD、
  Wiki 候选队列共用一个 `Store`、一把锁、一个 `saveLocked`
  （每次保存同时重写 index.json + candidates.json）。调用方
  （api/compose）持有具体 `*knowledge.Store`，Wiki 与检索无接口
  分界，改一处要懂全部存储细节。

## 决策

三包归位，共享存储目录、接口分开：

- **`internal/knowledge/memory`**（原地）：新增 `memory.Service`
  接口（Read/List/Search/Write/Append/Delete/History/Reindex/
  Extract/Candidates/Confirm/Reject/Inject/Close）。新增
  `Store.Delete` 收回 routes2 的直访存储（校验→删文件，缺失不
  算错→Reindex 尽力而为，语义与原内联代码逐字一致）；`Dir()`
  不进接口，调用方不再能拿到存储路径。
- **`internal/knowledge/retrieval`**（新）：文档/检索侧。拥有
  `<knowledge>/docs/` + `index.json`（docs+chunks+vectors）。
  `retrieval.Service` = Import/Docs/DeleteDoc/Search；
  `ExtractText`/`ChunkText` 纯函数随迁。另提供 `IndexWiki`/
  `RemoveWiki` 供 Wiki 索引（kind=wiki，一次 Search 覆盖文档
  +Wiki 的既有行为不变）。
- **`internal/knowledge/wiki`**（新）：Wiki 侧。拥有
  `<knowledge>/wiki/*.json` + `candidates.json`（条目+候选队列）。
  `wiki.Service` = List/Get/Put/Delete/Propose/Candidates/
  DecideCandidate（原 WikiList/WikiGet/WikiPut/WikiDelete/
  WikiEntry 改名去前缀）。经自有 `wiki.Indexer` 接口请
  retrieval 索引/摘除，不 import retrieval、不碰 chunks/BM25/
  index.json。
- **装配**：compose 先 `retrieval.Open` 再
  `wiki.Open(dir, retrievalStore)`；任一失败两者皆 nil、API
  503（与原单 Open 失败语义一致；损坏文件检查顺序仍是
  index.json 先于 candidates.json）。api.Deps 与 compose.App
  只持有 `memory.Service` / `retrieval.Service` / `wiki.Service`
  接口；具体 Store 只出现在装配根与测试构造处。
- **存储形状不变**：同目录、同文件名、同 JSON 形状，旧数据
  直接可读。唯一内部差异：原 `saveLocked` 每次双写
  index+candidates，现各写各的文件（内容不变，少一次无谓
  重写）；`newID` 序号两包各一份（ID 本就含纳秒+哈希，无可
  观测差异）；`preserveCorrupt`/`writeFileAtomic` 在 wiki 与
  retrieval 各一份小拷贝（R04-05 原子写姿势，注释互指、须
  同步维护——不为 40 行 helper 新建第四个存储包）。

## 验证

- 原 knowledge 测试按侧拆分迁移（BM25 排序/分块/PDF/删文档
  持久化/损坏 index/原子写 → retrieval；Wiki CRUD+检索联动/
  候选确认拒绝/持久化/损坏 candidates → wiki，wiki 测试经
  真实 retrieval 索引装配，同 compose 接线）。
- 新增 `internal/knowledge/boundary_test.go` 锁定边界：
  api/compose 不 import 旧包、不持有具体 Store（装配根/测试
  除外）、不经 Dir() 直访存储；memory/wiki/retrieval 不
  import 其他业务模块；memory 与 wiki/retrieval 互不 import，
  wiki 只经 Indexer 接口。
- `go build ./...`、`go vet`（knowledge/api/compose）、
  `go test ./...` 全过。HTTP 接口/信封/前端零改动。

## 小本本五查

1. 依赖：memory/wiki/retrieval 零业务模块依赖；wiki→Indexer
   接口（retrieval 实现），retrieval 不反向依赖 wiki；
   api/compose→三个 Service 接口。无循环（边界测试锁定）。
2. 模型调用：未动调用点，聊天/任务模型仍全经 Model Gateway
   + 单模型租约。已知例外（既有行为，本刀未改）：retrieval
   的 embedding 是直连配置的 OpenAI 兼容 embedding 端点
   （非聊天模型、不占租约、失败降级 BM25）；将来若 embedding
   要计量/限流，应经网关加只读档，另记 ADR。
3. 状态所有权：Task/Workflow/Approval 未动。本模块内：
   Memory 文件+候选归 memory，Wiki 条目+候选归 wiki，
   文档+检索索引归 retrieval；跨侧只经接口请求（Indexer）。
4. 节点契约：memory/knowledge 节点 handler 仍纯执行单次
   尝试，RunHandler 生命周期不变；handler 只换接口字段。
5. 前后端一致性：API 路径/响应形状不变，前端零改动；错误
   恢复（损坏文件保留+Open 失败 503、候选未确认不索引、
   删除缺失不算错）有测试覆盖。

## 未做（有意）

- embedding 直连未收进 Model Gateway（见小本本 2）。
- Memory 的 SQLite 索引、Inject 预算策略、候选分类规则未动；
  Knowledge 检索算法（BM25 参数、Search 全量重算 TF/DF、
  Wiki chunks 无 embedding 向量、Import 持锁调 embedding）
  未动——本刀只划边界，不改行为。
- `memory.Store.Dir()` 方法保留（包内/潜在工具用），仅从
  调用方接口摘除；AppendCorrection/Rollback/PathFor 等未被
  调用方使用的方法未进 Service 接口。
- 管理面（api 知识/Wiki/记忆路由）仍是主人直操，不并入
  审批卡链（同 ADR-0008 盘点）。
