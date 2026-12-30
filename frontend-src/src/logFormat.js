/* Diagnostic log normalisation: level/code/source classification
   and noisy-event folding for the diag page + event stream.
   Pure functions over log entries; the store owns S.logs and
   calls pushLog(S, raw) for every SSE event. */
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
export function normalizeLog(raw){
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
export const isNoisyLog=l=>l.source==='watchdog'||l.source==='heartbeat'||
 /watchdog|heartbeat/.test(l.type||'')
export function pushLog(S,raw){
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
