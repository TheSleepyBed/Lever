<!-- Task centre page: sub-agent + workflow task cards, stream output. -->
<script setup>
import {computed,nextTick,onUnmounted,reactive} from 'vue'
import {api} from '../api.js'
import {TASK_ST} from '../lib.js'
import {fmtTime} from '../approvalFormat.js'
import {t} from '../i18n.js'
import {renderMd} from '../markdown.js'
import {useAppStore} from '../store.js'
const store=useAppStore()
const {S,toast,loadLive,refreshStatus}=store
/* tasks / approvals */
async function cancelTask(t){t.status='cancelled'
 if(!S.demo)await api(`/api/tasks/${encodeURIComponent(t.id)}/cancel`,{method:'POST',body:'{}'})
 refreshStatus()}
async function retryTask(tk){if(S.demo)return toast(t('演示重试'))
 const r=await api(`/api/tasks/${encodeURIComponent(tk.id)}/retry`,{method:'POST',body:'{}'})
 toast(r.ok?t('已缩小范围重试：{0}',r.data?.id||''):t('重试失败'));loadLive()}
/* ---- 任务中心归一化：子任务 + 工作流任务（kind=workflow）同列 ----
   读后端 progress/error/error_code/duration_ms/tokens_used/kind/output，
   缺失优雅降级：进度未知走不确定进度条、时间/token 显示 — 不编造。 */
const asTxt=v=>typeof v==='string'?v:(v==null?'':String(v))
function errTxtOf(...vals){for(const v of vals){
 if(typeof v==='string'&&v.trim())return v
 if(v&&typeof v==='object'&&(v.message||v.code))
  return[v.code,v.message].filter(Boolean).join('：')}return''}
function envelopeTxtOf(text){
 const t=(text||'').trim();if(!t.startsWith('{')||!t.includes('"status"'))return text||''
 try{const o=JSON.parse(t);return asTxt(o.body)||asTxt(o.summary)||''}catch(e){return ''}}
function outputTxtOf(out){if(!out)return''
 if(typeof out==='string')return envelopeTxtOf(out)
 if(typeof out==='object')return asTxt(out.body)||asTxt(out.content)||asTxt(out.text)||
  asTxt(out.summary)||''
 return''}
const asList=v=>Array.isArray(v)?v.filter(x=>typeof x==='string'&&x.trim()):[]
function structuredOf(t,result){
 const pick=k=>asList(t[k]).length?asList(t[k]):asList(result[k])
 return{body:asTxt(t.body)||asTxt(result.body),report:asTxt(t.report)||asTxt(result.report),
  findings:pick('findings'),changedFiles:pick('changed_files'),tests:pick('tests'),
  unresolved:pick('unresolved'),errors:pick('errors'),artifacts:pick('artifacts'),
  outcome:asTxt(t.outcome)||asTxt(result.outcome),
  resultStatus:asTxt(t.result_status)||asTxt(result.result_status)}}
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
  output:asTxt(t.report)||asTxt(result.report)||asTxt(t.body)||asTxt(result.body)||outputTxtOf(output)||asTxt(result.summary)||envelopeTxtOf(asTxt(t.content)),
  structured:structuredOf(t,result),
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
   nodes:S.nodes,action:t('演示工作流（画布节点进度）')},'workflow'))
 const rank={running:0,planning:1,waiting_approval:2,queued:3,failed:4,unknown:5}
 return rows.sort((a,b)=>(rank[a.status]??6)-(rank[b.status]??6)||
  String(b.updatedAt||b.createdAt).localeCompare(String(a.updatedAt||a.createdAt)))})
async function cancelRow(row){
 if(row.kind==='workflow'){
  if(S.demo)return toast(t('演示取消'))
  const r=await api(`/api/workflows/${encodeURIComponent(row.id)}/cancel`,
   {method:'POST',body:'{}'})
  toast(r.ok?t('工作流已取消'):(r.error?.message||t('取消失败')))
  return refreshStatus()}
 await cancelTask(row.raw);refreshStatus()}
/* ---- 任务中心 v0.29：删除终态卡 + 子 agent 流式输出 ---- */
const TERMINAL_ST=['completed','succeeded','ok','failed','cancelled','unknown']
const deletable=row=>TERMINAL_ST.includes(row.status)
const deleteBusy=reactive({})
async function deleteRow(row){
 const key=row.kind+':'+row.id
 if(deleteBusy[key])return
 if(!confirm(t('删除这张任务卡？\n{0}\n删除后任务记录与流式输出一并清除，不能恢复。',row.title)))return
 deleteBusy[key]=true
 try{
  if(S.demo){S.tasks=S.tasks.filter(x=>x.id!==row.id)
   S.workflows=S.workflows.filter(x=>x.id!==row.id);return toast(t('已删除（演示）'))}
  const r=await api(`/api/tasks/${encodeURIComponent(row.id)}`,{method:'DELETE'})
  if(r.ok){S.tasks=S.tasks.filter(x=>x.id!==row.id)
   S.workflows=S.workflows.filter(x=>x.id!==row.id)
   delete streamState[key];toast(t('任务卡已删除'))}
  else toast(r.error?.message||t('删除失败（HTTP {0}）',r.status))
  refreshStatus()
 }catch(e){toast(t('删除失败：网络错误，结果未知，请刷新确认'))}
 finally{deleteBusy[key]=false}}
async function clearTerminal(){
 const rows=taskRows.value.filter(deletable)
 if(!rows.length)return toast(t('没有可清理的已结束任务'))
 if(!confirm(t('清理 {0} 张已结束任务卡？删除后不能恢复。',rows.length)))return
 let ok=0
 for(const row of rows){
  if(S.demo){ok++;continue}
  const r=await api(`/api/tasks/${encodeURIComponent(row.id)}`,{method:'DELETE'})
  if(r.ok)ok++}
 if(S.demo){const ids=new Set(rows.map(r=>r.id))
  S.tasks=S.tasks.filter(x=>!ids.has(x.id));S.workflows=S.workflows.filter(x=>!ids.has(x.id))}
 toast(t('已清理 {0}/{1} 张任务卡',ok,rows.length));refreshStatus()}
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
  if(!r.ok){st.error=r.error?.message||t('加载失败（HTTP {0}）',r.status);return}
  st.error=''
  if(row.kind==='workflow'){
   const runs=r.data?.runs||[]
   st.message=runs.map(run=>{
    const body=run.content||run.output_text||run.output?.summary||''
    const head=t('### 节点 {0}（{1}）',run.node_id,run.status)
    return body?head+'\n\n'+body:head}).join('\n\n')
   st.thought=runs.map(run=>run.reasoning||'').filter(Boolean).join('\n\n')
   st.tool=(r.data?.events||[]).slice().reverse()
    .map(e=>'['+(e.kind||e.type||'event')+'] '+(e.detail||'')).join('\n')
  }else{
   const stream=r.data?.stream||{}
   st.message=r.data?.report||r.data?.body||envelopeTxtOf(stream.message||r.data?.content||'')
   st.thought=stream.thought||r.data?.reasoning||''
   st.tool=stream.tool||''
   st.structured=structuredOf(r.data||{},r.data?.result||{})
   st.raw=asTxt(r.data?.result?.data?.raw)||''}
  st.at=Date.now()
  await nextTick()
  document.querySelectorAll('.taskstream-box').forEach(box=>{
   if(box.dataset.key===key&&box.dataset.stick!=='0')box.scrollTop=box.scrollHeight})
 }catch(e){st.error=t('加载失败：网络错误')}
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
    let out=env.body||env.summary
    const sec=(title,items,code)=>{if(Array.isArray(items)&&items.length)
     out+='\n\n**'+title+'**\n'+items.map(a=>'- '+(code?'`'+a+'`':a)).join('\n')}
    sec(t('发现'),env.findings);sec(t('改动文件'),env.changed_files,true)
    sec(t('测试证据（子 agent 报告）'),env.tests);sec(t('未解决'),env.unresolved)
    sec(t('错误'),env.errors);sec(t('产物'),env.artifacts,true)
    if(env.next_hint)out+='\n\n> '+env.next_hint
    return out}}catch(_){}}
 return text||''}
function streamScroll(ev){
 const box=ev.target
 box.dataset.stick=(box.scrollHeight-box.scrollTop-box.clientHeight<60)?'1':'0'}
async function refreshTasks(){
 if(S.demo)return toast(t('演示数据'))
 await refreshStatus();toast(t('任务已刷新'))}
const stChip=s=>{const v=TASK_ST[s]||[s,''];return [t(v[0]),v[1]]}
/* Shell status polling reloads open streams while this page is
   mounted (previously a direct call from App.refreshStatus). */
store.hooks.reloadOpenStreams=reloadOpenStreams
onUnmounted(()=>{if(store.hooks.reloadOpenStreams===reloadOpenStreams)
 delete store.hooks.reloadOpenStreams})
</script>
<template>
<div>
 <div class="row u-mb-14">
  <span class="muted small">{{t('子任务与工作流任务同列 · 进度/用时/token 以后端字段为准，缺失显示 —')}}</span>
  <div class="u-flex-1"></div>
  <button class="btn sm" @click="clearTerminal">{{t('清理已结束')}}</button>
  <button class="btn sm" @click="refreshTasks">{{t('刷新')}}</button></div>
 <div class="grid taskgrid">
  <div v-for="tk in taskRows" :key="tk.kind+':'+tk.id" class="card taskcard">
   <div class="row">
    <b class="tasktitle">{{tk.title}}</b>
    <span class="muted small">{{t(tk.kind==='workflow'?'工作流':'子任务')}}<span v-if="tk.role"> · {{tk.role}}</span></span>
    <span class="chip" :class="tk.structured?.outcome==='partial'?'warn':stChip(tk.status)[1]">{{tk.structured?.outcome==='partial'?t('部分完成'):stChip(tk.status)[0]}}</span>
    <div class="u-flex-1"></div>
    <button v-if="['queued','running','planning','waiting_approval'].includes(tk.status)"
     class="btn sm" @click="cancelRow(tk)">{{t('取消')}}</button>
    <button v-if="tk.status==='failed'&&tk.kind!=='workflow'" class="btn sm"
     @click="retryTask(tk.raw)">{{t('缩小范围重试')}}</button>
    <button v-if="deletable(tk)" class="btn sm danger"
     :disabled="deleteBusy[tk.kind+':'+tk.id]" @click="deleteRow(tk)">{{t('删除')}}</button>
   </div>
   <div class="muted small num taskmeta">{{tk.id}}<span v-if="tk.queue"> · {{t('排位')}} {{tk.queue}}</span><span v-if="tk.nodeCount"> · {{t('节点')}} {{tk.nodeDone}}/{{tk.nodeCount}}</span><span> · {{t('用时')}} {{tk.durationMs!=null?fmtDuration(tk.durationMs):(tk.elapsed||'—')}}</span><span> · {{tk.tokens}} tok</span><span v-if="tk.createdAt"> · {{fmtTime(tk.createdAt)}}</span></div>
   <div class="taskprogress" :class="{indeterminate:tk.progress==null,
     failed:['failed','unknown'].includes(tk.status),
     done:['completed','succeeded','ok'].includes(tk.status)}"
    role="progressbar" :aria-valuenow="tk.progress??undefined"
    aria-valuemin="0" aria-valuemax="100">
    <i :style="tk.progress!=null?{width:tk.progress+'%'}:{}"></i></div>
   <div class="muted small num">{{tk.progress!=null?t('进度 {0}%',tk.progress):t('进度 —（后端未返回）')}}<span v-if="tk.action"> · {{t(tk.action)}}</span></div>
   <div v-if="tk.error||tk.errorCode" class="taskerror">
    <b>{{t('失败原因')}}</b><span v-if="tk.errorCode" class="num"> [{{tk.errorCode}}]</span>
    <div class="taskpre">{{tk.error||t('（后端只给了错误码，无详细消息）')}}</div>
    <div v-if="tk.nextHint" class="small">{{t('下一步：')}}{{tk.nextHint}}</div></div>
   <details class="codebox taskstream" @toggle="toggleStream(tk,$event)">
    <summary>{{t('子 agent 输出')}}<span v-if="['running','planning'].includes(tk.status)" class="livedot"></span><span class="muted small">{{t('（流式，展开查看）')}}</span></summary>
    <div class="taskstream-box" :data-key="tk.kind+':'+tk.id" @scroll="streamScroll">
     <p v-if="streamOf(tk).loading&&!streamOf(tk).message" class="muted small">{{t('加载中…')}}</p>
     <p v-if="streamOf(tk).error" class="small u-text-err">{{streamOf(tk).error}}</p>
     <template v-if="streamOf(tk).tool">
      <div class="streamlabel">{{t('工具 / 动作')}}</div>
      <pre class="streamtool">{{streamOf(tk).tool}}</pre></template>
     <template v-if="streamOf(tk).thought">
      <div class="streamlabel">{{t('思考')}}</div>
      <div class="md taskmd streamthought" v-html="renderMd(streamOf(tk).thought)"></div></template>
     <template v-if="streamOf(tk).message">
      <div class="streamlabel">{{t('输出')}}</div>
      <div class="md taskmd" v-html="renderMd(streamDisplay(streamOf(tk).message))"></div></template>
     <p v-if="!streamOf(tk).loading&&!streamOf(tk).message&&!streamOf(tk).thought&&!streamOf(tk).tool&&!streamOf(tk).error"
      class="muted small">{{t(['running','planning','queued','waiting_approval'].includes(tk.status)?'子 agent 还没有输出，展开后会随轮询自动刷新。':'暂无流式输出记录（旧任务或未启动）。')}}</p>
    </div></details>
   <details v-if="tk.output&&tk.output!==tk.action" class="codebox">
    <summary>{{t('输出 / 结论')}}</summary><div class="md taskmd" v-html="renderMd(tk.output)"></div></details>
   <details v-if="tk.structured&&(tk.structured.findings.length||tk.structured.changedFiles.length||tk.structured.tests.length||tk.structured.unresolved.length||tk.structured.errors.length||tk.structured.artifacts.length)" class="codebox">
    <summary>{{t('结构化结果详情')}}</summary>
    <div class="md taskmd">
     <template v-if="tk.structured.findings.length"><p><b>{{t('发现')}}</b></p><ul><li v-for="x in tk.structured.findings" :key="x">{{x}}</li></ul></template>
     <template v-if="tk.structured.changedFiles.length"><p><b>{{t('改动文件')}}</b></p><ul><li v-for="x in tk.structured.changedFiles" :key="x"><code>{{x}}</code></li></ul></template>
     <template v-if="tk.structured.tests.length"><p><b>{{t('测试证据（子 agent 报告）')}}</b></p><ul><li v-for="x in tk.structured.tests" :key="x">{{x}}</li></ul></template>
     <template v-if="tk.structured.unresolved.length"><p><b>{{t('未解决')}}</b></p><ul><li v-for="x in tk.structured.unresolved" :key="x">{{x}}</li></ul></template>
     <template v-if="tk.structured.errors.length"><p><b>{{t('错误')}}</b></p><ul><li v-for="x in tk.structured.errors" :key="x">{{x}}</li></ul></template>
     <template v-if="tk.structured.artifacts.length"><p><b>{{t('产物')}}</b></p><ul><li v-for="x in tk.structured.artifacts" :key="x"><code>{{x}}</code></li></ul></template>
    </div></details>
   <details v-if="streamOf(tk).raw" class="codebox">
    <summary>{{t('原始记录（已脱敏）')}}</summary><pre class="streamtool">{{streamOf(tk).raw}}</pre></details>
  </div>
  <p v-if="!taskRows.length" class="muted">{{t('暂无任务，去对话中心说个目标。')}}</p>
 </div>
</div>
</template>
