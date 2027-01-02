# Lever v0.41 — Browser & Agent architecture

**Small agents. Big tasks. One coordinated system.**

Lever helps a small local model get complex work done. A main agent breaks a task into smaller parts and hands them to sub-agents one at a time. Each sub-agent starts fresh, does its part, and reports back. You can watch everything happen in the web interface and approve anything risky before it runs.

## v0.41 — Browser & Agent architecture

- **Browser Lifecycle Manager + Playwright Worker** — The agent browser is now run by a lifecycle manager: one session, one profile, explicit start/stop, and every page operation bound to a page ID. A bundled Playwright worker (Node.js required on the machine; Chromium/Chrome/Edge auto-detected) owns the browser process, so Windows no longer spawns stray windows; the legacy CDP runtime stays available as a fallback in Settings.
- **Approvals that execute** — Generic send buttons and ordinary form Enter no longer block on approval (payment, delete, upload and password actions still do). When you do approve a browser action, the server executes that exact call immediately — the agent does not retry it, it just re-reads the page.
- **Scrolling that moves the pane** — `browser_scroll` now finds the actual scrollable pane (chat UIs scroll an inner container, not the window), verifies the offset changed, and falls back to a real mouse wheel; clicks hit-test for overlays instead of silently clicking them.
- **English mode** — Switch the interface to English and the high-frequency backend messages follow: error toasts, approval cards and environment-check items are bilingual, while agent prompts stay English-only.
- **Context compaction for sub-agents** — dsh now gets tuned compaction (trigger at 75% of the context window, recent tail kept verbatim) plus tool-result pruning, so long sub-agent tasks compact instead of overflowing. Parameters live in `config.toml` under `[dsh]` and on the settings page.
- **One conversation, one main agent** — Discussion and work mode now share the same conversation history. Switch modes freely; the main agent remembers the goals and constraints you already agreed on. Sub-agents still start fresh with only the task package the main agent gives them.
- **Plan first, confirm, then run** — The main agent answers with its analysis and a plan in plain language first. When work is needed, it shows a proposal with a green confirm button. Nothing runs until you confirm. Edit the plan and the old proposal can no longer be confirmed; confirming twice never starts the work twice.
- **Clear results** — Sub-agents report back in a fixed format, the main agent checks the result against the plan, and you get a short readable summary. Internal data stays in the task centre, not in your chat.
- **Workflows only when they pay off** — For repeatable work the main agent can propose a workflow. Confirming saves it to the workflow page; it does not run until you open it and run it yourself. One-off jobs stay one-off.
- **Browser 2.0** — The agent browser is now an independent MCP module, built in and on by default; you can turn it off in Settings and its tools disappear. Each agent gets its own isolated session with its own profile, screenshots reach the model as real images, and a compact accessibility snapshot lets text-only models read pages cheaply. Page content is treated as untrusted data, private-network requests are blocked before they are sent, uploads always need your approval, downloads stay in a controlled folder, and a human handoff flow lets you take over a page and hand it back. Five browser skills (browser, web research, web form, web extraction, file download) teach agents how to use it.
- **One settings source** — `config.toml` is now the single source of truth. The settings page shows every option (94 keys), including which browser kernel to use (auto, Edge, Chrome or Chromium) and the kernel actually detected. Secrets are typed into password fields and stored separately, never shown back. Settings are labelled by when they take effect: immediately, next browser/dsh start, or after a restart.
- **Design cleanup** — No purple anywhere; blue is the accent colour. Layouts no longer force two columns to fill the screen, and cards give way to whitespace, type and alignment. The settings page and browser page adapt to window size with full background coverage.
- **Database upgrade (schema v6–v8)** — Conversations, main-agent phase and proposals are stored in the database. The upgrade is additive, keeps a pre-migration snapshot for rollback, and an old binary refuses to open a newer database instead of guessing.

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
