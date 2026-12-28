# v0.30 节点参数填入/运行前校验（后端）

用户实测：路径参数填自然语言或不存在路径时，画布不报错，跑到
任务中心才失败。要求填入时就检测（多花 1us 都好）。

## 设计

单一实现 `internal/workflow/param_validation.go`：
`ValidateNodeParams`（语法级）与
`ValidateNodeParamsInWorkspace`（+存在性）。两处复用：

1. `workflow.ValidateNode`：所有提交入口（canvas run、
   POST /api/workflows、模板运行、agent-ui）经 buildWorkflow →
   Validate，填错的值在提交时被拒，不再 mid-run 失败。
   例外：`missing_param_value`（必填未填）不在 ValidateNode
   拦截——内部构造节点可能运行时由上游填充；它由画布
   problems / canvas run 拦截。
2. `internal/api/canvas_api.go` `canvasProblems`：Server 版带
   workspace 做存在性检查；已知 `{{param.x}}` 先代入真实值再
   校验；problems 增加 `field` 与 `severity`（error 阻断
   runnable/run，warning 只提示）。canvas run 返回完整
   problems 列表。

## 校验覆盖

- 路径类：file（path/from/to/plan[]）、tool（path/dir）、
  doc_extract（path + txt/md/pdf 扩展名）、memory_read path、
  approval files[]（仅语法）。
  - 自然语言启发式：句号/问号/换行、请/帮我/怎么/什么/能不能
    等请求词（无路径分隔符时）、≥4 词长句、吗/呢/吧 结尾 →
    硬错误 `path_looks_like_sentence`；中文长串/带空格中文 →
    警告（真文件名可含空格与中文，不误杀）。
  - 非法字符 `< > : " | ? *`、NUL → 硬错误。
  - 输入类（read/list/walk/trash/from/dir/doc_extract）必须
    存在且文件/目录类型对 → `path_not_found` 硬错误。相对
    路径以 workspace 为根、绝对路径按原样，与 handler 解析
    一致；Windows 绝对路径在非 Windows 上跳过存在性。
  - 输出类（write/to）：父目录不存在 → 警告（handler 会
    MkdirAll，不阻断）；父路径是文件 → 硬错误；目标已存在
    且未开 overwrite → 警告。
- URL 类：fetch url/urls（>3 警告）、http url、browser
  open_page url、act navigate args.url：须 http(s) 且有 host。
- 数值：max_bytes/max_entries(≤2000)/offset/limit/timeout_ms/
  delay_seconds(≤24h)/count(1–100)/batch_size/max_iterations
  (1–100)/top_k(1–50)/args.ref，非数字或越界硬错误。
- 枚举：role、http method、search language/time_range、
  browser action、condition/condition_loop op（数值条件 arg
  须数字）、aggregator mode、schedule cron 5 段。
- 必填：file path/from/to、doc_extract path、fetch/http/
  browser url、tool program/script 未填 → problems 硬错误。
- loop/condition_loop 子图节点递归校验。
- 不误报：值含 `{{...}}`（binding / {{param.x}} 未知 /
  {{_item}} / {{iteration}}）一律跳过；已知 param 值代入后
  按真实值校验。

## 验证

- 新增 `internal/workflow/param_validation_test.go`（5 测试：
  自然语言、占位符跳过、存在性、URL/数值/枚举、子图递归）
  与 `internal/api/canvas_param_validation_test.go`（problems
  结构/severity/runnable/param 代入）全过。
- 回归：`go test ./internal/workflow/... ./internal/api/...
  ./internal/compose/... ./internal/scheduler/...` 全过；
  `go vet` api+workflow 过。cache 在 ~/workspace/.tmp-v030。

## 未覆盖 / 注意

- POST /api/workflows 等非 canvas 提交入口：语法级错误经
  Validate 拒绝，但返回的是 `invalid_workflow` 错误消息而非
  problems 数组；存在性检查只在 canvas problems/run（提交
  入口文件不在本路所有权内）。如需统一，主 agent 可在
  routes/agent_ui 提交前调用 canvasProblems 同款校验。
- custom 节点 config.inputs 语义由定义决定，未做路径/URL
  推断；skill/mcp preset 存在性仍靠注册表运行时校验。
- 前端未改：problems 新增 field/severity，UI 可按 severity
  区分红/黄、按 field 高亮对应参数框（主 agent 前端路）。
