# Lever v2.0.0 — Release notes

**Small agents. Big tasks. One coordinated system.**

Full source code is in this repository (`cmd/`, `internal/`,
`frontend-src/`, `templates/`). Prebuilt packages:
`lever-windows.zip`, `lever-linux.zip`.

## Highlights

- Dual runtime: DeepSeek Harness (dsh) agent runtime + Go control plane
  with a hard single-model serial lease; disposable subagents with isolated
  contexts, structured result envelopes, fail-closed approvals.
- Workflow canvas: 28 node types, loop containers, dispatch, saved recipes
  library, floating liquid-glass dock (half-size), mobile responsive.
- Chat center: discuss/task modes, Markdown + LaTeX, code copy, quote
  replies, collapsible deep thinking, token/s + context usage, history rail.
- Skills-MCP: zip-package import, preview, hash-locked approval, manual
  switches, synced into dsh.
- Knowledge base / Wiki (BM25, optional embeddings), minimal browser with
  isolated profile, environment detection with one-click dsh config import.
- Bilingual README (English default + Chinese), English source comments.

## Notes

- Defaults fail-closed: `127.0.0.1:8787`, search/commands/remote off.
- Unverified on real Windows hardware for some paths; see README.
