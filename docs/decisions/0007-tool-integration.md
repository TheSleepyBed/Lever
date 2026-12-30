# ADR-0007 Tool Integration 统一 Adapter（P1-2）

日期：2026-12-29
状态：已实施（Lever_reconstruction 增量重构，行为不变）

## 盘点（工具调用路径）
- 执行路径全在 compose 节点 handler 直连工具内部结构：
  handlers.go 直调 tools.FileOps/ControlledExecutor/ShellExecutor、
  search.Client、fetch.Client、browser.Manager（Snapshot 类型）、
  skill.Manager.CheckLoadable、mcp.Manager.Tools/CallTool（CallResult）；
  handlers_dify.go code 节点直调 tools.RunLimitedOpts。
  参数解析、fail-closed 检查、信封塑形散在每个 handler 里。
- workflow 包本身零内部依赖（不 import 任何工具包），已干净。
- 管理面直连（非节点执行）：api 注册/审批/导入/浏览器 UI 直操/设置、
  compose stores/builtin_skills/capability_sync、agent/daemon env
  浏览器发现、compose 装配与状态探针（searchStatus/background）。

## 决策
- 新增 internal/tools/adapter：统一接口
  `Tool.Invoke(ctx, Request) Result` + `Registry.Invoke`。
  Kind 九类：file/command/shell/search/fetch/browser/mcp/skill/process
  （process = code 节点背后的受控子进程 runner）。
  Request 携带 Kind/Operation/Inputs/Config/Goal/Approved/Timeout，
  inputs/config 原样透传（配方与审批 hash 不受影响）；
  Result 是标准化信封形状（version/status/summary/artifacts/data/
  next_hint + error_code/error_message/retryable，Err 保留原始错误
  身份供 chatSearch/code 节点分支，不序列化）。
- 跨切规则统一在 Registry：未知 Kind 拒绝、Gate 权限钩子、
  超时解释、panic 恢复（tool_panic）、结果标准化（状态规范化/
  summary 兜底/artifacts/data 非 nil）。
- 超时语义：command/shell/process 自带执行器超时（进程树 kill），
  Registry 不叠加 ctx deadline 以免到期错误形状变化
  （SelfBounded 标记）；其余 Kind 的 Timeout 由 Registry 施加
  协作式 ctx deadline。节点 TimeoutMs 仍只传给 command/shell，
  与改造前一致；search/fetch/browser/mcp 的内部超时/重试留在工具层。
- 工具级权限检查收进 Adapter：file 权限范围解析（白名单根/
  批准路径/全权模式，原 handlers.fileOpsFor）、command/shell
  未配置 fail-closed、search off、browser 未就绪、skill/mcp
  手动启用开关 + 批准哈希锁（CheckLoadable / manager 内
  approved+包哈希校验）。节点级 policy 决策与审批卡仍归
  Policy & Approval（nodeExecutor 外层门 + 内层子图扫描，ADR-0006
  所有权不变）；Registry.Gate 是未来工具级复查的注入点，
  当前未接线，不改变审批语义。
- handler 变薄：tool/file/search/fetch/browser/mcp 只组
  Request 并转换 Result；skill 由 Adapter 做加载检查并解析
  指令包（skill_name/skill_content/objective），子 agent 执行
  仍走原 llm/Model Gateway 路径；code 节点经 KindProcess 跑
  包装脚本，tempdir/wrapper 语义不变。对话中心 chatSearch
  同走 Adapter。工具实现本身（browser/fetch/search/skill/mcp/
  tools 各包）零改动。
- 装配：compose.App.toolRegistry() 按当前字段现组 Registry
  （廉价值结构、无状态），晚绑定与测试注入字段的行为与直读
  字段一致；具体工具类型只出现在装配根与管理面。
- 历史词汇保真：error_code/文案/hint/信封形状逐字保留
  （含 command/shell/mcp 非零退出无 error_code、由执行器盖
  node_failed；tool/file 节点 reject 码 tool_rejected/
  file_rejected 区分）。仅两处原 panic 路径改为 fail-closed
  结果：runner 未就绪的 file 调用、fetch 未就绪（原 nil 解引用）。

## 验证
- grep：internal/compose/handlers*.go 对工具包的 import 只剩
  internal/tools/adapter；internal/workflow 零工具 import。
  两条都由 compose 契约测试 TestHandlersDoNotImportToolInternals
  锁定（handler 文件清单 + workflow 目录扫描）。
- 新增 adapter 契约测试：Registry 未知 Kind/Gate 拒绝/panic
  恢复/超时两种解释/标准化、九 Kind 注册与 fail-closed 默认码、
  file 真实读写+路径逃逸拒绝、command/shell 真实执行+白名单
  拒绝、skill 启用/未批准/批准三态、process 真实执行+超时。
- go build ./...、go vet（adapter/compose）、go test ./... 全过。

## 小本本五查
1. 依赖：adapter → 工具包/policy/state；compose handler →
   adapter；workflow → 无工具。无循环（工具包不反向 import adapter）。
2. 模型调用：未动调用点，仍全经 Model Gateway + 单模型租约；
   skill 指令包解析在 Adapter、执行仍走 llm 路径。
3. 状态所有权：Task/Workflow/Approval 未动；Adapter 无状态，
   不写任何存储（skill 哈希漂移的 needs-review 标记仍是
   skill.Manager.CheckLoadable 原行为）。
4. 节点契约：handler 仍纯执行单次尝试，RunHandler 生命周期不变。
5. 前后端一致性：接口/信封形状不变，前端零改动；错误恢复
   路径（needs_approval 透传、retryable 提取）有测试覆盖。

## 未做（有意）
- 管理面直连保留：api 的 Skills/MCP 注册审批导入、浏览器 UI
  直操（navigate/snapshot/screenshot/action/stop）、浏览器设置、
  compose capability_sync/stores/builtin_skills、daemon env
  浏览器发现、search/browser 状态探针。这些是注册表/管理操作，
  不是节点工具执行；收口需先给管理面定接口形状，留下一刀。
- http 节点与 doc_extract 仍是 handler 内自有实现（net/http /
  os 直读），不在本刀工具清单内；将来可按 KindHTTP/KindFile
  形状迁入 Adapter。
- Registry.Gate 未接 Policy（见上）；工具级二次权限复查、
  按 Kind 的默认超时表、调用观测（耗时/计数）未做。
