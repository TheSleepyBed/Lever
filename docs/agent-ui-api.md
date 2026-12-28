# Agent 图形界面操控接口 + 工作流 zip 一键导入

给模型/agent 用的结构化接口：不用像素坐标、不用模拟点击，全部是
白名单动作 + JSON。所有接口都需要正常登录会话（与界面同一套
auth），本通道不授予任何新权限。

## 1. 发现与状态

```http
GET /api/agent-ui         # 能力清单：views、actions、端点、安全说明
GET /api/agent-ui/state   # 结构化快照：页面是否打开、当前页面/快照、
                          # 最近命令、队列/审批数、配方数、最近工作流
```

`state.ui.snapshot` 是页面桥接（`frontend-src/src/agentUi.js`）回报的
结构化界面状态：`view/title/headings/buttons/nav/node_count/
edge_count/viewport/theme/workflow_name/selected_node`。
这是「截图状态」，不是像素截图——Lever 自身界面没有像素截图通道；
需要真图时用极简浏览器打开 Lever 地址再走浏览器截图。

## 2. 发命令

```http
POST /api/agent-ui/commands
{"action":"open_view","view":"canvas","wait_ms":3000}
```

返回 `{ok, command:{id,action,status,detail,result}}`。
`status`：`acknowledged` 页面已执行；`dispatched` 已下发等回报；
`no_client` 当前没有打开的页面；`failed` 页面回报失败。
带 `wait_ms`（上限 10000）会等页面 ack 再返回；不带则轮询
`GET /api/agent-ui/state` 看 `recent_commands`。

| action | 参数 | 说明 |
|---|---|---|
| `open_view` | `view` | 打开页面。view ∈ chat/canvas/tasks/approvals/memory/knowledge/diag/settings/skills/browser/env/system |
| `load_recipe` | `recipe_id` | 配方库配方载入画布，**不运行** |
| `load_workflow` | `workflow_id` | 已有工作流载入画布查看，不运行 |
| `load_template` | `template_id` | 模板（无必填参时）载入画布预览，不运行 |
| `run_workflow` | `recipe_id` 或 `workflow_id` 或 `title+nodes+edges` | 服务端提交运行（与界面按钮相同的校验/策略/审批门），页面切到画布展示；`result.workflow_id` 为新运行 id |
| `run_current` | — | 运行画布当前内容（等同点运行按钮，需页面打开） |
| `cancel_workflow` | `workflow_id` | 取消工作流 |
| `select_node` | `node_id` | 画布选中节点 |
| `toast` | `message` | 页面弹提示（≤200 字） |
| `refresh` | — | 页面重新拉取数据 |
| `snapshot` | — | 页面回报结构化快照到 `state.ui.snapshot` |

安全边界：

- 没有 `eval` / 任意点击 / 任意 CSS 选择器动作，未知 action 直接 400。
- `load_*` 永不执行；`run_*` 仍走调度器策略与审批，审批节点照样挂起等人工批准。
- 无页面打开时 `open_view/load_*` 的意图记在 `state.ui.desired`，
  页面下次打开时桥接自动执行最近一次（每条命令只执行一次）；
  `run_current/toast` 不补执行，避免迟到误触发。
- 命令经现有 SSE（`GET /api/events`，`type:"ui_command"`）下发，
  页面经 `POST /api/agent-ui/report` 回报 presence/ack/快照
  （该端点是桥接专用，模型一般不用直接调）。

典型链路（导入后展示给用户确认，再运行）：

```bash
# 1) zip 预览（见下）→ 2) 批量存配方库 → 3) 载入画布给用户看
curl -b cookie.txt -X POST localhost:8787/api/agent-ui/commands \
  -d '{"action":"load_recipe","recipe_id":"rcp_xxx","wait_ms":3000}'
# 4) 用户确认后运行
curl -b cookie.txt -X POST localhost:8787/api/agent-ui/commands \
  -d '{"action":"run_workflow","recipe_id":"rcp_xxx","wait_ms":3000}'
# 5) 看状态
curl -b cookie.txt localhost:8787/api/agent-ui/state
```

## 3. 工作流 zip 一键导入

一个 zip 可含任意层级多个工作流 JSON，一次识别、逐个预览、
批量存入配方库。全程内存校验，不解压落盘、不执行。

```http
POST /api/workflows/import-recipe-zip   # 预览，不落盘
POST /api/recipes/import-zip            # 批量存配方库
```

三种请求形态任选：

```bash
# multipart（浏览器文件选择）
curl -b cookie.txt -F file=@workflows.zip localhost:8787/api/workflows/import-recipe-zip
# 原始 zip 字节
curl -b cookie.txt -H 'Content-Type: application/zip' --data-binary @workflows.zip \
  'localhost:8787/api/recipes/import-zip?select=a.json,sub/b.json'
# JSON base64（agent 友好）
curl -b cookie.txt -X POST localhost:8787/api/recipes/import-zip \
  -d '{"filename":"workflows.zip","zip_base64":"UEsDB...","select":["a.json"],"names":{"a.json":"我的流程"}}'
```

预览返回 `package`（sha256/条目数/ok-invalid-skipped 计数）与
`items[]`，每项 `{path,status,code,reason,name,node_count,
edge_count,preview}`：

- `ok`：合法工作流，`preview` 为清洗后配方（密钥/保留字段已剥离，
  与单文件导入同一道 `validateRecipe` 校验）；
- `invalid`：像工作流（有 nodes）但校验失败，`code/reason` 说明；
- `skipped`：非 JSON、无 nodes 的普通 JSON、嵌套 zip、打包垃圾
  文件——列出但不算失败。

批量存：`select` 指定要存的 path（不带 = 全部 ok 项），`names`
可改名；重名自动加 ` 2/3` 后缀；选了 invalid/不存在的 path 会
进 `failed[]` 报告，其余照存；配方库容量不足时整批拒绝
（409，不存任何一条）。返回 `saved[{path,recipe}]` + `failed[]`。

整包拒绝（400）的情形：zip-slip 路径（`../`、绝对路径、盘符、
反斜杠穿越）、符号链接、加密条目、重复路径、条目 >500、包
>20MB、解压总大小 >50MB、单文件压缩比 >200（zip 炸弹）、
JSON 候选 >100。单个配方仍受 1MB / 节点数 / 节点类型 / DAG
等原有校验。

前端接线说明：画布导入弹窗接 zip 时，文件选择接受 `.zip` 后
调预览接口逐个展示 `items`（勾选 ok 项），确认后调批量存接口
带 `select`；单文件 `.json` 仍走原 `/api/workflows/import-recipe`。
