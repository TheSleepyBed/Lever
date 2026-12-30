# Lever Prompts (prompt/)

All Markdown prompts for the main agent and sub-agents live in this
folder, for easy editing and review. No recompilation is needed
after editing: at runtime the on-disk `prompt/*.md` files are read
first (relative to the startup directory or the executable
directory; the `LEVER_PROMPT_DIR` environment variable can also
specify the directory), and the copy embedded at build time is
used only when no disk copy can be read. Deleting a file = falling
back to the embedded factory version.

| File | Purpose |
|---|---|
| main-agent.md | Main-agent collaboration rules (sync source for dsh AGENTS.md) |
| main-chat.md | Chat-centre discussion-mode system prompt |
| subagent-task.md | Sub-agent task wrapper template ({{role_prompt}} and other placeholders, including where node error logs live) |
| subagent-direct.md | Direct-connection fallback notes for when dsh is not ready |
| subagent-<role>.md | Seven role-preset system prompts (researcher/analyst/coder/reviewer/planner/operator/writer) |
| node-llm.md / node-classifier.md / node-extractor.md | llm / classifier / parameter-extraction node system prompts |

Role tool whitelists and permission levels still live in
`configs/roles.yaml` (structured config, not prompts); a
system_prompt written in roles.yaml overrides the role file here.
