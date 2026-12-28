# Lever v0.16 — Release notes

**Small agents. Big tasks. One coordinated system.**

Full source code is in this repository (`cmd/`, `internal/`,
`frontend-src/`, `templates/`). Prebuilt packages:
`lever-windows-v0.16.zip`, `lever-linux-v0.16.zip`.

## Highlights

- Dual runtime: DeepSeek Harness (dsh) agent runtime + Go control plane
  with a hard single-model serial lease; disposable subagents with isolated
  contexts, structured result envelopes, fail-closed approvals.
- Workflow canvas: 28 node types with per-node hand-picked parameters
  (no generic prompt where none is needed), typed multi-ports
  (text / image / file / URL / JSON / code / envelope / approval /
  tool-result, labelled in-node, same-type connections only),
  condition true/false and classifier per-class branches, agent-defined
  custom nodes (custom inputs, output port count, prompt/code/http),
  Delete-key node removal, floating liquid-glass dock, mobile responsive.
- Capability panel is a hard switch inside the canvas dock: stays open on
  outside clicks, node click switches its parameters, disappears when
  leaving the canvas.
- Templates load directly onto the canvas (no parameter popup); missing
  parameters get a red node border with small missing-item text, missing
  capabilities are reported and block runs. All 13 templates rebuilt on
  typed ports. Zip import recognizes and imports every JSON workflow in
  the archive in one click; saved-recipes library with secret-stripping
  import/export.
- Chat center: discuss/task modes, Markdown + LaTeX, code copy, quote
  replies, token/s + context usage, history rail. Deep thinking is real
  state detection: queue/search/connect/first-token/reasoning/tool-call/
  answer/retry stages streamed over SSE with per-stage timing and
  silence counter; thinking output expands live and after completion.
- Reliability: transient provider errors (reset/502/503/524/530/empty)
  auto-retry, idle (not total) stream timeout, chat joins the
  single-model lease, context-overflow halve-and-retry, ACP read loop
  cannot hang, task idempotency keys, frontend polling to terminal
  state with retry buttons. Fix reports kept in `docs/fixes/`.
- Agent GUI-control API with in-package `API.md` so an agent can drive
  the interface from zero configuration.
- Skills-MCP: zip-package import, preview, hash-locked approval, manual
  switches, synced into dsh.
- Knowledge base / Wiki (BM25, optional embeddings), minimal browser with
  isolated profile, environment detection with one-click dsh config import.
- Bilingual README (English default + Chinese), English source comments.

## Notes

- Defaults fail-closed: `127.0.0.1:8787`, search/commands/remote off.
- v0.15/v0.16 reliability and thinking-state fixes were verified with a
  local mock model (fault injection); real-model and real Windows
  verification pending the maintainer's machine.
