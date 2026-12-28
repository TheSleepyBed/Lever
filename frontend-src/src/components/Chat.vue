<!-- Chat center: discuss/task modes, Markdown+LaTeX rendering,
     collapsible deep thinking, floating history rail, attachments. -->
<script setup>
import {ref,reactive,computed,onMounted,onUnmounted,nextTick} from 'vue'
import {api} from '../lib.js'
import {renderMd} from '../markdown.js'
const props=defineProps({demo:{type:Boolean,default:false},modelName:{type:String,default:''}})
const emit=defineEmits(['toast','refresh'])
const LEVELS=[['low','low · 快速'],['medium','medium · 均衡'],['high','high · 深入'],['max','max · 极致']]
const GREETING={who:'agent',text:'我是主 agent。关着「任务模式」时咱们先在这里讨论、拍板；打开任务模式再发，就会建工作流任务串行派发子 agent，结论回这里。可以拖放图片/视频/文件进来，我会拿到本机绝对路径。'}
const msgs=ref([{...GREETING}])
const input=ref(''),busy=ref(false),dragging=ref(false)
const pending=ref([]),quoted=ref(null) // {key,name,size,kind,url,path,id,mime,progress,error,localUrl}
const fileInput=ref(null),ta=ref(null),scrollBox=ref(null)
const opt=reactive({deepThink:true,thinking:'medium',smartSearch:false,taskMode:false,
 workspace:'',workspaceLabel:'工作区'})
const meta=reactive({model:'',workspaces:[],searchEnabled:false,searchMode:'off'})
const modelLabel=computed(()=>meta.model||props.modelName||'未配置模型')
/* ---- token/s + 上下文长度（输入框右下） ---- */
const stats=reactive({tps:0,ctxUsed:0,ctxWindow:131072,estimated:true})
const fmtTok=n=>n>=1000?(n/1000).toFixed(n>=10000?0:1)+'k':String(Math.round(n))
const ctxLabel=computed(()=>fmtTok(stats.ctxUsed)+' / '+fmtTok(stats.ctxWindow))
function estimateCtx(){const chars=msgs.value.reduce((a,m)=>a+(m.text||'').length+(m.reasoning||'').length,0)
 if(stats.estimated)stats.ctxUsed=Math.round(chars/1.8)}
function applyUsage(u,fallbackChars,elapsedMs){
 if(u?.context_window)stats.ctxWindow=u.context_window
 const secs=Math.max((u?.duration_ms||elapsedMs||0)/1000,.1)
 if(u?.completion_tokens){stats.tps=Math.round(u.completion_tokens/secs)
  stats.ctxUsed=(u.prompt_tokens||0)+u.completion_tokens;stats.estimated=false}
 else if(fallbackChars){stats.tps=Math.round(fallbackChars/1.8/secs);estimateCtx()}}
/* 思考计时 + 真实状态检测：phase/reasoning/回答/工具调用全部来自
   后端 SSE 事件（模型流的真实 delta），不是按时间猜。lastAt 是最近
   一次事件时刻，静默秒数能看出模型是真在想还是卡住了。 */
const thinkStart=ref(0),thinkNow=ref(0);let thinkTimer=null
const fmtSecs=s=>s>=60?Math.floor(s/60)+'分'+(s%60)+'秒':s+'秒'
const thinkSecs=computed(()=>thinkStart.value?Math.max(0,Math.round((thinkNow.value-thinkStart.value)/1000)):0)
const live=reactive({phase:'',reasoning:'',text:'',tool:'',attempt:0,message:'',
 reasoningChars:0,textChars:0,phaseAt:0,lastAt:0,open:true,taskMode:false})
const PHASE_LABEL={queued:'等待模型空闲（串行租约）',searching:'智能搜索中',
 connecting:'连接模型',waiting_first_token:'等待模型首 token',
 thinking:'深度思考中',answering:'生成回答中',tool_call:'模型请求工具调用',
 retrying:'自动重试中'}
const phaseSecs=computed(()=>live.phaseAt?Math.max(0,Math.round((thinkNow.value-live.phaseAt)/1000)):0)
const silentSecs=computed(()=>live.lastAt?Math.max(0,Math.round((thinkNow.value-live.lastAt)/1000)):0)
const liveLabel=computed(()=>{
 if(live.taskMode)return'派发子 agent'
 let base=PHASE_LABEL[live.phase]||'模型生成'
 if(live.phase==='thinking'&&!opt.deepThink)base='模型生成中（思考已关，服务端仍在推理）'
 if(live.phase==='tool_call'&&live.tool)base+='：'+live.tool
 if(live.phase==='retrying'&&live.attempt)base+='（第 '+live.attempt+' 次尝试）'
 return base})
const liveDetail=computed(()=>{
 const bits=[]
 if(live.reasoningChars)bits.push('思考 '+live.reasoningChars+' 字')
 if(live.textChars)bits.push('回答 '+live.textChars+' 字')
 if(live.phase)bits.push('本阶段 '+fmtSecs(phaseSecs.value))
 if(silentSecs.value>=3)bits.push('已静默 '+fmtSecs(silentSecs.value)+'（无新 token）')
 if(live.message)bits.push(live.message)
 return bits.join(' · ')})
function resetLive(taskMode){Object.assign(live,{phase:taskMode?'':'queued',
 reasoning:'',text:'',tool:'',attempt:0,message:'',reasoningChars:0,textChars:0,
 phaseAt:Date.now(),lastAt:Date.now(),open:true,taskMode:!!taskMode})}
function onLiveEvent(ev){live.lastAt=Date.now()
 if(ev.phase&&ev.phase!==live.phase){live.phase=ev.phase;live.phaseAt=Date.now()}
 if(ev.type==='reasoning_delta'&&ev.delta)live.reasoning+=ev.delta
 if(ev.type==='text_delta'&&ev.delta)live.text+=ev.delta
 if(ev.type==='tool_call'){live.tool=ev.tool_name||live.tool}
 if(ev.reasoning_chars!=null)live.reasoningChars=ev.reasoning_chars
 if(ev.text_chars!=null)live.textChars=ev.text_chars
 if(ev.attempt)live.attempt=ev.attempt
 if(ev.message)live.message=ev.message
 scrollBottom()}
function startThink(taskMode){thinkStart.value=Date.now();thinkNow.value=Date.now()
 resetLive(taskMode)
 clearInterval(thinkTimer);thinkTimer=setInterval(()=>thinkNow.value=Date.now(),250)}
function stopThink(){clearInterval(thinkTimer);const s=thinkSecs.value;thinkStart.value=0;return s}
const callLabel=computed(()=>opt.taskMode?'派发子 agent':opt.smartSearch?'智能搜索 · SearXNG':'模型生成')
const modeLabel=computed(()=>opt.taskMode?'工作流任务':'讨论项目')
const canSend=computed(()=>!busy.value&&(input.value.trim()||pending.value.some(p=>p.id||p.localUrl))
 &&!pending.value.some(p=>p.progress<100&&!p.error))
/* ---- 历史对话会话（本地存储，后端无历史接口） ----
   pa-chat-sessions-v1: {activeId, sessions:[{id,title,createdAt,updatedAt,msgs,opt}]}
   旧单会话 pa-chat-v1 首次打开自动迁移为一条历史。 */
const sessions=ref([]),activeId=ref('')
const railOpen=ref(false);let railTimer
function railEnter(){clearTimeout(railTimer);railOpen.value=true}
function railLeave(){clearTimeout(railTimer);railTimer=setTimeout(()=>railOpen.value=false,200)}
const uid=()=>'c'+Date.now().toString(36)+Math.random().toString(36).slice(2,6)
function titleOf(list){const u=(list||[]).find(m=>m.who==='user'&&m.text?.trim())
 if(!u)return'新对话'
 const s=u.text.trim().replace(/\s+/g,' ')
 return s.length>26?s.slice(0,26)+'…':s}
const blankSession=()=>({id:uid(),title:'新对话',createdAt:Date.now(),updatedAt:Date.now(),
 msgs:[{...GREETING}],opt:null})
const sortedSessions=computed(()=>[...sessions.value].sort((a,b)=>b.updatedAt-a.updatedAt))
const userCount=s=>(s.msgs||[]).filter(m=>m.who==='user').length
function relTime(ts){if(!ts)return''
 const d=new Date(ts),now=new Date(),hm=d.toLocaleTimeString([],{hour:'2-digit',minute:'2-digit'})
 if(d.toDateString()===now.toDateString())return'今天 '+hm
 const y=new Date(now);y.setDate(now.getDate()-1)
 if(d.toDateString()===y.toDateString())return'昨天 '+hm
 return(d.getMonth()+1)+'月'+d.getDate()+'日'}
function syncActive(){const s=sessions.value.find(x=>x.id===activeId.value);if(!s)return
 const next=msgs.value.slice(-60)
 const changed=next.length!==(s.msgs||[]).length||
  next[next.length-1]?.text!==(s.msgs||[])[(s.msgs||[]).length-1]?.text
 s.msgs=next;s.opt={...opt}
 if(!s.title||s.title==='新对话')s.title=titleOf(next)
 if(changed)s.updatedAt=Date.now()}
function save(){syncActive();if(props.demo)return
 const sorted=[...sessions.value].sort((a,b)=>b.updatedAt-a.updatedAt).slice(0,50)
 try{localStorage.setItem('pa-chat-sessions-v1',
  JSON.stringify({activeId:activeId.value,sessions:sorted}))}
 catch(e){try{localStorage.setItem('pa-chat-sessions-v1',JSON.stringify(
   {activeId:activeId.value,sessions:sorted.slice(0,20)
    .map(s=>({...s,msgs:(s.msgs||[]).slice(-30)}))}))}catch(_){}}}
function applySession(s){msgs.value=s.msgs?.length?s.msgs:[{...GREETING}]
 if(s.opt)Object.assign(opt,s.opt)
 pending.value=[];quoted.value=null;input.value='';scrollBottom()
 nextTick(()=>ta.value?.focus())}
function demoSeed(){const now=Date.now(),mk=(title,mins,ms)=>({id:uid(),title,
  createdAt:now-mins*60000,updatedAt:now-mins*60000,msgs:ms,opt:null})
 sessions.value=[
  mk('Lever 画布节点编排讨论',12,[{...GREETING},
   {who:'user',text:'画布节点编排先聊聊：主 agent 派子 agent 时怎么拆？'},
   {who:'agent',reasoning:'先看目标能否拆成串行链：每步输入输出明确、子 agent 上下文隔离、结论回主对话拍板。风险在并行依赖，串行租约下先排关键路径。',
    thinkMs:12000,callLabel:'模型生成',
    text:'先按目标拆成可串行的节点链，每个子 agent 只拿自己的上下文，结论回主对话拍板。'}]),
  mk('本地模型串行租约怎么排',180,[{...GREETING},
   {who:'user',text:'本地模型只有一个，串行租约怎么排队才不堵？'},
   {who:'agent',text:'单租约串行：审批挂起不占租约，队列按优先级进，超时释放。'}]),
  mk('审批中心 fail-closed 规则',1500,[{...GREETING},
   {who:'user',text:'审批过期了还能批吗？'},
   {who:'agent',text:'不能。过期即 fail-closed，拒绝必须写原因并记入历史。'}]),
  mk('新对话',2880,[{...GREETING}])]
 activeId.value=sessions.value[0].id;applySession(sessions.value[0])}
function restore(){
 if(props.demo)return demoSeed()
 try{const d=JSON.parse(localStorage.getItem('pa-chat-sessions-v1')||'null')
  if(d?.sessions?.length){sessions.value=d.sessions
   const cur=d.sessions.find(s=>s.id===d.activeId)||
    [...d.sessions].sort((a,b)=>b.updatedAt-a.updatedAt)[0]
   activeId.value=cur.id;applySession(cur);return}}catch(e){}
 try{const old=JSON.parse(localStorage.getItem('pa-chat-v1')||'null')
  if(old?.msgs?.length){const s={...blankSession(),msgs:old.msgs,opt:old.opt||null}
   s.title=titleOf(old.msgs);sessions.value=[s];activeId.value=s.id
   applySession(s);save();return}}catch(e){}
 const s=blankSession();sessions.value=[s];activeId.value=s.id;applySession(s)}
function switchSession(id){if(id===activeId.value)return
 if(busy.value)return emit('toast','正在生成回复，等这条完成再切换对话')
 save();const s=sessions.value.find(x=>x.id===id);if(!s)return
 activeId.value=id;applySession(s);save();resumePendingTask()}
function delSession(s){if(busy.value)return emit('toast','正在生成回复，等这条完成再删除')
 if(!confirm('删除对话「'+s.title+'」？本地历史里也会移除。'))return
 sessions.value=sessions.value.filter(x=>x.id!==s.id)
 if(!sessions.value.length){const b=blankSession();sessions.value=[b]
  activeId.value=b.id;applySession(b)}
 else if(s.id===activeId.value){const cur=sortedSessions.value[0]
  activeId.value=cur.id;applySession(cur)}
 save();resumePendingTask()}
async function loadMeta(){if(props.demo){meta.model=props.modelName||'qwen4-35B-A3B-Uncensored'
  meta.workspaces=[{id:'workspace',label:'工作区',path:'/home/user/lever/workspace'}];stats.tps=62;stats.ctxUsed=12400;stats.estimated=false
  opt.workspace=meta.workspaces[0].path;return}
 const r=await api('/api/chat/meta')
 if(r.ok&&r.data){meta.model=r.data.model||''
  meta.workspaces=r.data.workspaces||[]
  meta.searchEnabled=!!r.data.search?.enabled
  meta.searchMode=r.data.search?.mode||'off';if(r.data.context_window)stats.ctxWindow=r.data.context_window
  if(!opt.workspace&&meta.workspaces[0])opt.workspace=meta.workspaces[0].path
  const w=meta.workspaces.find(w=>w.path===opt.workspace)
  if(w)opt.workspaceLabel=w.label}}
onMounted(async()=>{restore();resumePendingTask();await loadMeta();scrollBottom();ta.value?.focus()})
function scrollBottom(){nextTick(()=>{const el=scrollBox.value;if(el)el.scrollTop=el.scrollHeight})}
function fmtSize(n){if(n==null)return'';if(n<1024)return n+' B'
 if(n<1048576)return (n/1024).toFixed(1)+' KB'
 if(n<1073741824)return (n/1048576).toFixed(1)+' MB'
 return (n/1073741824).toFixed(2)+' GB'}
function kindOf(f){if(f.type.startsWith('image/'))return'image'
 if(f.type.startsWith('video/'))return'video'
 if(f.type.startsWith('audio/'))return'audio';return'file'}
/* ---- attachments: drag/drop, picker, paste ---- */
function addFiles(list){[...list].forEach(f=>{
 const item=reactive({key:Date.now()+'-'+Math.random().toString(36).slice(2,7),
  name:f.name,size:f.size,kind:kindOf(f),mime:f.type,progress:0,error:'',
  id:'',path:'',url:'',localUrl:''})
 pending.value.push(item)
 if(props.demo){item.localUrl=URL.createObjectURL(f);item.url=item.localUrl
  item.path='(演示) '+f.name;item.progress=100;return}
 const fd=new FormData();fd.append('file',f)
 const xhr=new XMLHttpRequest()
 xhr.open('POST','/api/chat/upload')
 xhr.upload.onprogress=e=>{if(e.lengthComputable)item.progress=Math.round(e.loaded/e.total*100)}
 xhr.onload=()=>{let d=null;try{d=JSON.parse(xhr.responseText)}catch(e){}
  if(xhr.status>=200&&xhr.status<300&&d?.attachment){
   Object.assign(item,d.attachment);item.progress=100}
  else{item.error=d?.error?.message||('上传失败 '+xhr.status);emit('toast',item.error)}}
 xhr.onerror=()=>{item.error='上传失败（网络）';emit('toast',item.error)}
 xhr.send(fd)})}
function onDrop(e){dragging.value=false;if(e.dataTransfer?.files?.length)addFiles(e.dataTransfer.files)}
function onPaste(e){const files=[...(e.clipboardData?.files||[])]
 if(files.length){e.preventDefault();addFiles(files)}}
function removePending(p){pending.value=pending.value.filter(x=>x!==p)
 if(p.localUrl)URL.revokeObjectURL(p.localUrl)}
/* ---- composer controls ---- */
function pickWorkspace(e){const v=e.target.value
 if(v==='__custom'){const p=prompt('输入工作区绝对路径',opt.workspace||'')
  if(p&&p.trim()){opt.workspace=p.trim();opt.workspaceLabel='自定义'}
  e.target.value=opt.workspace;save();return}
 opt.workspace=v
 opt.workspaceLabel=meta.workspaces.find(w=>w.path===v)?.label||'自定义';save()}
function toggleSearch(){if(!meta.searchEnabled&&!props.demo)
  return emit('toast','智能搜索未启用：config [search] mode=local|vps 并部署 SearXNG 后可用')
 opt.smartSearch=!opt.smartSearch;save()}
function newChat(){if(busy.value)return emit('toast','正在生成回复，等这条完成再开新对话')
 if(!msgs.value.some(m=>m.who==='user')){nextTick(()=>ta.value?.focus());return}
 save();const s=blankSession();sessions.value.unshift(s)
 activeId.value=s.id;applySession(s);save()}
/* ---- send ---- */
/* 错误消息 / 任务通知类消息只给人看，不进模型历史（旧数据靠文案前缀识别）。 */
const isErrorMsg=m=>!!m&&(m.error||(m.who!=='user'&&/^(出错了：|请求失败：)/.test(m.text||'')))
const isDispatchMsg=m=>!!m?.taskId&&(m.taskDispatch||/^已建任务 /.test(m.text||''))
const isTaskNotice=m=>!!m&&(m.taskDispatch||m.taskNotice||isDispatchMsg(m)||
 /^任务等你审批/.test(m.text||''))
function history(list){return (list||msgs.value)
 .filter(m=>!m.system&&!isErrorMsg(m)&&!isTaskNotice(m)).slice(-40).map(m=>({
 role:m.who==='user'?'user':'assistant',
 content:(m.quote?('> '+m.quote.text.replace(/\n/g,'\n> ')+'\n\n'):'')+m.text,
 attachments:(m.attachments||[]).filter(a=>a.id).map(a=>({id:a.id}))}))}
/* ---- 任务轮询：持续到终态，失败退避重试不放弃 ----
   绑定派发时的 sessionId：中途切会话，结论仍回原会话，不串话。
   终态时派发消息与结论消息都标 taskDone 并 save，结论只回一次；
   waiting_approval 只提示一次（提示消息带 taskNotice，刷新后也不重复）。 */
const polling=new Set();let alive=true
onUnmounted(()=>{alive=false})
const sleep=ms=>new Promise(r=>setTimeout(r,ms))
function sessionMsgs(sessionId){if(sessionId===activeId.value)return msgs.value
 return sessions.value.find(x=>x.id===sessionId)?.msgs||null}
function appendMsg(sessionId,msg){
 if(sessionId===activeId.value){msgs.value.push(msg);return true}
 const s=sessions.value.find(x=>x.id===sessionId);if(!s)return false
 s.msgs=[...(s.msgs||[]),msg].slice(-60);s.updatedAt=Date.now();return true}
function notifyApprovalOnce(id,sessionId){const list=sessionMsgs(sessionId);if(!list)return
 if(list.some(m=>m.taskId===id&&(m.taskNotice||/^任务等你审批/.test(m.text||''))))return
 if(appendMsg(sessionId,{who:'agent',taskId:id,taskNotice:true,
  text:'任务等你审批，去审批中心看一眼，批完结论回这里。'})){
  save();if(sessionId===activeId.value)scrollBottom()}}
function finishTask(id,sessionId,r,st){const list=sessionMsgs(sessionId);if(!list)return
 const concluded=list.some(m=>m.taskId===id&&!isDispatchMsg(m)&&!m.taskNotice)
 list.forEach(m=>{if(m.taskId===id&&isDispatchMsg(m))m.taskDone=true})
 if(!concluded)appendMsg(sessionId,{who:'agent',taskId:id,taskDone:true,
  text:r.data?.result?.summary||r.data?.task?.action||st})
 save();if(sessionId===activeId.value)scrollBottom();emit('refresh')}
async function pollTask(id,sessionId=activeId.value,immediate=false){
 if(!id||props.demo)return
 const key=sessionId+':'+id;if(polling.has(key))return;polling.add(key)
 let fails=0,wait=immediate?0:3000
 try{while(alive){
  if(wait)await sleep(wait)
  if(!alive||!sessionMsgs(sessionId))return
  let r=null;try{r=await api('/api/tasks/'+encodeURIComponent(id))}catch(e){}
  if(!alive)return
  const st=r?.ok?r.data?.task?.status:null
  if(!st){fails++;wait=Math.min(3000*2**(fails-1),30000);continue}
  fails=0;wait=3000
  {const list=sessionMsgs(sessionId),m=list?.find(x=>x.taskId===id&&isDispatchMsg(x))
   if(m){const ev=(r.data?.events||[])[0]
    m.taskStatus=st;m.taskAction=r.data?.task?.action||''
    m.taskEvent=ev?(ev.kind+(ev.detail?'：'+ev.detail:'')):''
    m.taskElapsed=r.data?.task?.elapsed||'';save()}}
  if(st==='waiting_approval'){notifyApprovalOnce(id,sessionId);continue}
  if(['completed','succeeded','failed','cancelled','unknown'].includes(st)){
   finishTask(id,sessionId,r,st);return}
 }}finally{polling.delete(key)}}
/* 挂载/切会话后恢复轮询：最后一条未完成（无 taskDone 且无结论）的派发。
   旧数据已有结论但没标 taskDone 的，顺手补标，避免重复回结论。 */
function resumePendingTask(){if(props.demo)return
 const list=msgs.value;let cand=null,dirty=false
 for(let i=list.length-1;i>=0;i--){const m=list[i]
  if(!isDispatchMsg(m)||m.taskDone)continue
  if(list.some(x=>x.taskId===m.taskId&&!isDispatchMsg(x)&&!x.taskNotice)){
   m.taskDone=true;dirty=true;continue}
  cand=m;break}
 if(dirty)save()
 if(cand)pollTask(cand.taskId,activeId.value,true)}
async function copyText(txt,ok='已复制'){try{await navigator.clipboard.writeText(txt)}
 catch(e){const ta2=document.createElement('textarea');ta2.value=txt;document.body.appendChild(ta2)
  ta2.select();document.execCommand('copy');ta2.remove()}
 emit('toast',ok)}
function onMsgsClick(e){const b=e.target.closest('.codecopy');if(!b)return
 const code=b.closest('.codeblock')?.querySelector('code')?.innerText||''
 copyText(code,'代码已复制');b.textContent='已复制';setTimeout(()=>b.textContent='复制',1500)}
function quoteMsg(m){quoted.value={who:m.who,text:m.text};nextTick(()=>ta.value?.focus())}
/* 真正发一条（send 与报错重试共用）：histList 默认当前全部消息，
   重试时传到被重试那条用户消息为止，避免把后面的对话也塞进历史。 */
/* 讨论模式走 SSE：逐事件更新 live 状态（阶段/reasoning/回答/工具），
   done 事件即最终结果，形状与旧 JSON 响应一致。 */
async function streamChat(payload){
 const resp=await fetch('/api/chat',{method:'POST',
  headers:{'Content-Type':'application/json',Accept:'text/event-stream'},
  body:JSON.stringify(payload)})
 const ct=resp.headers.get('content-type')||''
 if(!resp.ok||!ct.includes('text/event-stream')||!resp.body){
  let data=null;try{data=await resp.json()}catch(e){}
  return{ok:resp.ok,status:resp.status,data}}
 const reader=resp.body.getReader(),dec=new TextDecoder()
 let buf='',done=null,err=null
 for(;;){const{done:fin,value}=await reader.read();if(fin)break
  buf+=dec.decode(value,{stream:true})
  let i;while((i=buf.indexOf('\n\n'))>=0){const block=buf.slice(0,i);buf=buf.slice(i+2)
   for(const line of block.split('\n')){if(!line.startsWith('data:'))continue
    let ev=null;try{ev=JSON.parse(line.slice(5).trim())}catch(e){continue}
    if(ev.type==='done')done=ev
    else if(ev.type==='error')err=ev
    else onLiveEvent(ev)}}}
 if(err)return{ok:false,status:502,data:err}
 if(done)return{ok:true,status:200,data:done}
 return{ok:false,status:502,data:{error:{message:'流式响应中断，未收到完成事件'}}}}
async function dispatchSend(rawText,q,atts,taskMode,histList,idemKey){
 const text=q?('> '+q.text.replace(/\n/g,'\n> ')+'\n\n'+rawText):rawText
 if(props.demo){busy.value=true;startThink(taskMode)
  setTimeout(()=>{busy.value=false;const secs=stopThink()
   applyUsage(null,120,700)
   msgs.value.push({who:'agent',thinkMs:secs*1000,
    callLabel:taskMode?'派发子 agent':opt.smartSearch?'智能搜索 · SearXNG':'模型生成',
    reasoning:opt.deepThink?'演示思考：先确认目标、约束与风险，再给结论。':'',
    text:taskMode?'演示：已建工作流任务串行派发，结论会回这里（任务中心可看进度）。'
     :'演示讨论：这条只进对话框、不建任务。咱们可以先把方案聊透、拍板，再打开任务模式执行。'
      +(atts.length?' 附件路径已收到：'+atts.map(a=>a.path).join('、'):'')})
   save();scrollBottom()},700);return}
 busy.value=true;startThink(taskMode);const sendStart=Date.now()
 try{
  const payload={mode:taskMode?'task':'discuss',task_mode:taskMode,text,
   messages:history(histList),attachments:atts.filter(a=>a.id).map(a=>({id:a.id})),
   thinking:opt.thinking,deep_think:opt.deepThink,
   smart_search:opt.smartSearch,workspace:opt.workspace,idempotency_key:idemKey||''}
  const r=taskMode
   ?await api('/api/chat',{method:'POST',body:JSON.stringify(payload)})
   :await streamChat(payload)
  if(!r.ok){msgs.value.push({who:'agent',error:true,
   text:'出错了：'+(r.data?.error?.message||('HTTP '+r.status))})}
  else if(taskMode){
   msgs.value.push({who:'agent',thinkMs:(Date.now()-sendStart),callLabel:'派发子 agent',
    text:'已建任务 '+(r.data?.id||'')+'，串行排队中…结论回这里，任务中心可看进度。',
    taskId:r.data?.id,taskDispatch:true})
   emit('refresh');if(r.data?.id)pollTask(r.data.id,activeId.value)}
  else{applyUsage(r.data?.usage,(r.data?.reply||'').length+(r.data?.reasoning||'').length,Date.now()-sendStart)
   msgs.value.push({who:'agent',text:r.data?.reply||'（模型无回复）',
    thinkMs:r.data?.usage?.duration_ms||(Date.now()-sendStart),
    callLabel:opt.smartSearch?'智能搜索 · SearXNG':'模型生成',
    reasoning:r.data?.reasoning||'',searchNote:r.data?.search_note||'',
    thinkOpen:false,
    reasoningNote:(!r.data?.reasoning&&opt.deepThink)
     ?'服务端未返回 reasoning_content（模型可能把思考并入正文，或该端点不暴露思考流）':''})}
 }catch(e){msgs.value.push({who:'agent',error:true,text:'请求失败：'+e.message})}
 busy.value=false;stopThink();estimateCtx();save();scrollBottom()}
async function send(){if(!canSend.value)return
 const rawText=input.value.trim()
 const atts=pending.value.filter(p=>p.id||p.localUrl)
  .map(p=>({id:p.id,name:p.name,path:p.path,url:p.url,mime:p.mime,kind:p.kind,size:p.size}))
 const q=quoted.value,taskMode=opt.taskMode
 input.value='';pending.value=[];quoted.value=null;autoGrow()
 const idemKey='chat-'+Date.now().toString(36)+'-'+Math.random().toString(36).slice(2,10)
 msgs.value.push({who:'user',text:rawText,quote:q,attachments:atts,idemKey,
  sendMode:taskMode?'task':'discuss'});save();scrollBottom()
 await dispatchSend(rawText,q,atts,taskMode,null,idemKey)}
/* 报错重试：重发这条错误之前最近一条用户消息（附件 id/引用/当时模式都保留），
   不重复堆用户消息，错误消息本身移除；再失败会生成新的带重试按钮的错误消息。
   输入框里的草稿与待发附件不动。 */
function hasPrevUser(i){for(let j=i-1;j>=0;j--)if(msgs.value[j].who==='user')return true
 return false}
async function retryMsg(i){if(busy.value)return emit('toast','正在生成回复，等这条完成再重试')
 let j=-1;for(let k=i-1;k>=0;k--)if(msgs.value[k].who==='user'){j=k;break}
 if(j<0)return emit('toast','找不到可重试的上一条提问')
 const u=msgs.value[j]
 const taskMode=u.sendMode?u.sendMode==='task':opt.taskMode
 msgs.value.splice(i,1);save();scrollBottom()
 if(!u.idemKey)u.idemKey='chat-'+Date.now().toString(36)+'-'+Math.random().toString(36).slice(2,10)
 await dispatchSend(u.text||'',u.quote||null,u.attachments||[],taskMode,
  msgs.value.slice(0,j+1),u.idemKey)}
function onKey(e){if(e.key==='Enter'&&!e.shiftKey&&!e.isComposing){e.preventDefault();send()}}
function autoGrow(){nextTick(()=>{const el=ta.value;if(!el)return
 el.style.height='auto';el.style.height=Math.min(el.scrollHeight,180)+'px'})}
</script>
<template>
<div class="chatwrap" @dragover.prevent="dragging=true" @dragleave="dragging=false" @drop.prevent="onDrop">
 <div v-if="dragging" class="dropmask">松开上传图片 / 视频 / 文件</div>
 <Teleport to="body">
 <aside class="histrail" :class="{open:railOpen}" aria-label="历史对话"
  @mouseenter="railEnter" @mouseleave="railLeave" @focusin="railEnter" @focusout="railLeave">
  <button class="histhead" title="历史对话" @click="railOpen=!railOpen">
   <span class="histicon"><svg viewBox="0 0 24 24"><path d="M3.5 12a8.5 8.5 0 1 1 2.5 6M3.5 12H7M3.5 12l-.5-3.5M12 7.5V12l3 2"/></svg></span>
   <span class="histlabel">历史对话</span>
   <span class="histcount num">{{sessions.length}}</span>
  </button>
  <div class="histlist">
   <button v-for="s in sortedSessions" :key="s.id" class="histitem"
    :class="{on:s.id===activeId}" :title="s.title" @click="switchSession(s.id)">
    <span class="histdot">{{s.title.slice(0,1)}}</span>
    <span class="histmeta"><b>{{s.title}}</b>
     <small>{{relTime(s.updatedAt)}} · {{userCount(s)}} 条提问</small></span>
    <span class="histdel" title="删除这条对话" @click.stop="delSession(s)">×</span>
   </button>
   <p v-if="!sessions.length" class="histempty">暂无历史对话</p>
  </div>
  <button class="histnew" title="新建对话" @click="newChat">
   <span class="histnewicon"><svg viewBox="0 0 24 24"><path d="M12 5v14M5 12h14"/></svg></span>
   <span class="histlabel">新建对话</span>
  </button>
 </aside>
 </Teleport>
 <div class="msgs" ref="scrollBox" @click="onMsgsClick">
  <div v-for="(m,i) in msgs" :key="i" class="msg" :class="m.who">
   <div v-if="m.reasoning||m.reasoningNote" class="reasoning">
    <button class="thinkhead" :title="m.thinkOpen?'收起思考输出':'展开思考输出'"
     @click="m.thinkOpen=!m.thinkOpen">
     <span>已思考{{m.thinkMs?'（用时 '+fmtSecs(Math.round(m.thinkMs/1000))+'）':''}}{{m.reasoning?' · '+m.reasoning.length+' 字':''}}</span>
     <span class="chev" :class="{open:m.thinkOpen}">›</span>
     <span v-if="!m.thinkOpen&&m.callLabel" class="calltag">{{m.callLabel}}</span>
    </button>
    <div v-if="m.thinkOpen" class="thinkbody">{{m.reasoning||m.reasoningNote}}</div></div>
   <div v-if="m.attachments?.length" class="attrow">
    <template v-for="a in m.attachments" :key="a.id||a.name">
     <img v-if="a.kind==='image'" class="attimg" :src="a.url" :alt="a.name" :title="a.path">
     <video v-else-if="a.kind==='video'" class="attvid" :src="a.url" controls preload="metadata" :title="a.path"></video>
     <span v-else class="attchip" :title="a.path">{{a.kind==='audio'?'♪':'▣'}} {{a.name}} · {{fmtSize(a.size)}}</span>
    </template></div>
   <div v-if="m.quote" class="quotebar">引用{{m.quote.who==='user'?'自己':'主 agent'}}：{{m.quote.text.slice(0,120)}}{{m.quote.text.length>120?'…':''}}</div>
   <div class="bubble md" :class="{err:isErrorMsg(m)}" v-html="renderMd(m.text)"></div>
   <div v-if="isErrorMsg(m)&&hasPrevUser(i)" class="retryrow">
    <button class="retrybtn" :disabled="busy" title="重发上一条提问（含附件）"
     @click="retryMsg(i)">重试</button>
    <span class="msgnote">重发上一条提问（含附件）</span></div>
   <div class="msgactions">
    <button title="复制这条消息" @click="copyText(m.text)">复制</button>
    <button title="引用这条消息回复" @click="quoteMsg(m)">引用</button>
   </div>
   <div v-if="m.searchNote" class="msgnote">{{m.searchNote}}</div>
   <div v-if="m.taskId" class="msgnote">任务 {{m.taskId}}<span v-if="m.taskStatus&&!m.taskDone"> · {{m.taskAction||m.taskStatus}}{{m.taskElapsed&&m.taskElapsed!=='—'?' · 已运行 '+m.taskElapsed:''}}{{m.taskEvent?' · 最近事件 '+m.taskEvent:''}}</span></div>
  </div>
  <div v-if="busy" class="msg agent">
   <div class="reasoning live">
    <button class="thinkhead" :title="live.open?'收起思考输出':'展开思考输出'"
     @click="live.open=!live.open">
     <span>{{liveLabel}}{{thinkSecs?'（'+fmtSecs(thinkSecs)+'）':''}}</span>
     <span class="chev" :class="{open:live.open}">›</span>
     <span class="calltag">{{callLabel}}</span></button>
    <div v-if="liveDetail" class="livedetail num">{{liveDetail}}</div>
    <div v-if="live.open&&live.reasoning" class="thinkbody livebody">{{live.reasoning.slice(-4000)}}</div>
    <div v-else-if="live.open&&!live.taskMode&&opt.deepThink&&live.phase==='thinking'"
     class="thinkbody">已检测到思考流，等待 reasoning 文本…</div>
   </div>
   <div v-if="live.text" class="bubble livetext">{{live.text}}</div>
   <div v-else class="bubble typing"><i></i><i></i><i></i></div></div>
 </div>

 <div class="composer">
  <div v-if="pending.length" class="tray">
   <div v-for="p in pending" :key="p.key" class="trayitem" :class="{err:p.error}">
    <img v-if="p.kind==='image'&&(p.url||p.localUrl)" :src="p.url||p.localUrl" alt="">
    <span v-else class="trayicon">{{p.kind==='video'?'▶':p.kind==='audio'?'♪':'▣'}}</span>
    <span class="traymeta"><b>{{p.name}}</b>
     <small>{{p.error||(p.progress<100?('上传中 '+p.progress+'%'):fmtSize(p.size)+' · 已传地址')}}</small></span>
    <button class="trayx" title="移除" @click="removePending(p)">×</button>
   </div>
  </div>
  <div v-if="quoted" class="quotebar comp">引用{{quoted.who==='user'?'自己':'主 agent'}}：{{quoted.text.slice(0,100)}}{{quoted.text.length>100?'…':''}}
   <button class="trayx" title="取消引用" @click="quoted=null">×</button></div>
  <textarea ref="ta" v-model="input" rows="1" @keydown="onKey" @input="autoGrow" @paste="onPaste"
   :placeholder="opt.taskMode?'说目标，发送即建工作流任务…':'和模型讨论项目、拍板方案…（拖放/粘贴图片、视频、文件）'"></textarea>
  <div class="comprow">
   <button class="capsule" :class="{on:opt.deepThink}" @click="opt.deepThink=!opt.deepThink;save()"
    title="深度思考开关">◐ 深度思考</button>
   <select v-if="opt.deepThink" class="capsule sel" v-model="opt.thinking" @change="save()" title="思考档位">
    <option v-for="[v,label] in LEVELS" :key="v" :value="v">{{label}}</option></select>
   <button class="capsule" :class="{on:opt.smartSearch,off:!meta.searchEnabled&&!demo}"
    @click="toggleSearch" :title="meta.searchEnabled?'智能搜索（SearXNG）':'智能搜索未启用'">◎ 智能搜索</button>
   <button class="capsule task" :class="{on:opt.taskMode}" @click="opt.taskMode=!opt.taskMode;save()"
    title="开=发送即建工作流任务；关=只讨论项目">⚙ 任务模式{{opt.taskMode?'开':'关'}}</button>
   <div class="sp"></div>
   <span class="statstag num" :title="stats.estimated?'上下文为估算值，回复后按模型 usage 校准':'按模型 usage 实测'">
    ⚡ {{stats.tps||'—'}} tok/s · 上下文 {{ctxLabel}}{{stats.estimated?'（估算）':''}}</span>
   <input ref="fileInput" type="file" multiple hidden
    accept="image/*,video/*,audio/*,.pdf,.txt,.md,.json,.csv,.zip,.log"
    @change="addFiles($event.target.files);$event.target.value=''">
   <button class="roundbtn" title="上传图片/视频/文件" @click="fileInput.click()">
    <svg viewBox="0 0 24 24"><path d="M21 12.5l-8.5 8.5a5.5 5.5 0 01-7.8-7.8L13 5a3.7 3.7 0 015.2 5.2l-8.2 8.2a1.85 1.85 0 01-2.6-2.6L14 9.2"/></svg></button>
   <button class="roundbtn send" :disabled="!canSend" title="发送（Enter）" @click="send">
    <svg viewBox="0 0 24 24"><path d="M12 19V5M5 12l7-7 7 7"/></svg></button>
  </div>
 </div>
 <div class="compfoot">
  <select class="footsel" :value="opt.workspace" @change="pickWorkspace" title="工作区">
   <option v-for="w in meta.workspaces" :key="w.id" :value="w.path">{{w.label}} · {{w.path}}</option>
   <option v-if="opt.workspace&&!meta.workspaces.some(w=>w.path===opt.workspace)"
    :value="opt.workspace">{{opt.workspaceLabel}} · {{opt.workspace}}</option>
   <option value="__custom">自定义路径…</option></select>
  <select class="footsel" :value="opt.taskMode?'task':'discuss'"
   @change="opt.taskMode=$event.target.value==='task';save()" title="模式">
   <option value="discuss">讨论项目</option><option value="task">工作流任务</option></select>
  <span class="modeltag num">{{modelLabel}} · {{opt.deepThink?opt.thinking:'思考关'}} · {{modeLabel}}</span>
  <div class="sp"></div>
  <button class="newchat" @click="newChat">新对话</button>
  <span class="hint">Enter 发送 · Shift+Enter 换行</span>
 </div>
</div>
</template>
<style scoped>
.chatwrap{position:relative;max-width:840px;margin:0 auto;display:flex;flex-direction:column;
 height:100%;min-height:0;padding:4px 2px 0}
.dropmask{position:absolute;inset:0;z-index:5;display:grid;place-items:center;border:2px dashed var(--accent);
 border-radius:24px;background:color-mix(in srgb,var(--accent) 10%,transparent);font-weight:700;
 color:var(--accent);pointer-events:none}
.msgs{flex:1;overflow:auto;padding:10px 6px 18px;display:flex;flex-direction:column;gap:16px}
.msg{max-width:88%;display:flex;flex-direction:column;gap:6px}
.msg.user{align-self:flex-end;align-items:flex-end}
.msg.agent{align-self:flex-start;align-items:flex-start;width:100%}
.bubble{white-space:pre-wrap;word-break:break-word;line-height:1.65}
.msg.user .bubble{background:var(--surface2);border-radius:22px;padding:10px 16px}
.msg.agent .bubble{padding:2px 4px}
.reasoning{font-size:12.5px;color:var(--muted);background:var(--surface2);border-radius:14px;
 padding:8px 12px;max-width:100%}
.thinkhead{display:flex;align-items:center;gap:6px;border:0;background:transparent;
 color:var(--muted);font-weight:650;font-size:12.5px;padding:2px 0;text-align:left}
.thinkhead .chev{display:inline-block;transition:transform .35s var(--spring);font-size:15px;line-height:1}
.thinkhead .chev.open{transform:rotate(90deg)}
.calltag{margin-left:8px;font-weight:600;color:var(--accent);background:color-mix(in srgb,var(--accent) 10%,transparent);
 border-radius:999px;padding:1px 9px;font-size:11.5px;white-space:nowrap}
.thinkbody{white-space:pre-wrap;margin-top:6px;max-height:240px;overflow:auto}
.livedetail{font-size:11.5px;color:var(--muted);margin-top:2px}
.livebody{max-height:200px}
.livetext{white-space:pre-wrap}
.reasoning.live .thinkhead{cursor:pointer}
.statstag{font-size:12px;color:var(--muted);white-space:nowrap}
.msgnote{font-size:12px;color:var(--muted)}
.msg.agent .bubble.err{color:var(--err)}
.retryrow{display:flex;align-items:center;gap:8px}
.retrybtn{border:1px solid color-mix(in srgb,var(--err) 45%,transparent);background:var(--surface);
 color:var(--err);border-radius:999px;padding:4px 18px;font-size:13px;font-weight:650;cursor:pointer}
.retrybtn:hover:not(:disabled){background:color-mix(in srgb,var(--err) 10%,transparent)}
.retrybtn:disabled{opacity:.5;cursor:not-allowed}
.attrow{display:flex;gap:8px;flex-wrap:wrap;justify-content:flex-end}
.msg.agent .attrow{justify-content:flex-start}
.attimg{max-width:260px;max-height:200px;border-radius:16px;border:1px solid var(--line)}
.attvid{max-width:340px;width:100%;border-radius:16px;background:#000}
.attchip{background:var(--surface2);border:1px solid var(--line);border-radius:12px;
 padding:8px 12px;font-size:12.5px;font-weight:600}
.typing{display:inline-flex;gap:5px;padding:10px 6px}
.typing i{width:7px;height:7px;border-radius:50%;background:var(--muted);animation:blink 1.2s infinite}
.typing i:nth-child(2){animation-delay:.2s}.typing i:nth-child(3){animation-delay:.4s}
@keyframes blink{0%,80%,100%{opacity:.25}40%{opacity:1}}
.composer{background:var(--surface);border:1px solid var(--line);border-radius:28px;
 box-shadow:var(--shadow);padding:14px 16px 10px}
.composer:focus-within{border-color:color-mix(in srgb,var(--accent) 55%,var(--line))}
.composer textarea{width:100%;border:0;outline:none;resize:none;background:transparent;
 font:inherit;color:var(--ink);line-height:1.55;max-height:180px;padding:2px 4px}
.tray{display:flex;gap:8px;flex-wrap:wrap;padding:0 2px 10px}
.trayitem{display:flex;align-items:center;gap:8px;background:var(--surface2);border:1px solid var(--line);
 border-radius:14px;padding:6px 8px 6px 6px;max-width:250px}
.trayitem.err{border-color:var(--err)}
.trayitem img{width:40px;height:40px;object-fit:cover;border-radius:9px}
.trayicon{width:40px;height:40px;display:grid;place-items:center;background:var(--surface);
 border-radius:9px;color:var(--muted)}
.traymeta{display:flex;flex-direction:column;min-width:0}
.traymeta b{font-size:12px;white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
.traymeta small{font-size:11px;color:var(--muted)}
.trayx{border:0;background:transparent;color:var(--muted);font-size:16px;line-height:1;padding:2px 4px}
.comprow{display:flex;align-items:center;gap:8px;flex-wrap:wrap;margin-top:6px}
.comprow .sp,.compfoot .sp{flex:1}
.capsule{border:1px solid var(--line);background:var(--surface);color:var(--muted);
 border-radius:999px;padding:6px 14px;font-size:13px;font-weight:600;transition:.15s}
.capsule:hover{color:var(--ink);border-color:var(--muted)}
.capsule.on{background:color-mix(in srgb,var(--accent) 14%,transparent);
 border-color:color-mix(in srgb,var(--accent) 45%,transparent);color:var(--accent)}
.capsule.task.on{background:color-mix(in srgb,var(--ok) 15%,transparent);
 border-color:color-mix(in srgb,var(--ok) 45%,transparent);color:var(--ok)}
.capsule.off{opacity:.55}
.capsule.sel{appearance:none;padding-right:14px;cursor:pointer}
.roundbtn{width:38px;height:38px;border-radius:50%;border:0;background:transparent;color:var(--muted);
 display:grid;place-items:center;transition:.15s}
.roundbtn svg{width:20px;height:20px;fill:none;stroke:currentColor;stroke-width:1.9;
 stroke-linecap:round;stroke-linejoin:round}
.roundbtn:hover{background:var(--surface2);color:var(--ink)}
.roundbtn.send{background:var(--accent);color:#fff}
.roundbtn.send:hover{filter:brightness(1.1);color:#fff}
.roundbtn.send:disabled{background:var(--surface2);color:var(--muted);cursor:not-allowed;filter:none}
.compfoot{display:flex;align-items:center;gap:8px;flex-wrap:wrap;padding:10px 6px 4px}
.footsel{max-width:300px;border:1px solid var(--line);background:var(--surface);color:var(--muted);
 border-radius:999px;padding:5px 12px;font-size:12.5px;font-weight:600}
.modeltag{font-size:12px;color:var(--muted)}
.newchat{border:0;background:transparent;color:var(--muted);font-size:12.5px;font-weight:650}
.newchat:hover{color:var(--ink)}
.hint{font-size:12px;color:var(--muted)}
/* ---- 左侧悬浮历史对话竖栏：收起窄 icon 列，悬浮弹簧展开 ----
   Teleport 到 body，避免父级入场动画 transform 劫持 fixed 定位；
   left = 左导航栏宽 76px + 10px 间距，贴着导航栏。 */
.histrail{--hist:#2563eb;position:fixed;left:calc(76px + 10px);top:84px;bottom:58px;z-index:25;width:54px;
 display:flex;flex-direction:column;gap:4px;padding:10px 7px;overflow:hidden;
 background:var(--glass);backdrop-filter:blur(22px) saturate(1.5);
 -webkit-backdrop-filter:blur(22px) saturate(1.5);
 border:1px solid color-mix(in srgb,var(--ink) 10%,transparent);border-radius:27px;
 box-shadow:0 2px 6px rgba(10,10,25,.06),0 14px 36px rgba(10,10,25,.13);
 transition:width .58s var(--spring),box-shadow .45s var(--ease),border-radius .58s var(--spring),background .4s var(--ease);
 animation:histIn .65s var(--spring) both}
@keyframes histIn{from{opacity:0;transform:translateX(-26px) scale(.96)}}
.histrail.open{width:252px;border-radius:24px;
 background:color-mix(in srgb,var(--surface) 88%,transparent);
 box-shadow:0 4px 10px rgba(10,10,25,.08),0 26px 60px rgba(10,10,25,.20)}
.histhead,.histnew{display:flex;align-items:center;gap:10px;flex:none;width:100%;
 border:0;background:transparent;color:var(--muted);padding:5px 4px;text-align:left}
.histicon,.histnewicon{flex:none;width:32px;height:32px;display:grid;place-items:center;
 border-radius:50%;transition:transform .55s var(--spring),background .3s,color .3s}
.histicon svg,.histnewicon svg{width:19px;height:19px;fill:none;stroke:currentColor;
 stroke-width:1.9;stroke-linecap:round;stroke-linejoin:round}
.histrail.open .histicon{transform:rotate(-24deg);color:var(--hist)}
.histlabel{flex:1;white-space:nowrap;font-weight:700;font-size:13px;color:var(--ink);
 opacity:0;transform:translateX(-10px);transition:opacity .3s var(--ease) .05s,transform .5s var(--spring) .05s}
.histrail.open .histlabel{opacity:1;transform:none}
.histcount{flex:none;white-space:nowrap;font-size:11px;font-weight:700;color:var(--muted);
 background:var(--surface2);border-radius:999px;padding:1px 8px;
 opacity:0;transform:scale(.6);transition:opacity .3s var(--ease),transform .5s var(--spring)}
.histrail.open .histcount{opacity:1;transform:none}
.histlist{flex:1;min-height:0;overflow-y:auto;overflow-x:hidden;display:flex;
 flex-direction:column;gap:3px;padding:4px 0;scrollbar-width:none}
.histlist::-webkit-scrollbar{display:none}
.histitem{position:relative;display:flex;align-items:center;gap:10px;flex:none;width:100%;
 border:0;background:transparent;color:var(--ink);text-align:left;
 padding:5px 4px;border-radius:16px;
 transition:background .3s var(--ease),transform .45s var(--spring)}
.histitem:hover{background:color-mix(in srgb,var(--ink) 6%,transparent)}
.histrail.open .histitem:hover{transform:translateX(3px)}
.histitem:active{transform:scale(.97)}
.histitem.on{background:color-mix(in srgb,var(--hist) 13%,transparent)}
.histdot{flex:none;width:32px;height:32px;display:grid;place-items:center;border-radius:50%;
 background:var(--surface2);color:var(--muted);font-size:13px;font-weight:750;
 transition:transform .55s var(--spring),background .3s,color .3s,box-shadow .35s}
.histitem:hover .histdot{transform:scale(1.12)}
.histitem.on .histdot{background:var(--hist);color:#fff;transform:scale(1.06);
 box-shadow:0 4px 14px color-mix(in srgb,var(--hist) 45%,transparent)}
.histmeta{flex:1;min-width:0;width:168px;display:flex;flex-direction:column;
 opacity:0;transform:translateX(-12px);pointer-events:none;
 transition:opacity .28s var(--ease) .04s,transform .52s var(--spring) .04s}
.histrail.open .histmeta{opacity:1;transform:none;pointer-events:auto}
.histmeta b{white-space:nowrap;overflow:hidden;text-overflow:ellipsis;
 font-size:13px;font-weight:650;line-height:1.35}
.histitem.on .histmeta b{color:var(--hist)}
.histmeta small{white-space:nowrap;font-size:11px;color:var(--muted)}
.histdel{flex:none;width:22px;height:22px;display:grid;place-items:center;border-radius:50%;
 color:var(--muted);font-size:15px;line-height:1;opacity:0;transform:scale(.6);
 transition:opacity .25s,transform .45s var(--spring),background .25s,color .25s}
.histrail.open .histitem:hover .histdel{opacity:1;transform:none}
.histdel:hover{background:color-mix(in srgb,var(--err) 14%,transparent);color:var(--err)}
.histempty{white-space:nowrap;color:var(--muted);font-size:12px;padding:8px 10px;margin:0;
 opacity:0;transition:opacity .3s}
.histrail.open .histempty{opacity:1}
.histnew{margin-top:auto;border-top:1px solid color-mix(in srgb,var(--ink) 9%,transparent);
 padding-top:11px}
.histnewicon{background:var(--hist);color:#fff;
 box-shadow:0 5px 16px color-mix(in srgb,var(--hist) 42%,transparent)}
.histnew:hover .histnewicon{transform:rotate(90deg) scale(1.1)}
.histnew:active .histnewicon{transform:rotate(90deg) scale(.94)}
.histnew .histlabel{color:var(--hist)}
:global([data-theme=dark]) .histrail{--hist:#60a5fa}
@media(max-width:820px){.histrail{left:10px;top:70px;bottom:118px}}
@media(max-width:640px){.msg{max-width:96%}.footsel{max-width:170px}.hint{display:none}
 .histrail.open{width:min(252px,78vw)}
 .attimg{max-width:min(260px,78vw)}.composer{padding:11px 12px 8px;border-radius:22px}
 .capsule{padding:5px 11px;font-size:12px}.msgs{padding:8px 2px 14px;gap:12px}
 .trayitem{max-width:min(250px,82vw)}.roundbtn{width:34px;height:34px}}
</style>
<style>
.md p{margin:.35em 0}.md p:first-child{margin-top:0}.md p:last-child{margin-bottom:0}
.md h1,.md h2,.md h3,.md h4{margin:.7em 0 .35em;line-height:1.3}
.md h1{font-size:1.35em}.md h2{font-size:1.22em}.md h3{font-size:1.1em}
.md ul,.md ol{margin:.35em 0;padding-left:1.4em}.md li{margin:.18em 0}
.md code{background:color-mix(in srgb,var(--ink) 9%,transparent);border-radius:6px;padding:.1em .38em;font-size:.92em}
.md pre{background:color-mix(in srgb,var(--ink) 8%,transparent);border-radius:12px;padding:12px 14px;overflow:auto;margin:.5em 0}
.md pre code{background:none;padding:0}
.md blockquote{margin:.5em 0;padding:.2em 0 .2em 12px;border-left:3px solid var(--accent);color:var(--muted)}
.md a{color:var(--accent);text-decoration:underline;text-underline-offset:2px}
.md hr{border:0;border-top:1px solid var(--line);margin:.8em 0}
.md .mdtable{overflow-x:auto;margin:.55em 0;border:1px solid var(--line);border-radius:12px;scrollbar-width:thin}
.md table{border-collapse:collapse;width:100%;font-size:.94em}
.md th,.md td{padding:7px 11px;border-bottom:1px solid var(--line);text-align:left;vertical-align:top;white-space:nowrap}
.md thead th{background:color-mix(in srgb,var(--ink) 6%,transparent);font-weight:700}
.md tbody tr:last-child td{border-bottom:0}
.md tbody tr{transition:background .2s}.md tbody tr:hover{background:color-mix(in srgb,var(--ink) 4%,transparent)}
.md .math-block{overflow-x:auto;padding:.4em 0;text-align:center}
.md .katex{font-size:1.05em}
</style>
<style>
.msgactions{display:flex;gap:4px;opacity:0;transition:opacity .2s}
.msg:hover .msgactions{opacity:1}
.msgactions button{border:1px solid var(--line);background:var(--surface);color:var(--muted);
 border-radius:999px;padding:2px 10px;font-size:12px;cursor:pointer}
.msgactions button:hover{color:var(--ink);filter:brightness(.96)}
.quotebar{border-left:3px solid var(--accent);background:color-mix(in srgb,var(--accent) 8%,transparent);
 border-radius:8px;padding:6px 10px;font-size:12.5px;color:var(--muted);max-width:100%}
.quotebar.comp{display:flex;align-items:center;gap:8px;margin-bottom:6px}
.md .codeblock{border:1px solid var(--line);border-radius:12px;overflow:hidden;margin:.5em 0;
 background:color-mix(in srgb,var(--ink) 6%,transparent)}
.md .codehead{display:flex;align-items:center;justify-content:space-between;padding:5px 12px;
 font-size:12px;color:var(--muted);border-bottom:1px solid var(--line)}
.md .codecopy{border:1px solid var(--line);background:var(--surface);color:var(--muted);
 border-radius:999px;padding:2px 10px;font-size:12px;cursor:pointer}
.md .codecopy:hover{color:var(--ink)}
.md .codeblock pre{margin:0;border-radius:0;background:none}
</style>
