# Lever Agent API

给模型/agent 调用的接口汇总。**覆盖范围：这是 agent 子集，不是全量
路由表**——只收录画布 / agent-ui / 自定义节点 / zip 导入导出 / 配方 /
工作流 / 模板 / 审批；tasks、chat、memory、knowledge、browser、
settings、system 等界面接口未收录，需要时以 `internal/api/` 的路由
注册为准。全部接口与 Web 界面同一套登录会话鉴权
（先 `POST /api/login` 拿 cookie），不授予任何新权限；运行类动作仍走
调度器策略与审批门，审批节点照样挂起等人工批准。错误统一
`{error:{code,message}}`。

细节文档：`docs/agent-ui-api.md`（图形界面操控 + zip 导入）、
`docs/custom-nodes.md`（自定义节点）。

## 0. 画布 API（小模型首选，见 workflow_api_skill.md）

```http
GET    /api/canvas                 # 当前画布节点/连线/参数 + problems[] + runnable
PUT    /api/canvas                 # 整体替换 {name,nodes,edges,params}
GET    /api/canvas/problems        # 缺失/报错清单（每条带 fix）
POST   /api/canvas/nodes           # 加节点 {type,...}（id 可省略）
PATCH  /api/canvas/nodes/{id}      # 改节点字段（inputs/config 按字段合并）
DELETE /api/canvas/nodes/{id}      # 删节点（连线自动清）
POST   /api/canvas/edges           # 连线 {from,to}
DELETE /api/canvas/edges?from=&to= # 删连线
POST   /api/canvas/params          # 填模板参数 {name:value}
POST   /api/canvas/run             # 运行当前画布（不能跑返回 problems）
GET    /api/node-types             # 全部节点 type/preset/端口
GET    /api/workflows/{id}/nodes   # 每节点 status/error_code/error_message/output
```

画布相对路径：`frontend-src/src/components/Canvas.vue` +
`frontend-src/src/App.vue`（S.nodes/S.edges）。

## 1. 图形界面操控（agent-ui）

不用像素坐标、不用模拟点击：白名单动作 + JSON。

```http
GET  /api/agent-ui          # 能力清单：views、actions、端点、安全说明
GET  /api/agent-ui/state    # 结构化快照：页面/当前视图/最近命令/队列/配方数
POST /api/agent-ui/commands # 发命令，body {"action": "...", ...}
```

命令带 `wait_ms`（上限 10000）会等页面 ack 再返回；`status` 为
`acknowledged` / `dispatched` / `no_client` / `failed`。无页面打开时
`open_view/load_*` 意图记在 `state.ui.desired`，页面下次打开自动执行
最近一次；`run_current/toast` 不补执行。

| action | 参数 | 说明 |
|---|---|---|
| `open_view` | `view` | 打开页面：chat/canvas/tasks/approvals/memory/knowledge/diag/settings/skills/browser/env/system |
| `load_recipe` | `recipe_id` | 配方载入画布，**不运行** |
| `load_workflow` | `workflow_id` | 已有工作流载入画布查看，不运行 |
| `load_template` | `template_id` | 模板载入画布预览，不运行 |
| `run_workflow` | `recipe_id` 或 `workflow_id` 或 `title+nodes+edges` | 服务端提交运行（同界面校验/策略/审批），`result.workflow_id` 为新运行 id |
| `run_current` | — | 运行画布当前内容（需页面打开） |
| `cancel_workflow` | `workflow_id` | 取消工作流 |
| `select_node` | `node_id` | 画布选中节点 |
| `toast` | `message` | 页面弹提示（≤200 字） |
| `refresh` / `snapshot` | — | 页面重拉数据 / 回报结构化快照到 `state.ui.snapshot` |

没有 `eval` / 任意点击 / 任意选择器，未知 action 直接 400。
`state.ui.snapshot` 是结构化状态（view/buttons/node_count/…），不是像素
截图；要真图用极简浏览器打开 Lever 地址再走浏览器截图。

## 2. 自定义节点（custom-nodes）

定义名称、输入字段、输出端口与执行方式（`prompt`/`code`/`http` 三选一），
注册后出现在画布节点库「自定义」分类。完整 schema 与约束见
`docs/custom-nodes.md`（code/http 每次 L3 审批、headers/url 不得内嵌凭据、
快照钉住 hash 等）。

```http
GET    /api/custom-nodes                  # 列表（完整定义）
POST   /api/custom-nodes                  # 注册 → 201 {ok, custom_node}
GET    /api/custom-nodes/{id}             # 单个定义
PUT    /api/custom-nodes/{id}             # 全量替换（version+1，hash 重算）
DELETE /api/custom-nodes/{id}             # 删除（已拖入画布的节点带快照，不受影响）
POST   /api/custom-nodes/{id}/instantiate # 画布节点模板 {ok, custom_node, node}
```

```bash
curl -b cookie.txt -H 'Content-Type: application/json' \
  -X POST http://127.0.0.1:8787/api/custom-nodes -d '{
  "name": "一句话总结", "created_by": "agent",
  "inputs": [{"name": "text", "type": "text", "required": true}],
  "outputs": ["summary"],
  "execution": {"kind": "prompt", "role": "writer",
                "prompt": "用一句话总结：{{text}}"}}'
```

## 3. 工作流 zip 一键导入

一个 zip 可含任意层级多个工作流 JSON，一次识别、逐个预览、批量存入
配方库。全程内存校验，不解压落盘、不执行。画布导入弹窗选 `.zip`
走同一对接口。

```http
POST /api/workflows/import-recipe-zip   # 预览，不落盘
POST /api/recipes/import-zip            # 批量存配方库
```

三种请求形态任选：multipart `file=@x.zip`（可带 `select` JSON 数组 /
逗号列表、`names` JSON）、原始 zip 字节（`Content-Type:
application/zip`，`?select=a.json,sub/b.json`）、JSON
`{"filename","zip_base64","select":[...],"names":{path:name}}`。

预览返回 `package`（sha256/计数）与 `items[]`
`{path,status,code,reason,name,node_count,edge_count,preview}`：
`ok` 合法（preview 已剥离密钥/保留字段）、`invalid` 像工作流但校验
失败、`skipped` 非工作流文件。批量存：`select` 指定 path（不带 =
全部 ok），`names` 可改名，重名自动加 ` 2/3` 后缀，选了 invalid/
不存在的进 `failed[]` 其余照存，容量不足整批 409 不存任何一条。
返回 `saved[{path,recipe}]` + `failed[]`。

整包拒绝（400）：zip-slip/符号链接/加密条目/重复路径、条目 >500、
包 >20MB、解压总大小 >50MB、单文件压缩比 >200、JSON 候选 >100。

## 4. 配方（recipes）

配方 = 可复用的工作流定义（name/version/nodes/edges），存配方库，
导入导出时剥离密钥与保留字段。

```http
GET    /api/recipes                  # 列表
POST   /api/recipes                  # 新建 {name, recipe}（校验后存）
GET    /api/recipes/{id}             # 单个（含 preview）
PATCH  /api/recipes/{id}             # 改名 {name}
PUT    /api/recipes/{id}             # 全量替换 {name, recipe}
DELETE /api/recipes/{id}             # 删除
POST   /api/recipes/{id}/duplicate   # 复制一份
POST   /api/workflows/import-recipe  # 单文件导入预览 {text}（≤1MB，不落盘不执行）
POST   /api/recipes/export-zip       # 导出多选：{ids:[...]} → zip 下载
```

导出多选（v0.23）：`POST /api/recipes/export-zip`，body
`{"ids":["配方id",...]}`（画布「已保存配方」勾选导出走同一接口）。
成功返回 `application/zip` 附件 `lever-workflows.zip`，包内每个配方
一个 `<名称>.json`（重名自动加 `-2/-3` 后缀，名称中的路径非法字符
替换为 `_`；内容为剥离密钥后的 preview，与单文件导出一致）。
`ids` 为空 → 400 `no_selection`；所选 id 全部不存在 → 404
`not_found`；个别 id 不存在则跳过、其余照常导出。导出的 zip 可用
上面第 3 节的导入接口一键导回。

## 5. 工作流（workflows）

```http
GET    /api/workflows                 # 最近工作流列表
POST   /api/workflows                 # 提交运行 {title, nodes, edges}
GET    /api/workflows/{id}            # 单个状态/结果
POST   /api/workflows/{id}/cancel     # 取消（DELETE 同义）
POST   /api/workflows/text2workflow   # 一句话 → 模板匹配生成工作流预览
GET    /api/templates                 # 内置模板列表
GET    /api/templates/{id}            # 模板详情
POST   /api/templates/{id}/run        # 按模板运行
GET    /api/approvals                 # 待审批列表
POST   /api/approvals/{id}/approve    # 批准（reject 为拒绝）
```

典型链路：zip 预览 → 批量存配方库 → `load_recipe` 载入画布给用户
确认 → `run_workflow` 运行 → `GET /api/agent-ui/state` 或
`GET /api/workflows/{id}` 看状态。
