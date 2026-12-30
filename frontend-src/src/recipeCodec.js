/* Recipe serialization shared by Canvas (import/export/subgraph),
 * RecipesPanel (library save) and CustomNodePanel (package from
 * canvas): one node projection + secret-stripping pass, so a saved
 * recipe is exactly what export would have written. Pure
 * functions of the canvas data passed in; no component state. */
import {clone} from './canvasStore.js'

const SECRET_KEYS=new Set(['api_key','apikey','api-key','password','passwd','secret',
 'token','access_token','refresh_token','auth_token','bearer','authorization','cookie',
 'private_key','access_key','credential','credentials','client_secret'])
function scrubSecretText(t){
 return t.replace(/Bearer\s+[A-Za-z0-9._~+/=-]{8,}/gi,'Bearer ***')
  .replace(/([?&](?:api[_-]?key|access_token|token|secret|password)=)[^&\s"']+/gi,'$1***')
  .replace(/\bsk-[A-Za-z0-9_-]{16,}\b/g,'sk-***')}
export function stripSecrets(v){
 if(Array.isArray(v))return v.map(stripSecrets)
 if(typeof v==='string')return scrubSecretText(v)
 if(v&&typeof v==='object'){const o={}
  for(const[k,val]of Object.entries(v)){
   if(SECRET_KEYS.has(k.toLowerCase()))continue
   if(['approved','_approved','_loop_depth','_prompt_stack','_workflow_id'].includes(k.toLowerCase()))continue
   if(k.toLowerCase()==='headers'&&typeof val==='string'){
    o[k]=scrubSecretText(val.split('\n').filter(l=>!/api[_-]?key|password|secret|token|authorization|cookie/i.test(l)).join('\n'));continue}
   o[k]=stripSecrets(val)}return o}
 return v}

/* Param definitions for export: prefer the definitions the canvas
   was loaded with (label/type/default/enum intact); fall back to
   reconstructing required params from surviving {{param.x}}
   placeholders + red-frame marks, so an unfilled template never
   exports as bare placeholders with no definition. Filled values
   already live in node objective/config/inputs and export as-is. */
export function deriveParams(nodes){
 const byName={}
 const scan=v=>{if(typeof v==='string')
   for(const m of v.matchAll(/\{\{param\.([\w-]+)\}\}/g))
    byName[m[1]]??={name:m[1],required:true}
  else if(Array.isArray(v))v.forEach(scan)
  else if(v&&typeof v==='object')Object.values(v).forEach(scan)}
 for(const n of nodes||[]){scan(n.objective);scan(n.config);scan(n.inputs)
  for(const m of n.missingParams||[])
   byName[m.name]={name:m.name,label:m.label||m.name,required:true}}
 return Object.values(byName)}

/* Custom definitions used by a node list (package inners and
   loop subgraphs included), approval pins stripped: the importer
   re-reviews external definitions. */
export function collectCustomDefs(nodes){
 const byId={}
 const walk=list=>{for(const n of list||[]){
  const def=n.type==='custom'?n.config?.custom_definition:null
  if(def&&def.id){byId[def.id]={...clone(def),approved_hash:undefined,
   created_at:undefined,updated_at:undefined}
   /* package: definitions used inside ride along too */
   for(const inner of def.execution?.workflow?.custom_nodes||[])
    if(inner?.id)byId[inner.id]={...clone(inner),approved_hash:undefined,
     created_at:undefined,updated_at:undefined}
   walk(def.execution?.workflow?.nodes)}
  walk(n.config?.subgraph?.nodes)}}
 walk(nodes);return Object.values(byId)}

export function buildRecipe(name,{nodes,edges,models,missing,workflowParams}){
 const params=workflowParams?.length?clone(workflowParams):deriveParams(nodes)
 const customDefsUsed=collectCustomDefs(nodes)
 return stripSecrets({name,version:1,
  ...(params.length?{params}:{}),
  ...(customDefsUsed.length?{custom_nodes:customDefsUsed}:{}),
  nodes:nodes.map(n=>({id:n.id,type:n.type,name:n.name,x:n.x,y:n.y,objective:n.objective,preset:n.preset,config:n.config||{},outputs:n.outputs,exposed:n.exposed!==false,
   ...(n.inputs&&Object.keys(n.inputs).length?{inputs:n.inputs}:{}),
   ...(n.role?{role:n.role}:{}),
   ...(n.timeout_ms?{timeout_ms:n.timeout_ms}:{})})),
  edges,models:models.map(m=>m.name),
  dependencies:missing.map(m=>({name:m.name,version:m.version||''}))})}

export function downloadJSON(name,obj){
 const a=document.createElement('a')
 a.href=URL.createObjectURL(new Blob([JSON.stringify(obj,null,2)],
  {type:'application/json'}))
 a.download=name;a.click();setTimeout(()=>URL.revokeObjectURL(a.href),2000)}
