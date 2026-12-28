<!-- Lever app shell: left navigation rail, page switching, status bar
     (model lease / queue / approvals), theme and language. -->
<script setup>
import {ref,reactive,computed,onMounted,onUnmounted,watch,nextTick} from 'vue'
import Canvas from './components/Canvas.vue'
import Chat from './components/Chat.vue'
import {api,asList,DEMO,TASK_ST,templateToCanvas,previewToCanvas,NODE_TYPES,PORT_LABEL} from './lib.js'
import {validateNodeParams,portsFor,edgeBranch} from './nodeSchema.js'
import {lang,setLang,t} from './i18n.js'
import {renderMd} from './markdown.js'
const params=new URLSearchParams(location.search)
const theme=ref(params.get('theme')||localStorage.getItem('pa-theme')||
 (matchMedia('(prefers-color-scheme: dark)').matches?'dark':'light'))
function setTheme(t){theme.value=t;document.documentElement.dataset.theme=t;localStorage.setItem('pa-theme',t)}
setTheme(theme.value)
const font=ref(params.get('font')||localStorage.getItem('pa-font')||'default')
const fontSize=ref(+(params.get('fs')||localStorage.getItem('pa-fs')||14))
function setFont(f){font.value=f;document.documentElement.dataset.font=f;localStorage.setItem('pa-font',f)}
function setFontSize(n){fontSize.value=n;document.documentElement.style.setProperty('--fs',n+'px');localStorage.setItem('pa-fs',n)}
setFont(font.value);setFontSize(fontSize.value)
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
const S=reactive({demo:false,view:params.get('view')||'canvas',authed:false,setup:false,
 nodes:structuredClone(DEMO.nodes),edges:structuredClone(DEMO.edges),
 missing:structuredClone(DEMO.missing),models:structuredClone(DEMO.models),
 tasks:structuredClone(DEMO.tasks),approvals:structuredClone(DEMO.approvals),
 memory:structuredClone(DEMO.memory),skills:structuredClone(DEMO.skills),
 settings:structuredClone(DEMO.settings),permissions:{mode:'approval',whitelist:[]},metrics:structuredClone(DEMO.metrics),
 system:structuredClone(DEMO.system),logs:DEMO.logs.map(x=>normalizeLog(x)),selected:'n4',
 browserEls:structuredClone(DEMO.browserEls),browserLog:['打开文档页（演示）','快照完成：8 个可交互元素已编号'],
 browserUrl:'',browserErr:'',browserStatus:null,
 browserSettings:{allow_private_hosts_text:'',allow_fake_ip:true,profile_dir:''},
 backups:structuredClone(DEMO.backups||[]),lastBackup:structuredClone((DEMO.backups||[])[0]||null),candidates:[],cron:structuredClone(DEMO.cron||[]),templates:[],workflows:[],twofa:null,
 approvalHistory:structuredClone(DEMO.approvalHistory||[]),dshSync:null,canvasProblems:[],
 kbDocs:structuredClone(DEMO.knowledge.docs),kbWiki:structuredClone(DEMO.knowledge.wiki),
 kbCandidates:structuredClone(DEMO.knowledge.candidates),env:structuredClone(DEMO.env||null),dsh:structuredClone(DEMO.dsh||null),envBusy:false,dshPathInput:'',
 workflowName:DEMO.workflowName,workflowParams:[],subgraphStack:[]})
/* Capability panel pops out on demand (recipes-style), closed by default;
   ?side=open deep-links it. Available on every page, not just canvas. */
const sidePanelOpen=ref(params.get('side')==='open')
const dockScale=ref(Math.min(2,Math.max(.7,parseFloat(localStorage.getItem('pa-dock-scale'))||1.3)))
function setDockScale(v){dockScale.value=v;localStorage.setItem('pa-dock-scale',String(v));
 dispatchEvent(new CustomEvent('pa-dock-scale',{detail:v}))}
function setSidePanelOpen(v){sidePanelOpen.value=v}
const toastMsg=ref('');let toastT
function toast(m){toastMsg.value=m;clearTimeout(toastT);toastT=setTimeout(()=>toastMsg.value='',3400)}
const modal=ref(null)
/* Backend health: any network-level fetch failure (daemon died /
   restarting) flips the banner on; /healthz is probed every 3s and
   the UI reloads live state by itself once the daemon is back, so
   the user never sits on a dead page guessing. */
const backendDown=ref(false);let healthTimer=null
async function probeHealth(){
 try{const r=await fetch('/healthz',{cache:'no-store'})
  if(r.ok){if(backendDown.value){backendDown.value=false
    toast('后端已恢复连接');if(S.authed&&!S.demo)loadLive();else if(!S.demo)checkMe()}
   clearInterval(healthTimer);healthTimer=null;return}}catch(e){}
 if(!healthTimer)healthTimer=setInterval(probeHealth,3000)}
addEventListener('lever:backend-down',()=>{if(S.demo)return
 if(!backendDown.value)backendDown.value=true;probeHealth()})
addEventListener('lever:backend-up',()=>{if(backendDown.value)probeHealth()})
/* Independent health watch: status polling pauses on hidden tabs,
   so probe /healthz directly — a dead daemon must surface within
   seconds, and recovery must clear the banner by itself. */
setInterval(async()=>{if(S.demo||!S.authed)return
 try{const r=await fetch('/healthz',{cache:'no-store'})
  if(r.ok){if(backendDown.value){backendDown.value=false
   toast('后端已恢复连接');loadLive()}}
  else backendDown.value=true}
 catch(e){backendDown.value=true}},5000)
/* 租约一致性：lease_detail.holder 为权威字段，空 holder 即空闲，
   立即清掉旧的等待/占用提示，不被陈旧 lease 字符串或旧任务状态拖住。 */
const lease=computed(()=>{
 const holder=S.system.lease_detail?.holder
 if(holder!==undefined)return holder||'空闲'
 if(S.system.lease&&S.system.lease!=='空闲')return S.system.lease
 return S.tasks.find(t=>t.status==='running')?.id||'空闲'})
const queueN=computed(()=>S.tasks.filter(t=>
 ['queued','planning','waiting_approval'].includes(t.status)).length)
const dshAutoStartOn=computed(()=>S.dsh?.auto_start!==false)
const curNode=computed(()=>S.tasks.find(t=>t.status==='running')?.title||
 S.workflows.flatMap(w=>w.nodes||[]).find(n=>n.status==='running')?.name||'无')
/* ---- 诊断日志结构化：level/code/source 分类，watchdog/心跳折叠 ----
   事件形状兼容：{type,workflow_id,node_id,at,data:{level,code,source,
   error_code,message,...}}，顶层 level/code/source 优先；旧字符串日志
   按关键词归类。watchdog/node_heartbeat 等高频事件同类合并计数，
   不再刷屏；日志上限 400 条。 */
function logLevelOf(type,data){
 const lv=String(data?.level||'').toLowerCase()
 if(['error','err','fatal','critical'].includes(lv))return'error'
 if(['warn','warning'].includes(lv))return'warn'
 if(['debug','trace'].includes(lv))return'debug'
 if(lv)return'info'
 const t=String(type||'')
 if(/fail|error|unknown|panic|rejected/.test(t))return'error'
 if(/warn|paused|blocked|awaiting|waiting|retry|degraded/.test(t))return'warn'
 return'info'}
function logSourceOf(type,data){
 if(data?.source)return String(data.source)
 const t=String(type||'')
 if(/watchdog/.test(t))return'watchdog'
 if(/heartbeat/.test(t))return'heartbeat'
 if(t.startsWith('node_'))return'node'
 if(t.startsWith('workflow_'))return'workflow'
 if(t.startsWith('task'))return'task'
 if(/browser/.test(t))return'browser'
 if(/model|lease/.test(t))return'model'
 if(/approval/.test(t))return'approval'
 return'event'}
function normalizeLog(raw){
 if(typeof raw==='string'){
  const m=raw.match(/^(\d{2}:\d{2}:\d{2})\s+(.*)$/)
  const msg=m?m[2]:raw
  const type=/watchdog/i.test(msg)?'watchdog':/心跳|heartbeat/i.test(msg)?'node_heartbeat':'event'
  return{at:m?m[1]:'',level:logLevelOf(type,{message:msg}),code:type,
   source:logSourceOf(type,{}),type,message:msg,count:1}}
 const e=raw||{},data=e.data||{}
 const type=e.type||data.type||'event'
 const code=e.code||data.code||data.error_code||type
 const message=e.message||data.message||data.detail||data.summary||data.reason||
  [type,e.workflow_id,e.node_id].filter(Boolean).join(' ')
 return{at:e.at?new Date(e.at).toLocaleTimeString():new Date().toLocaleTimeString(),
  level:logLevelOf(type,{...data,level:e.level||data.level}),code:String(code),
  source:logSourceOf(type,{source:e.source||data.source}),type,
  message:String(message),count:1,
  workflow_id:e.workflow_id||'',node_id:e.node_id||''}}
const isNoisyLog=l=>l.source==='watchdog'||l.source==='heartbeat'||
 /watchdog|heartbeat/.test(l.type||'')
function pushLog(raw){
 const entry=normalizeLog(raw)
 const prev=S.logs[S.logs.length-1]
 if(prev&&prev.source===entry.source&&prev.code===entry.code&&
  prev.message===entry.message&&prev.level===entry.level){
  prev.count=(prev.count||1)+1;prev.at=entry.at;return}
 if(isNoisyLog(entry)&&entry.level==='info'){
  const old=[...S.logs].reverse().find(l=>isNoisyLog(l)&&
   l.source===entry.source&&l.code===entry.code&&l.level==='info')
  if(old){old.count=(old.count||1)+1;old.at=entry.at;
   old.message=entry.message;return}}
 S.logs.push(entry)
 if(S.logs.length>400)S.logs.splice(0,S.logs.length-400)}
const diagFilter=reactive({level:'all',code:'all',source:'all',q:'',showNoisy:false})
const diagCodes=computed(()=>[...new Set(S.logs.map(l=>l.code))].sort())
const diagSources=computed(()=>[...new Set(S.logs.map(l=>l.source))].sort())
const diagLevelCount=lv=>S.logs.filter(l=>l.level===lv).length
const diagShown=computed(()=>S.logs.filter(l=>
 (diagFilter.showNoisy||!isNoisyLog(l)||l.level!=='info')&&
 (diagFilter.level==='all'||l.level===diagFilter.level)&&
 (diagFilter.code==='all'||l.code===diagFilter.code)&&
 (diagFilter.source==='all'||l.source===diagFilter.source)&&
 (!diagFilter.q||(l.message+' '+l.code+' '+l.source).toLowerCase()
  .includes(diagFilter.q.toLowerCase()))).slice().reverse())
const watchdogRows=computed(()=>{
 const wd=S.system.watchdog,rows=wd?.results||wd?.components||[]
 return{overall:wd?.overall||'',at:wd?.at||'',
  bad:rows.filter(r=>!['ok','healthy',''].includes(String(r.status||'').toLowerCase())),
  okN:rows.filter(r=>['ok','healthy'].includes(String(r.status||'').toLowerCase())).length,
  total:rows.length}})
/* Keep the capability-panel model list in sync with settings: the
   workflow page reads S.models, so a settings save must refresh it
   immediately (previously it kept the stale base_url until restart). */
function syncModels(available){
 S.models=[{name:S.settings.model_name||'未配置',where:S.settings.base_url||'',
  available:available!==undefined?available:!!S.settings.model_name,
  refs:S.nodes.filter(n=>n.type==='llm').length}]}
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
   if(d.needs_dsh_prompt&&!sessionStorage.getItem('pa-dsh-prompted'))modal.value={kind:'dsh-wizard'}}}],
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
 computeMissing();startEvents();startStatusPoll();restoreCanvasDraft()
 resumeWorkflowPoll()
 return{ok:failed===0,failed,total:jobs.length}}
/* Canvas draft sync (v0.25): UI canvas <-> GET/PUT /api/canvas so
   agents see/edit the real canvas. Debounced hash check, no echo
   loop (source=ui PUTs do not push back). */
let canvasSyncHash='',canvasRestoreStarted=false,canvasRestoreDone=false
let canvasRev=null,canvasSyncInFlight=false
const canvasEpoch=ref(0) /* bumped on every external canvas load */
const canvasConflict=ref(null) /* {server:{nodes,edges,params,name,rev}} */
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
 toast('子图已自动保存回容器节点')}
/* Leaving the canvas page auto-saves an open subgraph back into its
   container instead of losing the parent graph (P1-3). The stack
   itself lives in App state, so it also survives Canvas unmount. */
watch(()=>S.view,(v,old)=>{if(old==='canvas'&&v!=='canvas')foldSubgraphToRoot()
 refreshStatus(true);refreshView(v)})
const canvasContent=()=>{const{nodes,edges}=foldedCanvas()
 return{name:S.workflowName,nodes,edges,params:S.workflowParams,source:'ui'}}
async function restoreCanvasDraft(){
 if(canvasRestoreStarted||canvasRestoreDone||S.demo)return
 canvasRestoreStarted=true
 try{const r=await api('/api/canvas')
  if(!r.ok)throw new Error('HTTP '+r.status)
  canvasRev=r.data?.rev??r.data?.canvas?.rev??null
  if(Array.isArray(r.data.problems))S.canvasProblems=r.data.problems
  if(Array.isArray(r.data.nodes)&&r.data.nodes.length){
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
  toast('已载入服务端最新画布草稿')}
 else{canvasRev=c.server.rev??canvasRev;canvasSyncHash=''
  toast('保留本地画布，将覆盖服务端草稿')}}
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
    toast('画布已被 agent 更新，已同步最新版')}}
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
    toast('画布草稿冲突：服务端已被 agent 或其他标签页更新，请选择保留哪一版')}
   else toast('画布草稿冲突且拉取服务端版本失败（HTTP '+g.status+'），已暂停同步')}
  /* other HTTP errors: hash untouched, retried on the next tick */
 }catch(e){/* network error: hash untouched, retried next tick */}
 finally{canvasSyncInFlight=false}},2000)
/* 事件流单例：loadLive 反复调用不叠加连接、不重复记日志。 */
let eventSource=null
function startEvents(){if(S.demo||eventSource)return
 try{eventSource=new EventSource('/api/events')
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
 }finally{statusBusy=false;if(S.view==='tasks')reloadOpenStreams()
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
 if(r.ok){S.authed=true;await loadLive()}else authForm.err=r.data?.error?.message||'失败（'+r.status+'）'}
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
  if(!src||!dst){problems.push('悬空连线 '+(src?src.name:e.from)+' → '+(dst?dst.name:e.to));continue}
  if(e.from===e.to){problems.push('自环连线 '+src.name);continue}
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
  if(out!==inn)problems.push('连线类型不匹配 '+src.name+'（'+(PORT_LABEL[out]||out)+'）→ '
   +dst.name+'（'+(PORT_LABEL[inn]||inn)+'）')}
 const adj={};S.edges.forEach(e=>{if(byId.has(e.from)&&byId.has(e.to))(adj[e.from]??=[]).push(e.to)})
 const state={};let cycle=false
 const dfs=id=>{state[id]=1
  for(const nx of adj[id]||[]){if(state[nx]===1){cycle=true;return}
   if(!state[nx])dfs(nx);if(cycle)return}
  state[id]=2}
 for(const n of S.nodes){if(!state[n.id])dfs(n.id);if(cycle)break}
 if(cycle)problems.push('连线成环')
 return problems}
const runBusy=ref(false)
let pendingRunKey='',pendingRunHash=''
/* Returns {ok,reason} on every path so agent-ui run_current can ack
   the real outcome (P1-6); duplicate submits are blocked while one
   is in flight, and a submission whose outcome is unknown (network
   error) reuses its idempotency key on retry (P1-8). */
async function runWorkflow(){
 const fail=reason=>{toast(reason);return{ok:false,reason}}
 if(runBusy.value)return fail('工作流正在提交，请勿重复点击')
 if(S.subgraphStack.length)return fail('先返回上层保存子图再运行')
 if(!S.nodes.length)return fail('画布为空，先添加节点再运行')
 const bad=S.nodes.flatMap(n=>[...(n.missingParams||[]).map(m=>n.name+' 缺「'+(m.label||m.name)+'」'),
  ...validateNodeParams(n).map(e=>n.name+' '+e)])
 if(bad.length)return fail('还不能运行，缺失参数：'+[...new Set(bad)].join('；'))
 const serverBad=(S.canvasProblems||[]).filter(p=>p.severity!=='warning')
 if(serverBad.length)return fail('还不能运行，参数校验未过：'+
  serverBad.slice(0,4).map(p=>p.message).join('；'))
 if(S.missing.length)return fail('还不能运行，缺失能力：'+S.missing.map(m=>m.name).join('、')+'（见能力面板）')
 const edgeProblems=validateEdges()
 if(edgeProblems.length)return fail('还不能运行，连线有问题：'+[...new Set(edgeProblems)].join('；'))
 if(S.demo){/* mock run: sequential, real started/finished stamps */
  const seq=[...S.nodes];seq.forEach(n=>{n.status='queued';n.started_at=undefined;n.finished_at=undefined;n.duration_ms=undefined})
  let i=0;const step=()=>{if(i>0){const p=seq[i-1];p.status='completed';p.finished_at=new Date().toISOString();
    p.duration_ms=Date.parse(p.finished_at)-Date.parse(p.started_at)}
   if(i>=seq.length)return toast('演示运行完成（mock）')
   const n=seq[i++];n.status='running';n.started_at=new Date().toISOString();S.selected=n.id
   setTimeout(step,1400)};step()
  toast('演示运行：节点逐个推进（mock）')
  return{ok:true,reason:'演示运行已开始（mock）'}}
 runBusy.value=true
 const hash=JSON.stringify({t:S.workflowName,n:S.nodes,e:S.edges})
 const idemKey=pendingRunKey&&pendingRunHash===hash?pendingRunKey
  :'wf-'+Date.now().toString(36)+'-'+Math.random().toString(36).slice(2,10)
 try{const r=await api('/api/workflows',{method:'POST',body:JSON.stringify(
   {title:S.workflowName,nodes:S.nodes,edges:S.edges,idempotency_key:idemKey})})
  pendingRunKey='';pendingRunHash=''
  if(!r.ok)return fail(r.data?.error?.message||'提交失败（HTTP '+r.status+'）')
  toast('工作流已提交'+(r.data?.id?'：'+r.data.id:''))
  refreshStatus(true);if(r.data?.id){localStorage.setItem('pa-last-workflow',r.data.id);pollWorkflow(r.data.id)}
  return{ok:true,reason:'工作流已提交'+(r.data?.id?'：'+r.data.id:'')}}
 catch(e){pendingRunKey=idemKey;pendingRunHash=hash
  return fail('提交结果未知（网络错误：'+e.message+'），重试将复用同一幂等键，不会重复提交')}
 finally{runBusy.value=false}}
/* Live node progress: poll the submitted workflow and merge only
   status/timing into canvas nodes (positions & edits untouched),
   until every node is terminal. */
let wfPolling=''
async function pollWorkflow(id){if(wfPolling===id)return;wfPolling=id
 const terminal=['completed','succeeded','ok','failed','skipped','cancelled']
 let fails=0
 try{for(let i=0;i<7200;i++){
   let r=null;try{r=await api('/api/workflows/'+encodeURIComponent(id))}catch(e){}
   const wf=r?.data?.workflow
   if(!r?.ok||!wf){if(++fails>30)break
    await new Promise(res=>setTimeout(res,Math.min(1000*fails,5000)));continue}
   fails=0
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
 const id=localStorage.getItem('pa-last-workflow')
 if(!id||S.demo)return
 const wf=S.workflows.find(w=>w.id===id)
 if(wf&&!['completed','failed','cancelled'].includes(wf.status))pollWorkflow(id)}
async function installMissing(m){if(S.demo)return toast('演示模式不真装')
 const r=await api('/api/capabilities/install',{method:'POST',body:JSON.stringify(m)})
 toast(r.ok?'已注册为待审批，去 Skills-MCP 批准锁定哈希':(r.data?.error?.message||'安装失败'));loadLive()}
async function makeMissing(m){
 if(S.demo)return toast('演示：子 agent 将按契约现做，沙箱自测后进审批中心')
 const r=await api('/api/tasks',{method:'POST',body:JSON.stringify({title:'现做能力 '+m.name,role:'coder',
  objective:'按节点契约生成 '+m.name+'，沙箱自测通过后提交审批，未批准不得启用'})})
 toast(r.ok?'已派子 agent 现做，完成后进审批中心':(r.data?.error?.message||'派发失败'));loadLive()}
function loadExample(){externalCanvasLoad();S.nodes=structuredClone(DEMO.nodes);S.edges=structuredClone(DEMO.edges);S.workflowParams=[]
 S.workflowName=DEMO.workflowName;toast('示例工作流已载入')}
async function showTemplates(){
 if(!S.demo&&!S.templates.length){try{const r=await api('/api/templates')
   S.templates=asList(r.data,'templates')||[]}
  catch(e){toast('模板列表加载失败：后端连接已断开，恢复后重试')}}
 modal.value={kind:'templates'}}
async function runTemplate(t){
 /* Direct load, no parameter prompt: defaults filled, required
    params left empty -> red-framed nodes with missing labels;
    missing capabilities summarized in toast + capability panel. */
 let tpl=t
 if(!S.demo){try{const d=await api('/api/templates/'+encodeURIComponent(t.id))
   tpl=d.data?.template||t}
  catch(e){/* network down: list item already carries nodes/edges/params */
   toast('后端连接异常，已用列表数据载入模板')}}
 const r=templateToCanvas(tpl)
 if(r.err)return toast('模板载入失败：'+r.err)
 externalCanvasLoad();S.nodes=r.preview.nodes;S.edges=r.preview.edges
 S.workflowParams=structuredClone(r.preview.params||[])
 S.workflowName=r.preview.name;S.selected=S.nodes[0]?.id;S.view='canvas'
 modal.value=null
 const miss=computeMissing()
 const mp=r.preview.missingParams||[]
 const parts=['模板「'+r.preview.name+'」已载入画布']
 if(mp.length)parts.push('缺失参数 '+mp.length+' 处：'+
  [...new Set(mp.map(m=>m.nodeName+' 缺「'+m.label+'」'))].join('；')+'（红框节点，点开在参数里填）')
 if(miss.length)parts.push('缺失能力 '+miss.length+' 项：'+miss.map(m=>m.name).join('、')+'（见能力面板）')
 toast(parts.join('。'))}
function computeMissing(){
 const known=new Set(S.skills.filter(x=>x.approval==='已批准').map(x=>String(x.id).toLowerCase()))
 const miss={}
 S.nodes.forEach(n=>{if((n.type==='skill'||n.type==='mcp')&&n.preset&&!known.has(String(n.preset).toLowerCase()))
  miss[n.type+':'+n.preset]={name:n.type+': '+n.preset,kind:n.type,
   refs:(miss[n.type+':'+n.preset]?.refs||0)+1,source:'',version:''}})
 S.missing=Object.values(miss);return S.missing}
/* chat: components/Chat.vue（讨论/任务双模式、附件、思考档位） */
/* tasks / approvals */
async function cancelTask(t){t.status='cancelled'
 if(!S.demo)await api(`/api/tasks/${encodeURIComponent(t.id)}/cancel`,{method:'POST',body:'{}'})
 refreshStatus()}
async function retryTask(t){if(S.demo)return toast('演示重试')
 const r=await api(`/api/tasks/${encodeURIComponent(t.id)}/retry`,{method:'POST',body:'{}'})
 toast(r.ok?'已缩小范围重试：'+(r.data?.id||''):'重试失败');loadLive()}
/* ---- 任务中心归一化：子任务 + 工作流任务（kind=workflow）同列 ----
   读后端 progress/error/error_code/duration_ms/tokens_used/kind/output，
   缺失优雅降级：进度未知走不确定进度条、时间/token 显示 — 不编造。 */
const asTxt=v=>typeof v==='string'?v:(v==null?'':String(v))
function errTxtOf(...vals){for(const v of vals){
 if(typeof v==='string'&&v.trim())return v
 if(v&&typeof v==='object'&&(v.message||v.code))
  return[v.code,v.message].filter(Boolean).join('：')}return''}
function outputTxtOf(out){if(!out)return''
 if(typeof out==='string')return out
 if(typeof out==='object')return asTxt(out.content)||asTxt(out.text)||
  asTxt(out.summary)||(Object.keys(out).length?JSON.stringify(out,null,2):'')
 return''}
function progressOf(raw,status,nodes){
 if(typeof raw==='number'&&isFinite(raw))
  return Math.round(Math.min(1,Math.max(0,raw>1?raw/100:raw))*100)
 if(nodes?.length){
  const done=nodes.filter(n=>['completed','succeeded','ok','failed','skipped','cancelled']
   .includes(n.status)).length
  return Math.round(done/nodes.length*100)}
 if(['completed','succeeded','ok'].includes(status))return 100
 if(['queued','pending','ready','draft'].includes(status))return 0
 return null}
function durationOf(t){
 if(typeof t.duration_ms==='number')return t.duration_ms
 const a=Date.parse(t.started_at||''),b=Date.parse(t.finished_at||'')
 if(!isNaN(a)&&!isNaN(b)&&b>=a)return b-a
 if(!isNaN(a)&&['running','planning'].includes(t.status))return Date.now()-a
 return null}
const fmtDuration=ms=>{if(ms==null||!isFinite(ms))return'—'
 const sec=Math.round(ms/1000)
 if(sec<60)return sec+'s'
 if(sec<3600)return Math.floor(sec/60)+'m '+(sec%60)+'s'
 return Math.floor(sec/3600)+'h '+Math.floor(sec%3600/60)+'m'}
function tokensOf(t){
 const v=t.tokens_used??t.usage?.total_tokens??t.usage?.tokens??
  (t.tokens&&t.tokens!=='—'?t.tokens:null)
 return v==null||v===''?'—':String(v)}
function taskRow(t,kind){
 const result=t.result||{},output=t.output??result.output
 const status=t.status||'queued'
 return{id:t.id,kind:kind||t.kind||'task',raw:t,
  title:t.title||t.name||t.objective||t.id,role:t.role||'',
  status,progress:progressOf(t.progress,status,kind==='workflow'?t.nodes:null),
  nodeCount:kind==='workflow'?(t.nodes?.length||0):0,
  nodeDone:kind==='workflow'?(t.nodes||[]).filter(n=>
   ['completed','succeeded','ok','failed','skipped','cancelled'].includes(n.status)).length:0,
  action:t.action||'',queue:t.queue,
  error:errTxtOf(t.error,output?.error,result.error),
  errorCode:t.error_code||output?.error?.code||result.error?.code||'',
  nextHint:t.next_hint||result.next_hint||'',
  output:outputTxtOf(output)||asTxt(result.summary)||asTxt(t.content),
  durationMs:durationOf(t),elapsed:t.elapsed&&t.elapsed!=='—'?t.elapsed:'',
  tokens:tokensOf(t),createdAt:t.created_at||'',updatedAt:t.updated_at||''}}
const taskRows=computed(()=>{
 const rows=S.tasks.map(t=>taskRow(t,t.kind==='workflow'?'workflow':'task'))
 const seen=new Set(rows.map(r=>r.kind+':'+r.id))
 for(const w of S.workflows){
  if(seen.has('workflow:'+w.id))continue
  rows.push(taskRow(w,'workflow'))}
 if(S.demo&&!S.workflows.length&&S.nodes.length)
  rows.push(taskRow({id:'demo-workflow',title:S.workflowName,status:
   S.nodes.some(n=>n.status==='running')?'running':'queued',
   nodes:S.nodes,action:'演示工作流（画布节点进度）'},'workflow'))
 const rank={running:0,planning:1,waiting_approval:2,queued:3,failed:4,unknown:5}
 return rows.sort((a,b)=>(rank[a.status]??6)-(rank[b.status]??6)||
  String(b.updatedAt||b.createdAt).localeCompare(String(a.updatedAt||a.createdAt)))})
async function cancelRow(row){
 if(row.kind==='workflow'){
  if(S.demo)return toast('演示取消')
  const r=await api(`/api/workflows/${encodeURIComponent(row.id)}/cancel`,
   {method:'POST',body:'{}'})
  toast(r.ok?'工作流已取消':(r.data?.error?.message||'取消失败'))
  return refreshStatus()}
 await cancelTask(row.raw);refreshStatus()}
/* ---- 任务中心 v0.29：删除终态卡 + 子 agent 流式输出 ---- */
const TERMINAL_ST=['completed','succeeded','ok','failed','cancelled','unknown']
const deletable=row=>TERMINAL_ST.includes(row.status)
const deleteBusy=reactive({})
async function deleteRow(row){
 const key=row.kind+':'+row.id
 if(deleteBusy[key])return
 if(!confirm('删除这张任务卡？\n'+row.title+'\n删除后任务记录与流式输出一并清除，不能恢复。'))return
 deleteBusy[key]=true
 try{
  if(S.demo){S.tasks=S.tasks.filter(x=>x.id!==row.id)
   S.workflows=S.workflows.filter(x=>x.id!==row.id);return toast('已删除（演示）')}
  const r=await api(`/api/tasks/${encodeURIComponent(row.id)}`,{method:'DELETE'})
  if(r.ok){S.tasks=S.tasks.filter(x=>x.id!==row.id)
   S.workflows=S.workflows.filter(x=>x.id!==row.id)
   delete streamState[key];toast('任务卡已删除')}
  else toast(r.data?.error?.message||'删除失败（HTTP '+r.status+'）')
  refreshStatus()
 }catch(e){toast('删除失败：网络错误，结果未知，请刷新确认')}
 finally{deleteBusy[key]=false}}
async function clearTerminal(){
 const rows=taskRows.value.filter(deletable)
 if(!rows.length)return toast('没有可清理的已结束任务')
 if(!confirm('清理 '+rows.length+' 张已结束任务卡？删除后不能恢复。'))return
 let ok=0
 for(const row of rows){
  if(S.demo){ok++;continue}
  const r=await api(`/api/tasks/${encodeURIComponent(row.id)}`,{method:'DELETE'})
  if(r.ok)ok++}
 if(S.demo){const ids=new Set(rows.map(r=>r.id))
  S.tasks=S.tasks.filter(x=>!ids.has(x.id));S.workflows=S.workflows.filter(x=>!ids.has(x.id))}
 toast('已清理 '+ok+'/'+rows.length+' 张任务卡');refreshStatus()}
/* 子 agent 流式输出：默认折叠，展开时拉详情，展开期间随状态
   轮询刷新；message/thought 走全局 Markdown 渲染，tool 为行日志。 */
const streamState=reactive({})
const streamKey=row=>row.kind+':'+row.id
function streamOf(row){return streamState[streamKey(row)]||{}}
async function loadStream(row){
 const key=streamKey(row),st=streamState[key]||(streamState[key]={open:false})
 if(st.loading||S.demo)return
 st.loading=true
 try{
  const r=await api(`/api/tasks/${encodeURIComponent(row.id)}`)
  if(!r.ok){st.error=r.data?.error?.message||'加载失败（HTTP '+r.status+'）';return}
  st.error=''
  if(row.kind==='workflow'){
   const runs=r.data?.runs||[]
   st.message=runs.map(run=>{
    const body=run.content||run.output_text||run.output?.summary||''
    const head='### 节点 '+run.node_id+'（'+run.status+'）'
    return body?head+'\n\n'+body:head}).join('\n\n')
   st.thought=runs.map(run=>run.reasoning||'').filter(Boolean).join('\n\n')
   st.tool=(r.data?.events||[]).slice().reverse()
    .map(e=>'['+(e.kind||e.type||'event')+'] '+(e.detail||'')).join('\n')
  }else{
   const stream=r.data?.stream||{}
   st.message=stream.message||r.data?.content||''
   st.thought=stream.thought||r.data?.reasoning||''
   st.tool=stream.tool||''}
  st.at=Date.now()
  await nextTick()
  document.querySelectorAll('.taskstream-box').forEach(box=>{
   if(box.dataset.key===key&&box.dataset.stick!=='0')box.scrollTop=box.scrollHeight})
 }catch(e){st.error='加载失败：网络错误'}
 finally{st.loading=false}}
function toggleStream(row,ev){
 const key=streamKey(row),st=streamState[key]||(streamState[key]={})
 st.open=ev.target.open
 if(st.open)loadStream(row)}
function reloadOpenStreams(){
 for(const row of taskRows.value){
  const st=streamState[streamKey(row)]
  if(st?.open&&!TERMINAL_ST.includes(row.status))loadStream(row)}}
/* 子 agent 最终输出常是 JSON 信封：能解析时展示 summary+产物，
   流式未完成/普通文本原样 Markdown 渲染。 */
function streamDisplay(text){
 const t=(text||'').trim()
 if(t.startsWith('{')){
  try{const env=JSON.parse(t)
   if(env&&typeof env.summary==='string'){
    let out=env.summary
    if(Array.isArray(env.artifacts)&&env.artifacts.length)
     out+='\n\n**产物**\n'+env.artifacts.map(a=>'- `'+a+'`').join('\n')
    if(env.next_hint)out+='\n\n> '+env.next_hint
    return out}}catch(_){}}
 return text||''}
function streamScroll(ev){
 const box=ev.target
 box.dataset.stick=(box.scrollHeight-box.scrollTop-box.clientHeight<60)?'1':'0'}
async function refreshTasks(){
 if(S.demo)return toast('演示数据')
 await refreshStatus();toast('任务已刷新')}
const rejectReasons=reactive({})
const decideBusy=reactive({})
async function decide(a,ok,always=false){
 if(decideBusy[a.id])return
 if(a.expired)return toast('该审批已过期（fail-closed，不可批准）')
 const reason=(rejectReasons[a.id]||'').trim()
 if(!ok&&!reason)return toast('拒绝必须填写原因（记入历史并反馈给 agent）')
 decideBusy[a.id]=true
 try{
  if(S.demo){S.approvals=S.approvals.filter(x=>x.id!==a.id)
   S.approvalHistory.unshift({...a,status:ok?'approved':'rejected',reason,decided_by:'你（演示）',decided_at:new Date().toISOString()})
   return toast(ok?'已批准（演示）':'已拒绝（演示）')}
  let r=await api(`/api/approvals/${encodeURIComponent(a.id)}/${ok?'approve':'reject'}`,
   {method:'POST',body:JSON.stringify({reason,always_allow:always,action:a.action||'',path:a.path||a.files?.[0]||''})})
  /* Fall back to the legacy endpoint only when the primary route is
     clearly unimplemented — never after a 5xx/network failure, where
     the decision may already have taken effect server-side. */
  if(!r.ok&&[404,405,501].includes(r.status)&&r.data?.error?.code!=='reason_required')
   r=await api('/api/approve',{method:'POST',body:JSON.stringify({approval_id:a.id,ok,reason})})
  toast(r.ok?(ok?'已批准':'已拒绝，原因已记录'):(r.data?.error?.message||'操作失败（HTTP '+r.status+'）'))
  if(r.ok){delete rejectReasons[a.id]
   /* Optimistic removal: the decided card must not linger (or be
      resurrected by an in-flight poll) as clickable. */
   S.approvals=S.approvals.filter(x=>x.id!==a.id)}
  refreshStatus(true)
 }catch(e){toast('操作失败：网络错误（'+e.message+'），结果未知，请刷新审批中心确认')}
 finally{decideBusy[a.id]=false}}
async function savePermissions(){
 if(S.permissions.mode==='full'&&!confirm('完全访问权限可以让模型执行任何操作，谨慎打开。确定开启？')){
  S.permissions.mode='approval';return}
 if(S.demo)return toast('演示：权限模式 '+S.permissions.mode)
 const r=await api('/api/settings/permissions',{method:'PUT',body:JSON.stringify(S.permissions)})
 toast(r.ok?'权限模式已保存：'+S.permissions.mode:'保存失败')}
async function revokeWhitelist(i){S.permissions.whitelist.splice(i,1);savePermissions()}
const fmtTime=v=>{if(!v)return '—';const d=new Date(v);return isNaN(d)?String(v):d.toLocaleString()}
const fmtSize=n=>{if(n==null)return '—';if(n<1024)return n+' B';if(n<1048576)return (n/1024).toFixed(1)+' KiB';return (n/1048576).toFixed(1)+' MiB'}
const detailText=a=>a?.detail==null?'':(typeof a.detail==='string'?a.detail:JSON.stringify(a.detail,null,2))
const shortHash=h=>{const v=String(h||'');return v.length>16?v.slice(0,12)+'…':v}
const riskChip=r=>({'L0':'ok','L1':'ok','L2':'warn','L3':'err','L4':'err'})[r]||'warn'
/* Risk values arrive as L0-L4 or side-effect words (read_only…):
   humanize both, never show a raw enum as a warning. */
const RISK_WORDS={read_only:['只读','ok'],readonly:['只读','ok'],none:['无副作用','ok'],
 write:['写入','warn'],delete:['删除','err'],execute:['执行','err'],
 network:['联网','warn'],move:['移动','warn']}
const riskLabel=r=>{const v=String(r||'L2')
 return RISK_WORDS[v]?.[0]||('风险 '+v)}
const riskClass=r=>RISK_WORDS[String(r||'')]?.[1]||riskChip(r)
const canAlways=a=>!!(a.action&&(a.path||a.files?.[0]))
const approvalSource=a=>a.workflow_id?('工作流 '+a.workflow_id+(a.node_id?' / '+a.node_id:''))
 :(a.task_id||a.task)?('任务 '+(a.task_id||a.task)):'待审批'
const expiryText=a=>{if(!a.expires_at)return '不过期（手动决定）'
 const ms=new Date(a.expires_at)-Date.now()
 if(ms<=0)return '已过期 '+fmtTime(a.expires_at)+'（fail-closed，不可批准）'
 const h=Math.floor(ms/3600000),m=Math.floor(ms%3600000/60000)
 return fmtTime(a.expires_at)+'（剩 '+(h?h+' 小时 ':'')+m+' 分钟）'}
/* memory */
const memQ=ref(''),memForm=reactive({key:'',value:''})
async function addMemory(){if(!memForm.key.trim())return
 const item={id:'m'+Date.now().toString(36),key:memForm.key,value:memForm.value,updated:'刚刚',source:'手动'}
 S.memory.unshift(item);memForm.key='';memForm.value=''
 if(!S.demo)await api('/api/memory',{method:'POST',body:JSON.stringify(item)})}
async function delMemory(m){S.memory=S.memory.filter(x=>x.id!==m.id)
 if(!S.demo){await api('/api/memory/'+encodeURIComponent(m.id),{method:'DELETE'});loadLive()}}
async function candDecide(c,ok){
 let r=await api(`/api/memory/candidates/${encodeURIComponent(c.id)}/${ok?'confirm':'reject'}`,
  {method:'POST',body:'{}'})
 if(!r.ok&&ok&&confirm('与旧记忆冲突，强制覆盖？'))
  r=await api(`/api/memory/candidates/${encodeURIComponent(c.id)}/confirm`,
   {method:'POST',body:JSON.stringify({force:true})})
 toast(r.ok?'已处理':(r.data?.error?.message||'失败'));loadLive()}
/* knowledge / wiki */
function applyKnowledge(d){if(!d)return
 if(Array.isArray(d.docs))S.kbDocs=d.docs
 if(Array.isArray(d.wiki))S.kbWiki=d.wiki
 if(Array.isArray(d.candidates))S.kbCandidates=d.candidates}
async function refreshKnowledge(){if(S.demo)return
 const r=await api('/api/knowledge');if(r.ok)applyKnowledge(r.data)}
const tagList=t=>Array.isArray(t)?t:(t?String(t).split(/[,，]/).map(x=>x.trim()).filter(Boolean):[])
const splitTags=s=>String(s||'').split(/[,，]/).map(x=>x.trim()).filter(Boolean)
const chunkCount=d=>Array.isArray(d.chunks)?d.chunks.length:(d.chunks??d.chunk_count??d.chunks_count??'—')
const kbQ=ref(''),kbHits=ref([]),kbSearching=ref(false)
const kbImport=reactive({title:'',source:'',category:'',tags:'',content:'',content_base64:'',fileName:''})
const wikiForm=reactive({id:'',title:'',category:'',tags:'',content:''})
const wikiCat=ref(''),wikiTag=ref('')
const wikiCats=computed(()=>[...new Set(S.kbWiki.map(w=>w.category).filter(Boolean))])
const wikiTags=computed(()=>[...new Set(S.kbWiki.flatMap(w=>tagList(w.tags)))])
const wikiShown=computed(()=>S.kbWiki.filter(w=>
 (!wikiCat.value||w.category===wikiCat.value)&&(!wikiTag.value||tagList(w.tags).includes(wikiTag.value))))
async function kbFile(ev){const f=ev.target.files[0];if(!f)return
 kbImport.fileName=f.name;kbImport.source=f.name
 if(!kbImport.title)kbImport.title=f.name.replace(/\.[^.]+$/,'')
 if(/\.pdf$/i.test(f.name)){const buf=new Uint8Array(await f.arrayBuffer());let bin=''
  for(let i=0;i<buf.length;i+=0x8000)bin+=String.fromCharCode(...buf.subarray(i,i+0x8000))
  kbImport.content_base64=btoa(bin);kbImport.content=''}
 else{kbImport.content=await f.text();kbImport.content_base64=''}
 toast('已读取文件 '+f.name)}
async function kbDoImport(){
 if(!kbImport.title.trim())return toast('先填标题')
 if(!kbImport.content.trim()&&!kbImport.content_base64)return toast('粘贴文本或选择 txt/md/pdf 文件')
 const payload={title:kbImport.title.trim(),source:kbImport.source||kbImport.fileName||'手动导入',
  category:kbImport.category.trim(),tags:splitTags(kbImport.tags)}
 if(kbImport.content_base64)payload.content_base64=kbImport.content_base64
 else payload.content=kbImport.content
 if(S.demo){S.kbDocs.unshift({id:'kb'+Date.now().toString(36),...payload,
   chunks:Math.max(1,Math.ceil((payload.content||'').length/500)),content:payload.content||''})
  toast('已导入（演示）')}
 else{const r=await api('/api/knowledge/import',{method:'POST',body:JSON.stringify(payload)})
  if(!r.ok)return toast(r.data?.error?.message||'导入失败')
  toast('已导入并切块');await refreshKnowledge()}
 Object.assign(kbImport,{title:'',source:'',category:'',tags:'',content:'',content_base64:'',fileName:''})}
async function kbDelDoc(d){if(!confirm('删除文档「'+d.title+'」及其全部块？'))return
 if(S.demo){S.kbDocs=S.kbDocs.filter(x=>x.id!==d.id);return toast('已删除（演示）')}
 const r=await api('/api/knowledge/'+encodeURIComponent(d.id),{method:'DELETE'})
 toast(r.ok?'已删除':(r.data?.error?.message||'删除失败'));if(r.ok)refreshKnowledge()}
async function kbSearch(){const q=kbQ.value.trim();if(!q)return kbHits.value=[]
 kbSearching.value=true
 try{
  if(S.demo){const pool=[...S.kbDocs.map(d=>({doc_id:d.id,title:d.title,source:d.source,chunk:0,text:d.content||''})),
    ...S.kbWiki.map(w=>({doc_id:w.id,title:w.title,source:'Wiki',chunk:0,text:w.content||''}))]
   kbHits.value=pool.filter(h=>(h.title+h.text).includes(q))
    .map(h=>({...h,score:1,text:h.text.slice(0,220)}))}
  else{const r=await api('/api/knowledge/search?q='+encodeURIComponent(q)+'&top_k=10')
   kbHits.value=r.ok?(r.data?.hits||[]):[]
   if(!r.ok)toast(r.data?.error?.message||'搜索失败')}
 }finally{kbSearching.value=false}}
function wikiEdit(w){Object.assign(wikiForm,{id:w.id,title:w.title||'',category:w.category||'',
 tags:tagList(w.tags).join(','),content:w.content||''})}
function wikiReset(){Object.assign(wikiForm,{id:'',title:'',category:'',tags:'',content:''})}
async function wikiSave(){if(!wikiForm.title.trim())return toast('先填 Wiki 标题')
 const payload={title:wikiForm.title.trim(),category:wikiForm.category.trim(),
  tags:splitTags(wikiForm.tags),content:wikiForm.content}
 if(S.demo){if(wikiForm.id){const w=S.kbWiki.find(x=>x.id===wikiForm.id);if(w)Object.assign(w,payload)}
  else S.kbWiki.unshift({id:'w'+Date.now().toString(36),...payload})
  toast('已保存（演示）');return wikiReset()}
 const r=wikiForm.id
  ?await api('/api/wiki/'+encodeURIComponent(wikiForm.id),{method:'PUT',body:JSON.stringify(payload)})
  :await api('/api/wiki',{method:'POST',body:JSON.stringify(payload)})
 toast(r.ok?'已保存':(r.data?.error?.message||'保存失败'))
 if(r.ok){wikiReset();refreshKnowledge()}}
async function wikiDel(w){if(!confirm('删除 Wiki 条目「'+w.title+'」？'))return
 if(S.demo){S.kbWiki=S.kbWiki.filter(x=>x.id!==w.id);return toast('已删除（演示）')}
 const r=await api('/api/wiki/'+encodeURIComponent(w.id),{method:'DELETE'})
 toast(r.ok?'已删除':(r.data?.error?.message||'删除失败'));if(r.ok)refreshKnowledge()}
async function kbCandDecide(c,ok){
 if(S.demo){S.kbCandidates=S.kbCandidates.filter(x=>x.id!==c.id)
  if(ok)S.kbWiki.unshift({id:'w'+Date.now().toString(36),title:c.title,category:c.category||'',
   tags:tagList(c.tags),content:c.content||''})
  return toast(ok?'已确认写入 Wiki（演示）':'已丢弃（演示）')}
 const r=await api(`/api/wiki/candidates/${encodeURIComponent(c.id)}/${ok?'confirm':'reject'}`,
  {method:'POST',body:'{}'})
 toast(r.ok?(ok?'已确认写入 Wiki':'已丢弃'):(r.data?.error?.message||'操作失败'))
 if(r.ok)refreshKnowledge()}
/* settings */
const setForm=reactive({api_key:'',clear_api_key:false})
const setBusy=ref(false),setResult=ref('')
const setPayload=()=>({base_url:S.settings.base_url,model_name:S.settings.model_name,
 api_key:setForm.api_key,clear_api_key:setForm.clear_api_key,
 temperature:+S.settings.temperature,max_input_tokens:+S.settings.max_input_tokens,
 max_output_tokens:+S.settings.max_output_tokens,request_timeout_ms:+S.settings.request_timeout_ms})
function applyModelDTO(d,available){const m=d?.model||d;if(m&&(m.base_url!==undefined||m.model_name!==undefined)){
 S.settings={...S.settings,...m};syncModels(available)}}
async function saveSettings(){
 if(S.demo){if(setForm.clear_api_key)S.settings.api_key_set=false
  else if(setForm.api_key)S.settings.api_key_set=true
  setForm.api_key='';setForm.clear_api_key=false;syncModels()
  setResult='已保存（演示），立即生效';return toast(setResult)}
 setBusy.value=true
 try{const r=await api('/api/settings/model',{method:'PUT',body:JSON.stringify(setPayload())})
  if(r.ok){applyModelDTO(r.data);setForm.api_key='';setForm.clear_api_key=false
   setResult='已保存，立即生效（api_key '+(S.settings.api_key_set?'已设置':'未设置')+'）'}
  else setResult=r.data?.error?.message||'保存失败'
  toast(setResult)}finally{setBusy.value=false}}
async function testSettings(){
 if(S.demo){setResult='演示：测试连接只查 /models，不生成';return toast(setResult)}
 setBusy.value=true;setResult='测试中（只查 /models，不生成）…'
 try{const r=await api('/api/settings/model/test',{method:'POST',body:JSON.stringify(setPayload())})
  applyModelDTO(r.data,!!(r.data?.test?.ok&&r.data?.test?.model_available))
  if(r.ok){setForm.api_key='';setForm.clear_api_key=false}
  const t=r.data?.test
  setResult=t?(t.ok?`连接正常 · ${t.latency_ms}ms · 模型${t.model_available?'可用':'不在列表'}`
   :(t.error||t.hint||'连接失败')):(r.data?.error?.message||'测试失败')
  toast(setResult)}finally{setBusy.value=false}}
/* Agent token: GET /api/settings/agent-token -> {token},
   POST /api/settings/agent-token/rotate -> {token}. Shown masked by
   default; failures surface as errors, never as a fake token. */
const agentToken=reactive({value:'',shown:false,busy:false,err:''})
async function loadAgentToken(){
 if(S.demo){agentToken.value='';agentToken.err='演示模式没有 agent token（真机在设置页查看）';return}
 agentToken.busy=true;agentToken.err=''
 try{const r=await api('/api/settings/agent-token')
  const tok=r.data?.token||r.data?.agent_token||''
  if(r.ok&&tok){agentToken.value=tok}
  else{agentToken.value='';agentToken.err=r.data?.error?.message||('获取 agent token 失败（HTTP '+r.status+'）')}}
 catch(e){agentToken.value='';agentToken.err='获取 agent token 失败：网络错误（'+e.message+'）'}
 finally{agentToken.busy=false}}
async function rotateAgentToken(){
 if(S.demo)return toast('演示模式不轮换 agent token')
 if(!confirm('轮换后旧 agent token 立即失效，正在用旧 token 的小模型需要换新。确定轮换？'))return
 agentToken.busy=true;agentToken.err=''
 try{const r=await api('/api/settings/agent-token/rotate',{method:'POST',body:'{}'})
  const tok=r.data?.token||r.data?.agent_token||''
  if(r.ok&&tok){agentToken.value=tok;agentToken.shown=false;toast('agent token 已轮换，旧 token 已失效')}
  else agentToken.err=r.data?.error?.message||('轮换失败（HTTP '+r.status+'），旧 token 状态以服务端为准')}
 catch(e){agentToken.err='轮换失败：网络错误（'+e.message+'），结果未知，请重新加载确认'}
 finally{agentToken.busy=false}}
async function copyAgentToken(){
 if(!agentToken.value)return
 try{await navigator.clipboard.writeText(agentToken.value);toast('agent token 已复制')}
 catch(e){const ta2=document.createElement('textarea');ta2.value=agentToken.value
  document.body.appendChild(ta2);ta2.select();document.execCommand('copy');ta2.remove()
  toast('agent token 已复制')}}
watch(()=>S.view,v=>{if(v==='settings')loadAgentToken()})
/* skills */
const capState=s=>s.approval!=='已批准'?(s.approval==='已拒绝'?'已拒绝，不可用':'待审批，不可启用')
 :(s.manual_enabled??s.enabled)?(s.dsh_synced?'已启用 · dsh 已同步':'已启用 · 同步到 dsh 中'):'已批准 · 未启用（手动开关关闭）'
async function toggleSkill(s){const on=s.manual_enabled??s.enabled
 if(on&&s.approval!=='已批准'){s.manual_enabled=false;s.enabled=false
  return toast('未批准不能启用：先批准锁定哈希，再手动打开开关')}
 if(S.demo){s.enabled=on;s.dsh_synced=on&&s.approval==='已批准'
  return toast(on?'已启用并同步到 dsh（演示）':'已关闭并从 dsh 移除（演示）')}
 const r=await api(`/api/capabilities/${encodeURIComponent(s.id)}/toggle`,
  {method:'POST',body:JSON.stringify({enabled:on,kind:String(s.kind).toLowerCase()})})
 if(!r.ok){s.manual_enabled=!on;toast(r.data?.error?.message||'切换失败')}
 else toast(on?'已启用，正在同步到 dsh':'已关闭，已从 dsh 移除')
 loadLive()}
async function skillDecide(s,ok){
 if(S.demo){s.approval=ok?'已批准':'已拒绝';if(!ok){s.manual_enabled=false;s.enabled=false;s.dsh_synced=false}
  return toast(ok?'已批准锁定哈希，手动打开开关才启用（演示）':'已拒绝（演示）')}
 const r=await api(`/api/capabilities/${encodeURIComponent(s.id)}/${ok?'approve':'reject'}`,
  {method:'POST',body:JSON.stringify({kind:String(s.kind).toLowerCase()})})
 toast(r.ok?(ok?'已批准锁定哈希，手动打开开关才启用并同步 dsh':'已拒绝'):(r.data?.error?.message||'失败'));loadLive()}
async function capDelete(s){if(!confirm('删除 '+s.name+'？会同时从 dsh 移除。'))return
 if(S.demo){S.skills=S.skills.filter(x=>x.id!==s.id);return toast('已删除（演示）')}
 const r=await api('/api/capabilities/'+encodeURIComponent(s.id),{method:'DELETE',
  body:JSON.stringify({kind:String(s.kind).toLowerCase()})})
 toast(r.ok?'已删除并从 dsh 移除':(r.data?.error?.message||'删除失败'));loadLive()}
/* capability import: file/paste -> preview -> confirm */
const capImport=reactive({open:false,kind:'skill',name:'',content:'',fileName:'',zipBase64:'',preview:null,err:'',busy:false})
const capPlaceholder=computed(()=>capImport.kind==='mcp'
 ?JSON.stringify({mcpServers:{'my-mcp':{command:'npx',args:['-y','pkg']}}})
 :'---\nname: my-skill\ndescription: 做什么\npermissions: read_only\n---\n正文…')
function capImportOpen(kind){Object.assign(capImport,{open:true,kind:kind||'skill',name:'',content:'',fileName:'',zipBase64:'',preview:null,err:''})}
async function capFile(ev){const f=ev.target.files[0];ev.target.value='';if(!f)return
 capImport.fileName=f.name;capImport.preview=null;capImport.zipBase64='';capImport.err='';capImport.busy=true
 try{await capReadFile(f)}catch(e){capImport.err='读取文件失败：'+e.message}finally{capImport.busy=false}}
async function capReadFile(f){
 capImport.name=capImport.kind==='skill'?f.name.replace(/\.(md|json|txt|zip)$/i,'').replace(/^SKILL$/i,''):''
 const head=new Uint8Array(await f.slice(0,4).arrayBuffer())
 const isZip=/\.zip$/i.test(f.name)||(head[0]===0x50&&head[1]===0x4b&&head[2]===0x03&&head[3]===0x04)
 if(isZip){
  if(f.size>20*1024*1024){capImport.err='zip 包超过 20MB 上限';return}
  const buf=new Uint8Array(await f.arrayBuffer());let bin=''
  for(let i=0;i<buf.length;i+=32768)bin+=String.fromCharCode(...buf.subarray(i,i+32768))
  capImport.zipBase64=btoa(bin);capImport.content=''
  if(/mcp/i.test(f.name))capImport.kind='mcp'
  toast('已读取 zip 包 '+f.name+'，点预览解析（后端解包校验，不执行包内文件）');return}
 const raw=await f.arrayBuffer()
 try{capImport.content=new TextDecoder('utf-8',{fatal:true}).decode(raw)}
 catch{capImport.content=new TextDecoder('gbk').decode(raw)}
 if(/mcp/i.test(f.name)||capImport.content.includes('mcpServers'))capImport.kind='mcp'
 toast('已读取 '+f.name+'，点预览解析')}
function capPayload(){return{kind:capImport.kind,name:capImport.name,
 content:capImport.content,content_base64:capImport.zipBase64,
 filename:capImport.fileName,source:capImport.fileName||'手动导入'}}
async function capPreview(){
 if(!capImport.content.trim()&&!capImport.zipBase64)return capImport.err='先选择文件（含 .zip 包）或粘贴内容'
 capImport.err='';capImport.busy=true
 try{
  if(S.demo){capImport.preview={kind:capImport.kind,id:capImport.name||'demo-skill',
   name:capImport.name||'demo-skill',version:'1.0.0',hash:'sha256:演示哈希（真机由后端计算）',
   risk:'L1',perm:'read_only',warnings:['演示预览：真机由后端解析 frontmatter/JSON 并算哈希'],
   content_preview:capImport.zipBase64?('zip 包 '+capImport.fileName+'（演示：真机由后端解包校验）'):capImport.content.slice(0,600)};return}
  const r=await api('/api/capabilities/preview',{method:'POST',body:JSON.stringify(capPayload())})
  if(r.ok)capImport.preview=r.data.preview
  else capImport.err=r.data?.error?.message||'预览失败'
 }finally{capImport.busy=false}}
async function capDoImport(){
 if(!capImport.preview)return toast('先预览，确认无误再导入')
 capImport.busy=true
 try{
  if(S.demo){const pv=capImport.preview
   S.skills.unshift({id:pv.id,name:pv.name,kind:pv.kind==='mcp'?'MCP':'Skill',source:'导入（演示）',
    version:pv.version||'',hash:pv.hash,enabled:false,manual_enabled:false,dsh_synced:false,
    approval:'待审批',perm:pv.perm||'',risk:pv.risk,description:pv.description||''})
   capImport.open=false;return toast('已导入为待审批（演示）')}
  const r=await api('/api/capabilities/import',{method:'POST',body:JSON.stringify(capPayload())})
  if(r.ok){capImport.open=false;toast('已导入为待审批：批准锁定哈希后，手动打开开关才同步到 dsh');loadLive()}
  else capImport.err=r.data?.error?.message||'导入失败'
 }finally{capImport.busy=false}}
/* browser */
const shot=ref('')
/* Mirror of backend NormalizeNavigationURL: bare domains get
   https:// (localhost/private get http://), empty/garbage gets an
   actionable hint instead of a bare browser_bad_url. */
function normalizeBrowserUrl(raw){
 let v=(raw||'').trim().replace(/^["'<>`]+|["'<>`]+$/g,'').trim()
 if(!v)return{err:'URL 为空：请输入域名或完整地址，例如 example.com 或 https://example.com（无协议会自动补 https://）'}
 if(v==='about:blank')return{url:v}
 if(/\s/.test(v))return{err:'URL 含空格，不是有效地址：请输入域名或完整地址，例如 example.com'}
 if(v.startsWith('//'))v='https:'+v
 else{const m=v.match(/^([a-zA-Z][a-zA-Z0-9+.-]*):(.*)$/)
  if(m){const scheme=m[1].toLowerCase(),rest=m[2]
   if(scheme!=='http'&&scheme!=='https'){
    if(scheme.includes('.')||/^\d{1,5}([/?#]|$)/.test(rest))
     v=(/^(localhost|127\.|10\.|192\.168\.|172\.(1[6-9]|2\d|3[01])\.)/.test(scheme)?'http':'https')+'://'+v
    else return{err:'不允许 '+scheme+': 协议（仅 http/https）：直接输入域名即可，例如 example.com'}}}
  else{const host=v.split(/[/?#]/)[0].split(':')[0].toLowerCase()
   v=((host==='localhost'||host.endsWith('.local')||/^(127\.|10\.|192\.168\.|172\.(1[6-9]|2\d|3[01])\.)/.test(host))?'http':'https')+'://'+v}}
 let u;try{u=new URL(v)}catch(e){return{err:'无法解析 URL：请输入域名或完整地址，例如 example.com 或 https://example.com'}}
 if(!u.hostname||(u.hostname!=='localhost'&&!u.hostname.includes('.')&&!/^\d+\.\d+\.\d+\.\d+$/.test(u.hostname)))
  return{err:'缺少完整域名：请输入例如 example.com（本机服务可用 localhost:端口）'}
 return{url:u.toString()}}
async function navigate(){const n=normalizeBrowserUrl(S.browserUrl)
 if(n.err){S.browserErr=n.err;toast(n.err);return}
 S.browserErr='';S.browserUrl=n.url
 if(S.demo){S.browserLog.push('打开 '+n.url+'（演示）');return}
 const r=await api('/api/browser/navigate',{method:'POST',body:JSON.stringify({url:n.url})})
 const els=r.data?.snapshot?.elements
 if(els){S.browserEls=els;S.browserSnapshotId=r.data?.snapshot?.snapshot_id||r.data?.snapshot?.id||''}
 if(!r.ok){S.browserErr=r.data?.error?.message||'导航失败';toast(S.browserErr)}
 S.browserLog.push(r.ok?'打开 '+n.url:(r.data?.error?.message||'导航失败'))
 const st=await api('/api/browser/status');if(st.ok)S.browserStatus=st.data}
async function saveBrowserSettings(){
 if(S.demo)return toast('演示：保存后立即生效，不用重启')
 const r=await api('/api/settings/browser',{method:'PUT',body:JSON.stringify({
  allow_private_hosts:S.browserSettings.allow_private_hosts_text,
  allow_fake_ip:!!S.browserSettings.allow_fake_ip,executable_path:S.browserSettings.executable_path||''})})
 if(r.ok&&r.data?.browser)S.browserSettings={...S.browserSettings,...r.data.browser}
 toast(r.ok?'浏览器设置已保存，立即生效':(r.data?.error?.message||'保存失败'))}
async function clickEl(e){S.browserLog.push('点击 ['+e.n+'] '+e.text)
 if(S.demo)return
 const r=await api('/api/browser/action',{method:'POST',
  body:JSON.stringify({tool:'browser_click',args:{snapshot_id:S.browserSnapshotId||'',ref:e.n},approved:false})})
 if(r.data?.snapshot?.elements){S.browserEls=r.data.snapshot.elements;S.browserSnapshotId=r.data.snapshot.snapshot_id||r.data.snapshot.id||S.browserSnapshotId}
 if(!r.ok)S.browserLog.push(r.data?.error?.message||'动作失败（可能需审批）')}
const shotCoord=ref('')
async function screenshot(grid){if(S.demo)return toast('演示截图：真机点此抓一张，不推流')
 const r=await fetch('/api/browser/screenshot'+(grid?'?grid=1':''))
 if(r.ok){shot.value=URL.createObjectURL(await r.blob());shotCoord.value=grid?'网格截图：每 100px 一格，坐标为视口 CSS 像素，悬停图片看坐标':''}
 else toast('截图失败')}
function shotMove(ev){const img=ev.currentTarget,r=img.getBoundingClientRect()
 const x=Math.round((ev.clientX-r.left)/r.width*img.naturalWidth)
 const y=Math.round((ev.clientY-r.top)/r.height*img.naturalHeight)
 shotCoord.value='坐标 x='+x+' y='+y+'（图片 '+img.naturalWidth+'×'+img.naturalHeight+'）'}
/* system */
async function backupNow(kind){if(S.demo){const b={id:'demo-'+Date.now(),kind:kind==='extensions-snapshot'?'pre-change':kind,
  created_at:new Date().toISOString(),files:[{path:'state.db'}],total_size:1048576}
 S.backups.unshift(b);S.lastBackup=b;return toast('快照已建（演示）：'+b.id)}
 const r=await api('/api/backup',{method:'POST',body:JSON.stringify({kind})})
 toast(r.ok?'快照已建：'+(r.data?.backup?.id||''):'备份失败');loadLive()}
async function restore(b){if(!confirm('恢复到此快照？恢复前会自动快照当前状态，恢复后需重启。'))return
 if(S.demo)return toast('演示恢复')
 const r=await api('/api/backup/'+encodeURIComponent(b.id||b)+'/restore',
  {method:'POST',body:JSON.stringify({confirm:true})})
 toast(r.ok?'已恢复，请重启服务':'恢复失败');loadLive()}
const cronForm=reactive({expr:'0 9 * * *',objective:''})
async function addCron(){if(S.demo)return toast('演示定时任务')
 const r=await api('/api/cron',{method:'POST',body:JSON.stringify({...cronForm,enabled:true})})
 toast(r.ok?'已添加':'添加失败');loadLive()}
async function cronToggle(c){c.enabled=!c.enabled
 if(!S.demo){await api('/api/cron/'+encodeURIComponent(c.id)+'/toggle',
  {method:'POST',body:JSON.stringify({enabled:c.enabled})});loadLive()}}
async function cronDel(c){if(!S.demo)await api('/api/cron/'+encodeURIComponent(c.id),{method:'DELETE'});loadLive()}
async function enroll2fa(){if(S.demo)return toast('演示 2FA')
 const r=await api('/api/auth/2fa/enroll',{method:'POST',body:'{}'})
 if(r.data?.secret){const code=prompt('把密钥加入验证器后输入 6 位码确认：\n'+r.data.secret)
  if(code){const rr=await api('/api/auth/2fa/confirm',{method:'POST',body:JSON.stringify({code})})
   alert('恢复码（只显示一次）：\n'+(rr.data?.recovery_codes||[]).join('\n'));loadLive()}}}
async function revokeRemote(){if(S.demo)return toast('演示撤销')
 const r=await api('/api/auth/sessions/revoke-remote',{method:'POST',body:'{}'})
 toast('已撤销远程会话 '+(r.data?.revoked??0)+' 个')}
/* env wizard + dsh supervision */
const DSH_ST={running:'运行中',starting:'启动中',restarting:'重启中',not_found:'未找到',
 failed:'失败',disabled:'已关闭自动拉起',stopped:'已停止',direct:'降级直连模式'}
const ENV_ST={ok:'正常',warn:'警告',missing:'缺失',error:'异常'}
function envAction(it){const a=it.action||(it.fixable?'fix':'')
 if(a==='fix')return envFix(it)
 if(a==='download')return dshDownload()
 if(a==='settings'){S.view='settings';return toast('在设置页填模型 API，保存立即生效')}
 if(a==='link'&&it.action_target){window.open(it.action_target,'_blank','noopener');return}
 if(it.id==='model'){S.view='settings';return}
 toast(it.hint||'该项需手动处理')}
async function dshSyncConfig(){const r=await api('/api/dsh/config-import');if(!r.ok){toast(r.data?.message||'读取 dsh 配置失败');return}
 const d=r.data.dsh;if(!d?.found){toast('未找到 dsh profile 配置');return}
 const conf=r.data.conflicts||[]
 const msg=`dsh 配置：${d.base_url||''} / ${d.model||''}\n来源：${d.source_path||''}`+(conf.length?`\n与 Lever 冲突：${conf.join(', ')}。确定=以 dsh 为准同步，取消=保留 Lever。`:'\n与 Lever 一致或无冲突，确定同步？')
 if(!confirm(msg)){await api('/api/dsh/config-import',{method:'POST',body:JSON.stringify({source:'lever'})});toast('保留 Lever 配置');return}
 const r2=await api('/api/dsh/config-import',{method:'POST',body:JSON.stringify({source:'dsh'})})
 toast(r2.ok?'已同步 dsh 配置到 Lever':'同步失败：'+(r2.data?.message||''))
 if(r2.ok){const sm=await api('/api/settings/model');if(sm.ok)applyModelDTO(sm.data)}
 loadEnv()}
async function loadEnv(){if(S.demo)return toast('演示环境数据（与演示 dsh/模型状态一致）')
 const r=await api('/api/env');if(r.ok){S.env=r.data;S.dsh=r.data.dsh;if(document.activeElement?.id!=='dsh-path-input')S.dshPathInput=r.data.dsh?.manual_path||''}}
async function envFix(it){if(S.demo)return toast('演示模式不真修')
 S.envBusy=true
 const r=await api('/api/env/fix',{method:'POST',body:JSON.stringify({id:it.id})})
 toast(r.ok?(r.data?.message||'已补全'):(r.data?.error?.message||'补全失败'))
 S.envBusy=false;loadEnv()}
async function dshDownload(){sessionStorage.setItem('pa-dsh-prompted','1');modal.value=null
 if(S.demo)return toast('演示模式不真下载')
 const r=await api('/api/dsh/install',{method:'POST',body:JSON.stringify({confirm:true})})
 toast(r.ok?'开始下载 dsh 固定版，校验哈希后装到 data/tools/dsh':'启动下载失败')
 S.view='env';pollInstall()}
async function dshDecline(){sessionStorage.setItem('pa-dsh-prompted','1');modal.value=null
 if(S.demo)return toast('演示：降级直连模式')
 const r=await api('/api/dsh/decline',{method:'POST',body:'{}'})
 toast(r.ok?'已进入降级直连模式（子 agent 不可用）':'操作失败');loadEnv()}
async function pollInstall(){for(let i=0;i<120;i++){await new Promise(r=>setTimeout(r,3000))
  await loadEnv();const ins=S.env?.install
  if(ins&&!ins.running){toast(ins.done?'dsh 已安装并自动拉起':('dsh 下载失败：'+(ins.error||'')));return}}}
async function dshAutoStart(on){if(S.demo){if(S.dsh)S.dsh.auto_start=on;return toast('演示开关')}
 const r=await api('/api/dsh/auto-start',{method:'POST',body:JSON.stringify({enabled:on})})
 toast(r.ok?(on?'已开启自动拉起':'已关闭自动拉起，dsh 已停止'):'设置失败');loadEnv()}
async function dshSavePath(){if(S.demo)return toast('演示模式不真保存')
 S.envBusy=true
 const r=await api('/api/dsh/path',{method:'POST',body:JSON.stringify({path:S.dshPathInput.trim()})})
 S.envBusy=false
 if(r.ok){toast(S.dshPathInput.trim()?('dsh 路径已验证并保存：'+r.data.path+' · '+(r.data.version||'')):'已清除手动路径，恢复自动检测');sessionStorage.setItem('pa-dsh-prompted','1')}
 else toast(r.data?.error?.message||'路径验证失败')
 loadEnv()}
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
   if(!NAV.some(n=>n[0]===params.view))return ack(false,'未知页面 '+params.view)
   S.view=params.view;return ack(true,'已打开页面 '+params.view)}
  if(action==='load_recipe'||action==='load_workflow'||action==='load_template'){
   let src=params.preview||params
   if(!Array.isArray(src.nodes)||!src.nodes.length)return ack(false,'载入内容没有节点')
   if(action!=='load_workflow'){const r=previewToCanvas(src)
    if(r.err)return ack(false,'载入失败：'+r.err);src=r.preview}
   externalCanvasLoad()
   S.nodes=structuredClone(src.nodes).map((n,i)=>({id:n.id||'n'+i,type:n.type||'llm',
    name:n.name||n.title||n.id||'节点'+(i+1),x:n.x||40+i*300,y:n.y||160,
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
   return ack(true,'已载入画布（未运行）：'+S.workflowName)}
  if(action==='load_canvas'){
   if(!Array.isArray(params.nodes)||params.nodes.some(n=>!n||typeof n!=='object'))
    return ack(false,'load_canvas 参数不合法：nodes 必须是节点对象数组')
   if(params.edges!==undefined&&!Array.isArray(params.edges))
    return ack(false,'load_canvas 参数不合法：edges 必须是数组')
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
   return ack(true,'画布已按 API 草稿更新')}
  if(action==='run_current'){S.view='canvas';const r=await runWorkflow()
   return ack(r.ok,r.reason)}
  if(action==='select_node'){
   if(!S.nodes.some(n=>n.id===params.node_id))return ack(false,'画布上没有节点 '+params.node_id)
   S.view='canvas';S.selected=params.node_id;return ack(true,'已选中节点 '+params.node_id)}
  if(action==='toast'){toast(params.message||'');return ack(true,'已提示')}
  if(action==='refresh'){const r=await loadLive()
   return ack(r.ok,r.ok?'已刷新数据':'刷新部分失败：'+r.failed+'/'+r.total+' 个接口失败')}
  if(action==='snapshot')return ack(true,'结构化快照已回报')
  ack(false,'不支持的动作 '+action)
 }catch(e){ack(false,'执行失败：'+e.message)}})
async function checkMe(){
 try{const me=await api('/api/me')
  if(me.ok){backendDown.value=false;S.authed=true;await loadLive()
   if(S.view==='settings')loadAgentToken();return true}
  if(me.data?.error?.code==='setup_required')S.setup=true
  else if(me.status===401)authForm.err='未登录或登录已过期，请重新登录'
  else authForm.err=me.data?.error?.message||'后端返回异常（HTTP '+me.status+'）'
 }catch(e){/* backend unreachable: stay on the login page with a
   disconnect banner + retry — never fall into demo mode (P1-7);
   demo is explicit only (?demo=1 or file:). */
  backendDown.value=true;authForm.err='后端连接失败：服务可能未启动或已退出'
  probeHealth()}
 return false}
onMounted(async()=>{
 if(params.get('view')==='login'||params.get('view')==='setup'){
  S.setup=params.get('view')==='setup';return}
 if(params.get('demo')==='1'||location.protocol==='file:'){S.demo=true;S.authed=true
  if(S.view==='settings')loadAgentToken();return}
 await checkMe()})
const stChip=s=>{const v=TASK_ST[s]||[s,''];return [t(v[0]),v[1]]}
</script>
<template>
<div v-if="!S.authed" class="authwrap">
 <div class="card authcard">
  <div class="logo" style="text-align:left">Lever<small>SMALL AGENTS</small></div>
  <p class="muted small" style="margin:2px 0 0">Small agents. Big tasks. One coordinated system.</p>
  <h2 style="margin:6px 0 4px">{{S.setup?'首次初始化':'登录'}}</h2>
  <p class="muted small">{{S.setup?'输入数据目录 setup-code.txt 里的一次性码，设置你的密码。':'本地控制台，密码只在本机校验。'}}</p>
  <div v-if="S.setup" class="field"><label>{{t('一次性码')}}</label><input class="inp" v-model="authForm.code"></div>
  <div class="field"><label>{{t('密码')}}</label><input class="inp" type="password" v-model="authForm.password" @keyup.enter="doAuth"></div>
  <div v-if="!S.setup" class="field"><label>TOTP（已启用 2FA 时填）</label><input class="inp num" v-model="authForm.totp"></div>
  <div v-if="backendDown" class="backend-down" role="alert" style="margin:8px 0">
   后端连接已断开（服务可能未启动或已退出）。正在自动重连…
   若长时间不恢复，请用 start-lever.bat 重新启动（崩溃原因见 lever-crash.log）。
   <button class="btn sm" @click="checkMe">立即重试</button></div>
  <p v-if="authForm.err" style="color:var(--err)">{{authForm.err}}</p>
  <button class="btn primary" style="width:100%" @click="doAuth">{{S.setup?'设置密码并进入':'登录'}}</button>
 </div>
</div>
<div v-else class="shell">
 <nav class="rail">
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
  <div v-if="backendDown" class="backend-down" role="alert">
   后端连接已断开（服务可能已退出或正在重启）。正在自动重连…
   若长时间不恢复，请用 start-lever.bat 重新启动（崩溃原因见 lever-crash.log）。
   <button class="btn sm" @click="probeHealth">立即重试</button></div>

  <div v-if="canvasConflict" class="backend-down canvas-conflict" role="alert">
   画布草稿冲突：服务端草稿已被 agent 或其他标签页更新，本地同步已暂停（不会静默覆盖）。
   <button class="btn sm" @click="resolveCanvasConflict('server')">载入服务端版</button>
   <button class="btn sm" @click="resolveCanvasConflict('local')">保留本地版覆盖服务端</button></div>
  <div v-if="S.view==='canvas'&&S.canvasProblems.length" class="canvas-problems">
   <button v-for="(p,i) in S.canvasProblems.slice(0,6)" :key="i" class="problem-chip"
    :class="p.severity==='warning'?'warn':'err'"
    :title="(p.fix||'')+(p.node_id?'（点击定位节点）':'')"
    @click="p.node_id&&(S.selected=p.node_id)">
    {{p.severity==='warning'?'⚠':'⛔'}} {{p.message}}<span v-if="p.fix" class="muted"> · {{p.fix}}</span>
   </button>
   <span v-if="S.canvasProblems.length>6" class="muted small">…共 {{S.canvasProblems.length}} 条</span>
  </div>
  <Canvas v-if="S.view==='canvas'" :nodes="S.nodes" :edges="S.edges" :selected="S.selected"
   :canvas-epoch="canvasEpoch" :subgraph-stack="S.subgraphStack"
   @update:subgraph-stack="v=>S.subgraphStack=v"
   :missing="S.missing" :models="S.models" :demo="S.demo" :side-open="sidePanelOpen" @update:side-open="setSidePanelOpen"
   :workflow-params="S.workflowParams" @update:workflow-params="v=>S.workflowParams=v"
   @update:nodes="v=>S.nodes=v" @update:edges="v=>S.edges=v" @select="id=>S.selected=id"
   @run="runWorkflow" @toast="toast" @install="installMissing" @make="makeMissing"
   @templates="showTemplates" @example="loadExample"/>
  <!-- approval cards pop up at the canvas bottom (Muse style);
       queue head only + count, full blast-radius info (v0.30 review) -->
  <div v-if="S.view==='canvas'&&S.approvals.length" class="approval-dock">
   <div v-for="a in [S.approvals[0]]" :key="a.id" class="approval-card"
    :class="'risk-'+riskClass(a.risk)" role="alertdialog" :aria-label="'待审批：'+a.title">
    <div class="row">
     <svg class="approval-shield" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true"><path d="M12 3l7 3v6c0 4.4-3 7.4-7 9-4-1.6-7-4.6-7-9V6z"/><path d="M9 12l2 2 4-4"/></svg>
     <h3 style="flex:1">{{a.title}}</h3>
     <span v-if="S.approvals.length>1" class="chip">1 / {{S.approvals.length}}</span>
     <span class="chip" :class="riskClass(a.risk)">{{riskLabel(a.risk)}}</span>
     <span class="chip">{{a.reversible===false?'不可逆':'可逆'}}</span></div>
    <div class="muted small">{{approvalSource(a)}}<span v-if="a.role"> · {{a.role}}</span></div>
    <details v-if="detailText(a)" class="codebox approval-detail">
     <summary>详情</summary><pre class="approval-pre">{{detailText(a)}}</pre></details>
    <p class="small" style="margin:4px 0"><b>范围</b> {{a.scope||'未声明'}} · 过期 {{expiryText(a)}}</p>
    <ul v-if="a.files?.length" class="files num"><li v-for="f in a.files" :key="f">{{f}}</li></ul>
    <ul v-if="a.commands?.length" class="files num"><li v-for="c in a.commands" :key="c">{{c}}</li></ul>
    <p v-if="a.content_hash||a.hash" class="small num muted" style="margin:2px 0">哈希
     <span :title="a.content_hash||a.hash">{{shortHash(a.content_hash||a.hash)}}</span></p>
    <p v-if="a.expired" class="small" style="color:var(--err)">已过期（fail-closed）：不能批准，请拒绝或让 agent 重新发起。</p>
    <div class="field"><input class="inp" v-model="rejectReasons[a.id]"
     placeholder="拒绝原因（拒绝时必填）" :aria-label="'拒绝原因'"></div>
    <div class="row">
     <button class="btn sm" :class="a.risk==='L3'||a.risk==='L4'?'danger':'primary'"
      :disabled="a.expired||decideBusy[a.id]" @click="decide(a,true)">{{a.risk==='L3'||a.risk==='L4'?'批准一次（高风险）':'批准一次'}}</button>
     <button v-if="canAlways(a)" class="btn sm" :disabled="a.expired||decideBusy[a.id]"
      @click="decide(a,true,true)">始终允许此类</button>
     <button class="btn sm danger-o" :disabled="decideBusy[a.id]" @click="decide(a,false)">拒绝</button>
     <button class="btn sm" @click="S.view='approvals'">审批中心</button></div>
   </div>
  </div>
  <!-- non-canvas pages: slim pending-approval banner -->
  <button v-if="S.view!=='canvas'&&S.view!=='approvals'&&S.approvals.length"
   class="approval-banner" @click="S.view='approvals'">
   有 {{S.approvals.length}} 张审批卡等你决定 — 点开审批中心</button>

  <div v-if="S.view!=='canvas'" class="content">
   <!-- chat -->
   <div v-if="S.view==='chat'" class="chatpage">
    <Chat :demo="S.demo" :model-name="S.settings.model_name" @toast="toast" @refresh="loadLive"/>
   </div>
   <!-- tasks -->
   <div v-else-if="S.view==='tasks'">
    <div class="row" style="margin-bottom:14px">
     <span class="muted small">子任务与工作流任务同列 · 进度/用时/token 以后端字段为准，缺失显示 —</span>
     <div style="flex:1"></div>
     <button class="btn sm" @click="clearTerminal">清理已结束</button>
     <button class="btn sm" @click="refreshTasks">{{t('刷新')}}</button></div>
    <div class="grid taskgrid">
     <div v-for="tk in taskRows" :key="tk.kind+':'+tk.id" class="card taskcard">
      <div class="row">
       <b class="tasktitle">{{tk.title}}</b>
       <span class="chip" :class="tk.kind==='workflow'?'info':''">
        {{tk.kind==='workflow'?'工作流':'子任务'}}</span>
       <span v-if="tk.role" class="chip">{{tk.role}}</span>
       <span class="chip" :class="stChip(tk.status)[1]">{{stChip(tk.status)[0]}}</span>
       <div style="flex:1"></div>
       <button v-if="['queued','running','planning','waiting_approval'].includes(tk.status)"
        class="btn sm" @click="cancelRow(tk)">{{t('取消')}}</button>
       <button v-if="tk.status==='failed'&&tk.kind!=='workflow'" class="btn sm"
        @click="retryTask(tk.raw)">{{t('缩小范围重试')}}</button>
       <button v-if="deletable(tk)" class="btn sm danger"
        :disabled="deleteBusy[tk.kind+':'+tk.id]" @click="deleteRow(tk)">删除</button>
      </div>
      <div class="muted small num taskmeta">{{tk.id}}<span v-if="tk.queue"> · 排位 {{tk.queue}}</span><span v-if="tk.nodeCount"> · 节点 {{tk.nodeDone}}/{{tk.nodeCount}}</span><span> · 用时 {{tk.durationMs!=null?fmtDuration(tk.durationMs):(tk.elapsed||'—')}}</span><span> · {{tk.tokens}} tok</span><span v-if="tk.createdAt"> · {{fmtTime(tk.createdAt)}}</span></div>
      <div class="taskprogress" :class="{indeterminate:tk.progress==null,
        failed:['failed','unknown'].includes(tk.status),
        done:['completed','succeeded','ok'].includes(tk.status)}"
       role="progressbar" :aria-valuenow="tk.progress??undefined"
       aria-valuemin="0" aria-valuemax="100">
       <i :style="tk.progress!=null?{width:tk.progress+'%'}:{}"></i></div>
      <div class="muted small num">{{tk.progress!=null?('进度 '+tk.progress+'%'):'进度 —（后端未返回）'}}<span v-if="tk.action"> · {{tk.action}}</span></div>
      <div v-if="tk.error||tk.errorCode" class="taskerror">
       <b>失败原因</b><span v-if="tk.errorCode" class="num"> [{{tk.errorCode}}]</span>
       <div class="taskpre">{{tk.error||'（后端只给了错误码，无详细消息）'}}</div>
       <div v-if="tk.nextHint" class="small">下一步：{{tk.nextHint}}</div></div>
      <details class="codebox taskstream" @toggle="toggleStream(tk,$event)">
       <summary>子 agent 输出<span v-if="['running','planning'].includes(tk.status)" class="livedot"></span><span class="muted small">（流式，展开查看）</span></summary>
       <div class="taskstream-box" :data-key="tk.kind+':'+tk.id" @scroll="streamScroll">
        <p v-if="streamOf(tk).loading&&!streamOf(tk).message" class="muted small">加载中…</p>
        <p v-if="streamOf(tk).error" class="small" style="color:var(--err)">{{streamOf(tk).error}}</p>
        <template v-if="streamOf(tk).tool">
         <div class="streamlabel">工具 / 动作</div>
         <pre class="streamtool">{{streamOf(tk).tool}}</pre></template>
        <template v-if="streamOf(tk).thought">
         <div class="streamlabel">思考</div>
         <div class="md taskmd streamthought" v-html="renderMd(streamOf(tk).thought)"></div></template>
        <template v-if="streamOf(tk).message">
         <div class="streamlabel">输出</div>
         <div class="md taskmd" v-html="renderMd(streamDisplay(streamOf(tk).message))"></div></template>
        <p v-if="!streamOf(tk).loading&&!streamOf(tk).message&&!streamOf(tk).thought&&!streamOf(tk).tool&&!streamOf(tk).error"
         class="muted small">{{['running','planning','queued','waiting_approval'].includes(tk.status)?'子 agent 还没有输出，展开后会随轮询自动刷新。':'暂无流式输出记录（旧任务或未启动）。'}}</p>
       </div></details>
      <details v-if="tk.output&&tk.output!==tk.action" class="codebox">
       <summary>输出 / 结论</summary><div class="md taskmd" v-html="renderMd(tk.output)"></div></details>
     </div>
     <p v-if="!taskRows.length" class="muted">{{t('暂无任务，去对话中心说个目标。')}}</p>
    </div>
   </div>
   <!-- approvals -->
   <div v-else-if="S.view==='approvals'">
    <div class="grid c2">
     <div v-for="a in S.approvals" :key="a.id" class="card">
      <div class="row"><h3 style="flex:1">{{a.title}}</h3>
       <span class="chip" :class="riskClass(a.risk)">{{riskLabel(a.risk)}}</span>
       <span class="chip">{{a.reversible===false?'不可逆':'可逆'}}</span></div>
      <div class="muted small num">{{a.id}}<span v-if="a.task_id||a.task"> · 任务 {{a.task_id||a.task}}</span><span v-if="a.role"> · {{a.role}}</span><span v-if="a.workflow_id"> · {{a.workflow_id}}/{{a.node_id}}</span></div>
      <details v-if="detailText(a)" class="codebox approval-detail">
       <summary>详情</summary><pre class="approval-pre">{{detailText(a)}}</pre></details>
      <p class="small"><b>{{t('范围')}}</b> {{a.scope||'未声明'}}<br><b>{{t('预算')}}</b> {{a.budget||'挂起不占模型租约、不堵队列'}}</p>
      <div class="small"><b>文件清单</b>
       <ul v-if="a.files?.length" class="num" style="margin:4px 0;padding-left:18px">
        <li v-for="f in a.files" :key="f">{{f}}</li></ul>
       <span v-else class="muted"> 未声明具体文件（按范围执行）</span></div>
      <div class="small"><b>命令</b>
       <ul v-if="a.commands?.length" class="num" style="margin:4px 0;padding-left:18px">
        <li v-for="c in a.commands" :key="c">{{c}}</li></ul>
       <span v-else class="muted"> 无直接命令</span></div>
      <p v-if="a.content_hash||a.hash" class="small num"><b>内容哈希</b>
       <span :title="a.content_hash||a.hash">{{shortHash(a.content_hash||a.hash)}}</span></p>
      <details v-if="a.code||a.diff||a.risk==='L3'" class="codebox"><summary>{{t('查看代码 / diff（批准前必看）')}}</summary>
       <pre>{{a.diff||a.code||'（后端未附代码文本：请按文件清单与哈希核对，改一字需重新审批）'}}</pre></details>
      <p class="muted small">发起 {{fmtTime(a.created_at||a.since)}} · 过期 {{expiryText(a)}}</p>
      <div class="field"><label>拒绝原因（拒绝时必填，记入历史）</label>
       <input class="inp" v-model="rejectReasons[a.id]" placeholder="例如：范围太大，先缩小到单个文件"></div>
      <div class="row"><button class="btn" :class="a.risk==='L3'?'danger':'primary'" :disabled="a.expired||decideBusy[a.id]" @click="decide(a,true)">{{a.risk==='L3'?t('批准一次（高风险）'):t('批准一次')}}</button>
       <button class="btn" :disabled="a.expired||decideBusy[a.id]" @click="decide(a,true,true)">始终允许此类</button>
       <button class="btn" :disabled="a.expired||decideBusy[a.id]" @click="decide(a,false)">{{t('拒绝')}}</button></div>
     </div>
    </div>
    <p v-if="!S.approvals.length" class="muted">{{t('没有待审批。审批挂起不占模型租约、不堵队列。')}}</p>
    <div class="card" style="margin-top:14px"><h3>审批历史（{{S.approvalHistory.length}}）</h3>
     <div v-for="h in S.approvalHistory" :key="h.id+h.decided_at" class="row"
      style="padding:8px 0;border-bottom:1px solid var(--line)">
      <span class="chip" :class="h.status==='approved'?'ok':h.status==='rejected'?'err':'warn'">
       {{({approved:'已批准',rejected:'已拒绝',expired:'已过期',cancelled:'已取消'})[h.status]||h.status}}</span>
      <div style="flex:1;min-width:200px"><b>{{h.title}}</b>
       <div class="muted small">{{fmtTime(h.decided_at)}} · {{h.decided_by||'—'}}<span v-if="h.reason"> · 原因：{{h.reason}}</span></div>
       <div v-if="h.content_hash||h.hash" class="muted small num" :title="h.content_hash||h.hash">{{shortHash(h.content_hash||h.hash)}}</div></div>
      <span class="chip" :class="riskChip(h.risk)">{{h.risk||'L2'}}</span></div>
     <p v-if="!S.approvalHistory.length" class="muted small">暂无历史决定。</p></div>
   </div>
   <!-- memory -->
   <div v-else-if="S.view==='memory'">
    <div class="card" style="margin-bottom:14px"><h3>{{t('新增记忆')}}</h3>
     <div class="row"><input class="inp" style="flex:1" v-model="memForm.key" placeholder="键">
      <input class="inp" style="flex:2" v-model="memForm.value" placeholder="值">
      <button class="btn primary" @click="addMemory">{{t('记住')}}</button></div></div>
    <div v-if="S.candidates.length" class="card" style="margin-bottom:14px"><h3>{{t('候选记忆（确认才写入）')}}</h3>
     <div v-for="c in S.candidates" :key="c.id" class="row" style="padding:8px 0;border-bottom:1px solid var(--line)">
      <div style="flex:1"><b>{{c.key}}</b><div class="small">{{c.value}}</div></div>
      <button class="btn sm primary" @click="candDecide(c,true)">{{t('确认')}}</button>
      <button class="btn sm" @click="candDecide(c,false)">{{t('丢弃')}}</button></div></div>
    <input class="inp" v-model="memQ" placeholder="搜索记忆…" style="margin-bottom:14px">
    <div class="grid c2">
     <div v-for="m in S.memory.filter(m=>!memQ||(m.key+m.value).includes(memQ))" :key="m.id" class="card">
      <div class="row"><b style="flex:1">{{m.key}}</b><span class="muted small">{{m.updated}} · {{m.source}}</span></div>
      <p class="small">{{m.value}}</p>
      <button class="btn sm" @click="delMemory(m)">{{t('删除')}}</button></div>
    </div>
   </div>
   <!-- knowledge / wiki -->
   <div v-else-if="S.view==='knowledge'">
    <div class="card" style="margin-bottom:14px"><h3>{{t('全文搜索')}}</h3>
     <div class="row"><input class="inp" style="flex:1" v-model="kbQ"
       placeholder="搜文档块与 Wiki 条目…" @keyup.enter="kbSearch">
      <button class="btn primary" :disabled="kbSearching" @click="kbSearch">{{kbSearching?'搜索中…':'搜索'}}</button></div>
     <div v-for="(h,i) in kbHits" :key="i" style="padding:10px 0;border-bottom:1px solid var(--line)">
      <div class="row"><b>{{h.title}}</b><span class="chip">{{h.source||'—'}}</span>
       <span class="muted small num">块 {{h.chunk??'—'}}<span v-if="h.score!=null"> · 分 {{(+h.score).toFixed(3)}}</span></span></div>
      <div class="small md" style="margin:6px 0 0" v-html="renderMd(h.text)"></div></div>
     <p v-if="kbQ&&!kbHits.length&&!kbSearching" class="muted small">{{t('无命中（或尚未搜索）。')}}</p></div>
    <div class="grid" style="margin-bottom:14px;grid-template-columns:repeat(auto-fit,minmax(min(340px,100%),1fr))">
     <div class="card"><h3>{{t('导入文档')}}</h3>
      <div class="field"><label>{{t('标题')}}</label><input class="inp" v-model="kbImport.title" placeholder="文档标题"></div>
      <div class="row">
       <div class="field" style="flex:1"><label>{{t('分类')}}</label><input class="inp" v-model="kbImport.category" placeholder="如 产品 / 运维"></div>
       <div class="field" style="flex:1"><label>标签（逗号分隔）</label><input class="inp" v-model="kbImport.tags" placeholder="手册,入门"></div>
       <div class="field" style="flex:1"><label>{{t('来源')}}</label><input class="inp" v-model="kbImport.source" placeholder="文件名 / URL / 手动"></div>
      </div>
      <div class="field"><label>{{t('文件（txt / md / pdf）')}}</label>
       <input class="inp" type="file" accept=".txt,.md,.pdf,text/plain,text/markdown,application/pdf" @change="kbFile">
       <p v-if="kbImport.fileName" class="muted small">已选 {{kbImport.fileName}}{{kbImport.content_base64?'（PDF 将以 base64 上传，后端提取文本）':'（文本已读入下方，可编辑）'}}</p></div>
      <div class="field"><label>{{t('或粘贴文本')}}</label>
       <textarea class="inp" rows="6" v-model="kbImport.content" placeholder="粘贴要入库的文本，导入后自动切块…"></textarea></div>
      <button class="btn primary" @click="kbDoImport">{{t('导入并切块')}}</button></div>
     <div class="card"><h3>{{t('候选区（确认才写入 Wiki）')}}</h3>
      <div v-for="c in S.kbCandidates" :key="c.id" style="padding:10px 0;border-bottom:1px solid var(--line)">
       <div class="row"><b style="flex:1">{{c.title}}</b>
        <span v-if="c.category" class="chip info">{{c.category}}</span>
        <span v-for="tag in tagList(c.tags)" :key="tag" class="chip">{{tag}}</span></div>
       <div v-if="c.source" class="muted small">来源：{{c.source}}</div>
       <p class="small" style="white-space:pre-wrap">{{c.content}}</p>
       <div class="row"><button class="btn sm primary" @click="kbCandDecide(c,true)">{{t('确认写入')}}</button>
        <button class="btn sm" @click="kbCandDecide(c,false)">{{t('丢弃')}}</button></div></div>
      <p v-if="!S.kbCandidates.length" class="muted small">{{t('暂无候选。对话/任务沉淀出的条目会先到这里，你确认后才进 Wiki。')}}</p></div>
    </div>
    <div class="card" style="margin-bottom:14px"><h3>文档库（{{S.kbDocs.length}}）</h3>
     <div v-for="d in S.kbDocs" :key="d.id" class="row" style="padding:10px 0;border-bottom:1px solid var(--line)">
      <div style="flex:1;min-width:200px"><b>{{d.title}}</b>
       <div class="muted small">来源：{{d.source||'—'}}<span v-if="d.category"> · {{d.category}}</span></div></div>
      <span v-for="tag in tagList(d.tags)" :key="tag" class="chip">{{tag}}</span>
      <span class="chip num">{{chunkCount(d)}} 块</span>
      <button class="btn sm" @click="kbDelDoc(d)">{{t('删除')}}</button></div>
     <p v-if="!S.kbDocs.length" class="muted small">{{t('还没有文档，在上方导入 txt/md/pdf 或粘贴文本。')}}</p></div>
    <div class="card" style="margin-bottom:14px"><h3>{{wikiForm.id?'编辑 Wiki 条目':'新建 Wiki 条目'}}</h3>
     <div class="row">
      <div class="field" style="flex:2"><label>{{t('标题')}}</label><input class="inp" v-model="wikiForm.title"></div>
      <div class="field" style="flex:1"><label>{{t('分类')}}</label><input class="inp" v-model="wikiForm.category"></div>
      <div class="field" style="flex:1"><label>标签（逗号分隔）</label><input class="inp" v-model="wikiForm.tags"></div>
     </div>
     <div class="field"><label>{{t('内容')}}</label><textarea class="inp" rows="5" v-model="wikiForm.content"></textarea></div>
     <div class="row"><button class="btn primary" @click="wikiSave">{{wikiForm.id?'保存修改':'新建条目'}}</button>
      <button v-if="wikiForm.id" class="btn" @click="wikiReset">{{t('取消编辑')}}</button></div></div>
    <div class="row" style="margin-bottom:14px">
     <b>Wiki 条目（{{wikiShown.length}}/{{S.kbWiki.length}}）</b><div style="flex:1"></div>
     <select class="inp" style="width:170px" v-model="wikiCat">
      <option value="">{{t('全部分类')}}</option><option v-for="c in wikiCats" :key="c" :value="c">{{c}}</option></select>
     <select class="inp" style="width:170px" v-model="wikiTag">
      <option value="">{{t('全部标签')}}</option><option v-for="tag in wikiTags" :key="tag" :value="tag">{{tag}}</option></select>
    </div>
    <div class="grid" style="grid-template-columns:repeat(auto-fit,minmax(min(340px,100%),1fr))">
     <div v-for="w in wikiShown" :key="w.id" class="card">
      <div class="row"><b style="flex:1">{{w.title}}</b>
       <span v-if="w.category" class="chip info">{{w.category}}</span>
       <span v-for="tag in tagList(w.tags)" :key="tag" class="chip">{{tag}}</span></div>
      <p class="small" style="white-space:pre-wrap">{{w.content}}</p>
      <div class="row"><button class="btn sm" @click="wikiEdit(w)">{{t('编辑')}}</button>
       <button class="btn sm" @click="wikiDel(w)">{{t('删除')}}</button></div></div>
    </div>
    <p v-if="!wikiShown.length" class="muted">{{t('没有符合筛选的 Wiki 条目。')}}</p>
   </div>
   <!-- diag -->
   <div v-else-if="S.view==='diag'">
    <div class="grid c3" style="margin-bottom:14px">
     <div class="card"><div class="muted small">{{t('常驻内存')}}</div><div class="big num">{{S.metrics.rss_mb??S.system.rss_mb??S.metrics.rss??'—'}} MiB</div></div>
     <div class="card"><div class="muted small">{{t('队列深度')}}</div><div class="big num">{{S.system.queue_depth??S.metrics.queue_depth??queueN}}</div></div>
     <div class="card"><div class="muted small">{{t('待审批')}}</div><div class="big num">{{S.approvals.length}}</div></div>
     <div class="card"><div class="muted small">{{t('运行时间')}}</div><div class="big num">{{S.metrics.uptime||(S.system.uptime_s?fmtDuration(S.system.uptime_s*1000):'—')}}</div></div>
     <div class="card"><div class="muted small">{{t('今日 token')}}</div><div class="big num">{{S.metrics.tokens_today||'—'}}</div></div>
     <div class="card"><div class="muted small">{{t('平均时延')}}</div><div class="big num">{{S.metrics.avg_latency||'—'}}</div></div>
    </div>
    <div v-if="watchdogRows.total" class="card" style="margin-bottom:14px">
     <div class="row"><h3 style="flex:1">Watchdog</h3>
      <span class="chip" :class="watchdogRows.bad.length?'err':'ok'">
       {{watchdogRows.bad.length?watchdogRows.bad.length+' 项异常':'全部正常'}}</span>
      <span class="muted small num">{{watchdogRows.okN}}/{{watchdogRows.total}} 正常<span v-if="watchdogRows.at"> · {{fmtTime(watchdogRows.at)}}</span></span></div>
     <div v-for="r in watchdogRows.bad" :key="r.component" class="small taskpre">
      <b>{{r.component}}</b> · {{r.status}}<span v-if="r.detail"> · {{r.detail}}</span></div>
     <p v-if="!watchdogRows.bad.length" class="muted small" style="margin:4px 0 0">
      正常组件已折叠，心跳/watchdog 事件在日志里合并计数不刷屏。</p></div>
    <div class="card"><div class="row"><h3 style="flex:1">{{t('事件日志')}}</h3>
     <button class="btn sm" @click="S.demo?toast('演示刷新'):refreshStatus().then(()=>toast('指标已刷新'))">{{t('刷新')}}</button>
     <button class="btn sm" @click="S.logs=[]">清空</button>
     <a v-if="!S.demo" class="btn sm" href="/api/diagnostics">{{t('下载诊断包（脱敏）')}}</a></div>
     <div class="diagfilters">
      <div class="seg" role="tablist" aria-label="日志级别">
       <button v-for="lv in ['all','error','warn','info','debug']" :key="lv"
        :class="{on:diagFilter.level===lv}" @click="diagFilter.level=lv">
        {{lv==='all'?'全部':lv}}<span v-if="lv!=='all'" class="num"> {{diagLevelCount(lv)}}</span></button></div>
      <select class="inp diagselect" v-model="diagFilter.source" aria-label="来源">
       <option value="all">全部来源</option>
       <option v-for="src in diagSources" :key="src" :value="src">{{src}}</option></select>
      <select class="inp diagselect" v-model="diagFilter.code" aria-label="代码">
       <option value="all">全部 code</option>
       <option v-for="c in diagCodes" :key="c" :value="c">{{c}}</option></select>
      <input class="inp diagsearch" v-model="diagFilter.q" placeholder="搜索日志…">
      <label class="row small" style="gap:6px">
       <span class="switch"><input type="checkbox" v-model="diagFilter.showNoisy"><i></i></span>
       显示 watchdog/心跳</label>
      <span class="muted small num">{{diagShown.length}}/{{S.logs.length}} 条</span></div>
     <div class="logbox diaglog">
      <div v-for="(l,i) in diagShown" :key="i+l.at+l.code" class="logrow" :class="l.level">
       <span class="logat num">{{l.at}}</span>
       <span class="chip logchip" :class="l.level==='error'?'err':l.level==='warn'?'warn':l.level==='info'?'info':''">{{l.level}}</span>
       <span class="logsrc num">{{l.source}}</span>
       <span class="logcode num">{{l.code}}</span>
       <span class="logmsg">{{l.message}}<span v-if="l.workflow_id||l.node_id" class="muted num"> {{[l.workflow_id,l.node_id].filter(Boolean).join('/')}}</span></span>
       <span v-if="l.count>1" class="chip num" title="同类事件已合并">×{{l.count}}</span>
      </div>
      <p v-if="!diagShown.length" class="muted" style="margin:0">
       {{S.logs.length?'当前筛选下无日志（watchdog/心跳默认折叠隐藏）。':'暂无事件'}}</p>
     </div></div>
   </div>
   <!-- settings -->
   <div v-else-if="S.view==='settings'" class="card" style="max-width:640px;padding-bottom:76px">
    <div class="row"><h3 style="flex:1">{{t('模型 API')}}</h3><span class="chip" :class="S.settings.base_url&&S.settings.model_name?'ok':'warn'">{{S.settings.base_url&&S.settings.model_name?(S.settings.api_key_set?'已配置 · api_key 已设置':'已配置 · 无 api_key（本地端点可空）'):'未配置完整：填 base_url 与模型名'}}</span></div><p class="muted small">{{t('保存后立即生效，不用重启。api_key 只写不读，留空=保持原 key。')}}</p>
    <div class="field"><label>base_url</label><input class="inp num" v-model="S.settings.base_url"></div>
    <div class="field"><label>model_name</label><input class="inp num" v-model="S.settings.model_name"></div>
    <div class="field"><label>api_key（{{S.settings.api_key_set?'已设置':'未设置'}}）</label>
     <input class="inp" type="password" v-model="setForm.api_key" :placeholder="S.settings.api_key_set?'留空保持不变':'未设置，可留空（本地端点）'"></div>
    <label v-if="S.settings.api_key_set" class="row small" style="margin-bottom:14px"><input type="checkbox" v-model="setForm.clear_api_key">{{t('清除已存 api_key')}}</label>
    <div class="field"><label>temperature（-1 = 服务端默认）· <span class="num">{{S.settings.temperature}}</span></label>
     <input type="range" min="-1" max="2" step="0.05" v-model.number="S.settings.temperature" style="width:100%"></div>
    <div class="row">
     <div class="field" style="flex:1"><label>max_input_tokens</label><input class="inp num" type="number" v-model.number="S.settings.max_input_tokens"></div>
     <div class="field" style="flex:1"><label>{{t('max_output_tokens（0 = 不限）')}}</label><input class="inp num" type="number" v-model.number="S.settings.max_output_tokens"></div>
     <div class="field" style="flex:1"><label>{{t('超时 ms')}}</label><input class="inp num" type="number" v-model.number="S.settings.request_timeout_ms"></div>
    </div>
    <div class="savebar"><button class="btn primary" :disabled="setBusy" @click="saveSettings">{{t('保存（立即生效）')}}</button>
     <button class="btn" :disabled="setBusy" @click="testSettings">{{t('测试连接')}}</button>
     <span v-if="setResult" class="small">{{setResult}}</span></div>
    <h3 style="margin-top:22px">权限模式</h3>
    <div class="permmode">
     <label><input type="radio" value="readonly" v-model="S.permissions.mode" @change="savePermissions"> 只读模式（只读/搜索/访问网站）</label>
     <label><input type="radio" value="approval" v-model="S.permissions.mode" @change="savePermissions"> 审批模式（默认：删除/修改/写脚本/执行/下载需审批；移动/只读/写代码/搜索/访问网站免批）</label>
     <label><input type="radio" value="full" v-model="S.permissions.mode" @change="savePermissions"> 完全访问</label>
     <p v-if="S.permissions.mode==='full'" class="permwarn">警告：完全访问权限可以让模型执行任何操作，谨慎打开。</p>
    </div>
    <h4>白名单（始终允许，可撤销）</h4>
    <div v-for="(r,i) in S.permissions.whitelist||[]" :key="i" class="row small">
     <span style="flex:1" class="num">{{r.action||'任意操作'}} · {{r.path||'任意路径'}}</span>
     <button class="btn sm" @click="revokeWhitelist(i)">撤销</button></div>
    <p v-if="!(S.permissions.whitelist||[]).length" class="muted small">暂无白名单。审批卡上点「始终允许此类」添加。</p>
    <h3 style="margin-top:22px">Agent token</h3>
    <p class="muted small">给小模型操作画布用，不能批审批/改权限。轮换后旧 token 立即失效。</p>
    <div class="row">
     <input class="inp num" style="flex:1" readonly
      :value="agentToken.value?(agentToken.shown?agentToken.value:'••••••••'+agentToken.value.slice(-4)):(agentToken.busy?'载入中…':'未载入')"
      aria-label="Agent token">
     <button class="btn sm" :disabled="!agentToken.value" @click="agentToken.shown=!agentToken.shown">{{agentToken.shown?'隐藏':'显示'}}</button>
     <button class="btn sm" :disabled="!agentToken.value" @click="copyAgentToken">复制</button>
     <button class="btn sm" :disabled="agentToken.busy" @click="rotateAgentToken">轮换</button>
     <button v-if="agentToken.err" class="btn sm" :disabled="agentToken.busy" @click="loadAgentToken">重新加载</button>
    </div>
    <p v-if="agentToken.err" class="small" style="color:var(--err)">{{agentToken.err}}</p>
    <h3 style="margin-top:22px">{{t('界面')}}</h3>
    <div class="field"><label>{{t('语言')}} / Language</label>
     <select class="inp" :value="lang" @change="setLang($event.target.value)" style="max-width:220px">
      <option value="zh">中文</option><option value="en">English</option></select></div>
    <div class="field"><label>{{t('字体')}}</label>
     <div class="fontswitch" :class="{pixel:font==='pixel'}" role="switch" :aria-checked="font==='pixel'"
      @click="setFont(font==='pixel'?'default':'pixel')">
      <div class="knob"></div>
      <span :class="{on:font!=='pixel'}">{{t('默认字体')}}</span>
      <span class="px" :class="{on:font==='pixel'}">MINECRAFT</span></div>
     <p class="muted small">{{t('像素字体为开源 Press Start 2P（OFL），中文回退系统字体。')}}</p></div>
    <div class="field"><label>{{t('工作流工具栏大小')}} · <span class="num">{{dockScale.toFixed(2)}}×</span></label>
     <input type="range" min="0.7" max="2" step="0.05" :value="dockScale"
      @input="setDockScale(+$event.target.value)" style="width:220px">
     <p class="muted small">{{t('画布右侧悬浮工具栏的缩放倍数，默认 1.30×，立即生效。')}}</p></div>
    <div class="field"><label>{{t('字号')}} · <span class="num">{{fontSize}}px</span></label>
     <input type="range" min="12" max="18" step="1" :value="fontSize"
      @input="setFontSize(+$event.target.value)" style="width:220px"></div>
    <h3 style="margin-top:22px">DeepSeek Harness</h3>
    <label class="row small" style="margin-bottom:8px">
     <span class="switch"><input type="checkbox" :checked="dshAutoStartOn"
      @change="dshAutoStart($event.target.checked)"><i></i></span>
     {{t('启动时自动拉起 dsh')}}（当前：{{dshAutoStartOn?'开':'关'}}）</label>
    <p class="muted small">{{t('状态')}}：{{DSH_ST[S.dsh?.state]||S.dsh?.state||'—'}}
     <span v-if="S.dsh?.mode==='direct'"> · {{S.dsh.mode_label}}</span></p>
    <button class="btn sm" @click="S.view='env'">{{t('环境检测')}}</button>
    <h3 style="margin-top:22px">{{t('极简浏览器')}}</h3>
    <p class="muted small">独立 profile 有头窗口，不接管日常 Edge/Chrome<span v-if="S.browserSettings.profile_dir">（<span class="num">{{S.browserSettings.profile_dir}}</span>）</span>。保存后立即生效。</p>
    <label class="row small" style="margin-bottom:8px">
     <span class="switch"><input type="checkbox" v-model="S.browserSettings.allow_fake_ip"><i></i></span>
     放行 Clash fake-IP DNS（198.18.0.0/15，默认开）</label>
    <p class="muted small">开 fake-IP 时公网域名会解析到 198.18.x.x，由代理核心拦截转发，不是局域网地址；关掉则这类域名会被私网防护拦截。真私网（192.168/10/127 等）无论开关都拦截，除非加入下面白名单。</p>
    <div class="field"><label>浏览器可执行路径（空=自动检测 Edge/Chrome；找不到浏览器时填 msedge.exe/chrome.exe 全路径）</label>
     <input class="inp num" v-model="S.browserSettings.executable_path" placeholder="如 C:\\Program Files\\Microsoft\\Edge\\Application\\msedge.exe"></div>
    <div class="field"><label>allow_private_hosts（允许访问的本机/局域网 host，逗号分隔，精确匹配）</label>
     <input class="inp num" v-model="S.browserSettings.allow_private_hosts_text" placeholder="如 192.168.1.1, router.local:8080（空=全部拦截）"></div>
    <div class="row"><button class="btn primary" @click="saveBrowserSettings">{{t('保存（立即生效）')}}</button></div>
   </div>
   <!-- skills -->
   <div v-else-if="S.view==='skills'">
    <div class="row" style="margin-bottom:14px">
     <button class="btn primary" @click="capImportOpen('skill')">导入 Skill</button>
     <button class="btn primary" @click="capImportOpen('mcp')">导入 MCP</button>
     <button class="btn" @click="backupNow('extensions-snapshot')">{{t('环境快照')}}</button>
     <span class="muted small">{{t('导入先预览 → 待审批 → 批准锁定哈希 → 手动打开开关启用并同步到 dsh；关闭开关即从 dsh 移除。')}}</span></div>
    <div v-if="S.dshSync" class="card" style="margin-bottom:14px">
     <div class="row"><b>dsh 同步</b>
      <span class="chip" :class="S.dshSync.ok?'ok':'warn'">{{S.dshSync.ok?'已同步':'未完全同步'}}</span>
      <span class="muted small">MCP：{{(S.dshSync.mcp||[]).join('、')||'无'}} · Skill：{{(S.dshSync.skills||[]).join('、')||'无'}}</span></div>
     <p class="muted small" style="margin:6px 0 0">{{S.dshSync.note}}</p></div>
    <div class="grid c2">
     <div v-for="s in S.skills" :key="s.kind+s.id" class="card">
      <div class="row"><b style="flex:1">{{s.name}}</b>
       <span class="chip info">{{s.kind}}</span>
       <span v-if="s.generated" class="chip info">{{t('模型生成')}}</span>
       <span class="chip" :class="s.approval==='已批准'?'ok':s.approval==='已拒绝'?'err':'warn'">{{s.approval}}</span>
       <label class="row small" style="gap:6px">{{(s.manual_enabled??s.enabled)?'启用':'关闭'}}
        <span class="switch"><input type="checkbox" :checked="s.manual_enabled??s.enabled"
         @change="s.manual_enabled=$event.target.checked;toggleSkill(s)"><i></i></span></label></div>
      <div class="muted small">{{s.version||'—'}} · {{s.source||'—'}}</div>
      <p v-if="s.description" class="small">{{s.description}}</p>
      <div class="small">权限：{{s.perm||'—'}}<span v-if="s.risk"> · 风险 {{s.risk}}</span></div>
      <div v-if="s.command" class="small num" style="word-break:break-all">命令：{{s.command}} {{(s.args||[]).join(' ')}}</div>
      <div class="small num muted" style="word-break:break-all">{{s.hash}}</div>
      <div class="row" style="margin-top:8px">
       <span class="chip" :class="s.dsh_synced?'ok':''">{{capState(s)}}</span><div style="flex:1"></div>
       <button v-if="s.approval!=='已批准'" class="btn sm primary" @click="skillDecide(s,true)">{{t('批准锁定')}}</button>
       <button v-if="s.approval==='已批准'" class="btn sm danger-o" @click="skillDecide(s,false)">{{t('撤销批准')}}</button>
       <button v-else-if="s.approval!=='已拒绝'" class="btn sm" @click="skillDecide(s,false)">{{t('拒绝')}}</button>
       <button class="btn sm" @click="capDelete(s)">删除</button></div>
     </div>
    </div>
    <p v-if="!S.skills.length" class="muted">还没有 Skill/MCP，点上方「导入」添加（先预览，不会直接执行）。</p>
   </div>
   <!-- browser -->
   <div v-else-if="S.view==='browser'">
    <div class="card" style="margin-bottom:14px"><h3>{{t('极简浏览器')}}</h3>
     <p class="muted small">有头窗口 + 编号元素 + 源码定位 + 坐标鼠标，不推流；截图/网格截图只在你点按钮时抓一张，网格每 100px 标坐标供模型报点。登录/验证码在有头窗口处理。</p>
     <div class="row"><input class="inp num" style="flex:1" v-model="S.browserUrl" placeholder="example.com 或 https://…（无协议自动补 https://）" @keyup.enter="navigate">
      <button class="btn primary" @click="navigate">{{t('打开')}}</button>
      <button class="btn" @click="screenshot(false)">{{t('看一眼（截图）')}}</button>
      <button class="btn" @click="screenshot(true)">{{t('网格截图（坐标）')}}</button></div>
     <p v-if="S.browserErr" class="small" style="margin-top:8px;color:var(--danger,#c0392b)">{{S.browserErr}}</p>
     <p class="muted small" style="margin-top:8px">独立窗口：使用独立 profile<span v-if="S.browserStatus?.profile_dir"> <span class="num">{{S.browserStatus.profile_dir}}</span></span><span v-if="S.browserStatus?.executable_path"> · <span class="num">{{S.browserStatus.executable_path}}</span></span>，不复用日常 Chrome/Edge 的登录态。局域网地址被拦时去「设置 → 极简浏览器」加 allow_private_hosts。</p>
     <p v-if="shotCoord" class="muted small num" style="margin-top:8px">{{shotCoord}}</p>
     <img v-if="shot" :src="shot" @mousemove="shotMove" style="max-width:100%;border-radius:12px;margin-top:12px;cursor:crosshair"></div>
    <div class="grid c2">
     <div class="card"><h3>{{t('编号元素')}}</h3>
      <div v-for="e in S.browserEls" :key="e.n" class="row" style="padding:7px 0;border-bottom:1px solid var(--line)">
       <span class="chip num">[{{e.n}}]</span><span class="muted small">{{e.role||e.tag}}</span>
       <span style="flex:1">{{e.text||e.label||e.href}}</span>
       <button class="btn sm" @click="clickEl(e)">{{t('点击')}}</button></div>
      <p v-if="!S.browserEls.length" class="muted">{{t('打开页面后这里出现编号元素。')}}</p></div>
     <div class="card"><h3>{{t('动作日志')}}</h3><div class="logbox">{{S.browserLog.join('\n')}}</div></div>
    </div>
   </div>
   <!-- env -->
   <div v-else-if="S.view==='env'">
    <div class="card" style="margin-bottom:14px"><h3>{{t('环境检测')}}</h3>
     <p class="muted small">{{t('检测 dsh / Node / 浏览器 / 模型端点 / 目录权限。能自动补全的一键补全；dsh 缺失会询问是否下载，拒绝则降级直连。')}}</p>
     <div class="row"><button class="btn primary" :disabled="S.envBusy" @click="loadEnv">{{t('重新检测')}}</button>
      <button class="btn" :disabled="S.envBusy" @click="dshSyncConfig">{{t('一键同步 dsh 配置')}}</button>
      <span v-if="S.env" class="chip" :class="S.env.all_ok?'ok':'warn'">{{S.env.all_ok?t('环境完整'):t('有缺失项')}}</span>
      <span v-if="S.env?.install?.running" class="chip info">dsh {{S.env.install.stage}}…</span></div>
     <p v-if="S.env?.install?.error" class="small" style="color:var(--danger,#c0392b)">{{S.env.install.error}}</p>
    </div>
    <div class="grid c2">
     <div v-for="it in (S.env?.items||[])" :key="it.id" class="card">
      <div class="row"><b style="flex:1">{{it.name}}</b>
       <span class="chip" :class="it.status==='ok'?'ok':it.status==='warn'?'warn':''">{{ENV_ST[it.status]||it.status}}</span></div>
      <p class="small">{{it.detail}}</p>
      <p v-if="it.path" class="muted small num" style="word-break:break-all">{{it.path}}<span v-if="it.version"> · {{it.version}}</span></p>
      <p v-if="it.hint" class="muted small">{{it.hint}}</p>
      <div v-if="it.id==='dsh'" style="margin-top:8px">
       <p class="muted small">{{t('已有 dsh？手动填路径（优先于自动检测，保存后持久化）：')}}</p>
       <div class="row"><input id="dsh-path-input" class="inp num" style="flex:1" v-model="S.dshPathInput"
        :placeholder="t('如 C:\\Users\\你\\AppData\\Roaming\\npm\\dsh.cmd 或所在目录')">
       <button class="btn sm primary" :disabled="S.envBusy" @click="dshSavePath">{{t('验证并保存')}}</button></div>
       <p v-if="S.dsh?.searched&&it.status==='missing'" class="muted small">{{S.dsh.searched}}</p></div>
      <div class="row" v-if="it.id==='dsh'&&it.status==='missing'">
       <button class="btn sm primary" @click="dshDownload">{{t('下载 dsh 固定版')}}</button>
       <button class="btn sm" @click="dshDecline">{{t('不下载，用直连模式')}}</button></div>
      <button v-else-if="it.status!=='ok'" class="btn sm primary" :disabled="S.envBusy"
       @click="envAction(it)">{{it.action_label||it.fix_label||t('一键补全')}}</button>
      <span v-else class="chip ok">无需处理</span>
     </div>
    </div>
    <p v-if="!S.env" class="muted">{{t('尚未检测，点重新检测。')}}</p>
   </div>
   <!-- system -->
   <div v-else-if="S.view==='system'" class="grid c2">
    <div class="card"><h3>{{t('系统')}}</h3>
     <p class="small">版本 <span class="num">{{S.system.version||'—'}}</span><br>{{S.system.os||''}}<br>
     模型租约：<span class="num">{{lease}}</span></p>
     <div class="row"><button class="btn" @click="enroll2fa">{{S.twofa?.enrolled?'2FA 已启用':'注册 TOTP 2FA'}}</button>
      <button class="btn" @click="revokeRemote">{{t('踢远程会话')}}</button></div>
     <p class="muted small">{{t('远程默认关闭；开 CF Tunnel 前必须先注册 TOTP。')}}</p></div>
    <div class="card"><h3>DeepSeek Harness</h3>
     <p class="small">{{t('状态')}}：<b>{{DSH_ST[S.dsh?.state]||S.dsh?.state||'—'}}</b>
      <span v-if="S.dsh?.pid" class="num"> · PID {{S.dsh.pid}}</span>
      <span v-if="S.dsh?.version" class="num"> · {{S.dsh.version}}</span><br>
      <span v-if="S.dsh?.path" class="num muted" style="word-break:break-all">{{S.dsh.path}}</span><br>
      {{t('自动拉起')}}：{{dshAutoStartOn?t('开'):t('关')}}
      <span v-if="S.dsh?.restarts"> · {{t('已重启')}} {{S.dsh.restarts}}/{{S.dsh.max_restarts}}</span></p>
     <p v-if="S.dsh?.mode==='direct'" class="small">{{S.dsh.mode_label}}</p>
     <p v-if="S.dsh?.last_error" class="muted small">{{S.dsh.last_error}}</p>
     <p v-if="S.dsh?.log_path" class="muted small num">{{t('日志')}}：{{S.dsh.log_path}}</p>
     <div class="row">
      <label class="row small"><span class="switch"><input type="checkbox"
       :checked="dshAutoStartOn" @change="dshAutoStart($event.target.checked)"><i></i></span>{{t('自动拉起')}}（{{dshAutoStartOn?'开':'关'}}）</label>
      <button class="btn sm" @click="S.view='env'">{{t('环境检测')}}</button></div></div>
    <div class="card"><h3>{{t('备份')}}</h3>
     <p class="small">上次快照：<b>{{S.lastBackup?fmtTime(S.lastBackup.created_at):'无'}}</b>
      <span v-if="S.lastBackup" class="muted">（{{({daily:'每日',weekly:'每周',manual:'手动','pre-change':'修改前','pre-restore':'恢复前'})[S.lastBackup.kind]||S.lastBackup.kind}} · {{S.lastBackup.files?.length??'—'}} 个文件 · {{fmtSize(S.lastBackup.total_size)}}）</span></p>
     <button class="btn primary" @click="backupNow('manual')">{{t('立即快照')}}</button>
     <div v-for="b in S.backups" :key="b.id||b" class="row" style="padding:8px 0;border-bottom:1px solid var(--line)">
      <div style="flex:1;min-width:180px">
       <span class="chip">{{({daily:'每日',weekly:'每周',manual:'手动','pre-change':'修改前','pre-restore':'恢复前'})[b.kind]||b.kind||'快照'}}</span>
       <span class="small"> {{fmtTime(b.created_at)}}</span>
       <div class="muted small num" style="word-break:break-all">{{b.id||b}} · {{b.files?.length??'—'}} 个文件 · {{fmtSize(b.total_size)}}</div></div>
      <button class="btn sm" @click="restore(b)">{{t('恢复')}}</button></div>
     <p v-if="!S.backups.length" class="muted small">暂无快照。每日+每周+修改前会自动快照，也可立即手动快照。</p></div>
    <div class="card"><h3>{{t('定时任务')}}</h3>
     <div class="row"><input class="inp num" style="width:150px" v-model="cronForm.expr">
      <input class="inp" style="flex:1" v-model="cronForm.objective" placeholder="目标">
      <button class="btn primary" @click="addCron">{{t('添加')}}</button></div>
     <div v-for="c in S.cron" :key="c.id" class="row" style="padding:8px 0;border-bottom:1px solid var(--line)">
      <span class="num small">{{c.expr}}</span><span style="flex:1" class="small">{{c.objective}}</span>
      <button class="btn sm" @click="cronToggle(c)">{{c.enabled?'停用':'启用'}}</button>
      <button class="btn sm" @click="cronDel(c)">删</button></div></div>
   </div>
  </div>
  <footer class="statusbar">
   <span><span class="dot"></span>{{t(S.demo?'演示模式':'已连接后端')}}</span>
   <span>{{t('模型租约：')}}<b class="num">{{lease}}</b></span>
   <span>{{t('队列：')}}<b class="num">{{queueN}}</b> {{t('个排队/等审批')}}</span>
   <span>当前节点：{{curNode}}</span>
   <span>{{t('待审批：')}}<b class="num">{{S.approvals.length}}</b></span>
   <span>{{t('模型：')}}<span class="num">{{S.settings.model_name||'未配置'}}</span></span>
  </footer>
 </div>
</div>
<div v-if="modal?.kind==='dsh-wizard'" class="modal-bg">
 <div class="modal"><h3 style="margin-top:0">{{t('未找到 DeepSeek Harness')}}</h3>
  <p class="small">{{t('子 agent / dispatch 需要 dsh。是否下载固定版 0.3.0-rc.5 并安装到 data/tools/dsh？下载会校验 sha512 哈希。')}}</p>
  <p class="muted small">{{t('不下载也可以：进入降级直连模式，llm 节点直连模型，子 agent 不可用。之后可在环境检测页再装。')}}</p>
  <div class="row"><button class="btn primary" @click="dshDownload">{{t('下载并安装')}}</button>
   <button class="btn" @click="dshDecline">{{t('不下载，用直连模式')}}</button></div></div>
</div>
<div v-if="modal?.kind==='templates'" class="modal-bg" @click.self="modal=null">
 <div class="modal"><h3 style="margin-top:0">{{t('模板库')}}</h3>
  <div v-for="tpl in S.templates" :key="tpl.id" class="row" style="padding:10px 0;border-bottom:1px solid var(--line)">
   <div style="flex:1"><b>{{tpl.name||tpl.title||tpl.id}}</b><div class="muted small">{{tpl.description}}</div></div>
   <button class="btn sm primary" @click="runTemplate(tpl)">{{t('载入画布')}}</button></div>
  <p v-if="!S.templates.length" class="muted">{{t('暂无模板（演示模式不拉取）。')}}</p>
  <button class="btn" style="margin-top:12px" @click="modal=null">{{t('关闭')}}</button></div>
</div>
<div v-if="capImport.open" class="modal-bg" @click.self="capImport.open=false">
 <div class="modal"><h3 style="margin-top:0">导入 {{capImport.kind==='mcp'?'MCP':'Skill'}}</h3>
  <div class="row" style="margin-bottom:12px">
   <button class="btn sm" :class="{primary:capImport.kind==='skill'}" @click="capImport.kind='skill';capImport.preview=null">Skill（SKILL.md / zip）</button>
   <button class="btn sm" :class="{primary:capImport.kind==='mcp'}" @click="capImport.kind='mcp';capImport.preview=null">MCP（JSON/命令 / zip）</button></div>
  <div class="field"><label>文件（默认 .zip 包，内含 SKILL.md 或 mcp.json 即可；也兼容 .md / .json / .txt）</label>
   <input class="inp" type="file" accept=".zip,application/zip,.md,.json,.txt,text/markdown,application/json,text/plain" @change="capFile">
   <p v-if="capImport.fileName" class="muted small">已选 {{capImport.fileName}}</p></div>
  <div class="field"><label>名称（可选，文件里有则自动识别）</label>
   <input class="inp" v-model="capImport.name" @input="capImport.preview=null" placeholder="可选；MCP 以包内名称为准"></div>
  <div class="field"><label>{{capImport.kind==='mcp'?'粘贴 MCP JSON（{name,command,args} 或 mcpServers 格式）或命令行':'粘贴 SKILL.md（frontmatter + 正文）或 JSON'}}</label>
   <textarea class="inp num" rows="8" v-model="capImport.content" @input="capImport.preview=null;capImport.zipBase64=''"
    :placeholder="capPlaceholder"></textarea></div>
  <p v-if="capImport.err" class="small" style="color:var(--err)">{{capImport.err}}</p>
  <div v-if="capImport.preview" class="card" style="margin-bottom:12px;background:var(--surface2)">
   <div class="row"><b style="flex:1">预览：{{capImport.preview.name}}</b>
    <span class="chip warn">待审批</span><span class="chip">风险 {{capImport.preview.risk||'—'}}</span></div>
   <p class="small num" style="word-break:break-all">id {{capImport.preview.id}}<span v-if="capImport.preview.version"> · v{{capImport.preview.version}}</span><br>{{capImport.preview.hash}}</p>
   <p v-if="capImport.preview.description" class="small">{{capImport.preview.description}}</p>
   <p class="small">权限：{{capImport.preview.perm||'—'}}</p>
   <p v-if="capImport.preview.command" class="small num" style="word-break:break-all">命令：{{capImport.preview.command}} {{(capImport.preview.args||[]).join(' ')}}</p>
   <p v-if="capImport.preview.env_allowlist?.length" class="small">env 白名单（只传变量名，值不保存）：{{capImport.preview.env_allowlist.join('、')}}</p>
   <p v-if="capImport.preview.files?.length" class="small num" style="word-break:break-all">包内文件（{{capImport.preview.files.length}}）：{{capImport.preview.files.join('、')}}<br>清单入口：{{capImport.preview.entry}}<br>包哈希：{{capImport.preview.package_hash}}</p>
   <p v-for="w in (capImport.preview.warnings||[])" :key="w" class="small" style="color:var(--warn)">⚠ {{w}}</p>
   <div v-if="capImport.preview.content_preview" class="logbox">{{capImport.preview.content_preview}}</div>
   <p class="muted small">预览未注册、未执行。确认导入后进待审批，批准锁定哈希后手动打开开关才启用并同步到 dsh。</p></div>
  <div class="row"><button class="btn" :disabled="capImport.busy" @click="capPreview">预览解析</button>
   <button class="btn primary" :disabled="capImport.busy||!capImport.preview" @click="capDoImport">确认导入（待审批）</button>
   <button class="btn" @click="capImport.open=false">取消</button></div></div>
</div>
<div class="toast" :class="{show:toastMsg}">{{toastMsg}}</div>
</template>
<style scoped>
.chatpage{height:100%;min-height:0}
.savebar{position:sticky;bottom:12px;display:flex;gap:10px;align-items:center;flex-wrap:wrap;
 background:var(--glass);backdrop-filter:blur(14px);border:1px solid var(--line);
 border-radius:14px;padding:10px 12px;margin-top:14px;box-shadow:var(--shadow);z-index:5}
.big{font-size:26px;font-weight:750;letter-spacing:-.02em;margin-top:4px}
</style>
