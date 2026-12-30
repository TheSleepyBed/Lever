---
name: workflow-api
description: View, edit, and run the Lever workflow canvas via API. Trigger proactively when the user mentions workflows, the canvas, nodes, template parameters, or node errors/missing nodes. Both the main agent and sub-agents may call it.
trigger: proactive
---

# Workflow API

Base URL `http://127.0.0.1:8787`, header `X-Lever-Agent-Token: <token>`
(get it from the settings page or the LEVER_AGENT_TOKEN environment variable). Use only the agent token,
never the user password; the token has no access to approval decisions/permissions/settings endpoints (403).
When something is held for approval, stop and wait for the user — never self-approve or work around it.

Method: inspect the current state first → edit → fix per each problem's fix until runnable → run → read node status. On errors, read the logs; do not guess.

```bash
B="curl -s -H X-Lever-Agent-Token:$LEVER_AGENT_TOKEN -H Content-Type:application/json"
$B localhost:8787/api/canvas             # nodes/edges/params/problems/runnable
$B localhost:8787/api/canvas/problems    # problem list only
$B localhost:8787/api/node-types         # node type/preset/ports
$B -X POST localhost:8787/api/canvas/nodes -d '{"type":"llm","name":"Summarize","objective":"Summarize the upstream output in one sentence"}'
$B -X PATCH localhost:8787/api/canvas/nodes/<id> -d '{"objective":"New objective","inputs":{"folder":"/path"},"config":{"top_k":5}}'
$B -X DELETE localhost:8787/api/canvas/nodes/<id>
$B -X POST localhost:8787/api/canvas/edges -d '{"from":"a","to":"b"}'
$B -X DELETE 'localhost:8787/api/canvas/edges?from=a&to=b'
$B -X POST localhost:8787/api/canvas/params -d '{"folder":"/path"}'
$B -X PUT localhost:8787/api/canvas -d '{"name":"My flow","nodes":[...],"edges":[...],"params":[]}'
$B -X POST localhost:8787/api/canvas/run  # returns problems if it cannot run; fix them, then run again
$B localhost:8787/api/workflows/<id>/nodes
$B -X POST localhost:8787/api/workflows/<id>/cancel
$B localhost:8787/api/approvals          # read-only
$B localhost:8787/api/templates
$B -X POST localhost:8787/api/agent-ui/commands -d '{"action":"load_template","template_id":"<id>","wait_ms":3000}'
$B localhost:8787/api/recipes
$B -X POST localhost:8787/api/agent-ui/commands -d '{"action":"load_recipe","recipe_id":"<id>","wait_ms":3000}'
```

- Node fields: id,type,preset,name,objective,role,inputs,config,timeout_ms,exposed,x,y. PATCH merges per field.
- Reference upstream output in inputs: `{{node_id.output}}`, `{{node_id.data.key}}`; template parameters: `{{param.name}}`. Do not copy upstream results into the objective.
- Every problem has code/message/fix/severity: error blocks running, warning is advisory only. Fix per the fix field.
- Node status: queued/running/waiting_approval/completed/failed/skipped/cancelled. waiting_approval means waiting for the user to approve; do not re-run.
- Use only types from /api/node-types; the preset for skill/mcp is an approved capability name.
- Deletions/edits/script writing/downloads/paths outside the workspace being held for approval is by design, not a bug.
- 401: the token is wrong or has been rotated; get it again from the settings page. 403: no access by design; stop and wait for the user.

Where error logs live: for parameter problems, see canvas problems; for node errors, see
error_code/error_message/next_hint in workflows/{id}/nodes;
for the task stream, see stream/events in tasks/{id}; for system logs, see the diagnostics page and data/logs/dsh.log.

## Custom Node API

```bash
$B localhost:8787/api/custom-nodes                 # list definitions
$B -X POST localhost:8787/api/custom-nodes -d '{"name":"Price formatter","description":"…","inputs":[{"name":"text","type":"text","required":true,"label":"Input"}],"outputs":[{"name":"result"}],"execution":{"kind":"prompt","role":"writer","prompt":"Format: {{text}}"}}'
$B localhost:8787/api/custom-nodes/export          # export all as JSON (?id= for one, ?format=zip to package)
$B -X POST localhost:8787/api/custom-nodes/import -d '{"custom_nodes":[...]}'
$B -X POST localhost:8787/api/custom-nodes/import -F file=@nodes.zip   # bulk zip import (one or more definitions per file)
$B -X POST localhost:8787/api/custom-nodes/<id>/instantiate  # get a canvas node template
```

- execution.kind: agent (sub-agent task, role+prompt) / code (script, language+code, JSON in on stdin, JSON out on stdout) / http (method+url+body) / template (pure prompt template, no model call) / prompt (role+prompt model inference) / subgraph (package: execution.workflow={nodes,edges,custom_nodes} packages an existing workflow as a node, exposing only ports and the parameter table).
- Definition fields: category (trigger/reasoning/control/data/execution/storage/custom), icon, color, inputs/outputs (each with name/label/kind port type envelope/text/image/file/url/json/code/approval/tool/type/required/default/description), params parameter table (name/label/type text/number/boolean/select/required/default/description/options; the canvas auto-generates the parameter form, values live in config.params, reference them in templates as `{{param.name}}`), timeout_ms, retries.
- Custom nodes the user creates/edits themselves are directly usable like ordinary nodes and need no approval. Definitions registered by an agent or imported from files/zips/workflows are external in origin and stay pending until the user reviews them once (the agent token cannot call the approve endpoint); before review, instantiate returns 403 — do not retry; tell the user to approve it in the node library's "Custom Nodes" pending-review list. A definition already reviewed (same hash) is not reviewed again; its import result status is existing_approved.
- Exporting a workflow automatically packages the custom nodes it uses into the recipe's `custom_nodes` field; importing a workflow registers those definitions as pending review, the related canvas nodes are outlined in red, and they can run once approved.
- After approval, put the node returned by instantiate onto the canvas (PUT /api/canvas or agent-ui), supplying id/x/y yourself.
