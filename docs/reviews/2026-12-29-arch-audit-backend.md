# Lever 后端架构审计（2026-12-29，只读）

范围：`internal/`（31 包）、`server/mcp/collaboration/`、`cmd/agent/`。
总量：242 个 Go 文件，75,094 行（含测试）；非测试 54,971 行，测试 20,123 行。
结论先行：包划分大方向是对的（领域包边界清楚、无循环依赖、测试覆盖面广），
但有三处结构性欠账——api 与 compose 两个“上帝包”、弱类型数据贯穿全栈、
状态存储三套并存。它们正是这几天 bug 的高发区（导入注册漏接、占位符多处实现）。

## 弊端清单（带证据）

### 1. 两个上帝包：api + compose 占后端 1/3
- `internal/api` 14,629 行、22 个非测试文件、133 个 handler；
  `internal/compose` 10,638 行。两者合计 25,267 行 ≈ 非测试代码的 46%。
- fan-out：compose import 27 个 internal 包（几乎全部），api import 23 个。
  compose 是事实上的“胶水+业务”混合层：节点 handler（handlers.go 1,723 行、
  handlers_dify.go 1,691 行、handlers_loop.go 1,081 行、handlers_custom.go 761 行）
  与装配（compose.go）、后台任务（background.go）、存储适配（stores.go）同包。
- api 层过重：不只是 HTTP 适配，还含业务逻辑——配方校验/密钥剥离（recipe.go）、
  画布状态机（canvas_api.go 840 行）、聊天编排（chat.go 723 行）、
  自定义节点注册规则（custom_nodes.go）。今天“导入工作流漏注册自定义节点”
  就因为注册逻辑埋在 api 的某条路径里、另一条路径没接。
- 路由注册散在三处：routes.go 106 条、api.go 23 条、routes2.go 1,165 行却 0 条
  HandleFunc（名字与内容不符，实际是 handler 集合）。找一个端点要翻三个文件。

### 2. 巨型文件（>1,000 行共 11 个）
scheduler.go 1,875 / handlers.go 1,723 / handlers_dify.go 1,691 /
customnode.go 1,462 / acp.go 1,422 / routes2.go 1,165 / routes.go 1,151 /
task/service.go 1,138 / handlers_loop.go 1,081 / api.go 1,057 / executor.go 1,007。
单文件多职责的典型：customnode.go 同时是类型定义+校验+hash+存储+导入导出；
scheduler.go 同时是 DAG 调度+租约协调+恢复。

### 3. 弱类型数据贯穿：map[string]any × 887 处
- `map[string]any` 887 处、类型断言 `.(` 365 处、`json.RawMessage` 71 处。
  节点 config、信封 data、配方 nodes 全程无类型，字段名靠字符串约定，
  编译器帮不上忙——参数校验、端口类型这些规则只能运行时再写一遍。
- 同一概念多处正则实现：`{{param.x}}` 占位符在 api/convert.go:439、
  workflow/template.go:42 与 :143 各一份且字符集不一致（`[\w-]` vs `[A-Za-z][A-Za-z0-9_]*`）；
  模板变量正则在 handlers_dify.go:785、handlers_dispatch.go:57、
  handlers_custom.go:176 又各一份。改语法要改五处，漏一处就是 bug。

### 4. 状态存储三套并存，无统一层
- SQLite：state/store.go、memory、storage、backup 各自打开；
- dataDir 下散落 JSON 文件：recipes.json、custom-nodes.json、skills.json、
  canvas 文件、auth 文件……各自实现读-改-写+全局锁
  （recipesMu、canvasMu、loopProgressFileMu 都是包级全局 mutex）；
- 原子写（tmp+rename）至少 6 处手写：provider/store.go、tools/fileops.go×2、
  api/auth.go、api/recipes.go、api/canvas_api.go，无共享 helper。
- 全局变量 116 处（非测试）。包级可变状态让多实例/测试隔离靠约定，
  也让“谁在什么时候改了状态”难追。

### 5. 配置散落
- `os.Getenv` 30 处、分布在 11 个文件（config 之外 provider、api/settings、
  browser/discover、acp/discover、daemon×2、compose×3、cmd）。
  配置来源（TOML / 环境变量 / UI 设置文件 / dsh profile）四条线，
  热刷新与同步靠手工接线（R04-12 key 不同步就是这类）。
- config.go 本身 830 行，校验/默认值/热刷新混在一起。

### 6. 错误处理不一致
- api 层 writeErr/writeJSON/http.Error 混用共 387 处；
  错误码字符串 401 个不同字面量，无集中定义，前端只能按字符串猜。
- 84 个文件用 fmt.Errorf 裸包装，无哨兵错误分类；
  同一失败在不同层有时带 code、有时只有中文 message。

### 7. 跨包耦合的隐性面
- 显式 import 图是健康的（无环、叶子包 fan-out ≤5），问题在隐性耦合：
  api 与 compose 通过 deps 结构体回调互调（OnModelSettingsChanged 等），
  签名改一次要改三处（今天 R04-12 改签名动了 api/compose/daemon 三包）。
- `var _ = policy.Capabilities`（routes.go:1151）、
  `var _ api.CapabilityToggles = toggles{}` 这类占位引用说明接口归属不清。
- server/mcp/collaboration（526 行）与 internal 无共享类型，
  协议字段靠两边手写对齐。

### 8. 测试：覆盖面好，结构有盲区
- 优点：104 个测试文件、20,123 行，每个 internal 包都有测试，
  测试/代码比约 0.37，这几天回归网确实兜住了多次改动。
- 盲区：api 133 个 handler 靠集成式 doReq 测，单 handler 边界（错误码、
  权限矩阵）覆盖不均；compose 的 handler 群（5,000+ 行）多为 fake 执行体，
  真 dsh/真模型路径无自动化；前端-后端契约（字段名）无契约测试，
  靠人肉对齐。

### 9. 命名与组织小债
- routes2.go 名实不符；handlers_dify.go 把“Dify 兼容”与通用节点 handler 混放；
  fetch/gbk.go 705 行是编码表占大头（可生成/外置）；
  TODO/FIXME 仅 2 处——不是没债，是债没记账（散在 docs/fixes 报告里）。

## 方案（按收益/风险排序，不推倒重来）

### 第一梯队：低风险高收益（1–2 天）
1. **共享小工具层** `internal/fsx`（原子写、JSON 文件 store 带锁）+
   `internal/tmpl`（占位符/模板变量单一实现），替换 6 处原子写、5 处正则。
2. **错误码集中定义** `internal/api/errcodes.go` 常量表 + writeErr 统一入口，
   前端按 code 分支不再猜字符串。
3. **配置收口**：os.Getenv 只许出现在 config 包，其余包收已解析的 Config；
   UI 设置与 TOML 的优先级写成一页文档+一个函数。

### 第二梯队：拆上帝包（单独一版，带回归网）
4. **api 拆三层**：`api`（HTTP 适配+路由）/ `app`（用例服务：配方、画布、
   自定义节点注册、聊天编排）/ 领域包不变。注册/审核这类规则进 app 层，
   所有入口（界面、agent、导入）共用同一函数——今天的漏注册 bug 从结构上消失。
5. **compose 拆分**：节点 handler 按类拆子包（handlers/llm、handlers/data…），
   装配留在 compose；dify 兼容独立成包。
6. **巨型文件按职责切**：customnode 拆 types/validate/store/import；
   scheduler 拆 dag/lease/recovery。纯移动+改名，行为不变，测试兜底。

### 第三梯队：类型化（渐进）
7. 节点 config 从 map[string]any 渐进到每类节点一个 struct（先 custom/dispatch
   两类高频），信封 data 保留 map 但提供 typed accessor，消灭裸断言。
8. api↔compose 回调改事件/接口归属到 app 层，签名变更不再跨三包。
9. 契约测试：从 nodeSchema 与后端校验各导出一份字段清单，CI 对比；
   handler 权限矩阵表驱动测试补齐。

原则：每步行为不变、测试先行、单独版本交付，不与功能改动混批。
