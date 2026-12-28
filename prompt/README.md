# Lever 提示词（prompt/）

主 agent 与子 agent 的全部 Markdown 提示词都在这个文件夹，方便
修改和审查。改完不用重新编译：运行时优先读磁盘上的
`prompt/*.md`（相对启动目录或可执行文件目录，也可用环境变量
`LEVER_PROMPT_DIR` 指定目录），读不到才用编译时嵌入的副本。
删掉某个文件 = 回退到嵌入的出厂版。

| 文件 | 用途 |
|---|---|
| main-agent.md | 主 agent 协作规则（dsh AGENTS.md 同步源） |
| main-chat.md | 对话中心讨论模式 system prompt |
| subagent-task.md | 子 agent 任务包装模板（{{role_prompt}} 等占位符，含节点错误日志位置） |
| subagent-direct.md | dsh 未就绪时直连降级说明 |
| subagent-<role>.md | 七个角色预设 system prompt（researcher/analyst/coder/reviewer/planner/operator/writer） |
| workflow-api-skill.md | 画布/节点 API skill（主/子 agent 主动触发，含错误日志读法） |
| node-llm.md / node-classifier.md / node-extractor.md | llm/分类/参数提取节点 system prompt |

角色的工具白名单与权限等级仍在 `configs/roles.yaml`（结构化
配置，不是提示词）；roles.yaml 里若写了 system_prompt 会覆盖
这里的角色文件。
