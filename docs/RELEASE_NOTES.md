# Lever v0.40

**Small agents. Big tasks. One coordinated system.**

Lever helps a small local model get complex work done. A main agent breaks a task into smaller parts and hands them to sub-agents one at a time. Each sub-agent starts fresh, does its part, and reports back. You can watch everything happen in the web interface and approve anything risky before it runs.

## What is in this release

- **Chat** — Talk to the main agent, or give it a task and watch the sub-agent work. Thinking, tool calls, and answers all stream in as they happen.
- **Workflow canvas** — Build workflows by connecting nodes on a canvas. There are 28 built-in node types, and you can add your own. If a node is set up wrong, the canvas tells you before you run it, not after it fails.
- **Task and approval centres** — See every task, what each sub-agent is doing, and approve or reject risky actions from one place. Approval cards also pop up on the canvas when a workflow needs your decision.
- **Permissions** — Three modes: read-only, approval, and full access. Work inside your workspace runs without approval. A path outside the workspace asks once and is remembered after that.
- **Knowledge base and browser** — Search your own documents, and let agents open web pages when a task needs it.
- **Skills and MCP** — Import skill and MCP packages from zip files, turn them on or off, and keep them in sync.
- **Editable prompts** — All agent prompts live in the `prompt/` folder. Edit them in any text editor; no rebuild needed.

## v0.40 cleanup (architecture, no behaviour change)

- **State cleanup migration (schema v5)** — eight dead tables and three dead columns are dropped on upgrade, and the task-approval status column gains a CHECK constraint. A pre-migration snapshot is kept for rollback; if an old database holds an unknown approval status, the upgrade stops and leaves the database untouched instead of guessing.
- **approvals.json retired** — approval cards live only in the database now. Old files are still imported once on upgrade; `lever export-approvals` writes a read-only legacy copy for downgrade.
- **Backup scope fixed** — backups cover the database and user content only (no secrets, no approvals.json), carry format/schema/app versions, and refuse to restore a newer-schema snapshot. Restoring asks for a restart.
- **Node handlers split by category** — the former single handlers package is now ten category packages over one shared nodekit seam; node behaviour is unchanged.
- **One version number** — the binary, API, backup manifest, README and packages all report v0.40 from a single source; `lever -version` prints it.

## Getting started

Download the package for your system, unzip it, and run the program:

- Windows: double-click `lever-windows.exe`
- Linux: run `./lever-linux`

Then open http://127.0.0.1:8787 in your browser and follow the setup steps. You will need a local model with an OpenAI-compatible API. DeepSeek Harness (dsh) is used for sub-agent tasks; if it is not installed, Lever will ask before downloading it, and chat still works without it.

## Notes

- The full source code is in this repository.
- This is an early release. It works well for daily use, but some parts are still being polished. Please report problems with as much detail as you can.
