<!-- Workflow canvas (Vue Flow) assembly: graph/form area, title
     pill, subgraph crumb, import modal — plus the dock and
     panels as components (CanvasDock, NodeLibraryPanel +
     CustomNodePanel, RecipesPanel, CapabilityPanel) sharing
     the per-mount canvas store + panel manager. -->
<script setup>
import {computed,ref,watch,onMounted,onBeforeUnmount,nextTick,provide} from 'vue'
import {VueFlow,Background,Controls,MiniMap} from '@xyflow/vue'
import '@xyflow/vue/dist/style.css'
import NodeCard from './NodeCard.vue'
import NodeParams from './NodeParams.vue'
import RecipesPanel from './RecipesPanel.vue'
import NodeLibraryPanel from './NodeLibraryPanel.vue'
import CapabilityPanel from './CapabilityPanel.vue'
import CanvasDock from './CanvasDock.vue'
import {useCustomNodes} from './useCustomNodes.js'
import {useRecipes} from './useRecipes.js'
import {defaultNode,normalizeNodeParams,syncBranchGates,portsFor,edgeBranch,validateNodeParams} from '../nodeSchema.js'
import {NODE_TYPES,PORT_COLOR,PORT_LABEL,parseRecipeLocal,previewToCanvas} from '../lib.js'
import {api} from '../api.js'
import {STORAGE_KEYS,storageGet,storageSet} from '../storage.js'
import {t} from '../i18n.js'
import {CanvasStoreKey,createCanvasStore,clone} from '../canvasStore.js'
import {durationMs} from '../panelManager.js'
import {stripSecrets,deriveParams,collectCustomDefs,buildRecipe as buildRecipeOf} from '../recipeCodec.js'
const props=defineProps({nodes:Array,edges:Array,selected:String,missing:Array,models:Array,demo:Boolean,sideOpen:{type:Boolean,default:false},approvalOpen:{type:Boolean,default:false},workflowParams:{type:Array,default:()=>[]},canvasEpoch:{type:Number,default:0},subgraphStack:{type:Array,default:()=>[]}})
const emit=defineEmits(['update:nodes','update:edges','select','run','toast','install','make','templates','example','update:sideOpen','update:workflowParams','update:subgraphStack'])
/* Cross-component state (dock/panels/recipes/custom) lives in the
   per-mount store; dock + panel components inject it instead of
   receiving props through Canvas. See canvasStore.js. */
const store=createCanvasStore()
provide(CanvasStoreKey,store)
const panels=store.panels
const mode=computed({get:()=>store.mode,set:v=>store.mode=v})
const search=ref('')
/* ===== Dock secondary panels: exactly one open at a time.
   Opening one first shrinks the previous back into its dock icon,
   then springs the new one out of its icon. Coordination
   (mutual exclusion, closing timers, anchors, durations) lives
   in panelManager.js; Canvas registers picker/cap and the
   picker level-3 sub-panel (recipes registers itself in
   useRecipes). measureDock is declared below; the adapters
   only run on clicks, after setup. ===== */
panels.register('picker',{onOpen:()=>{nextTick(measureDock);store.custom?.load()},
 onClose:()=>{store.pickerCat=null}})
panels.register('cap',{isOpen:()=>props.sideOpen,
 setOpen:v=>emit('update:sideOpen',v),
 onOpen:()=>nextTick(measureDock)})
/* Level 3 is a sub-panel of the picker (own group: it never
   excludes the dock panels); open state = a category is picked. */
panels.register('picker-l3',{group:'picker-sub',
 isOpen:()=>!!store.pickerCat,setOpen:v=>{if(!v)store.pickerCat=null},
 closeMs:180,closeToken:'--dur-180'})
panels.setAnchor('picker-l3',{y:60})
/* Domain APIs on the store; helpers they need from Canvas are
   function declarations below (hoisted) or late-bound closures. */
store.recipes=useRecipes({store,props,emit,buildRecipe,applyPreview,
 stackLength:()=>stack.value.length,measureDock})
store.custom=useCustomNodes({store,props,emit,buildRecipe})
/* iOS-style jiggle delete mode: long-press a node ~500ms. */
const jiggle=ref(false)
let pressTimer=null,pressStart=null
function nodePointerDown(e){
 const el=e.target.closest?.('.vue-flow__node');if(!el||jiggle.value)return
 if(e.target.closest('.node-del'))return
 pressStart={x:e.clientX,y:e.clientY,id:el.dataset.id}
 clearTimeout(pressTimer)
 pressTimer=setTimeout(()=>{jiggle.value=true;syncNodes()},durationMs('longPress'))}
function nodePointerMove(e){
 if(pressStart&&Math.hypot(e.clientX-pressStart.x,e.clientY-pressStart.y)>6){
  clearTimeout(pressTimer);pressStart=null}}
function nodePointerUp(){clearTimeout(pressTimer);pressStart=null}
function exitJiggle(){if(jiggle.value){jiggle.value=false;syncNodes()}}
function deleteNodeById(id){
 const edges=props.edges.filter(e=>e.from!==id&&e.to!==id)
 syncBranchGates(props.nodes,edges)
 emit('update:nodes',props.nodes.filter(n=>n.id!==id))
 emit('update:edges',edges)
 if(props.selected===id)emit('select','')}
const onNodeDelete=e=>deleteNodeById(e.detail)
const onEscapeKey=e=>{
 if(e.key==='Escape'){exitJiggle()
  if(store.pickerCat)panels.close('picker-l3')
  else if(panels.isOpen('picker'))panels.close('picker')}}
addEventListener('lever-node-delete',onNodeDelete)
addEventListener('keydown',onEscapeKey)
onBeforeUnmount(()=>{removeEventListener('lever-node-delete',onNodeDelete)
 removeEventListener('keydown',onEscapeKey);panels.dispose()})
const legendOpen=ref(storageGet(STORAGE_KEYS.legend)!=='0')
function setLegend(v){legendOpen.value=v;storageSet(STORAGE_KEYS.legend,v?'1':'0')}
/* Floating liquid-glass dock (CanvasDock): drag by the grip,
   snaps to the nearest canvas edge on release; expands downward
   from the grip in the upper half and upward in the lower half
   (left/right when docked top/bottom). Dock state + wrap size
   live in the store; panels anchor to store.dockRect. */
const wrapRef=ref(null)
const dock=store.dock
let wrapRO=null
onMounted(()=>{store.wrapEl=wrapRef.value
 const measure=()=>{if(wrapRef.value)
  store.wrapSize={w:wrapRef.value.clientWidth,h:wrapRef.value.clientHeight}}
 measure();wrapRO=new ResizeObserver(measure)
 if(wrapRef.value)wrapRO.observe(wrapRef.value)})
onBeforeUnmount(()=>wrapRO?.disconnect())
const flowNodes=ref([]),flowEdges=ref([])
function syncNodes(){props.nodes.forEach(normalizeNodeParams)
 flowNodes.value=props.nodes.map(n=>({id:n.id,type:'card',
  position:{x:n.x,y:n.y},data:{...n,__jiggle:jiggle.value},
  selected:n.id===props.selected}))}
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
   label:r?.branch?t(r.branch):undefined,
   style:(()=>{if(r&&!r.ok)return{stroke:'var(--danger-strong)',strokeWidth:2.2,strokeDasharray:'6 4'}
    /* flowing edge: dashed + Vue Flow animated dash march */
    return flowing?{stroke:PORT_COLOR[kind],strokeWidth:3,strokeDasharray:'7 5'}
     :{stroke:PORT_COLOR[kind],strokeWidth:2.2}})(),
   markerEnd:{type:'arrowclosed',color:PORT_COLOR[kind]}}})}
syncNodes();syncEdges()
watch(()=>props.nodes,syncNodes);watch(()=>props.edges,syncEdges)
watch(()=>props.selected,id=>flowNodes.value.forEach(f=>f.selected=f.id===id))
function onDragStop(e){const n=props.nodes.find(x=>x.id===e.node.id)
 if(n){n.x=e.node.position.x;n.y=e.node.position.y}}
const stats=computed(()=>t('{0} 个节点 · {1} 种类型 · {2} 条连接',props.nodes.length,new Set(props.nodes.map(n=>n.type)).size,props.edges.length))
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
 const s=props.nodes.find(n=>n.id===c.source),dst=props.nodes.find(n=>n.id===c.target)
 if(!s||!dst)return
 if(c.source===c.target)return emit('toast',t('不能连自己'))
 const branch=edgeBranch(s,c.sourceHandle)
 const {out,inn,ok}=portKinds(c)
 if(props.edges.some(e=>e.from===c.source&&e.to===c.target&&(e.branch||'')===branch
   &&(e.kind||'')===(out||'')&&(e.sourceHandle||'')===(c.sourceHandle||'')
   &&(e.targetHandle||'')===(c.targetHandle||'')))
  return emit('toast',t('这条连线已存在'))
 if(!ok)return emit('toast',t('类型不匹配：{0} 输出「{1}」→ {2} 输入「{3}」，已拒绝（须同类型端口相连）',s.name,t(PORT_LABEL[out]),dst.name,t(PORT_LABEL[inn])))
 if(createsCycle(c.source,c.target))return emit('toast',t('会成环，已拒绝'))
 const edges=[...props.edges,{from:c.source,to:c.target,kind:out,sourceHandle:c.sourceHandle,targetHandle:c.targetHandle,
  ...(branch?{branch,source_port:branch,sourceHandle:c.sourceHandle}:{}),
  /* custom output port: keep which port this edge leaves from */
  ...(s.type==='custom'&&c.sourceHandle?{source_port:c.sourceHandle,sourceHandle:c.sourceHandle}:{}),
  ...(c.targetHandle?{targetHandle:c.targetHandle}:{})}]
 syncBranchGates(props.nodes,edges);emit('update:edges',edges)}
store.actions.addNode=addNode
function addNode(type){const id='n'+Date.now().toString(36);const d=defaultNode(type)
 panels.close('picker',()=>{store.tab='params';panels.open('cap')})
 emit('update:nodes',[...props.nodes,{id,type,name:t(NODE_TYPES[type].label),x:120+Math.random()*260,
  y:120+Math.random()*220,status:'queued',objective:d.objective,preset:d.preset,
  config:d.config,exposed:true,meta:''}])
 emit('select',id)}
watch(sel,n=>{if(n&&!n.config)n.config={}})
/* Subgraph stack lives in App state (prop), not in this component:
   leaving the canvas unmounts Canvas, and a component-local stack
   took the parent graph with it (P1-3). App folds it back into the
   container on view leave and never syncs a subgraph as top level. */
const stack=computed(()=>props.subgraphStack||[])
const isPackage=n=>n?.type==='custom'&&n.config?.custom_definition?.execution?.kind==='subgraph'
function enterSubgraph(n){
 if(!n)return
 if(isPackage(n)){
  const def=n.config.custom_definition,wf=def.execution.workflow||{}
  emit('update:subgraphStack',[...stack.value,
   {nodes:props.nodes,edges:props.edges,id:n.id,name:n.name,kind:'package',
    params:clone(def.params||[]),paramValues:clone(n.config.params||{})}])
  emit('update:nodes',clone(wf.nodes||[]).map(x=>({config:{},exposed:true,...x,status:x.status||'queued'})))
  emit('update:edges',clone(wf.edges||[]))
  emit('toast',t('已进入 package「{0}」内部，改完点圆形按钮返回主工作流',n.name))
  return}
 if(!['loop','condition_loop'].includes(n.type))return
 emit('update:subgraphStack',[...stack.value,
  {nodes:props.nodes,edges:props.edges,id:n.id,name:n.name,kind:'loop'}])
 const sg=n.config?.subgraph||{nodes:[],edges:[]}
 emit('update:nodes',clone(sg.nodes||[]));emit('update:edges',clone(sg.edges||[]))
 emit('toast',t('已进入子图「{0}」，编辑完点返回上层保存',n.name))}
async function exitSubgraph(){const top=stack.value[stack.value.length-1];if(!top)return
 if(top.kind==='package'){
  /* Inner edits go back into the definition snapshot; the owner
     re-saves the definition so the hash pin stays valid. */
  const parentNode=top.nodes.find(n=>n.id===top.id)
  const def=clone(parentNode?.config?.custom_definition)
  if(!def)return
  def.execution.workflow={...(def.execution.workflow||{}),
   nodes:clone(props.nodes),edges:clone(props.edges),
   custom_nodes:collectCustomDefs(props.nodes)}
  let savedDef=def
  if(!props.demo){
   const r=await api('/api/custom-nodes/'+encodeURIComponent(def.id),
    {method:'PUT',body:JSON.stringify({...def,created_by:'user'})})
   if(!r.ok){emit('toast',t('package 保存失败：{0}，仍停留在内部',r.error?.message||r.status));return}
   savedDef=r.data.custom_node||r.data.definition||def
   if(!savedDef.hash){await store.custom.load()
    savedDef=store.custom.defs.find(d=>d.id===def.id)||def}}
  emit('update:subgraphStack',stack.value.slice(0,-1))
  const parent=top.nodes.map(n=>n.id===top.id?{...n,config:{...(n.config||{}),
    custom_definition:savedDef,custom_hash:savedDef.hash||n.config.custom_hash,
    params:clone(top.paramValues||{})}}:n)
  emit('update:nodes',parent);emit('update:edges',top.edges);emit('select',top.id)
  emit('toast',t('已返回主工作流，package 内部已保存'))
  return}
 emit('update:subgraphStack',stack.value.slice(0,-1))
 const parent=top.nodes.map(n=>n.id===top.id?{...n,config:{...(n.config||{}),
   subgraph:{nodes:clone(props.nodes),edges:clone(props.edges)}}}:n)
 emit('update:nodes',parent);emit('update:edges',top.edges);emit('select',top.id)
 emit('toast',t('子图已保存回容器节点'))}
function exportSubgraph(n){const a=document.createElement('a')
 const sgNodes=n.config?.subgraph?.nodes||[]
 const sgParams=deriveParams(sgNodes)
 a.href=URL.createObjectURL(new Blob([JSON.stringify({name:n.name+t(' 子图'),version:1,
  ...(sgParams.length?{params:sgParams}:{}),
  nodes:stripSecrets(sgNodes),edges:n.config?.subgraph?.edges||[],...(collectCustomDefs(sgNodes).length?{custom_nodes:collectCustomDefs(sgNodes)}:{})},null,2)],{type:'application/json'}))
 a.download='subgraph-recipe.json';a.click();emit('toast',t('子图配方已导出，可拖入画布复用'))}
function delNode(){if(!sel.value)return
 const id=sel.value.id
 const edges=props.edges.filter(e=>e.from!==id&&e.to!==id)
 syncBranchGates(props.nodes,edges)
 emit('update:nodes',props.nodes.filter(n=>n.id!==id))
 emit('update:edges',edges)
 emit('select','')}
function buildRecipe(name){
 return buildRecipeOf(name,{nodes:props.nodes,edges:props.edges,
  models:props.models,missing:props.missing,
  workflowParams:props.workflowParams})}
function measureDock(){store.wrapEl=wrapRef.value;store.measureDock()}
watch(()=>store.wrapSize,()=>{if(panels.isOpen('recipes')||props.sideOpen)measureDock()})
watch(()=>dock.edge,()=>{if(panels.isOpen('recipes')||props.sideOpen)nextTick(measureDock)})
watch(()=>props.sideOpen,v=>{if(v)nextTick(measureDock)})
function fillParam({name,value}){
 const ph='{{param.'+name+'}}'
 const sub=v=>typeof v==='string'?v.split(ph).join(value)
  :Array.isArray(v)?v.map(sub)
  :v&&typeof v==='object'?Object.fromEntries(Object.entries(v).map(([k,x])=>[k,sub(x)])):v
 for(const n of props.nodes){
  for(const k of['name','objective','config','inputs'])if(n[k]!==undefined)n[k]=sub(n[k])
  if(n.missingParams){n.missingParams=n.missingParams.filter(m=>m.name!==name)
   if(!n.missingParams.length)delete n.missingParams}}
 const edges=props.edges.map(e=>sub(e))
 if(JSON.stringify(edges)!==JSON.stringify(props.edges))emit('update:edges',edges)
 const params=(props.workflowParams||[]).map(p=>p.name===name?{...p,default:value}:p)
 emit('update:workflowParams',params)
 emit('update:nodes',[...props.nodes])
 emit('toast',t('参数「{0}」已填入所有引用节点',name))}
function applyPreview(p){
 const r=previewToCanvas(p)
 if(r.err){emit('toast',t('载入失败：{0}',r.err));return null}
 const pv=r.preview
 /* exposed defaults ON for template/import loads; an explicit
    false recorded in the recipe is respected (spread wins). */
 const nodes=clone(pv.nodes||[]).map(n=>({config:{},exposed:true,meta:'',preset:'',objective:'',...n,status:'queued'}))
 emit('update:nodes',nodes);emit('update:edges',clone(pv.edges||[]))
 emit('update:workflowParams',clone(pv.params||[]))
 if(nodes[0])emit('select',nodes[0].id)
 const mp=pv.missingParams||[]
 if(mp.length)emit('toast',t('缺失参数 {0} 处：{1}（红框节点，点开在参数里填）',mp.length,
  [...new Set(mp.map(m=>t('{0} 缺「{1}」',m.nodeName,t(m.label))))].join('；')))
 return pv}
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
 importReset();importErr.value=t('已取消导入校验，可重新选择文件或粘贴 JSON')}
const importErrText=(r,fallback)=>{const e=r?.error
 return((e?.message||t(fallback))+(e?.code?t('（错误码 {0}）',e.code):'')
  +(r?.status?'（HTTP '+r.status+'）':''))}
const importCatch=(op,e,what,timeoutMs)=>{
 if(op.stale())return /* superseded or user-cancelled: stay silent */
 importErr.value=e?.name==='AbortError'||e?.message==='import-timeout'
  ?t('{0}超时（{1} 秒无响应），已中止，可重试；若反复超时请检查服务是否在运行',t(what),Math.round(timeoutMs/1000))
  :t('{0}失败：{1}',t(what),e?.message||e)}
/* Zip batch import (docs/agent-ui-api.md §3): pick .zip -> preview
   items -> check ok ones -> batch-save to recipe library. The File
   is kept so the save call re-uploads it with select=[paths]. */
const zipFile=ref(null),zipItems=ref(null),zipPkg=ref(null),zipSel=ref({}),zipResult=ref(null)
const zipOkCount=computed(()=>(zipItems.value||[]).filter(i=>i.status==='ok').length)
const zipSelCount=computed(()=>(zipItems.value||[]).filter(i=>i.status==='ok'&&zipSel.value[i.path]).length)
function resetZip(){zipFile.value=null;zipItems.value=null;zipPkg.value=null;zipSel.value={};zipResult.value=null}
async function zipCall(path,extra={},signal){const fd=new FormData();fd.append('file',zipFile.value)
 for(const[k,v]of Object.entries(extra))fd.append(k,v)
 return api(path,{method:'POST',body:fd,signal})}
async function previewZip(f){resetZip();zipFile.value=f;importErr.value='';importPreview.value=null
 if(props.demo){importReset();importErr.value=t('演示模式不支持 zip 导入，请在正式版使用');return}
 if(f.size>20*1024*1024){importReset();importErr.value=t('zip 包超过 20MB 上限，已拒绝');return}
 const op=importBegin(t('上传并校验 zip 包（{0} MB）…',(f.size/1048576).toFixed(1)),IMPORT_TIMEOUT.zipPreview)
 try{const r=await zipCall('/api/workflows/import-recipe-zip',{},op.signal)
  if(op.stale())return
  importStage.value=t('整理 zip 预览结果…')
  if(r.ok&&r.data?.items){zipItems.value=r.data.items;zipPkg.value=r.data.package
   const sel={};for(const i of r.data.items)if(i.status==='ok')sel[i.path]=true;zipSel.value=sel
   if(!zipOkCount.value)importErr.value=t('包内没有可导入的工作流（见下方逐项原因）')}
  else importErr.value=importErrText(r,'zip 预览失败')}
 catch(e){importCatch(op,e,'zip 预览',IMPORT_TIMEOUT.zipPreview)}
 finally{op.done()}}
async function confirmZipImport(){if(!zipFile.value||!zipSelCount.value||importBusy.value)return
 const select=zipItems.value.filter(i=>i.status==='ok'&&zipSel.value[i.path]).map(i=>i.path)
 importErr.value=''
 const op=importBegin(t('批量存入配方库（{0} 个）…',select.length),IMPORT_TIMEOUT.zipSave)
 try{const r=await zipCall('/api/recipes/import-zip',{select:JSON.stringify(select)},op.signal)
  if(op.stale())return
  if(r.ok&&r.data){zipResult.value=r.data
   for(const sv of (r.data.saved||[]).slice().reverse())
    if(sv.recipe)store.recipes.noteSaved(sv.recipe)
   const pendCustom=(r.data.custom_nodes||[]).filter(x=>x.status==='pending_review'||x.status==='existing_pending').length
   emit('toast',t('已批量存入 {0} 个配方到配方库（未执行）',(r.data.saved||[]).length)+
    (pendCustom?t('，带 {0} 个外部自定义节点待审核',pendCustom):'')+
    ((r.data.failed||[]).length?t('，{0} 个失败见弹窗',r.data.failed.length):'')+t('，可在配方库载入画布'))}
  else importErr.value=importErrText(r,'批量存入失败')}
 catch(e){importCatch(op,e,'批量存入',IMPORT_TIMEOUT.zipSave)}
 finally{op.done()}}
async function previewRecipe(txt){
 importErr.value='';importPreview.value=null
 if(!txt||!txt.trim()){importReset();importErr.value=t('请先选择配方文件，或粘贴配方 JSON');return}
 const op=importBegin(t(props.demo?'本地解析配方…':'服务端校验配方（版本/节点/连线）…'),IMPORT_TIMEOUT.recipe)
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
 if(f.size>1024*1024){importReset();importErr.value=t('配方文件超过 1MB 上限，已拒绝');return}
 const op=importBegin(t('读取配方文件…'),IMPORT_TIMEOUT.recipe)
 f.text().then(txt=>{if(op.stale())return;op.done()
   importText.value=txt;previewRecipe(txt)})
  .catch(e=>{if(!op.stale())importErr.value=t('读取配方文件失败：{0}',e?.message||e)})
  .finally(()=>op.done())}
function onImportFile(ev){const f=ev.target.files?.[0];ev.target.value=''
 if(!f)return
 if(/\.zip$/i.test(f.name)||f.type==='application/zip'){previewZip(f);return}
 readRecipeFile(f)}
async function confirmImport(){const p=importPreview.value;if(!p||importBusy.value)return
 const pv=applyPreview(p);if(!pv)return
 importOpen.value=false;importPreview.value=null;importText.value=''
 await store.custom.registerPreviewCustomNodes(p)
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
  edges:pv.edges||[],models:p.models||[],dependencies:p.dependencies||[],
  ...((p.custom_nodes||[]).length?{custom_nodes:p.custom_nodes}:{})})
 const op=importBegin(t('存入配方库…'),IMPORT_TIMEOUT.save)
 try{
  const res=await Promise.race([store.recipes.call('POST','/api/recipes',{name:p.name,recipe},op.signal),
   new Promise((_,rej)=>op.signal.addEventListener('abort',
    ()=>rej(new Error('import-timeout')),{once:true}))])
  if(op.stale())return
  if(res.ok){const saved=res.data?.recipe
   store.recipes.currentRecipe={id:saved?.id,name:saved?.name||p.name}
   store.recipes.noteSaved(saved)
   emit('toast',t('配方「{0}」已导入画布并存入配方库（未执行），请检查缺失能力后运行',p.name))}
  else{store.recipes.currentRecipe=null
   emit('toast',t('配方「{0}」已导入画布（未执行），但存入配方库失败：{1}',p.name,res.err))}
 }catch(e){if(!op.stale()){store.recipes.currentRecipe=null
   emit('toast',t('配方「{0}」已导入画布（未执行），但存入配方库{1}',p.name,
    e?.message==='import-timeout'?t('超时（{0} 秒）',IMPORT_TIMEOUT.save/1000):t('失败：{0}',e?.message||e)))}}
 finally{op.done()}}
function openImport(){importOpen.value=true
 if(!importBusy.value){importErr.value='';importPreview.value=null}}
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
function onCanvasKeydown(e){
 if(e.key!=='Delete'&&e.key!=='Backspace')return
 if(e.ctrlKey||e.metaKey||e.altKey)return
 if(isEditable(e.target)||isEditable(document.activeElement))return
 if(store.recipes.saveNameOpen||importOpen.value)return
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
 else emit('toast',t('没找到节点'))}
</script>
<template>
<div class="canvaswrap" ref="wrapRef" :class="'dock-'+dock.edge" :style="{'--dockscale':store.dockScale}">
 <div class="titlepill"><b>{{nodes.length?t('工作流'):''}}</b><span class="muted small num">{{stats}}</span>
  <span v-if="progress.active" class="runprog" :title="t('已完成 {0}/{1}',progress.done,progress.total)">
   <span class="runprog-track"><i :style="{width:progress.pct+'%'}"></i></span>
   <span class="num">{{t('已结束')}} {{progress.done+progress.failed}}/{{progress.total}} · {{progress.pct}}%<template v-if="progress.running"> · {{t('运行中')}} {{progress.running}}</template><template v-if="progress.failed"> · {{t('失败')}} {{progress.failed}}</template></span></span>
  <span class="chip" :class="missing.length?'err':'ok'">{{missing.length?t('缺失能力 {0}',missing.length):t('所需能力均已加载')}}</span><span v-if="paramMissing" class="chip err">{{t('缺失参数 {0}（红框节点）',paramMissing)}}</span><span v-if="mismatched" class="chip err">{{t('连线类型不匹配 {0}（红虚线）',mismatched)}}</span></div>
 <CanvasDock :missing-count="missing.length" :side-open="sideOpen"
  :stack-length="stack.length" @templates="emit('templates')"
  @example="emit('example')" @run="emit('run')"
  @toast="m=>emit('toast',m)" @import="openImport"/>
 <RecipesPanel/>
 <CapabilityPanel :open="sideOpen" :missing="missing" :models="models"
  :sel="sel" @install="m=>emit('install',m)" @make="m=>emit('make',m)"
  @toast="m=>emit('toast',m)" @delete="delNode" @fill-param="fillParam"
  @enter-subgraph="enterSubgraph" @export-subgraph="exportSubgraph"
  @change="syncNodes"/>
 <NodeLibraryPanel/>
 <div v-if="stack.length" class="crumb glass">
  <button class="crumb-back" :aria-label="t('返回主工作流')" :title="t('返回主工作流')"
   @click="exitSubgraph">
   <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round" stroke-linejoin="round"><path d="M14.5 5.5 8 12l6.5 6.5"/></svg>
  </button>
  <span class="muted small">{{t(stack[stack.length-1].kind==='package'?'Package 内部':'子图编辑中')}}：{{stack.map(x=>x.name).join(' / ')}}{{t('（对外只暴露接口，细节藏在里面）')}}</span>
  <template v-if="stack[stack.length-1].kind==='package'&&stack[stack.length-1].params?.length">
   <span v-for="f in stack[stack.length-1].params" :key="f.name" class="crumb-param">
    <label>{{t(f.label||f.name)}}</label>
    <select v-if="f.type==='select'" class="inp" v-model="stack[stack.length-1].paramValues[f.name]">
     <option v-for="o in (f.options||[])" :key="o" :value="o">{{o}}</option></select>
    <input v-else-if="f.type==='boolean'" type="checkbox"
     v-model="stack[stack.length-1].paramValues[f.name]">
    <input v-else class="inp" :type="f.type==='number'?'number':'text'"
     v-model="stack[stack.length-1].paramValues[f.name]">
   </span>
  </template>
 </div>
 <div v-if="mode==='graph'" class="grapharea" @dragover.prevent @drop="onDrop" @pointerdown="nodePointerDown" @pointermove="nodePointerMove" @pointerup="nodePointerUp">
  <div class="palette">
    <input class="inp search" v-model="search" :placeholder="t('定位节点名称、类型…')" @keyup.enter="doSearch">
  </div>
  <VueFlow v-model:nodes="flowNodes" v-model:edges="flowEdges" :node-types="{card:NodeCard}"
    :delete-key-code="null"
    :default-viewport="{x:16,y:110,zoom:.64}" :min-zoom=".15" :max-zoom="2"
    @init="onFlowInit" @connect="onConnect" :is-valid-connection="isValidConnection" @node-drag-stop="onDragStop" @node-click="e=>emit('select',e.node.id)"
    @node-double-click="e=>enterSubgraph(props.nodes.find(n=>n.id===e.node.id))" @edge-click="onEdgeClick" @pane-click="exitJiggle" @node-drag-start="nodePointerUp">
   <Background :gap="24" :size="1.3" pattern-color="var(--line)"/>
   <Controls position="bottom-right"/>
   <MiniMap position="bottom-left" pannable zoomable/>
  </VueFlow>
  <!-- legend yields while an approval card is docked at the
       bottom centre, instead of being sliced in half by it -->
  <div v-if="legendOpen&&!approvalOpen" class="legend">
   <span class="legend-row">{{t('连线颜色即数据类型：')}}
    <span v-for="(c,k) in PORT_COLOR" :key="k" class="legend-type" :style="{color:c}">{{t(PORT_LABEL[k])}}</span>
    <button class="legendx" :aria-label="t('关闭图例')" :title="t('关闭图例')" @click="setLegend(false)">✕</button></span>
   <span class="legend-hint muted">{{t('拖端口连线（条件真/假、分类每类一个出口） · 点连线删除 · Delete/Backspace 删除选中节点 · 拖入配方 JSON 只预览不执行 · 串行执行')}}</span></div>
  <button v-else-if="!approvalOpen" class="legendmini" :aria-label="t('显示图例')" @click="setLegend(true)">{{t('图例')}}</button>
 </div>
 <div v-else class="formarea">
  <div class="formcol">
   <p class="muted small">{{t('几十个节点收成一张清爽表单——只露标记「暴露」的关键参数，改动同步回节点。')}}</p>
   <div v-for="n in nodes.filter(n=>n.exposed)" :key="n.id" class="card u-mb-12">
    <div class="row"><span class="dot" :style="{background:NODE_TYPES[n.type]?.color||'var(--muted)'}"></span>
     <b>{{n.name}}</b><span class="muted small">{{t(NODE_TYPES[n.type]?.label||n.type)}}<span v-if="n.preset"> · {{n.preset}}</span></span></div>
    <div class="u-mt-10"><NodeParams :node="n" compact/></div>
   </div>
   <p v-if="!nodes.some(n=>n.exposed)" class="muted">{{t('没有暴露参数的节点，去节点图里勾选。')}}</p>
  </div>
  <aside class="card formside"><h3>{{t('运行状态')}}</h3>
   <p class="muted small">{{t('调整左侧参数后点「运行工作流」，节点状态实时回到节点图与任务中心。缺失能力未补齐时运行禁用。')}}</p>
   <p><span class="chip" :class="missing.length?'err':'ok'">{{missing.length?t('缺失 {0} 项',missing.length):t('可以运行')}}</span></p>
   <button class="btn primary" :disabled="missing.length>0"
    @click="stack.length?emit('toast',t('先返回上层保存子图再运行')):emit('run')">{{t('运行工作流')}}</button>
  </aside>
 </div>

 <div v-if="importOpen" class="modal-bg" @click.self="importOpen=false">
  <div class="modal">
   <h3 class="u-mt-0">{{t('导入配方')}}</h3>
   <p class="muted small">{{t('选择「导出配方」生成的 recipe.json、含多个工作流的 .zip 包，或粘贴配方 JSON。zip 会逐个预览，勾选后批量存入配方库（不载入画布、不执行）。导入前会校验版本/节点类型/连线，剥离密钥与 approved 等保留字段，先预览、确认后才载入画布（不自动执行）。')}}</p>
   <div class="field"><label>{{t('配方文件（.json ≤1MB / .zip ≤20MB）')}}</label>
    <input class="inp" type="file" accept=".json,.zip,application/json,application/zip" @change="onImportFile"></div>
   <div class="field"><label>{{t('或粘贴配方 JSON')}}</label>
    <textarea class="inp num" rows="7" v-model="importText" @input="importPreview=null;importErr=''" placeholder='{"name":"workflow","version":1,"nodes":[...],"edges":[...]}'></textarea></div>
   <div class="row"><button class="btn" :disabled="importBusy" @click="previewRecipe(importText)">{{t(importBusy?'校验中…':'解析预览')}}</button>
    <button v-if="importBusy" class="btn" @click="cancelImport">{{t('取消校验')}}</button>
    <button class="btn" @click="importOpen=false">{{t('关闭')}}</button></div>
   <p v-if="importBusy" class="small importstage" role="status"><span class="importspin"></span>{{importStage||t('处理中…')}}</p>
   <p v-if="importErr" class="small u-text-danger">{{importErr}}</p>
   <div v-if="zipItems" class="card u-mt-14">
    <b>{{t('zip 预览：')}}{{zipPkg?.filename||zipFile?.name}}</b>
    <span class="chip info">{{zipPkg?.ok_count??zipOkCount}} {{t('可导入')}}</span>
    <span class="chip" v-if="zipPkg?.invalid_count">{{zipPkg.invalid_count}} {{t('无效')}}</span>
    <span class="chip" v-if="zipPkg?.skipped_count">{{zipPkg.skipped_count}} {{t('跳过')}}</span>
    <div class="u-scroll-300 u-mt-10">
     <div v-for="it in zipItems" :key="it.path" class="row u-items-start u-gap-8 u-rowline-faint">
      <input class="u-mt-3" type="checkbox" :disabled="it.status!=='ok'||!!zipResult" v-model="zipSel[it.path]">
      <div class="u-flex-1 u-minw-0">
       <div><b>{{it.name||it.path}}</b>
        <span class="chip" :class="it.status==='ok'?'info':''">{{t(it.status==='ok'?'可导入':it.status==='invalid'?'无效':'跳过')}}</span>
        <span class="chip" v-if="it.status==='ok'">{{it.node_count}} {{t('节点')}}</span>
        <span class="chip" v-if="it.status==='ok'">{{it.edge_count}} {{t('连线')}}</span></div>
       <div class="muted small num u-break-all">{{it.path}}</div>
       <div v-if="it.reason" class="small" :class="it.status==='invalid'?'u-text-danger':'u-text-muted'">{{it.reason}}</div>
       <div v-if="it.preview?.stripped?.length" class="muted small">{{t('已剥离秘密/保留字段：')}}{{it.preview.stripped.join(', ')}}</div>
      </div>
     </div>
    </div>
    <div v-if="zipResult" class="small u-mt-10">
     <div>{{t('已存入配方库 {0} 个',zipResult.saved?.length||0)}}<span v-if="zipResult.saved?.length">：{{zipResult.saved.map(x=>x.recipe?.name||x.path).join('、')}}</span>{{t('（未执行，在配方库中载入画布）')}}</div>
     <div class="u-text-danger" v-for="fl in (zipResult.failed||[])" :key="fl.path">{{t('失败')}} {{fl.path}}：{{fl.reason||fl.code}}</div>
    </div>
    <div class="row u-mt-10">
     <button v-if="!zipResult" class="btn primary" :disabled="importBusy||!zipSelCount" @click="confirmZipImport">{{importBusy?t('处理中…'):t('批量存入配方库（{0} 个）',zipSelCount)}}</button>
     <button class="btn" @click="zipResult?importOpen=false:resetZip()">{{t(zipResult?'完成':'重新选择')}}</button></div>
   </div>
   <div v-if="importPreview" class="card u-mt-14">
    <b>{{t('预览：')}}{{importPreview.name}}</b>
    <span class="chip info">v{{importPreview.version}}</span>
    <span class="chip">{{importPreview.nodes.length}} {{t('节点')}}</span>
    <span class="chip">{{(importPreview.edges||[]).length}} {{t('连线')}}</span>
    <div class="muted small u-mt-8">{{importPreview.nodes.map(n=>t(NODE_TYPES[n.type]?.label||n.type)+'「'+n.name+'」').join(' · ')}}</div>
    <div v-if="importPreview.models?.length" class="muted small">{{t('引用模型：')}}{{importPreview.models.join(', ')}}</div>
    <div v-if="importPreview.dependencies?.length" class="muted small">{{t('依赖：')}}{{importPreview.dependencies.map(d=>d.name||d).join(', ')}}{{t('（缺失会在画布右侧提示）')}}</div>
    <div v-for="w in (importPreview.warnings||[])" :key="w" class="small u-text-warn">{{t('警告：')}}{{w}}</div>
    <div v-if="importPreview.stripped?.length" class="muted small">{{t('已剥离秘密/保留字段：')}}{{importPreview.stripped.join(', ')}}</div>
    <p v-if="nodes.length" class="small u-text-warn">{{t('确认导入将替换当前画布的 {0} 个节点（未保存的改动会丢失）。',nodes.length)}}</p>
    <div class="row u-mt-10">
     <button class="btn primary" :disabled="importBusy" @click="confirmImport">{{t(importBusy?'处理中…':'确认导入到画布')}}</button>
     <button class="btn" @click="importPreview=null">{{t('重新选择')}}</button></div>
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
.runprog{display:inline-flex;align-items:center;gap:var(--sp-8);font-size:var(--text-12);color:var(--muted)}
.runprog-track{width:150px;height:7px;border-radius:var(--radius-99);background:color-mix(in srgb,var(--line) 70%,transparent);overflow:hidden}
.runprog-track i{display:block;height:100%;border-radius:var(--radius-99);transition:width var(--dur-600) ease;
 background:linear-gradient(90deg,var(--progress-from),var(--status-done))}
.titlepill{position:absolute;top:12px;left:12px;z-index:var(--z-12);display:flex;align-items:center;gap:var(--sp-10);
padding:var(--sp-8) var(--sp-16);border-radius:var(--radius-999);background:var(--glass);backdrop-filter:var(--glass-filter-pill);
border:1px solid color-mix(in srgb,var(--ink) 10%,transparent);box-shadow:var(--shadow);
animation:pillIn var(--dur-500) var(--apple) both;transition:left var(--dur-450) var(--ease),top var(--dur-450) var(--ease)}
.dock-left .titlepill{left:var(--dockoff)}.dock-top .titlepill{top:var(--dockoff)}
@keyframes pillIn{from{opacity:0;transform:translateY(-10px) scale(.96)}}

/* Liquid-glass material: shared .glass in tokens.css;
   panel shell/keyframes: panelShell.css. */
.crumb{position:absolute;top:64px;left:50%;transform:translateX(-50%);z-index:var(--z-11);
display:flex;align-items:center;gap:var(--sp-12);padding:var(--sp-7) var(--sp-14) var(--sp-7) var(--sp-7);border-radius:var(--r-pill);
max-width:calc(100% - 24px);overflow-x:auto;scrollbar-width:none;
animation:pillIn var(--dur-450) var(--apple) both}
.crumb-back{flex:none;width:34px;height:34px;border-radius:var(--radius-round);border:1px solid var(--glass-liquid-border);
background:color-mix(in srgb,var(--surface) 62%,transparent);color:var(--ink);
display:grid;place-items:center;box-shadow:var(--shadow-crumb-back);
transition:transform var(--dur-350) var(--apple),filter var(--dur-250)}
.crumb-back svg{width:18px;height:18px}
.crumb-back:hover{transform:scale(1.1);filter:brightness(.95)}
.crumb-back:active{transform:scale(.92)}
.crumb-param{display:inline-flex;align-items:center;gap:var(--sp-6);font-size:var(--text-12);font-weight:650}
.crumb-param .inp{padding:var(--sp-4) var(--sp-8);border-radius:var(--r-pill);width:110px}
.dock-top .crumb{top:calc(var(--dockoff) + 44px)}
.grapharea{flex:1;min-height:0;position:relative;overflow:hidden}
.grapharea .vue-flow{position:absolute;inset:0}
.palette{position:absolute;top:64px;left:12px;z-index:var(--z-10);width:min(300px,calc(100% - var(--dockoff) - 24px));
transition:left var(--dur-450) var(--ease),top var(--dur-450) var(--ease)}
.dock-left .palette{left:var(--dockoff)}.dock-top .palette{top:calc(var(--dockoff) + 44px)}
.palette .search{border-radius:var(--radius-999);box-shadow:var(--shadow);
background:color-mix(in srgb,var(--surface) 78%,transparent);backdrop-filter:var(--glass-filter-search)}
:deep(.vue-flow__controls){transition:right var(--dur-450),bottom var(--dur-450),left var(--dur-450);overflow:hidden;border-radius:var(--radius-12)}
.dock-right :deep(.vue-flow__controls){right:var(--dockoff)}
.dock-bottom :deep(.vue-flow__controls){bottom:var(--dockoff)}
.dock-left :deep(.vue-flow__minimap){left:var(--dockoff)}
.dock-bottom :deep(.vue-flow__minimap){bottom:var(--dockoff)}
/* Legend sits in the strip between the minimap (bottom-left,
   ~200px wide) and the dock/controls, centred in that strip;
   labels on one row, the hint wraps on its own row below —
   never one nowrap pill sliding under the minimap or clipping
   its tail at the right edge. */
.legend{position:absolute;left:232px;right:calc(var(--dockoff) + 12px);
bottom:12px;z-index:var(--z-10);width:fit-content;max-width:calc(100% - 244px - var(--dockoff));
margin-inline:auto;display:flex;flex-direction:column;gap:var(--sp-2);align-items:center;
padding:var(--sp-7) var(--sp-14);border:1px solid color-mix(in srgb,var(--ink) 10%,transparent);
border-radius:var(--radius-18);color:var(--muted);font-size:var(--text-12);background:var(--glass);
backdrop-filter:var(--glass-filter-pill);box-shadow:var(--shadow);
animation:legendIn var(--dur-500) var(--apple) both}
.legend-row{display:flex;gap:var(--sp-10);align-items:center;flex-wrap:wrap;justify-content:center}
.legend-type{font-weight:650;white-space:nowrap}
.legend-hint{text-align:center;line-height:1.45}
@keyframes legendIn{from{opacity:0;transform:translateY(14px) scale(.97)}}
.dock-left .legend{left:calc(var(--dockoff) + 220px);right:12px;
 max-width:calc(100% - var(--dockoff) - 232px)}
.dock-bottom .legend{bottom:var(--dockoff)}
.dock-top .legend{right:12px;max-width:calc(100% - 244px)}
.legendx{flex:none;width:22px;height:22px;border:0;border-radius:var(--radius-round);display:grid;place-items:center;
background:color-mix(in srgb,var(--ink) 9%,transparent);color:var(--muted);font-size:var(--text-11);line-height:1;
transition:background var(--dur-250),color var(--dur-250),transform var(--dur-350) var(--spring-140)}
.legendx:hover{background:var(--err);color:var(--white);filter:brightness(.94);transform:scale(1.12) rotate(90deg)}
.legendmini{position:absolute;left:232px;right:calc(var(--dockoff) + 12px);
width:fit-content;margin-inline:auto;bottom:12px;z-index:var(--z-10);
padding:var(--sp-6) var(--sp-16);border-radius:var(--radius-999);border:1px solid color-mix(in srgb,var(--ink) 10%,transparent);
background:var(--glass);backdrop-filter:var(--glass-filter-pill);color:var(--muted);
font-size:var(--text-12);font-weight:650;box-shadow:var(--shadow);
animation:legendIn var(--dur-450) var(--apple) both;transition:filter var(--dur-250),color var(--dur-250)}
.dock-left .legendmini{left:calc(var(--dockoff) + 220px);right:12px}
.dock-bottom .legendmini{bottom:var(--dockoff)}
.legendmini:hover{filter:brightness(.94);color:var(--ink)}
.formarea{flex:1;min-height:0;overflow:auto;display:flex;gap:var(--sp-16);align-items:flex-start;
padding:var(--sp-76) calc(var(--dockoff) + var(--sp-6)) var(--sp-18) var(--sp-18);transition:padding var(--dur-450) var(--ease)}
.dock-left .formarea{padding-left:calc(var(--dockoff) + var(--sp-6));padding-right:var(--sp-18)}
.dock-top .formarea{padding-top:calc(var(--dockoff) + var(--sp-44))}
.dock-bottom .formarea{padding-bottom:calc(var(--dockoff) + var(--sp-6))}
.formcol{flex:1;min-width:0;max-width:760px}
.formside{width:300px;flex:none;position:sticky;top:0}
.dot{width:9px;height:9px;border-radius:var(--radius-round);flex:none;display:inline-block}
.importstage{display:flex;align-items:center;gap:var(--sp-8);color:var(--muted);margin:var(--sp-10) var(--sp-0) var(--sp-0)}
.importspin{flex:none;width:14px;height:14px;border-radius:var(--radius-round);
 border:2px solid var(--line);border-top-color:var(--accent);
 animation:importspin var(--dur-800) linear infinite}
@keyframes importspin{to{transform:rotate(360deg)}}
@media (prefers-reduced-motion:reduce){.importspin{animation:none}}
/* ===== small screens: dock touch targets grow back a little (still
   far below the original), panels shrink to the viewport ===== */
@media(max-width:900px){
 .grapharea{overflow:auto;display:flex;flex-direction:column}
 .grapharea .vue-flow{position:relative;flex:none;height:55dvh;min-height:min(380px,60dvh);width:100%}
 .legend{position:static;left:auto;right:auto;width:auto;margin:var(--sp-0) var(--dockoff) var(--sp-12) var(--sp-12);border-radius:var(--radius-14);animation:none;max-width:none}
 .dock-left .legend{margin-left:var(--dockoff);margin-right:var(--sp-12)}
 .legendmini{position:static;left:auto;right:auto;margin:var(--sp-0) auto var(--sp-12);animation:none}
 .palette{width:min(230px,calc(100% - var(--dockoff) - 24px))}
 .titlepill{max-width:calc(100% - var(--dockoff) - 12px)}
 .titlepill .num{display:none}
 .formarea{flex-direction:column;padding-right:calc(var(--dockoff) + var(--sp-4))}
 .dock-left .formarea{padding-left:calc(var(--dockoff) + var(--sp-4));padding-right:var(--sp-14)}
 .formside{width:auto;position:static}
 .formcol{max-width:none;width:100%}
}
@media(max-width:820px){
 .canvaswrap{--db:calc(30px*var(--dockscale,1.3));--da:calc(38px*var(--dockscale,1.3));--dt:calc(34px*var(--dockscale,1.3));--dpad:calc(6px*var(--dockscale,1.3));--dgap:calc(4px*var(--dockscale,1.3));--dr:calc(20px*var(--dockscale,1.3));--dgrip:calc(19px*var(--dockscale,1.3));--dockoff:calc(74px*var(--dockscale,1.3))}
 .titlepill{gap:var(--sp-7);padding:var(--sp-6) var(--sp-12);font-size:var(--text-13)}
 .palette{top:56px}
 .dock-top .palette{top:calc(var(--dockoff) + 44px)}
 .crumb{max-width:calc(100% - var(--dockoff) - 16px);overflow-x:auto;scrollbar-width:none}
 .formarea{padding-top:var(--sp-64)}
}
@media(max-width:480px){
 .titlepill .chip{display:none}
 .palette{top:52px}
 .legend{font-size:var(--text-11);gap:var(--sp-5);padding:var(--sp-6) var(--sp-8)}
 .formarea{padding-left:var(--sp-12);padding-right:calc(var(--dockoff) + var(--sp-2))}
 .dock-left .formarea{padding-left:calc(var(--dockoff) + var(--sp-2));padding-right:var(--sp-12)}
}
</style>
