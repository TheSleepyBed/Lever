<!-- Lever app shell: left navigation rail, page switching, status bar
     (model lease / queue / approvals), theme and language. -->
<script setup>
import {ref,reactive,computed,onMounted} from 'vue'
import Canvas from './components/Canvas.vue'
import Chat from './components/Chat.vue'
import {api,asList,DEMO,TASK_ST} from './lib.js'
import {lang,setLang,t} from './i18n.js'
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
 settings:structuredClone(DEMO.settings),metrics:structuredClone(DEMO.metrics),
 system:structuredClone(DEMO.system),logs:[...DEMO.logs],selected:'n4',
 browserEls:structuredClone(DEMO.browserEls),browserLog:['打开文档页（演示）','快照完成：8 个可交互元素已编号'],
 browserUrl:'',browserErr:'',browserStatus:null,
 browserSettings:{allow_private_hosts_text:'',allow_fake_ip:true,profile_dir:''},
 backups:structuredClone(DEMO.backups||[]),lastBackup:structuredClone((DEMO.backups||[])[0]||null),candidates:[],cron:structuredClone(DEMO.cron||[]),templates:[],workflows:[],twofa:null,
 approvalHistory:structuredClone(DEMO.approvalHistory||[]),dshSync:null,
 kbDocs:structuredClone(DEMO.knowledge.docs),kbWiki:structuredClone(DEMO.knowledge.wiki),
 kbCandidates:structuredClone(DEMO.knowledge.candidates),env:structuredClone(DEMO.env||null),dsh:structuredClone(DEMO.dsh||null),envBusy:false,dshPathInput:'',
 workflowName:DEMO.workflowName})
/* Capability panel pops out on demand (recipes-style), closed by default;
   ?side=open deep-links it. Available on every page, not just canvas. */
const sidePanelOpen=ref(params.get('side')==='open')
const capTab=ref('missing')
const dockScale=ref(Math.min(2,Math.max(.7,parseFloat(localStorage.getItem('pa-dock-scale'))||1.3)))
function setDockScale(v){dockScale.value=v;localStorage.setItem('pa-dock-scale',String(v));
 dispatchEvent(new CustomEvent('pa-dock-scale',{detail:v}))}
function setSidePanelOpen(v){sidePanelOpen.value=v}
const toastMsg=ref('');let toastT
function toast(m){toastMsg.value=m;clearTimeout(toastT);toastT=setTimeout(()=>toastMsg.value='',3400)}
const modal=ref(null)
const lease=computed(()=>S.system.lease||S.tasks.find(t=>t.status==='running')?.id||'空闲')
const queueN=computed(()=>S.tasks.filter(t=>['queued','planning','waiting_approval'].includes(t.status)).length)
const dshAutoStartOn=computed(()=>S.dsh?.auto_start!==false)
const curNode=computed(()=>S.tasks.find(t=>t.status==='running')?.title||'无')
/* Keep the capability-panel model list in sync with settings: the
   workflow page reads S.models, so a settings save must refresh it
   immediately (previously it kept the stale base_url until restart). */
function syncModels(available){
 S.models=[{name:S.settings.model_name||'未配置',where:S.settings.base_url||'',
  available:available!==undefined?available:!!S.settings.model_name,
  refs:S.nodes.filter(n=>n.type==='llm').length}]}
async function loadLive(){
 S.missing=[];S.logs=[];S.browserEls=[];S.browserLog=[];S.backups=[];S.candidates=[]
 S.cron=[];S.templates=[];S.workflows=[];S.metrics={};S.system={};S.models=[];S.approvalHistory=[];S.lastBackup=null;S.dshSync=null
 S.kbDocs=[];S.kbWiki=[];S.kbCandidates=[]
 const jobs=[
  ['/api/tasks',d=>{const l=asList(d,'tasks');if(l)S.tasks=l}],
  ['/api/approvals',d=>{const l=asList(d,'approvals');if(l)S.approvals=l;if(Array.isArray(d?.history))S.approvalHistory=d.history}],
  ['/api/settings/model',d=>{if(d&&(d.model||d.base_url)){S.settings={...S.settings,...(d.model||d)};syncModels()}}],
  ['/api/capabilities',d=>{S.skills=[...(asList(d,'skills')||[]),...(asList(d,'mcp')||[])];if(d?.dsh_sync)S.dshSync=d.dsh_sync}],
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
  ['/api/workflows',d=>{const l=asList(d,'workflows');if(l){S.workflows=l
    if(l[0]&&Array.isArray(l[0].nodes)&&l[0].nodes.length){
     S.workflowName=l[0].title||l[0].name||S.workflowName
     S.nodes=l[0].nodes.map((n,i)=>({id:n.id||'n'+i,type:n.type||'llm',
      name:n.name||n.title||n.id||'节点'+(i+1),x:n.x||40+i*300,y:n.y||160,
      status:({succeeded:'completed',awaiting_approval:'waiting_approval',needs_approval:'waiting_approval',
       pending:'queued',ready:'queued'})[n.status]||n.status||'queued',
      objective:n.objective||n.prompt||n.config?.prompt||'',preset:n.preset||n.role||'',config:n.config||{},exposed:!!n.exposed,meta:n.meta||''}))
     if(Array.isArray(l[0].edges))S.edges=l[0].edges}}}]]
 await Promise.allSettled(jobs.map(async([p,fn])=>{try{const r=await api(p);if(r.ok)fn(r.data)}catch(e){}}))
 const known=new Set(S.skills.filter(x=>x.approval==='已批准').map(x=>String(x.id).toLowerCase()))
 const miss={}
 S.nodes.forEach(n=>{if((n.type==='skill'||n.type==='mcp')&&n.preset&&!known.has(String(n.preset).toLowerCase()))
  miss[n.type+':'+n.preset]={name:n.type+': '+n.preset,kind:n.type,
   refs:(miss[n.type+':'+n.preset]?.refs||0)+1,source:'',version:''}})
 S.missing=Object.values(miss)
 try{const es=new EventSource('/api/events')
  es.onmessage=ev=>{let label=String(ev.data).slice(0,160)
   try{const e=JSON.parse(ev.data);label=(e.type||'event')+(e.workflow_id?' '+e.workflow_id:'')+(e.node_id?'/'+e.node_id:'')}catch(_){}
   S.logs.push(new Date().toLocaleTimeString()+' '+label)}
  es.onerror=()=>es.close()}catch(e){}}
/* auth */
const authForm=reactive({code:'',password:'',totp:'',err:''})
async function doAuth(){
 const r=S.setup?await api('/api/setup',{method:'POST',body:JSON.stringify({code:authForm.code.trim(),password:authForm.password})})
  :await api('/api/login',{method:'POST',body:JSON.stringify({password:authForm.password,totp:authForm.totp.trim()})})
 if(r.ok){S.authed=true;await loadLive()}else authForm.err=r.data?.error?.message||'失败（'+r.status+'）'}
async function logout(){if(!S.demo)try{await api('/api/logout',{method:'POST',body:'{}'})}catch(e){}
 S.authed=false}
/* canvas actions */
async function runWorkflow(){
 if(S.demo){S.nodes.forEach(n=>{if(n.status==='queued')n.status='running'})
  setTimeout(()=>S.nodes.forEach(n=>{if(n.status==='running')n.status='completed'}),1600)
  return toast('演示运行：节点状态已模拟推进')}
 const r=await api('/api/workflows',{method:'POST',body:JSON.stringify(
  {title:S.workflowName,nodes:S.nodes,edges:S.edges})})
 toast(r.ok?'工作流已提交'+(r.data?.id?'：'+r.data.id:''):(r.data?.error?.message||'提交失败'))
 if(r.ok)loadLive()}
async function installMissing(m){if(S.demo)return toast('演示模式不真装')
 const r=await api('/api/capabilities/install',{method:'POST',body:JSON.stringify(m)})
 toast(r.ok?'已注册为待审批，去 Skills-MCP 批准锁定哈希':(r.data?.error?.message||'安装失败'));loadLive()}
async function makeMissing(m){
 if(S.demo)return toast('演示：子 agent 将按契约现做，沙箱自测后进审批中心')
 const r=await api('/api/tasks',{method:'POST',body:JSON.stringify({title:'现做能力 '+m.name,role:'coder',
  objective:'按节点契约生成 '+m.name+'，沙箱自测通过后提交审批，未批准不得启用'})})
 toast(r.ok?'已派子 agent 现做，完成后进审批中心':(r.data?.error?.message||'派发失败'));loadLive()}
function loadExample(){S.nodes=structuredClone(DEMO.nodes);S.edges=structuredClone(DEMO.edges)
 S.workflowName=DEMO.workflowName;toast('示例工作流已载入')}
async function showTemplates(){
 if(!S.demo&&!S.templates.length){const r=await api('/api/templates')
  S.templates=asList(r.data,'templates')||[]}
 modal.value={kind:'templates'}}
async function runTemplate(t){
 if(S.demo)return toast('演示：模板将先出人话预览，确认才运行')
 const d=await api('/api/templates/'+encodeURIComponent(t.id))
 const preview=d.data?.preview||t.description||''
 if(!confirm('人话预览：\n'+preview+'\n\n确认运行？'))return
 const params={};(d.data?.template?.params||[]).forEach(p=>{params[p.name]=prompt('参数 '+p.name,'')||''})
 const r=await api('/api/templates/'+encodeURIComponent(t.id)+'/run',
  {method:'POST',body:JSON.stringify({params})})
 toast(r.ok?'模板已运行：'+(r.data?.id||''):(r.data?.error?.message||'运行失败'))
 modal.value=null;loadLive()}
/* chat: components/Chat.vue（讨论/任务双模式、附件、思考档位） */
/* tasks / approvals */
async function cancelTask(t){t.status='cancelled'
 if(!S.demo)await api(`/api/tasks/${encodeURIComponent(t.id)}/cancel`,{method:'POST',body:'{}'})}
async function retryTask(t){if(S.demo)return toast('演示重试')
 const r=await api(`/api/tasks/${encodeURIComponent(t.id)}/retry`,{method:'POST',body:'{}'})
 toast(r.ok?'已缩小范围重试：'+(r.data?.id||''):'重试失败');loadLive()}
const rejectReasons=reactive({})
async function decide(a,ok){
 const reason=(rejectReasons[a.id]||'').trim()
 if(!ok&&!reason)return toast('拒绝必须填写原因（记入历史并反馈给 agent）')
 if(S.demo){S.approvals=S.approvals.filter(x=>x.id!==a.id)
  S.approvalHistory.unshift({...a,status:ok?'approved':'rejected',reason,decided_by:'你（演示）',decided_at:new Date().toISOString()})
  return toast(ok?'已批准（演示）':'已拒绝（演示）')}
 let r=await api(`/api/approvals/${encodeURIComponent(a.id)}/${ok?'approve':'reject'}`,
  {method:'POST',body:JSON.stringify({reason})})
 if(!r.ok&&r.data?.error?.code!=='reason_required')
  r=await api('/api/approve',{method:'POST',body:JSON.stringify({approval_id:a.id,ok,reason})})
 toast(r.ok?(ok?'已批准':'已拒绝，原因已记录'):(r.data?.error?.message||'操作失败'))
 if(r.ok)delete rejectReasons[a.id]
 loadLive()}
const fmtTime=v=>{if(!v)return '—';const d=new Date(v);return isNaN(d)?String(v):d.toLocaleString()}
const fmtSize=n=>{if(n==null)return '—';if(n<1024)return n+' B';if(n<1048576)return (n/1024).toFixed(1)+' KiB';return (n/1048576).toFixed(1)+' MiB'}
const riskChip=r=>({'L0':'ok','L1':'ok','L2':'warn','L3':'err','L4':'err'})[r]||'warn'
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
onMounted(async()=>{
 if(params.get('view')==='login'||params.get('view')==='setup'){
  S.setup=params.get('view')==='setup';return}
 if(params.get('demo')==='1'||location.protocol==='file:'){S.demo=true;S.authed=true;return}
 try{const me=await api('/api/me')
  if(me.ok){S.authed=true;await loadLive()}
  else if(me.data?.error?.code==='setup_required')S.setup=true
 }catch(e){S.demo=true;S.authed=true}})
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

  <Canvas v-if="S.view==='canvas'" :nodes="S.nodes" :edges="S.edges" :selected="S.selected"
   :missing="S.missing" :models="S.models" :demo="S.demo" :side-open="sidePanelOpen" @update:side-open="setSidePanelOpen"
   @update:nodes="v=>S.nodes=v" @update:edges="v=>S.edges=v" @select="id=>S.selected=id"
   @run="runWorkflow" @toast="toast" @install="installMissing" @make="makeMissing"
   @templates="showTemplates" @example="loadExample"/>

  <div v-else class="content">
   <!-- chat -->
   <div v-if="S.view==='chat'" class="chatpage">
    <Chat :demo="S.demo" :model-name="S.settings.model_name" @toast="toast" @refresh="loadLive"/>
   </div>
   <!-- tasks -->
   <div v-else-if="S.view==='tasks'" class="grid">
    <div v-for="tk in S.tasks" :key="tk.id" class="card row">
     <div style="flex:1;min-width:220px"><b>{{tk.title}}</b>
      <div class="muted small num">{{tk.id}} · {{tk.role}} · {{tk.elapsed}} · {{tk.tokens}} tok</div>
      <div class="small">{{tk.action}}</div></div>
     <span class="chip" :class="stChip(tk.status)[1]">{{stChip(tk.status)[0]}}</span>
     <button v-if="['queued','running','planning'].includes(tk.status)" class="btn sm" @click="cancelTask(tk)">{{t('取消')}}</button>
     <button v-if="tk.status==='failed'" class="btn sm" @click="retryTask(tk)">{{t('缩小范围重试')}}</button>
    </div>
    <p v-if="!S.tasks.length" class="muted">{{t('暂无任务，去对话中心说个目标。')}}</p>
   </div>
   <!-- approvals -->
   <div v-else-if="S.view==='approvals'">
    <div class="grid c2">
     <div v-for="a in S.approvals" :key="a.id" class="card">
      <div class="row"><h3 style="flex:1">{{a.title}}</h3>
       <span class="chip" :class="riskChip(a.risk)">风险 {{a.risk||'L2'}}</span>
       <span class="chip">{{a.reversible===false?'不可逆':'可逆'}}</span></div>
      <div class="muted small num">{{a.id}}<span v-if="a.task_id||a.task"> · 任务 {{a.task_id||a.task}}</span><span v-if="a.role"> · {{a.role}}</span><span v-if="a.workflow_id"> · {{a.workflow_id}}/{{a.node_id}}</span></div>
      <p class="small">{{a.detail}}</p>
      <p class="small"><b>{{t('范围')}}</b> {{a.scope||'未声明'}}<br><b>{{t('预算')}}</b> {{a.budget||'挂起不占模型租约、不堵队列'}}</p>
      <div class="small"><b>文件清单</b>
       <ul v-if="a.files?.length" class="num" style="margin:4px 0;padding-left:18px">
        <li v-for="f in a.files" :key="f">{{f}}</li></ul>
       <span v-else class="muted"> 未声明具体文件（按范围执行）</span></div>
      <div class="small"><b>命令</b>
       <ul v-if="a.commands?.length" class="num" style="margin:4px 0;padding-left:18px">
        <li v-for="c in a.commands" :key="c">{{c}}</li></ul>
       <span v-else class="muted"> 无直接命令</span></div>
      <p v-if="a.hash" class="small num" style="word-break:break-all"><b>哈希</b> {{a.hash}}</p>
      <details v-if="a.code||a.diff||a.risk==='L3'" class="codebox"><summary>{{t('查看代码 / diff（批准前必看）')}}</summary>
       <pre>{{a.diff||a.code||'（后端未附代码文本：请按文件清单与哈希核对，改一字需重新审批）'}}</pre></details>
      <p class="muted small">发起 {{fmtTime(a.created_at||a.since)}} · 过期 {{expiryText(a)}}</p>
      <div class="field"><label>拒绝原因（拒绝时必填，记入历史）</label>
       <input class="inp" v-model="rejectReasons[a.id]" placeholder="例如：范围太大，先缩小到单个文件"></div>
      <div class="row"><button class="btn" :class="a.risk==='L3'?'danger':'primary'" :disabled="a.expired" @click="decide(a,true)">{{a.risk==='L3'?t('批准一次（高风险）'):t('批准一次')}}</button>
       <button class="btn" @click="decide(a,false)">{{t('拒绝')}}</button></div>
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
       <div v-if="h.hash" class="muted small num" style="word-break:break-all">{{h.hash}}</div></div>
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
      <p class="small" style="margin:6px 0 0;white-space:pre-wrap">{{h.text}}</p></div>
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
     <div class="card"><div class="muted small">{{t('常驻内存')}}</div><div class="big num">{{S.metrics.rss_mb??S.metrics.rss??'—'}} MiB</div></div>
     <div class="card"><div class="muted small">{{t('队列深度')}}</div><div class="big num">{{S.metrics.queue_depth??queueN}}</div></div>
     <div class="card"><div class="muted small">{{t('待审批')}}</div><div class="big num">{{S.approvals.length}}</div></div>
     <div class="card"><div class="muted small">{{t('运行时间')}}</div><div class="big num">{{S.metrics.uptime||'—'}}</div></div>
     <div class="card"><div class="muted small">{{t('今日 token')}}</div><div class="big num">{{S.metrics.tokens_today||'—'}}</div></div>
     <div class="card"><div class="muted small">{{t('平均时延')}}</div><div class="big num">{{S.metrics.avg_latency||'—'}}</div></div>
    </div>
    <div class="card"><div class="row"><h3 style="flex:1">{{t('事件日志')}}</h3>
     <button class="btn sm" @click="S.demo?toast('演示刷新'):loadLive().then(()=>toast('指标已刷新'))">{{t('刷新')}}</button>
     <a v-if="!S.demo" class="btn sm" href="/api/diagnostics">{{t('下载诊断包（脱敏）')}}</a></div>
     <div class="logbox">{{S.logs.join('\n')||'暂无事件'}}</div></div>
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
   <div style="flex:1"><b>{{tpl.title||tpl.id}}</b><div class="muted small">{{tpl.description}}</div></div>
   <button class="btn sm primary" @click="runTemplate(tpl)">{{t('预览运行')}}</button></div>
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
<!-- global capability pop-out: same liquid-glass shell as saved recipes,
     reachable without opening the workflow canvas -->
<template v-if="S.authed&&S.view!=='canvas'">
 <button class="capfab" :class="{on:sidePanelOpen}" :aria-label="t('能力面板')"
  @click="setSidePanelOpen(!sidePanelOpen)">
  <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><rect x="3.5" y="4.5" width="17" height="15" rx="2.5"/><path d="M15 4.5v15"/></svg>
  <span v-if="S.missing.length" class="capbadge num">{{S.missing.length}}</span>
  <span class="captip">{{t('能力面板')}}</span></button>
 <div v-if="sidePanelOpen" class="capbg" @click="setSidePanelOpen(false)"></div>
 <section v-if="sidePanelOpen" class="cappop" :aria-label="t('能力面板')">
  <header class="caphead"><b>{{t('能力面板')}}</b>
   <span class="chip num" :class="S.missing.length?'err':'ok'">{{S.missing.length?t('缺失')+' '+S.missing.length:t('均已加载')}}</span>
   <button class="capx" :aria-label="t('关闭')" @click="setSidePanelOpen(false)">×</button></header>
  <div class="captabs2">
   <button :class="{on:capTab==='missing'}" @click="capTab='missing'">缺失能力({{S.missing.length}})</button>
   <button :class="{on:capTab==='models'}" @click="capTab='models'">引用模型({{S.models.length}})</button>
  </div>
  <div class="cappane2">
   <template v-if="capTab==='missing'">
    <p v-if="!S.missing.length"><span class="chip ok">{{t('所需节点均已加载')}}</span></p>
    <p v-if="!S.missing.length" class="muted small">{{t('图引用的 skill / MCP / preset / 模型与本机清单核对无缺失，运行已解锁。')}}</p>
    <div v-for="m in S.missing" :key="m.name" class="capmiss">
     <b>{{m.name}}</b><span class="chip warn">引用 ×{{m.refs}}</span>
     <div class="muted small">{{m.kind}}<span v-if="m.version"> · {{m.version}}</span><span v-if="m.source"> · {{m.source}}</span></div>
     <div class="row" style="margin-top:8px">
      <button class="btn sm" :disabled="!m.source" @click="installMissing(m)">{{t('一键安装')}}</button>
      <button class="btn sm" @click="toast('已复制名称，去市场搜索：'+m.name)">{{t('跳转搜索')}}</button>
      <button class="btn sm dark" @click="makeMissing(m)">{{t('让模型现做')}}</button>
     </div></div>
   </template>
   <template v-else>
    <div v-for="m in S.models" :key="m.name" class="capmiss"><b class="num">{{m.name}}</b>
     <span class="chip" :class="m.available?'ok':'err'">{{m.available?'可用':'缺失'}}</span>
     <div class="muted small">{{m.where}} · 引用 ×{{m.refs}}</div></div>
    <p v-if="!S.models.length" class="muted">{{t('尚未配置模型，去设置侧栏填 API。')}}</p>
   </template>
  </div>
 </section>
</template>
<div class="toast" :class="{show:toastMsg}">{{toastMsg}}</div>
</template>
<style scoped>
.chatpage{height:calc(100dvh - 150px);min-height:480px}
@media(max-width:820px){.chatpage{height:calc(100dvh - 196px);min-height:300px}}
.savebar{position:sticky;bottom:12px;display:flex;gap:10px;align-items:center;flex-wrap:wrap;
 background:var(--glass);backdrop-filter:blur(14px);border:1px solid var(--line);
 border-radius:14px;padding:10px 12px;margin-top:14px;box-shadow:var(--shadow);z-index:5}
/* global capability pop-out (recipes liquid-glass shell) */
.capfab{position:fixed;right:12px;top:50%;transform:translateY(-50%);z-index:60;
width:41px;height:41px;border-radius:14px;display:grid;place-items:center;cursor:pointer;
color:var(--ink);border:1px solid color-mix(in srgb,var(--ink) 13%,transparent);
background:linear-gradient(150deg,color-mix(in srgb,var(--surface) 62%,transparent),color-mix(in srgb,var(--surface) 38%,transparent));
backdrop-filter:blur(26px) saturate(1.8);-webkit-backdrop-filter:blur(26px) saturate(1.8);
box-shadow:inset 0 1px 0 color-mix(in srgb,#fff 55%,transparent),0 14px 34px rgba(10,10,25,.20);
transition:filter .25s,transform .4s cubic-bezier(.22,1.4,.36,1),box-shadow .25s}
.capfab svg{width:19px;height:19px}
.capfab:hover{filter:brightness(.94);transform:translateY(-50%) scale(1.07)}
.capfab:active{transform:translateY(-50%) scale(.93);box-shadow:inset 0 2px 7px rgba(0,0,0,.28)}
.capfab.on{background:var(--ink);color:var(--bg)}
.capbadge{position:absolute;top:-5px;right:-5px;min-width:16px;height:16px;padding:0 4px;
border-radius:999px;background:var(--err);color:#fff;font-size:10px;font-weight:700;
display:grid;place-items:center;box-shadow:0 2px 8px rgba(0,0,0,.25)}
.captip{position:absolute;right:calc(100% + 10px);top:50%;transform:translate(6px,-50%);
white-space:nowrap;padding:5px 11px;border-radius:999px;font-size:12px;font-weight:650;
color:var(--ink);background:color-mix(in srgb,var(--surface) 82%,transparent);
backdrop-filter:blur(18px) saturate(1.6);border:1px solid color-mix(in srgb,var(--ink) 11%,transparent);
box-shadow:0 10px 26px rgba(10,10,25,.16);opacity:0;pointer-events:none;
transition:opacity .25s,transform .4s cubic-bezier(.22,1.35,.36,1)}
.capfab:hover .captip{opacity:1;transform:translate(0,-50%)}
.capbg{position:fixed;inset:0;z-index:58}
.cappop{position:fixed;right:58px;top:50%;transform:translateY(-50%);z-index:59;
width:min(320px,calc(100vw - 76px));height:min(460px,calc(100dvh - 120px));
display:flex;flex-direction:column;overflow:hidden;border-radius:18px;color:var(--ink);
background:linear-gradient(150deg,color-mix(in srgb,var(--surface) 62%,transparent),
 color-mix(in srgb,var(--surface) 34%,transparent) 55%,color-mix(in srgb,var(--surface) 48%,transparent));
backdrop-filter:blur(26px) saturate(1.8);-webkit-backdrop-filter:blur(26px) saturate(1.8);
border:1px solid color-mix(in srgb,var(--ink) 13%,transparent);
box-shadow:inset 0 1px 0 color-mix(in srgb,#fff 55%,transparent),
 inset 0 -1px 0 color-mix(in srgb,var(--ink) 8%,transparent),0 18px 44px rgba(10,10,25,.20);
transform-origin:right center;animation:cappopIn .52s cubic-bezier(.22,1.3,.36,1) both}
@keyframes cappopIn{from{opacity:0;transform:translateY(-50%) scale(.82)}}
.caphead{position:relative;display:flex;align-items:center;gap:8px;padding:12px 12px 10px;
border-bottom:1px solid color-mix(in srgb,var(--ink) 9%,transparent)}
.caphead b{font-size:14px}
.capx{margin-left:auto;flex:none;width:24px;height:24px;border:0;border-radius:50%;display:grid;
place-items:center;background:color-mix(in srgb,var(--ink) 9%,transparent);color:var(--muted);
font-size:15px;line-height:1;transition:background .25s,color .25s,transform .35s cubic-bezier(.22,1.4,.36,1)}
.capx:hover{background:var(--err);color:#fff;transform:scale(1.12) rotate(90deg)}
.captabs2{display:flex;gap:4px;padding:8px 10px 0;flex:none}
.captabs2 button{flex:1;border:0;background:transparent;color:var(--muted);font-size:12px;
font-weight:650;padding:6px 2px;border-radius:9px;white-space:nowrap;
transition:background .25s,color .25s,filter .25s,transform .35s cubic-bezier(.22,1.4,.36,1)}
.captabs2 button:hover{filter:brightness(.94);color:var(--ink)}
.captabs2 button.on{background:color-mix(in srgb,var(--ink) 10%,transparent);color:var(--ink)}
.cappane2{flex:1;min-height:0;overflow-y:auto;padding:10px 12px 12px;scrollbar-width:thin}
.capmiss{border:1px solid color-mix(in srgb,var(--ink) 10%,transparent);border-radius:12px;
padding:12px;margin-bottom:10px;background:color-mix(in srgb,var(--surface) 45%,transparent)}
@media(max-width:820px){.capfab{width:46px;height:46px}.cappop{right:63px}}
.big{font-size:26px;font-weight:750;letter-spacing:-.02em;margin-top:4px}
</style>
