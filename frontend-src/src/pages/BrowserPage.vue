<!-- Mini browser page (Browser 2.0 Phase 7): sessions + control
     handoff, pending approvals, downloads, DOM numbered elements
     and the a11y tree view, screenshot. De-carded: hierarchy from
     whitespace, hairlines and type size; accent is light blue. -->
<script setup>
import {computed,onMounted,onUnmounted,ref} from 'vue'
import {api,apiRaw} from '../api.js'
import {t} from '../i18n.js'
import {useAppStore} from '../store.js'
const {S,toast}=useAppStore()
const shot=ref('')
const shotCoord=ref('')
const busy=ref('')
const probe=ref(null),probing=ref(false)
/* Mirror of backend NormalizeNavigationURL: bare domains get
   https:// (localhost/private get http://), empty/garbage gets an
   actionable hint instead of a bare browser_bad_url. */
function normalizeBrowserUrl(raw){
 let v=(raw||'').trim().replace(/^["'<>`]+|["'<>`]+$/g,'').trim()
 if(!v)return{err:t('URL 为空：请输入域名或完整地址，例如 example.com 或 https://example.com（无协议会自动补 https://）')}
 if(v==='about:blank')return{url:v}
 if(/\s/.test(v))return{err:t('URL 含空格，不是有效地址：请输入域名或完整地址，例如 example.com')}
 if(v.startsWith('//'))v='https:'+v
 else{const m=v.match(/^([a-zA-Z][a-zA-Z0-9+.-]*):(.*)$/)
  if(m){const scheme=m[1].toLowerCase(),rest=m[2]
   if(scheme!=='http'&&scheme!=='https'){
    if(scheme.includes('.')||/^\d{1,5}([/?#]|$)/.test(rest))
     v=(/^(localhost|127\.|10\.|192\.168\.|172\.(1[6-9]|2\d|3[01])\.)/.test(scheme)?'http':'https')+'://'+v
    else return{err:t('不允许 {0}: 协议（仅 http/https）：直接输入域名即可，例如 example.com',scheme)}}}
  else{const host=v.split(/[/?#]/)[0].split(':')[0].toLowerCase()
   v=((host==='localhost'||host.endsWith('.local')||/^(127\.|10\.|192\.168\.|172\.(1[6-9]|2\d|3[01])\.)/.test(host))?'http':'https')+'://'+v}}
 let u;try{u=new URL(v)}catch(e){return{err:t('无法解析 URL：请输入域名或完整地址，例如 example.com 或 https://example.com')}}
 if(!u.hostname||(u.hostname!=='localhost'&&!u.hostname.includes('.')&&!/^\d+\.\d+\.\d+\.\d+$/.test(u.hostname)))
  return{err:t('缺少完整域名：请输入例如 example.com（本机服务可用 localhost:端口）')}
 return{url:u.toString()}}

/* ---- status-derived views ---- */
const st=computed(()=>S.browserStatus||{})
const sessions=computed(()=>st.value.sessions||[])
const pendingApprovals=computed(()=>(st.value.approvals||[]).filter(a=>a.state==='pending'))
const decidedApprovals=computed(()=>(st.value.approvals||[]).filter(a=>a.state!=='pending').slice(-5).reverse())
const downloads=computed(()=>[...(st.value.downloads||[])].sort((a,b)=>String(b.started_at).localeCompare(String(a.started_at))))
const backendLog=computed(()=>[...(st.value.log||[])].slice(-30).reverse())
/* ---- on-demand kernel install (only this page prompts) ---- */
const kernelAv=computed(()=>st.value.kernel_availability||null)
const kernelInstall=computed(()=>kernelAv.value?.install||{state:'idle'})
const showKernelCard=computed(()=>st.value.enabled!==false&&kernelAv.value&&
 (kernelAv.value.needs_install||kernelInstall.value.state==='running'||kernelInstall.value.state==='failed'))
async function probeKernel(){if(S.demo||probing.value)return
 probing.value=true;probe.value=null
 try{const r=await api('/api/browser/probe',{method:'POST',timeoutMs:60000,body:'{}'})
  probe.value=r.ok?r.data:{ok:false,error:r.error?.message||t('试启动失败（HTTP {0}）',r.status)}
 }catch(e){probe.value={ok:false,error:t('试启动失败：后端连接已断开')}}
 finally{probing.value=false}}
async function installKernel(){if(S.demo)return
 busy.value='kernel-install'
 const r=await api('/api/browser/kernel/install',{method:'POST',body:'{}'})
 busy.value=''
 if(!r.ok)toast(r.error?.message||t('启动安装失败'))
 await refreshStatus()}
function lastLogFor(sess){
 const log=st.value.log||[]
 for(let i=log.length-1;i>=0;i--)if(log[i].session_id===sess.session_id)return log[i]
 return null}
const STATE_LABEL={initializing:'初始化',ready:'就绪',navigating:'导航中',waiting_user:'等待你处理',recovering:'恢复中',closing:'关闭中',closed:'已关闭',failed:'已失效'}
const CONTROL_LABEL={agent_controlled:'agent 控制',handoff_pending:'等待你确认接管',user_controlled:'你控制中',paused:'已暂停 agent'}
const DL_LABEL={in_progress:'下载中',completed:'已完成',canceled:'已取消',quarantined:'已隔离'}
const APPROVAL_LABEL={pending:'待批准',approved:'已批准（等 agent 重试）',rejected:'已拒绝',consumed:'已执行',expired:'已过期',invalidated:'已失效'}
function stateChip(s){return s==='ready'?'ok':(s==='failed'||s==='closed')?'err':(s==='waiting_user'?'warn':'info')}
function controlChip(c){return c==='handoff_pending'?'warn':c==='user_controlled'?'info':c==='paused'?'err':'ok'}
function fmtTime(v){if(!v)return'—';const d=new Date(v);if(isNaN(d))return String(v)
 const p=n=>String(n).padStart(2,'0')
 return d.getFullYear()+'-'+p(d.getMonth()+1)+'-'+p(d.getDate())+' '+p(d.getHours())+':'+p(d.getMinutes())+':'+p(d.getSeconds())}
function ago(v){if(!v)return'';const s=Math.max(0,(Date.now()-new Date(v))/1000)
 if(s<60)return t('{0} 秒前',Math.floor(s));if(s<3600)return t('{0} 分钟前',Math.floor(s/60))
 if(s<86400)return t('{0} 小时前',Math.floor(s/3600));return t('{0} 天前',Math.floor(s/86400))}
function expiresIn(v){const s=(new Date(v)-Date.now())/1000
 if(s<=0)return t('已过期');if(s<60)return t('{0} 秒后过期',Math.ceil(s));return t('{0} 分钟后过期',Math.ceil(s/60))}
function fmtBytes(n){n=+n||0;if(n<1024)return n+' B';if(n<1048576)return (n/1024).toFixed(1)+' KiB'
 if(n<1073741824)return (n/1048576).toFixed(2)+' MiB';return (n/1073741824).toFixed(2)+' GiB'}
function ownerText(x){const parts=[x.owner_kind,x.owner_agent_id,x.owner_task_id].filter(Boolean)
 return parts.length?parts.join(' / '):'—'}

/* ---- actions (existing endpoints only) ---- */
async function refreshStatus(){const r=await api('/api/browser/status');if(r.ok)S.browserStatus=r.data}
async function navigate(){const n=normalizeBrowserUrl(S.browserUrl)
 if(n.err){S.browserErr=n.err;toast(n.err);return}
 S.browserErr='';S.browserUrl=n.url
 if(S.demo){S.browserLog.push(t('打开 {0}（演示）',n.url));return}
 busy.value='navigate'
 const r=await api('/api/browser/navigate',{method:'POST',timeoutMs:0,body:JSON.stringify({url:n.url})})
 busy.value=''
 const els=r.data?.snapshot?.elements
 if(els){S.browserEls=els;S.browserSnapshotId=r.data?.snapshot?.snapshot_id||r.data?.snapshot?.id||'';tab.value='dom'}
 if(!r.ok){S.browserErr=r.error?.message||t('导航失败');toast(S.browserErr)}
 S.browserLog.push(r.ok?t('打开 {0}',n.url):(r.error?.message||t('导航失败')))
 await refreshStatus()}
async function clickEl(e){S.browserLog.push(t('点击 [{0}] {1}',e.n,e.text||e.label||''))
 if(S.demo)return
 const r=await api('/api/browser/action',{method:'POST',
  body:JSON.stringify({tool:'browser_click',args:{snapshot_id:S.browserSnapshotId||'',ref:e.n},approved:false})})
 if(r.data?.snapshot?.elements){S.browserEls=r.data.snapshot.elements;S.browserSnapshotId=r.data.snapshot.snapshot_id||r.data.snapshot.id||S.browserSnapshotId}
 if(!r.ok)S.browserLog.push(r.error?.message||t('动作失败（可能需审批，见上方待批准）'))
 await refreshStatus()}
async function decideApproval(a,approve){if(S.demo)return
 busy.value='approval:'+a.approval_id
 const r=await api('/api/browser/approvals/'+a.approval_id+'/'+(approve?'approve':'reject'),{method:'POST',body:'{}'})
 busy.value=''
 S.browserLog.push(r.ok?t(approve?'已批准 {0}（服务端已自动执行，agent 无需重试）':'已拒绝 {0}',a.tool):(r.error?.message||t('审批失败')))
 if(!r.ok)toast(r.error?.message||t('审批失败'))
 await refreshStatus()}
async function handoff(sess,action){if(S.demo)return
 busy.value='handoff:'+sess.session_id
 const r=await api('/api/browser/handoff',{method:'POST',body:JSON.stringify({session_id:sess.session_id,action})})
 busy.value=''
 S.browserLog.push(r.ok?t('控制权 {0} -> {1}',sess.session_id,r.data?.session?.control||action):(r.error?.message||t('控制权操作失败')))
 if(!r.ok)toast(r.error?.message||t('控制权操作失败'))
 await refreshStatus()}
async function stopBrowser(){if(S.demo)return
 const r=await api('/api/browser/stop',{method:'POST',body:'{}'})
 S.browserLog.push(r.ok?t('已停止浏览器（全部 session 关闭，登录态保留在独立 profile）'):(r.error?.message||t('停止失败')))
 await refreshStatus()}
async function refreshSnapshot(){if(S.demo)return
 const r=await api('/api/browser/snapshot')
 if(r.data?.snapshot?.elements){S.browserEls=r.data.snapshot.elements;S.browserSnapshotId=r.data.snapshot.snapshot_id||'';tab.value='dom'}
 else if(!r.ok){S.browserErr=r.error?.message||t('刷新快照失败');toast(S.browserErr)}
 await refreshStatus()}
async function screenshot(grid){if(S.demo)return toast(t('演示截图：真机点此抓一张，不推流'))
 const r=await apiRaw('/api/browser/screenshot'+(grid?'?grid=1':''),{notify:false,timeoutMs:0})
 if(r.ok){if(shot.value)URL.revokeObjectURL(shot.value)
  shot.value=URL.createObjectURL(await r.blob());shotCoord.value=grid?t('网格截图：每 100px 一格，坐标为视口 CSS 像素，悬停图片看坐标'):''}
 else{let msg=t('截图失败');try{const d=await r.json();msg=d?.error?.message||msg}catch(e){}
  S.browserErr=msg;toast(msg)}}
function shotMove(ev){const img=ev.currentTarget,r=img.getBoundingClientRect()
 const x=Math.round((ev.clientX-r.left)/r.width*img.naturalWidth)
 const y=Math.round((ev.clientY-r.top)/r.height*img.naturalHeight)
 shotCoord.value=t('坐标 x={0} y={1}（图片 {2}×{3}）',x,y,img.naturalWidth,img.naturalHeight)}

/* ---- a11y view (read-only endpoint; DOM snapshot stays separate) ---- */
const tab=ref('dom')
const a11ySnap=ref(null)
const a11ySession=ref('main')
const a11yQuery=ref('')
const a11yInteractive=ref(false)
const a11yErr=ref('')
const A11Y_LIMIT=80
async function fetchA11y(offset=0){
 if(S.demo){a11yErr.value=t('演示模式无 a11y 数据');return}
 busy.value='a11y';a11yErr.value=''
 const q=new URLSearchParams({session_id:a11ySession.value,offset:String(offset),limit:String(A11Y_LIMIT)})
 if(a11yQuery.value.trim())q.set('query',a11yQuery.value.trim())
 if(a11yInteractive.value)q.set('interactive_only','1')
 let r
 try{r=await api('/api/browser/a11y?'+q.toString(),{timeoutMs:0})}
 catch(e){busy.value='';a11yErr.value=t('获取 a11y 快照失败：{0}',e?.message||e);toast(a11yErr.value);return}
 busy.value=''
 if(r.ok&&r.data?.snapshot){a11ySnap.value=r.data.snapshot;tab.value='a11y'}
 else{a11yErr.value=r.error?.message||t('获取 a11y 快照失败');toast(a11yErr.value)}
 await refreshStatus()}
const a11yView=computed(()=>a11ySnap.value?.a11y||null)
const a11yOwnSession=computed(()=>{const s=sessions.value.find(x=>x.session_id===a11ySession.value)
 return !s||s.owner_kind==='frontend'||s.owner_kind==='system'})
function a11yFlags(n){const f=[]
 if(n.disabled)f.push('disabled');if(n.checked!==undefined)f.push('checked='+n.checked)
 if(n.expanded!==undefined)f.push('expanded='+n.expanded);if(n.selected)f.push('selected')
 if(n.required)f.push('required');if(n.readonly)f.push('readonly');if(n.focused)f.push('focused')
 if(n.level)f.push('level='+n.level);return f.join(' · ')}
async function clickA11y(n){if(S.demo||!n.ref)return
 const r=await api('/api/browser/action',{method:'POST',
  body:JSON.stringify({tool:'browser_click',args:{snapshot_id:a11ySnap.value?.snapshot_id||'',ref:n.ref,session_id:a11ySession.value},approved:false})})
 S.browserLog.push(r.ok?t('a11y 点击 [ref={0}] {1} {2}',n.ref,n.role,n.name||''):(r.error?.message||t('a11y 点击失败（可能需审批）')))
 if(r.ok)await fetchA11y(a11yView.value?.offset||0);else await refreshStatus()}

/* Live status while the page is open: handoff requests and
   pending approvals appear without a manual refresh. */
let poll=null
onMounted(()=>{refreshStatus()
 let tick=0
 poll=setInterval(()=>{tick++
  if(document.hidden)return
  if(kernelInstall.value.state==='running'||tick%3===0)refreshStatus()},1700)})
onUnmounted(()=>{if(poll)clearInterval(poll);if(shot.value)URL.revokeObjectURL(shot.value)})
</script>
<template>
<div class="bp">
 <!-- header / module state -->
 <div class="card bp-head">
  <div class="row">
   <h3 class="bp-title">{{t('极简浏览器')}}</h3>
   <span class="chip" :class="st.enabled===false?'err':st.running?'ok':'info'">{{t(st.enabled===false?'模块已关闭':st.running?'运行中':'未运行（打开页面时按需启动）')}}</span>
   <span v-if="st.running" class="muted small">{{t(st.headless?'无头':'有头窗口')}}{{st.kernel_name?' · '+st.kernel_name:''}}{{st.pid?' · pid '+st.pid:''}}</span>
   <span class="u-flex-1"></span>
   <button class="btn sm" :disabled="probing||st.enabled===false" @click="probeKernel">{{t(probing?'试启动中…':'试启动检测')}}</button>
   <button class="btn sm" @click="refreshStatus">{{t('刷新状态')}}</button>
   <button class="btn sm" :disabled="!st.running" @click="stopBrowser">{{t('停止浏览器')}}</button>
  </div>
  <p class="muted small bp-sub">{{t('登录/验证码在有头窗口处理，控制权交接在下方 session 行操作；待批准动作会置顶，页面每 5 秒自动刷新状态。')}}</p>
  <p v-if="st.enabled===false" class="small u-text-danger">{{t('agent 浏览器模块已关闭：browser_* 工具未注册。到「设置 → 极简浏览器 → 启用 agent 浏览器」开启后恢复。')}}</p>
  <p v-if="st.kernel_error" class="small u-text-danger">{{t('内核检测：')}}{{st.kernel_error}}</p>
  <p v-if="probe" class="small" :class="probe.ok?'':'u-text-danger'">{{probe.ok?t('试启动成功 · {0}ms{1}',probe.duration_ms,probe.user_agent?' · '+probe.user_agent:''):t('试启动失败：{0}{1}',probe.error,probe.hint?'（'+probe.hint+'）':'')}}</p>
  <p v-if="st.profile_fallback" class="small u-text-danger">{{t('临时 profile（持久 profile 被占用，登录态未带入本次运行）。')}}</p>
  <p v-if="st.note" class="muted small">{{st.note}}</p>
  <div class="row bp-nav">
   <input class="inp num bp-url" v-model="S.browserUrl" :placeholder="t('example.com 或 https://…（无协议自动补 https://）')" @keyup.enter="navigate">
   <button class="btn primary" :disabled="st.enabled===false||busy==='navigate'" @click="navigate">{{busy==='navigate'?t('打开中…'):t('打开')}}</button>
   <button class="btn" :disabled="st.enabled===false" @click="refreshSnapshot">{{t('刷新 DOM 快照')}}</button>
   <button class="btn" :disabled="st.enabled===false" @click="screenshot(false)">{{t('看一眼（截图）')}}</button>
   <button class="btn" :disabled="st.enabled===false" @click="screenshot(true)">{{t('网格截图（坐标）')}}</button>
  </div>
  <p v-if="S.browserErr" class="small u-mt-8 u-text-danger">{{S.browserErr}}</p>
  <p class="muted small u-mt-8 bp-wrap">{{t('独立 profile')}}<span v-if="st.profile_dir"> <span class="num">{{st.profile_dir}}</span></span><span v-if="st.executable_path"> · <span class="num">{{st.executable_path}}</span></span>{{t('，不复用日常 Chrome/Edge 的登录态。局域网地址被拦时去「设置 → 极简浏览器」加 allow_private_hosts。')}}</p>
  <p v-if="shotCoord" class="muted small num u-mt-8">{{shotCoord}}</p>
  <img class="u-preview-img u-mt-12" v-if="shot" :src="shot" @mousemove="shotMove">
 </div>

 <!-- no kernel: on-demand Chromium install, prompted only here -->
 <div v-if="showKernelCard" class="card bp-kernel">
  <h3>{{t('还没有可用的浏览器内核')}}</h3>
  <p class="muted small">{{t('这台机器上没检测到可启动的浏览器，agent 的浏览器工具暂时用不了。可以现在按需安装 Chromium（约 150–200 MB，装到 Playwright 缓存目录，不影响你日常的 Chrome/Edge 和登录态）；也可以自己安装 Google Chrome / Microsoft Edge 后刷新本页。装好之前 agent 调用浏览器会收到明确提示，不会反复重试。')}}</p>
  <div v-for="src in kernelAv.sources" :key="src.id" class="row u-rowline-7">
   <span class="chip" :class="src.available?'ok':'err'">{{t(src.available?'已检测到':'未检测到')}}</span>
   <span class="small">{{src.label}}</span>
   <span v-if="src.path" class="muted small num bp-wrap">{{src.path}}</span>
  </div>
  <p v-if="kernelAv.configured_kernel&&kernelAv.configured_kernel!=='auto'" class="muted small">{{t('当前设置指定内核「{0}」；若它缺失而其他浏览器可用，到「设置 → 极简浏览器」改选自动检测即可，无需安装。',kernelAv.configured_kernel)}}</p>
  <template v-if="kernelInstall.state==='running'">
   <div class="bp-progress u-mt-12"><i :style="{width:(kernelInstall.has_percent?kernelInstall.percent:0)+'%'}"></i></div>
   <p class="muted small num u-mt-8">{{t('安装中')}}{{kernelInstall.has_percent?' '+kernelInstall.percent+'%':''}} · {{kernelInstall.message||t('下载 Chromium…')}}</p>
  </template>
  <template v-else>
   <p v-if="kernelInstall.state==='failed'" class="small u-text-danger u-mt-8">{{t('上次安装失败：')}}{{kernelInstall.error||kernelInstall.message}}</p>
   <div class="row u-mt-12">
    <button class="btn primary" :disabled="busy==='kernel-install'" @click="installKernel">{{t(kernelInstall.state==='failed'?'重试安装 Chromium':'安装 Chromium')}}</button>
    <button class="btn" @click="refreshStatus">{{t('重新检测')}}</button>
   </div>
  </template>
 </div>

 <!-- pending approvals first: they block the agent -->
 <div v-if="pendingApprovals.length" class="card">
  <h3>{{t('待批准的浏览器动作')}} <span class="chip warn">{{pendingApprovals.length}}</span></h3>
  <p class="muted small">{{t('批准只对这一条绑定有效：批准后服务端自动执行这一条，agent 无需重试；参数 / 活元素 / 页面任一变化都会自动失效并重新申请。输入文本只以哈希绑定，不展示明文。')}}</p>
  <div v-for="a in pendingApprovals" :key="a.approval_id" class="bp-item">
   <div class="row">
    <span class="chip num">{{a.tool}}</span>
    <span class="bp-strong">{{a.reason}}</span>
    <span class="u-flex-1"></span>
    <span class="muted small">{{expiresIn(a.expires_at)}}</span>
    <button class="btn sm primary" :disabled="busy==='approval:'+a.approval_id" @click="decideApproval(a,true)">{{t('批准')}}</button>
    <button class="btn sm" :disabled="busy==='approval:'+a.approval_id" @click="decideApproval(a,false)">{{t('拒绝')}}</button>
   </div>
   <div class="bp-meta muted small">
    <span v-if="a.target">{{t('目标')}} <span class="bp-untrusted">{{a.target}}</span></span>
    <span v-if="a.page_url">{{t('页面')}} <span class="num bp-wrap">{{a.page_url}}</span></span>
    <span>session <span class="num">{{a.session_id}}</span></span>
    <span>{{t('发起')}} {{ownerText(a)}}</span>
    <span v-if="a.snapshot_id">{{t('绑定快照')}} <span class="num">{{a.snapshot_id}}</span><template v-if="a.ref"> · ref {{a.ref}}</template></span>
    <span>{{t('申请于')}} {{fmtTime(a.created_at)}}（{{ago(a.created_at)}}）</span>
    <span class="num">{{a.approval_id}}</span>
   </div>
  </div>
 </div>
 <div v-else-if="decidedApprovals.length" class="card">
  <h3>{{t('最近的审批决定')}}</h3>
  <div v-for="a in decidedApprovals" :key="a.approval_id" class="row u-rowline-7">
   <span class="chip num">{{a.tool}}</span>
   <span class="small u-flex-1 bp-wrap">{{a.reason}} · {{a.target||''}} · session {{a.session_id}}</span>
   <span class="chip" :class="a.state==='approved'||a.state==='consumed'?'ok':'err'">{{t(APPROVAL_LABEL[a.state]||a.state)}}</span>
   <span class="muted small">{{ago(a.created_at)}}</span>
  </div>
 </div>

 <!-- sessions + handoff -->
 <div class="card">
  <h3>Session <span class="muted small">（{{sessions.length}}）</span></h3>
  <p v-if="!sessions.length" class="muted small">{{t('暂无 session：agent 首次 navigate 或你在上方打开页面时创建。主 session 保留登录态，隔离 session 无登录态、互不串扰。')}}</p>
  <div v-for="sess in sessions" :key="sess.session_id" class="bp-item">
   <div class="row">
    <span class="chip num">{{sess.session_id}}</span>
    <span class="bp-strong">{{t(sess.kind==='persistent'?'主 session（登录态）':'隔离 session（无登录态）')}}</span>
    <span class="chip" :class="stateChip(sess.state)">{{t(STATE_LABEL[sess.state]||sess.state)}}</span>
    <span class="chip" :class="controlChip(sess.control||'agent_controlled')">{{t(CONTROL_LABEL[sess.control||'agent_controlled']||sess.control)}}</span>
    <span v-if="sess.needs_observe" class="chip warn">{{t('交回后待 agent 重新观察')}}</span>
    <span class="u-flex-1"></span>
    <button v-if="sess.control==='handoff_pending'" class="btn sm primary" :disabled="busy==='handoff:'+sess.session_id" @click="handoff(sess,'confirm')">{{t('确认接管')}}</button>
    <button v-if="sess.control==='handoff_pending'" class="btn sm" :disabled="busy==='handoff:'+sess.session_id" @click="handoff(sess,'reject')">{{t('拒绝接管')}}</button>
    <button v-if="sess.control==='agent_controlled'" class="btn sm" :disabled="busy==='handoff:'+sess.session_id" @click="handoff(sess,'request')">{{t('请求接管')}}</button>
    <button v-if="sess.control==='agent_controlled'||sess.control==='user_controlled'||sess.control==='handoff_pending'" class="btn sm" :disabled="busy==='handoff:'+sess.session_id" @click="handoff(sess,'pause')">{{t('暂停 agent')}}</button>
    <button v-if="sess.control==='user_controlled'" class="btn sm primary" :disabled="busy==='handoff:'+sess.session_id" @click="handoff(sess,'handback')">{{t('交回 agent')}}</button>
    <button v-if="sess.control==='paused'" class="btn sm primary" :disabled="busy==='handoff:'+sess.session_id" @click="handoff(sess,'resume')">{{t('恢复 agent')}}</button>
    <button class="btn sm" :disabled="!sess.navigated||st.enabled===false" @click="a11ySession=sess.session_id;fetchA11y(0)">{{t('看 a11y')}}</button>
   </div>
   <p v-if="sess.control==='handoff_pending'" class="small bp-note">{{t('agent 请求你接管（登录 / 验证码等人工处理）：确认后 agent 页面操作被服务端拒绝，直到你交回。')}}</p>
   <p v-else-if="sess.control==='user_controlled'" class="small bp-note">{{t('你控制中：agent 不能观察或操作此页；处理完点「交回 agent」，它会先重新观察再继续。')}}</p>
   <p v-else-if="sess.control==='paused'" class="small bp-note">{{t('已暂停：agent 页面操作被服务端拒绝，点「恢复 agent」继续。')}}</p>
   <div class="bp-meta muted small">
    <span>owner {{ownerText(sess)}}</span>
    <span>profile <span class="num">{{sess.profile}}</span></span>
    <span v-if="sess.title" class="bp-wrap">{{t('标题')}} {{sess.title}}</span>
    <span v-if="sess.url" class="num bp-wrap">{{sess.url}}</span>
    <span v-else>{{t('尚未打开页面')}}</span>
    <span>{{t('创建')}} {{fmtTime(sess.created_at)}}</span>
    <span>{{t('最后活动')}} {{fmtTime(sess.last_used_at)}}（{{ago(sess.last_used_at)}}）</span>
   </div>
   <div v-if="lastLogFor(sess)" class="bp-meta small" :class="lastLogFor(sess).ok?'muted':'u-text-danger'">
    <span>{{t('最后操作')}} <span class="num">{{lastLogFor(sess).action}}</span> · {{fmtTime(lastLogFor(sess).at)}}（{{ago(lastLogFor(sess).at)}}）</span>
    <span v-if="!lastLogFor(sess).ok" class="num">{{lastLogFor(sess).code||t('失败')}}</span>
    <span v-if="lastLogFor(sess).detail" class="bp-wrap">{{lastLogFor(sess).detail}}</span>
   </div>
  </div>
 </div>

 <!-- downloads -->
 <div class="card">
  <h3>{{t('下载')}} <span class="muted small">（{{downloads.length}}）</span></h3>
  <p class="muted small">{{t('落在受控目录，Lever 从不打开或执行；超限 / 符号链接会被隔离。可执行文件只标记。')}}</p>
  <p v-if="!downloads.length" class="muted small">{{t('暂无下载记录。')}}</p>
  <div v-for="d in downloads" :key="d.download_id" class="bp-item">
   <div class="row">
    <span class="bp-strong num bp-wrap u-flex-1">{{d.filename}}</span>
    <span class="chip" :class="d.state==='completed'?'ok':d.state==='in_progress'?'info':'err'">{{t(DL_LABEL[d.state]||d.state)}}</span>
    <span v-if="d.executable" class="chip warn">{{t('可执行文件')}}</span>
    <span v-if="d.quarantined" class="chip err">{{t('已隔离')}}</span>
    <span class="muted small num">{{fmtBytes(d.bytes)}}<template v-if="d.total_bytes"> / {{fmtBytes(d.total_bytes)}}</template></span>
   </div>
   <div v-if="d.state==='in_progress'&&d.total_bytes" class="bp-progress"><i :style="{width:Math.min(100,d.bytes/d.total_bytes*100)+'%'}"></i></div>
   <div class="bp-meta muted small">
    <span v-if="d.url" class="num bp-wrap">{{t('来源')}} {{d.url}}</span>
    <span>{{t('开始')}} {{fmtTime(d.started_at)}}（{{ago(d.started_at)}}）</span>
    <span v-if="d.finished_at&&!String(d.finished_at).startsWith('0001')">{{t('结束')}} {{fmtTime(d.finished_at)}}</span>
    <span class="num">{{d.download_id}}</span>
   </div>
  </div>
 </div>

 <!-- observation: DOM vs a11y, deliberately distinct -->
 <div class="bp-cols">
  <div class="card">
   <div class="tabs bp-tabs">
    <button :class="{on:tab==='dom'}" @click="tab='dom'">{{t('DOM 编号元素')}}</button>
    <button :class="{on:tab==='a11y'}" @click="tab='a11y'">{{t('a11y 可访问性树')}}</button>
   </div>
   <template v-if="tab==='dom'">
    <p class="muted small">{{t('DOM snapshot（observation=dom）：可交互元素编号，点击走真实鼠标事件。')}}<span v-if="S.browserSnapshotId" class="num">{{S.browserSnapshotId}}</span></p>
    <div v-for="e in S.browserEls" :key="e.n" class="row u-rowline-7">
     <span class="chip num">[{{e.n}}]</span><span class="muted small">{{t(e.role||e.tag)}}{{e.type?' · '+e.type:''}}</span>
     <span class="u-flex-1 bp-wrap">{{e.text||e.label||e.placeholder||e.href}}<span v-if="e.is_password" class="chip warn">{{t('密码字段')}}</span><span v-if="e.disabled" class="chip">disabled</span></span>
     <button class="btn sm" :disabled="e.disabled" @click="clickEl(e)">{{t('点击')}}</button>
    </div>
    <p v-if="!S.browserEls.length" class="muted small">{{t('打开页面后这里出现编号元素。')}}</p>
   </template>
   <template v-else>
    <p class="muted small">{{t('a11y snapshot（observation=a11y，与 DOM 编号是两套 ref）：压缩后的可访问性树，静态文本无 ref，输入值永不展示。查看 agent 的 session 不会失效它的 ref。')}}</p>
    <div class="row bp-a11ybar">
     <select class="inp bp-select" v-model="a11ySession">
      <option v-if="!sessions.length" value="main">main</option>
      <option v-for="sess in sessions" :key="sess.session_id" :value="sess.session_id">{{sess.session_id}}（{{t(sess.kind==='persistent'?'主':'隔离')}}）</option>
     </select>
     <input class="inp bp-query" v-model="a11yQuery" :placeholder="t('按名称过滤（可选）')" @keyup.enter="fetchA11y(0)">
     <label class="small bp-check"><input type="checkbox" v-model="a11yInteractive"> {{t('仅可交互')}}</label>
     <button class="btn sm primary" :disabled="st.enabled===false||busy==='a11y'" @click="fetchA11y(0)">{{t(busy==='a11y'?'获取中…':'获取 a11y 快照')}}</button>
    </div>
    <p v-if="a11yErr" class="small u-text-danger">{{a11yErr}}</p>
    <template v-if="a11yView">
     <div class="bp-meta muted small">
      <span class="num">{{a11ySnap.snapshot_id}}</span>
      <span v-if="a11ySnap.url" class="num bp-wrap">{{a11ySnap.url}}</span>
      <span>{{t('节点')}} {{a11yView.returned_nodes}}/{{a11yView.total_nodes}}{{t('（原始 {0}，压缩丢弃 {1}）',a11yView.raw_nodes,a11yView.dropped_nodes)}}</span>
      <span v-if="a11yView.raw_bytes">{{t('体积')}} {{fmtBytes(a11yView.raw_bytes)}} → {{fmtBytes(a11yView.compressed_bytes)}}</span>
      <span v-if="a11yView.partial" class="chip warn">{{t('部分视图')}}{{a11yView.filter?' · '+a11yView.filter:''}}</span>
      <span v-if="a11yView.truncated" class="chip warn">{{t('已截断（分页继续）')}}</span>
      <span v-if="!a11yOwnSession" class="chip info">{{t('只读查看，ref 仅展示')}}</span>
     </div>
     <div class="bp-tree">
      <div v-for="(n,i) in a11yView.nodes" :key="i" class="bp-node" :style="{paddingLeft:(Math.min(n.depth,12)*18)+'px'}">
       <span class="muted num bp-role">{{n.role}}</span>
       <span v-if="n.name" class="bp-wrap">{{n.name}}</span>
       <span v-if="a11yFlags(n)" class="muted small">{{a11yFlags(n)}}</span>
       <span v-if="n.ref" class="chip num">ref={{n.ref}}</span>
       <button v-if="n.ref&&a11yOwnSession" class="btn sm" :disabled="n.disabled" @click="clickA11y(n)">{{t('点击')}}</button>
      </div>
      <p v-if="!a11yView.nodes?.length" class="muted small">{{t('此页无可访问性节点（或被过滤为空）。')}}</p>
     </div>
     <div class="row u-mt-8">
      <button class="btn sm" :disabled="!a11yView.offset||busy==='a11y'" @click="fetchA11y(Math.max(0,a11yView.offset-A11Y_LIMIT))">{{t('上一页')}}</button>
      <span class="muted small num">{{a11yView.offset+1}}–{{a11yView.offset+a11yView.returned_nodes}} / {{a11yView.total_nodes}}</span>
      <button class="btn sm" :disabled="a11yView.offset+a11yView.returned_nodes>=a11yView.total_nodes||busy==='a11y'" @click="fetchA11y(a11yView.offset+A11Y_LIMIT)">{{t('下一页')}}</button>
     </div>
    </template>
    <p v-else-if="!a11yErr" class="muted small">{{t('选 session 后点「获取 a11y 快照」；页面需已打开。')}}</p>
   </template>
  </div>
  <div class="card">
   <h3>{{t('动作日志')}}</h3>
   <div v-if="backendLog.length">
    <div v-for="(e,i) in backendLog" :key="i" class="bp-logrow">
     <span class="muted small num">{{fmtTime(e.at).slice(5)}}</span>
     <span class="num small">{{e.action}}</span>
     <span v-if="e.session_id" class="muted small num">{{e.session_id}}</span>
     <span v-if="!e.ok" class="chip err">{{e.code||t('失败')}}</span>
     <span v-if="e.needs_approval" class="chip warn">{{t('需审批')}}</span>
     <span v-if="e.detail" class="muted small bp-wrap">{{e.detail}}</span>
     <span v-else-if="e.url" class="muted small num bp-wrap">{{e.url}}</span>
    </div>
   </div>
   <div v-else class="logbox">{{S.browserLog.join('\n')||t('暂无动作。')}}</div>
  </div>
 </div>
</div>
</template>
<style scoped>
.bp{min-width:0}
.bp-head{border-top:0;padding-top:var(--sp-4)}
.bp-title{margin:var(--sp-0);font-size:var(--text-19)}
.bp-sub{max-width:72ch}
.bp-nav{margin-top:var(--sp-12)}
.bp-url{flex:1 1 260px;min-width:0;width:auto}
.bp-wrap{overflow-wrap:anywhere;min-width:0}
.bp-strong{font-weight:650}
.bp-item{padding:var(--sp-10) var(--sp-0);border-bottom:1px solid var(--line)}
.bp-item:last-child{border-bottom:0}
.bp-meta{display:flex;flex-wrap:wrap;gap:var(--sp-4) var(--sp-14);margin-top:var(--sp-6)}
.bp-note{color:var(--accent);margin:var(--sp-6) var(--sp-0) var(--sp-0)}
.bp-untrusted{overflow-wrap:anywhere}
.bp-progress{height:3px;background:var(--surface2);margin-top:var(--sp-8)}
.bp-progress i{display:block;height:100%;background:var(--accent)}
.bp-cols{display:grid;grid-template-columns:minmax(0,1fr);gap:var(--sp-14)}
@media(min-width:1100px){.bp-cols{grid-template-columns:minmax(0,3fr) minmax(0,2fr)}}
.bp-tabs{margin-bottom:var(--sp-10)}
.bp-a11ybar{margin:var(--sp-8) var(--sp-0)}
.bp-select{width:auto;flex:0 1 180px}
.bp-query{flex:1 1 160px;min-width:0;width:auto}
.bp-check{display:inline-flex;align-items:center;gap:var(--sp-5);white-space:nowrap}
.bp-tree{margin-top:var(--sp-8)}
.bp-node{display:flex;align-items:baseline;flex-wrap:wrap;gap:var(--sp-4) var(--sp-8);
 padding:var(--sp-4) var(--sp-0);border-bottom:1px solid color-mix(in srgb,var(--line) 55%,transparent)}
.bp-node:last-child{border-bottom:0}
.bp-role{font-size:var(--text-12);white-space:nowrap}
.bp-logrow{display:flex;align-items:baseline;flex-wrap:wrap;gap:var(--sp-4) var(--sp-8);
 padding:var(--sp-5) var(--sp-0);border-bottom:1px solid color-mix(in srgb,var(--line) 55%,transparent)}
.bp-logrow:last-child{border-bottom:0}
</style>
