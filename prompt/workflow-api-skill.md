---
name: workflow-api
description: 用 API 看/改/跑 Lever 工作流画布。用户提到工作流、画布、节点、模板参数、节点报错/缺失时主动触发。主 agent 与子 agent 均可调用。
trigger: proactive
---

# Workflow API

基址 `http://127.0.0.1:8787`，请求头 `X-Lever-Agent-Token: <token>`
（设置页获取或环境变量 LEVER_AGENT_TOKEN）。只用 agent token，
不用用户密码；审批决定/权限/设置接口 token 无权（403），
挂审批就停下等用户，不自批、不绕。

方法：先看现状 → 改 → 按 problems 的 fix 修到 runnable → 运行 → 读节点状态。报错读日志，不猜。

```bash
B="curl -s -H X-Lever-Agent-Token:$LEVER_AGENT_TOKEN -H Content-Type:application/json"
$B localhost:8787/api/canvas             # 节点/连线/参数/problems/runnable
$B localhost:8787/api/canvas/problems    # 只看问题清单
$B localhost:8787/api/node-types         # 节点 type/preset/端口
$B -X POST localhost:8787/api/canvas/nodes -d '{"type":"llm","name":"总结","objective":"一句话总结上游"}'
$B -X PATCH localhost:8787/api/canvas/nodes/<id> -d '{"objective":"新目标","inputs":{"folder":"/path"},"config":{"top_k":5}}'
$B -X DELETE localhost:8787/api/canvas/nodes/<id>
$B -X POST localhost:8787/api/canvas/edges -d '{"from":"a","to":"b"}'
$B -X DELETE 'localhost:8787/api/canvas/edges?from=a&to=b'
$B -X POST localhost:8787/api/canvas/params -d '{"folder":"/path"}'
$B -X PUT localhost:8787/api/canvas -d '{"name":"我的流","nodes":[...],"edges":[...],"params":[]}'
$B -X POST localhost:8787/api/canvas/run  # 不能跑返回 problems，修完再跑
$B localhost:8787/api/workflows/<id>/nodes
$B -X POST localhost:8787/api/workflows/<id>/cancel
$B localhost:8787/api/approvals          # 只读
$B localhost:8787/api/templates
$B -X POST localhost:8787/api/agent-ui/commands -d '{"action":"load_template","template_id":"<id>","wait_ms":3000}'
$B localhost:8787/api/recipes
$B -X POST localhost:8787/api/agent-ui/commands -d '{"action":"load_recipe","recipe_id":"<id>","wait_ms":3000}'
```

- 节点字段：id,type,preset,name,objective,role,inputs,config,timeout_ms,exposed,x,y。PATCH 按字段合并。
- 上游引用写 inputs：`{{节点id.output}}`、`{{节点id.data.键}}`；模板参数 `{{param.名}}`。不把上游结果复制进 objective。
- problems 每条有 code/message/fix/severity：error 阻断运行，warning 只提示。按 fix 修。
- 节点 status：queued/running/waiting_approval/completed/failed/skipped/cancelled。waiting_approval 是等用户批准，不重跑。
- type 只用 /api/node-types 里的；skill/mcp 的 preset 是已批准能力名。
- 删除/修改/写脚本/下载/工作区外路径挂审批是设计，不是 bug。
- 401：token 不对或已轮换，去设置页重取。403：本就无权，停下等用户。

错误日志位置：参数问题看 canvas problems；节点错误看
workflows/{id}/nodes 的 error_code/error_message/next_hint；
任务流看 tasks/{id} 的 stream/events；系统日志看诊断页与 data/logs/dsh.log。
