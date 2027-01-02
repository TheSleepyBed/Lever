<!-- Diagnostics page: metrics, watchdog rows, structured event log. -->
<script setup>
import {computed,onMounted,reactive,ref} from 'vue'
import {api,apiErrorText} from '../api.js'
import {fmtTime,riskClass,riskLabel} from '../approvalFormat.js'
import {t} from '../i18n.js'
import {isNoisyLog} from '../logFormat.js'
import {useAppStore} from '../store.js'
const {S,toast,queueN,refreshStatus}=useAppStore()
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
/* Observability (GET /api/observability, obs.Report): model
   token/duration/errors, approval audit, retained call-chain
   records. Filters map 1:1 onto the endpoint's query params
   (task_id / workflow_id / kind / errors); approvals + summary
   in the report are global, only records are filtered. */
const fmtDuration=ms=>{if(ms==null||!isFinite(ms))return'—'
 const sec=Math.round(ms/1000)
 if(sec<60)return sec+'s'
 if(sec<3600)return Math.floor(sec/60)+'m '+(sec%60)+'s'
 return Math.floor(sec/3600)+'h '+Math.floor(sec%3600/60)+'m'}
const fmtMs=ms=>{if(ms==null||!isFinite(ms))return'—'
 if(ms<1000)return Math.round(ms)+'ms'
 if(ms<60000)return (ms/1000).toFixed(1)+'s'
 return fmtDuration(ms)}
const fmtNum=n=>n==null?'—':Number(n).toLocaleString()
const fmtMB=n=>n==null||!isFinite(n)?'—':Number(n).toFixed(1)
const obs=ref(null),obsLoading=ref(false),obsError=ref('')
const obsFilter=reactive({task_id:'',workflow_id:'',kind:'all',errors:false})
const obsKinds=['model','tool','agent','approval','event','browser_error']
async function loadObs(){
 if(S.demo)return
 obsLoading.value=true
 const q=new URLSearchParams({limit:'200'})
 if(obsFilter.task_id.trim())q.set('task_id',obsFilter.task_id.trim())
 if(obsFilter.workflow_id.trim())q.set('workflow_id',obsFilter.workflow_id.trim())
 if(obsFilter.kind!=='all')q.set('kind',obsFilter.kind)
 if(obsFilter.errors)q.set('errors','1')
 try{const r=await api('/api/observability?'+q)
  if(r.ok){obs.value=r.data;obsError.value=''}
  else obsError.value=apiErrorText(r,'可观测数据加载失败')}
 catch(e){obsError.value=t('可观测数据加载失败：{0}',e.message)}
 finally{obsLoading.value=false}}
function refreshObs(){
 if(S.demo)return toast(t('演示模式不拉取可观测数据'))
 loadObs().then(()=>{if(!obsError.value)toast(t('可观测已刷新'))})}
function clearObsFilter(){
 Object.assign(obsFilter,{task_id:'',workflow_id:'',kind:'all',errors:false})
 loadObs()}
const obsFiltered=computed(()=>!!(obsFilter.task_id.trim()||
 obsFilter.workflow_id.trim()||obsFilter.kind!=='all'||obsFilter.errors))
const obsModel=computed(()=>obs.value?.model||null)
const obsModelRows=computed(()=>Object.entries(obsModel.value?.models||{})
 .map(([id,m])=>({id,...m})).sort((a,b)=>(b.calls||0)-(a.calls||0)))
const obsTokenTotal=computed(()=>obsModel.value?
 (obsModel.value.prompt_tokens||0)+(obsModel.value.completion_tokens||0):null)
const obsAvgMs=computed(()=>obsModel.value?.calls?
 obsModel.value.total_duration_ms/obsModel.value.calls:null)
const obsRecords=computed(()=>obs.value?.records||[])
const obsSummary=computed(()=>obs.value?.record_summary||
 {retained:0,dropped:0,by_kind:{},errors:0})
const obsKindCounts=computed(()=>Object.entries(obsSummary.value.by_kind||{})
 .sort((a,b)=>b[1]-a[1]))
const obsErrorCounts=computed(()=>Object.entries(obsSummary.value.by_error_code||{})
 .sort((a,b)=>b[1]-a[1]))
const obsApprovals=computed(()=>obs.value?.approvals||{counts:{},recent:[]})
const obsApprovalCounts=computed(()=>Object.entries(obsApprovals.value.counts||{})
 .sort((a,b)=>b[1]-a[1]))
const obsApprovalTotal=computed(()=>obsApprovalCounts.value
 .reduce((n,[,c])=>n+c,0))
const statusChip=(status,errorCode)=>{
 if(errorCode||['failed','error','rejected','expired','cancelled']
  .includes(status))return'err'
 if(['pending','needs_approval','waiting'].includes(status))return'warn'
 if(['ok','approved','completed','success','done'].includes(status))return'ok'
 return''}
const kindChip=kind=>({model:'info',agent:'ok',approval:'warn',browser_error:'err'})[kind]||''
const traceText=r=>{const tr=r.trace||{}
 return[['task',tr.task_id],['parent',tr.parent_task_id],
  ['workflow',tr.workflow_id],['node',tr.node_id],
  ['session',tr.session_id],['approval',tr.approval_id],
  ['holder',tr.holder]].filter(([,v])=>v)
  .map(([k,v])=>k+'='+v).join(' ')}
const approvalTrace=a=>[['workflow',a.workflow_id],['node',a.node_id],
 ['task',a.task_id]].filter(([,v])=>v).map(([k,v])=>k+'='+v).join(' ')
onMounted(loadObs)
</script>
<template>
<div>
 <div class="grid diagmetrics u-mb-14">
  <div class="card"><div class="muted small">{{t('常驻内存')}}</div><div class="big num">{{fmtMB(S.metrics.rss_mb??S.system.rss_mb??S.metrics.rss)}} MiB</div></div>
  <div class="card"><div class="muted small">{{t('队列深度')}}</div><div class="big num">{{S.system.queue_depth??S.metrics.queue_depth??queueN}}</div></div>
  <div class="card"><div class="muted small">{{t('待审批')}}</div><div class="big num">{{S.approvals.length}}</div></div>
  <div class="card"><div class="muted small">{{t('运行时间')}}</div><div class="big num">{{S.metrics.uptime||(S.system.uptime_s?fmtDuration(S.system.uptime_s*1000):'—')}}</div></div>
  <div class="card"><div class="muted small">{{t('今日 token')}}</div><div class="big num">{{S.metrics.tokens_today||'—'}}</div></div>
  <div class="card"><div class="muted small">{{t('平均时延')}}</div><div class="big num">{{S.metrics.avg_latency||'—'}}</div></div>
 </div>
 <div v-if="watchdogRows.total" class="card u-mb-14">
  <div class="row"><h3 class="u-flex-1">Watchdog</h3>
   <span class="chip" :class="watchdogRows.bad.length?'err':'ok'">
    {{watchdogRows.bad.length?t('{0} 项异常',watchdogRows.bad.length):t('全部正常')}}</span>
   <span class="muted small num">{{watchdogRows.okN}}/{{watchdogRows.total}} {{t('正常')}}<span v-if="watchdogRows.at"> · {{fmtTime(watchdogRows.at)}}</span></span></div>
  <div v-for="r in watchdogRows.bad" :key="r.component" class="small taskpre">
   <b>{{r.component}}</b> · {{r.status}}<span v-if="r.detail"> · {{r.detail}}</span></div>
  <p v-if="!watchdogRows.bad.length" class="muted small u-m-4-0-0">
   {{t('正常组件已折叠，心跳/watchdog 事件在日志里合并计数不刷屏。')}}</p></div>
 <div class="card u-mb-14"><div class="row"><h3 class="u-flex-1">{{t('可观测')}}</h3>
  <span v-if="obs?.generated_at" class="muted small num">{{fmtTime(obs.generated_at)}}</span>
  <button class="btn sm" :disabled="obsLoading" @click="refreshObs">
   {{obsLoading?t('刷新中…'):t('刷新')}}</button></div>
  <div class="diagfilters">
   <input class="inp diagsearch" v-model="obsFilter.task_id" placeholder="task_id"
    aria-label="task_id" @keyup.enter="loadObs">
   <input class="inp diagsearch" v-model="obsFilter.workflow_id" placeholder="workflow_id"
    aria-label="workflow_id" @keyup.enter="loadObs">
   <select class="inp diagselect" v-model="obsFilter.kind" :aria-label="t('记录类型')"
    @change="loadObs">
    <option value="all">{{t('全部类型')}}</option>
    <option v-for="k in obsKinds" :key="k" :value="k">{{k}}</option></select>
   <label class="row small u-gap-6">
    <span class="switch"><input type="checkbox" v-model="obsFilter.errors"
     @change="loadObs"><i></i></span>
    {{t('仅错误')}}</label>
   <button v-if="obsFiltered" class="btn sm" @click="clearObsFilter">{{t('清除筛选')}}</button>
   <span v-if="obs" class="muted small num">{{t('{0} 条记录（上限 200，时间正序）',obsRecords.length)}}</span></div>
  <p v-if="obsError" class="small u-m-4-0-0"><span class="chip err">{{obsError}}</span></p>
  <p v-else-if="!obs" class="muted small u-m-4-0-0">
   {{t(S.demo?'演示模式不拉取可观测数据。':obsLoading?'载入中…':'暂无可观测数据，点刷新重试。')}}</p>
  <p v-if="obs?.metrics" class="muted small num u-m-4-0-0">
   {{t('队列')}} {{obs.metrics.queue_depth??'—'}} · {{t('待审批')}} {{obs.metrics.pending_approvals??'—'}}<span
    v-if="obs.metrics.bus_dropped!=null"> · {{t('事件总线丢弃')}} {{obs.metrics.bus_dropped}}</span></p>
 </div>
 <template v-if="obs">
 <div class="grid diagmetrics u-mb-14">
  <div class="card"><div class="muted small">{{t('模型调用')}}</div>
   <div class="big num">{{fmtNum(obsModel?.calls)}}</div>
   <div class="muted small num">{{obsModel?t('探针 {0} · 外部占用 {1} · 错误 {2}',obsModel.probes||0,obsModel.external_notes||0,obsModel.errors||0):t('未接入模型网关')}}</div></div>
  <div class="card"><div class="muted small">{{t('Token 合计')}}</div>
   <div class="big num">{{fmtNum(obsTokenTotal)}}</div>
   <div class="muted small num">{{t('输入')}} {{fmtNum(obsModel?.prompt_tokens)}} · {{t('输出')}} {{fmtNum(obsModel?.completion_tokens)}}</div></div>
  <div class="card"><div class="muted small">{{t('模型总耗时')}}</div>
   <div class="big num">{{fmtMs(obsModel?.total_duration_ms)}}</div>
   <div class="muted small num">{{t('平均')}} {{fmtMs(obsAvgMs)}}{{t('/次')}}<span
    v-if="obsModel?.last_holder"> · {{t('最近持有者')}} {{obsModel.last_holder}}</span><span
    v-if="obsModel?.last_error_class"> · {{t('最近错误')}} {{obsModel.last_error_class}}</span></div></div>
  <div class="card"><div class="muted small">{{t('调用链记录（保留）')}}</div>
   <div class="big num">{{fmtNum(obsSummary.retained)}}</div>
   <div class="muted small num">{{t('已淘汰')}} {{fmtNum(obsSummary.dropped)}} · {{t('本次返回')}} {{obsRecords.length}}</div></div>
  <div class="card"><div class="muted small">{{t('记录错误')}}</div>
   <div class="big num">{{fmtNum(obsSummary.errors)}}</div>
   <div class="row u-gap-6"><span v-for="[code,n] in obsErrorCounts" :key="code"
     class="chip err num">{{code}} ×{{n}}</span>
    <span v-if="!obsErrorCounts.length" class="muted small">{{t('无错误码')}}</span></div></div>
  <div class="card"><div class="muted small">{{t('审批审计')}}</div>
   <div class="big num">{{fmtNum(obsApprovalTotal)}}</div>
   <div class="muted small num">{{t('待审批')}} {{obsApprovals.counts?.pending||0}} · {{t('最近 {0} 条见下',obsApprovals.recent?.length||0)}}</div></div>
 </div>
 <div v-if="obsModelRows.length" class="card u-mb-14">
  <h3>{{t('分模型用量')}}</h3>
  <div class="obstable"><table class="tbl">
   <thead><tr><th>{{t('模型')}}</th><th>{{t('调用')}}</th><th>{{t('错误')}}</th><th>{{t('输入 token')}}</th>
    <th>{{t('输出 token')}}</th><th>{{t('总耗时')}}</th></tr></thead>
   <tbody><tr v-for="m in obsModelRows" :key="m.id">
    <td class="num">{{m.id}}</td><td class="num">{{fmtNum(m.calls)}}</td>
    <td class="num">{{fmtNum(m.errors)}}</td>
    <td class="num">{{fmtNum(m.prompt_tokens)}}</td>
    <td class="num">{{fmtNum(m.completion_tokens)}}</td>
    <td class="num">{{fmtMs(m.total_duration_ms)}}</td></tr></tbody>
  </table></div></div>
 <div class="card u-mb-14"><div class="row"><h3 class="u-flex-1">{{t('审批审计（最近）')}}</h3>
  <span v-for="[status,n] in obsApprovalCounts" :key="status"
   class="chip num" :class="statusChip(status)">{{status}} {{n}}</span></div>
  <div class="logbox diaglog">
   <div v-for="a in obsApprovals.recent" :key="a.id" class="logrow">
    <span class="logat num">{{fmtTime(a.decided_at||a.created_at)}}</span>
    <span class="chip logchip" :class="statusChip(a.status)">{{a.status}}</span>
    <span class="logmsg"><span class="num">{{a.id}}</span>
     <span v-if="approvalTrace(a)" class="muted num"> {{approvalTrace(a)}}</span>
     <span v-if="a.risk" class="chip" :class="riskClass(a.risk)">{{riskLabel(a.risk)}}</span>
     <span v-if="a.decided_by" class="muted"> · {{a.decided_by}}</span>
     <span class="muted num"> · {{t('创建')}} {{fmtTime(a.created_at)}}<span
      v-if="a.decided_at"> · {{t('决定')}} {{fmtTime(a.decided_at)}}</span></span></span>
   </div>
   <p v-if="!obsApprovals.recent?.length" class="muted u-m-0">{{t('暂无审批审计记录')}}</p>
  </div></div>
 <div class="card u-mb-14"><div class="row"><h3 class="u-flex-1">{{t('调用链记录')}}</h3>
  <span v-for="[kind,n] in obsKindCounts" :key="kind"
   class="chip num" :class="kindChip(kind)">{{kind}} {{n}}</span></div>
  <div class="logbox diaglog">
   <div v-for="(r,i) in obsRecords" :key="i+r.at+r.kind+r.name" class="logrow"
    :class="r.error_code||r.status==='failed'?'error':''">
    <span class="logat num">{{fmtTime(r.at)}}</span>
    <span class="chip logchip" :class="kindChip(r.kind)">{{r.kind}}</span>
    <span class="logmsg"><b v-if="r.name">{{r.name}}</b>
     <span v-if="r.status" class="chip" :class="statusChip(r.status,r.error_code)">{{r.status}}</span>
     <span v-if="r.error_code" class="chip err num">{{r.error_code}}</span>
     <span v-if="r.duration_ms" class="muted num"> {{fmtMs(r.duration_ms)}}</span>
     <span v-if="r.prompt_tokens||r.completion_tokens" class="muted num">
      token {{fmtNum(r.prompt_tokens||0)}}→{{fmtNum(r.completion_tokens||0)}}</span>
     <span v-if="r.detail" class="muted"> · {{r.detail}}</span>
     <span v-if="traceText(r)" class="muted num"> {{traceText(r)}}</span></span>
   </div>
   <p v-if="!obsRecords.length" class="muted u-m-0">
    {{t(obsFiltered?'当前筛选下无调用链记录。':'暂无调用链记录（重启后清空，耐久记录在日志/审批/任务存储里）。')}}</p>
  </div></div>
 </template>
 <div class="card"><div class="row"><h3 class="u-flex-1">{{t('事件日志')}}</h3>
  <button class="btn sm" @click="S.demo?toast(t('演示刷新')):refreshStatus().then(()=>toast(t('指标已刷新')))">{{t('刷新')}}</button>
  <button class="btn sm" @click="S.logs=[]">{{t('清空')}}</button>
  <a v-if="!S.demo" class="btn sm" href="/api/diagnostics">{{t('下载诊断包（脱敏）')}}</a></div>
  <div class="diagfilters">
   <div class="seg" role="tablist" :aria-label="t('日志级别')">
    <button v-for="lv in ['all','error','warn','info','debug']" :key="lv"
     :class="{on:diagFilter.level===lv}" @click="diagFilter.level=lv">
     {{lv==='all'?t('全部'):lv}}<span v-if="lv!=='all'" class="num"> {{diagLevelCount(lv)}}</span></button></div>
   <select class="inp diagselect" v-model="diagFilter.source" :aria-label="t('来源')">
    <option value="all">{{t('全部来源')}}</option>
    <option v-for="src in diagSources" :key="src" :value="src">{{src}}</option></select>
   <select class="inp diagselect" v-model="diagFilter.code" :aria-label="t('代码')">
    <option value="all">{{t('全部 code')}}</option>
    <option v-for="c in diagCodes" :key="c" :value="c">{{c}}</option></select>
   <input class="inp diagsearch" v-model="diagFilter.q" :placeholder="t('搜索日志…')">
   <label class="row small u-gap-6">
    <span class="switch"><input type="checkbox" v-model="diagFilter.showNoisy"><i></i></span>
    {{t('显示 watchdog/心跳')}}</label>
   <span class="muted small num">{{diagShown.length}}/{{S.logs.length}} {{t('条')}}</span></div>
  <div class="logbox diaglog">
   <div v-for="(l,i) in diagShown" :key="i+l.at+l.code" class="logrow" :class="l.level">
    <span class="logat num">{{l.at}}</span>
    <span class="chip logchip" :class="l.level==='error'?'err':l.level==='warn'?'warn':l.level==='info'?'info':''">{{l.level}}</span>
    <span class="logsrc num">{{l.source}}</span>
    <span class="logcode num">{{l.code}}</span>
    <span class="logmsg">{{l.message}}<span v-if="l.workflow_id||l.node_id" class="muted num"> {{[l.workflow_id,l.node_id].filter(Boolean).join('/')}}</span></span>
    <span v-if="l.count>1" class="chip num" :title="t('同类事件已合并')">×{{l.count}}</span>
   </div>
   <p v-if="!diagShown.length" class="muted u-m-0">
    {{t(S.logs.length?'当前筛选下无日志（watchdog/心跳默认折叠隐藏）。':'暂无事件')}}</p>
  </div></div>
</div>
</template>
<style scoped>
.big{font-size:var(--text-26);font-weight:750;letter-spacing:-.02em;margin-top:var(--sp-4)}
/* Six metrics read as 3x2, never 5+1 from auto-fill. */
.diagmetrics{grid-template-columns:repeat(3,minmax(0,1fr))}
@media(max-width:700px){.diagmetrics{grid-template-columns:repeat(2,minmax(0,1fr))}}
.obstable{overflow-x:auto;scrollbar-width:thin}
</style>
