/* Global app store: the shell-level state every page shares.
 *
 * Ownership split (no duplicate state):
 *  - this store: session/view, canvas document (nodes/edges/
 *    params/subgraph stack), server data lists (tasks,
 *    approvals, memory, knowledge, skills, system…), toast,
 *    modal, backend health, theme/font/dock-scale preferences,
 *    capability-panel open flag, canvas epoch/conflict.
 *  - canvasStore.js: per-mount canvas UI state (dock geometry,
 *    picker, recipes/custom domain APIs), created fresh each
 *    time the canvas page mounts, exactly as before.
 *  - panelManager.js (inside canvasStore): dock secondary
 *    panels' mutual exclusion / anchors / animation timers.
 * Pages inject this store (useAppStore) instead of receiving
 * dozens of props; page-local form/filter state stays in the
 * page component. App.vue creates the store, provides it, and
 * attaches the shell actions (loadLive / refreshView /
 * refreshStatus) that only the shell can own (polling, SSE,
 * canvas draft sync); pages call them through the store.
 * Shared cross-page actions live here as factories:
 * createApprovals (canvas approval card + approvals page) and
 * createEnvActions (dsh wizard modal + env/settings/system). */
import {computed,inject,reactive,ref} from 'vue'
import {DEMO} from './lib.js'
import {api} from './api.js'
import {SESSION_KEYS,STORAGE_KEYS,sessionSet,storageGet} from './storage.js'
import {normalizeLog,pushLog as pushLogTo} from './logFormat.js'
import {t} from './i18n.js'

export const AppStoreKey=Symbol('appStore')
export function useAppStore(){
 const store=inject(AppStoreKey)
 if(!store)throw new Error('app store not provided (outside App shell?)')
 return store}

export const DSH_ST={running:'运行中',starting:'启动中',restarting:'重启中',not_found:'未找到',
 failed:'失败',disabled:'已关闭自动拉起',stopped:'已停止',direct:'降级直连模式'}
export const ENV_ST={ok:'正常',warn:'警告',missing:'缺失',error:'异常'}

export function createAppStore(){
 const params=new URLSearchParams(location.search)
 const theme=ref(params.get('theme')||storageGet(STORAGE_KEYS.theme)||
  (matchMedia('(prefers-color-scheme: dark)').matches?'dark':'light'))
 /* Interface prefs persist server-side in config.toml
    [interface] (A1); localStorage values are only a
    pre-migration seed read at startup. persistInterface is
    wired by App (api PUT); applyInterface applies server
    values without re-persisting. */
 let persistInterface=null
 function setTheme(t,persist=true){theme.value=t;document.documentElement.dataset.theme=t;
  if(persist&&persistInterface)persistInterface('interface.theme',t)}
 setTheme(theme.value)
 const font=ref(params.get('font')||storageGet(STORAGE_KEYS.font)||'default')
 const fontSize=ref(+(params.get('fs')||storageGet(STORAGE_KEYS.fontSize)||14))
 function setFont(f,persist=true){font.value=f;document.documentElement.dataset.font=f;
  if(persist&&persistInterface)persistInterface('interface.font',f)}
 function setFontSize(n,persist=true){fontSize.value=n;document.documentElement.style.setProperty('--fs',n+'px');
  if(persist&&persistInterface)persistInterface('interface.font_size',n)}
 setFont(font.value);setFontSize(fontSize.value)
 const S=reactive({demo:false,view:params.get('view')||'canvas',authed:false,setup:false,
 nodes:structuredClone(DEMO.nodes),edges:structuredClone(DEMO.edges),
 missing:structuredClone(DEMO.missing),models:structuredClone(DEMO.models),
 tasks:structuredClone(DEMO.tasks),approvals:structuredClone(DEMO.approvals),
 memory:structuredClone(DEMO.memory),skills:structuredClone(DEMO.skills),
 settings:structuredClone(DEMO.settings),permissions:{mode:'approval',whitelist:[]},metrics:structuredClone(DEMO.metrics),
 system:structuredClone(DEMO.system),logs:DEMO.logs.map(x=>normalizeLog(x)),selected:'n4',
 browserEls:structuredClone(DEMO.browserEls),browserLog:[t('打开文档页（演示）'),t('快照完成：8 个可交互元素已编号')],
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
const dockScale=ref(Math.min(2,Math.max(.7,parseFloat(storageGet(STORAGE_KEYS.dockScale))||1.3)))
function setDockScale(v,persist=true){dockScale.value=v;
 dispatchEvent(new CustomEvent('pa-dock-scale',{detail:v}));
 if(persist&&persistInterface)persistInterface('interface.dock_scale',v)}
function setSidePanelOpen(v){sidePanelOpen.value=v}
 const toastMsg=ref('');let toastT
function toast(m){toastMsg.value=m;clearTimeout(toastT);toastT=setTimeout(()=>toastMsg.value='',3400)}
function dismissToast(){clearTimeout(toastT);toastMsg.value=''}
const modal=ref(null)
 const backendDown=ref(false)
 const canvasEpoch=ref(0) /* bumped on every external canvas load */
 const canvasConflict=ref(null) /* {server:{nodes,edges,params,name,rev}} */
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
 /* Keep the capability-panel model list in sync with settings: the
   workflow page reads S.models, so a settings save must refresh it
   immediately (previously it kept the stale base_url until restart). */
function syncModels(available){
 S.models=[{name:S.settings.model_name||'未配置',where:S.settings.base_url||'',
  available:available!==undefined?available:!!S.settings.model_name,
  refs:S.nodes.filter(n=>n.type==='llm').length}]}
 function applyModelDTO(d,available){const m=d?.model||d;if(m&&(m.base_url!==undefined||m.model_name!==undefined)){
 S.settings={...S.settings,...m};syncModels(available)}}
 function applyKnowledge(d){if(!d)return
 if(Array.isArray(d.docs))S.kbDocs=d.docs
 if(Array.isArray(d.wiki))S.kbWiki=d.wiki
 if(Array.isArray(d.candidates))S.kbCandidates=d.candidates}
 function applyInterface(values){
  if(!values)return
  if(values['interface.theme'])setTheme(values['interface.theme'],false)
  if(values['interface.font'])setFont(values['interface.font'],false)
  if(values['interface.font_size'])setFontSize(+values['interface.font_size'],false)
  if(values['interface.dock_scale'])setDockScale(+values['interface.dock_scale'],false)}
 const store={params,theme,setTheme,font,setFont,fontSize,setFontSize,S,
  applyInterface,setPersistInterface:fn=>{persistInterface=fn},
  sidePanelOpen,dockScale,setDockScale,setSidePanelOpen,
  toastMsg,toast,dismissToast,modal,backendDown,canvasEpoch,canvasConflict,
  lease,queueN,dshAutoStartOn,curNode,
  syncModels,applyModelDTO,applyKnowledge,
  pushLog:raw=>pushLogTo(S,raw),
  /* page-registered hooks (TasksPage stream reload) */
  hooks:{},
  /* shell actions, attached by App.vue during setup */
  loadLive:null,refreshView:null,refreshStatus:null,
  approvals:null,envActions:null,backupActions:null}
 return store}

/* Approval decisions: shared by the canvas-bottom approval
   card and the approvals page, so busy/reason state and the
   fail-closed rules exist exactly once. */
export function createApprovals(store){
 const {S,toast}=store
 const refreshStatus=(...a)=>store.refreshStatus(...a) /* attached by App */
 const rejectReasons=reactive({})
const decideBusy=reactive({})
async function decide(a,ok,always=false){
 if(decideBusy[a.id])return
 if(a.expired)return toast(t('该审批已过期（fail-closed，不可批准）'))
 const reason=(rejectReasons[a.id]||'').trim()
 if(!ok&&!reason)return toast(t('拒绝必须填写原因（记入历史并反馈给 agent）'))
 decideBusy[a.id]=true
 try{
  if(S.demo){S.approvals=S.approvals.filter(x=>x.id!==a.id)
   S.approvalHistory.unshift({...a,status:ok?'approved':'rejected',reason,decided_by:t('你（演示）'),decided_at:new Date().toISOString()})
   return toast(t(ok?'已批准（演示）':'已拒绝（演示）'))}
  let r=await api(`/api/approvals/${encodeURIComponent(a.id)}/${ok?'approve':'reject'}`,
   {method:'POST',body:JSON.stringify({reason,always_allow:always,action:a.action||'',path:a.path||a.files?.[0]||''})})
  /* Fall back to the legacy endpoint only when the primary route is
     clearly unimplemented — never after a 5xx/network failure, where
     the decision may already have taken effect server-side. */
  if(!r.ok&&[404,405,501].includes(r.status)&&r.error?.code!=='reason_required')
   r=await api('/api/approve',{method:'POST',body:JSON.stringify({approval_id:a.id,ok,reason})})
  toast(r.ok?t(ok?'已批准':'已拒绝，原因已记录'):(r.error?.message||t('操作失败（HTTP {0}）',r.status)))
  if(r.ok){delete rejectReasons[a.id]
   /* Optimistic removal: the decided card must not linger (or be
      resurrected by an in-flight poll) as clickable. */
   S.approvals=S.approvals.filter(x=>x.id!==a.id)}
  refreshStatus(true)
 }catch(e){toast(t('操作失败：网络错误（{0}），结果未知，请刷新审批中心确认',e.message))}
 finally{decideBusy[a.id]=false}}
 return{rejectReasons,decideBusy,decide}}

/* Environment / dsh supervision actions: shared by the dsh
   wizard modal (shell), env page, settings and system pages. */
export function createEnvActions(store){
 const {S,toast,modal,applyModelDTO}=store
function envAction(it){const a=it.action||(it.fixable?'fix':'')
 if(a==='fix')return envFix(it)
 if(a==='download')return dshDownload()
 if(a==='settings'){S.view='settings';return toast(t('在设置页填模型 API，保存立即生效'))}
 if(a==='link'&&it.action_target){window.open(it.action_target,'_blank','noopener');return}
 if(it.id==='model'){S.view='settings';return}
 toast(it.hint||t('该项需手动处理'))}
async function dshSyncConfig(){const r=await api('/api/dsh/config-import');if(!r.ok){toast(r.data?.message||t('读取 dsh 配置失败'));return}
 const d=r.data.dsh;if(!d?.found){toast(t('未找到 dsh profile 配置'));return}
 const conf=r.data.conflicts||[]
 const msg=t('dsh 配置：{0} / {1}\n来源：{2}',d.base_url||'',d.model||'',d.source_path||'')+(conf.length?t('\n与 Lever 冲突：{0}。确定=以 dsh 为准同步，取消=保留 Lever。',conf.join(', ')):t('\n与 Lever 一致或无冲突，确定同步？'))
 if(!confirm(msg)){await api('/api/dsh/config-import',{method:'POST',body:JSON.stringify({source:'lever'})});toast(t('保留 Lever 配置'));return}
 const r2=await api('/api/dsh/config-import',{method:'POST',body:JSON.stringify({source:'dsh'})})
 toast(r2.ok?t('已同步 dsh 配置到 Lever'):t('同步失败：{0}',r2.data?.message||''))
 if(r2.ok){const sm=await api('/api/settings/model');if(sm.ok)applyModelDTO(sm.data)}
 loadEnv()}
async function loadEnv(){if(S.demo)return toast(t('演示环境数据（与演示 dsh/模型状态一致）'))
 const r=await api('/api/env');if(r.ok){S.env=r.data;S.dsh=r.data.dsh;if(document.activeElement?.id!=='dsh-path-input')S.dshPathInput=r.data.dsh?.manual_path||''}}
async function envFix(it){if(S.demo)return toast(t('演示模式不真修'))
 S.envBusy=true
 const r=await api('/api/env/fix',{method:'POST',timeoutMs:0,body:JSON.stringify({id:it.id})})
 toast(r.ok?(r.data?.message||t('已补全')):(r.error?.message||t('补全失败')))
 S.envBusy=false;loadEnv()}
async function dshDownload(){sessionSet(SESSION_KEYS.dshPrompted,'1');modal.value=null
 if(S.demo)return toast(t('演示模式不真下载'))
 const r=await api('/api/dsh/install',{method:'POST',body:JSON.stringify({confirm:true})})
 toast(t(r.ok?'开始下载 dsh 固定版，校验哈希后装到 data/tools/dsh':'启动下载失败'))
 S.view='env';pollInstall()}
async function dshDecline(){sessionSet(SESSION_KEYS.dshPrompted,'1');modal.value=null
 if(S.demo)return toast(t('演示：降级直连模式'))
 const r=await api('/api/dsh/decline',{method:'POST',body:'{}'})
 toast(t(r.ok?'已进入降级直连模式（子 agent 不可用）':'操作失败'));loadEnv()}
async function pollInstall(){for(let i=0;i<120;i++){await new Promise(r=>setTimeout(r,3000))
  await loadEnv();const ins=S.env?.install
  if(ins&&!ins.running){toast(ins.done?t('dsh 已安装并自动拉起'):t('dsh 下载失败：{0}',ins.error||''));return}}}
async function dshAutoStart(on){if(S.demo){if(S.dsh)S.dsh.auto_start=on;return toast(t('演示开关'))}
 const r=await api('/api/dsh/auto-start',{method:'POST',body:JSON.stringify({enabled:on})})
 toast(r.ok?t(on?'已开启自动拉起':'已关闭自动拉起，dsh 已停止'):t('设置失败'));loadEnv()}
async function dshSavePath(){if(S.demo)return toast(t('演示模式不真保存'))
 S.envBusy=true
 const r=await api('/api/dsh/path',{method:'POST',body:JSON.stringify({path:S.dshPathInput.trim()})})
 S.envBusy=false
 if(r.ok){toast(S.dshPathInput.trim()?t('dsh 路径已验证并保存：{0} · {1}',r.data.path,r.data.version||''):t('已清除手动路径，恢复自动检测'));sessionSet(SESSION_KEYS.dshPrompted,'1')}
 else toast(r.error?.message||t('路径验证失败'))
 loadEnv()}
 return{envAction,dshSyncConfig,loadEnv,envFix,dshDownload,
  dshDecline,pollInstall,dshAutoStart,dshSavePath}}

/* Backup snapshots: shared by the system page (manual/restore)
   and the skills page (pre-change extensions snapshot). */
export function createBackupActions(store){
 const {S,toast}=store
 const loadLive=(...a)=>store.loadLive(...a) /* attached by App */
 async function backupNow(kind){if(S.demo){const b={id:'demo-'+Date.now(),kind:kind==='extensions-snapshot'?'pre-change':kind,
  created_at:new Date().toISOString(),files:[{path:'state.db'}],total_size:1048576}
 S.backups.unshift(b);S.lastBackup=b;return toast(t('快照已建（演示）：{0}',b.id))}
 const r=await api('/api/backup',{method:'POST',timeoutMs:0,body:JSON.stringify({kind})})
 toast(r.ok?t('快照已建：{0}',r.data?.backup?.id||''):t('备份失败'));loadLive()}
async function restore(b){if(!confirm(t('恢复到此快照？恢复前会自动快照当前状态，恢复后需重启。')))return
 if(S.demo)return toast(t('演示恢复'))
 const r=await api('/api/backup/'+encodeURIComponent(b.id||b)+'/restore',
  {method:'POST',timeoutMs:0,body:JSON.stringify({confirm:true})})
 toast(t(r.ok?'已恢复，请重启服务':'恢复失败'));loadLive()}
 return{backupNow,restore}}
