# Lever

**Small agents. Big tasks. One coordinated system.**

[English](README.md) | [中文](README.zh-CN.md)

Current release: **v0.30** — see [docs/RELEASE_NOTES.md](docs/RELEASE_NOTES.md).

Lever lets a capability-limited local model complete complex work under strict
resource limits, through reliable tool calling, task decomposition, state
management and error recovery.

## Source code

This repository contains the full source code:

- `cmd/agent/` — daemon entry point (single Go binary)
- `internal/` — Go control plane: scheduler, single-model serial lease,
  approvals (fail-closed), workflow DAG engine (28 built-in node types + custom nodes), knowledge
  base / Wiki, browser tools, Skills-MCP registry, state and security
- `frontend-src/` — Vue 3 + Vue Flow web UI source (`npm run build` rebuilds
  `frontend/dist`, which is embedded into the Go binary)
- `templates/` — 13 built-in workflow templates (JSON recipes); templates
  needing extra capabilities (dsh, a non-bundled skill, SearXNG) say so
  in the first line of their description
- `server/` — collaboration MCP server, DeepSeek Harness profile template, deployment examples
- `prompt/` and `skills/` — agent prompts and built-in skills, editable on disk
- `docs/` — design and feature documents

Prebuilt packages are published on the
[Releases page](https://github.com/TheSleepyBed/Lever/releases):
`lever-windows-v0.30.zip` and `lever-linux-v0.30.zip`
(versioned file names, single top-level `Lever/` folder; built by
`scripts/package.sh` / `scripts/package.ps1`, which assert that no
runtime data, secrets, node_modules or screenshots enter the package).

## Architecture

Dual runtime, no fork of upstream:

- **DeepSeek Harness (dsh)** — official runtime for the agent loop, model
  calls, tools and ACP subagents. Lever auto-detects a local dsh, lets you
  set a manual path, and only offers a pinned, hash-verified download when
  none is found. Without dsh, the main chat degrades to direct model calls.
- **Go control plane** — scheduling with a hard single-model serial lease
  (one session talks to the model at a time), approvals, state, resources,
  memory and security. The main agent dispatches disposable subagents with
  isolated contexts, then sleeps; results return as structured envelopes.
- **Collaboration MCP + local Web UI** — chat center (discuss / task modes),
  workflow canvas with a floating liquid-glass dock, task center, approvals,
  memory, knowledge base, diagnostics, settings, Skills-MCP, minimal browser,
  environment check, system/backup.

Defaults are fail-closed: binds `127.0.0.1:8787`, search off, commands off,
remote access off; approval levels L0/L1 auto, L2/L3 require approval,
L4 forbidden.

## Quick start

1. Prepare any OpenAI-compatible local model endpoint (Strata, llama.cpp,
   Ollama, ...) and note its `base_url` (usually ending in `/v1`) and model id.
2. Copy `config.example.toml` to `config.toml`; set `[model]` `base_url`
   and `name`. Or set the model API later in the Web UI settings (applies
   immediately), or one-click import it from your dsh config on the
   environment page.
3. Run:

```bash
./lever-linux -config config.toml        # Linux
lever-windows.exe -config config.toml    # Windows
```

Open `http://127.0.0.1:8787`. On first run, use the one-time code in
`data/setup-code.txt` plus a new password to initialize login.

Build from source: Go 1.23+ (see `go.mod`) (`go build ./cmd/agent`) and Node for the
frontend (`cd frontend-src && npm install && npm run build`).

## Highlights

- 28 built-in workflow node types in 6 categories, plus custom nodes, loop / condition-loop containers,
  timers, cron triggers, prompt stacking, dispatch (one disposable subagent
  per iteration), saved recipes library, import/export with secret stripping.
- Chat center: Markdown + LaTeX rendering, code blocks with copy, quote
  replies, collapsible deep-thinking with current-call label, token/s and
  context usage, floating history rail, drag-and-drop attachments.
- Knowledge base: txt/md/pdf import, BM25 (Chinese bigrams) with sources,
  optional embedding fusion; Wiki with human-confirmed model candidates.
- Minimal browser: isolated profile with cookies and real UA, DOM source
  lookup, coordinate mouse, grid screenshots.
- Skills-MCP: zip-package import (default `.zip`), preview, hash-locked
  approval, manual enable switches, synced into dsh.
- Apple-style spring animations, liquid-glass dock, dark/light themes,
  mobile-responsive layout.

See [README.zh-CN.md](README.zh-CN.md) for the full Chinese manual.
