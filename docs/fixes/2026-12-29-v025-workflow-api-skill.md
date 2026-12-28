# v0.25 workflow_api_skill + 画布 API

## 问题
画布节点只在浏览器状态里，agent 能载入/运行，却读不到当前画布、
改不了单个节点数据、拿不到结构化缺失/报错清单，小模型上手难。

## 修复
- 新增 workflow_api_skill.md（简洁直接：看画布/改节点/填参数/
  查 problems/运行/查节点报错，含画布相对路径），出厂内置
  skills/workflow-api/SKILL.md，主动触发，主/子 agent 可调用；
  启动时自动注册+批准+启用并同步 dsh，用户关掉后保持关闭。
- 重写画布 API 模块 internal/api/canvas_api.go：服务端画布草稿
  data/canvas.json，GET/PUT /api/canvas、节点增删改、连线、
  params 填写、problems[]（code+node_id+fix）、/run、
  /api/node-types、/api/workflows/{id}/nodes。
- 前端画布与草稿双向同步：UI 改动 debounce PUT，API 改动经
  load_canvas 命令重绘；修复演示节点覆盖草稿的同步竞态。

## 验证（真模型）
- 隔离实例 + ai.2766666.xyz qwen4-35b：GET 空画布 problems、
  加 start+llm 节点、missing_param 拦截运行、填 params 后
  runnable、run 后 llm 节点 44s 完成有输出。
- Skills 页 workflow-api 已批准/启用/dsh 已同步；画布截图
  42-v025-canvas.png、43-v025-skills.png。
- go vet ./...、go test ./... 全过，前端 build 过。

未验证：Windows 真机。
