/* Approval display formatting shared by ApprovalCard (canvas
 * pop-up) and the approval centre in App: risk words, source,
 * expiry, hash/detail text. Pure functions of the approval. */
export const fmtTime=v=>{if(!v)return '—';const d=new Date(v);return isNaN(d)?String(v):d.toLocaleString()}
export const detailText=a=>a?.detail==null?'':(typeof a.detail==='string'?a.detail:JSON.stringify(a.detail,null,2))
export const shortHash=h=>{const v=String(h||'');return v.length>16?v.slice(0,12)+'…':v}
export const riskChip=r=>({'L0':'ok','L1':'ok','L2':'warn','L3':'err','L4':'err'})[r]||'warn'
/* Risk values arrive as L0-L4 or side-effect words (read_only…):
   humanize both, never show a raw enum as a warning. */
export const RISK_WORDS={read_only:['只读','ok'],readonly:['只读','ok'],none:['无副作用','ok'],
 write:['写入','warn'],delete:['删除','err'],execute:['执行','err'],
 network:['联网','warn'],move:['移动','warn']}
export const riskLabel=r=>{const v=String(r||'L2')
 return RISK_WORDS[v]?.[0]||('风险 '+v)}
export const riskClass=r=>RISK_WORDS[String(r||'')]?.[1]||riskChip(r)
export const canAlways=a=>!!(a.action&&(a.path||a.files?.[0]))
export const approvalSource=a=>a.workflow_id?('工作流 '+a.workflow_id+(a.node_id?' / '+a.node_id:''))
 :(a.task_id||a.task)?('任务 '+(a.task_id||a.task)):'待审批'
export const expiryText=a=>{if(!a.expires_at)return '不过期（手动决定）'
 const ms=new Date(a.expires_at)-Date.now()
 if(ms<=0)return '已过期 '+fmtTime(a.expires_at)+'（fail-closed，不可批准）'
 const h=Math.floor(ms/3600000),m=Math.floor(ms%3600000/60000)
 return fmtTime(a.expires_at)+'（剩 '+(h?h+' 小时 ':'')+m+' 分钟）'}
