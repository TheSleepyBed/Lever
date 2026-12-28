<!-- Workflow canvas (Vue Flow): floating liquid-glass dock, node picker
     by category, saved-recipes panel, capability panel, recipe import/export. -->
<script setup>
import {computed,ref,watch,onMounted,onBeforeUnmount,nextTick} from 'vue'
import {VueFlow,Background,Controls,MiniMap} from '@xyflow/vue'
import '@xyflow/vue/dist/style.css'
import NodeCard from './NodeCard.vue'
import NodeParams from './NodeParams.vue'
import {defaultNode,normalizeNodeParams,syncBranchGates,portsFor,edgeBranch,validateNodeParams} from '../nodeSchema.js'
import {NODE_TYPES,NODE_CATEGORIES,PORT_COLOR,PORT_LABEL,api,parseRecipeLocal,previewToCanvas} from '../lib.js'
import {t} from '../i18n.js'
/* JSON clone: structuredClone throws DataCloneError on Vue reactive
   proxies (import preview, props) — that silently killed confirm. */
const clone=v=>v===undefined?undefined:JSON.parse(JSON.stringify(v))
const props=defineProps({nodes:Array,edges:Array,selected:String,missing:Array,models:Array,demo:Boolean,sideOpen:{type:Boolean,default:false},workflowParams:{type:Array,default:()=>[]},canvasEpoch:{type:Number,default:0},subgraphStack:{type:Array,default:()=>[]}})
const emit=defineEmits(['update:nodes','update:edges','select','run','toast','install','make','templates','example','update:sideOpen','update:workflowParams','update:subgraphStack'])
const mode=ref(new URLSearchParams(location.search).get('mode')==='form'?'form':'graph')
const tab=ref(new URLSearchParams(location.search).get('tab')||'params')
const search=ref('')
const pickerOpen=ref(false),pickerCat=ref(NODE_CATEGORIES[0].id)
/* Capability panel: same liquid-glass pop-out as saved recipes —
   hugs the dock's inner side with a 5px gap, same height as the dock.
   Hard switch: once open it stays pinned — no backdrop, so clicking
   the canvas / other nodes / other dock buttons never closes it
   (node clicks just re-target the params tab via `sel`). Only its
   own dock toggle, its ×, or leaving the canvas view (unmount,
   see onBeforeUnmount below) closes it. Opening saved recipes
   stacks that panel above it instead of closing it.
   recipesOpen is declared below; toggleCap only runs on click. */
function setSideCollapsed(v){emit('update:sideOpen',!v)}
async function toggleCap(){const open=!props.sideOpen
 if(open){recipesOpen.value=false;menuFor.value=null}
 emit('update:sideOpen',open)
 if(open){await nextTick();measureDock()}}
const legendOpen=ref(localStorage.getItem('pa-legend')!=='0')
function setLegend(v){legendOpen.value=v;localStorage.setItem('pa-legend',v?'1':'0')}
/* Floating liquid-glass dock: drag by the grip, snaps to the nearest
   canvas edge on release; expands downward from the grip in the upper
   half and upward in the lower half (left/right when docked top/bottom). */
const wrapRef=ref(null),wrapSize=ref({w:1200,h:700})
let savedDock={};try{savedDock=JSON.parse(localStorage.getItem('pa-dock')||'{}')}catch(_){}
const dock=ref({edge:['left','right','top','bottom'].includes(savedDock.edge)?savedDock.edge:'right',
 along:typeof savedDock.along==='number'?savedDock.along:92,collapsed:!!savedDock.collapsed})
const dragging=ref(null)
const dockVertical=computed(()=>dock.value.edge==='left'||dock.value.edge==='right')
const expandBack=computed(()=>dockVertical.value
 ?dock.value.along>wrapSize.value.h*.55:dock.value.along>wrapSize.value.w*.55)
/* Grip centre offset from the dock's leading edge (padding 7 + grip 20/2). */
/* Dock scale: settings slider (default 1.3), live via window event. */
const dockScale=ref(Math.min(2,Math.max(.7,parseFloat(localStorage.getItem('pa-dock-scale'))||1.3)))
addEventListener('pa-dock-scale',e=>{dockScale.value=e.detail;nextTick(measureDock)})
const GRIP_OFF=17
const dockStyle=computed(()=>{
 if(dragging.value)return{left:dragging.value.x+'px',top:dragging.value.y+'px',
  transform:'translate(-50%,-'+(17*dockScale.value/1.3)+'px)'}
 const lim=(dockVertical.value?wrapSize.value.h:wrapSize.value.w)-24
 const a=Math.max(24,Math.min(dock.value.along,lim)),s={[dock.value.edge]:'12px'}
 if(dockVertical.value){if(expandBack.value)s.bottom=(wrapSize.value.h-a-17*dockScale.value/1.3)+'px';else s.top=(a-17*dockScale.value/1.3)+'px'}
 else if(expandBack.value)s.right=(wrapSize.value.w-a-17*dockScale.value/1.3)+'px';else s.left=(a-17*dockScale.value/1.3)+'px'
 return s})
function persistDock(){localStorage.setItem('pa-dock',JSON.stringify(dock.value))}
function toggleDock(){dock.value.collapsed=!dock.value.collapsed;persistDock();
 if(recipesOpen.value||props.sideOpen){nextTick(measureDock);setTimeout(measureDock,600)}}
function dockDragStart(e){
 if(e.button!==undefined&&e.button!==0)return
 e.preventDefault();recipesOpen.value=false;menuFor.value=null
 /* capability panel is a hard switch: dragging the dock does not
    close it; it re-hugs the dock on drop (measureDock in `up`) */
 const r=wrapRef.value.getBoundingClientRect()
 const move=ev=>{dragging.value={
  x:Math.max(20,Math.min(r.width-20,ev.clientX-r.left)),
  y:Math.max(20,Math.min(r.height-20,ev.clientY-r.top))}}
 move(e)
 const up=()=>{removeEventListener('pointermove',move);removeEventListener('pointerup',up)
  const p=dragging.value;dragging.value=null;if(!p)return
  const d={left:p.x,right:r.width-p.x,top:p.y,bottom:r.height-p.y}
  dock.value.edge=Object.entries(d).sort((x,y)=>x[1]-y[1])[0][0]
  dock.value.along=(dock.value.edge==='left'||dock.value.edge==='right')?p.y:p.x
  persistDock();if(props.sideOpen)nextTick(measureDock)}
 addEventListener('pointermove',move);addEventListener('pointerup',up)}
/* Node picker opens inward from the dock, upward when the dock sits low. */
const pickerStyle=computed(()=>{
 const{w,h}=wrapSize.value,a=dock.value.along,s={}
 const up=dockVertical.value?a>h*.5:dock.value.edge==='bottom'
 if(dock.value.edge==='right')s.right='var(--dockoff)'
 else if(dock.value.edge==='left')s.left='var(--dockoff)'
 else s.left=Math.max(12,Math.min(a-320,w-700))+'px'
 if(up)s.bottom='16px';else s.top='16px'
 s.transformOrigin=(dock.value.edge==='right'?'right':dock.value.edge==='left'?'left':'center')
  +' '+(up?'bottom':'top')
 return s})
let wrapRO=null
onMounted(()=>{const measure=()=>{if(wrapRef.value)
  wrapSize.value={w:wrapRef.value.clientWidth,h:wrapRef.value.clientHeight}}
 measure();wrapRO=new ResizeObserver(measure)
 if(wrapRef.value)wrapRO.observe(wrapRef.value)})
onBeforeUnmount(()=>wrapRO?.disconnect())
const pickerTypes=computed(()=>NODE_CATEGORIES.find(c=>c.id===pickerCat.value)?.types||[])
const flowNodes=ref([]),flowEdges=ref([])
function syncNodes(){props.nodes.forEach(normalizeNodeParams)
 flowNodes.value=props.nodes.map(n=>({id:n.id,type:'card',
  position:{x:n.x,y:n.y},data:n,selected:n.id===props.selected}))}
/* Resolve an edge's concrete ports. Backend/template edges often
   carry only kind (e.g. envelope) with no handles: pick the
   same-kind port pair (preferring the declared kind) instead of
   falling back to each node type's default out/inn, which falsely
   flagged loaded workflows as type-mismatched. Explicit handles
   are honoured as-is, so a genuinely mismatched user edge still
   reports. */
function resolveEdge(e){const src=props.nodes.find(n=>n.id===e.from)
 const dst=props.nodes.find(n=>n.id===e.to)
 if(!src||!dst)return null
 const outs=portsFor(src).outputs,ins=portsFor(dst).inputs
 const branch=e.branch||e.source_port||edgeBranch(src,e.sourceHandle)
 let sh=e.sourceHandle||(outs.some(o=>o.id===branch)?branch:null),th=e.targetHandle
 if(!sh||!th){const pairs=outs.flatMap(o=>ins.filter(i=>i.kind===o.kind).map(i=>[o,i]))
   .filter(([o,i])=>(!sh||o.id===sh)&&(!th||i.id===th))
   .sort((a,b)=>((b[0].kind===e.kind)-(a[0].kind===e.kind))
    ||((a[0].kind==='envelope')-(b[0].kind==='envelope')))
  if(pairs[0]){sh=sh||pairs[0][0].id;th=th||pairs[0][1].id}}
 sh=sh||outs[0]?.id;th=th||ins[0]?.id
 const out=outs.find(o=>o.id===sh)?.kind||NODE_TYPES[src.type]?.out
 const inn=ins.find(i=>i.id===th)?.kind||NODE_TYPES[dst.type]?.inn
 return{src,dst,branch,sourceHandle:sh,targetHandle:th,out,inn,ok:out===inn}}
function syncEdges(){flowEdges.value=props.edges.map((e,i)=>{const r=resolveEdge(e)
  const src=r?.src,dst=r?.dst
  const kind=(r?.ok?r.out:e.kind)||NODE_TYPES[src?.type]?.out||'text'
  const flowing=src?.status==='running'||dst?.status==='running'
  return{id:'e'+i,source:e.from,target:e.to,animated:flowing,
   sourceHandle:r?.sourceHandle,targetHandle:r?.targetHandle,
   label:r?.branch||undefined,
   style:(()=>{if(r&&!r.ok)return{stroke:'#d92d20',strokeWidth:2.2,strokeDasharray:'6 4'}
    /* flowing edge: dashed + Vue Flow animated dash march */
    return flowing?{stroke:PORT_COLOR[kind],strokeWidth:3,strokeDasharray:'7 5'}
     :{stroke:PORT_COLOR[kind],strokeWidth:2.2}})(),
   markerEnd:{type:'arrowclosed',color:PORT_COLOR[kind]}}})}
syncNodes();syncEdges()
watch(()=>props.nodes,syncNodes);watch(()=>props.edges,syncEdges)
watch(()=>props.selected,id=>flowNodes.value.forEach(f=>f.selected=f.id===id))
function onDragStop(e){const n=props.nodes.find(x=>x.id===e.node.id)
 if(n){n.x=e.node.position.x;n.y=e.node.position.y}}
const stats=computed(()=>`${props.nodes.length} 个节点 · ${new Set(props.nodes.map(n=>n.type)).size} 种类型 · ${props.edges.length} 条连接`)
/* Top overall progress: terminal nodes / total, plus live counts. */
const progress=computed(()=>{const n=props.nodes
 const done=n.filter(x=>['completed','succeeded','ok','skipped'].includes(x.status)).length
 const failed=n.filter(x=>x.status==='failed').length
 const running=n.filter(x=>x.status==='running').length
 const active=running>0||done>0||failed>0
 return{done,failed,running,total:n.length,active,
  pct:n.length?Math.round((done+failed)/n.length*100):0}})
const paramMissing=computed(()=>props.nodes.reduce((a,n)=>a+(n.missingParams?.length||0)+validateNodeParams(n).length,0))
const sel=computed(()=>props.nodes.find(n=>n.id===props.selected))
function createsCycle(from,to){const adj={};props.edges.forEach(e=>{(adj[e.from]??=[]).push(e.to)})
 const seen=new Set(),st=[to];while(st.length){const c=st.pop();if(c===from)return true
  if(seen.has(c))continue;seen.add(c);(adj[c]||[]).forEach(x=>st.push(x))}return false}
function portKinds(c){const s=props.nodes.find(n=>n.id===c.source),t=props.nodes.find(n=>n.id===c.target)
 if(!s||!t)return null
 const out=portsFor(s).outputs.find(p=>p.id===c.sourceHandle)?.kind||NODE_TYPES[s.type].out
 const inn=portsFor(t).inputs.find(p=>p.id===c.targetHandle)?.kind||NODE_TYPES[t.type].inn
 return{s,t,out,inn,ok:out===inn}}
/* Early mismatch feedback: Vue Flow asks while dragging, so an
   incompatible target simply won't accept the line; onConnect
   still toasts the reason if it somehow lands. */
function isValidConnection(c){const k=portKinds(c)
 return !!k&&k.ok&&c.source!==c.target&&!createsCycle(c.source,c.target)}
const mismatched=computed(()=>props.edges.filter(e=>{
 const r=resolveEdge(e);return r&&!r.ok}).length)
function onConnect(c){
 const s=props.nodes.find(n=>n.id===c.source),t=props.nodes.find(n=>n.id===c.target)
 if(!s||!t)return
 if(c.source===c.target)return emit('toast','不能连自己')
 const branch=edgeBranch(s,c.sourceHandle)
 if(props.edges.some(e=>e.from===c.source&&e.to===c.target&&(e.branch||'')===branch
   &&(s.type!=='custom'||(e.sourceHandle||'')===(c.sourceHandle||''))))
  return emit('toast','这条连线已存在')
 const {out,inn,ok}=portKinds(c)
 if(!ok)return emit('toast',`类型不匹配：${s.name} 输出「${PORT_LABEL[out]}」→ ${t.name} 输入「${PORT_LABEL[inn]}」，已拒绝（须同类型端口相连）`)
 if(createsCycle(c.source,c.target))return emit('toast','会成环，已拒绝')
 const edges=[...props.edges,{from:c.source,to:c.target,kind:out,sourceHandle:c.sourceHandle,targetHandle:c.targetHandle,
  ...(branch?{branch,source_port:branch,sourceHandle:c.sourceHandle}:{}),
  /* custom output port: keep which port this edge leaves from */
  ...(s.type==='custom'&&c.sourceHandle?{source_port:c.sourceHandle,sourceHandle:c.sourceHandle}:{}),
  ...(c.targetHandle?{targetHandle:c.targetHandle}:{})}]
 syncBranchGates(props.nodes,edges);emit('update:edges',edges)}
function addNode(type){const id='n'+Date.now().toString(36);const d=defaultNode(type)
 pickerOpen.value=false
 emit('update:nodes',[...props.nodes,{id,type,name:NODE_TYPES[type].label,x:120+Math.random()*260,
  y:120+Math.random()*220,status:'queued',objective:d.objective,preset:d.preset,
  config:d.config,exposed:true,meta:''}])
 emit('select',id)}
/* ===== Custom node library （自定义节点） =====
   Definitions live server-side (GET/POST/PUT/DELETE
   /api/custom-nodes, dataDir/custom-nodes.json); demo mode mirrors
   them in localStorage. Adding one instantiates a type=custom node
   with the definition snapshot pinned in config, so later edits to
   the library entry never change nodes already on the canvas. */
const customDefs=ref([]),customBusy=ref(false),customErr=ref('')
const customFormOpen=ref(false),customEditId=ref('')
const customForm=ref({name:'',description:'',kind:'prompt',prompt:'',role:'researcher',
 language:'python',code:'',method:'GET',url:'',body:'',inputsSpec:'text:text:required:输入文本',
 outputsSpec:'result'})
const CUSTOM_DEMO_KEY='pa-custom-nodes-demo-v1'
function customDemoStore(){
 let raw=null;try{raw=localStorage.getItem(CUSTOM_DEMO_KEY)}catch(_){}
 if(raw===null){
  const seed=[{id:'demo-summarize',name:'示例 · 一句话总结',description:'把输入文本总结成一句话',
   color:'#00897b',inputs:[{name:'text',label:'输入文本',type:'text',required:true}],
   outputs:[{name:'summary',label:'总结'}],created_by:'user',version:1,hash:'',
   execution:{kind:'prompt',role:'writer',prompt:'用一句话总结下面的文本，只输出总结本身：\n{{text}}'}}]
  try{localStorage.setItem(CUSTOM_DEMO_KEY,JSON.stringify(seed))}catch(_){}
  return seed}
 try{const v=JSON.parse(raw);return Array.isArray(v)?v:[]}catch(_){return[]}}
function customDemoWrite(list){try{localStorage.setItem(CUSTOM_DEMO_KEY,JSON.stringify(list))}catch(_){}}
async function loadCustomDefs(){
 customBusy.value=true;customErr.value=''
 try{
  if(props.demo){customDefs.value=customDemoStore();return}
  const r=await api('/api/custom-nodes')
  if(!r.ok)throw new Error(r.data?.error?.message||('加载失败 '+r.status))
  customDefs.value=r.data.custom_nodes||[]
 }catch(e){customErr.value=e.message}finally{customBusy.value=false}}
watch(pickerOpen,v=>{if(v)loadCustomDefs()})
function addCustomNode(def){
 const id='n'+Date.now().toString(36)
 const inputs={}
 for(const f of def.inputs||[])inputs[f.name||f]=f.default??''
 pickerOpen.value=false
 emit('update:nodes',[...props.nodes,{id,type:'custom',name:def.name,
  x:120+Math.random()*260,y:120+Math.random()*220,status:'queued',
  objective:def.description||def.name,preset:def.id,
  outputs:(def.outputs||[]).map(o=>o.name||o),
  config:{custom_node_id:def.id,custom_hash:def.hash||'',
   custom_definition:clone(def),inputs},
  exposed:true,meta:''}])
 emit('select',id)}
function openCustomForm(def){
 customEditId.value=def?.id||''
 if(def){const ex=def.execution||{}
  customForm.value={name:def.name,description:def.description||'',kind:ex.kind||'prompt',
   prompt:ex.prompt||'',role:ex.role||'researcher',language:ex.language||'python',
   code:ex.code||'',method:ex.method||'GET',url:ex.url||'',body:ex.body||'',
   inputsSpec:(def.inputs||[]).map(f=>[f.name,f.type||'text',f.required?'required':'',f.label||''].join(':')).join('\n'),
   outputsSpec:(def.outputs||[]).map(o=>o.name||o).join(', ')}}
 else customForm.value={name:'',description:'',kind:'prompt',prompt:'',role:'researcher',
  language:'python',code:'',method:'GET',url:'',body:'',
  inputsSpec:'text:text:required:输入文本',outputsSpec:'result'}
 customFormOpen.value=true;customErr.value=''}
function parseCustomInputs(spec){
 return spec.split('\n').map(l=>l.trim()).filter(Boolean).map(l=>{
  const[name,type,req,label]=l.split(':').map(x=>(x||'').trim())
  return{name,type:type||'text',required:req==='required'||req==='必填',label:label||undefined}})}
async function saveCustomDef(){
 const f=customForm.value
 const execution={kind:f.kind}
 if(f.kind==='prompt'){execution.prompt=f.prompt;execution.role=f.role}
 if(f.kind==='code'){execution.language=f.language;execution.code=f.code}
 if(f.kind==='http'){execution.method=f.method;execution.url=f.url;execution.body=f.body}
 const def={name:f.name.trim(),description:f.description.trim(),created_by:'user',
  inputs:parseCustomInputs(f.inputsSpec),
  outputs:f.outputsSpec.split(/[,，、\s]+/).filter(Boolean).map(name=>({name})),
  execution}
 customBusy.value=true;customErr.value=''
 try{
  if(props.demo){
   const list=customDemoStore()
   if(customEditId.value){const i=list.findIndex(d=>d.id===customEditId.value)
    if(i>=0)list[i]={...list[i],...def,version:(list[i].version||1)+1}}
   else list.unshift({id:'demo-'+Date.now().toString(36),color:'#00897b',version:1,hash:'',...def})
   customDemoWrite(list);customDefs.value=list
  }else{
   const r=customEditId.value
    ?await api('/api/custom-nodes/'+encodeURIComponent(customEditId.value),
      {method:'PUT',body:JSON.stringify(def)})
    :await api('/api/custom-nodes',{method:'POST',body:JSON.stringify(def)})
   if(!r.ok)throw new Error(r.data?.error?.message||('保存失败 '+r.status))
   await loadCustomDefs()
  }
  customFormOpen.value=false
  emit('toast',customEditId.value?'自定义节点已更新（画布上已拖入的节点仍用旧快照）':'自定义节点已注册，出现在「自定义」分类')
 }catch(e){customErr.value=e.message}finally{customBusy.value=false}}
async function deleteCustomDef(def){
 if(!confirm('从节点库删除自定义节点「'+def.name+'」？画布上已拖入的节点带快照，不受影响。'))return
 customBusy.value=true;customErr.value=''
 try{
  if(props.demo){const list=customDemoStore().filter(d=>d.id!==def.id)
   customDemoWrite(list);customDefs.value=list}
  else{const r=await api('/api/custom-nodes/'+encodeURIComponent(def.id),{method:'DELETE'})
   if(!r.ok)throw new Error(r.data?.error?.message||('删除失败 '+r.status))
   await loadCustomDefs()}
  emit('toast','已删除自定义节点「'+def.name+'」')
 }catch(e){customErr.value=e.message}finally{customBusy.value=false}}
watch(sel,n=>{if(n&&!n.config)n.config={}})
/* Subgraph stack lives in App state (prop), not in this component:
   leaving the canvas unmounts Canvas, and a component-local stack
   took the parent graph with it (P1-3). App folds it back into the
   container on view leave and never syncs a subgraph as top level. */
const stack=computed(()=>props.subgraphStack||[])
function enterSubgraph(n){if(!['loop','condition_loop'].includes(n.type))return
 emit('update:subgraphStack',[...stack.value,
  {nodes:props.nodes,edges:props.edges,id:n.id,name:n.name}])
 const sg=n.config?.subgraph||{nodes:[],edges:[]}
 emit('update:nodes',clone(sg.nodes||[]));emit('update:edges',clone(sg.edges||[]))
 emit('toast','已进入子图「'+n.name+'」，编辑完点返回上层保存')}
function exitSubgraph(){const top=stack.value[stack.value.length-1];if(!top)return
 emit('update:subgraphStack',stack.value.slice(0,-1))
 const parent=top.nodes.map(n=>n.id===top.id?{...n,config:{...(n.config||{}),
   subgraph:{nodes:clone(props.nodes),edges:clone(props.edges)}}}:n)
 emit('update:nodes',parent);emit('update:edges',top.edges);emit('select',top.id)
 emit('toast','子图已保存回容器节点')}
function exportSubgraph(n){const a=document.createElement('a')
 const sgNodes=n.config?.subgraph?.nodes||[]
 const sgParams=deriveParams(sgNodes)
 a.href=URL.createObjectURL(new Blob([JSON.stringify({name:n.name+' 子图',version:1,
  ...(sgParams.length?{params:sgParams}:{}),
  nodes:stripSecrets(sgNodes),edges:n.config?.subgraph?.edges||[]},null,2)],{type:'application/json'}))
 a.download='subgraph-recipe.json';a.click();emit('toast','子图配方已导出，可拖入画布复用')}
function delNode(){if(!sel.value)return
 const id=sel.value.id
 const edges=props.edges.filter(e=>e.from!==id&&e.to!==id)
 syncBranchGates(props.nodes,edges)
 emit('update:nodes',props.nodes.filter(n=>n.id!==id))
 emit('update:edges',edges)
 emit('select','')}
function stripSecrets(v){
 if(Array.isArray(v))return v.map(stripSecrets)
 if(v&&typeof v==='object'){const o={}
  for(const[k,val]of Object.entries(v)){
   if(/api[_-]?key|password|passwd|secret|token|authorization|cookie|private[_-]?key|access[_-]?key|credential/i.test(k))continue
   if(['approved','_approved','_loop_depth','_prompt_stack','_workflow_id'].includes(k.toLowerCase()))continue
   if(k.toLowerCase()==='headers'&&typeof val==='string'){
    o[k]=val.split('\n').filter(l=>!/api[_-]?key|password|secret|token|authorization|cookie/i.test(l)).join('\n');continue}
   o[k]=stripSecrets(val)}return o}
 return v}
/* Param definitions for export: prefer the definitions the canvas
   was loaded with (label/type/default/enum intact); fall back to
   reconstructing required params from surviving {{param.x}}
   placeholders + red-frame marks, so an unfilled template never
   exports as bare placeholders with no definition. Filled values
   already live in node objective/config/inputs and export as-is. */
function deriveParams(nodes){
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
function exportParams(){
 return props.workflowParams?.length?clone(props.workflowParams):deriveParams(props.nodes)}
/* Shared recipe JSON for export + library save: same node projection
   and stripSecrets pass, so a saved recipe is exactly what export
   would have written. Node inputs/role/timeout_ms and top-level
   params definitions must ride along — dropping them made
   export -> reimport lose the parameters (template nodes ran on
   goal text alone, placeholders unmarked). */
function buildRecipe(name){
 const params=exportParams()
 return stripSecrets({name,version:1,
  ...(params.length?{params}:{}),
  nodes:props.nodes.map(n=>({id:n.id,type:n.type,name:n.name,x:n.x,y:n.y,objective:n.objective,preset:n.preset,config:n.config||{},outputs:n.outputs,exposed:n.exposed!==false,
   ...(n.inputs&&Object.keys(n.inputs).length?{inputs:n.inputs}:{}),
   ...(n.role?{role:n.role}:{}),
   ...(n.timeout_ms?{timeout_ms:n.timeout_ms}:{})})),
  edges:props.edges,models:props.models.map(m=>m.name),
  dependencies:props.missing.map(m=>({name:m.name,version:m.version||''}))})}
function exportCurrent(){
 if(stack.value.length)return emit('toast','先返回上层保存子图再导出当前画布')
 const recipe=buildRecipe(props.nodes.length?'workflow':'')
 const a=document.createElement('a')
 a.href=URL.createObjectURL(new Blob([JSON.stringify(recipe,null,2)],{type:'application/json'}))
 a.download='recipe.json';a.click();emit('toast','当前画布配方已导出')}
async function exportRecipe(){exportMode.value=true;exportSel.value=new Set()
 if(!recipesOpen.value)await toggleRecipes();else loadRecipes()
 emit('toast','勾选已保存工作流后点「导出所选 zip」，或导出当前画布')}
function toggleExportSel(id){const n=new Set(exportSel.value)
 n.has(id)?n.delete(id):n.add(id);exportSel.value=n}
async function exportSelectedZip(){
 const ids=[...exportSel.value]
 if(!ids.length)return emit('toast','请先勾选要导出的工作流')
 exportBusy.value=true
 try{
  if(props.demo){emit('toast','演示模式：已选 '+ids.length+' 个（真机打包 zip）');return}
  const r=await fetch('/api/recipes/export-zip',{method:'POST',
   headers:{'Content-Type':'application/json'},body:JSON.stringify({ids})})
  if(!r.ok)throw new Error('HTTP '+r.status)
  const blob=await r.blob(),a=document.createElement('a')
  a.href=URL.createObjectURL(blob);a.download='lever-workflows.zip';a.click()
  emit('toast','已导出 '+ids.length+' 个工作流 zip')
 }catch(e){emit('toast','导出失败：'+e.message)}
 finally{exportBusy.value=false}}
/* ===== Saved-recipe library =====
   Backend: /api/recipes CRUD (see contract). Demo mode mirrors it in
   localStorage, storing the same preview shape the backend returns.
   currentRecipe remembers which library entry the canvas came from
   (loaded / first saved / imported) so Save overwrites it in place. */
const recipesOpen=ref(false),recipes=ref([]),recipesBusy=ref(false),recipesErr=ref('')
const exportMode=ref(false),exportSel=ref(new Set()),exportBusy=ref(false)
const currentRecipe=ref(null) /* {id,name} | null */
/* External canvas loads (template/example/agent-ui/draft restore)
   bump canvasEpoch in App: the canvas no longer comes from the
   remembered recipe, so Save must not overwrite it (P1-1). Recipe
   loads from this panel set currentRecipe directly, no epoch bump. */
watch(()=>props.canvasEpoch,()=>{currentRecipe.value=null})
const menuFor=ref(null),menuPos=ref({top:0}),renameId=ref(null),renameText=ref('')
const deleteId=ref(null),recipeBusyId=ref(null),saveBusy=ref(false)
const saveNameOpen=ref(false),saveNameText=ref('')
const dockRef=ref(null),panelRef=ref(null),dockRect=ref(null)
const DEMO_KEY='pa-recipes-demo-v1'
function demoStore(){
 let raw=null;try{raw=localStorage.getItem(DEMO_KEY)}catch(_){}
 if(raw===null){ /* first demo visit: seed two clickable examples */
  const seed=[
   {id:'demo-r1',name:'示例 · 研究→汇总',created_at:Date.now()-864e5,updated_at:Date.now()-36e5,
    preview:{name:'示例 · 研究→汇总',version:1,models:[],dependencies:[],edges:[
     {from:'a',to:'b',kind:'text'},{from:'b',to:'c',kind:'envelope'}],nodes:[
     {id:'a',type:'search',name:'联网查资料',x:60,y:170,objective:'搜索主题的官方说明',preset:'researcher',config:{},exposed:true},
     {id:'b',type:'llm',name:'提炼要点',x:380,y:170,objective:'把资料提炼成要点清单',preset:'analyst',config:{},exposed:true},
     {id:'c',type:'file',name:'产出报告',x:700,y:170,objective:'汇总成 Markdown 报告',preset:'writer',config:{},exposed:false}]}},
   {id:'demo-r2',name:'示例 · 定时晨报',created_at:Date.now()-1728e5,updated_at:Date.now()-72e5,
    preview:{name:'示例 · 定时晨报',version:1,models:[],dependencies:[],edges:[
     {from:'a',to:'b',kind:'envelope'}],nodes:[
     {id:'a',type:'schedule',name:'每天 9 点',x:60,y:170,objective:'0 9 * * *',preset:'cron',config:{cron:'0 9 * * *'},exposed:true},
     {id:'b',type:'llm',name:'写晨报',x:400,y:170,objective:'汇总昨日任务写成晨报',preset:'writer',config:{},exposed:true}]}}]
  try{localStorage.setItem(DEMO_KEY,JSON.stringify(seed))}catch(_){}
  return seed}
 try{const v=JSON.parse(raw);return Array.isArray(v)?v:[]}catch(_){return[]}}
function demoWrite(list){try{localStorage.setItem(DEMO_KEY,JSON.stringify(list))}catch(_){}}
const recipeMeta=r=>({id:r.id,name:r.name,
 node_count:r.node_count??r.preview?.nodes?.length??0,
 edge_count:r.edge_count??r.preview?.edges?.length??0,
 created_at:r.created_at,updated_at:r.updated_at})
/* One entry point for both backends; returns {ok,data|err}. */
async function recipesCall(method,path,body){
 if(props.demo){
  const list=demoStore(),id=path.split('/')[3]
  const find=()=>list.find(r=>String(r.id)===String(id))
  if(method==='GET'&&!id)return{ok:true,data:{recipes:list.map(recipeMeta)}}
  if(method==='GET'){const r=find();return r?{ok:true,data:{recipe:{...recipeMeta(r),preview:clone(r.preview)}}}:{ok:false,err:'配方不存在'}}
  if(method==='POST'&&!id){const now=Date.now()
   const r={id:'demo-'+now.toString(36),name:body.name,created_at:now,updated_at:now,
    preview:clone(body.recipe)}
   list.unshift(r);demoWrite(list);return{ok:true,data:{recipe:{...recipeMeta(r),preview:r.preview}}}}
  if(method==='POST'){const src=find();if(!src)return{ok:false,err:'配方不存在'}
   const now=Date.now(),copy=clone(src)
   copy.id='demo-'+now.toString(36);copy.name=src.name+' 副本'
   copy.created_at=now;copy.updated_at=now
   if(copy.preview)copy.preview.name=copy.name
   list.unshift(copy);demoWrite(list);return{ok:true,data:{recipe:recipeMeta(copy)}}}
  const r=find();if(!r)return{ok:false,err:'配方不存在'}
  if(method==='PATCH'){r.name=body.name;if(r.preview)r.preview.name=body.name}
  if(method==='PUT'){if(body.name)r.name=body.name;r.preview=clone(body.recipe)}
  if(method==='DELETE'){demoWrite(list.filter(x=>x!==r));return{ok:true,data:{}}}
  r.updated_at=Date.now();demoWrite(list);return{ok:true,data:{recipe:recipeMeta(r)}}}
 try{const r=await api(path,{method,body:body?JSON.stringify(body):undefined})
  return r.ok&&r.data?.ok!==false?{ok:true,data:r.data}
   :{ok:false,err:r.data?.error?.message||r.data?.error||'请求失败（'+r.status+'）'}}
 catch(e){return{ok:false,err:'网络错误：'+e.message+'（后端可能已断开，恢复后重试）'}}}
async function loadRecipes(){
 recipesBusy.value=true;recipesErr.value=''
 let r;try{r=await recipesCall('GET','/api/recipes')}finally{recipesBusy.value=false}
 if(r?.ok)recipes.value=(r.data.recipes||[]).map(recipeMeta)
 else recipesErr.value=typeof r.err==='string'?r.err:'配方库载入失败'}
function measureDock(){
 if(!dockRef.value||!wrapRef.value)return
 const d=dockRef.value.getBoundingClientRect(),w=wrapRef.value.getBoundingClientRect()
 dockRect.value={left:d.left-w.left,top:d.top-w.top,width:d.width,height:d.height}}
watch(wrapSize,()=>{if(recipesOpen.value||props.sideOpen)measureDock()})
watch(()=>dock.value.edge,()=>{if(recipesOpen.value||props.sideOpen)nextTick(measureDock)})
watch(()=>props.sideOpen,v=>{if(v)nextTick(measureDock)})
/* Panel hugs the dock's inner side with a 5px gap; vertical dock ->
   same height as the dock, horizontal dock -> below/above it with a
   capped height. Width ~260px, shrunk so it never leaves the wrap. */
const panelStyle=computed(()=>{
 const{w,h}=wrapSize.value,d=dockRect.value,edge=dock.value.edge,s={}
 if(!d)return{right:'58px',top:'12px',width:'min(260px,calc(100% - 76px))',height:'min(420px,calc(100% - 24px))'}
 if(edge==='left'||edge==='right'){
  const width=Math.max(150,Math.min(260,w-d.width-12-5-10))
  const height=Math.min(d.height,h-16)
  s.width=width+'px';s.height=height+'px'
  s.top=Math.max(8,Math.min(d.top,h-height-8))+'px'
  if(edge==='right')s.right=(w-d.left+5)+'px';else s.left=(d.left+d.width+5)+'px'
  s.transformOrigin=(edge==='right'?'right':'left')+' center'
 }else{
  const width=Math.max(170,Math.min(260,w-16))
  s.width=width+'px'
  s.left=Math.max(8,Math.min(d.left,w-width-8))+'px'
  if(edge==='top'){s.top=(d.top+d.height+5)+'px'
   s.height=Math.min(380,Math.max(160,h-d.top-d.height-17))+'px';s.transformOrigin='center top'}
  else{s.bottom=(h-d.top+5)+'px'
   s.height=Math.min(380,Math.max(160,d.top-17))+'px';s.transformOrigin='center bottom'}
 }
 return s})
/* Capability panel shares the recipes geometry (5px gap, dock height)
   but runs a little wider for the install/make actions. */
const capPanelStyle=computed(()=>{const s={...panelStyle.value}
 const w=wrapSize.value.w,d=dockRect.value
 if(d&&(dock.value.edge==='left'||dock.value.edge==='right'))
  s.width=Math.max(170,Math.min(320,w-d.width-27))+'px'
 else if(d)s.width=Math.max(190,Math.min(320,w-16))+'px'
 return s})
async function toggleRecipes(){
 /* hard switch: opening recipes stacks above the capability panel
    (see .cappanel z-index) instead of closing it */
 recipesOpen.value=!recipesOpen.value;menuFor.value=null
 if(recipesOpen.value){await nextTick();measureDock();loadRecipes()}}
function fmtWhen(ts){
 if(!ts)return''
 const d=new Date(ts);if(isNaN(d))return''
 const mins=Math.floor((Date.now()-d)/6e4)
 if(mins<1)return'刚刚';if(mins<60)return mins+' 分钟前'
 if(mins<1440)return Math.floor(mins/60)+' 小时前'
 if(mins<10080)return Math.floor(mins/1440)+' 天前'
 return d.toLocaleDateString()}
/* One param fill replaces {{param.x}} in every node and clears the
   red-frame missing marks for that param. */
function fillParam({name,value}){
 const ph='{{param.'+name+'}}'
 const sub=v=>typeof v==='string'?v.split(ph).join(value)
  :Array.isArray(v)?v.map(sub)
  :v&&typeof v==='object'?Object.fromEntries(Object.entries(v).map(([k,x])=>[k,sub(x)])):v
 for(const n of props.nodes){
  for(const k of['objective','config','inputs'])if(n[k]!==undefined)n[k]=sub(n[k])
  if(n.missingParams){n.missingParams=n.missingParams.filter(m=>m.name!==name)
   if(!n.missingParams.length)delete n.missingParams}}
 emit('update:nodes',[...props.nodes])
 emit('toast','参数「'+name+'」已填入所有引用节点')}
function applyPreview(p){
 const r=previewToCanvas(p)
 if(r.err){emit('toast','载入失败：'+r.err);return null}
 const pv=r.preview
 /* exposed defaults ON for template/import loads; an explicit
    false recorded in the recipe is respected (spread wins). */
 const nodes=clone(pv.nodes||[]).map(n=>({config:{},exposed:true,meta:'',preset:'',objective:'',...n,status:'queued'}))
 emit('update:nodes',nodes);emit('update:edges',clone(pv.edges||[]))
 emit('update:workflowParams',clone(pv.params||[]))
 if(nodes[0])emit('select',nodes[0].id)
 const mp=pv.missingParams||[]
 if(mp.length)emit('toast','缺失参数 '+mp.length+' 处：'+
  [...new Set(mp.map(m=>m.nodeName+' 缺「'+m.label+'」'))].join('；')+'（红框节点，点开在参数里填）')
 return pv}
async function useRecipe(r){
 if(recipeBusyId.value)return
 recipeBusyId.value=r.id
 let res;try{res=await recipesCall('GET','/api/recipes/'+encodeURIComponent(r.id))}
 finally{recipeBusyId.value=null}
 const p=res.data?.recipe?.preview
 if(!res.ok||!p)return emit('toast','载入失败：'+(res.err||'配方内容缺失'))
 applyPreview(p)
 currentRecipe.value={id:r.id,name:res.data.recipe.name||r.name}
 recipesOpen.value=false;menuFor.value=null
 emit('toast','已载入配方「'+currentRecipe.value.name+'」（未运行）')}
function openMenu(r,ev){
 if(menuFor.value===r.id){menuFor.value=null;return}
 renameId.value=null;deleteId.value=null;menuFor.value=r.id
 const btn=ev.currentTarget.getBoundingClientRect()
 const panel=panelRef.value?.getBoundingClientRect()
 if(panel){const below=btn.bottom-panel.top+4
  menuPos.value={top:below+138>panel.height?Math.max(8,btn.top-panel.top-142):below}}}
async function renameRecipe(r){
 const name=renameText.value.trim();if(!name)return emit('toast','名称不能为空')
 recipeBusyId.value=r.id
 let res;try{res=await recipesCall('PATCH','/api/recipes/'+encodeURIComponent(r.id),{name})}
 finally{recipeBusyId.value=null}
 if(!res.ok)return emit('toast','改名失败：'+res.err)
 r.name=name;renameId.value=null
 if(currentRecipe.value?.id===r.id)currentRecipe.value.name=name
 emit('toast','已改名为「'+name+'」')}
async function deleteRecipe(r){
 recipeBusyId.value=r.id
 let res;try{res=await recipesCall('DELETE','/api/recipes/'+encodeURIComponent(r.id))}
 finally{recipeBusyId.value=null}
 if(!res.ok)return emit('toast','删除失败：'+res.err)
 recipes.value=recipes.value.filter(x=>x.id!==r.id);deleteId.value=null;menuFor.value=null
 if(currentRecipe.value?.id===r.id)currentRecipe.value=null
 emit('toast','已删除配方「'+r.name+'」')}
async function duplicateRecipe(r){
 menuFor.value=null;if(!r)return;recipeBusyId.value=r.id
 let res;try{res=await recipesCall('POST','/api/recipes/'+encodeURIComponent(r.id)+'/duplicate')}
 finally{recipeBusyId.value=null}
 if(!res.ok)return emit('toast','增加副本失败：'+res.err)
 if(res.data?.recipe)recipes.value.unshift(recipeMeta(res.data.recipe));else loadRecipes()
 emit('toast','已增加副本「'+(res.data?.recipe?.name||r.name+' 副本')+'」')}
/* Save icon: first save asks for a name, later saves overwrite the
   current library entry. */
function onSaveClick(){
 if(!props.nodes.length)return emit('toast','画布为空，先添加节点再保存')
 if(stack.value.length)return emit('toast','先返回上层保存子图再保存配方')
 if(currentRecipe.value)saveCurrent()
 else{saveNameText.value='未命名配方';saveNameOpen.value=true
  nextTick(()=>document.getElementById('pa-save-name')?.select())}}
async function saveCurrent(){
 if(saveBusy.value)return
 saveBusy.value=true
 const{name,id}=currentRecipe.value
 let res;try{res=await recipesCall('PUT','/api/recipes/'+encodeURIComponent(id),
  {name,recipe:buildRecipe(name)})}finally{saveBusy.value=false}
 if(!res.ok){
  if(/不存在|not found|404/i.test(String(res.err))){currentRecipe.value=null
   emit('toast','原配方已不在库中，请重新命名保存');onSaveClick();return}
  return emit('toast','保存失败：'+res.err)}
 const i=recipes.value.findIndex(x=>x.id===id)
 if(i>=0&&res.data?.recipe)recipes.value[i]={...recipes.value[i],...recipeMeta(res.data.recipe)}
 emit('toast','已保存配方「'+name+'」')}
async function confirmSaveName(){
 const name=saveNameText.value.trim();if(!name)return emit('toast','名称不能为空')
 if(saveBusy.value)return
 saveBusy.value=true
 let res;try{res=await recipesCall('POST','/api/recipes',{name,recipe:buildRecipe(name)})}
 finally{saveBusy.value=false}
 if(!res.ok)return emit('toast','保存失败：'+res.err)
 const saved=res.data?.recipe
 currentRecipe.value={id:saved?.id,name:saved?.name||name}
 saveNameOpen.value=false
 if(saved)recipes.value.unshift(recipeMeta(saved))
 emit('toast','已保存配方「'+currentRecipe.value.name+'」到配方库')}
/* Recipe import: file / paste / drag-drop -> backend validation
   (version, node types, edges; secrets + reserved fields stripped)
   -> preview -> confirm loads onto canvas. Never auto-runs. */
const importOpen=ref(false),importText=ref(''),importPreview=ref(null),importErr=ref(''),importBusy=ref(false)
/* Import progress: every async import path (zip preview / zip save /
   recipe preview / file read / confirm-save) goes through
   importBegin/importEnd with an AbortController timeout, a visible
   stage label, and a generation token — so a hung request times out
   with a clear error, a superseded/cancelled op can never clobber
   state, and importBusy resets on EVERY exit (success, HTTP error,
   network error, timeout, cancel, early validation return). */
const importStage=ref('')
let importSeq=0,importAbort=null
const IMPORT_TIMEOUT={zipPreview:60000,zipSave:120000,recipe:30000,save:30000}
function importReset(){importSeq++;importAbort?.abort();importAbort=null
 importBusy.value=false;importStage.value=''}
function importBegin(stage,timeoutMs){
 importAbort?.abort()
 const seq=++importSeq,ctl=new AbortController();importAbort=ctl
 importBusy.value=true;importStage.value=stage
 const timer=setTimeout(()=>ctl.abort(new Error('import-timeout')),timeoutMs)
 return{seq,signal:ctl.signal,
  done:()=>{clearTimeout(timer)
   if(seq===importSeq){importBusy.value=false;importStage.value='';importAbort=null}},
  stale:()=>seq!==importSeq}}
function cancelImport(){if(!importBusy.value)return
 importReset();importErr.value='已取消导入校验，可重新选择文件或粘贴 JSON'}
const importErrText=(r,fallback)=>{const e=r?.data?.error
 return((e?.message||fallback)+(e?.code?'（错误码 '+e.code+'）':'')
  +(r?.status?'（HTTP '+r.status+'）':''))}
const importCatch=(op,e,what,timeoutMs)=>{
 if(op.stale())return /* superseded or user-cancelled: stay silent */
 importErr.value=e?.name==='AbortError'||e?.message==='import-timeout'
  ?what+'超时（'+Math.round(timeoutMs/1000)+' 秒无响应），已中止，可重试；若反复超时请检查服务是否在运行'
  :what+'失败：'+(e?.message||e)}
/* Zip batch import (docs/agent-ui-api.md §3): pick .zip -> preview
   items -> check ok ones -> batch-save to recipe library. The File
   is kept so the save call re-uploads it with select=[paths]. */
const zipFile=ref(null),zipItems=ref(null),zipPkg=ref(null),zipSel=ref({}),zipResult=ref(null)
const zipOkCount=computed(()=>(zipItems.value||[]).filter(i=>i.status==='ok').length)
const zipSelCount=computed(()=>(zipItems.value||[]).filter(i=>i.status==='ok'&&zipSel.value[i.path]).length)
function resetZip(){zipFile.value=null;zipItems.value=null;zipPkg.value=null;zipSel.value={};zipResult.value=null}
async function zipCall(path,extra={},signal){const fd=new FormData();fd.append('file',zipFile.value)
 for(const[k,v]of Object.entries(extra))fd.append(k,v)
 let r;try{r=await fetch(path,{method:'POST',body:fd,signal})}
 catch(e){if(e?.name!=='AbortError')
  dispatchEvent(new CustomEvent('lever:backend-down'));throw e}
 dispatchEvent(new CustomEvent('lever:backend-up'));let data=null
 try{data=await r.json()}catch(e){if(e?.name==='AbortError')throw e}
 return{ok:r.ok,status:r.status,data}}
async function previewZip(f){resetZip();zipFile.value=f;importErr.value='';importPreview.value=null
 if(props.demo){importReset();importErr.value='演示模式不支持 zip 导入，请在正式版使用';return}
 if(f.size>20*1024*1024){importReset();importErr.value='zip 包超过 20MB 上限，已拒绝';return}
 const op=importBegin('上传并校验 zip 包（'+(f.size/1048576).toFixed(1)+' MB）…',IMPORT_TIMEOUT.zipPreview)
 try{const r=await zipCall('/api/workflows/import-recipe-zip',{},op.signal)
  if(op.stale())return
  importStage.value='整理 zip 预览结果…'
  if(r.ok&&r.data?.items){zipItems.value=r.data.items;zipPkg.value=r.data.package
   const sel={};for(const i of r.data.items)if(i.status==='ok')sel[i.path]=true;zipSel.value=sel
   if(!zipOkCount.value)importErr.value='包内没有可导入的工作流（见下方逐项原因）'}
  else importErr.value=importErrText(r,'zip 预览失败')}
 catch(e){importCatch(op,e,'zip 预览',IMPORT_TIMEOUT.zipPreview)}
 finally{op.done()}}
async function confirmZipImport(){if(!zipFile.value||!zipSelCount.value||importBusy.value)return
 const select=zipItems.value.filter(i=>i.status==='ok'&&zipSel.value[i.path]).map(i=>i.path)
 importErr.value=''
 const op=importBegin('批量存入配方库（'+select.length+' 个）…',IMPORT_TIMEOUT.zipSave)
 try{const r=await zipCall('/api/recipes/import-zip',{select:JSON.stringify(select)},op.signal)
  if(op.stale())return
  if(r.ok&&r.data){zipResult.value=r.data
   for(const sv of (r.data.saved||[]).slice().reverse())
    if(sv.recipe)recipes.value.unshift(recipeMeta(sv.recipe))
   emit('toast','已批量存入 '+(r.data.saved||[]).length+' 个配方到配方库（未执行）'+
    ((r.data.failed||[]).length?'，'+r.data.failed.length+' 个失败见弹窗':'')+'，可在配方库载入画布')}
  else importErr.value=importErrText(r,'批量存入失败')}
 catch(e){importCatch(op,e,'批量存入',IMPORT_TIMEOUT.zipSave)}
 finally{op.done()}}
async function previewRecipe(txt){
 importErr.value='';importPreview.value=null
 if(!txt||!txt.trim()){importReset();importErr.value='请先选择配方文件，或粘贴配方 JSON';return}
 const op=importBegin(props.demo?'本地解析配方…':'服务端校验配方（版本/节点/连线）…',IMPORT_TIMEOUT.recipe)
 try{
  if(props.demo){const r=parseRecipeLocal(txt)
   if(r.err)importErr.value=r.err;else importPreview.value=r.preview;return}
  const r=await api('/api/workflows/import-recipe',{method:'POST',
   body:JSON.stringify({text:txt}),signal:op.signal})
  if(op.stale())return
  if(r.ok&&r.data?.preview)importPreview.value=r.data.preview
  else importErr.value=importErrText(r,'配方校验失败')
 }catch(e){importCatch(op,e,'配方校验',IMPORT_TIMEOUT.recipe)}
 finally{op.done()}}
function readRecipeFile(f){resetZip()
 if(f.size>1024*1024){importReset();importErr.value='配方文件超过 1MB 上限，已拒绝';return}
 const op=importBegin('读取配方文件…',IMPORT_TIMEOUT.recipe)
 f.text().then(txt=>{if(op.stale())return;op.done()
   importText.value=txt;previewRecipe(txt)})
  .catch(e=>{if(!op.stale())importErr.value='读取配方文件失败：'+(e?.message||e)})
  .finally(()=>op.done())}
function onImportFile(ev){const f=ev.target.files?.[0];ev.target.value=''
 if(!f)return
 if(/\.zip$/i.test(f.name)||f.type==='application/zip'){previewZip(f);return}
 readRecipeFile(f)}
async function confirmImport(){const p=importPreview.value;if(!p||importBusy.value)return
 const pv=applyPreview(p);if(!pv)return
 importOpen.value=false;importPreview.value=null;importText.value=''
 /* Imported recipes join the library automatically and become the
    current recipe, so later Save overwrites this entry. */
 const recipe=stripSecrets({name:p.name,version:p.version||1,
  ...((pv.params||p.params)?.length?{params:pv.params||p.params}:{}),
  nodes:pv.nodes.map(n=>({id:n.id,type:n.type,name:n.name,x:n.x,y:n.y,
   objective:n.objective||'',preset:n.preset||'',config:n.config||{},exposed:n.exposed!==false,
   ...(n.outputs?{outputs:n.outputs}:{}),
   ...(n.inputs&&Object.keys(n.inputs).length?{inputs:n.inputs}:{}),
   ...(n.role?{role:n.role}:{}),
   ...(n.timeout_ms?{timeout_ms:n.timeout_ms}:{})})),
  edges:pv.edges||[],models:p.models||[],dependencies:p.dependencies||[]})
 const op=importBegin('存入配方库…',IMPORT_TIMEOUT.save)
 try{
  const res=await Promise.race([recipesCall('POST','/api/recipes',{name:p.name,recipe}),
   new Promise((_,rej)=>op.signal.addEventListener('abort',
    ()=>rej(new Error('import-timeout')),{once:true}))])
  if(op.stale())return
  if(res.ok){const saved=res.data?.recipe
   currentRecipe.value={id:saved?.id,name:saved?.name||p.name}
   if(saved)recipes.value.unshift(recipeMeta(saved))
   emit('toast','配方「'+p.name+'」已导入画布并存入配方库（未执行），请检查缺失能力后运行')}
  else{currentRecipe.value=null
   emit('toast','配方「'+p.name+'」已导入画布（未执行），但存入配方库失败：'+res.err)}
 }catch(e){if(!op.stale()){currentRecipe.value=null
   emit('toast','配方「'+p.name+'」已导入画布（未执行），但存入配方库'
    +(e?.message==='import-timeout'?'超时（'+IMPORT_TIMEOUT.save/1000+' 秒）':'失败：'+(e?.message||e)))}}
 finally{op.done()}}
function onDrop(ev){ev.preventDefault();const f=ev.dataTransfer.files[0];if(!f)return
 importOpen.value=true
 if(/\.zip$/i.test(f.name)||f.type==='application/zip'){previewZip(f);return}
 readRecipeFile(f)}
/* Delete / Backspace deletes the selected node (and its edges).
   Never while typing: any input / textarea / select / contenteditable
   focus (params tab, search, rename, import…) keeps its keystrokes,
   and modifier combos (Ctrl+Backspace = delete word, …) pass through.
   Vue Flow's built-in Backspace deletion is disabled in the template
   (:delete-key-code="null") — it only mutated the local flow copy and
   desynced from props.nodes. Listener lives only while the canvas is
   mounted, so the key is inert on every other page. */
const isEditable=el=>!!el?.closest?.('input,textarea,select,[contenteditable]:not([contenteditable="false"])')
function onCanvasKeydown(e){
 if(e.key!=='Delete'&&e.key!=='Backspace')return
 if(e.ctrlKey||e.metaKey||e.altKey)return
 if(isEditable(e.target)||isEditable(document.activeElement))return
 if(saveNameOpen.value||importOpen.value)return
 e.preventDefault()
 if(!e.repeat)delNode()}
onMounted(()=>{addEventListener('keydown',onCanvasKeydown)
 /* params panel defaults open on entering the canvas (hard
    switch afterwards: closing it stays closed until re-entry) */
 if(!props.sideOpen)emit('update:sideOpen',true)})
onBeforeUnmount(()=>{
 importReset() /* abort any in-flight import; busy never outlives the canvas */
 removeEventListener('keydown',onCanvasKeydown)
 /* leaving the workflow canvas auto-closes the pinned capability
    panel, so it does not reappear on return */
 if(props.sideOpen)emit('update:sideOpen',false)})
let flowApi=null
function onFlowInit(i){flowApi=i;setTimeout(()=>i.fitView({padding:.05,maxZoom:.6}),60)}
function onEdgeClick(e){const edges=props.edges.filter((_,i)=>'e'+i!==e.edge.id)
 syncBranchGates(props.nodes,edges);emit('update:edges',edges)}
function doSearch(){const q=search.value.trim();if(!q)return
 const n=props.nodes.find(n=>n.name.includes(q)||(NODE_TYPES[n.type]?.label||n.type).includes(q))
 if(n){emit('select',n.id);flowApi?.fitView({nodes:[n.id],padding:.6,duration:400})}
 else emit('toast','没找到节点')}
</script>
<template>
<div class="canvaswrap" ref="wrapRef" :class="'dock-'+dock.edge" :style="{'--dockscale':dockScale}">
 <div class="titlepill"><b>{{nodes.length?'工作流':''}}</b><span class="muted small num">{{stats}}</span>
  <span v-if="progress.active" class="runprog" :title="`已完成 ${progress.done}/${progress.total}`">
   <span class="runprog-track"><i :style="{width:progress.pct+'%'}"></i></span>
   <span class="num">已结束 {{progress.done+progress.failed}}/{{progress.total}} · {{progress.pct}}%<template v-if="progress.running"> · 运行中 {{progress.running}}</template><template v-if="progress.failed"> · 失败 {{progress.failed}}</template></span></span>
  <span class="chip" :class="missing.length?'err':'ok'">{{missing.length?`缺失能力 ${missing.length}`:'所需能力均已加载'}}</span><span v-if="paramMissing" class="chip err">缺失参数 {{paramMissing}}（红框节点）</span><span v-if="mismatched" class="chip err">连线类型不匹配 {{mismatched}}（红虚线）</span></div>
 <nav class="dock" ref="dockRef" :class="{vert:dockVertical,rev:expandBack,collapsed:dock.collapsed,dragging:!!dragging}"
   :style="dockStyle" aria-label="工作流工具">
  <button class="dockbtn grip" :aria-label="t('拖动工具列（松手吸附边框）')" @pointerdown="dockDragStart">
   <svg viewBox="0 0 24 24" fill="currentColor"><circle cx="9" cy="5" r="1.7"/><circle cx="15" cy="5" r="1.7"/><circle cx="9" cy="12" r="1.7"/><circle cx="15" cy="12" r="1.7"/><circle cx="9" cy="19" r="1.7"/><circle cx="15" cy="19" r="1.7"/></svg>
   <span class="tip">{{t('拖动 · 松手吸附边框')}}</span></button>
  <button class="dockbtn add" :class="{on:pickerOpen}" :aria-label="t('添加节点')"
   @click="pickerOpen=!pickerOpen">
   <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.6" stroke-linecap="round"><path d="M12 4.5v15M4.5 12h15"/></svg>
   <span class="tip">{{t('添加节点')}}</span></button>
  <button class="dockbtn tpl" :aria-label="t('模板库')" @click="currentRecipe=null;emit('templates')">
   <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M8.5 3.5h11a1 1 0 0 1 1 1v11"/><rect x="3.5" y="8.5" width="13" height="12" rx="2.5"/><path d="M7 12.5h6M7 16h4"/></svg>
   <span class="tip">{{t('模板库')}}</span></button>
  <button class="dockbtn cap" :class="{on:sideOpen}" :aria-label="sideOpen?t('最小化能力面板'):t('打开能力面板')"
   @click="toggleCap">
   <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><rect x="3.5" y="4.5" width="17" height="15" rx="2.5"/><path d="M15 4.5v15"/></svg>
   <span v-if="missing.length" class="dockbadge num">{{missing.length}}</span>
   <span class="tip">{{sideOpen?t('最小化能力面板'):t('打开能力面板')}}</span></button>
  <button class="dockbtn save" :class="{on:!!currentRecipe,busy:saveBusy}"
   :aria-label="t('保存配方')" @click="onSaveClick">
   <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M5 3.5h11L20.5 8v12a1 1 0 0 1-1 1h-14a1 1 0 0 1-1-1v-15.5a1 1 0 0 1 .5-1Z"/><path d="M8 3.5v5h8v-5"/><rect x="7.5" y="13.5" width="9" height="7" rx="1"/></svg>
   <span v-if="currentRecipe" class="dockdot"></span>
   <span class="tip">{{currentRecipe?t('保存配方')+'「'+currentRecipe.name+'」':t('保存配方')}}</span></button>
  <button class="dockbtn lib" :class="{on:recipesOpen}" :aria-label="t('已保存配方')" @click="toggleRecipes">
   <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M12 3.5 21 8l-9 4.5L3 8Z"/><path d="m3.5 12.5 8.5 4.2 8.5-4.2"/><path d="m3.5 16.8 8.5 4.2 8.5-4.2"/></svg>
   <span class="tip">{{t('已保存配方')}}</span></button>
  <div class="dockmore"><div class="dockmore-in">
   <button class="dockbtn" :aria-label="t('一键示例')" @click="currentRecipe=null;emit('example')">
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linejoin="round"><path d="M11 3.5 12.8 9 18.5 11 12.8 13 11 18.5 9.2 13 3.5 11 9.2 9Z"/><path d="M18.5 15.5l.8 2.2 2.2.8-2.2.8-.8 2.2-.8-2.2-2.2-.8 2.2-.8Z" fill="currentColor" stroke="none"/></svg>
    <span class="tip">{{t('一键示例')}}</span></button>
   <button class="dockbtn" :aria-label="t('导出配方')" @click="exportRecipe">
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M12 15V4M7.5 8 12 3.5 16.5 8"/><path d="M4 15.5v3A2.5 2.5 0 0 0 6.5 21h11A2.5 2.5 0 0 0 20 18.5v-3"/></svg>
    <span class="tip">{{t('导出配方')}}</span></button>
   <button class="dockbtn" :aria-label="t('导入配方')" @click="importOpen=true;if(!importBusy){importErr='';importPreview=null}">
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M12 4v11M7.5 10.5 12 15l4.5-4.5"/><path d="M4 15.5v3A2.5 2.5 0 0 0 6.5 21h11A2.5 2.5 0 0 0 20 18.5v-3"/></svg>
    <span class="tip">{{t('导入配方')}}</span></button>
   <span class="docksep"></span>
   <button class="dockbtn mode" :class="{on:mode==='graph'}" :aria-label="t('节点图与检查')" @click="mode='graph'">
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round"><circle cx="6" cy="6" r="2.8"/><circle cx="18" cy="9" r="2.8"/><circle cx="9" cy="18" r="2.8"/><path d="M8.5 7.2 15.4 8.4M7.3 8.6l1 6.6M15.8 11.4l-4.3 4.4"/></svg>
    <span class="tip">{{t('节点图与检查')}}</span></button>
   <button class="dockbtn mode" :class="{on:mode==='form'}" :aria-label="t('表单运行')" @click="mode='form'">
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round"><path d="M9 5.5h11M9 12h11M9 18.5h11"/><circle cx="4.8" cy="5.5" r="1.3" fill="currentColor" stroke="none"/><circle cx="4.8" cy="12" r="1.3" fill="currentColor" stroke="none"/><circle cx="4.8" cy="18.5" r="1.3" fill="currentColor" stroke="none"/></svg>
    <span class="tip">{{t('表单运行')}}</span></button>
  </div></div>
  <button class="dockbtn run" :disabled="missing.length>0" :aria-label="t('运行工作流')"
   @click="stack.length?emit('toast','先返回上层保存子图再运行'):emit('run')">
   <svg viewBox="0 0 24 24" fill="currentColor"><path d="M8 5.2v13.6c0 .9 1 1.5 1.8 1L20 13a1.15 1.15 0 0 0 0-2L9.8 4.2C9 3.7 8 4.3 8 5.2Z"/></svg>
   <span class="tip">{{missing.length?t('缺失能力补齐后可运行'):t('运行工作流')}}</span></button>
  <button class="dockbtn chev" :aria-label="dock.collapsed?t('展开工具列'):t('收起工具列')" @click="toggleDock">
   <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><path d="M6 9.5 12 15.5 18 9.5"/></svg>
   <span class="tip">{{dock.collapsed?t('展开工具列'):t('收起工具列')}}</span></button>
 </nav>
 <div v-if="recipesOpen" class="recipesbg" @click="recipesOpen=false;menuFor=null"></div>
 <section v-if="recipesOpen" class="recipes" ref="panelRef" :style="panelStyle"
  :aria-label="t('已保存配方')">
  <header class="recipes-head">
   <b>{{t('已保存配方')}}</b>
   <span class="chip num">{{recipes.length}}</span>
   <span v-if="currentRecipe" class="muted small recipes-cur">{{t('当前')}}：{{currentRecipe.name}}</span>
   <button class="recipes-x" :aria-label="t('关闭')" @click="recipesOpen=false;menuFor=null">×</button>
  </header>
  <div v-if="exportMode" class="exportbar">
   <button class="btn sm primary" :disabled="exportBusy||!exportSel.size" @click="exportSelectedZip">导出所选 zip（{{exportSel.size}}）</button>
   <button class="btn sm" @click="exportCurrent">导出当前画布</button>
   <button class="btn sm" @click="exportMode=false;exportSel=new Set()">取消</button>
  </div>
  <div class="recipes-list" @scroll="menuFor=null">
   <p v-if="recipesBusy" class="recipes-note">{{t('载入中…')}}</p>
   <div v-else-if="recipesErr" class="recipes-note">
    <p>{{t('配方库载入失败')}}：{{recipesErr}}</p>
    <button class="btn sm" @click="loadRecipes">{{t('重试')}}</button></div>
   <div v-else-if="!recipes.length" class="recipes-empty">
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><path d="M12 3.5 21 8l-9 4.5L3 8Z"/><path d="m3.5 12.5 8.5 4.2 8.5-4.2"/><path d="m3.5 16.8 8.5 4.2 8.5-4.2"/></svg>
    <b>{{t('还没有已保存配方')}}</b>
    <p class="muted small">{{t('点工具列的保存图标，把当前画布存成配方；导入的配方也会自动存进来。')}}</p>
    <button class="btn sm primary" @click="onSaveClick">{{t('保存当前画布')}}</button>
   </div>
   <template v-else>
    <div v-for="(r,i) in recipes" :key="r.id" class="recipe-row"
     :class="{cur:currentRecipe?.id===r.id,busy:recipeBusyId===r.id}"
     :style="{animationDelay:Math.min(i,10)*35+'ms'}">
     <template v-if="renameId===r.id">
      <input class="inp recipe-rename" v-model="renameText" :aria-label="t('改名')"
       @keyup.enter="renameRecipe(r)" @keyup.esc="renameId=null">
      <button class="btn sm primary" :disabled="recipeBusyId===r.id" @click="renameRecipe(r)">{{t('确认')}}</button>
      <button class="btn sm" @click="renameId=null">{{t('取消')}}</button>
     </template>
     <template v-else-if="deleteId===r.id">
      <span class="recipe-del">{{t('删除')}}「{{r.name}}」？</span>
      <button class="btn sm danger" :disabled="recipeBusyId===r.id" @click="deleteRecipe(r)">{{t('删除')}}</button>
      <button class="btn sm" @click="deleteId=null">{{t('取消')}}</button>
     </template>
     <template v-else>
      <input v-if="exportMode" type="checkbox" class="exportchk" :checked="exportSel.has(r.id)"
       :aria-label="'选择导出 '+r.name" @change="toggleExportSel(r.id)">
      <button class="recipe-main" :title="t('点击载入画布（不自动运行）')" @click="exportMode?toggleExportSel(r.id):useRecipe(r)">
       <span class="recipe-name"><i v-if="currentRecipe?.id===r.id" class="recipe-dot"></i>{{r.name}}</span>
       <span class="recipe-meta num">{{r.node_count}} {{t('节点')}} · {{r.edge_count}} {{t('连线')}}<template v-if="r.updated_at"> · {{fmtWhen(r.updated_at)}}</template></span>
      </button>
      <button class="recipe-more" :class="{on:menuFor===r.id}" :aria-label="t('配方操作')"
       @click.stop="openMenu(r,$event)">
       <svg viewBox="0 0 24 24" fill="currentColor"><circle cx="5" cy="12" r="1.9"/><circle cx="12" cy="12" r="1.9"/><circle cx="19" cy="12" r="1.9"/></svg>
      </button>
     </template>
    </div>
   </template>
  </div>
  <template v-if="menuFor">
   <div class="recipes-menubg" @click="menuFor=null"></div>
   <div class="recipes-menu" :style="{top:menuPos.top+'px'}" role="menu">
    <button @click="renameId=menuFor;renameText=recipes.find(x=>x.id===menuFor)?.name||'';menuFor=null;
      nextTick(()=>panelRef?.querySelector('.recipe-rename')?.select())">{{t('改名')}}</button>
    <button @click="duplicateRecipe(recipes.find(x=>x.id===menuFor))">{{t('增加副本')}}</button>
    <button class="danger" @click="deleteId=menuFor;menuFor=null">{{t('删除')}}</button>
   </div>
  </template>
 </section>
 <!-- no backdrop: hard switch, clicks elsewhere (canvas, nodes,
      dock) must not close the pinned capability panel -->
 <section v-if="sideOpen" class="recipes cappanel" :style="capPanelStyle"
  :aria-label="t('能力面板')">
  <header class="recipes-head">
   <b>{{t('能力面板')}}</b>
   <span class="chip num" :class="missing.length?'err':'ok'">{{missing.length?t('缺失')+' '+missing.length:t('均已加载')}}</span>
   <button class="recipes-x" :aria-label="t('关闭')" @click="setSideCollapsed(true)">×</button>
  </header>
  <div class="captabs">
    <button :class="{on:tab==='missing'}" @click="tab='missing'">缺失能力({{missing.length}})</button>
    <button :class="{on:tab==='models'}" @click="tab='models'">引用模型({{models.length}})</button>
    <button :class="{on:tab==='params'}" @click="tab='params'">{{t('节点参数')}}</button>
  </div>
  <div class="cappane">
   <div v-if="tab==='missing'" class="pane">
    <p v-if="!missing.length"><span class="chip ok">{{t('所需节点均已加载')}}</span></p>
    <p v-if="!missing.length" class="muted small">{{t('图引用的 skill / MCP / preset / 模型与本机清单核对无缺失，运行已解锁。')}}</p>
    <div v-for="m in missing" :key="m.name" class="miss">
      <b>{{m.name}}</b><span class="chip warn">引用 ×{{m.refs}}</span>
      <div class="muted small">{{m.kind}}<span v-if="m.version"> · {{m.version}}</span><span v-if="m.source"> · {{m.source}}</span></div>
      <div class="row" style="margin-top:8px">
       <button class="btn sm" :disabled="!m.source" @click="emit('install',m)">{{t('一键安装')}}</button>
       <button class="btn sm" @click="emit('toast','已复制名称，去市场搜索：'+m.name)">{{t('跳转搜索')}}</button>
       <button class="btn sm dark" @click="emit('make',m)">{{t('让模型现做')}}</button>
      </div>
    </div>
   </div>
   <div v-else-if="tab==='models'" class="pane">
    <div v-for="m in models" :key="m.name" class="miss"><b class="num">{{m.name}}</b>
     <span class="chip" :class="m.available?'ok':'err'">{{m.available?'可用':'缺失'}}</span>
     <div class="muted small">{{m.where}} · 引用 ×{{m.refs}}</div></div>
    <p v-if="!models.length" class="muted">{{t('尚未配置模型，去设置侧栏填 API。')}}</p>
   </div>
   <div v-else class="pane">
    <NodeParams v-if="sel" :key="sel.id" :node="sel" @delete="delNode" @fill-param="fillParam"
     @enter-subgraph="enterSubgraph" @export-subgraph="exportSubgraph"
     @change="syncNodes"/>
    <p v-else class="muted">点一个节点看参数。</p>
   </div>
  </div>
 </section>
 <div v-if="pickerOpen" class="pickerbg" @click="pickerOpen=false"></div>
 <div v-if="pickerOpen" class="picker card" :style="pickerStyle">
  <div class="pickercats">
   <button v-for="c in NODE_CATEGORIES" :key="c.id" :class="{on:pickerCat===c.id}"
    @click="pickerCat=c.id">{{t(c.label)}}<span class="muted num"> {{c.id==='custom'?customDefs.length:c.types.length}}</span></button>
  </div>
  <template v-if="pickerCat==='custom'">
   <p v-if="customErr" class="small" style="color:var(--danger,#c0392b)">{{customErr}}</p>
   <div class="pickergrid">
    <div v-for="def in customDefs" :key="def.id" class="pickernode customdef">
     <button class="customadd" @click="addCustomNode(def)" :title="'添加到画布：'+(def.description||def.name)">
      <span class="dot" :style="{background:def.color||'#00897b'}"></span>
      <span class="customname">{{def.name}}</span>
      <span class="muted small num">{{def.execution.kind}} · 入 {{(def.inputs||[]).length}} · 出 {{(def.outputs||[]).length}}</span>
     </button>
     <button class="customicon" title="编辑定义" @click="openCustomForm(def)">✎</button>
     <button class="customicon" title="删除定义" @click="deleteCustomDef(def)">×</button>
    </div>
    <button class="pickernode" @click="openCustomForm(null)">
     <span class="dot" style="background:#00897b"></span>＋ 新建自定义节点
     <span class="muted small">prompt / code / http</span></button>
   </div>
   <p v-if="!customDefs.length&&!customBusy" class="muted small">
    还没有自定义节点。点「新建」定义一个，或让 agent 调 POST /api/custom-nodes 注册，之后会出现在这里。</p>
   <div v-if="customFormOpen" class="customform">
    <div class="row" style="gap:8px;flex-wrap:wrap">
     <div class="field" style="flex:2;min-width:160px"><label>名称 *</label>
      <input class="inp" v-model="customForm.name" placeholder="如 价格格式化"></div>
     <div class="field" style="flex:1;min-width:130px"><label>执行方式 *</label>
      <select class="inp" v-model="customForm.kind">
       <option value="prompt">prompt（模型）</option>
       <option value="code">code（需审批）</option>
       <option value="http">http（需审批）</option></select></div>
    </div>
    <div class="field"><label>描述</label>
     <input class="inp" v-model="customForm.description" placeholder="一句话说明这个节点做什么"></div>
    <template v-if="customForm.kind==='prompt'">
     <div class="field"><label>Prompt（用 &#123;&#123;字段名&#125;&#125; 引用输入）*</label>
      <textarea class="inp" rows="4" v-model="customForm.prompt"
       placeholder="把下面的文本改写成正式语气：&#123;&#123;text&#125;&#125;"></textarea></div>
     <div class="field"><label>角色 role</label>
      <select class="inp" v-model="customForm.role">
       <option v-for="r in ['researcher','analyst','coder','reviewer','planner','operator','writer']" :key="r">{{r}}</option>
      </select></div>
    </template>
    <template v-if="customForm.kind==='code'">
     <div class="field"><label>语言</label>
      <select class="inp" v-model="customForm.language">
       <option value="python">python</option><option value="javascript">javascript</option>
      </select></div>
     <div class="field"><label>代码（输入经 stdin JSON 传入，stdout 输出 JSON 对象按端口名映射）*</label>
      <textarea class="inp num" rows="5" v-model="customForm.code"
       placeholder="import sys, json; d=json.load(sys.stdin); print(json.dumps({'result': d}))"></textarea></div>
    </template>
    <template v-if="customForm.kind==='http'">
     <div class="field"><label>URL / 方法（URL 与 body 可用 &#123;&#123;字段名&#125;&#125;）*</label>
      <div class="row"><input class="inp num" style="flex:1" v-model="customForm.url" placeholder="https://…">
       <select class="inp" style="width:110px" v-model="customForm.method">
        <option v-for="m in ['GET','POST','PUT','PATCH','DELETE']" :key="m">{{m}}</option></select></div></div>
     <div class="field"><label>请求体 body（可留空）</label>
      <textarea class="inp num" rows="3" v-model="customForm.body"></textarea></div>
    </template>
    <div class="field"><label>输入字段（每行 名称:类型:required:标签，类型 text/number/boolean/json）</label>
     <textarea class="inp num" rows="3" v-model="customForm.inputsSpec"></textarea></div>
    <div class="field"><label>输出端口（逗号分隔，数量即端口数）*</label>
     <input class="inp num" v-model="customForm.outputsSpec" placeholder="result, detail"></div>
    <div class="row" style="justify-content:flex-end;gap:8px">
     <button class="btn" @click="customFormOpen=false">取消</button>
     <button class="btn primary" :disabled="customBusy" @click="saveCustomDef">
      {{customEditId?'保存修改':'注册到节点库'}}</button>
    </div>
   </div>
  </template>
  <div v-else class="pickergrid">
   <button v-for="k in pickerTypes" :key="k" class="pickernode" @click="addNode(k)">
    <span class="dot" :style="{background:NODE_TYPES[k].color}"></span>{{t(NODE_TYPES[k].label)}}
    <span class="muted small num">{{k}}</span></button>
  </div>
  <button class="pickerclose" title="关闭" @click="pickerOpen=false">×</button>
 </div>
 <div v-if="stack.length" class="crumb">
  <button class="btn sm" @click="exitSubgraph">{{t('← 返回上层（保存子图）')}}</button>
  <span class="muted small">子图编辑中：{{stack.map(x=>x.name).join(' / ')}}（对外只暴露容器接口，细节藏在里面）</span>
 </div>
 <div v-if="mode==='graph'" class="grapharea" @dragover.prevent @drop="onDrop">
  <div class="palette">
    <input class="inp search" v-model="search" placeholder="定位节点名称、类型…" @keyup.enter="doSearch">
  </div>
  <VueFlow v-model:nodes="flowNodes" v-model:edges="flowEdges" :node-types="{card:NodeCard}"
    :delete-key-code="null"
    :default-viewport="{x:16,y:110,zoom:.64}" :min-zoom=".15" :max-zoom="2"
    @init="onFlowInit" @connect="onConnect" :is-valid-connection="isValidConnection" @node-drag-stop="onDragStop" @node-click="e=>emit('select',e.node.id)"
    @node-double-click="e=>enterSubgraph(props.nodes.find(n=>n.id===e.node.id))" @edge-click="onEdgeClick">
   <Background :gap="24" :size="1.3" pattern-color="var(--line)"/>
   <Controls position="bottom-right"/>
   <MiniMap position="bottom-left" pannable zoomable/>
  </VueFlow>
  <div v-if="legendOpen" class="legend">连线颜色即数据类型：
   <span v-for="(c,k) in PORT_COLOR" :key="k" class="chip" :style="{color:c}">{{PORT_LABEL[k]}}</span>
   <span class="muted">拖端口连线（条件真/假、分类每类一个出口） · 点连线删除 · Delete/Backspace 删除选中节点 · 拖入配方 JSON 只预览不执行 · 串行执行</span>
   <button class="legendx" aria-label="关闭图例" title="关闭图例" @click="setLegend(false)">✕</button></div>
  <button v-else class="legendmini" aria-label="显示图例" @click="setLegend(true)">图例</button>
 </div>
 <div v-else class="formarea">
  <div class="formcol">
   <p class="muted small">几十个节点收成一张清爽表单——只露标记「暴露」的关键参数，改动同步回节点。</p>
   <div v-for="n in nodes.filter(n=>n.exposed)" :key="n.id" class="card" style="margin-bottom:12px">
    <div class="row"><span class="dot" :style="{background:NODE_TYPES[n.type]?.color||'var(--muted)'}"></span>
     <b>{{n.name}}</b><span class="muted small">{{t(NODE_TYPES[n.type]?.label||n.type)}}<span v-if="n.preset"> · {{n.preset}}</span></span></div>
    <div style="margin-top:10px"><NodeParams :node="n" compact/></div>
   </div>
   <p v-if="!nodes.some(n=>n.exposed)" class="muted">没有暴露参数的节点，去节点图里勾选。</p>
  </div>
  <aside class="card formside"><h3>运行状态</h3>
   <p class="muted small">调整左侧参数后点「运行工作流」，节点状态实时回到节点图与任务中心。缺失能力未补齐时运行禁用。</p>
   <p><span class="chip" :class="missing.length?'err':'ok'">{{missing.length?`缺失 ${missing.length} 项`:'可以运行'}}</span></p>
   <button class="btn primary" :disabled="missing.length>0"
    @click="stack.length?emit('toast','先返回上层保存子图再运行'):emit('run')">{{t('运行工作流')}}</button>
  </aside>
 </div>

 <div v-if="saveNameOpen" class="modal-bg" @click.self="saveNameOpen=false">
  <div class="modal savemodal">
   <h3 style="margin-top:0">{{t('保存配方')}}</h3>
   <p class="muted small">{{t('给当前画布起个名字存入配方库，之后点保存图标会直接覆盖这一份。')}}</p>
   <div class="field"><label>{{t('配方名称')}}</label>
    <input id="pa-save-name" class="inp" v-model="saveNameText" maxlength="80"
     @keyup.enter="confirmSaveName" @keyup.esc="saveNameOpen=false"></div>
   <div class="row" style="justify-content:flex-end">
    <button class="btn" @click="saveNameOpen=false">{{t('取消')}}</button>
    <button class="btn primary" :disabled="saveBusy" @click="confirmSaveName">{{saveBusy?t('保存中…'):t('保存到配方库')}}</button>
   </div>
  </div>
 </div>
 <div v-if="importOpen" class="modal-bg" @click.self="importOpen=false">
  <div class="modal">
   <h3 style="margin-top:0">{{t('导入配方')}}</h3>
   <p class="muted small">选择「导出配方」生成的 recipe.json、含多个工作流的 .zip 包，或粘贴配方 JSON。zip 会逐个预览，勾选后批量存入配方库（不载入画布、不执行）。导入前会校验版本/节点类型/连线，剥离密钥与 approved 等保留字段，先预览、确认后才载入画布（不自动执行）。</p>
   <div class="field"><label>配方文件（.json ≤1MB / .zip ≤20MB）</label>
    <input class="inp" type="file" accept=".json,.zip,application/json,application/zip" @change="onImportFile"></div>
   <div class="field"><label>或粘贴配方 JSON</label>
    <textarea class="inp num" rows="7" v-model="importText" placeholder='{"name":"workflow","version":1,"nodes":[...],"edges":[...]}'></textarea></div>
   <div class="row"><button class="btn" :disabled="importBusy" @click="previewRecipe(importText)">{{importBusy?'校验中…':'解析预览'}}</button>
    <button v-if="importBusy" class="btn" @click="cancelImport">取消校验</button>
    <button class="btn" @click="importOpen=false">关闭</button></div>
   <p v-if="importBusy" class="small importstage" role="status"><span class="importspin"></span>{{importStage||'处理中…'}}</p>
   <p v-if="importErr" class="small" style="color:var(--danger,#c0392b)">{{importErr}}</p>
   <div v-if="zipItems" class="card" style="margin-top:14px">
    <b>zip 预览：{{zipPkg?.filename||zipFile?.name}}</b>
    <span class="chip info">{{zipPkg?.ok_count??zipOkCount}} 可导入</span>
    <span class="chip" v-if="zipPkg?.invalid_count">{{zipPkg.invalid_count}} 无效</span>
    <span class="chip" v-if="zipPkg?.skipped_count">{{zipPkg.skipped_count}} 跳过</span>
    <div style="max-height:300px;overflow:auto;margin-top:10px">
     <div v-for="it in zipItems" :key="it.path" class="row" style="align-items:flex-start;gap:8px;padding:6px 0;border-bottom:1px solid var(--border,#8883)">
      <input type="checkbox" :disabled="it.status!=='ok'||!!zipResult" v-model="zipSel[it.path]" style="margin-top:3px">
      <div style="flex:1;min-width:0">
       <div><b>{{it.name||it.path}}</b>
        <span class="chip" :class="it.status==='ok'?'info':''">{{it.status==='ok'?'可导入':it.status==='invalid'?'无效':'跳过'}}</span>
        <span class="chip" v-if="it.status==='ok'">{{it.node_count}} 节点</span>
        <span class="chip" v-if="it.status==='ok'">{{it.edge_count}} 连线</span></div>
       <div class="muted small num" style="word-break:break-all">{{it.path}}</div>
       <div v-if="it.reason" class="small" :style="{color:it.status==='invalid'?'var(--danger,#c0392b)':'var(--muted,#888)'}">{{it.reason}}</div>
       <div v-if="it.preview?.stripped?.length" class="muted small">已剥离秘密/保留字段：{{it.preview.stripped.join(', ')}}</div>
      </div>
     </div>
    </div>
    <div v-if="zipResult" class="small" style="margin-top:10px">
     <div>已存入配方库 {{zipResult.saved?.length||0}} 个<span v-if="zipResult.saved?.length">：{{zipResult.saved.map(x=>x.recipe?.name||x.path).join('、')}}</span>（未执行，在配方库中载入画布）</div>
     <div v-for="fl in (zipResult.failed||[])" :key="fl.path" style="color:var(--danger,#c0392b)">失败 {{fl.path}}：{{fl.reason||fl.code}}</div>
    </div>
    <div class="row" style="margin-top:10px">
     <button v-if="!zipResult" class="btn primary" :disabled="importBusy||!zipSelCount" @click="confirmZipImport">{{importBusy?'处理中…':'批量存入配方库（'+zipSelCount+' 个）'}}</button>
     <button class="btn" @click="zipResult?importOpen=false:resetZip()">{{zipResult?'完成':'重新选择'}}</button></div>
   </div>
   <div v-if="importPreview" class="card" style="margin-top:14px">
    <b>预览：{{importPreview.name}}</b>
    <span class="chip info">v{{importPreview.version}}</span>
    <span class="chip">{{importPreview.nodes.length}} 节点</span>
    <span class="chip">{{(importPreview.edges||[]).length}} 连线</span>
    <div class="muted small" style="margin-top:8px">{{importPreview.nodes.map(n=>(NODE_TYPES[n.type]?.label||n.type)+'「'+n.name+'」').join(' · ')}}</div>
    <div v-if="importPreview.models?.length" class="muted small">引用模型：{{importPreview.models.join(', ')}}</div>
    <div v-if="importPreview.dependencies?.length" class="muted small">依赖：{{importPreview.dependencies.map(d=>d.name||d).join(', ')}}（缺失会在画布右侧提示）</div>
    <div v-for="w in (importPreview.warnings||[])" :key="w" class="small" style="color:var(--warn,#b26a00)">警告：{{w}}</div>
    <div v-if="importPreview.stripped?.length" class="muted small">已剥离秘密/保留字段：{{importPreview.stripped.join(', ')}}</div>
    <p v-if="nodes.length" class="small" style="color:var(--warn,#b26a00)">确认导入将替换当前画布的 {{nodes.length}} 个节点（未保存的改动会丢失）。</p>
    <div class="row" style="margin-top:10px">
     <button class="btn primary" :disabled="importBusy" @click="confirmImport">{{importBusy?'处理中…':'确认导入到画布'}}</button>
     <button class="btn" @click="importPreview=null">重新选择</button></div>
   </div>
  </div>
 </div>
</div>
</template>
<style scoped>
.canvaswrap{display:flex;flex-direction:column;height:100%;min-height:0;flex:1;position:relative;
/* dock metrics: halved size scaled back up 1.3x per user; mobile bumps touch targets below */
--db:calc(23px*var(--dockscale,1.3));--da:calc(31px*var(--dockscale,1.3));--dt:calc(27px*var(--dockscale,1.3));--dpad:calc(5px*var(--dockscale,1.3));--dgap:calc(3px*var(--dockscale,1.3));--dr:calc(16px*var(--dockscale,1.3));--dgrip:calc(15px*var(--dockscale,1.3));--dockoff:calc(62px*var(--dockscale,1.3))}
/* floating title pill (toolbar row removed: canvas takes the full area) */
.runprog{display:inline-flex;align-items:center;gap:8px;font-size:12px;color:var(--muted)}
.runprog-track{width:150px;height:7px;border-radius:99px;background:color-mix(in srgb,var(--line) 70%,transparent);overflow:hidden}
.runprog-track i{display:block;height:100%;border-radius:99px;transition:width .6s ease;
 background:linear-gradient(90deg,#7c6cf0,#22a06b)}
.titlepill{position:absolute;top:12px;left:12px;z-index:12;display:flex;align-items:center;gap:10px;
padding:8px 16px;border-radius:999px;background:var(--glass);backdrop-filter:blur(20px) saturate(1.6);
border:1px solid color-mix(in srgb,var(--ink) 10%,transparent);box-shadow:var(--shadow);
animation:pillIn .5s cubic-bezier(.22,1.25,.36,1) both;transition:left .45s cubic-bezier(.22,1,.36,1),top .45s cubic-bezier(.22,1,.36,1)}
.dock-left .titlepill{left:var(--dockoff)}.dock-top .titlepill{top:var(--dockoff)}
@keyframes pillIn{from{opacity:0;transform:translateY(-10px) scale(.96)}}
/* ===== liquid-glass floating dock ===== */
.dock{position:absolute;z-index:30;display:flex;align-items:center;gap:var(--dgap);padding:var(--dpad);
border-radius:var(--dr);color:var(--ink);
background:linear-gradient(150deg,color-mix(in srgb,var(--surface) 58%,transparent),
 color-mix(in srgb,var(--surface) 30%,transparent) 55%,color-mix(in srgb,var(--surface) 44%,transparent));
backdrop-filter:blur(24px) saturate(1.8);-webkit-backdrop-filter:blur(24px) saturate(1.8);
border:1px solid color-mix(in srgb,var(--ink) 13%,transparent);
box-shadow:inset 0 1px 0 color-mix(in srgb,#fff 55%,transparent),
 inset 0 -1px 0 color-mix(in srgb,var(--ink) 8%,transparent),
 inset 1px 0 0 color-mix(in srgb,#fff 22%,transparent),0 18px 44px rgba(10,10,25,.20);
transition:top .55s cubic-bezier(.22,1.25,.36,1),bottom .55s cubic-bezier(.22,1.25,.36,1),
 left .55s cubic-bezier(.22,1.25,.36,1),right .55s cubic-bezier(.22,1.25,.36,1),box-shadow .3s}
.dock::before{content:"";position:absolute;inset:0;border-radius:inherit;pointer-events:none;
background:linear-gradient(180deg,color-mix(in srgb,#fff 26%,transparent),transparent 42%)}
.dock.vert{flex-direction:column}.dock.vert.rev{flex-direction:column-reverse}
.dock:not(.vert){flex-direction:row}.dock:not(.vert).rev{flex-direction:row-reverse}
.dock.dragging{transition:box-shadow .2s;box-shadow:inset 0 1px 0 color-mix(in srgb,#fff 55%,transparent),
 0 26px 56px rgba(10,10,25,.30);cursor:grabbing}
.dockbtn{position:relative;flex:none;width:var(--db);height:var(--db);border:1px solid transparent;border-radius:8px;
background:transparent;color:var(--ink);display:grid;place-items:center;
transition:background .28s,filter .28s,transform .38s cubic-bezier(.22,1.4,.36,1),box-shadow .28s,color .28s}
.dockbtn svg{width:calc(13px*var(--dockscale,1.3));height:calc(13px*var(--dockscale,1.3));transition:transform .45s cubic-bezier(.22,1.3,.36,1)}
.dockbtn:hover:not(:disabled){background:color-mix(in srgb,var(--ink) 10%,transparent);
filter:brightness(.94);transform:scale(1.08)}
.dockbtn:active:not(:disabled){transform:scale(.92);
box-shadow:inset 0 2px 7px rgba(0,0,0,.30),0 1px 2px rgba(0,0,0,.16)}
.dockbtn:disabled{opacity:.38;cursor:not-allowed}
.dockbtn.grip{height:var(--dgrip);color:var(--muted);cursor:grab;touch-action:none}
.dockbtn.grip:active{cursor:grabbing}
.dockbtn.chev{height:var(--dgrip);color:var(--muted)}
.dock:not(.vert) .grip,.dock:not(.vert) .chev{width:var(--dgrip);height:var(--db)}
.dock:not(.vert) .grip svg,.dock:not(.vert) .chev svg{transform:rotate(90deg)}
.dock.vert.rev .chev svg{transform:rotate(180deg)}
.dock.vert.collapsed .chev svg{transform:rotate(180deg)}
.dock.vert.rev.collapsed .chev svg{transform:none}
.dock:not(.vert).collapsed .chev svg{transform:rotate(-90deg)}
/* add-node: biggest + inverted (black on light, white on dark) */
.dockbtn.add{width:var(--da);height:var(--da);border-radius:11px;background:var(--ink);color:var(--bg);
box-shadow:0 10px 24px color-mix(in srgb,var(--ink) 38%,transparent),
 inset 0 1px 0 color-mix(in srgb,var(--bg) 35%,transparent)}
.dockbtn.add svg{width:calc(16px*var(--dockscale,1.3));height:calc(16px*var(--dockscale,1.3))}
.dockbtn.add:hover{background:var(--ink);filter:brightness(.86);transform:scale(1.09)}
.dockbtn.add.on{outline:2px solid var(--accent);outline-offset:2px}
.dockbtn.add.on svg{transform:rotate(45deg)}
/* template library: second biggest, right beside add-node */
.dockbtn.tpl{width:var(--dt);height:var(--dt);border-radius:10px;
background:color-mix(in srgb,var(--surface) 62%,transparent);
border-color:color-mix(in srgb,var(--ink) 14%,transparent);
box-shadow:0 6px 16px rgba(10,10,25,.14),inset 0 1px 0 color-mix(in srgb,#fff 50%,transparent)}
.dockbtn.tpl svg{width:calc(15px*var(--dockscale,1.3));height:calc(15px*var(--dockscale,1.3))}
.dockbtn.run{width:var(--dt);height:var(--dt);border-radius:10px;background:var(--accent);color:#fff;
box-shadow:0 8px 20px color-mix(in srgb,var(--accent) 45%,transparent),
 inset 0 1px 0 rgba(255,255,255,.35)}
.dockbtn.run:hover:not(:disabled){background:var(--accent);filter:brightness(.92)}
.dockbtn.mode.on,.dockbtn.cap.on,.dockbtn.save.on,.dockbtn.lib.on{background:color-mix(in srgb,var(--accent) 20%,transparent);color:var(--accent);
border-color:color-mix(in srgb,var(--accent) 35%,transparent)}
.dockbadge{position:absolute;top:-5px;right:-5px;min-width:13px;height:13px;padding:0 3px;border-radius:999px;
background:#e5484d;color:#fff;font-size:9px;font-weight:700;display:grid;place-items:center;z-index:2}
.docksep{flex:none;width:14px;height:1px;background:color-mix(in srgb,var(--ink) 16%,transparent);margin:2px 0}
.dock:not(.vert) .docksep{width:1px;height:14px;margin:0 2px}
/* collapsible middle group: spring grid-rows/columns; side padding gives
   hover tips room to escape the overflow clip without widening the dock */
.dockmore{display:grid;grid-template-rows:1fr;opacity:1;
transition:grid-template-rows .55s cubic-bezier(.22,1.25,.36,1),opacity .35s}
.dockmore-in{display:flex;flex-direction:column;align-items:center;gap:var(--dgap);overflow:hidden;
min-height:0;padding:0 130px;margin:0 -130px;pointer-events:none}
.dockmore-in .dockbtn{pointer-events:auto}
.dock.rev .dockmore-in{flex-direction:column-reverse}
.dock:not(.vert) .dockmore{grid-template-rows:none;grid-template-columns:1fr;
transition:grid-template-columns .55s cubic-bezier(.22,1.25,.36,1),opacity .35s}
.dock:not(.vert) .dockmore-in{flex-direction:row;min-width:0;padding:44px 0;margin:-44px 0}
.dock:not(.vert).rev .dockmore-in{flex-direction:row-reverse}
.dock.collapsed .dockmore{grid-template-rows:0fr;opacity:0}
.dock:not(.vert).collapsed .dockmore{grid-template-columns:0fr}
/* hover title: slides in from the dock's inner side */
.tip{position:absolute;z-index:40;white-space:nowrap;pointer-events:none;opacity:0;
background:var(--ink);color:var(--bg);font-size:11px;font-weight:650;padding:4px 9px;border-radius:999px;
box-shadow:0 8px 22px rgba(10,10,25,.28);
transition:opacity .25s,transform .38s cubic-bezier(.22,1.35,.36,1)}
.dock-right .tip{right:calc(100% + 9px);top:50%;transform:translate(7px,-50%) scale(.94)}
.dock-left .tip{left:calc(100% + 9px);top:50%;transform:translate(-7px,-50%) scale(.94)}
.dock-top .tip{top:calc(100% + 9px);left:50%;transform:translate(-50%,-7px) scale(.94)}
.dock-bottom .tip{bottom:calc(100% + 9px);left:50%;transform:translate(-50%,7px) scale(.94)}
.dockbtn:hover .tip{opacity:1;transition-delay:.14s}
.dock-right .dockbtn:hover .tip,.dock-left .dockbtn:hover .tip{transform:translate(0,-50%) scale(1)}
.dock-top .dockbtn:hover .tip,.dock-bottom .dockbtn:hover .tip{transform:translate(-50%,0) scale(1)}
.crumb{position:absolute;top:64px;left:50%;transform:translateX(-50%);z-index:11;
display:flex;align-items:center;gap:12px;padding:7px 14px;border-radius:999px;white-space:nowrap;
background:var(--glass);backdrop-filter:blur(20px) saturate(1.6);
border:1px solid color-mix(in srgb,var(--ink) 10%,transparent);box-shadow:var(--shadow);
animation:pillIn .45s cubic-bezier(.22,1.25,.36,1) both}
.dock-top .crumb{top:calc(var(--dockoff) + 44px)}
.grapharea{flex:1;min-height:0;position:relative;overflow:hidden}
.grapharea .vue-flow{position:absolute;inset:0}
.palette{position:absolute;top:64px;left:12px;z-index:10;width:min(300px,calc(100% - var(--dockoff) - 24px));
transition:left .45s cubic-bezier(.22,1,.36,1),top .45s cubic-bezier(.22,1,.36,1)}
.dock-left .palette{left:var(--dockoff)}.dock-top .palette{top:calc(var(--dockoff) + 44px)}
.palette .search{border-radius:999px;box-shadow:var(--shadow);
background:color-mix(in srgb,var(--surface) 78%,transparent);backdrop-filter:blur(16px) saturate(1.5)}
.pane{padding:14px 2px;animation:paneIn .4s cubic-bezier(.22,1.15,.36,1) both}
@keyframes paneIn{from{opacity:0;transform:translateY(8px)}}
.miss{border:1px solid var(--line);border-radius:12px;padding:12px;margin-bottom:10px;
transition:border-color .25s,filter .25s}
.miss:hover{filter:brightness(.985)}
:deep(.vue-flow__controls){transition:right .45s,bottom .45s,left .45s;overflow:hidden;border-radius:12px}
.dock-right :deep(.vue-flow__controls){right:var(--dockoff)}
.dock-bottom :deep(.vue-flow__controls){bottom:var(--dockoff)}
.dock-left :deep(.vue-flow__minimap){left:var(--dockoff)}
.dock-bottom :deep(.vue-flow__minimap){bottom:var(--dockoff)}
.legend{position:absolute;left:50%;transform:translateX(-50%);bottom:12px;z-index:10;
display:flex;gap:8px;align-items:center;flex-wrap:nowrap;justify-content:center;max-width:92%;
padding:7px 10px 7px 16px;border:1px solid color-mix(in srgb,var(--ink) 10%,transparent);
border-radius:999px;color:var(--muted);font-size:12px;background:var(--glass);
backdrop-filter:blur(20px) saturate(1.6);white-space:nowrap;overflow-x:auto;box-shadow:var(--shadow);
animation:legendIn .5s cubic-bezier(.22,1.25,.36,1) both}
@keyframes legendIn{from{opacity:0;transform:translate(-50%,14px) scale(.97)}}
.dock-bottom .legend{bottom:var(--dockoff)}
.legendx{flex:none;width:22px;height:22px;border:0;border-radius:50%;display:grid;place-items:center;
background:color-mix(in srgb,var(--ink) 9%,transparent);color:var(--muted);font-size:11px;line-height:1;
transition:background .25s,color .25s,transform .35s cubic-bezier(.22,1.4,.36,1)}
.legendx:hover{background:var(--err);color:#fff;filter:brightness(.94);transform:scale(1.12) rotate(90deg)}
.legendmini{position:absolute;left:50%;transform:translateX(-50%);bottom:12px;z-index:10;
padding:6px 16px;border-radius:999px;border:1px solid color-mix(in srgb,var(--ink) 10%,transparent);
background:var(--glass);backdrop-filter:blur(20px) saturate(1.6);color:var(--muted);
font-size:12px;font-weight:650;box-shadow:var(--shadow);
animation:legendIn .45s cubic-bezier(.22,1.25,.36,1) both;transition:filter .25s,color .25s}
.dock-bottom .legendmini{bottom:var(--dockoff)}
.legendmini:hover{filter:brightness(.94);color:var(--ink)}
.formarea{flex:1;min-height:0;overflow:auto;display:flex;gap:16px;align-items:flex-start;
padding:76px calc(var(--dockoff) + 6px) 18px 18px;transition:padding .45s cubic-bezier(.22,1,.36,1)}
.dock-left .formarea{padding-left:calc(var(--dockoff) + 6px);padding-right:18px}
.dock-top .formarea{padding-top:calc(var(--dockoff) + 44px)}
.dock-bottom .formarea{padding-bottom:calc(var(--dockoff) + 6px)}
.formcol{flex:1;min-width:0;max-width:760px}
.formside{width:300px;flex:none;position:sticky;top:0}
.pickerbg{position:absolute;inset:0;z-index:40}
.picker{position:absolute;z-index:41;width:min(680px,calc(100% - var(--dockoff) - 24px));max-height:calc(100% - 32px);
overflow:auto;background:color-mix(in srgb,var(--surface) 86%,transparent);
backdrop-filter:blur(26px) saturate(1.7);border-radius:20px;
animation:pickerIn .48s cubic-bezier(.22,1.3,.36,1) both}
@keyframes pickerIn{from{opacity:0;transform:scale(.9) translateY(10px)}}
.pickercats{display:flex;gap:6px;flex-wrap:wrap;margin-bottom:12px}
.pickercats button{border:1px solid var(--line);background:var(--surface);color:var(--muted);
border-radius:999px;padding:5px 14px;font-weight:650;font-size:13px;
transition:background .3s,color .3s,border-color .3s,filter .25s,transform .35s cubic-bezier(.22,1.4,.36,1)}
.pickercats button:hover{filter:brightness(.94)}
.pickercats button.on{background:var(--ink);color:var(--bg);border-color:var(--ink)}
.pickergrid{display:grid;grid-template-columns:repeat(auto-fill,minmax(180px,1fr));gap:8px}
.pickernode{display:flex;align-items:center;gap:8px;text-align:left;border:1px solid var(--line);
background:var(--surface);color:var(--ink);border-radius:12px;padding:10px 12px;font-weight:600;
transition:border-color .25s,filter .25s,transform .35s cubic-bezier(.22,1.4,.36,1),box-shadow .25s}
.pickernode:hover{border-color:var(--accent);filter:brightness(.96);transform:translateY(-1px) scale(1.015);
box-shadow:0 8px 20px rgba(10,10,25,.12)}
.customdef{padding:0;overflow:hidden}
.customadd{flex:1;display:flex;align-items:center;gap:8px;text-align:left;border:0;
 background:none;color:inherit;padding:10px 4px 10px 12px;cursor:pointer;min-width:0}
.customname{font-weight:650;white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
.customicon{border:0;background:none;color:var(--muted);cursor:pointer;
 padding:10px 8px;font-size:14px}
.customicon:hover{color:var(--ink)}
.customform{margin-top:14px;border-top:1px solid var(--line);padding-top:12px;
 max-height:46vh;overflow:auto}
.customform .field{margin-bottom:10px}
.customform label{display:block;font-size:12.5px;font-weight:650;margin-bottom:5px}
.pickerclose{position:absolute;top:10px;right:14px;border:0;background:none;font-size:20px;color:var(--muted);
transition:transform .35s cubic-bezier(.22,1.4,.36,1),color .25s}
.pickerclose:hover{color:var(--ink);transform:rotate(90deg) scale(1.1)}
.dot{width:9px;height:9px;border-radius:50%;flex:none;display:inline-block}
/* ===== saved-recipe library panel: liquid glass, springs out of the
   dock (transform-origin set inline toward the dock edge) ===== */
.dockdot{position:absolute;top:2px;right:2px;width:6px;height:6px;border-radius:50%;
background:var(--accent);box-shadow:0 0 0 2px color-mix(in srgb,var(--surface) 70%,transparent);z-index:2}
.dockbtn.save.busy svg{animation:savePulse .7s var(--ease) infinite alternate}
@keyframes savePulse{from{opacity:.45;transform:scale(.9)}to{opacity:1;transform:scale(1.08)}}
.recipesbg{position:absolute;inset:0;z-index:28}
.recipes{position:absolute;z-index:29;display:flex;flex-direction:column;overflow:hidden;
border-radius:18px;color:var(--ink);
background:linear-gradient(150deg,color-mix(in srgb,var(--surface) 62%,transparent),
 color-mix(in srgb,var(--surface) 34%,transparent) 55%,color-mix(in srgb,var(--surface) 48%,transparent));
backdrop-filter:blur(26px) saturate(1.8);-webkit-backdrop-filter:blur(26px) saturate(1.8);
border:1px solid color-mix(in srgb,var(--ink) 13%,transparent);
box-shadow:inset 0 1px 0 color-mix(in srgb,#fff 55%,transparent),
 inset 0 -1px 0 color-mix(in srgb,var(--ink) 8%,transparent),0 18px 44px rgba(10,10,25,.20);
animation:recipesIn .52s cubic-bezier(.22,1.3,.36,1) both}
.recipes::before{content:"";position:absolute;inset:0;border-radius:inherit;pointer-events:none;
background:linear-gradient(180deg,color-mix(in srgb,#fff 24%,transparent),transparent 40%)}
@keyframes recipesIn{from{opacity:0;transform:scale(.82)}}
.recipes-head{position:relative;display:flex;align-items:center;gap:8px;padding:12px 12px 10px;
border-bottom:1px solid color-mix(in srgb,var(--ink) 9%,transparent)}
.recipes-head b{font-size:14px;white-space:nowrap}
.recipes-cur{flex:1;min-width:0;white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
.recipes-x{margin-left:auto;flex:none;width:24px;height:24px;border:0;border-radius:50%;display:grid;
place-items:center;background:color-mix(in srgb,var(--ink) 9%,transparent);color:var(--muted);
font-size:15px;line-height:1;transition:background .25s,color .25s,transform .35s cubic-bezier(.22,1.4,.36,1)}
.recipes-x:hover{background:var(--err);color:#fff;filter:brightness(.94);transform:scale(1.12) rotate(90deg)}
.recipes-x:active{transform:scale(.92);box-shadow:inset 0 2px 6px rgba(0,0,0,.30)}
.recipes-list{position:relative;flex:1;min-height:0;overflow-y:auto;padding:8px;
display:flex;flex-direction:column;gap:4px;scrollbar-width:thin}
.recipes-note{color:var(--muted);font-size:13px;text-align:center;padding:18px 10px;margin:0}
.recipes-empty{display:flex;flex-direction:column;align-items:center;gap:8px;text-align:center;
padding:26px 16px;color:var(--muted);animation:paneIn .45s cubic-bezier(.22,1.15,.36,1) both}
.recipes-empty svg{width:34px;height:34px;opacity:.55}
.recipes-empty b{color:var(--ink)}
.recipes-empty p{margin:0}
.recipe-row{position:relative;display:flex;align-items:center;gap:6px;border-radius:12px;padding:3px;
animation:recipeRowIn .45s cubic-bezier(.22,1.25,.36,1) both;transition:background .25s,filter .25s,opacity .25s}
@keyframes recipeRowIn{from{opacity:0;transform:translateY(9px) scale(.97)}}
.recipe-row:hover{background:color-mix(in srgb,var(--ink) 7%,transparent);filter:brightness(.985)}
.recipe-row.cur{background:color-mix(in srgb,var(--accent) 12%,transparent)}
.recipe-row.busy{opacity:.55;pointer-events:none}
.recipe-main{flex:1;min-width:0;display:flex;flex-direction:column;align-items:flex-start;gap:1px;
border:0;background:transparent;color:var(--ink);text-align:left;padding:6px 8px;border-radius:9px;
transition:filter .25s,transform .35s cubic-bezier(.22,1.4,.36,1)}
.recipe-main:hover{filter:brightness(.94)}
.recipe-main:active{transform:scale(.97);box-shadow:inset 0 2px 6px rgba(0,0,0,.24)}
.recipe-name{display:flex;align-items:center;gap:6px;max-width:100%;font-weight:650;font-size:13.5px;
white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
.recipe-dot{flex:none;width:7px;height:7px;border-radius:50%;background:var(--accent)}
.recipe-meta{color:var(--muted);font-size:11px;white-space:nowrap}
.recipe-more{flex:none;width:28px;height:32px;border:0;border-radius:9px;display:grid;place-items:center;
background:transparent;color:var(--muted);
transition:background .25s,color .25s,filter .25s,transform .35s cubic-bezier(.22,1.4,.36,1)}
.recipe-more svg{width:17px;height:17px}
.recipe-more:hover,.recipe-more.on{background:color-mix(in srgb,var(--ink) 11%,transparent);
color:var(--ink);filter:brightness(.94)}
.recipe-more:active{transform:scale(.9);box-shadow:inset 0 2px 6px rgba(0,0,0,.28)}
.recipe-rename{flex:1;min-width:0;padding:6px 9px;border-radius:9px;font-size:13px}
.recipe-del{flex:1;min-width:0;font-size:12.5px;font-weight:600;color:var(--err);
white-space:nowrap;overflow:hidden;text-overflow:ellipsis;padding-left:6px}
.recipes-menubg{position:absolute;inset:0;z-index:5}
.recipes-menu{position:absolute;right:10px;z-index:6;width:138px;padding:5px;border-radius:14px;
display:flex;flex-direction:column;
background:linear-gradient(150deg,color-mix(in srgb,var(--surface) 78%,transparent),
 color-mix(in srgb,var(--surface) 55%,transparent));
backdrop-filter:blur(24px) saturate(1.8);-webkit-backdrop-filter:blur(24px) saturate(1.8);
border:1px solid color-mix(in srgb,var(--ink) 13%,transparent);
box-shadow:inset 0 1px 0 color-mix(in srgb,#fff 55%,transparent),0 14px 34px rgba(10,10,25,.22);
transform-origin:top right;animation:menuIn .38s cubic-bezier(.22,1.35,.36,1) both}
@keyframes menuIn{from{opacity:0;transform:scale(.8) translateY(-5px)}}
.recipes-menu button{border:0;background:transparent;color:var(--ink);text-align:left;
padding:8px 11px;border-radius:9px;font-size:13px;font-weight:600;
transition:background .22s,filter .22s,transform .3s cubic-bezier(.22,1.4,.36,1)}
.recipes-menu button:hover{background:color-mix(in srgb,var(--ink) 9%,transparent);filter:brightness(.95)}
.recipes-menu button:active{transform:scale(.96);box-shadow:inset 0 2px 6px rgba(0,0,0,.26)}
.recipes-menu button.danger{color:var(--err)}
.savemodal{max-width:400px}
.importstage{display:flex;align-items:center;gap:8px;color:var(--muted);margin:10px 0 0}
.importspin{flex:none;width:14px;height:14px;border-radius:50%;
 border:2px solid var(--line);border-top-color:var(--accent);
 animation:importspin .8s linear infinite}
@keyframes importspin{to{transform:rotate(360deg)}}
@media (prefers-reduced-motion:reduce){.importspin{animation:none}}
/* capability panel: identical liquid-glass shell to .recipes, but
   pinned under the recipes panel + its backdrop (z 29/28) so opening
   recipes stacks above it without closing it; closing recipes
   reveals it still open. Still above canvas/palette/title (≤12),
   below the dock (30). */
.cappanel{z-index:27}
.captabs{position:relative;display:flex;gap:4px;padding:8px 10px 0;flex:none}
.captabs button{flex:1;border:0;background:transparent;color:var(--muted);font-size:12px;
font-weight:650;padding:6px 2px;border-radius:9px;white-space:nowrap;
transition:background .25s,color .25s,filter .25s,transform .35s cubic-bezier(.22,1.4,.36,1)}
.captabs button:hover{filter:brightness(.94);color:var(--ink)}
.captabs button.on{background:color-mix(in srgb,var(--ink) 10%,transparent);color:var(--ink)}
.captabs button:active{transform:scale(.96)}
.cappane{position:relative;flex:1;min-height:0;overflow-y:auto;padding:4px 12px 12px;scrollbar-width:thin}
.cappanel .miss{background:color-mix(in srgb,var(--surface) 45%,transparent);
border-color:color-mix(in srgb,var(--ink) 10%,transparent)}
/* ===== small screens: dock touch targets grow back a little (still
   far below the original), panels shrink to the viewport ===== */
@media(max-width:900px){
 .grapharea{overflow:auto;display:flex;flex-direction:column}
 .grapharea .vue-flow{position:relative;flex:none;height:55dvh;min-height:min(380px,60dvh);width:100%}
 .legend{position:static;transform:none;margin:0 var(--dockoff) 12px 12px;border-radius:14px;animation:none;max-width:none}
 .dock-left .legend{margin-left:var(--dockoff);margin-right:12px}
 .legendmini{position:static;transform:none;margin:0 auto 12px;animation:none}
 .palette{width:min(230px,calc(100% - var(--dockoff) - 24px))}
 .titlepill{max-width:calc(100% - var(--dockoff) - 12px)}
 .titlepill .num{display:none}
 .picker{left:12px!important;right:12px!important;width:auto;max-height:calc(100% - 24px)}
 .formarea{flex-direction:column;padding-right:calc(var(--dockoff) + 4px)}
 .dock-left .formarea{padding-left:calc(var(--dockoff) + 4px);padding-right:14px}
 .formside{width:auto;position:static}
 .formcol{max-width:none;width:100%}
}
@media(max-width:820px){
 .canvaswrap{--db:calc(30px*var(--dockscale,1.3));--da:calc(38px*var(--dockscale,1.3));--dt:calc(34px*var(--dockscale,1.3));--dpad:calc(6px*var(--dockscale,1.3));--dgap:calc(4px*var(--dockscale,1.3));--dr:calc(20px*var(--dockscale,1.3));--dgrip:calc(19px*var(--dockscale,1.3));--dockoff:calc(74px*var(--dockscale,1.3))}
 .dockbtn svg{width:calc(16px*var(--dockscale,1.3));height:calc(16px*var(--dockscale,1.3))}.dockbtn.add svg{width:calc(19px*var(--dockscale,1.3));height:calc(19px*var(--dockscale,1.3))}
 .dockbtn.tpl svg{width:calc(18px*var(--dockscale,1.3));height:calc(18px*var(--dockscale,1.3))}
 .titlepill{gap:7px;padding:6px 12px;font-size:13px}
 .palette{top:56px}
 .dock-top .palette{top:calc(var(--dockoff) + 44px)}
 .crumb{max-width:calc(100% - var(--dockoff) - 16px);overflow-x:auto;scrollbar-width:none}
 .pickergrid{grid-template-columns:repeat(auto-fill,minmax(138px,1fr))}
 .pickercats{flex-wrap:nowrap;overflow-x:auto;scrollbar-width:none;padding-bottom:2px}
 .pickercats button{flex:none}
 .formarea{padding-top:64px}
 .recipe-more{width:34px;height:38px}
 .recipes-menu button{padding:10px 11px}
}
@media(max-width:480px){
 .titlepill .chip{display:none}
 .palette{top:52px}
 .legend{font-size:11px;gap:5px;padding:6px 8px}
 .formarea{padding-left:12px;padding-right:calc(var(--dockoff) + 2px)}
 .dock-left .formarea{padding-left:calc(var(--dockoff) + 2px);padding-right:12px}
 .recipes-head{padding:10px}
}
</style>
