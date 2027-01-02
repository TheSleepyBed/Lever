/* Agent UI bridge: lets a model drive this page through the
   structured /api/agent-ui command channel (docs/agent-ui-api.md).
   Commands arrive on the existing SSE stream (type "ui_command"),
   are forwarded to App.vue as a `lever:agent-ui` CustomEvent (App
   owns the reactive state: view / canvas nodes / run), and the
   result is reported back with a structured snapshot. Whitelist
   actions only — the server rejects anything else, and this bridge
   never evals or clicks arbitrary selectors. */
import {api,openEvents} from './api.js'
import {t} from './i18n.js'
import {SESSION_KEYS,sessionGet,sessionGetJSON,sessionSet,sessionSetJSON} from './storage.js'

const VIEWS = ['chat', 'canvas', 'tasks', 'approvals', 'memory', 'knowledge',
  'diag', 'settings', 'skills', 'browser', 'env', 'system']

let clientId = sessionGet(SESSION_KEYS.agentUiClient)
if (!clientId) {
  clientId = 'tab-' + Math.random().toString(36).slice(2, 10)
  sessionSet(SESSION_KEYS.agentUiClient, clientId)
}
const executed = new Set(sessionGetJSON(SESSION_KEYS.agentUiDone, []) || [])
function markExecuted(id) {
  if (!id) return
  executed.add(id)
  sessionSetJSON(SESSION_KEYS.agentUiDone, [...executed].slice(-50))
}

const visibleText = els => [...els]
  .filter(el => el.offsetParent !== null || el.getClientRects().length)
  .map(el => (el.innerText || el.textContent || '').trim().replace(/\s+/g, ' '))
  .filter(Boolean).slice(0, 40)

export function agentUiSnapshot() {
  const navBtns = [...document.querySelectorAll('.navbtn')]
  const active = navBtns.findIndex(b => b.classList.contains('on'))
  return {
    view: active >= 0 ? VIEWS[active] : '',
    title: document.querySelector('.topbar h1')?.textContent?.trim() || document.title,
    url_path: location.pathname + location.search,
    theme: document.documentElement.dataset.theme || '',
    viewport_w: innerWidth, viewport_h: innerHeight,
    node_count: document.querySelectorAll('.vue-flow__node').length,
    nav: visibleText(navBtns),
    headings: visibleText(document.querySelectorAll('h1,h2,h3')),
    buttons: visibleText(document.querySelectorAll('button')),
  }
}

async function report(body) {
  try {
    const r = await api('/api/agent-ui/report', {
      method: 'POST', notify: false,
      body: JSON.stringify({ client_id: clientId, ...body }),
    })
    return r.ok ? r.data : null
  } catch { return null }
}

/* Ask App.vue to execute; resolves with its ack detail or null on
   timeout (login page / demo shell without the hook). */
function askApp(cmd) {
  return new Promise(resolve => {
    /* run/refresh do real backend work; a 1.2s timeout would ack a
       false failure (and invite a duplicate replay) while App is
       still legitimately working. */
    const waitMs = cmd.action === 'run_current' ? 60000
      : cmd.action === 'refresh' ? 30000 : 15000
    const timer = setTimeout(() => { cleanup(); resolve(null) }, waitMs)
    const onAck = ev => {
      if (ev.detail?.command_id !== cmd.id) return
      cleanup(); resolve(ev.detail)
    }
    const cleanup = () => { clearTimeout(timer); removeEventListener('lever:agent-ui-ack', onAck) }
    addEventListener('lever:agent-ui-ack', onAck)
    dispatchEvent(new CustomEvent('lever:agent-ui', { detail: cmd }))
  })
}

const inFlight = new Set()
async function execute(cmd) {
  if (!cmd?.id || executed.has(cmd.id) || inFlight.has(cmd.id)) return
  inFlight.add(cmd.id)
  try { await executeInner(cmd) } finally { inFlight.delete(cmd.id) }
}
async function executeInner(cmd) {
  const ack = await askApp(cmd)
  let ok = ack ? ack.ok !== false : false
  let detail = ack?.detail || ''
  if (!ack && cmd.action === 'open_view') {
    /* DOM fallback: nav buttons are in VIEWS order. */
    const btn = document.querySelectorAll('.navbtn')[VIEWS.indexOf(cmd.params?.view)]
    if (btn) { btn.click(); ok = true; detail = t('已打开页面 {0}',cmd.params.view) }
  }
  if (!ack && cmd.action === 'snapshot') { ok = true; detail = t('结构化快照已回报') }
  if (!ok && !detail) detail = t('页面未确认执行（可能未登录或画布未挂载）')
  /* Mark executed only after real success (P1-6): a failed/timed-out
     command stays replayable via hello instead of being silently
     dropped while the agent believes it ran. */
  if (ok) markExecuted(cmd.id)
  await new Promise(r => setTimeout(r, 150)) /* let Vue settle */
  const snap = agentUiSnapshot()
  if (ack?.workflow_name) snap.workflow_name = ack.workflow_name
  if (ack?.selected_node) snap.selected_node = ack.selected_node
  if (typeof ack?.node_count === 'number') snap.node_count = ack.node_count
  if (typeof ack?.edge_count === 'number') snap.edge_count = ack.edge_count
  await report({ command_id: cmd.id, ok, detail, view: snap.view, snapshot: snap })
}

let es = null
function connect() {
  try { es = openEvents() } catch { return setTimeout(connect, 5000) }
  es.onmessage = ev => {
    try {
      const e = JSON.parse(ev.data)
      if (e.type === 'ui_command' && e.data?.command) execute(e.data.command)
    } catch { /* heartbeat / other events */ }
  }
  es.onerror = () => {
    if (es.readyState === EventSource.CLOSED) { es.close(); setTimeout(connect, 5000) }
  }
}

let helloDone = false
async function hello() {
  const r = await report({ hello: true, snapshot: agentUiSnapshot() })
  if (!r) return /* not logged in yet; heartbeat retries */
  helloDone = true
  const d = r.desired
  if (d?.command_id && d.action && !executed.has(d.command_id)) {
    execute({ id: d.command_id, action: d.action, params: d.params || {} })
  }
}

export function startAgentUiBridge() {
  connect()
  /* Hello: presence + replay the latest open/load intent issued
     while no page was open (once per command id). */
  hello()
  setInterval(() => {
    if (!helloDone) hello()
    else report({ snapshot: agentUiSnapshot() })
  }, 10000)
}
