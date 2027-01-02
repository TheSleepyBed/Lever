<!-- Chat center: discuss/task modes, Markdown+LaTeX rendering,
     collapsible deep thinking, floating history rail, attachments. -->
<script setup>
import {ref,reactive,computed,onMounted,onUnmounted,nextTick,watch,defineComponent,h} from 'vue'
import {api,apiRaw,apiUpload,normalizeApiError} from '../api.js'
import {STORAGE_KEYS,storageGetJSON,storageRemove,storageSetJSON} from '../storage.js'
import {renderMd} from '../markdown.js'
import {EN,t} from '../i18n.js'
/* StreamMd: smooth word-reveal for streaming text. The backend
   delivers deltas in bursts; a rAF catch-up reveals them at a
   steady rate (proportional to backlog) so words flow instead of
   jumping, with a blinking caret while live. Markdown renders the
   revealed prefix; final (non-live) text shows in full at once. */
const StreamMd=defineComponent({props:{text:{type:String,default:''},
 live:{type:Boolean,default:false}},
 setup(props){
  const shown=ref(props.live?0:(props.text||'').length)
  let raf=0
  const tick=()=>{
   const full=(props.text||'').length
   if(shown.value<full){
    shown.value=Math.min(full,shown.value+Math.max(2,Math.ceil((full-shown.value)/9)))
    raf=requestAnimationFrame(tick)}}
  watch(()=>props.text,(v,old)=>{
   if(!props.live){shown.value=(v||'').length;return}
   if(!old||!(v||'').startsWith(old.slice(0,Math.min(old.length,shown.value))))
    shown.value=Math.min(shown.value,(v||'').length)
   cancelAnimationFrame(raf);raf=requestAnimationFrame(tick)})
  watch(()=>props.live,v=>{if(!v){cancelAnimationFrame(raf)
   shown.value=(props.text||'').length}})
  onUnmounted(()=>cancelAnimationFrame(raf))
  return()=>{
   const full=props.text||'',part=full.slice(0,shown.value)
   return h('div',{class:'streammd'+(props.live?' live':'')},[
    h('div',{class:'md',innerHTML:renderMd(part)}),
    props.live?h('span',{class:'streamcaret','aria-hidden':'true'}):null])}}})
const props=defineProps({demo:{type:Boolean,default:false},modelName:{type:String,default:''}})
const emit=defineEmits(['toast','refresh'])
const LEVELS=[['low','low · 快速'],['medium','medium · 均衡'],['high','high · 深入'],['max','max · 极致']]
const GREETING_ZH='我是主 agent。咱们先在这里讨论、拍板；你明确要执行时我先给自然语言方案和结构化提案，你点绿色确认按钮后才派发子 agent，结论回这里。普通问答不会强行生成提案。可以拖放图片/视频/文件进来，我会拿到本机绝对路径。'
const greeting=()=>({who:'agent',text:t(GREETING_ZH)})
const msgs=ref([greeting()])
const input=ref(''),busy=ref(false),dragging=ref(false)
const pending=ref([]),quoted=ref(null) // {key,name,size,kind,url,path,id,mime,progress,error,localUrl}
const fileInput=ref(null),ta=ref(null),scrollBox=ref(null)
const opt=reactive({deepThink:true,thinking:'medium',smartSearch:false,taskMode:false,
 workspace:'',workspaceLabel:'工作区'})
const meta=reactive({model:'',workspaces:[],searchEnabled:false,searchMode:'off'})
const modelLabel=computed(()=>meta.model||props.modelName||t('未配置模型'))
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
const fmtSecs=s=>s>=60?t('{0}分{1}秒',Math.floor(s/60),s%60):t('{0}秒',s)
const thinkSecs=computed(()=>thinkStart.value?Math.max(0,Math.round((thinkNow.value-thinkStart.value)/1000)):0)
const live=reactive({phase:'',reasoning:'',text:'',tool:'',attempt:0,message:'',
 reasoningChars:0,textChars:0,phaseAt:0,lastAt:0,open:true,taskMode:false,restored:false})
/* 等待生成上限：只卡「等待」阶段（排队等租约/连接/等首 token/刷新后
   恢复的等待），思考与回答流式输出中不设上限，长思考不被误杀。 */
const WAIT_LIMIT_MS=120000
const WAITING_PHASES=['queued','connecting','waiting_first_token','searching','']
const PHASE_LABEL={queued:'等待模型空闲（串行租约）',searching:'智能搜索中',
 connecting:'连接模型',waiting_first_token:'等待模型首 token',
 thinking:'深度思考中',answering:'生成回答中',tool_call:'模型请求工具调用',
 retrying:'自动重试中'}
const phaseSecs=computed(()=>live.phaseAt?Math.max(0,Math.round((thinkNow.value-live.phaseAt)/1000)):0)
const silentSecs=computed(()=>live.lastAt?Math.max(0,Math.round((thinkNow.value-live.lastAt)/1000)):0)
const liveLabel=computed(()=>{
 if(live.restored)return t('等待模型生成（刷新恢复）')
 if(live.taskMode)return t('派发子 agent')
 let base=t(PHASE_LABEL[live.phase]||'模型生成')
 if(live.phase==='thinking'&&!opt.deepThink)base=t('模型生成中（思考已关，服务端仍在推理）')
 if(live.phase==='tool_call'&&live.tool)base=t('{0}：{1}',base,live.tool)
 if(live.phase==='retrying'&&live.attempt)base=t('{0}（第 {1} 次尝试）',base,live.attempt)
 return base})
const liveDetail=computed(()=>{
 const bits=[]
 if(live.reasoningChars)bits.push(t('思考 {0} 字',live.reasoningChars))
 if(live.textChars)bits.push(t('回答 {0} 字',live.textChars))
 if(live.phase)bits.push(t('本阶段 {0}',fmtSecs(phaseSecs.value)))
 if(silentSecs.value>=3)bits.push(t('已静默 {0}（无新 token）',fmtSecs(silentSecs.value)))
 if(live.message)bits.push(live.message)
 return bits.join(' · ')})
function resetLive(taskMode){Object.assign(live,{phase:taskMode?'':'queued',
 reasoning:'',text:'',tool:'',attempt:0,message:'',reasoningChars:0,textChars:0,
 phaseAt:Date.now(),lastAt:Date.now(),open:true,taskMode:!!taskMode,restored:false})}
/* 租约一致性：讨论模式卡在「等待模型空闲」时定期核对后端租约，
   租约已空闲（或已被本轮 chat 持有）就清掉等待提示，状态与后端一致，
   不再出现租约空闲却一直显示排队等待。连续两次确认才切换，防抖动。 */
let leaseTimer=null,leaseIdleHits=0
function stopLeaseWatch(){clearInterval(leaseTimer);leaseTimer=null;leaseIdleHits=0}
function startLeaseWatch(){stopLeaseWatch();if(props.demo)return
 leaseTimer=setInterval(async()=>{
  if(!busy.value||live.taskMode||live.phase!=='queued'){leaseIdleHits=0;return}
  if(Date.now()-live.phaseAt<4000)return
  let r=null;try{r=await api('/api/system')}catch(e){}
  if(!r?.ok)return
  const holder=r.data?.lease_detail?.holder
  const idle=holder!==undefined?!holder:(r.data?.lease==='空闲'||!r.data?.lease)
  if(idle||holder==='chat'){if(++leaseIdleHits>=2){
   live.phase='connecting';live.phaseAt=Date.now()
   live.message=t('租约已空闲，等待模型响应');leaseIdleHits=0}}
  else leaseIdleHits=0},4000)}
function onLiveEvent(ev){
 /* Heartbeats prove the connection is alive, not that the model is
    progressing: they must not refresh the wait watchdog (P1-5). */
 if(ev.type==='heartbeat')return
 live.lastAt=Date.now()
 if(ev.phase&&ev.phase!==live.phase){live.phase=ev.phase;live.phaseAt=Date.now()}
 /* Phase 4: route by kind — only content_delta touches the
    chat body; reasoning/tool/status/proposal render in their
    own channels, unknown kinds never enter the body. */
 const kind=ev.kind||({text_delta:'content_delta',reasoning_delta:'reasoning_delta',
  tool_call:'tool_call',done:'final_result',error:'error'}[ev.type]||'status')
 if(kind==='reasoning_delta'&&ev.delta)live.reasoning+=ev.delta
 if(kind==='content_delta'&&ev.delta)live.text+=ev.delta
 if(kind==='tool_call'){live.tool=ev.tool_name||live.tool}
 if(ev.reasoning_chars!=null)live.reasoningChars=ev.reasoning_chars
 if(ev.text_chars!=null)live.textChars=ev.text_chars
 if(ev.attempt)live.attempt=ev.attempt
 if(ev.message)live.message=ev.message
 scrollBottom()}
function startThink(taskMode,startedAt){thinkStart.value=startedAt||Date.now()
 thinkNow.value=Date.now();resetLive(taskMode)
 clearInterval(thinkTimer);thinkTimer=setInterval(()=>thinkNow.value=Date.now(),250)
 startLeaseWatch()}
function stopThink(){clearInterval(thinkTimer);stopLeaseWatch()
 const s=thinkSecs.value;thinkStart.value=0
 Object.assign(live,{phase:'',message:'',tool:'',attempt:0,restored:false})
 return s}
const callLabel=computed(()=>t(opt.taskMode?'派发子 agent':opt.smartSearch?'智能搜索 · SearXNG':'模型生成'))
const modeLabel=computed(()=>t(opt.taskMode?'工作模式':'讨论项目'))
const canSend=computed(()=>!busy.value&&(input.value.trim()||pending.value.some(p=>p.id||p.localUrl))
 &&!pending.value.some(p=>p.progress<100&&!p.error))
/* ---- 历史对话会话（Phase 1：后端 canonical history 为准） ----
   pa-chat-sessions-v1: {activeId, sessions:[{id,conversationId,title,createdAt,updatedAt,msgs,opt}]}
   本地存储只作缓存与旧数据迁移源：首次打开把全部旧会话幂等导入后端
   （legacy_id + 内容派生 client_id 去重，不丢不重复），之后以后端
   Conversation 为准；讨论/工作模式是同一 conversationId 的能力切换，
   不新建会话、不复制历史。后端不可达时退回本地缓存 + 旧协议发送。 */
const sessions=ref([]),activeId=ref('')
const railOpen=ref(false);let railTimer
function railEnter(){clearTimeout(railTimer);railOpen.value=true}
function railLeave(){clearTimeout(railTimer);railTimer=setTimeout(()=>railOpen.value=false,200)}
const uid=()=>'c'+Date.now().toString(36)+Math.random().toString(36).slice(2,6)
function titleOf(list){const u=(list||[]).find(m=>m.who==='user'&&m.text?.trim())
 if(!u)return'新对话'
 const s=u.text.trim().replace(/\s+/g,' ')
 return s.length>26?s.slice(0,26)+'…':s}
const blankSession=()=>({id:uid(),conversationId:'',phase:'idle',activeProposal:null,title:'新对话',createdAt:Date.now(),updatedAt:Date.now(),
 msgs:[greeting()],opt:null})
const sortedSessions=computed(()=>[...sessions.value].sort((a,b)=>b.updatedAt-a.updatedAt))
const userCount=s=>(s.msgs||[]).filter(m=>m.who==='user').length
function relTime(ts){if(!ts)return''
 const d=new Date(ts),now=new Date(),hm=d.toLocaleTimeString([],{hour:'2-digit',minute:'2-digit'})
 if(d.toDateString()===now.toDateString())return t('今天 {0}',hm)
 const y=new Date(now);y.setDate(now.getDate()-1)
 if(d.toDateString()===y.toDateString())return t('昨天 {0}',hm)
 return t('{0}月{1}日',d.getMonth()+1,d.getDate())}
/* ---- 等待生成状态持久化（刷新恢复） ----
   发送即落盘 {sessionId,startedAt,mode,idemKey,taskId}；讨论模式刷新后
   无法重接 SSE，恢复为等待态，超 2 分钟报错并给重试；任务模式凭
   taskId 继续轮询后端任务（结论/思考/正文照常回填）。完成即清除。 */
function setPending(v){if(props.demo)return
 if(v)storageSetJSON(STORAGE_KEYS.chatPending,v)
 else storageRemove(STORAGE_KEYS.chatPending)}
function getPending(){return storageGetJSON(STORAGE_KEYS.chatPending,null)}
function clearPending(idemKey){const cur=getPending()
 if(!idemKey||cur?.idemKey===idemKey)setPending(null)}
let restoreTimer=null
function syncActive(){const s=sessions.value.find(x=>x.id===activeId.value);if(!s)return
 const next=msgs.value.slice(-60)
 const changed=next.length!==(s.msgs||[]).length||
  next[next.length-1]?.text!==(s.msgs||[])[(s.msgs||[]).length-1]?.text
 s.msgs=next;s.opt={...opt}
 if(!s.title||s.title==='新对话')s.title=titleOf(next)
 if(changed)s.updatedAt=Date.now()}
function save(){syncActive();if(props.demo)return
 const sorted=[...sessions.value].sort((a,b)=>b.updatedAt-a.updatedAt).slice(0,50)
 if(!storageSetJSON(STORAGE_KEYS.chatSessions,
   {activeId:activeId.value,sessions:sorted}))
  storageSetJSON(STORAGE_KEYS.chatSessions,
   {activeId:activeId.value,sessions:sorted.slice(0,20)
    .map(s=>({...s,msgs:(s.msgs||[]).slice(-30)}))})}
function applySession(s){msgs.value=s.msgs?.length?s.msgs:[greeting()]
 if(s.opt)Object.assign(opt,s.opt)
 pending.value=[];quoted.value=null;input.value='';scrollBottom()
 nextTick(()=>ta.value?.focus())}
function demoSeed(){const now=Date.now(),mk=(title,mins,ms)=>({id:uid(),title,
  createdAt:now-mins*60000,updatedAt:now-mins*60000,msgs:ms,opt:null})
 sessions.value=[
  mk('Lever 画布节点编排讨论',12,[greeting(),
   {who:'user',text:'画布节点编排先聊聊：主 agent 派子 agent 时怎么拆？'},
   {who:'agent',reasoning:'先看目标能否拆成串行链：每步输入输出明确、子 agent 上下文隔离、结论回主对话拍板。风险在并行依赖，串行租约下先排关键路径。',
    thinkMs:12000,callLabel:'模型生成',
    text:'先按目标拆成可串行的节点链，每个子 agent 只拿自己的上下文，结论回主对话拍板。'}]),
  mk('本地模型串行租约怎么排',180,[greeting(),
   {who:'user',text:'本地模型只有一个，串行租约怎么排队才不堵？'},
   {who:'agent',text:'单租约串行：审批挂起不占租约，队列按优先级进，超时释放。'}]),
  mk('审批中心 fail-closed 规则',1500,[greeting(),
   {who:'user',text:'审批过期了还能批吗？'},
   {who:'agent',text:'不能。过期即 fail-closed，拒绝必须写原因并记入历史。'}]),
  mk('新对话',2880,[greeting()])]
 activeId.value=sessions.value[0].id;applySession(sessions.value[0])}
/* Bug5: 子 agent 思考全文只在任务中心；对话中心只留状态/字数/
   折叠摘要。旧本地缓存里派发消息可能存了全文，恢复时先折叠。 */
function foldThought(text){const flat=(text||'').replace(/\s+/g,' ').trim()
 return flat.length>240?flat.slice(0,240)+'…':flat}
function scrubLegacyThought(list){for(const sess of list||[])
  for(const m of sess.msgs||[])if(m.taskId&&m.taskDispatch&&m.reasoning){
   if(!m.thoughtChars)m.thoughtChars=m.reasoning.length
   m.reasoning=foldThought(m.reasoning);m.thinkOpen=false}}
function restore(){
 if(props.demo)return demoSeed()
 const d=storageGetJSON(STORAGE_KEYS.chatSessions,null)
 if(d?.sessions?.length){scrubLegacyThought(d.sessions);sessions.value=d.sessions
  const cur=d.sessions.find(s=>s.id===d.activeId)||
   [...d.sessions].sort((a,b)=>b.updatedAt-a.updatedAt)[0]
  activeId.value=cur.id;applySession(cur);return}
 const old=storageGetJSON(STORAGE_KEYS.chatLegacy,null)
 if(old?.msgs?.length){scrubLegacyThought([{msgs:old.msgs}])
  const s={...blankSession(),msgs:old.msgs,opt:old.opt||null}
  s.title=titleOf(old.msgs);sessions.value=[s];activeId.value=s.id
  applySession(s);save();return}
 const s=blankSession();sessions.value=[s];activeId.value=s.id;applySession(s)}
function switchSession(id){if(id===activeId.value)return
 if(busy.value)return emit('toast',t('正在生成回复，等这条完成再切换对话'))
 save();const s=sessions.value.find(x=>x.id===id);if(!s)return
 activeId.value=id;applySession(s);save()
 loadBackendHistory(s).then(()=>resumePendingTask())}
function delSession(s){if(busy.value)return emit('toast',t('正在生成回复，等这条完成再删除'))
 if(!confirm(t('删除对话「{0}」？后端与本地历史里都会移除。',s.title==='新对话'?t('新对话'):s.title)))return
 if(!props.demo&&s.conversationId)
  api('/api/chat/conversations/'+encodeURIComponent(s.conversationId),
   {method:'DELETE'}).catch(()=>{})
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
const activeSession=()=>sessions.value.find(x=>x.id===activeId.value)
function legacyPayload(sess){return{legacy_id:sess.id,title:sess.title,
 mode:sess.opt?.taskMode?'task':'discuss',workspace:sess.opt?.workspace||'',
 messages:(sess.msgs||[]).filter(m=>!m.system&&!m.proposal&&!(m.who==='agent'&&(m.text===GREETING_ZH||m.text===EN[GREETING_ZH]))
  &&(!isTaskNotice(m)||(m.taskId&&m.taskDone&&m.text))).map(m=>({
  who:m.who,text:(m.quote?('> '+m.quote.text.replace(/\n/g,'\n> ')+'\n\n'):'')+(m.text||''),
  reasoning:m.reasoning||'',taskId:m.taskId||'',taskDone:!!m.taskDone,
  taskStatus:m.taskStatus||'',error:!!m.error,
  client_id:m.idemKey?('chat:'+m.idemKey):'',
  attachments:(m.attachments||[]).filter(a=>a.id).map(a=>({id:a.id}))}))}}
async function importSessions(bindActive=false){if(props.demo)return false
 /* 只导入有真实内容的本地会话：新浏览器/清缓存后 restore()
    造的空白问候会话若也导入，后端会多一条空对话。发送前
    bindActive=true 例外：当前空白会话必须先绑定后端
    conversationId，任务模式才走提案路径而非旧直派协议。 */
 const payloads=sessions.value
  .filter(s=>legacyPayload(s).messages.length||(bindActive&&s.id===activeId.value))
  .map(legacyPayload)
 if(!payloads.length)return true
 try{const r=await api('/api/chat/conversations/import',{method:'POST',
   body:JSON.stringify({sessions:payloads})})
  if(!r.ok||!r.data?.sessions)return false
  for(const res of r.data.sessions){const sess=sessions.value.find(x=>x.id===res.legacy_id)
   if(sess){sess.conversationId=res.conversation_id
    if(res.title&&res.title!=='新对话')sess.title=res.title}}
  save();return true}catch(e){return false}}
/* 后端会话合并进历史列表：此前只导入本地缓存、从不拉后端列表，
   换浏览器/清缓存/API 建的对话在 UI 里完全看不见（后端明明有
   canonical history 和 GET 列表接口）。本地已有的按
   conversationId 对齐更新标题/时间；后端独有的补进列表；
   当前是空白会话时切到最近一条后端对话并加载其历史。 */
async function mergeBackendConversations(){if(props.demo)return
 try{const r=await api('/api/chat/conversations')
  if(!r.ok||!Array.isArray(r.data?.conversations))return
  let latest=null
  for(const conv of r.data.conversations){
   if(!conv.id||!(conv.entry_count>0))continue
   const updatedAt=Date.parse(conv.updated_at)||0
   let sess=sessions.value.find(x=>x.conversationId===conv.id)
   if(sess){if(conv.title&&conv.title!=='新对话')sess.title=conv.title
    if(updatedAt>(sess.updatedAt||0))sess.updatedAt=updatedAt}
   else{sess={id:conv.legacy_id||('srv-'+conv.id),conversationId:conv.id,
     phase:conv.phase||'idle',activeProposal:null,
     title:conv.title||'新对话',createdAt:Date.parse(conv.created_at)||updatedAt,
     updatedAt,msgs:[greeting()],opt:{taskMode:conv.mode==='task'}}
    sessions.value.push(sess)}
   if(!latest||updatedAt>(latest.updatedAt||0))latest=sess}
  const cur=activeSession()
  const curBlank=!cur||!(cur.msgs||[]).some(m=>m.who==='user')
  if(latest&&curBlank&&latest.id!==activeId.value){
   activeId.value=latest.id;applySession(latest)}
  save()}catch(e){}}
function entriesToMsgs(entries,proposals){const out=[greeting()]
 const byKey={};for(const pr of proposals||[])byKey[pr.id+':'+pr.version]=pr
 for(const e of entries||[]){
  if(e.kind==='user_message')out.push({who:'user',text:e.content,
   attachments:(e.attachments||[]).map(a=>({...a,url:a.url||('/api/chat/files/'+a.id)}))})
  else if(e.kind==='assistant_message')out.push({who:'agent',text:e.content,
   reasoning:e.reasoning||'',thinkOpen:false})
  else if(e.kind==='proposal')out.push({who:'agent',text:e.content,
   callLabel:'方案提案',reasoning:e.reasoning||'',thinkOpen:false,
   proposal:byKey[(e.meta?.proposal_id||'')+':'+(e.meta?.version||'')]||null})
  else if(e.kind==='final_report')out.push({who:'agent',text:e.content,
   reasoning:e.reasoning||'',thinkOpen:false,taskId:e.task_id||'',
   taskDone:true,taskStatus:e.meta?.status||'completed',outcome:e.meta?.outcome||'',
   resultStatus:e.meta?.result_status||'',callLabel:'派发子 agent'})
  /* tool_call/tool_result/internal_event 只进后端历史，不在气泡里重复展示 */}
 return out}
/* 后端为准加载：本地有未完成派发/报错重试时不覆盖 UI（结论轮询与重试
   还靠本地状态），但模型上下文始终走后端 canonical history。 */
async function loadBackendHistory(sess,force){if(props.demo||!sess?.conversationId)return
 const local=sess.msgs||[]
 if(!force&&(local.some(m=>isDispatchMsg(m)&&!m.taskDone)||local.some(m=>isErrorMsg(m))))return
 try{const r=await api('/api/chat/conversations/'+encodeURIComponent(sess.conversationId))
  if(!r.ok||!r.data?.entries?.length)return
  sess.msgs=entriesToMsgs(r.data.entries,r.data.proposals)
  if(r.data.conversation?.title)sess.title=r.data.conversation.title
  if(r.data.conversation?.phase)sess.phase=r.data.conversation.phase
  sess.activeProposal=r.data.active_proposal||null
  /* 重启/刷新后任务还在跑：补派发消息并恢复轮询，结论照常回这里 */
  const conv=r.data.conversation||{}
  if(conv.active_task_id&&['running','dispatching'].includes(conv.phase)
   &&!sess.msgs.some(m=>m.taskId===conv.active_task_id&&isDispatchMsg(m)))
   sess.msgs.push({who:'agent',callLabel:'派发子 agent',text:'',reasoning:'',
    thinkOpen:false,taskId:conv.active_task_id,taskDispatch:true,
    taskStatus:conv.active_task_status||'running'})
  if(sess.id===activeId.value){msgs.value=sess.msgs
   if(r.data.conversation?.mode)opt.taskMode=r.data.conversation.mode==='task'
   scrollBottom();resumePendingTask()}
  save()}catch(e){}}
function setTaskMode(v){opt.taskMode=v;save()
 const sess=activeSession()
 if(!props.demo&&sess?.conversationId)
  api('/api/chat/conversations/'+encodeURIComponent(sess.conversationId),
   {method:'PATCH',body:JSON.stringify({mode:v?'task':'discuss'})}).catch(()=>{})}
onMounted(async()=>{restore()
 await importSessions();await mergeBackendConversations()
 await loadBackendHistory(activeSession())
 resumePendingTask();await loadMeta();scrollBottom();ta.value?.focus()})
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
  item.path=t('(演示) {0}',f.name);item.progress=100;return}
 const fd=new FormData();fd.append('file',f)
 apiUpload('/api/chat/upload',fd,
  {onProgress:(loaded,total)=>{item.progress=Math.round(loaded/total*100)}})
  .then(r=>{
   if(r.ok&&r.data?.attachment){
    Object.assign(item,r.data.attachment);item.progress=100}
   else{item.error=r.error?.message||t('上传失败 {0}',r.status);emit('toast',item.error)}})
  .catch(()=>{item.error=t('上传失败（网络）');emit('toast',item.error)})})}
function onDrop(e){dragging.value=false;if(e.dataTransfer?.files?.length)addFiles(e.dataTransfer.files)}
function onPaste(e){const files=[...(e.clipboardData?.files||[])]
 if(files.length){e.preventDefault();addFiles(files)}}
function removePending(p){pending.value=pending.value.filter(x=>x!==p)
 if(p.localUrl)URL.revokeObjectURL(p.localUrl)}
/* ---- composer controls ---- */
function pickWorkspace(e){const v=e.target.value
 if(v==='__custom'){const p=prompt(t('输入工作区绝对路径'),opt.workspace||'')
  if(p&&p.trim()){opt.workspace=p.trim();opt.workspaceLabel='自定义'}
  e.target.value=opt.workspace;save();return}
 opt.workspace=v
 opt.workspaceLabel=meta.workspaces.find(w=>w.path===v)?.label||'自定义';save()}
function toggleSearch(){if(!meta.searchEnabled&&!props.demo)
  return emit('toast',t('智能搜索未启用：config [search] mode=local|vps 并部署 SearXNG 后可用'))
 opt.smartSearch=!opt.smartSearch;save()}
async function newChat(){if(busy.value)return emit('toast',t('正在生成回复，等这条完成再开新对话'))
 if(!msgs.value.some(m=>m.who==='user')){nextTick(()=>ta.value?.focus());return}
 save();const s=blankSession();sessions.value.unshift(s)
 activeId.value=s.id;applySession(s);save()
 if(!props.demo){try{const r=await api('/api/chat/conversations',{method:'POST',
   body:JSON.stringify({title:'新对话',mode:opt.taskMode?'task':'discuss',
    workspace:opt.workspace||'',legacy_id:s.id})})
  if(r.ok&&r.data?.conversation?.id){s.conversationId=r.data.conversation.id;save()}}
  catch(e){}}}
/* ---- send ---- */
/* 错误消息 / 任务通知类消息只给人看，不进模型历史（旧数据靠文案前缀识别）。 */
const isErrorMsg=m=>!!m&&(m.error||(m.who!=='user'&&/^(出错了：|请求失败：|Error: |Request failed: )/.test(m.text||'')))
const isDispatchMsg=m=>!!m?.taskId&&(m.taskDispatch||/^(已建任务 |Task created )/.test(m.text||''))
const isTaskNotice=m=>!!m&&(m.taskDispatch||m.taskNotice||isDispatchMsg(m)||
 /^(任务等你审批|A task is waiting for your approval)/.test(m.text||''))
function history(list){return (list||msgs.value)
 .filter(m=>!m.system&&!isErrorMsg(m)&&(!isTaskNotice(m)||
  (m.taskDone&&['completed','succeeded'].includes(m.taskStatus)&&
   m.text&&!/^(已建任务 |Task created )/.test(m.text)))).slice(-40).map(m=>({
 role:m.who==='user'?'user':'assistant',
 content:(m.quote?('> '+m.quote.text.replace(/\n/g,'\n> ')+'\n\n'):'')+m.text,
 attachments:(m.attachments||[]).filter(a=>a.id).map(a=>({id:a.id}))}))}
/* ---- 任务轮询：持续到终态，失败退避重试不放弃 ----
   绑定派发时的 sessionId：中途切会话，结论仍回原会话，不串话。
   终态时派发消息与结论消息都标 taskDone 并 save，结论只回一次；
   waiting_approval 只提示一次（提示消息带 taskNotice，刷新后也不重复）。 */
const polling=new Set();let alive=true
onUnmounted(()=>{alive=false;clearInterval(thinkTimer);stopLeaseWatch();clearTimeout(restoreTimer);restoreTimer=null;clearTimeout(railTimer)})
const sleep=ms=>new Promise(r=>setTimeout(r,ms))
function sessionMsgs(sessionId){if(sessionId===activeId.value)return msgs.value
 return sessions.value.find(x=>x.id===sessionId)?.msgs||null}
function appendMsg(sessionId,msg){
 if(sessionId===activeId.value){msgs.value.push(msg);return true}
 const s=sessions.value.find(x=>x.id===sessionId);if(!s)return false
 s.msgs=[...(s.msgs||[]),msg].slice(-60);s.updatedAt=Date.now();return true}
function notifyApprovalOnce(id,sessionId){const list=sessionMsgs(sessionId);if(!list)return
 if(list.some(m=>m.taskId===id&&(m.taskNotice||/^(任务等你审批|A task is waiting for your approval)/.test(m.text||''))))return
 if(appendMsg(sessionId,{who:'agent',taskId:id,taskNotice:true,
  text:t('任务等你审批，去审批中心看一眼，批完结论回这里。')})){
  save();if(sessionId===activeId.value)scrollBottom()}}
/* ---- 任务快照归一化：任务模式与普通模式同等显示 ----
   后端字段（缺失优雅降级）：reasoning/content/output/error/error_code/
   progress/duration_ms/tokens_used/kind；同时兼容旧形状
   result.summary/next_hint、elapsed、tokens、events[].detail。 */
const asText=v=>typeof v==='string'?v:(v==null?'':(typeof v==='number'?String(v):''))
function errTextOf(...vals){for(const v of vals){
  if(typeof v==='string'&&v.trim())return v
  if(v&&typeof v==='object'&&(v.message||v.code))
   return [v.code,v.message].filter(Boolean).join('：')}return ''}
function envelopeTextOf(text){
 /* Legacy rows may carry the raw envelope JSON as content:
    render its body/summary, never the JSON itself. */
 const t=(text||'').trim();if(!t.startsWith('{')||!t.includes('"status"'))return text||''
 try{const o=JSON.parse(t);return asText(o.body)||asText(o.summary)||''}catch(e){return ''}}
function outputTextOf(out){if(!out)return''
 if(typeof out==='string')return envelopeTextOf(out)
 if(typeof out==='object')return asText(out.body)||asText(out.content)||asText(out.text)||
  asText(out.summary)||asText(out.result)||''
 return ''}
function taskSnapshot(data){
 const task=data?.task||data||{},result=data?.result||task.result||{}
 const output=task.output??data?.output??result.output
 const events=Array.isArray(data?.events)?data.events:[]
 const evPick=k=>{for(let i=events.length-1;i>=0;i--){
   const v=events[i]?.[k]??events[i]?.data?.[k]
   if(typeof v==='string'&&v)return v}return ''}
 const stream=data?.stream||{}
 /* Bug5 受众分层：对话轮询走 ?audience=chat，后端只给
    thought_summary/thought_chars；旧后端若仍回全文，前端也只
    截折叠摘要，绝不把子 agent 思考全文写进对话气泡。 */
 const thoughtSummary=asText(stream.thought_summary)||
  asText(task.thought_summary)||asText(data?.thought_summary)
 const legacyThought=asText(stream.thought)||asText(task.reasoning)||
  asText(result.reasoning)||asText(output?.reasoning)
 const reasoning=thoughtSummary||foldThought(legacyThought)
 const rawChars=stream.thought_chars??task.thought_chars??data?.thought_chars
 const thoughtChars=typeof rawChars==='number'?rawChars:legacyThought.length
 const streamMsg=asText(stream.message)
 /* Phase 4: audited report / structured body first; raw
    envelope JSON never becomes chat text. */
 const content=asText(task.report)||asText(data?.report)||
  asText(task.body)||asText(result.body)||
  envelopeTextOf(asText(task.content))||outputTextOf(output)||
  envelopeTextOf(asText(result.content))||asText(result.summary)||
  envelopeTextOf(evPick('content'))||
  (streamMsg.trim().startsWith('{')||streamMsg.trim().startsWith('```')?'':streamMsg)
 const error=errTextOf(task.error,data?.error,output?.error,result.error)
 const errorCode=asText(task.error_code)||asText(data?.error_code)||
  asText(output?.error?.code)||asText(result.error?.code)||evPick('error_code')
 let progress=task.progress??data?.progress??result.progress
 progress=typeof progress==='number'&&isFinite(progress)
  ?Math.round(Math.min(1,Math.max(0,progress>1?progress/100:progress))*100):null
 const durationMs=task.duration_ms??data?.duration_ms??result.duration_ms
 const tokensUsed=task.tokens_used??data?.tokens_used??result.tokens_used??
  (task.tokens&&task.tokens!=='—'?task.tokens:null)
 return{status:task.status||data?.status||'',outcome:asText(task.outcome)||asText(data?.outcome),
  resultStatus:asText(task.result_status)||asText(data?.result_status),reasoning,thoughtChars,content,tool:asText(stream.tool),error,errorCode,
  progress,durationMs:typeof durationMs==='number'?durationMs:null,
  tokensUsed:tokensUsed==null||tokensUsed===''?'':String(tokensUsed),
  kind:asText(task.kind)||asText(data?.kind),
  action:asText(task.action),elapsed:asText(task.elapsed),
  nextHint:asText(result.next_hint)||asText(task.next_hint),
  event:events[0]?(events[0].kind+(/thought/.test(events[0].kind||'')||!events[0].detail
   ?'':'：'+events[0].detail)):''}}
const TASK_STATUS_LABEL={queued:'排队中（串行租约）',planning:'规划中',
 running:'子 agent 执行中',waiting_approval:'等你审批（不占租约）',
 completed:'已完成',succeeded:'已完成',failed:'失败',cancelled:'已取消',
 unknown:'结果待确认，需人工核对'}
function applyTaskSnapshot(m,snap,terminal){
 if(snap.status)m.taskStatus=snap.status
 if(snap.outcome)m.outcome=snap.outcome
 if(snap.resultStatus)m.resultStatus=snap.resultStatus
 if(snap.kind)m.taskKind=snap.kind
 if(snap.action)m.taskAction=snap.action
 if(snap.event)m.taskEvent=snap.event
 if(snap.elapsed&&snap.elapsed!=='—')m.taskElapsed=snap.elapsed
 if(snap.progress!=null)m.taskProgress=snap.progress
 if(snap.durationMs!=null){m.taskDurationMs=snap.durationMs;m.thinkMs=snap.durationMs}
 if(snap.tokensUsed)m.taskTokens=snap.tokensUsed
 if(snap.errorCode)m.taskErrorCode=snap.errorCode
 /* 折叠摘要默认不展开（用户点开才看摘要，全文去任务中心）；
    思考开关关时连摘要/字数都不显示。 */
 if(!opt.deepThink){m.reasoning='';m.thoughtChars=0;m.thinkOpen=false}
 else if(snap.reasoning||snap.thoughtChars){
  m.reasoning=snap.reasoning;m.thoughtChars=snap.thoughtChars||snap.reasoning.length}
 if(snap.tool)m.taskTool=snap.tool
 if(snap.content)m.text=snap.content
 if(snap.error)m.taskError=snap.error
 if(snap.nextHint)m.taskNextHint=snap.nextHint}
function finishTask(id,sessionId,r,st){
 const list=sessionMsgs(sessionId);if(!list)return
 const snap=taskSnapshot(r.data);snap.status=st
 const m=list.find(x=>x.taskId===id&&isDispatchMsg(x))
 const concluded=list.some(x=>x.taskId===id&&!isDispatchMsg(x)&&!x.taskNotice)
 list.forEach(x=>{if(x.taskId===id&&isDispatchMsg(x))x.taskDone=true})
 if(m&&!concluded){
  /* 结论原地回填派发消息：深度思考（可展开）+ 正文，与普通模式一致，
     不再另起一条只有摘要的消息；失败给完整原因 + 重试按钮。 */
  applyTaskSnapshot(m,snap,true)
  m.taskDone=true;m.thinkOpen=false
  if(st==='failed'||st==='unknown'){
   m.error=true
   m.text=t(st==='failed'?'任务失败：{0}':'任务结果待确认：{0}',
    (snap.error||snap.content||snap.action||st)+
    (snap.errorCode&&!(snap.error||'').includes(snap.errorCode)
     ?'（'+snap.errorCode+'）':'')+
    (snap.nextHint?'\n'+snap.nextHint:''))}
  else if(st==='cancelled'){m.error=true
   m.text=snap.content||t('任务已取消。')+(snap.error?'\n'+snap.error:'')}
  else if(snap.outcome==='partial'||snap.resultStatus==='partial'){
   /* 部分成功：正文是审核报告，不按失败渲染 */
   if(!m.text)m.text=t('部分完成（详情见任务中心）')}
  else if(!m.text)m.text=snap.action||t(TASK_STATUS_LABEL[st]||st)
  if(m.taskProgress==null&&(st==='completed'||st==='succeeded'))m.taskProgress=100
 }else if(!concluded){
  appendMsg(sessionId,{who:'agent',taskId:id,taskDone:true,taskDispatch:true,
   reasoning:opt.deepThink?snap.reasoning:'',
   thoughtChars:opt.deepThink?snap.thoughtChars:0,thinkOpen:false,
   error:st==='failed'||st==='unknown'||st==='cancelled',
   text:snap.content||snap.error||snap.action||st})}
 {const pend=getPending();if(pend?.taskId===id)setPending(null)}
 save();if(sessionId===activeId.value)scrollBottom();emit('refresh')
 /* 结论同步进后端 canonical history（final_report），切回讨论时主 agent 看得到 */
 const sess=sessions.value.find(x=>x.id===sessionId)
 if(sess?.conversationId)
  api('/api/chat/conversations/'+encodeURIComponent(sess.conversationId)).then(r=>{
   /* 用后端审核 final_report 覆盖气泡正文（自然语言报告） */
   const e=(r.data?.entries||[]).filter(x=>x.kind==='final_report'&&x.task_id===id).pop()
   const list2=sessionMsgs(sessionId),m2=list2?.find(x=>x.taskId===id&&isDispatchMsg(x))
   if(e&&m2){m2.text=e.content;m2.outcome=e.meta?.outcome||m2.outcome
    m2.resultStatus=e.meta?.result_status||m2.resultStatus
    if(m2.outcome==='partial')m2.error=false
    save();if(sessionId===activeId.value)scrollBottom()}}).catch(()=>{})}
async function pollTask(id,sessionId=activeId.value,immediate=false){
 if(!id||props.demo)return
 const key=sessionId+':'+id;if(polling.has(key))return;polling.add(key)
 let fails=0,wait=immediate?0:800
 try{while(alive){
  if(wait)await sleep(wait)
  if(!alive||!sessionMsgs(sessionId))return
  let r=null;try{r=await api('/api/tasks/'+encodeURIComponent(id)+
   '?audience=chat'+(opt.deepThink?'':'&thinking=off'))}catch(e){}
  if(!alive)return
  const st=r?.ok?(r.data?.task?.status||r.data?.status):null
  if(!st){fails++;wait=Math.min(3000*2**(fails-1),30000);continue}
  fails=0;wait=800
  const list=sessionMsgs(sessionId),m=list?.find(x=>x.taskId===id&&isDispatchMsg(x))
  if(m){applyTaskSnapshot(m,taskSnapshot(r.data),
    ['completed','succeeded','failed','cancelled','unknown'].includes(st))
   save();if(sessionId===activeId.value&&(m.reasoning||m.thoughtChars||m.text)){
    const el=scrollBox.value
    if(el&&el.scrollHeight-el.scrollTop-el.clientHeight<160)scrollBottom()}}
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
 if(cand){pollTask(cand.taskId,activeId.value,true);return}
 restorePendingGeneration()}
function restorePendingGeneration(){
 if(props.demo||busy.value)return
 const pend=getPending();if(!pend||pend.sessionId!==activeId.value)return
 if(pend.mode==='task'){if(pend.taskId)pollTask(pend.taskId,activeId.value,true)
  return}
 /* 讨论模式：回复已落盘（pending 没来得及清）就直接清掉，不假等待。 */
 let ui=-1;for(let i=msgs.value.length-1;i>=0;i--)
  if(msgs.value[i].who==='user'&&msgs.value[i].idemKey===pend.idemKey){ui=i;break}
 if(ui<0){setPending(null);return}
 if(msgs.value.slice(ui+1).some(m=>m.who==='agent')){setPending(null);return}
 const age=Date.now()-(pend.startedAt||Date.now())
 const fail=()=>{clearTimeout(restoreTimer);restoreTimer=null
  if(!alive||!busy.value||!live.restored)return
  /* Re-check before declaring a fake timeout: the reply may have
     landed (pending cleared / agent msg present) while waiting. */
  const cur=getPending()
  if(!cur||cur.idemKey!==pend.idemKey)return
  let ui2=-1;for(let i=msgs.value.length-1;i>=0;i--)
   if(msgs.value[i].who==='user'&&msgs.value[i].idemKey===pend.idemKey){ui2=i;break}
  if(ui2>=0&&msgs.value.slice(ui2+1).some(m=>m.who==='agent')){setPending(null);return}
  busy.value=false;stopThink();setPending(null)
  msgs.value.push({who:'agent',error:true,
   text:t('出错了：等待模型生成超过 2 分钟仍无结果（刷新后无法恢复原连接）。点重试重新发送上一条提问。')})
  save();scrollBottom()}
 busy.value=true;startThink(false,pend.startedAt)
 live.restored=true;live.phase='waiting_first_token'
 live.message=t('已恢复刷新前的等待生成状态')
 scrollBottom()
 clearTimeout(restoreTimer)
 if(age>=WAIT_LIMIT_MS)fail()
 else restoreTimer=setTimeout(fail,WAIT_LIMIT_MS-age)}
async function copyText(txt,ok){ok=ok||t('已复制');try{await navigator.clipboard.writeText(txt)}
 catch(e){const ta2=document.createElement('textarea');ta2.value=txt;document.body.appendChild(ta2)
  ta2.select();document.execCommand('copy');ta2.remove()}
 emit('toast',ok)}
function onMsgsClick(e){const b=e.target.closest('.codecopy');if(!b)return
 const code=b.closest('.codeblock')?.querySelector('code')?.innerText||''
 copyText(code,t('代码已复制'));b.textContent=t('已复制');setTimeout(()=>b.textContent=t('复制'),1500)}
function quoteMsg(m){quoted.value={who:m.who,text:m.text};nextTick(()=>ta.value?.focus())}
/* 真正发一条（send 与报错重试共用）：histList 默认当前全部消息，
   重试时传到被重试那条用户消息为止，避免把后面的对话也塞进历史。 */
/* 讨论模式走 SSE：逐事件更新 live 状态（阶段/reasoning/回答/工具），
   done 事件即最终结果，形状与旧 JSON 响应一致。 */
async function streamChat(payload,signal){
 const resp=await apiRaw('/api/chat',{method:'POST',signal,
  headers:{'Content-Type':'application/json',Accept:'text/event-stream'},
  body:JSON.stringify(payload)})
 const ct=resp.headers.get('content-type')||''
 if(!resp.ok||!ct.includes('text/event-stream')||!resp.body){
  let data=null;try{data=await resp.json()}catch(e){}
  return{ok:resp.ok,status:resp.status,data,error:normalizeApiError(data)}}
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
 if(err)return{ok:false,status:502,data:err,error:normalizeApiError(err)||err}
 if(done)return{ok:true,status:200,data:done,error:null}
 const data={error:{message:t('流式响应中断，未收到完成事件')}}
 return{ok:false,status:502,data,error:normalizeApiError(data)}}
async function dispatchSend(rawText,q,atts,taskMode,histList,idemKey){
 const text=q?('> '+q.text.replace(/\n/g,'\n> ')+'\n\n'+rawText):rawText
 const sessionId=activeId.value
 if(props.demo){busy.value=true;startThink(taskMode)
  setTimeout(()=>{busy.value=false;const secs=stopThink()
   applyUsage(null,120,700)
   msgs.value.push({who:'agent',thinkMs:secs*1000,
    callLabel:opt.smartSearch?'智能搜索 · SearXNG':'模型生成',
    reasoning:opt.deepThink?t('演示思考：先确认目标、约束与风险，再给结论。'):'',
    text:(taskMode?t('演示：先给方案和结构化提案，你点绿色确认按钮后才派发子 agent，结论回这里。')
     :t('演示讨论：这条只进对话框、不建任务。咱们可以先把方案聊透、拍板，明确要执行时我再生成提案等你确认。'))
      +(atts.length?t(' 附件路径已收到：{0}',atts.map(a=>a.path).join('、')):'')})
   save();scrollBottom()},700);return}
 busy.value=true;startThink(taskMode);const sendStart=Date.now()
 setPending({sessionId,startedAt:sendStart,mode:taskMode?'task':'discuss',
  idemKey:idemKey||'',taskId:''})
 /* 等待超时看门狗：等待阶段（排队/连接/等首 token）累计超 2 分钟
    且仍无首 token 即中断报错给重试——从 sendStart 起算，heartbeat
    与阶段切换都不刷新计时（P1-5）；已进入思考/回答流则不限时。 */
 const ctrl=new AbortController();let timedOut=false
 const watchdog=setInterval(()=>{
  if(WAITING_PHASES.includes(live.phase)&&!live.reasoning&&!live.text&&
   Date.now()-sendStart>=WAIT_LIMIT_MS){
   timedOut=true;ctrl.abort()}},1000)
 try{
  const conversationId=activeSession()?.conversationId||''
  const payload={mode:taskMode?'task':'discuss',task_mode:taskMode,text,
   conversation_id:conversationId,client_message_id:idemKey?('chat:'+idemKey):'',
   /* 有后端会话时历史以 canonical history 为准，不再回放本地 messages；
      无后端会话（迁移失败/旧后端）才走旧协议回放。 */
   messages:conversationId?[]:history(histList),
   attachments:atts.filter(a=>a.id).map(a=>({id:a.id})),
   thinking:opt.thinking,deep_think:opt.deepThink,
   smart_search:opt.smartSearch,workspace:opt.workspace,idempotency_key:idemKey||''}
  /* Phase 3：有后端会话时讨论/工作都是主 Agent 一轮（自然语言方案
     + 结构化提案，未确认不建任务），统一走 SSE；无会话的旧协议
     任务模式才直接派发。 */
  const r=(taskMode&&!conversationId)
   ?await api('/api/chat',{method:'POST',body:JSON.stringify(payload),signal:ctrl.signal})
   :await streamChat(payload,ctrl.signal)
  if(timedOut)throw Object.assign(new Error('wait_timeout'),{waitTimeout:true})
  if(!r.ok){msgs.value.push({who:'agent',error:true,
   text:t('出错了：{0}',errTextOf(r.error)||('HTTP '+r.status))})
   clearPending(idemKey)}
  else if(r.data?.id&&(r.data?.task||taskMode&&!conversationId)){
   /* 旧协议直接派发 / 幂等重放已执行的提案 */
   const taskId=r.data?.id||r.data?.task?.id||''
   const m={who:'agent',callLabel:'派发子 agent',text:'',reasoning:'',
    thinkOpen:false,taskId,taskDispatch:true,taskStatus:'queued',
    taskKind:r.data?.task?.kind||r.data?.kind||''}
   applyTaskSnapshot(m,taskSnapshot(r.data),false)
   if(!m.taskStatus)m.taskStatus='queued'
   msgs.value.push(m)
   setPending({sessionId,startedAt:sendStart,mode:'task',
    idemKey:idemKey||'',taskId})
   emit('refresh');if(taskId)pollTask(taskId,sessionId,true)}
  else{/* reasoning 只走流式 reasoning_delta 进思考区，final payload 不再带 reasoning 字段 */
   const streamedReasoning=opt.deepThink?(live.reasoning||''):''
   applyUsage(r.data?.usage,(r.data?.reply||'').length+streamedReasoning.length,Date.now()-sendStart)
   const sess=activeSession()
   if(sess){sess.phase=r.data?.phase||sess.phase
    sess.activeProposal=r.data?.proposal||sess.activeProposal||null
    if(r.data?.proposal)sess.activeProposal=r.data.proposal}
   msgs.value.push({who:'agent',text:r.data?.reply||t('（模型无回复）'),
    thinkMs:r.data?.usage?.duration_ms||(Date.now()-sendStart),
    callLabel:r.data?.proposal?'方案提案':opt.smartSearch?'智能搜索 · SearXNG':'模型生成',
    reasoning:streamedReasoning,searchNote:r.data?.search_note||'',
    proposal:r.data?.proposal||null,proposalNote:r.data?.proposal_note||'',
    thinkOpen:false,
    reasoningNote:(!streamedReasoning&&opt.deepThink)
     ?t('未收到思考流（模型可能把思考并入正文，或该端点不暴露思考流）'):''})
   clearPending(idemKey)}
 }catch(e){
  msgs.value.push({who:'agent',error:true,outcomeUnknown:true,
   text:(timedOut||e?.waitTimeout||e?.name==='AbortError')
    ?t('出错了：等待模型生成超过 2 分钟仍无进展，已中断。点重试重新发送上一条提问。')
    :t('请求失败：{0}',e.message)})
  clearPending(idemKey)}
 finally{clearInterval(watchdog);busy.value=false;stopThink()
  estimateCtx();save();scrollBottom()}}
/* ---- Execution Proposal 确认/拒绝（Phase 3） ----
   绿色椭圆按钮只在有效待确认提案上出现：提案 id+版本与后端
   active_proposal 一致、状态 pending、未过期。旧版本/已拒绝/
   已过期/已执行的卡片只显示状态，按钮消失；后端再校验一遍，
   重复点击不重复建任务。 */
const proposalBusy=ref('')
const PROPOSAL_STATUS={pending:'待确认',superseded:'已被新版本替代',rejected:'已拒绝',
 cancelled:'已取消',expired:'已过期',confirmed:'确认中',executed:'已确认执行',created:'已创建'}
function proposalStatus(m){
 const active=activeSession()?.activeProposal
 if(m.proposal&&active&&active.id===m.proposal.id&&active.version===m.proposal.version)
  return active.status
 return m.proposal?.status||''}
function proposalConfirmable(m){
 const active=activeSession()?.activeProposal
 return !!(m.proposal&&active&&active.id===m.proposal.id
  &&active.version===m.proposal.version&&active.status==='pending'
  &&active.confirmable&&(!active.expires_at||new Date(active.expires_at)>new Date()))}
function syncProposalState(proposal){
 const sess=activeSession();if(!sess)return
 if(proposal&&proposal.status==='pending')sess.activeProposal=proposal
 else if(sess.activeProposal&&proposal&&sess.activeProposal.id===proposal.id
  &&sess.activeProposal.version===proposal.version)sess.activeProposal=null
 for(const m of msgs.value)
  if(m.proposal&&proposal&&m.proposal.id===proposal.id
   &&m.proposal.version===proposal.version)m.proposal=proposal
 save()}
async function confirmProposal(m){
 const sess=activeSession(),proposal=m.proposal
 if(!sess?.conversationId||!proposal||proposalBusy.value)return
 proposalBusy.value=proposal.id+':'+proposal.version
 try{
  const r=await api('/api/chat/conversations/'+encodeURIComponent(sess.conversationId)
   +'/proposals/'+encodeURIComponent(proposal.id)+'/confirm',
   {method:'POST',body:JSON.stringify({version:proposal.version,
    idempotency_key:'confirm-'+proposal.id+'-v'+proposal.version})})
  if(!r.ok){emit('toast',errTextOf(r.error)||t('确认失败 HTTP {0}',r.status))
   await loadBackendHistory(sess,true);return}
  syncProposalState(r.data?.proposal||proposal)
  if(sess)sess.phase=r.data?.phase||sess.phase
  if(r.data?.result_kind==='workflow_recipe'){
   msgs.value.push({who:'agent',text:r.data.reply||t('Workflow 已创建，尚未运行。')})
   emit('toast',t('Workflow 已创建（未运行）'));emit('refresh')}
  else if(r.data?.id){
   const taskId=r.data.id
   const dm={who:'agent',callLabel:'派发子 agent',text:'',reasoning:'',
    thinkOpen:false,taskId,taskDispatch:true,taskStatus:'queued'}
   applyTaskSnapshot(dm,taskSnapshot(r.data),false)
   if(!dm.taskStatus)dm.taskStatus='queued'
   msgs.value.push(dm)
   setPending({sessionId:sess.id,startedAt:Date.now(),mode:'task',idemKey:'',taskId})
   emit('refresh');pollTask(taskId,sess.id,true)}
  save();scrollBottom()
 }catch(e){emit('toast',t('确认失败（网络），提案状态以刷新后为准'))
  await loadBackendHistory(sess,true)}
 finally{proposalBusy.value=''}}
async function rejectProposal(m){
 const sess=activeSession(),proposal=m.proposal
 if(!sess?.conversationId||!proposal||proposalBusy.value)return
 proposalBusy.value=proposal.id+':'+proposal.version
 try{
  const r=await api('/api/chat/conversations/'+encodeURIComponent(sess.conversationId)
   +'/proposals/'+encodeURIComponent(proposal.id)+'/reject',
   {method:'POST',body:JSON.stringify({version:proposal.version})})
  if(!r.ok){emit('toast',errTextOf(r.error)||t('拒绝失败 HTTP {0}',r.status))
   await loadBackendHistory(sess,true);return}
  syncProposalState(r.data?.proposal||{...proposal,status:'rejected'})
  if(sess)sess.phase=r.data?.phase||'idle'
  msgs.value.push({who:'agent',text:t('方案已拒绝，未建任务、未派发。咱们继续聊，改好再生成新提案。')})
  save();scrollBottom()
 }catch(e){emit('toast',t('拒绝失败（网络）'))}
 finally{proposalBusy.value=''}}
async function send(){if(!canSend.value)return
 const rawText=input.value.trim()
 const atts=pending.value.filter(p=>p.id||p.localUrl)
  .map(p=>({id:p.id,name:p.name,path:p.path,url:p.url,mime:p.mime,kind:p.kind,size:p.size}))
 const q=quoted.value,taskMode=opt.taskMode
 input.value='';pending.value=[];quoted.value=null;autoGrow()
 /* 首次发送前先把旧历史导入后端并绑定 conversationId（导入不含本条，
    本条由后端 canonical append 入历史，避免重复拼接） */
 if(!props.demo&&!activeSession()?.conversationId)await importSessions(true)
 const idemKey='chat-'+Date.now().toString(36)+'-'+Math.random().toString(36).slice(2,10)
 msgs.value.push({who:'user',text:rawText,quote:q,attachments:atts,idemKey,
  sendMode:taskMode?'task':'discuss'});save();scrollBottom()
 await dispatchSend(rawText,q,atts,taskMode,null,idemKey)}
/* 报错重试：重发这条错误之前最近一条用户消息（附件 id/引用/当时模式都保留），
   不重复堆用户消息，错误消息本身移除；再失败会生成新的带重试按钮的错误消息。
   输入框里的草稿与待发附件不动。 */
function hasPrevUser(i){for(let j=i-1;j>=0;j--)if(msgs.value[j].who==='user')return true
 return false}
async function retryMsg(i){if(busy.value)return emit('toast',t('正在生成回复，等这条完成再重试'))
 clearTimeout(restoreTimer);restoreTimer=null;setPending(null)
 let j=-1;for(let k=i-1;k>=0;k--)if(msgs.value[k].who==='user'){j=k;break}
 if(j<0)return emit('toast',t('找不到可重试的上一条提问'))
 const u=msgs.value[j],errMsg=msgs.value[i]
 const taskMode=u.sendMode?u.sendMode==='task':opt.taskMode
 /* Idempotency (P1-4): a known terminal failure/cancellation (or a
    definite HTTP rejection, where no task was created) must retry
    under a NEW key, or the backend returns the old failed task.
    Only an unknown outcome (network error/abort, result unconfirmed)
    reuses the key so an already-created task is found, not doubled. */
 const knownTerminal=msgs.value.slice(j+1,i+1).some(m=>m.taskDone&&
  ['failed','cancelled'].includes(m.taskStatus))
 const outcomeUnknown=!!errMsg?.outcomeUnknown||
  msgs.value.slice(j+1,i+1).some(m=>m.taskStatus==='unknown')
 msgs.value.splice(i,1)
 if(taskMode&&!outcomeUnknown&&(knownTerminal||errMsg?.error||!u.idemKey))
  u.idemKey='chat-'+Date.now().toString(36)+'-'+Math.random().toString(36).slice(2,10)
 if(!u.idemKey)u.idemKey='chat-'+Date.now().toString(36)+'-'+Math.random().toString(36).slice(2,10)
 save();scrollBottom()
 await dispatchSend(u.text||'',u.quote||null,u.attachments||[],taskMode,
  msgs.value.slice(0,j+1),u.idemKey)}
function onKey(e){if(e.key==='Enter'&&!e.shiftKey&&!e.isComposing){e.preventDefault();send()}}
function autoGrow(){nextTick(()=>{const el=ta.value;if(!el)return
 el.style.height='auto';el.style.height=Math.min(el.scrollHeight,180)+'px'})}
</script>
<template>
<div class="chatwrap" @dragover.prevent="dragging=true" @dragleave="dragging=false" @drop.prevent="onDrop">
 <div v-if="dragging" class="dropmask">{{t('松开上传图片 / 视频 / 文件')}}</div>
 <Teleport to="body">
 <aside class="histrail" :class="{open:railOpen}" :aria-label="t('历史对话')"
  @mouseenter="railEnter" @mouseleave="railLeave" @focusin="railEnter" @focusout="railLeave">
  <button class="histhead" :title="t('历史对话')" @click="railOpen=!railOpen">
   <span class="histicon"><svg viewBox="0 0 24 24"><path d="M3.5 12a8.5 8.5 0 1 1 2.5 6M3.5 12H7M3.5 12l-.5-3.5M12 7.5V12l3 2"/></svg></span>
   <span class="histlabel">{{t('历史对话')}}</span>
   <span class="histcount num">{{sessions.length}}</span>
  </button>
  <div class="histlist">
   <button v-for="s in sortedSessions" :key="s.id" class="histitem"
    :class="{on:s.id===activeId}" :title="s.title==='新对话'?t('新对话'):s.title" @click="switchSession(s.id)">
    <span class="histdot">{{(s.title==='新对话'?t('新对话'):s.title).slice(0,1)}}</span>
    <span class="histmeta"><b>{{s.title==='新对话'?t('新对话'):s.title}}</b>
     <small>{{t('{0} · {1} 条提问',relTime(s.updatedAt),userCount(s))}}</small></span>
    <span class="histdel" :title="t('删除这条对话')" @click.stop="delSession(s)">×</span>
   </button>
   <p v-if="!sessions.length" class="histempty">{{t('暂无历史对话')}}</p>
  </div>
  <button class="histnew" :title="t('新建对话')" @click="newChat">
   <span class="histnewicon"><svg viewBox="0 0 24 24"><path d="M12 5v14M5 12h14"/></svg></span>
   <span class="histlabel">{{t('新建对话')}}</span>
  </button>
 </aside>
 </Teleport>
 <div class="msgs" ref="scrollBox" @click="onMsgsClick">
  <div v-for="(m,i) in msgs" :key="i" class="msg" :class="m.who">
   <div v-if="m.reasoning||m.reasoningNote||m.thoughtChars" class="reasoning">
    <button class="thinkhead" :title="t(m.thinkOpen?'收起思考输出':'展开思考输出')"
     @click="m.thinkOpen=!m.thinkOpen">
     <span>{{t(m.taskId&&!m.taskDone?'深度思考中':'已思考')}}{{m.thinkMs?t('（用时 {0}）',fmtSecs(Math.round(m.thinkMs/1000))):''}}{{(m.thoughtChars||m.reasoning?.length)?t(' · {0} 字',m.thoughtChars||m.reasoning.length):''}}{{m.taskDispatch?t(' · 摘要'):''}}</span>
     <span class="chev" :class="{open:m.thinkOpen}">›</span>
     <span v-if="!m.thinkOpen&&m.callLabel" class="calltag">{{t(m.callLabel)}}</span>
    </button>
    <div v-if="m.thinkOpen" class="thinkbody"><StreamMd v-if="m.reasoning||m.reasoningNote" :text="m.reasoning||m.reasoningNote" :live="!!(m.taskId&&!m.taskDone)"/><div v-if="m.taskDispatch" class="msgnote">{{t('这里只显示折叠摘要，子 agent 思考全文在任务中心查看。')}}</div><pre v-if="m.taskTool" class="tasktool">{{m.taskTool}}</pre></div></div>
   <div v-if="m.attachments?.length" class="attrow">
    <template v-for="a in m.attachments" :key="a.id||a.name">
     <img v-if="a.kind==='image'" class="attimg" :src="a.url" :alt="a.name" :title="a.path">
     <video v-else-if="a.kind==='video'" class="attvid" :src="a.url" controls preload="metadata" :title="a.path"></video>
     <span v-else class="attchip" :title="a.path">{{a.kind==='audio'?'♪':'▣'}} {{a.name}} · {{fmtSize(a.size)}}</span>
    </template></div>
   <div v-if="m.quote" class="quotebar">{{t('引用{0}：',t(m.quote.who==='user'?'自己':'主 agent'))}}{{m.quote.text.slice(0,120)}}{{m.quote.text.length>120?'…':''}}</div>
   <div v-if="m.text" class="bubble" :class="{err:isErrorMsg(m)}"><StreamMd :text="m.text" :live="!!(m.taskId&&!m.taskDone)"/></div>
   <div v-else-if="m.taskId&&!m.taskDone" class="bubble taskwait">
    {{t(({queued:'已建任务，串行排队中…',planning:'规划中…',running:'子 agent 执行中…',
     waiting_approval:'等你审批，批完继续…'})[m.taskStatus]||'任务执行中…')}}
    <span class="msgnote">{{t('结论正文生成后显示在这里；思考只显示状态/字数/折叠摘要，全文在任务中心。')}}</span></div>
   <div v-if="m.proposal" class="proposalcard">
    <div class="proposalhead">
     <b>{{t(m.proposal.kind==='workflow_create'?'Workflow 创建提案':'执行提案')}} v{{m.proposal.version}}</b>
     <span class="chip" :class="proposalConfirmable(m)?'ok':''">{{t(PROPOSAL_STATUS[proposalStatus(m)]||proposalStatus(m))}}</span>
    </div>
    <div class="proposaltitle">{{m.proposal.title}}</div>
    <div v-if="m.proposal.objective" class="proposalobj">{{m.proposal.objective}}</div>
    <ol v-if="m.proposal.steps?.length" class="proposalsteps">
     <li v-for="st in m.proposal.steps" :key="st.id">{{st.title||st.detail}}
      <small v-if="st.depends_on?.length">{{t('（依赖 {0}）',st.depends_on.join(', '))}}</small>
      <small v-if="st.acceptance">{{t('验收：{0}',st.acceptance)}}</small></li>
    </ol>
    <div v-if="m.proposal.acceptance?.length" class="msgnote">{{t('验收标准：{0}',m.proposal.acceptance.join('；'))}}</div>
    <div v-if="m.proposal.permissions?.length" class="msgnote">{{t('请求权限：{0}',m.proposal.permissions.join(', '))}}</div>
    <div v-if="m.proposal.decision?.reason" class="msgnote">{{t('路线判定：{0}',m.proposal.decision.reason)}}</div>
    <div v-if="m.proposal.kind==='workflow_create'&&proposalStatus(m)==='created'" class="msgnote">{{t('已保存到配方库，未运行；去 Workflow 页载入画布后自行运行。')}}</div>
    <div v-else-if="m.proposal.kind==='workflow_create'" class="msgnote">{{t('确认后只创建保存 Workflow，不运行；运行由你之后自行决定。')}}</div>
    <div v-if="proposalConfirmable(m)" class="proposalrow">
     <button class="btn ok" :disabled="!!proposalBusy"
      @click="confirmProposal(m)">{{m.proposal.confirm_label||t(m.proposal.kind==='workflow_create'?'确认创建 Workflow':'确认并开始执行')}}</button>
     <button class="btn" :disabled="!!proposalBusy"
      @click="rejectProposal(m)">{{t('拒绝方案')}}</button>
     <span class="msgnote">{{t('未确认不会建任务、不会派发子 agent；改方案直接在下面说，会生成新版本。')}}</span>
    </div>
   </div>
   <div v-if="m.proposalNote" class="msgnote">{{m.proposalNote}}</div>
   <div v-if="isErrorMsg(m)&&hasPrevUser(i)" class="retryrow">
    <button class="retrybtn" :disabled="busy" :title="t('重发上一条提问（含附件）')"
     @click="retryMsg(i)">{{t('重试')}}</button>
    <span class="msgnote">{{t('重发上一条提问（含附件）')}}</span></div>
   <div class="msgactions">
    <button :title="t('复制这条消息')" @click="copyText(m.text)">{{t('复制')}}</button>
    <button :title="t('引用这条消息回复')" @click="quoteMsg(m)">{{t('引用')}}</button>
   </div>
   <div v-if="m.searchNote" class="msgnote">{{m.searchNote}}</div>
   <div v-if="m.taskId" class="msgnote num">{{t('任务 {0}',m.taskId)}}<span v-if="m.taskKind"> · {{m.taskKind==='workflow'?t('工作流'):m.taskKind}}</span><span v-if="m.taskStatus"> · {{m.taskAction&&!m.taskDone?m.taskAction:t(({queued:'排队中',planning:'规划中',running:'执行中',waiting_approval:'等审批',completed:'已完成',succeeded:'已完成',failed:'失败',cancelled:'已取消',unknown:'待确认'})[m.outcome==='partial'?'partial':m.taskStatus]||(m.outcome==='partial'?'部分完成':m.taskStatus))}}</span><span v-if="m.taskProgress!=null">{{t(' · 进度 {0}%',m.taskProgress)}}</span><span v-if="m.taskDurationMs!=null">{{t(' · 用时 {0}',fmtSecs(Math.round(m.taskDurationMs/1000)))}}</span><span v-else-if="m.taskElapsed">{{t(' · 已运行 {0}',m.taskElapsed)}}</span><span v-if="m.taskTokens"> · {{m.taskTokens}} tok</span><span v-if="m.taskErrorCode&&!m.taskDone"> · {{m.taskErrorCode}}</span><span v-if="m.taskEvent&&!m.taskDone">{{t(' · 最近事件 {0}',m.taskEvent)}}</span></div>
   <div v-if="m.taskId&&!m.taskDone&&m.taskProgress!=null" class="taskbar"><i :style="{width:m.taskProgress+'%'}"></i></div>
  </div>
  <div v-if="busy" class="msg agent">
   <div class="reasoning live">
    <button class="thinkhead" :title="t(live.open?'收起思考输出':'展开思考输出')"
     @click="live.open=!live.open">
     <span>{{liveLabel}}{{thinkSecs?t('（{0}）',fmtSecs(thinkSecs)):''}}</span>
     <span class="chev" :class="{open:live.open}">›</span>
     <span class="calltag">{{callLabel}}</span></button>
    <div v-if="liveDetail" class="livedetail num">{{liveDetail}}</div>
    <div v-if="live.open&&live.reasoning&&opt.deepThink" class="thinkbody livebody"><StreamMd :text="live.reasoning.slice(-8000)" live/></div>
    <div v-else-if="live.open&&!live.taskMode&&opt.deepThink&&live.phase==='thinking'"
     class="thinkbody">{{t('已检测到思考流，等待 reasoning 文本…')}}</div>
   </div>
   <div v-if="live.text" class="bubble livetext"><StreamMd :text="live.text" live/></div>
   <div v-else class="bubble typing"><i></i><i></i><i></i></div></div>
 </div>

 <div class="composer">
  <div v-if="pending.length" class="tray">
   <div v-for="p in pending" :key="p.key" class="trayitem" :class="{err:p.error}">
    <img v-if="p.kind==='image'&&(p.url||p.localUrl)" :src="p.url||p.localUrl" alt="">
    <span v-else class="trayicon">{{p.kind==='video'?'▶':p.kind==='audio'?'♪':'▣'}}</span>
    <span class="traymeta"><b>{{p.name}}</b>
     <small>{{p.error||(p.progress<100?t('上传中 {0}%',p.progress):t('{0} · 已传地址',fmtSize(p.size)))}}</small></span>
    <button class="trayx" :title="t('移除')" @click="removePending(p)">×</button>
   </div>
  </div>
  <div v-if="quoted" class="quotebar comp">{{t('引用{0}：',t(quoted.who==='user'?'自己':'主 agent'))}}{{quoted.text.slice(0,100)}}{{quoted.text.length>100?'…':''}}
   <button class="trayx" :title="t('取消引用')" @click="quoted=null">×</button></div>
  <textarea ref="ta" v-model="input" rows="1" @keydown="onKey" @input="autoGrow" @paste="onPaste"
   :placeholder="t(opt.taskMode?'说目标，先出方案和提案，确认后才执行…':'和模型讨论项目、拍板方案…（拖放/粘贴图片、视频、文件）')"></textarea>
  <div class="comprow">
   <button class="capsule" :class="{on:opt.deepThink}" @click="opt.deepThink=!opt.deepThink;save()"
    :title="t('深度思考开关')">◐ {{t('深度思考')}}</button>
   <select v-if="opt.deepThink" class="capsule sel" v-model="opt.thinking" @change="save()" :title="t('思考档位')">
    <option v-for="[v,label] in LEVELS" :key="v" :value="v">{{t(label)}}</option></select>
   <button class="capsule" :class="{on:opt.smartSearch,off:!meta.searchEnabled&&!demo}"
    @click="toggleSearch" :title="t(meta.searchEnabled?'智能搜索（SearXNG）':'智能搜索未启用')">◎ {{t('智能搜索')}}</button>
   <button class="capsule task" :class="{on:opt.taskMode}" @click="setTaskMode(!opt.taskMode)"
    :title="t('开=明确要执行，先出提案确认后派发；关=讨论，明确执行时才生成提案')">⚙ {{t('任务模式')}}{{t(opt.taskMode?'开':'关')}}</button>
   <div class="sp"></div>
   <span class="statstag num" :title="t(stats.estimated?'上下文为估算值，回复后按模型 usage 校准':'按模型 usage 实测')">
    {{t('⚡ {0} tok/s · 上下文 {1}',stats.tps||'—',ctxLabel)}}{{stats.estimated?t('（估算）'):''}}</span>
   <input ref="fileInput" type="file" multiple hidden
    accept="image/*,video/*,audio/*,.pdf,.txt,.md,.json,.csv,.zip,.log"
    @change="addFiles($event.target.files);$event.target.value=''">
   <button class="roundbtn" :title="t('上传图片/视频/文件')" @click="fileInput.click()">
    <svg viewBox="0 0 24 24"><path d="M21 12.5l-8.5 8.5a5.5 5.5 0 01-7.8-7.8L13 5a3.7 3.7 0 015.2 5.2l-8.2 8.2a1.85 1.85 0 01-2.6-2.6L14 9.2"/></svg></button>
   <button class="roundbtn send" :disabled="!canSend" :title="t('发送（Enter）')" @click="send">
    <svg viewBox="0 0 24 24"><path d="M12 19V5M5 12l7-7 7 7"/></svg></button>
  </div>
 </div>
 <div class="compfoot">
  <select class="footsel" :value="opt.workspace" @change="pickWorkspace" :title="t('工作区')">
   <option v-for="w in meta.workspaces" :key="w.id" :value="w.path">{{t(w.label)}} · {{w.path}}</option>
   <option v-if="opt.workspace&&!meta.workspaces.some(w=>w.path===opt.workspace)"
    :value="opt.workspace">{{t(opt.workspaceLabel)}} · {{opt.workspace}}</option>
   <option value="__custom">{{t('自定义路径…')}}</option></select>
  <select class="footsel" :value="opt.taskMode?'task':'discuss'"
   @change="setTaskMode($event.target.value==='task')" :title="t('模式')">
   <option value="discuss">{{t('讨论项目')}}</option><option value="task">{{t('工作模式')}}</option></select>
  <span class="modeltag num">{{modelLabel}} · {{opt.deepThink?opt.thinking:t('思考关')}} · {{modeLabel}}</span>
  <div class="sp"></div>
  <button class="newchat" @click="newChat">{{t('新对话')}}</button>
  <span class="hint">{{t('Enter 发送 · Shift+Enter 换行')}}</span>
 </div>
</div>
</template>
<style scoped>
.chatwrap{position:relative;width:100%;display:flex;flex-direction:column;
 height:100%;min-height:0;padding:var(--sp-0)}
.dropmask{position:absolute;inset:0;z-index:var(--z-5);display:grid;place-items:center;border:2px dashed var(--accent);
 border-radius:var(--radius-24);background:color-mix(in srgb,var(--accent) 10%,transparent);font-weight:700;
 color:var(--accent);pointer-events:none}
.msgs{flex:1;min-height:0;width:100%;overflow-y:auto;overflow-x:hidden;
 scrollbar-gutter:stable;padding:var(--sp-12) var(--sp-14) var(--sp-16);display:flex;flex-direction:column;
 align-items:center;gap:var(--sp-16)}
.msg{width:min(880px,100%);max-width:100%;min-width:0;display:flex;flex-direction:column;gap:var(--sp-6)}
.msg.user{align-items:flex-end}
.msg.agent{align-items:flex-start}
.msg.user .bubble{max-width:min(88%,760px)}
.bubble{white-space:pre-wrap;overflow-wrap:anywhere;word-break:break-word;
 line-height:1.65;min-width:0;max-width:100%}
.taskwait{color:var(--muted)}
.taskbar{width:min(420px,100%);height:6px;border-radius:var(--radius-99);background:var(--surface2);overflow:hidden}
.taskbar i{display:block;height:100%;border-radius:var(--radius-99);background:var(--accent);
 transition:width var(--dur-500) var(--ease)}
.msg.user .bubble{background:var(--surface2);border-radius:var(--radius-22);padding:var(--sp-10) var(--sp-16)}
.msg.agent .bubble{padding:var(--sp-2) var(--sp-4)}
.reasoning{font-size:var(--text-12-5);color:var(--muted);border-left:2px solid color-mix(in srgb,var(--line) 90%,transparent);
 padding:var(--sp-2) var(--sp-0) var(--sp-2) var(--sp-12);max-width:100%;min-width:0;overflow-wrap:anywhere;word-break:break-word}
.thinkhead{display:flex;align-items:center;gap:var(--sp-6);border:0;background:transparent;
 color:var(--muted);font-weight:650;font-size:var(--text-12-5);padding:var(--sp-2) var(--sp-0);text-align:left}
.thinkhead .chev{display:inline-block;transition:transform var(--dur-350) var(--spring);font-size:var(--text-15);line-height:1}
.thinkhead .chev.open{transform:rotate(90deg)}
.calltag{margin-left:var(--sp-8);font-weight:600;color:var(--accent);background:color-mix(in srgb,var(--accent) 10%,transparent);
 border-radius:var(--radius-999);padding:var(--sp-1) var(--sp-9);font-size:var(--text-11-5);white-space:nowrap}
.thinkbody{white-space:pre-wrap;overflow-wrap:anywhere;word-break:break-word;
 margin-top:var(--sp-6);max-height:240px;overflow-y:auto;overflow-x:hidden}
.livedetail{font-size:var(--text-11-5);color:var(--muted);margin-top:var(--sp-2)}
.livebody{max-height:200px}
.livetext{white-space:pre-wrap}
.reasoning.live .thinkhead{cursor:pointer}
.statstag{font-size:var(--text-12);color:var(--muted);white-space:nowrap}
.msgnote{font-size:var(--text-12);color:var(--muted);max-width:100%;
 overflow-wrap:anywhere;word-break:break-word}
.msg.agent .bubble.err{color:var(--err)}
.retryrow{display:flex;align-items:center;gap:var(--sp-8)}
.retrybtn{border:1px solid color-mix(in srgb,var(--err) 45%,transparent);background:var(--surface);
 color:var(--err);border-radius:var(--radius-999);padding:var(--sp-4) var(--sp-18);font-size:var(--text-13);font-weight:650;cursor:pointer}
.retrybtn:hover:not(:disabled){background:color-mix(in srgb,var(--err) 10%,transparent)}
.retrybtn:disabled{opacity:.5;cursor:not-allowed}
.attrow{display:flex;gap:var(--sp-8);flex-wrap:wrap;justify-content:flex-end}
.msg.agent .attrow{justify-content:flex-start}
.attimg{max-width:260px;max-height:200px;border-radius:var(--radius-16);border:1px solid var(--line)}
.attvid{max-width:340px;width:100%;border-radius:var(--radius-16);background:var(--black)}
.attchip{background:var(--surface2);border:1px solid var(--line);border-radius:var(--radius-12);
 padding:var(--sp-8) var(--sp-12);font-size:var(--text-12-5);font-weight:600;max-width:100%;
 overflow-wrap:anywhere;word-break:break-word}
.typing{display:inline-flex;gap:var(--sp-5);padding:var(--sp-10) var(--sp-6)}
.typing i{width:7px;height:7px;border-radius:var(--radius-round);background:var(--muted);animation:blink var(--dur-1200) infinite}
.typing i:nth-child(2){animation-delay:var(--dur-200)}.typing i:nth-child(3){animation-delay:var(--dur-400)}
@keyframes blink{0%,80%,100%{opacity:.25}40%{opacity:1}}
.composer{flex:none;width:min(880px,calc(100% - 28px));margin:var(--sp-0) auto;
 background:var(--surface);border:1px solid var(--line);border-radius:var(--radius-28);
 box-shadow:var(--shadow);padding:var(--sp-14) var(--sp-16) var(--sp-10)}
.composer:focus-within{border-color:color-mix(in srgb,var(--accent) 55%,var(--line))}
.composer textarea{width:100%;border:0;outline:none;resize:none;background:transparent;
 font:inherit;color:var(--ink);line-height:1.55;max-height:180px;padding:var(--sp-2) var(--sp-4)}
.tray{display:flex;gap:var(--sp-8);flex-wrap:wrap;padding:var(--sp-0) var(--sp-2) var(--sp-10)}
.trayitem{display:flex;align-items:center;gap:var(--sp-8);background:var(--surface2);border:1px solid var(--line);
 border-radius:var(--radius-14);padding:var(--sp-6) var(--sp-8) var(--sp-6) var(--sp-6);max-width:250px}
.trayitem.err{border-color:var(--err)}
.trayitem img{width:40px;height:40px;object-fit:cover;border-radius:var(--radius-9)}
.trayicon{width:40px;height:40px;display:grid;place-items:center;background:var(--surface);
 border-radius:var(--radius-9);color:var(--muted)}
.traymeta{display:flex;flex-direction:column;min-width:0}
.traymeta b{font-size:var(--text-12);white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
.traymeta small{font-size:var(--text-11);color:var(--muted)}
.trayx{border:0;background:transparent;color:var(--muted);font-size:var(--text-16);line-height:1;padding:var(--sp-2) var(--sp-4)}
.comprow{display:flex;align-items:center;gap:var(--sp-8);flex-wrap:wrap;margin-top:var(--sp-6)}
.comprow .sp,.compfoot .sp{flex:1}
.capsule{border:1px solid var(--line);background:var(--surface);color:var(--muted);
 border-radius:var(--radius-999);padding:var(--sp-6) var(--sp-14);font-size:var(--text-13);font-weight:600;transition:var(--dur-150)}
.capsule:hover{color:var(--ink);border-color:var(--muted)}
.capsule.on{background:color-mix(in srgb,var(--accent) 14%,transparent);
 border-color:color-mix(in srgb,var(--accent) 45%,transparent);color:var(--accent)}
.capsule.task.on{background:color-mix(in srgb,var(--ok) 15%,transparent);
 border-color:color-mix(in srgb,var(--ok) 45%,transparent);color:var(--ok)}
.capsule.off{opacity:.55}
.capsule.sel{appearance:none;padding-right:var(--sp-14);cursor:pointer}
.roundbtn{width:38px;height:38px;border-radius:var(--radius-round);border:0;background:transparent;color:var(--muted);
 display:grid;place-items:center;transition:var(--dur-150)}
.roundbtn svg{width:20px;height:20px;fill:none;stroke:currentColor;stroke-width:1.9;
 stroke-linecap:round;stroke-linejoin:round}
.roundbtn:hover{background:var(--surface2);color:var(--ink)}
.roundbtn.send{background:var(--accent);color:var(--accent-ink)}
.roundbtn.send:hover{filter:brightness(1.1);color:var(--accent-ink)}
.roundbtn.send:disabled{background:var(--surface2);color:var(--muted);cursor:not-allowed;filter:none}
.compfoot{flex:none;width:min(880px,calc(100% - 28px));margin:var(--sp-0) auto;
 display:flex;align-items:center;gap:var(--sp-8);flex-wrap:wrap;padding:var(--sp-6) var(--sp-6) var(--sp-8)}
.footsel{max-width:300px;border:1px solid var(--line);background:var(--surface);color:var(--muted);
 border-radius:var(--radius-999);padding:var(--sp-5) var(--sp-12);font-size:var(--text-12-5);font-weight:600}
.modeltag{font-size:var(--text-12);color:var(--muted)}
.newchat{border:0;background:transparent;color:var(--muted);font-size:var(--text-12-5);font-weight:650}
.newchat:hover{color:var(--ink)}
.hint{font-size:var(--text-12);color:var(--muted)}
/* ---- 左侧悬浮历史对话竖栏：收起窄 icon 列，悬浮弹簧展开 ----
   Teleport 到 body，避免父级入场动画 transform 劫持 fixed 定位；
   left = 左导航栏宽 76px + 10px 间距，贴着导航栏。 */
.histrail{position:fixed;left:calc(76px + 10px);top:84px;bottom:58px;z-index:var(--z-25);width:54px;
 display:flex;flex-direction:column;gap:var(--sp-4);padding:var(--sp-10) var(--sp-7);overflow:hidden;
 background:var(--glass);backdrop-filter:var(--glass-filter-hist);
 -webkit-backdrop-filter:var(--glass-filter-hist);
 border:1px solid color-mix(in srgb,var(--ink) 10%,transparent);border-radius:var(--radius-27);
 box-shadow:var(--shadow-histrail);
 transition:width var(--dur-580) var(--spring),box-shadow var(--dur-450) var(--ease),border-radius var(--dur-580) var(--spring),background var(--dur-400) var(--ease);
 animation:histIn var(--dur-650) var(--spring) both}
@keyframes histIn{from{opacity:0;transform:translateX(-26px) scale(.96)}}
.histrail.open{width:252px;border-radius:var(--radius-24);
 background:color-mix(in srgb,var(--surface) 88%,transparent);
 box-shadow:var(--shadow-histrail-open)}
.histhead,.histnew{display:flex;align-items:center;gap:var(--sp-10);flex:none;width:100%;
 border:0;background:transparent;color:var(--muted);padding:var(--sp-5) var(--sp-4);text-align:left}
.histicon,.histnewicon{flex:none;width:32px;height:32px;display:grid;place-items:center;
 border-radius:var(--radius-round);transition:transform var(--dur-550) var(--spring),background var(--dur-300),color var(--dur-300)}
.histicon svg,.histnewicon svg{width:19px;height:19px;fill:none;stroke:currentColor;
 stroke-width:1.9;stroke-linecap:round;stroke-linejoin:round}
.histrail.open .histicon{transform:rotate(-24deg);color:var(--hist)}
.histlabel{flex:1;white-space:nowrap;font-weight:700;font-size:var(--text-13);color:var(--ink);
 opacity:0;transform:translateX(-10px);transition:opacity var(--dur-300) var(--ease) var(--dur-50),transform var(--dur-500) var(--spring) var(--dur-50)}
.histrail.open .histlabel{opacity:1;transform:none}
.histcount{flex:none;white-space:nowrap;font-size:var(--text-11);font-weight:700;color:var(--muted);
 background:var(--surface2);border-radius:var(--radius-999);padding:var(--sp-1) var(--sp-8);
 opacity:0;transform:scale(.6);transition:opacity var(--dur-300) var(--ease),transform var(--dur-500) var(--spring)}
.histrail.open .histcount{opacity:1;transform:none}
.histlist{flex:1;min-height:0;overflow-y:auto;overflow-x:hidden;display:flex;
 flex-direction:column;gap:var(--sp-3);padding:var(--sp-4) var(--sp-0);scrollbar-width:none}
.histlist::-webkit-scrollbar{display:none}
.histitem{position:relative;display:flex;align-items:center;gap:var(--sp-10);flex:none;width:100%;
 border:0;background:transparent;color:var(--ink);text-align:left;
 padding:var(--sp-5) var(--sp-4);border-radius:var(--radius-16);
 transition:background var(--dur-300) var(--ease),transform var(--dur-450) var(--spring)}
.histitem:hover{background:color-mix(in srgb,var(--ink) 6%,transparent)}
.histrail.open .histitem:hover{transform:translateX(3px)}
.histitem:active{transform:scale(.97)}
.histitem.on{background:color-mix(in srgb,var(--hist) 13%,transparent)}
.histdot{flex:none;width:32px;height:32px;display:grid;place-items:center;border-radius:var(--radius-round);
 background:var(--surface2);color:var(--muted);font-size:var(--text-13);font-weight:750;
 transition:transform var(--dur-550) var(--spring),background var(--dur-300),color var(--dur-300),box-shadow var(--dur-350)}
.histitem:hover .histdot{transform:scale(1.12)}
.histitem.on .histdot{background:var(--hist);color:var(--white);transform:scale(1.06);
 box-shadow:var(--shadow-hist-on)}
.histmeta{flex:1;min-width:0;width:168px;display:flex;flex-direction:column;
 opacity:0;transform:translateX(-12px);pointer-events:none;
 transition:opacity var(--dur-280) var(--ease) var(--dur-40),transform var(--dur-520) var(--spring) var(--dur-40)}
.histrail.open .histmeta{opacity:1;transform:none;pointer-events:auto}
.histmeta b{white-space:nowrap;overflow:hidden;text-overflow:ellipsis;
 font-size:var(--text-13);font-weight:650;line-height:1.35}
.histitem.on .histmeta b{color:var(--hist)}
.histmeta small{white-space:nowrap;font-size:var(--text-11);color:var(--muted)}
.histdel{flex:none;width:22px;height:22px;display:grid;place-items:center;border-radius:var(--radius-round);
 color:var(--muted);font-size:var(--text-15);line-height:1;opacity:0;transform:scale(.6);
 transition:opacity var(--dur-250),transform var(--dur-450) var(--spring),background var(--dur-250),color var(--dur-250)}
.histrail.open .histitem:hover .histdel{opacity:1;transform:none}
.histdel:hover{background:color-mix(in srgb,var(--err) 14%,transparent);color:var(--err)}
.histempty{white-space:nowrap;color:var(--muted);font-size:var(--text-12);padding:var(--sp-8) var(--sp-10);margin:var(--sp-0);
 opacity:0;transition:opacity var(--dur-300)}
.histrail.open .histempty{opacity:1}
.histnew{margin-top:auto;border-top:1px solid color-mix(in srgb,var(--ink) 9%,transparent);
 padding-top:var(--sp-11)}
.histnewicon{background:var(--hist);color:var(--white);
 box-shadow:var(--shadow-hist-new)}
.histnew:hover .histnewicon{transform:rotate(90deg) scale(1.1)}
.histnew:active .histnewicon{transform:rotate(90deg) scale(.94)}
.histnew .histlabel{color:var(--hist)}
@media(max-width:820px){.histrail{left:10px;top:70px;bottom:118px}}
@media(max-width:640px){.msg{max-width:96%}.footsel{max-width:170px}.hint{display:none}
 .histrail.open{width:min(252px,78vw)}
 .attimg{max-width:min(260px,78vw)}.composer{padding:var(--sp-11) var(--sp-12) var(--sp-8);border-radius:var(--radius-22)}
 .capsule{padding:var(--sp-5) var(--sp-11);font-size:var(--text-12)}.msgs{padding:var(--sp-8) var(--sp-10) var(--sp-12);gap:var(--sp-12)}
 .composer,.compfoot{width:calc(100% - 16px)}
 .trayitem{max-width:min(250px,82vw)}.roundbtn{width:34px;height:34px}}
.proposalcard{border-left:3px solid var(--accent);padding:var(--sp-4) var(--sp-0) var(--sp-4) var(--sp-16);
 display:flex;flex-direction:column;gap:var(--sp-8);max-width:100%}
.proposalhead{display:flex;align-items:center;gap:var(--sp-8);flex-wrap:wrap}
.proposaltitle{font-weight:700}
.proposalobj{color:var(--muted)}
.proposalsteps{margin:var(--sp-0);padding-left:var(--sp-20);
 display:flex;flex-direction:column;gap:var(--sp-4)}
.proposalsteps small{color:var(--muted);margin-left:var(--sp-6)}
.proposalrow{display:flex;align-items:center;gap:var(--sp-10);flex-wrap:wrap;
 margin-top:var(--sp-4)}
</style>
<style>
/* 对话中心 markdown 节奏：段间距 0.618em（约 0.618 个字符），
   标题/列表/代码块/引用/表格/分隔线同一节奏。只作用于
   .chatwrap 内，不影响任务中心/知识库共用的全局 .md。 */
.chatwrap .md{white-space:normal}
.chatwrap .thinkbody{white-space:normal}
.chatwrap .md p{margin:var(--sp-0) var(--sp-0) var(--sp-0-618-em)}
.chatwrap .md p:last-child{margin-bottom:var(--sp-0)}
.chatwrap .md h1,.chatwrap .md h2,.chatwrap .md h3,.chatwrap .md h4{margin:var(--sp-0-618-em) var(--sp-0) var(--sp-0-309-em)}
.chatwrap .md h1:first-child,.chatwrap .md h2:first-child,.chatwrap .md h3:first-child,.chatwrap .md h4:first-child{margin-top:var(--sp-0)}
.chatwrap .md ul,.chatwrap .md ol{margin:var(--sp-0) var(--sp-0) var(--sp-0-618-em)}
.chatwrap .md li{margin:var(--sp-0) var(--sp-0) var(--sp-0-309-em)}
.chatwrap .md li:last-child{margin-bottom:var(--sp-0)}
.chatwrap .md pre,.chatwrap .md .codeblock,.chatwrap .md blockquote,.chatwrap .md .mdtable,.chatwrap .md hr{margin:var(--sp-0-618-em) var(--sp-0)}
.chatwrap .md pre:first-child,.chatwrap .md .codeblock:first-child,.chatwrap .md blockquote:first-child,.chatwrap .md .mdtable:first-child{margin-top:var(--sp-0)}
.chatwrap .md pre:last-child,.chatwrap .md .codeblock:last-child,.chatwrap .md blockquote:last-child,.chatwrap .md .mdtable:last-child{margin-bottom:var(--sp-0)}
.chatwrap .md blockquote{padding-top:var(--sp-0-309-em);padding-bottom:var(--sp-0-309-em)}
.chatwrap .md .math-block{padding:var(--sp-0-309-em) var(--sp-0)}
.md p{margin:var(--sp-0-35-em) var(--sp-0)}.md p:first-child{margin-top:var(--sp-0)}.md p:last-child{margin-bottom:var(--sp-0)}
.md h1,.md h2,.md h3,.md h4{margin:var(--sp-0-7-em) var(--sp-0) var(--sp-0-35-em);line-height:1.3}
.md h1{font-size:var(--text-1-35-em)}.md h2{font-size:var(--text-1-22-em)}.md h3{font-size:var(--text-1-1-em)}
.md ul,.md ol{margin:var(--sp-0-35-em) var(--sp-0);padding-left:var(--sp-1-4-em)}.md li{margin:var(--sp-0-18-em) var(--sp-0)}
.md{min-width:0;max-width:100%;overflow-wrap:anywhere;word-break:break-word}
.md code{background:color-mix(in srgb,var(--ink) 9%,transparent);border-radius:var(--radius-6);padding:var(--sp-0-1-em) var(--sp-0-38-em);font-size:var(--text-0-92-em);overflow-wrap:anywhere;word-break:break-word}
.md pre{background:color-mix(in srgb,var(--ink) 8%,transparent);border-radius:var(--radius-12);padding:var(--sp-12) var(--sp-14);overflow-x:auto;overflow-y:hidden;margin:var(--sp-0-5-em) var(--sp-0);max-width:100%}
.md pre code{background:none;padding:var(--sp-0);white-space:pre;overflow-wrap:normal;word-break:normal}
.md blockquote{margin:var(--sp-0-5-em) var(--sp-0);padding:var(--sp-0-2-em) var(--sp-0) var(--sp-0-2-em) var(--sp-12);border-left:3px solid var(--accent);color:var(--muted)}
.md a{color:var(--accent);text-decoration:underline;text-underline-offset:2px}
.md hr{border:0;border-top:1px solid var(--line);margin:var(--sp-0-8-em) var(--sp-0)}
.md .mdtable{overflow-x:auto;margin:var(--sp-0-55-em) var(--sp-0);border:1px solid var(--line);border-radius:var(--radius-12);scrollbar-width:thin}
.md table{border-collapse:collapse;width:100%;font-size:var(--text-0-94-em)}
.md th,.md td{padding:var(--sp-7) var(--sp-11);border-bottom:1px solid var(--line);text-align:left;vertical-align:top;white-space:normal;overflow-wrap:anywhere;word-break:break-word}
.md thead th{background:color-mix(in srgb,var(--ink) 6%,transparent);font-weight:700}
.md tbody tr:last-child td{border-bottom:0}
.md tbody tr{transition:background var(--dur-200)}.md tbody tr:hover{background:color-mix(in srgb,var(--ink) 4%,transparent)}
.md .math-block{overflow-x:auto;padding:var(--sp-0-4-em) var(--sp-0);text-align:center}
.md .katex{font-size:var(--text-1-05-em)}
</style>
<style>
.msgactions{display:flex;gap:var(--sp-4);opacity:0;transition:opacity var(--dur-200)}
.msg:hover .msgactions{opacity:1}
.msgactions button{border:1px solid var(--line);background:var(--surface);color:var(--muted);
 border-radius:var(--radius-999);padding:var(--sp-2) var(--sp-10);font-size:var(--text-12);cursor:pointer}
.msgactions button:hover{color:var(--ink);filter:brightness(.96)}
.quotebar{border-left:3px solid var(--accent);background:color-mix(in srgb,var(--accent) 8%,transparent);
 border-radius:var(--radius-8);padding:var(--sp-6) var(--sp-10);font-size:var(--text-12-5);color:var(--muted);max-width:100%;
 overflow-wrap:anywhere;word-break:break-word;white-space:pre-wrap}
.quotebar.comp{display:flex;align-items:center;gap:var(--sp-8);margin-bottom:var(--sp-6)}
.md .codeblock{border:1px solid var(--line);border-radius:var(--radius-12);overflow:hidden;margin:var(--sp-0-5-em) var(--sp-0);max-width:100%;
 background:color-mix(in srgb,var(--ink) 6%,transparent)}
.md .codehead{display:flex;align-items:center;justify-content:space-between;padding:var(--sp-5) var(--sp-12);
 font-size:var(--text-12);color:var(--muted);border-bottom:1px solid var(--line)}
.md .codecopy{border:1px solid var(--line);background:var(--surface);color:var(--muted);
 border-radius:var(--radius-999);padding:var(--sp-2) var(--sp-10);font-size:var(--text-12);cursor:pointer}
.md .codecopy:hover{color:var(--ink)}
.md .codeblock pre{margin:var(--sp-0);border-radius:var(--radius-none);background:none}
.streammd{position:relative;min-width:0}
.streammd.live .md{animation:streamfade var(--dur-450) ease both}
@keyframes streamfade{from{opacity:.55;filter:blur(1.5px)}to{opacity:1;filter:none}}
.streamcaret{display:inline-block;width:8px;height:1.05em;margin-left:var(--sp-2);
 vertical-align:text-bottom;border-radius:var(--radius-2);background:var(--accent);
 animation:caretblink var(--dur-1000) steps(2,start) infinite}
@keyframes caretblink{to{visibility:hidden}}
.tasktool{white-space:pre-wrap;overflow-wrap:anywhere;font-family:var(--mono);
 font-size:var(--text-11-5);color:var(--muted);margin:var(--sp-8) var(--sp-0) var(--sp-0);max-height:140px;overflow:auto}
</style>
