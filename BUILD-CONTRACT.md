> **历史文档（2026-12-27 并行开发期契约快照）**：节点类型/API/路径等
> 已与现状脱节，仅保留备查，**不要当现状引用**。现状以 `HANDOVER.md`、
> `README.zh-CN.md`、`API.md` 为准。

# Build contract (2026-12-27 overnight build)
Repo: ~/workspace/Lever (Go 1.23, deps locked: modernc sqlite, x/crypto, x/sys only; add no new deps without need)
Baseline docs: ~/workspace/agent-tool-research/{最终版工程任务清单.md,私有Agent工具-最终版完整实现方案.md,协作MCP与图形工作流-蓝图.md,dsh-P1尖峰实测.md}
Model endpoint: https://ai.2766666.xyz/v1 no key, model qwen4-35B-A3B-Uncensored (actual id qwen4-35b-a3b-custom-qwen4-35b-a3b-uncensored). Requests strictly serial, minimal count, user asleep - no load testing. Prefer mock/fake in tests; real calls only few, short.
dsh: @deepseek-ai/dsh@0.3.0-rc.5 approved installed in VM (find where spike put it, see report). Official config only, no fork.
Security: secrets never in package/logs/UI plaintext; approval fail-closed; PowerShell pure ASCII; unknown config keys fail-closed.
Envelope: {"status":"ok|failed|needs_approval","summary":"...","artifacts":[],"next_hint":""}
Task states: queued,planning,running,waiting_approval,completed,failed,cancelled,unknown
Node types: llm,tool,skill,mcp,search,fetch,browser,approval,memory,file
Roles: researcher,analyst,coder,reviewer,planner,operator,writer
Collab MCP tools: dispatch,wait,status,cancel,get_result,run_collaboration
API (all auth except healthz/login/setup): /api/tasks CRUD+cancel, /api/workflows, /api/templates, /api/approvals(+approve/reject), /api/settings/model GET/PUT/test, /api/capabilities, /api/browser/status, /api/memory, /api/system, /api/events (SSE), /api/diagnostics, /api/backup
Frontend: MD3 static single-page embedded; left rail: 对话/工作流画布(主栏)/任务/审批/记忆/诊断/设置/Skills-MCP/浏览器; canvas ComfyUI/Kano style node graph + right panel tabs (缺失能力/引用模型/节点参数) + 表单运行双模式 + 让模型现做入口; chat separate from workflow.
Each agent: only edit owned dirs, run gofmt+go vet+go test on owned packages, report files/tests/unverified. Do not edit go.mod unless essential (report instead).
