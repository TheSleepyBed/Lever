# 自定义节点（Custom Nodes）接口

用户或 agent 可定义自定义节点：名称、输入字段定义、输出端口（数量与
名称）、执行方式（`prompt` / `code` / `http` 三选一）。注册后出现在
画布节点库「自定义」分类，点击即可拖入（添加）到画布；定义持久化在
`data/custom-nodes.json`（0600，原子写，随备份快照）。

实现：`internal/customnode`（schema/校验/持久化）、
`internal/api/custom_nodes.go`（API）、
`internal/compose/handlers_custom.go`（执行，委托现有 llm/code/http
handler）、前端 `Canvas.vue` 节点库入口 + `nodeSchema.js` 动态参数表单。

## 定义 schema

```json
{
  "id": "price-format",              // 可选；agent 可自选 slug ^[a-z][a-z0-9_-]{1,63}$，缺省服务端生成 cn_<32hex>
  "name": "价格格式化",               // 必填，≤80 字，库内不重名（不区分大小写）
  "description": "把金额格式化",      // 可选 ≤500 字
  "color": "#00897b",                // 可选 #rrggbb，画布卡片颜色
  "created_by": "agent",             // 可选 user|agent，仅溯源
  "inputs": [                        // 输入字段定义，≤32 个；也可写 ["text"] 简写
    {"name": "amount", "label": "金额", "type": "number",
     "required": true, "default": 0, "description": "…"}
  ],                                 // type: text|number|boolean|json
  "outputs": [{"name": "formatted"}, {"name": "raw"}],
                                     // 输出端口，1..16 个，名称即端口名；也可写 ["formatted","raw"]
  "execution": {"kind": "code", "language": "python", "code": "…"}
}
```

执行方式三选一，只填对应字段（混填会被拒绝）：

| kind | 字段 | 执行语义 | 审批 |
|---|---|---|---|
| `prompt` | `prompt`（`{{字段名}}` 占位）、`role`（可选，默认 researcher） | 渲染后走 llm handler，占单模型租约 | L0 |
| `code` | `language`（python\|javascript）、`code` | 走 code handler：声明输入以 JSON 经 stdin 传入，stdout 输出 | **L3 每次审批**，受控执行非强沙箱 |
| `http` | `method`（默认 GET）、`url`、`headers`（可选）、`body`（可选）；url/body/headers 值可用 `{{字段名}}` | 走 http handler：SSRF 防护、响应截断 | **L3 每次审批** |

约束：

- 输入/输出名须匹配 `^[A-Za-z][A-Za-z0-9_]{0,63}$` 且不重复；
  输入名不能用保留名（`objective`/`prompt`/`approved`/`output`/
  `summary`/`status` 或 `_` 开头）。也不要用 `api_key`/`token` 等
  秘密样式的字段名——配方导出会按秘密键剥离。
- `headers` 里疑似凭据的键（Authorization/Cookie/*token*/*secret*/
  api-key 等）在注册时直接拒绝：定义会持久化并快照进配方，不能内嵌
  密钥。`url` 内嵌凭据同样拒绝。私网目标仍须节点
  `config.allow_private=true` 且经审批（定义本身不能放行）。
- 上限：定义 ≤200 条、prompt ≤32KB、code ≤64KB、body ≤64KB、
  请求体 ≤256KB。
- 服务端字段 `version`（从 1 起，PUT 递增）、`hash`
  （`sha256:` + 规范化定义内容的哈希）、`created_at`/`updated_at`
  由服务端生成，调用方传了也会被忽略。

## API（均需登录鉴权）

```
GET    /api/custom-nodes                  列表（完整定义，updated_at 倒序）
POST   /api/custom-nodes                  注册 → 201 {ok, custom_node}
GET    /api/custom-nodes/{id}             单个定义
PUT    /api/custom-nodes/{id}             全量替换（id 不可改，version+1，hash 重算）
DELETE /api/custom-nodes/{id}             从库删除（已拖入画布的节点带快照，不受影响）
POST   /api/custom-nodes/{id}/instantiate 画布节点模板 {ok, custom_node, node}
```

请求体可为裸定义，或 `{"custom_node": {...}}` / `{"node": {...}}`
包装。错误为统一 `{error:{code,message}}`：校验 400（稳定
`custom_node_*` code）、重名/id 冲突或库满 409、不存在 404。

注册示例（agent）：

```bash
curl -b cookies.txt -H 'Content-Type: application/json' \
  -X POST http://127.0.0.1:8787/api/custom-nodes -d '{
  "name": "一句话总结", "created_by": "agent",
  "inputs": [{"name": "text", "type": "text", "required": true}],
  "outputs": ["summary"],
  "execution": {"kind": "prompt", "role": "writer",
                "prompt": "用一句话总结：{{text}}"}}'
```

## 画布实例与执行

拖入画布（或用 instantiate 模板）生成节点：

```json
{"type": "custom", "preset": "<定义id>", "name": "价格格式化",
 "outputs": ["formatted", "raw"],
 "config": {
   "custom_node_id": "<定义id>",
   "custom_hash": "sha256:…",
   "custom_definition": { "...定义快照..." },
   "inputs": {"amount": 1234.5}}}
```

- **快照钉住**：执行以 `config.custom_definition` 快照为准并校验
  `custom_hash`，篡改即拒绝；库里改/删定义不影响已拖入的节点，
  配方导入导出也带快照（秘密键仍被剥离）。审批卡显示定义名、执行
  方式与钉住的哈希。
- 也可只按 id 引用（`preset`/`config.custom_node_id`，无快照）：
  执行时加载库中当前定义；因策略层看不到执行方式，一律按 L3
  审批（fail-closed）。定义已被删除则明确报错，不执行。
- 输入取值优先级：节点 `inputs`（上游绑定）> `config.inputs`
  （画布参数表单）> 定义 `default`；必填缺失、类型不符（数字/布尔/
  JSON 会做安全转换）在执行前报错。画布参数面板按声明字段动态生成
  表单（`nodeSchema.visibleFields`）。
- 输出端口：每个端口是画布上的一个 source handle（连线记录
  `source_port`），结果信封 `data.<端口名>` 即端口值，下游用
  `{{节点id.data.<端口名>}}` 绑定；`data.output` = 第一个端口。
  映射来源：delegate 信封 data 同名键 → 主文本（summary/stdout/
  body）解析出的 JSON 对象同名键 → 单端口时主文本本身。多端口
  未填满的端口列在 `data._custom_missing_outputs`，不编造。
  建议 code 节点 stdout 输出 JSON 对象、键名即端口名；prompt
  节点让模型在 data 里按端口名给值。
- 声明的 `side_effect` 不能降级：code/http 自定义节点即使声明
  `read_only` 也是 L3；prompt 为 L0（声明 `destructive` 仍 L4 禁止）。
- prompt 自定义节点占单模型租约（串行）；code/http 不占。
- 循环容器子图内同样可用（type=custom 正常校验/执行）。

## 前端入口

画布节点库新增「自定义」分类：列出已注册定义（名称/执行方式/入出
端口数），点击添加、✎ 编辑、× 删除，底部「＋ 新建自定义节点」表单
（名称/执行方式/对应字段/输入字段行 `名称:类型:required:标签`/
输出端口逗号分隔）。演示模式（`?demo=1`）用 localStorage 镜像同一
套 CRUD 并预置一个示例。
