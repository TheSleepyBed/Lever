# Lever v0.30 — Release notes

**Small agents. Big tasks. One coordinated system.**

Full source code is in this repository (`cmd/`, `internal/`,
`frontend-src/`, `templates/`). Prebuilt packages:
`lever-windows-v0.30.zip`, `lever-linux-v0.30.zip`.

## Highlights

- v0.30 frontend timing: SSE events now drive debounced refresh
  (approvals/tasks/nodes appear in ~300ms), every page refreshes
  on entry, canvas draft pulls remote agent edits, workflow
  polling survives reloads; canvas approval dock reviewed and
  rebuilt (queue head, full blast-radius info, liquid glass,
  humanized risk, L3 danger button, non-canvas banner).
- Node parameter validation at fill/submit time: natural-language
  or nonexistent paths, bad URLs/numbers/enums are canvas
  problems (error blocks run, warning advises) instead of
  failing at execution; problems bar on the canvas.
- Chat centre fully streaming: main-agent thinking/answer and
  sub-agent task thinking/tool/output stream as Markdown with a
  smooth word-reveal animation.
- All main/sub-agent prompts consolidated in prompt/ (editable
  on disk without recompiling, embedded fallback), including
  where sub-agents read node error logs.

- v0.29 task centre: 2-column card grid; terminal task/workflow
  cards can be deleted (plus bulk clear); cancelling a task also
  cancels its pending approval card; each card has a collapsed
  sub-agent stream box (tool actions / thinking / output,
  Markdown-rendered, scrollable, live while running). Binaries
  are built with -trimpath -ldflags="-s -w" (v0.27 packages were
  ~6MB larger from unstripped debug symbols). See
  docs/fixes/2026-12-29-v029-task-centre.md.

- v0.28 approval card visibility: status poll now refreshes
  /api/approvals (previously only initial load, so a workflow
  suspending after page load showed waiting on canvas but an
  empty approval centre); approval cards pop up docked at the
  canvas bottom (approve once / always allow / reject) without
  leaving the workflow. See docs/fixes/2026-12-29-v028-审批卡不显示.md.

- v0.27 review-fix release: fixes from the 2026-12-29 full-codebase
  review (logic, security, concurrency, frontend, structure/packaging).
  Structure/packaging: scripted packaging with hard assertions
  (scripts/package.sh + package.ps1; no data/secrets/node_modules/
  screenshots in packages), CI release packages unified with the
  delivery spec (versioned names, top-level Lever/, frontend built in
  CI), templates that need extra capabilities now declare it up front,
  scheduled-patrol dead interval parameter removed, config defaults
  aligned with the code, .gitignore gaps closed. Backend/frontend
  fixes are detailed in docs/fixes/2026-12-29-v027-*.md.
  NOTE: Windows real-device verification of v0.27 is still pending;
  please report any regression against v0.26.

- v0.26 handover + rename: full handover doc HANDOVER.md in the
  project root; project folder renamed private-agent -> Lever
  (package top folder is now Lever/); references updated.
  Functionality identical to v0.25.

- v0.25 workflow API skill + canvas API: factory skill
  `workflow-api` (skills/workflow-api/SKILL.md, proactive trigger,
  main + sub agents) ships registered/approved/enabled and syncs
  to dsh. New small-model canvas API: GET/PUT /api/canvas,
  node add/patch/delete, edges, params fill, problems[] with fix
  hints, POST /api/canvas/run, GET /api/node-types,
  GET /api/workflows/{id}/nodes (per-node status/error/output).
  UI canvas syncs to the server draft; API edits redraw the page.
  See workflow_api_skill.md and docs/fixes/2026-12-29-v025-workflow-api-skill.md.

- v0.24 organize folders outside the workspace: outside paths
  suspend for approval (card shows the path; approve once or
  always-allow whitelist), readonly denies, full access allows;
  file tools only run inside approved/whitelisted roots. Folder
  organize template now feeds the real file list + rule to the
  plan node with an explicit data.moves contract; envelope
  parsing folds top-level fields and extracts moves embedded in
  summary; sub-agent envelope data is merged, not dropped;
  approval cards list the move plan; approval ids with
  underscores in node names resolve correctly.
  See docs/fixes/2026-12-29-v024-workspace外整理.md.

- v0.23 permissions + readability: three permission modes
  (readonly / approval default / full access with red warning),
  whitelist always-allow action/path with revoke, approval cards
  always surface, absolute paths inside the workspace allowed,
  JSON envelopes humanized to Markdown, global Markdown rendering,
  disposable subagents get fresh memory (no chat-history or
  long-term-memory injection), resource gate only pauses model
  nodes, export multi-select saved workflows as one zip.
  See docs/fixes/2026-12-29-v023-权限与可读性.md.

- v0.22 fixes the real-device "Failed to fetch" outage (import /
  template load / chat all dead): the event bus handed one shared
  Data map to every SSE subscriber and the SSE handler mutated it,
  so concurrent map read/write fatally crashed the daemon.
  Publish now clones per subscriber; background loops recover and
  restart individually; crashes land in lever-crash.log;
  start-lever.bat/.sh auto-restarts the daemon; the UI shows a
  backend-down banner, probes /healthz and recovers by itself;
  template load falls back to list data; chat SSE heartbeats.
  See docs/fixes/2026-12-28-v022-failed-to-fetch.md.

- v0.21 fixes 12 real-device issues: task-mode thinking+body, task center progress/errors/time/tokens, workflow tasks listed, subagent failures visible with error codes, node failure reasons, expose-switch default on, diagnostics classification, zip import timeout, lease consistency, chat layout, refresh recovery with 2-min wait timeout. See docs/fixes/2026-12-28-v021-12条真机问题.md.
- v0.20 export keeps parameters: canvas export / library save /
  import-confirm now carry node inputs/role/timeout_ms and the
  top-level params definitions (label/type/required/default/enum),
  threaded through canvas state from template/recipe/agent-ui loads
  (with placeholder-derived fallback). Export -> reimport of an
  unfilled template again red-frames required params instead of
  losing them; filled values export in place in the nodes.

- v0.19 imported-template full flow: zip-imported template recipes now
  keep their parameter definitions; loading one onto the canvas fills
  defaults and red-frames required params, one fill in the params
  panel syncs to every referencing node, and run paths reject
  unresolved {{param.x}} placeholders instead of sending them to the
  model. Fixed typed ports (text/envelope/...) being mistaken for
  condition/classifier branch gates, which left downstream nodes
  queued forever.

- v0.18 rainbow running glow: the running node card now breathes a
  Siri-style rainbow halo (blue/violet/pink/orange mixed with white)
  flowing around its edge, replacing the single node-colour glow.
  Fixed false "edge type mismatch" warnings on loaded workflows whose
  edges carry only a kind and no port handles; approval output can now
  connect into dispatch/tool/file inputs.

- v0.17 run visualization: the running node card breathes a hazy
  colour-mixed-with-white glow around its edge; finished nodes settle
  green, failed pulse red, waiting-approval glows amber; edges flow
  while data moves; a top progress bar shows finished/total, running
  and failed counts. Node elapsed time is shown only in the params
  panel (live-ticking while running), never inside the node card,
  and the params panel now opens by default on entering the canvas.
  Real runs poll the workflow API every second and merge node
  status/timing (started_at / finished_at / duration_ms) live.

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
