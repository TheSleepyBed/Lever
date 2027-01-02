<!-- Lever app shell: left navigation rail, page switching, status bar
     (model lease / queue / approvals), theme and language.
     Pages live in src/pages/, global state in store.js, backend
     requests in api.js, browser storage keys in storage.js.
     The shell owns only: login, navigation, live-data loading,
     status polling + SSE, canvas draft sync / run / templates,
     and the agent-ui bridge hook. -->
<script setup>
import {reactive,ref,computed,nextTick,onMounted,onUnmounted,provide,watch} from 'vue'
import Canvas from './components/Canvas.vue'
import ApprovalCard from './components/ApprovalCard.vue'
import Chat from './components/Chat.vue'
import TasksPage from './pages/TasksPage.vue'
import ApprovalsPage from './pages/ApprovalsPage.vue'
import MemoryPage from './pages/MemoryPage.vue'
import KnowledgePage from './pages/KnowledgePage.vue'
import DiagPage from './pages/DiagPage.vue'
import SettingsPage from './pages/SettingsPage.vue'
import SkillsPage from './pages/SkillsPage.vue'
import BrowserPage from './pages/BrowserPage.vue'
import EnvPage from './pages/EnvPage.vue'
import SystemPage from './pages/SystemPage.vue'
import {asList,DEMO,templateToCanvas,previewToCanvas,NODE_TYPES,PORT_LABEL} from './lib.js'
import {api,health,openEvents} from './api.js'
import {SESSION_KEYS,STORAGE_KEYS,sessionGet,storageGet,storageRemove,storageSet} from './storage.js'
import {validateNodeParams,portsFor,edgeBranch} from './nodeSchema.js'
import {lang,setLang,t} from './i18n.js'
import {AppStoreKey,createAppStore,createApprovals,createBackupActions,
 createEnvActions} from './store.js'
const NAV=[['chat','对话中心','M4 5h16v11H9l-5 4z'],
 ['canvas','工作流画布','M7 6h9M6 8l4 7M18 8l-4 7'],
 ['tasks','任务中心','M4 6h16M4 12h16M4 18h10'],
 ['approvals','审批中心','M12 3l7 3v6c0 4.4-3 7.4-7 9-4-1.6-7-4.6-7-9V6zM9 12l2 2 4-4'],
 ['memory','记忆管理','M5 5v13c0 1.6 3 3 7 3s7-1.4 7-3V5M5 12c0 1.6 3 3 7 3s7-1.4 7-3'],
 ['knowledge','知识库/Wiki','M5 3h13a1 1 0 011 1v17H6a2 2 0 01-2-2V4a1 1 0 011-1zM8 3v18M12 8h4M12 12h4'],
 ['diag','诊断','M4 19V9M10 19V5M16 19v-8M2 19h20'],
 ['settings','设置','M12 9a3 3 0 100 6 3 3 0 000-6zM12 3v3M12 18v3M3 12h3M18 12h3'],
 ['skills','Skills-MCP','M4 4h7v7H4zM13 4h7v7h-7zM4 13h7v7H4zM13 13h7v7h-7z'],
 ['browser','极简浏览器','M3 12h18M12 3c2.7 2.6 4 5.6 4 9s-1.3 6.4-4 9c-2.7-2.6-4-5.6-4-9s1.3-6.4 4-9z'],
 ['env','环境检测','M12 3l7 3v6c0 4.4-3 7.4-7 9-4-1.6-7-4.6-7-9V6zM9 12l2 2 4-4'],
 ['system','系统/备份','M3 4h18v7H3zM3 13h18v7H3z']]
/* Global store (store.js): S + preferences + toast/modal/health
   + shared approval/env/backup actions. Shell actions below are
   attached before mount so pages can call them via the store. */
const store=createAppStore()
provide(AppStoreKey,store)
store.approvals=createApprovals(store)
store.envActions=createEnvActions(store)
store.backupActions=createBackupActions(store)
store.loadLive=loadLive;store.refreshView=refreshView
store.refreshStatus=refreshStatus
const {params,S,theme,setTheme,sidePanelOpen,setSidePanelOpen,toastMsg,
 toast,dismissToast,modal,backendDown,canvasEpoch,canvasConflict,lease,queueN,
 curNode,syncModels,applyKnowledge,pushLog}=store
const {decide,decideBusy,rejectReasons}=store.approvals
/* Interface prefs -> config.toml [interface] (A1). Writes are
   debounced per key (sliders); failures toast, never silently
   fall back to localStorage. */
const persistTimers={}
store.setPersistInterface((key,value)=>{
 clearTimeout(persistTimers[key])
 persistTimers[key]=setTimeout(async()=>{
  if(S.demo||!S.authed)return
  const r=await api('/api/settings/config',{method:'PUT',
   body:JSON.stringify({values:{[key]:value}})})
  if(!r.ok)toast(t('界面偏好保存失败：{0}',r.error?.message||t('后端未响应')))},400)})
/* One-time localStorage -> config migration for interface
   prefs, then server values apply. Runs once per session. */
let interfaceSynced=false
async function syncInterfacePrefs(){
 if(interfaceSynced||S.demo||!S.authed)return
 interfaceSynced=true
 const local={}
 const grab=(storageKey,configKey,conv=v=>v)=>{
  const v=storageGet(storageKey);if(v!==null&&v!==undefined)local[configKey]=conv(v)}
 grab(STORAGE_KEYS.theme,'interface.theme')
 grab(STORAGE_KEYS.font,'interface.font')
 grab(STORAGE_KEYS.fontSize,'interface.font_size',v=>+v)
 grab(STORAGE_KEYS.dockScale,'interface.dock_scale',v=>+v)
 grab(STORAGE_KEYS.lang,'interface.language')
 try{
  if(Object.keys(local).length){
   const r=await api('/api/settings/config',{method:'PUT',
    body:JSON.stringify({values:local})})
   if(r.ok){for(const k of[STORAGE_KEYS.theme,STORAGE_KEYS.font,
     STORAGE_KEYS.fontSize,STORAGE_KEYS.dockScale,STORAGE_KEYS.lang])
     storageRemove(k)
    store.applyInterface(r.data?.config?.values)
    if(r.data?.config?.values?.['interface.language'])
     setLang(r.data.config.values['interface.language'])
    return}
  }
  const r=await api('/api/settings/config')
  if(r.ok){store.applyInterface(r.data?.values)
   if(r.data?.values?.['interface.language'])
    setLang(r.data.values['interface.language'])}
 }catch(e){/* offline: keep seed values, retry next session */}}
const {dshDownload,dshDecline}=store.envActions
/* Dismissed canvas problems, keyed by code+user_message: closing
   a chip hides that exact problem; editing a param produces a
   new user_message, which shows again. Audience split (Bug3):
   the banner renders user_message only — message/fix are the
   agent channel (fix is an internal-API repair instruction for
   the self-repair loop) and never reach the UI. */
const dismissedProblems=ref(new Set())
const problemKey=p=>[p.code||'',p.severity||'',p.node_id||'',p.user_message||''].join('\u0000')
const problemText=p=>p.user_message||t('画布存在问题，请检查节点配置')
const visibleProblems=computed(()=>S.canvasProblems.filter(p=>!dismissedProblems.value.has(problemKey(p))))
function dismissProblem(p){dismissedProblems.value=new Set(dismissedProblems.value).add(problemKey(p))}
/* Backend-down banner can be closed; it re-arms once the backend is
   back, so the next outage shows again. */
const backendDownDismissed=ref(false)
watch(backendDown,down=>{if(!down)backendDownDismissed.value=false})
/* Backend health: any network-level fetch failure (daemon died /
   restarting) flips the banner on; /healthz is probed every 3s and
   the UI reloads live state by itself once the daemon is back, so
   the user never sits on a dead page guessing. */
let healthTimer=null
async function probeHealth(){
 try{const r=await health()
  if(r.ok){if(backendDown.value){backendDown.value=false
    toast(t('后端已恢复连接'));if(S.authed&&!S.demo)loadLive();else if(!S.demo)checkMe()}
   clearInterval(healthTimer);healthTimer=null;return}}catch(e){}
 if(!healthTimer)healthTimer=setInterval(probeHealth,3000)}
addEventListener('lever:backend-down',()=>{if(S.demo)return
 if(!backendDown.value)backendDown.value=true;probeHealth()})
addEventListener('lever:backend-up',()=>{if(backendDown.value)probeHealth()})
/* Independent health watch: status polling pauses on hidden tabs,
   so probe /healthz directly — a dead daemon must surface within
   seconds, and recovery must clear the banner by itself. */
setInterval(async()=>{if(S.demo||!S.authed)return
 try{const r=await health()
  if(r.ok){if(backendDown.value){backendDown.value=false
   toast(t('后端已恢复连接'));loadLive()}}
  else backendDown.value=true}
 catch(e){backendDown.value=true}},5000)
/* Live-data jobs shared by loadLive (all) and refreshView (the
   current page only). Every page refreshes on entry and on SSE
   events — previously only tasks/approvals/system polled, so
   capabilities/memory/knowledge/cron/backup/browser/env pages
   silently went stale until a manual reload (v0.30 timing fix). */
const LIVE_JOBS=()=>[

  ['/api/tasks',d=>{const l=asList(d,'tasks');if(l)S.tasks=l}],
  ['/api/approvals',d=>{const l=asList(d,'approvals');if(l)S.approvals=l;if(Array.isArray(d?.history))S.approvalHistory=d.history}],
  ['/api/settings/model',d=>{if(d&&(d.model||d.base_url)){S.settings={...S.settings,...(d.model||d)};syncModels()}}],
  ['/api/capabilities',d=>{S.skills=[...(asList(d,'skills')||[]),...(asList(d,'mcp')||[])];if(d?.dsh_sync)S.dshSync=d.dsh_sync}],
  ['/api/settings/permissions',d=>{if(d?.permissions)S.permissions=d.permissions}],
  ['/api/settings/browser',d=>{if(d?.browser)S.browserSettings={...S.browserSettings,...d.browser}}],
  ['/api/browser/status',d=>{if(d)S.browserStatus=d}],
  ['/api/memory',d=>{const l=asList(d,'memory')||asList(d,'items');if(l)S.memory=l
    if(d&&Array.isArray(d.candidates))S.candidates=d.candidates}],
  ['/api/system',d=>{if(d)S.system={...S.system,...d}}],
  ['/api/env',d=>{if(d){S.env=d;S.dsh=d.dsh;
   if(d.needs_dsh_prompt&&!sessionGet(SESSION_KEYS.dshPrompted))modal.value={kind:'dsh-wizard'}}}],
  ['/api/metrics',d=>{if(d)S.metrics={...S.metrics,...d}}],
  ['/api/backup',d=>{const l=asList(d,'backups')||asList(d,'snapshots');if(l)S.backups=l;S.lastBackup=d?.last_snapshot||(l&&l[0])||null}],
  ['/api/cron',d=>{const l=asList(d,'jobs')||asList(d,'cron');if(l)S.cron=l}],
  ['/api/templates',d=>{const l=asList(d,'templates');if(l)S.templates=l}],
  ['/api/knowledge',d=>applyKnowledge(d)],
  ['/api/auth/2fa',d=>{if(d)S.twofa=d}],
  ['/api/workflows',d=>{const l=asList(d,'workflows');if(l)S.workflows=l}]]
const VIEW_JOBS={tasks:['/api/tasks','/api/workflows','/api/approvals'],
 approvals:['/api/approvals'],memory:['/api/memory'],knowledge:['/api/knowledge'],
 skills:['/api/capabilities','/api/approvals'],browser:['/api/browser/status','/api/settings/browser'],
 env:['/api/env'],system:['/api/system','/api/backup','/api/cron','/api/metrics'],
 diag:['/api/system','/api/metrics','/api/workflows'],
 settings:['/api/settings/model','/api/settings/permissions','/api/auth/2fa'],
 canvas:['/api/approvals','/api/workflows'],chat:['/api/system','/api/tasks']}
let liveGen=0,liveLoadedOnce=false
async function refreshView(view=S.view){
 if(S.demo||!S.authed)return
 const paths=VIEW_JOBS[view]||[]
 const jobs=LIVE_JOBS().filter(([p])=>paths.includes(p))
 await Promise.allSettled(jobs.map(async([p,fn])=>{
  try{const r=await api(p);if(r.ok)fn(r.data)}catch(e){}}))
 computeMissing()}
async function loadLive(){
 const gen=++liveGen
 if(!liveLoadedOnce){ /* first load only: drop demo placeholders */
  S.missing=[];S.browserEls=[];S.browserLog=[];S.backups=[];S.candidates=[]
  S.cron=[];S.templates=[];S.workflows=[];S.metrics={};S.system={};S.models=[];S.approvalHistory=[];S.lastBackup=null;S.dshSync=null
  S.kbDocs=[];S.kbWiki=[];S.kbCandidates=[]}
 const jobs=LIVE_JOBS()
 /* P1-1: loadLive never writes the canvas (nodes/edges/params) —
    S.workflows feeds the task centre only. The canvas changes only
    via draft restore, template/recipe/example loads and agent-ui,
    so a refresh can no longer clobber unsaved edits or make Save
    overwrite the wrong recipe. */
 let failed=0
 await Promise.allSettled(jobs.map(async([p,fn])=>{
  try{const r=await api(p)
   if(gen!==liveGen)return /* a newer loadLive superseded this one */
   if(r.ok)fn(r.data);else failed++}catch(e){failed++}}))
 if(gen!==liveGen)return{ok:false,failed,total:jobs.length,superseded:true}
 liveLoadedOnce=true
 syncInterfacePrefs()
 computeMissing();startEvents();startStatusPoll();restoreCanvasDraft()
 resumeWorkflowPoll()
 return{ok:failed===0,failed,total:jobs.length}}
/* Canvas draft sync (v0.25): UI canvas <-> GET/PUT /api/canvas so
   agents see/edit the real canvas. Debounced hash check, no echo
   loop (source=ui PUTs do not push back). */
let canvasSyncHash='',canvasRestoreStarted=false,canvasRestoreDone=false
let canvasRev=null,canvasSyncInFlight=false
/* Any load that replaces the canvas from outside Canvas.vue must
   invalidate Canvas's currentRecipe (P1-1) and drop a stale subgraph
   stack (P1-3); Canvas watches canvasEpoch. Recipe loads inside
   Canvas set currentRecipe themselves and do not bump the epoch. */
function externalCanvasLoad(){canvasEpoch.value++
 if(S.subgraphStack.length)S.subgraphStack=[]}
/* Fold the subgraph stack back into the root graph: current nodes are
   the innermost subgraph, each stack level wraps them into its
   container node. Used by draft sync (never sync a subgraph as the
   top-level draft) and by auto-save on leaving the canvas. */
function foldedCanvas(){
 let nodes=S.nodes,edges=S.edges
 for(let i=S.subgraphStack.length-1;i>=0;i--){const top=S.subgraphStack[i]
  nodes=top.nodes.map(n=>n.id===top.id?{...n,config:{...(n.config||{}),
   subgraph:{nodes:JSON.parse(JSON.stringify(nodes)),edges:JSON.parse(JSON.stringify(edges))}}}:n)
  edges=top.edges}
 return{nodes,edges}}
function foldSubgraphToRoot(){
 if(!S.subgraphStack.length)return
 const rootId=S.subgraphStack[0].id,{nodes,edges}=foldedCanvas()
 S.nodes=nodes;S.edges=edges;S.subgraphStack=[];S.selected=rootId
 toast(t('子图已自动保存回容器节点'))}
/* Leaving the canvas page auto-saves an open subgraph back into its
   container instead of losing the parent graph (P1-3). The stack
   itself lives in App state, so it also survives Canvas unmount. */
watch(()=>S.view,(v,old)=>{if(old==='canvas'&&v!=='canvas')foldSubgraphToRoot()
 refreshStatus(true);refreshView(v)})
/* Mobile bottom rail: keep the active page (e.g. 设置, far right)
   scrolled into view and highlighted instead of leaving the user
   on a rail that shows only the first pages. */
const railEl=ref(null),railFadeL=ref(false),railFadeR=ref(false)
function measureRailFade(){const rail=railEl.value;if(!rail)return
 railFadeL.value=rail.scrollLeft>4
 railFadeR.value=rail.scrollLeft<rail.scrollWidth-rail.clientWidth-4}
function scrollRailToActive(behavior='smooth'){
 if(innerWidth>820)return
 nextTick(()=>{const rail=railEl.value,btn=rail?.querySelector('.navbtn.on')
  if(!rail||!btn)return
  rail.scrollTo({left:btn.offsetLeft-rail.clientWidth/2+btn.clientWidth/2,
   behavior});setTimeout(measureRailFade,behavior==='smooth'?450:0)})}
watch(()=>S.view,()=>scrollRailToActive())
watch(()=>S.authed,v=>{if(v)scrollRailToActive()})
addEventListener('resize',()=>{scrollRailToActive('auto');measureRailFade()})
const canvasContent=()=>{const{nodes,edges}=foldedCanvas()
 return{name:S.workflowName,nodes,edges,params:S.workflowParams,source:'ui'}}
async function restoreCanvasDraft(){
 if(canvasRestoreStarted||canvasRestoreDone||S.demo)return
 canvasRestoreStarted=true
 try{const r=await api('/api/canvas')
  if(!r.ok)throw new Error('HTTP '+r.status)
  canvasRev=r.data?.rev??r.data?.canvas?.rev??null
  if(Array.isArray(r.data.problems))S.canvasProblems=r.data.problems
  /* An empty server draft is the truth too: replace the DEMO seed
     nodes even when nodes=[] (fresh install), otherwise the canvas
     shows fake completed/running/failed example nodes under an
     "empty canvas" banner, and any edit would sync them server-side.
     The example stays available via 一键示例 (loadExample). */
  if(Array.isArray(r.data.nodes)){
   externalCanvasLoad()
   S.nodes=r.data.nodes;S.edges=r.data.edges||[]
   S.workflowParams=r.data.params||[];if(r.data.name)S.workflowName=r.data.name
   S.selected=S.nodes[0]?.id}
  canvasSyncHash=JSON.stringify(canvasContent())
  canvasRestoreDone=true
 }catch(e){/* restore failed: keep sync OFF so the placeholder/demo
   nodes can never overwrite the server draft; next loadLive retries */
  canvasRestoreStarted=false}}
function resolveCanvasConflict(which){
 const c=canvasConflict.value;if(!c)return
 canvasConflict.value=null
 if(which==='server'){const d=c.server
  externalCanvasLoad()
  S.nodes=structuredClone(d.nodes||[]);S.edges=structuredClone(d.edges||[])
  S.workflowParams=structuredClone(d.params||[])
  if(d.name)S.workflowName=d.name
  S.selected=S.nodes[0]?.id;canvasRev=d.rev??canvasRev
  canvasSyncHash=JSON.stringify(canvasContent())
  toast(t('已载入服务端最新画布草稿'))}
 else{canvasRev=c.server.rev??canvasRev;canvasSyncHash=''
  toast(t('保留本地画布，将覆盖服务端草稿'))}}
/* Draft sync with optimistic concurrency (P1-2): PUT carries the last
   known rev; only one PUT in flight; hash is recorded only after a
   2xx (failures retry next tick); sync stays off until restore has
   completed; a 409 fetches the server draft and asks the user which
   side wins instead of silently overwriting agent/other-tab edits. */
setInterval(async()=>{
 if(S.demo||!S.authed||document.hidden||!canvasRestoreDone)return
 if(canvasSyncInFlight||canvasConflict.value)return
 const content=canvasContent(),body=JSON.stringify(content)
 if(body===canvasSyncHash){
  /* No local edits: pull remote (agent/other-tab) canvas updates
     instead of showing the stale draft until reload/conflict. */
  canvasSyncInFlight=true
  try{const g=await api('/api/canvas')
   if(Array.isArray(g.data?.problems))S.canvasProblems=g.data.problems
   const rev=g.data?.rev??g.data?.canvas?.rev
   if(g.ok&&rev!=null&&canvasRev!=null&&rev!==canvasRev&&
      Array.isArray(g.data.nodes)){
    externalCanvasLoad()
    S.nodes=g.data.nodes;S.edges=g.data.edges||[]
    S.workflowParams=g.data.params||[]
    if(g.data.name)S.workflowName=g.data.name
    if(!S.nodes.some(n=>n.id===S.selected))S.selected=S.nodes[0]?.id
    canvasRev=rev;canvasSyncHash=JSON.stringify(canvasContent())
    toast(t('画布已被 agent 更新，已同步最新版'))}}
  catch(e){/* retry next tick */}
  finally{canvasSyncInFlight=false}
  return}
 canvasSyncInFlight=true
 try{const r=await api('/api/canvas',{method:'PUT',
   body:JSON.stringify({...content,rev:canvasRev})})
  if(r.ok){canvasSyncHash=body
   const rev=r.data?.rev??r.data?.canvas?.rev
   if(rev!=null)canvasRev=rev
   if(Array.isArray(r.data?.problems))S.canvasProblems=r.data.problems}
  else if(r.status===409){
   const g=await api('/api/canvas')
   if(g.ok){canvasConflict.value={server:{nodes:g.data.nodes||[],
     edges:g.data.edges||[],params:g.data.params||[],name:g.data.name,
     rev:g.data?.rev??g.data?.canvas?.rev??null}}
    toast(t('画布草稿冲突：服务端已被 agent 或其他标签页更新，请选择保留哪一版'))}
   else toast(t('画布草稿冲突且拉取服务端版本失败（HTTP {0}），已暂停同步',g.status))}
  /* other HTTP errors: hash untouched, retried on the next tick */
 }catch(e){/* network error: hash untouched, retried next tick */}
 finally{canvasSyncInFlight=false}},2000)
/* 事件流单例：loadLive 反复调用不叠加连接、不重复记日志。 */
let eventSource=null
function startEvents(){if(S.demo||eventSource)return
 try{eventSource=openEvents()
  eventSource.onmessage=ev=>{
   try{const e=JSON.parse(ev.data)
    if(e.type&&e.type!=='connected'){pushLog(e);scheduleEventRefresh(e)}}
   catch(_){pushLog(String(ev.data).slice(0,300))}}
  eventSource.onerror=()=>{eventSource?.close();eventSource=null
   dispatchEvent(new CustomEvent('lever:backend-down'))
   setTimeout(startEvents,3000)}}
 catch(e){eventSource=null}}
/* 状态轻轮询：租约/队列/任务/工作流与后端保持一致（租约空闲即清
   等待提示），不重拉全量、不动日志与画布编辑。 */
let statusTimer=null,statusBusy=false,statusPending=false,eventRefreshT=null
/* SSE events are the primary freshness signal: any task/workflow/
   node/approval event schedules a debounced status+view refresh,
   so cards appear/disappear in ~300ms instead of waiting for the
   poll (the original approval-centre bug class). */
function scheduleEventRefresh(e){
 const t=String(e?.type||'')
 if(/watchdog|heartbeat/.test(t))return
 clearTimeout(eventRefreshT)
 eventRefreshT=setTimeout(()=>{refreshStatus(true);refreshView()},300)}
async function refreshStatus(forceWorkflows){
 if(S.demo||!S.authed)return
 if(statusBusy){statusPending=true;return}
 if(document.hidden)return
 statusBusy=true
 try{
  /* Approvals must ride the same poll: a workflow can suspend for
     approval long after loadLive, and the approval centre/badge
     previously kept the stale initial (empty) list forever. */
  const jobs=[api('/api/system'),api('/api/tasks'),api('/api/approvals')]
  if(forceWorkflows||['tasks','diag','canvas','approvals'].includes(S.view))jobs.push(api('/api/workflows'))
  const[sys,tk,ap,wf]=await Promise.allSettled(jobs)
  if(sys.status==='fulfilled'&&sys.value.ok&&sys.value.data)
   S.system={...S.system,...sys.value.data}
  if(tk.status==='fulfilled'&&tk.value.ok){
   const l=asList(tk.value.data,'tasks');if(l)S.tasks=l}
  if(ap?.status==='fulfilled'&&ap.value.ok){
   const l=asList(ap.value.data,'approvals');if(l)S.approvals=l
   if(Array.isArray(ap.value.data?.history))S.approvalHistory=ap.value.data.history}
  if(wf?.status==='fulfilled'&&wf.value.ok){
   const l=asList(wf.value.data,'workflows');if(l)S.workflows=l}
 }finally{statusBusy=false;if(S.view==='tasks')store.hooks.reloadOpenStreams?.()
  if(statusPending){statusPending=false;refreshStatus(true)}}}
function startStatusPoll(){if(statusTimer||S.demo)return
 statusTimer=setInterval(refreshStatus,2500)}
/* Returning to a hidden tab: catch up immediately instead of
   showing pre-hide state until the next poll tick. */
document.addEventListener('visibilitychange',()=>{
 if(!document.hidden&&S.authed&&!S.demo){refreshStatus(true);refreshView()}})
onUnmounted(()=>{clearInterval(statusTimer);eventSource?.close();eventSource=null})
/* auth */
const authForm=reactive({code:'',password:'',totp:'',err:''})
async function doAuth(){
 const r=S.setup?await api('/api/setup',{method:'POST',body:JSON.stringify({code:authForm.code.trim(),password:authForm.password})})
  :await api('/api/login',{method:'POST',body:JSON.stringify({password:authForm.password,totp:authForm.totp.trim()})})
 if(r.ok){S.authed=true;await loadLive()}else authForm.err=r.error?.message||t('失败（{0}）',r.status)}
async function logout(){if(!S.demo)try{await api('/api/logout',{method:'POST',body:'{}'})}catch(e){}
 eventSource?.close();eventSource=null;clearInterval(statusTimer);statusTimer=null
 S.authed=false}
/* canvas actions */
/* Edge validation before run (P1-8): dangling/self edges, port-kind
   mismatches (same resolution rules as Canvas resolveEdge) and
   cycles block the run with the offending edges named, instead of
   the backend silently dropping/downgrading them. */
function validateEdges(){
 const byId=new Map(S.nodes.map(n=>[n.id,n])),problems=[]
 for(const e of S.edges){
  const src=byId.get(e.from),dst=byId.get(e.to)
  if(!src||!dst){problems.push(t('悬空连线 {0} → {1}',src?src.name:e.from,dst?dst.name:e.to));continue}
  if(e.from===e.to){problems.push(t('自环连线 {0}',src.name));continue}
  const outs=portsFor(src).outputs,ins=portsFor(dst).inputs
  const branch=e.branch||e.source_port||edgeBranch(src,e.sourceHandle)
  let sh=e.sourceHandle||(outs.some(o=>o.id===branch)?branch:null),th=e.targetHandle
  if(!sh||!th){const pairs=outs.flatMap(o=>ins.filter(i=>i.kind===o.kind).map(i=>[o,i]))
    .filter(([o,i])=>(!sh||o.id===sh)&&(!th||i.id===th))
    .sort((a,b)=>((b[0].kind===e.kind)-(a[0].kind===e.kind))
     ||((a[0].kind==='envelope')-(b[0].kind==='envelope')))
   if(pairs[0]){sh=sh||pairs[0][0].id;th=th||pairs[0][1].id}}
  sh=sh||outs[0]?.id;th=th||ins[0]?.id
  const out=outs.find(o=>o.id===sh)?.kind||NODE_TYPES[src.type]?.out
  const inn=ins.find(i=>i.id===th)?.kind||NODE_TYPES[dst.type]?.inn
  if(out!==inn)problems.push(t('连线类型不匹配 {0}（{1}）→ {2}（{3}）',
   src.name,t(PORT_LABEL[out]||out),dst.name,t(PORT_LABEL[inn]||inn)))}
 const adj={};S.edges.forEach(e=>{if(byId.has(e.from)&&byId.has(e.to))(adj[e.from]??=[]).push(e.to)})
 const state={};let cycle=false
 const dfs=id=>{state[id]=1
  for(const nx of adj[id]||[]){if(state[nx]===1){cycle=true;return}
   if(!state[nx])dfs(nx);if(cycle)return}
  state[id]=2}
 for(const n of S.nodes){if(!state[n.id])dfs(n.id);if(cycle)break}
 if(cycle)problems.push(t('连线成环'))
 return problems}
const runBusy=ref(false)
let pendingRunKey='',pendingRunHash=''
/* Returns {ok,reason} on every path so agent-ui run_current can ack
   the real outcome (P1-6); duplicate submits are blocked while one
   is in flight, and a submission whose outcome is unknown (network
   error) reuses its idempotency key on retry (P1-8). */
async function runWorkflow(){
 const fail=reason=>{toast(reason);return{ok:false,reason}}
 if(runBusy.value)return fail(t('工作流正在提交，请勿重复点击'))
 if(S.subgraphStack.length)return fail(t('先返回上层保存子图再运行'))
 if(!S.nodes.length)return fail(t('画布为空，先添加节点再运行'))
 const bad=S.nodes.flatMap(n=>[...(n.missingParams||[]).map(m=>t('{0} 缺「{1}」',n.name,t(m.label||m.name))),
  ...validateNodeParams(n).map(e=>n.name+' '+e)])
 if(bad.length)return fail(t('还不能运行，缺失参数：{0}',[...new Set(bad)].join('；')))
 const serverBad=(S.canvasProblems||[]).filter(p=>p.severity!=='warning')
 if(serverBad.length)return fail(t('还不能运行，参数校验未过：{0}',
  serverBad.slice(0,4).map(problemText).join('；')))
 if(S.missing.length)return fail(t('还不能运行，缺失能力：{0}（见能力面板）',S.missing.map(m=>m.name).join('、')))
 const edgeProblems=validateEdges()
 if(edgeProblems.length)return fail(t('还不能运行，连线有问题：{0}',[...new Set(edgeProblems)].join('；')))
 if(S.demo){/* mock run: sequential, real started/finished stamps */
  const seq=[...S.nodes];seq.forEach(n=>{n.status='queued';n.started_at=undefined;n.finished_at=undefined;n.duration_ms=undefined})
  let i=0;const step=()=>{if(i>0){const p=seq[i-1];p.status='completed';p.finished_at=new Date().toISOString();
    p.duration_ms=Date.parse(p.finished_at)-Date.parse(p.started_at)}
   if(i>=seq.length)return toast(t('演示运行完成（mock）'))
   const n=seq[i++];n.status='running';n.started_at=new Date().toISOString();S.selected=n.id
   setTimeout(step,1400)};step()
  toast(t('演示运行：节点逐个推进（mock）'))
  return{ok:true,reason:t('演示运行已开始（mock）')}}
 runBusy.value=true
 const hash=JSON.stringify({t:S.workflowName,n:S.nodes,e:S.edges})
 const idemKey=pendingRunKey&&pendingRunHash===hash?pendingRunKey
  :'wf-'+Date.now().toString(36)+'-'+Math.random().toString(36).slice(2,10)
 try{const r=await api('/api/workflows',{method:'POST',body:JSON.stringify(
   {title:S.workflowName,nodes:S.nodes,edges:S.edges,idempotency_key:idemKey})})
  pendingRunKey='';pendingRunHash=''
  if(!r.ok)return fail(r.error?.message||t('提交失败（HTTP {0}）',r.status))
  toast(t('工作流已提交{0}',r.data?.id?'：'+r.data.id:''))
  refreshStatus(true);if(r.data?.id){storageSet(STORAGE_KEYS.lastWorkflow,r.data.id);pollWorkflow(r.data.id)}
  return{ok:true,reason:t('工作流已提交{0}',r.data?.id?'：'+r.data.id:'')}}
 catch(e){pendingRunKey=idemKey;pendingRunHash=hash
  return fail(t('提交结果未知（网络错误：{0}），重试将复用同一幂等键，不会重复提交',e.message))}
 finally{runBusy.value=false}}
/* Live node progress: poll the submitted workflow and merge only
   status/timing into canvas nodes (positions & edits untouched),
   until every node is terminal. */
let wfPolling=''
async function pollWorkflow(id){if(wfPolling===id)return;wfPolling=id
 const epoch=canvasEpoch.value
 const terminal=['completed','succeeded','ok','failed','skipped','cancelled','unknown']
 let fails=0
 try{for(let i=0;i<7200;i++){
   let r=null;try{r=await api('/api/workflows/'+encodeURIComponent(id))}catch(e){}
   const wf=r?.data?.workflow
   if(!r?.ok||!wf){if(++fails>30)break
    await new Promise(res=>setTimeout(res,Math.min(1000*fails,5000)));continue}
   fails=0
   if(canvasEpoch.value!==epoch)break /* canvas replaced: never write old run state into the new canvas (node ids collide) */
   const byId={};(wf.nodes||[]).forEach(n=>byId[n.id]=n)
   let allDone=S.nodes.length>0
   S.nodes.forEach(n=>{const m=byId[n.id];if(!m)return
    n.status=({succeeded:'completed',awaiting_approval:'waiting_approval',
     pending:'queued',ready:'queued'})[m.status]||m.status||n.status
    n.started_at=m.started_at;n.finished_at=m.finished_at;n.duration_ms=m.duration_ms
    if(m.error_code!==undefined)n.error_code=m.error_code
    if(m.error_message!==undefined)n.error_message=m.error_message
    if(m.next_hint!==undefined)n.next_hint=m.next_hint
    if(m.exposed!==undefined)n.exposed=m.exposed!==false
    if(!terminal.includes(n.status))allDone=false})
   if(allDone||terminal.includes(wf.status))break
   await new Promise(res=>setTimeout(res,800))}
 }finally{if(wfPolling===id)wfPolling=''}}
/* Reload during a run: resume node-status polling for the last
   submitted workflow if it is still non-terminal. */
function resumeWorkflowPoll(){
 const id=storageGet(STORAGE_KEYS.lastWorkflow)
 if(!id||S.demo)return
 const wf=S.workflows.find(w=>w.id===id)
 if(wf&&!['completed','failed','cancelled','unknown'].includes(wf.status))pollWorkflow(id)}
async function installMissing(m){if(S.demo)return toast(t('演示模式不真装'))
 const r=await api('/api/capabilities/install',{method:'POST',body:JSON.stringify(m)})
 toast(r.ok?t('已注册为待审批，去 Skills-MCP 批准锁定哈希'):(r.error?.message||t('安装失败')));loadLive()}
async function makeMissing(m){
 if(S.demo)return toast(t('演示：子 agent 将按契约现做，沙箱自测后进审批中心'))
 const r=await api('/api/tasks',{method:'POST',body:JSON.stringify({title:t('现做能力 {0}',m.name),role:'coder',
  objective:t('按节点契约生成 {0}，沙箱自测通过后提交审批，未批准不得启用',m.name)})})
 toast(r.ok?t('已派子 agent 现做，完成后进审批中心'):(r.error?.message||t('派发失败')));loadLive()}
function loadExample(){externalCanvasLoad();S.nodes=structuredClone(DEMO.nodes);S.edges=structuredClone(DEMO.edges);S.workflowParams=[]
 S.workflowName=DEMO.workflowName;toast(t('示例工作流已载入'))}
async function showTemplates(){
 if(!S.demo&&!S.templates.length){try{const r=await api('/api/templates')
   S.templates=asList(r.data,'templates')||[]}
  catch(e){toast(t('模板列表加载失败：后端连接已断开，恢复后重试'))}}
 modal.value={kind:'templates'}}
async function runTemplate(tplIn){
 /* Direct load, no parameter prompt: defaults filled, required
    params left empty -> red-framed nodes with missing labels;
    missing capabilities summarized in toast + capability panel. */
 let tpl=tplIn
 if(!S.demo){try{const d=await api('/api/templates/'+encodeURIComponent(tplIn.id))
   tpl=d.data?.template||tplIn}
  catch(e){/* network down: list item already carries nodes/edges/params */
   toast(t('后端连接异常，已用列表数据载入模板'))}}
 const r=templateToCanvas(tpl)
 if(r.err)return toast(t('模板载入失败：{0}',r.err))
 externalCanvasLoad();S.nodes=r.preview.nodes;S.edges=r.preview.edges
 S.workflowParams=structuredClone(r.preview.params||[])
 S.workflowName=r.preview.name;S.selected=S.nodes[0]?.id;S.view='canvas'
 modal.value=null
 const miss=computeMissing()
 const mp=r.preview.missingParams||[]
 const parts=[t('模板「{0}」已载入画布',r.preview.name)]
 if(mp.length)parts.push(t('缺失参数 {0} 处：{1}（红框节点，点开在参数里填）',mp.length,
  [...new Set(mp.map(m=>t('{0} 缺「{1}」',m.nodeName,t(m.label))))].join('；')))
 if(miss.length)parts.push(t('缺失能力 {0} 项：{1}（见能力面板）',miss.length,miss.map(m=>m.name).join('、')))
 toast(parts.join('。'))}
function computeMissing(){
 const known=new Set(S.skills.filter(x=>x.approval==='已批准').map(x=>String(x.id).toLowerCase()))
 const miss={}
 const add=(key,name,kind)=>{miss[key]=miss[key]||{name,kind,refs:0,source:'',version:''};miss[key].refs++}
 S.nodes.forEach(n=>{
  if((n.type==='skill'||n.type==='mcp')&&n.preset&&!known.has(String(n.preset).toLowerCase()))
   add(n.type+':'+n.preset,n.type+': '+n.preset,n.type)
  if(n.type==='custom'&&!n.config?.custom_definition?.execution)
   add('custom:'+(n.preset||n.name),t('custom 定义缺失：{0}',n.preset||n.name),'custom')
  if((n.type==='llm'||n.type==='subagent')&&!S.demo&&S.settings&&!S.settings.model_name)
   add('model',t('模型未配置（设置页填 model_name）'),'model')
  if(n.type==='subagent'&&!S.demo&&S.dsh&&S.dsh.found===false)
   add('dsh',t('dsh 未安装（子 agent 需要，环境页可下载）'),'dsh')})
 S.missing=Object.values(miss);return S.missing}
/* Agent UI control hook (docs/agent-ui-api.md): bridge forwards
   whitelisted /api/agent-ui commands; App owns the state they touch.
   load_* only loads the canvas, run_current = the run button. */
addEventListener('lever:agent-ui',async ev=>{
 const {id,action,params={}}=ev.detail||{}
 const ack=(ok,detail)=>dispatchEvent(new CustomEvent('lever:agent-ui-ack',
  {detail:{command_id:id,ok,detail,workflow_name:S.workflowName,
   selected_node:S.selected,node_count:S.nodes.length,edge_count:S.edges.length}}))
 try{
  if(action==='open_view'){
   if(!NAV.some(n=>n[0]===params.view))return ack(false,t('未知页面 {0}',params.view))
   S.view=params.view;return ack(true,t('已打开页面 {0}',params.view))}
  if(action==='load_recipe'||action==='load_workflow'||action==='load_template'){
   let src=params.preview||params
   if(!Array.isArray(src.nodes)||!src.nodes.length)return ack(false,t('载入内容没有节点'))
   if(action!=='load_workflow'){const r=previewToCanvas(src)
    if(r.err)return ack(false,t('载入失败：{0}',r.err));src=r.preview}
   externalCanvasLoad()
   S.nodes=structuredClone(src.nodes).map((n,i)=>({id:n.id||'n'+i,type:n.type||'llm',
    name:n.name||n.title||n.id||t('节点{0}',i+1),x:n.x||40+i*300,y:n.y||160,
    status:({succeeded:'completed',awaiting_approval:'waiting_approval',
     needs_approval:'waiting_approval',pending:'queued',ready:'queued'})[n.status]||n.status||'queued',
    objective:n.objective||n.goal||n.config?.prompt||'',inputs:n.inputs||{},role:n.role||'',timeout_ms:n.timeout_ms||0,
    ...(n.missingParams?{missingParams:n.missingParams}:{}),
    preset:n.preset||'',config:n.config||{},exposed:n.exposed!==false,meta:n.meta||'',
    started_at:n.started_at,finished_at:n.finished_at,duration_ms:n.duration_ms,
    error_code:n.error_code||n.error?.code||'',error_message:n.error_message||n.error?.message||'',next_hint:n.next_hint||'',
    ...(n.outputs?{outputs:n.outputs}:{})}))
   S.edges=structuredClone(src.edges||[])
   S.workflowParams=structuredClone(src.params||[])
   S.workflowName=params.name||src.name||S.workflowName
   S.selected=S.nodes[0].id;S.view='canvas'
   /* load_workflow of a live run: poll-merge status/timing so the
      running node glows and the params panel ticks (agent-ui path
      previously left every node stuck at 排队中). */
   if(action==='load_workflow'&&params.workflow_id)pollWorkflow(params.workflow_id)
   return ack(true,t('已载入画布（未运行）：{0}',S.workflowName))}
  if(action==='load_canvas'){
   if(!Array.isArray(params.nodes)||params.nodes.some(n=>!n||typeof n!=='object'))
    return ack(false,t('load_canvas 参数不合法：nodes 必须是节点对象数组'))
   if(params.edges!==undefined&&!Array.isArray(params.edges))
    return ack(false,t('load_canvas 参数不合法：edges 必须是数组'))
   externalCanvasLoad()
   S.nodes=structuredClone(params.nodes);S.edges=structuredClone(params.edges||[])
   S.workflowParams=structuredClone(params.params||[]);if(params.name)S.workflowName=params.name
   S.selected=S.nodes[0]?.id;S.view='canvas'
   if(params.rev!=null)canvasRev=params.rev
   /* Refresh rev from the server draft so the next sync PUT does not
      409 against the agent's own edit; content already matches. */
   try{const g=await api('/api/canvas')
    if(g.ok&&(g.data?.rev??g.data?.canvas?.rev)!=null)canvasRev=g.data?.rev??g.data?.canvas?.rev}catch(e){}
   canvasSyncHash=JSON.stringify(canvasContent())
   return ack(true,t('画布已按 API 草稿更新'))}
  if(action==='run_current'){S.view='canvas';const r=await runWorkflow()
   return ack(r.ok,r.reason)}
  if(action==='select_node'){
   if(!S.nodes.some(n=>n.id===params.node_id))return ack(false,t('画布上没有节点 {0}',params.node_id))
   S.view='canvas';S.selected=params.node_id;return ack(true,t('已选中节点 {0}',params.node_id))}
  if(action==='toast'){toast(params.message||'');return ack(true,t('已提示'))}
  if(action==='refresh'){const r=await loadLive()
   return ack(r.ok,r.ok?t('已刷新数据'):t('刷新部分失败：{0}/{1} 个接口失败',r.failed,r.total))}
  if(action==='snapshot')return ack(true,t('结构化快照已回报'))
  ack(false,t('不支持的动作 {0}',action))
 }catch(e){ack(false,t('执行失败：{0}',e.message))}})
async function checkMe(){
 try{const me=await api('/api/me')
  if(me.ok){backendDown.value=false;S.authed=true;await loadLive()
   return true}
  if(me.error?.code==='setup_required')S.setup=true
  else if(me.status===401)authForm.err=t('未登录或登录已过期，请重新登录')
  else authForm.err=me.error?.message||t('后端返回异常（HTTP {0}）',me.status)
 }catch(e){/* backend unreachable: stay on the login page with a
   disconnect banner + retry — never fall into demo mode (P1-7);
   demo is explicit only (?demo=1 or file:). */
  backendDown.value=true;authForm.err=t('后端连接失败：服务可能未启动或已退出')
  probeHealth()}
 return false}
onMounted(async()=>{
 if(params.get('view')==='login'||params.get('view')==='setup'){
  S.setup=params.get('view')==='setup';return}
 if(params.get('demo')==='1'||location.protocol==='file:'){S.demo=true;S.authed=true
  return}
 await checkMe()})
</script>
<template>
<div v-if="!S.authed" class="authwrap">
 <div class="card authcard">
  <div class="logo u-align-left">Lever<small>SMALL AGENTS</small></div>
  <p class="muted small u-m-2-0-0">Small agents. Big tasks. One coordinated system.</p>
  <h2 class="u-m-6-0-4">{{t(S.setup?'首次初始化':'登录')}}</h2>
  <p class="muted small">{{t(S.setup?'输入数据目录 setup-code.txt 里的一次性码，设置你的密码。':'本地控制台，密码只在本机校验。')}}</p>
  <div v-if="S.setup" class="field"><label>{{t('一次性码')}}</label><input class="inp" v-model="authForm.code"></div>
  <div class="field"><label>{{t('密码')}}</label><input class="inp" type="password" v-model="authForm.password" @keyup.enter="doAuth"></div>
  <div v-if="!S.setup" class="field"><label>{{t('TOTP（已启用 2FA 时填）')}}</label><input class="inp num" v-model="authForm.totp"></div>
  <div v-if="backendDown&&!backendDownDismissed" class="backend-down u-m-8-0" role="alert">
   {{t('后端连接已断开（服务可能未启动或已退出）。正在自动重连…若长时间不恢复，请用 start-lever.bat 重新启动（崩溃原因见 lever-crash.log）。')}}
   <button class="btn sm" @click="checkMe">{{t('立即重试')}}</button><button class="dismiss-x" :aria-label="t('关闭')" @click="backendDownDismissed=true"><span aria-hidden="true">×</span></button></div>
  <p class="u-text-err" v-if="authForm.err">{{authForm.err}}</p>
  <button class="btn primary u-w-full" @click="doAuth">{{t(S.setup?'设置密码并进入':'登录')}}</button>
 </div>
</div>
<div v-else class="shell">
 <nav class="rail" ref="railEl" :class="{'fade-l':railFadeL,'fade-r':railFadeR}"
  @scroll.passive="measureRailFade">
  <div class="logo">Lever<small>SMALL AGENTS</small></div>
  <template v-for="[id,label,icon] in NAV" :key="id">
  <button class="navbtn" :class="{on:S.view===id}" @click="S.view=id">
   <svg viewBox="0 0 24 24"><path :d="icon"/></svg>{{t(label)}}
   <span v-if="id==='approvals'&&S.approvals.length" class="badge-n num">{{S.approvals.length}}</span>
   <span v-if="id==='knowledge'&&S.kbCandidates.length" class="badge-n num">{{S.kbCandidates.length}}</span>
  </button>
  </template>
 </nav>
 <div class="main">
  <header class="topbar"><h1>{{t(NAV.find(n=>n[0]===S.view)?.[1]||'')}}</h1>
   <span v-if="S.demo" class="chip warn">{{t('演示数据模式')}}</span><div class="sp"></div>
   <button class="btn sm" @click="setTheme(theme==='dark'?'light':'dark')">{{t(theme==='dark'?'浅色模式':'深色模式')}}</button>
   <button class="btn sm" @click="logout">{{t('退出登录')}}</button></header>
  <div v-if="backendDown&&!backendDownDismissed" class="backend-down" role="alert">
   {{t('后端连接已断开（服务可能已退出或正在重启）。正在自动重连…若长时间不恢复，请用 start-lever.bat 重新启动（崩溃原因见 lever-crash.log）。')}}
   <button class="btn sm" @click="probeHealth">{{t('立即重试')}}</button><button class="dismiss-x" :aria-label="t('关闭')" @click="backendDownDismissed=true"><span aria-hidden="true">×</span></button></div>

  <div v-if="canvasConflict" class="backend-down canvas-conflict" role="alert">
   {{t('画布草稿冲突：服务端草稿已被 agent 或其他标签页更新，本地同步已暂停（不会静默覆盖）。')}}
   <button class="btn sm" @click="resolveCanvasConflict('server')">{{t('载入服务端版')}}</button>
   <button class="btn sm" @click="resolveCanvasConflict('local')">{{t('保留本地版覆盖服务端')}}</button></div>
  <div v-if="S.view==='canvas'&&visibleProblems.length" class="canvas-problems">
   <div v-for="p in visibleProblems.slice(0,6)" :key="problemKey(p)" class="problem-chip"
    :class="p.severity==='warning'?'warn':'err'">
    <button class="problem-main"
     :title="p.node_id?t('点击定位节点'):''"
     @click="p.node_id&&(S.selected=p.node_id)">
     {{p.severity==='warning'?'⚠':'⛔'}} {{problemText(p)}}
    </button>
    <button class="dismiss-x" :aria-label="t('关闭')" @click="dismissProblem(p)"><span aria-hidden="true">×</span></button>
   </div>
   <span v-if="visibleProblems.length>6" class="muted small">{{t('…共 {0} 条',visibleProblems.length)}}</span>
  </div>
  <Canvas v-if="S.view==='canvas'" :nodes="S.nodes" :edges="S.edges" :selected="S.selected"
   :canvas-epoch="canvasEpoch" :subgraph-stack="S.subgraphStack"
   @update:subgraph-stack="v=>S.subgraphStack=v"
   :missing="S.missing" :models="S.models" :demo="S.demo" :side-open="sidePanelOpen" @update:side-open="setSidePanelOpen"
   :approval-open="S.approvals.length>0"
   :workflow-params="S.workflowParams" @update:workflow-params="v=>S.workflowParams=v"
   @update:nodes="v=>S.nodes=v" @update:edges="v=>S.edges=v" @select="id=>S.selected=id"
   @run="runWorkflow" @toast="toast" @install="installMissing" @make="makeMissing"
   @templates="showTemplates" @example="loadExample"/>
  <!-- approval cards pop up at the canvas bottom (Muse style);
       queue head only + count, full blast-radius info (v0.30 review) -->
  <ApprovalCard v-if="S.view==='canvas'&&S.approvals.length"
   :key="S.approvals[0].id" :approval="S.approvals[0]"
   :count="S.approvals.length" :busy="decideBusy[S.approvals[0].id]"
   v-model:reason="rejectReasons[S.approvals[0].id]"
   @decide="(ok,always)=>decide(S.approvals[0],ok,always)"
   @centre="S.view='approvals'"/>
  <!-- non-canvas pages: slim pending-approval banner -->
  <button v-if="S.view!=='canvas'&&S.view!=='approvals'&&S.approvals.length"
   class="approval-banner glass-banner" @click="S.view='approvals'">
   {{t('有 {0} 张审批卡等你决定 — 点开审批中心',S.approvals.length)}}</button>

  <div v-if="S.view!=='canvas'" class="content">
   <!-- chat -->
   <div v-if="S.view==='chat'" class="chatpage">
    <Chat :demo="S.demo" :model-name="S.settings.model_name" @toast="toast" @refresh="loadLive"/>
   </div>
   <TasksPage v-else-if="S.view==='tasks'"/>
   <ApprovalsPage v-else-if="S.view==='approvals'"/>
   <MemoryPage v-else-if="S.view==='memory'"/>
   <KnowledgePage v-else-if="S.view==='knowledge'"/>
   <DiagPage v-else-if="S.view==='diag'"/>
   <SettingsPage v-else-if="S.view==='settings'"/>
   <SkillsPage v-else-if="S.view==='skills'"/>
   <BrowserPage v-else-if="S.view==='browser'"/>
   <EnvPage v-else-if="S.view==='env'"/>
   <SystemPage v-else-if="S.view==='system'"/>
  </div>
  <footer class="statusbar">
   <span class="status-conn"><span class="dot"></span>{{t(S.demo?'演示模式':'已连接后端')}}</span>
   <span class="status-extra">{{t('模型租约：')}}<b class="num">{{t(lease)}}</b></span>
   <span class="status-extra">{{t('队列：')}}<b class="num">{{queueN}}</b> {{t('个排队/等审批')}}</span>
   <span class="status-extra">{{t('当前节点：')}}{{t(curNode)}}</span>
   <span class="status-extra">{{t('待审批：')}}<b class="num">{{S.approvals.length}}</b></span>
   <span class="status-model">{{t('模型：')}}<span class="num">{{S.settings.model_name||t('未配置')}}</span></span>
  </footer>
 </div>
</div>
<div v-if="modal?.kind==='dsh-wizard'" class="modal-bg">
 <div class="modal"><h3 class="u-mt-0">{{t('未找到 DeepSeek Harness')}}</h3>
  <p class="small">{{t('子 agent / dispatch 需要 dsh。是否下载固定版 0.3.0-rc.5 并安装到 data/tools/dsh？下载会校验 sha512 哈希。')}}</p>
  <p class="muted small">{{t('不下载也可以：进入降级直连模式，llm 节点直连模型，子 agent 不可用。之后可在环境检测页再装。')}}</p>
  <div class="row"><button class="btn primary" @click="dshDownload">{{t('下载并安装')}}</button>
   <button class="btn" @click="dshDecline">{{t('不下载，用直连模式')}}</button></div></div>
</div>
<div v-if="modal?.kind==='templates'" class="modal-bg" @click.self="modal=null">
 <div class="modal"><h3 class="u-mt-0">{{t('模板库')}}</h3>
  <div v-for="tpl in S.templates" :key="tpl.id" class="row u-rowline-10">
   <div class="u-flex-1"><b>{{tpl.name||tpl.title||tpl.id}}</b><div class="muted small">{{tpl.description}}</div></div>
   <button class="btn sm primary" @click="runTemplate(tpl)">{{t('载入画布')}}</button></div>
  <p v-if="!S.templates.length" class="muted">{{t('暂无模板（演示模式不拉取）。')}}</p>
  <button class="btn u-mt-12" @click="modal=null">{{t('关闭')}}</button></div>
</div>
<div class="toast" :class="{show:toastMsg}" role="status"><span>{{toastMsg}}</span><button v-if="toastMsg" class="dismiss-x" :aria-label="t('关闭')" @click="dismissToast"><span aria-hidden="true">×</span></button></div>
</template>
<style scoped>
.chatpage{height:100%;min-height:0}
</style>
