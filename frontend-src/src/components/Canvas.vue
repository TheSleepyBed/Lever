<script setup>
import {computed,ref,watch,onMounted,onBeforeUnmount} from 'vue'
import {VueFlow,Background,Controls,MiniMap} from '@xyflow/vue'
import '@xyflow/vue/dist/style.css'
import NodeCard from './NodeCard.vue'
import {NODE_TYPES,NODE_CATEGORIES,PORT_COLOR,PORT_LABEL,api,parseRecipeLocal} from '../lib.js'
import {t} from '../i18n.js'
const props=defineProps({nodes:Array,edges:Array,selected:String,missing:Array,models:Array,demo:Boolean,sideOpen:{type:Boolean,default:true}})
const emit=defineEmits(['update:nodes','update:edges','select','run','toast','install','make','templates','example','update:sideOpen'])
const mode=ref(new URLSearchParams(location.search).get('mode')==='form'?'form':'graph')
const tab=ref(new URLSearchParams(location.search).get('tab')||'missing')
const search=ref('')
const pickerOpen=ref(false),pickerCat=ref(NODE_CATEGORIES[0].id)
/* Capability panel toggled from the dock icon; minimizing hides it entirely. */
function setSideCollapsed(v){emit('update:sideOpen',!v)}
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
const dockStyle=computed(()=>{
 if(dragging.value)return{left:dragging.value.x+'px',top:dragging.value.y+'px',
  transform:'translate(-50%,-26px)'}
 const lim=(dockVertical.value?wrapSize.value.h:wrapSize.value.w)-36
 const a=Math.max(36,Math.min(dock.value.along,lim)),s={[dock.value.edge]:'12px'}
 if(dockVertical.value){if(expandBack.value)s.bottom=(wrapSize.value.h-a-26)+'px';else s.top=(a-26)+'px'}
 else if(expandBack.value)s.right=(wrapSize.value.w-a-26)+'px';else s.left=(a-26)+'px'
 return s})
function persistDock(){localStorage.setItem('pa-dock',JSON.stringify(dock.value))}
function toggleDock(){dock.value.collapsed=!dock.value.collapsed;persistDock()}
function dockDragStart(e){
 if(e.button!==undefined&&e.button!==0)return
 e.preventDefault()
 const r=wrapRef.value.getBoundingClientRect()
 const move=ev=>{dragging.value={
  x:Math.max(32,Math.min(r.width-32,ev.clientX-r.left)),
  y:Math.max(32,Math.min(r.height-32,ev.clientY-r.top))}}
 move(e)
 const up=()=>{removeEventListener('pointermove',move);removeEventListener('pointerup',up)
  const p=dragging.value;dragging.value=null;if(!p)return
  const d={left:p.x,right:r.width-p.x,top:p.y,bottom:r.height-p.y}
  dock.value.edge=Object.entries(d).sort((x,y)=>x[1]-y[1])[0][0]
  dock.value.along=(dock.value.edge==='left'||dock.value.edge==='right')?p.y:p.x
  persistDock()}
 addEventListener('pointermove',move);addEventListener('pointerup',up)}
/* Node picker opens inward from the dock, upward when the dock sits low. */
const pickerStyle=computed(()=>{
 const{w,h}=wrapSize.value,a=dock.value.along,s={}
 const up=dockVertical.value?a>h*.5:dock.value.edge==='bottom'
 if(dock.value.edge==='right')s.right='94px'
 else if(dock.value.edge==='left')s.left='94px'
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
function syncNodes(){flowNodes.value=props.nodes.map(n=>({id:n.id,type:'card',
  position:{x:n.x,y:n.y},data:n,selected:n.id===props.selected}))}
function syncEdges(){flowEdges.value=props.edges.map((e,i)=>{const src=props.nodes.find(n=>n.id===e.from)
  const kind=e.kind||NODE_TYPES[src?.type]?.out||'text'
  return{id:'e'+i,source:e.from,target:e.to,animated:src?.status==='running',
   style:{stroke:PORT_COLOR[kind],strokeWidth:2.2},
   markerEnd:{type:'arrowclosed',color:PORT_COLOR[kind]}}})}
syncNodes();syncEdges()
watch(()=>props.nodes,syncNodes);watch(()=>props.edges,syncEdges)
watch(()=>props.selected,id=>flowNodes.value.forEach(f=>f.selected=f.id===id))
function onDragStop(e){const n=props.nodes.find(x=>x.id===e.node.id)
 if(n){n.x=e.node.position.x;n.y=e.node.position.y}}
const stats=computed(()=>`${props.nodes.length} 个节点 · ${new Set(props.nodes.map(n=>n.type)).size} 种类型 · ${props.edges.length} 条连接`)
const sel=computed(()=>props.nodes.find(n=>n.id===props.selected))
function createsCycle(from,to){const adj={};props.edges.forEach(e=>{(adj[e.from]??=[]).push(e.to)})
 const seen=new Set(),st=[to];while(st.length){const c=st.pop();if(c===from)return true
  if(seen.has(c))continue;seen.add(c);(adj[c]||[]).forEach(x=>st.push(x))}return false}
function onConnect(c){
 const s=props.nodes.find(n=>n.id===c.source),t=props.nodes.find(n=>n.id===c.target)
 if(!s||!t)return
 if(c.source===c.target)return emit('toast','不能连自己')
 if(props.edges.some(e=>e.from===c.source&&e.to===c.target))return emit('toast','这条连线已存在')
 const out=NODE_TYPES[s.type].out,inn=NODE_TYPES[t.type].inn
 if(out!==inn&&out!=='envelope'&&inn!=='envelope')
  return emit('toast',`类型不匹配：${PORT_LABEL[out]} → ${PORT_LABEL[inn]}，已拒绝`)
 if(createsCycle(c.source,c.target))return emit('toast','会成环，已拒绝')
 emit('update:edges',[...props.edges,{from:c.source,to:c.target,kind:out}])}
const NODE_DEFAULTS={timer:{preset:'delay',objective:'60',config:{delay_seconds:60}},
 schedule:{preset:'cron',objective:'0 9 * * *',config:{cron:'0 9 * * *'}},
 prompt:{preset:'prompt',objective:'',config:{prompt:''}},
 loop:{preset:'count',objective:'3',config:{count:3,subgraph:{nodes:[
   {id:'inner1',type:'llm',name:'子图 LLM',x:80,y:140,status:'queued',objective:'处理第 _iteration 轮',preset:'researcher',config:{},exposed:true,meta:''}],edges:[]}}},
 condition_loop:{preset:'until',objective:'contains:完成',config:{condition:'contains:完成',max_iterations:10,subgraph:{nodes:[
   {id:'inner1',type:'llm',name:'子图 LLM',x:80,y:140,status:'queued',objective:'推进任务，完成时输出「完成」',preset:'researcher',config:{},exposed:true,meta:''}],edges:[]}}},
 knowledge:{preset:'search',objective:'',config:{query:'',top_k:5}},
 condition:{preset:'',objective:'contains:完成',config:{condition:'contains:完成',branch:''}},
 classifier:{preset:'',objective:'',config:{categories:'咨询,投诉,其他'}},
 code:{preset:'python',objective:'',config:{code:'',language:'python'}},
 template:{preset:'',objective:'{{input}}',config:{template:'{{input}}'}},
 aggregator:{preset:'',objective:'',config:{variables:''}},
 assigner:{preset:'',objective:'',config:{assignments:''}},
 extractor:{preset:'',objective:'',config:{fields:''}},
 doc_extract:{preset:'',objective:'',config:{source:'',format:'auto'}},
 http:{preset:'',objective:'',config:{url:'',method:'GET',headers:'',body:''}},
 start:{preset:'',objective:'',config:{}},
 end:{preset:'',objective:'',config:{}},
 dispatch:{preset:'researcher',objective:'处理 {{_item}}（第 {{iteration}} 轮）',config:{objective:'处理 {{_item}}（第 {{iteration}} 轮）',role:'researcher'}}}
function addNode(type){const id='n'+Date.now().toString(36);const d=NODE_DEFAULTS[type]||{}
 pickerOpen.value=false
 emit('update:nodes',[...props.nodes,{id,type,name:NODE_TYPES[type].label,x:120+Math.random()*260,
  y:120+Math.random()*220,status:'queued',objective:d.objective||'',preset:d.preset||'',
  config:structuredClone(d.config||{}),exposed:true,meta:''}])
 emit('select',id)}
function syncConfig(n){n.config=n.config||{}
 if(n.type==='prompt')n.config.prompt=n.objective
 if(n.type==='timer'){const v=parseFloat(n.objective);if(!isNaN(v))n.config.delay_seconds=v}
 if(n.type==='schedule')n.config.cron=n.objective
 if(n.type==='loop'&&n.preset!=='each'){const v=parseInt(n.objective);if(!isNaN(v))n.config.count=v}
 if(n.type==='condition_loop')n.config.condition=n.objective
 if(n.type==='condition')n.config.condition=n.objective
 if(n.type==='knowledge')n.config.query=n.objective
 if(n.type==='classifier')n.config.instruction=n.objective
 if(n.type==='code'){n.config.code=n.objective;n.config.language=n.preset||'python'}
 if(n.type==='template')n.config.template=n.objective
 if(n.type==='aggregator')n.config.variables=n.objective
 if(n.type==='assigner')n.config.assignments=n.objective
 if(n.type==='extractor')n.config.fields=n.objective
 if(n.type==='doc_extract')n.config.source=n.objective
 if(n.type==='http')n.config.url=n.objective
 if(n.type==='dispatch'){n.config.objective=n.objective;if(n.preset)n.config.role=n.preset}}
const OBJ_LABEL={prompt:'Prompt（叠加进下游模型输入）',timer:'延时秒数',
 schedule:'cron 表达式或时间 HH:MM',loop:'循环次数',
 condition_loop:'条件（contains:文本 / status_ok）',condition:'条件表达式（contains:文本 / status_ok）',
 knowledge:'检索词 query（留空用上游输入）',classifier:'分类说明（待分类文本来自上游）',
 code:'代码（上游输入经 stdin / input 变量传入）',template:'模板（{{input}} 为上游文本）',
 aggregator:'要聚合的变量（每行一个，留空聚合全部上游）',
 assigner:'赋值（每行 变量名 = 值，可用 {{input}}）',
 extractor:'要提取的字段（逗号分隔，如 姓名,电话,日期）',
 doc_extract:'文档来源（文件路径 / 上游文件）',http:'请求 URL',
 start:'开始输入说明（工作流入口）',end:'结束输出说明（工作流出口）',
 dispatch:'子任务目标（{{_item}} / {{iteration}} 每轮替换，每轮都是新子 agent、独立上下文）'}
const objLabel=n=>OBJ_LABEL[n.type]||'目标 / 提示'
watch(sel,n=>{if(n&&!n.config)n.config={}})
const stack=ref([])
function enterSubgraph(n){if(!['loop','condition_loop'].includes(n.type))return
 stack.value.push({nodes:props.nodes,edges:props.edges,id:n.id,name:n.name})
 const sg=n.config?.subgraph||{nodes:[],edges:[]}
 emit('update:nodes',structuredClone(sg.nodes||[]));emit('update:edges',structuredClone(sg.edges||[]))
 emit('toast','已进入子图「'+n.name+'」，编辑完点返回上层保存')}
function exitSubgraph(){const top=stack.value.pop();if(!top)return
 const parent=top.nodes.map(n=>n.id===top.id?{...n,config:{...(n.config||{}),
   subgraph:{nodes:structuredClone(props.nodes),edges:structuredClone(props.edges)}}}:n)
 emit('update:nodes',parent);emit('update:edges',top.edges);emit('select',top.id)
 emit('toast','子图已保存回容器节点')}
function exportSubgraph(n){const a=document.createElement('a')
 a.href=URL.createObjectURL(new Blob([JSON.stringify({name:n.name+' 子图',version:1,
  nodes:stripSecrets(n.config?.subgraph?.nodes||[]),edges:n.config?.subgraph?.edges||[]},null,2)],{type:'application/json'}))
 a.download='subgraph-recipe.json';a.click();emit('toast','子图配方已导出，可拖入画布复用')}
function delNode(){if(!sel.value)return
 emit('update:nodes',props.nodes.filter(n=>n.id!==sel.value.id))
 emit('update:edges',props.edges.filter(e=>e.from!==sel.value.id&&e.to!==sel.value.id))}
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
function exportRecipe(){
 const recipe=stripSecrets({name:props.nodes.length?'workflow':'',version:1,
  nodes:props.nodes.map(n=>({id:n.id,type:n.type,name:n.name,x:n.x,y:n.y,objective:n.objective,preset:n.preset,config:n.config||{},exposed:n.exposed})),
  edges:props.edges,models:props.models.map(m=>m.name),
  dependencies:props.missing.map(m=>({name:m.name,version:m.version||''}))})
 const a=document.createElement('a')
 a.href=URL.createObjectURL(new Blob([JSON.stringify(recipe,null,2)],{type:'application/json'}))
 a.download='recipe.json';a.click();emit('toast','配方已导出（密钥与本机路径已剔除）')}
/* Recipe import: file / paste / drag-drop -> backend validation
   (version, node types, edges; secrets + reserved fields stripped)
   -> preview -> confirm loads onto canvas. Never auto-runs. */
const importOpen=ref(false),importText=ref(''),importPreview=ref(null),importErr=ref(''),importBusy=ref(false)
async function previewRecipe(txt){
 importErr.value='';importPreview.value=null
 if(!txt||!txt.trim()){importErr.value='请先选择配方文件，或粘贴配方 JSON';return}
 importBusy.value=true
 try{
  if(props.demo){const r=parseRecipeLocal(txt)
   if(r.err)importErr.value=r.err;else importPreview.value=r.preview;return}
  const r=await api('/api/workflows/import-recipe',{method:'POST',body:JSON.stringify({text:txt})})
  if(r.ok&&r.data?.preview)importPreview.value=r.data.preview
  else importErr.value=r.data?.error?.message||'配方校验失败'
 }finally{importBusy.value=false}}
function onImportFile(ev){const f=ev.target.files?.[0];ev.target.value=''
 if(!f)return
 if(f.size>1024*1024){importErr.value='配方文件超过 1MB 上限，已拒绝';return}
 f.text().then(txt=>{importText.value=txt;previewRecipe(txt)})}
function confirmImport(){const p=importPreview.value;if(!p)return
 emit('update:nodes',structuredClone(p.nodes));emit('update:edges',structuredClone(p.edges||[]))
 if(p.nodes[0])emit('select',p.nodes[0].id)
 importOpen.value=false;importPreview.value=null;importText.value=''
 emit('toast','配方「'+p.name+'」已导入画布（未执行），请检查缺失能力后运行')}
function onDrop(ev){ev.preventDefault();const f=ev.dataTransfer.files[0];if(!f)return
 importOpen.value=true;f.text().then(txt=>{importText.value=txt;previewRecipe(txt)})}
let flowApi=null
function onFlowInit(i){flowApi=i;setTimeout(()=>i.fitView({padding:.05,maxZoom:.6}),60)}
function doSearch(){const q=search.value.trim();if(!q)return
 const n=props.nodes.find(n=>n.name.includes(q)||(NODE_TYPES[n.type]?.label||n.type).includes(q))
 if(n){emit('select',n.id);flowApi?.fitView({nodes:[n.id],padding:.6,duration:400})}
 else emit('toast','没找到节点')}
</script>
<template>
<div class="canvaswrap" ref="wrapRef" :class="'dock-'+dock.edge">
 <div class="titlepill"><b>{{nodes.length?'工作流':''}}</b><span class="muted small num">{{stats}}</span>
  <span class="chip" :class="missing.length?'err':'ok'">{{missing.length?`缺失 ${missing.length}`:'所需能力均已加载'}}</span></div>
 <nav class="dock" :class="{vert:dockVertical,rev:expandBack,collapsed:dock.collapsed,dragging:!!dragging}"
   :style="dockStyle" aria-label="工作流工具">
  <button class="dockbtn grip" :aria-label="t('拖动工具列（松手吸附边框）')" @pointerdown="dockDragStart">
   <svg viewBox="0 0 24 24" fill="currentColor"><circle cx="9" cy="5" r="1.7"/><circle cx="15" cy="5" r="1.7"/><circle cx="9" cy="12" r="1.7"/><circle cx="15" cy="12" r="1.7"/><circle cx="9" cy="19" r="1.7"/><circle cx="15" cy="19" r="1.7"/></svg>
   <span class="tip">{{t('拖动 · 松手吸附边框')}}</span></button>
  <button class="dockbtn add" :class="{on:pickerOpen}" :aria-label="t('添加节点')"
   @click="pickerOpen=!pickerOpen">
   <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.6" stroke-linecap="round"><path d="M12 4.5v15M4.5 12h15"/></svg>
   <span class="tip">{{t('添加节点')}}</span></button>
  <button class="dockbtn tpl" :aria-label="t('模板库')" @click="emit('templates')">
   <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M8.5 3.5h11a1 1 0 0 1 1 1v11"/><rect x="3.5" y="8.5" width="13" height="12" rx="2.5"/><path d="M7 12.5h6M7 16h4"/></svg>
   <span class="tip">{{t('模板库')}}</span></button>
  <button class="dockbtn cap" :class="{on:sideOpen}" :aria-label="sideOpen?t('最小化能力面板'):t('打开能力面板')"
   @click="emit('update:sideOpen',!sideOpen)">
   <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><rect x="3.5" y="4.5" width="17" height="15" rx="2.5"/><path d="M15 4.5v15"/></svg>
   <span v-if="missing.length" class="dockbadge num">{{missing.length}}</span>
   <span class="tip">{{sideOpen?t('最小化能力面板'):t('打开能力面板')}}</span></button>
  <div class="dockmore"><div class="dockmore-in">
   <button class="dockbtn" :aria-label="t('一键示例')" @click="emit('example')">
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linejoin="round"><path d="M11 3.5 12.8 9 18.5 11 12.8 13 11 18.5 9.2 13 3.5 11 9.2 9Z"/><path d="M18.5 15.5l.8 2.2 2.2.8-2.2.8-.8 2.2-.8-2.2-2.2-.8 2.2-.8Z" fill="currentColor" stroke="none"/></svg>
    <span class="tip">{{t('一键示例')}}</span></button>
   <button class="dockbtn" :aria-label="t('导出配方')" @click="exportRecipe">
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M12 15V4M7.5 8 12 3.5 16.5 8"/><path d="M4 15.5v3A2.5 2.5 0 0 0 6.5 21h11A2.5 2.5 0 0 0 20 18.5v-3"/></svg>
    <span class="tip">{{t('导出配方')}}</span></button>
   <button class="dockbtn" :aria-label="t('导入配方')" @click="importOpen=true;importErr='';importPreview=null">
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
 <div v-if="pickerOpen" class="pickerbg" @click="pickerOpen=false"></div>
 <div v-if="pickerOpen" class="picker card" :style="pickerStyle">
  <div class="pickercats">
   <button v-for="c in NODE_CATEGORIES" :key="c.id" :class="{on:pickerCat===c.id}"
    @click="pickerCat=c.id">{{t(c.label)}}<span class="muted num"> {{c.types.length}}</span></button>
  </div>
  <div class="pickergrid">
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
    :default-viewport="{x:16,y:110,zoom:.64}" :min-zoom=".15" :max-zoom="2"
    @init="onFlowInit" @connect="onConnect" @node-drag-stop="onDragStop" @node-click="e=>emit('select',e.node.id)"
    @node-double-click="e=>enterSubgraph(props.nodes.find(n=>n.id===e.node.id))" @edge-click="e=>emit('update:edges',edges.filter((_,i)=>'e'+i!==e.edge.id))">
   <Background :gap="24" :size="1.3" pattern-color="var(--line)"/>
   <Controls position="bottom-right"/>
   <MiniMap position="bottom-left" pannable zoomable/>
  </VueFlow>
  <aside v-if="sideOpen" class="side card">
   <div class="tabs">
    <button :class="{on:tab==='missing'}" @click="tab='missing'">缺失能力({{missing.length}})</button>
    <button :class="{on:tab==='models'}" @click="tab='models'">引用模型({{models.length}})</button>
    <button :class="{on:tab==='params'}" @click="tab='params'">{{t('节点参数')}}</button>
    <button class="sidemin" :title="t('折叠面板')" :aria-label="t('折叠面板')" @click="setSideCollapsed(true)">−</button>
   </div>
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
    <template v-if="sel">
     <div class="field"><label>{{t('名称')}}</label><input class="inp" v-model="sel.name"></div>
     <div v-if="!['code','template','http','knowledge','extractor','aggregator','assigner','doc_extract'].includes(sel.type)" class="field"><label>{{objLabel(sel)}}</label>
      <textarea class="inp" v-model="sel.objective" @input="syncConfig(sel)"></textarea></div>
     <div v-if="sel.type==='timer'" class="field"><label>{{t('延时（秒）')}}</label>
      <input class="inp num" type="number" min="0" v-model.number="sel.config.delay_seconds" @input="sel.objective=String(sel.config.delay_seconds)"></div>
     <div v-if="sel.type==='schedule'" class="field"><label>cron（5 段，如 0 9 * * *）或指定时间</label>
      <input class="inp num" v-model="sel.config.cron" @input="sel.objective=sel.config.cron"></div>
     <template v-if="sel.config">
      <div v-if="sel.type==='condition'" class="field"><label>所需分支 branch</label>
       <input class="inp num" v-model="sel.config.branch" placeholder="如 true / false / 分支名">
       <p class="muted small">表达式在上方：contains:文本、status_ok 等。条件成立走 branch 指定的分支，下游按分支名路由。</p></div>
      <div v-if="sel.type==='classifier'" class="field"><label>分类 categories（逗号分隔）</label>
       <input class="inp" v-model="sel.config.categories" placeholder="咨询,投诉,其他">
       <p class="muted small">模型把上游文本归入其中一类，输出分类名供下游条件分支使用。</p></div>
      <template v-if="sel.type==='code'">
       <div class="field"><label>语言 preset</label>
        <select class="inp" v-model="sel.preset" @change="sel.config.language=sel.preset">
         <option value="python">python</option><option value="javascript">javascript</option>
         <option value="shell">shell</option></select></div>
       <div class="field"><label>{{t('代码')}}</label>
        <textarea class="inp num" rows="7" v-model="sel.config.code"
         @input="sel.objective=sel.config.code" placeholder="# 上游文本经 stdin / input 传入，print 输出即结果"></textarea></div>
      </template>
      <div v-if="sel.type==='template'" class="field"><label>{{t('模板')}}</label>
       <textarea class="inp num" rows="5" v-model="sel.config.template"
        @input="sel.objective=sel.config.template" placeholder="{{input}}"></textarea>
       <p class="muted small">&#123;&#123;input&#125;&#125; 替换为上游文本，也可引用已赋值变量。</p></div>
      <template v-if="sel.type==='http'">
       <div class="field"><label>URL / 方法</label>
        <div class="row"><input class="inp num" style="flex:1" v-model="sel.config.url"
          @input="sel.objective=sel.config.url" placeholder="https://…">
         <select class="inp" style="width:110px" v-model="sel.config.method">
          <option v-for="m in ['GET','POST','PUT','PATCH','DELETE']" :key="m">{{m}}</option></select></div></div>
       <div class="field"><label>请求头（每行 名: 值，可留空）</label>
        <textarea class="inp num" v-model="sel.config.headers" placeholder="Content-Type: application/json"></textarea></div>
       <div class="field"><label>请求体 body（GET 可留空，可用 &#123;&#123;input&#125;&#125;）</label>
        <textarea class="inp num" v-model="sel.config.body"></textarea></div>
      </template>
      <template v-if="sel.type==='knowledge'">
       <div class="field"><label>检索方式 preset / 返回条数 top_k</label>
        <div class="row"><select class="inp" style="flex:1" v-model="sel.preset">
          <option value="search">search（知识库全文检索）</option></select>
         <input class="inp num" type="number" min="1" max="50" style="width:90px"
          v-model.number="sel.config.top_k"></div></div>
       <div class="field"><label>检索词 query</label>
        <input class="inp" v-model="sel.config.query" @input="sel.objective=sel.config.query"
         placeholder="留空则用上游输入检索">
        <p class="muted small">在「知识库/Wiki」导入的文档与条目中检索，命中片段带来源传给下游。</p></div>
      </template>
      <div v-if="sel.type==='aggregator'" class="field"><label>聚合变量</label>
       <textarea class="inp num" v-model="sel.config.variables"
        @input="sel.objective=sel.config.variables" placeholder="每行一个变量名，留空聚合全部上游"></textarea>
       <p class="muted small">把多个上游分支的输出合并成一份文本/结构化结果，再传给下游。</p></div>
      <div v-if="sel.type==='assigner'" class="field"><label>赋值</label>
       <textarea class="inp num" v-model="sel.config.assignments"
        @input="sel.objective=sel.config.assignments" placeholder="result = {{input}}"></textarea>
       <p class="muted small">每行 变量名 = 值（可用 &#123;&#123;input&#125;&#125; 与已有变量），赋值后信封原样传给下游。</p></div>
      <div v-if="sel.type==='extractor'" class="field"><label>提取字段</label>
       <input class="inp" v-model="sel.config.fields" @input="sel.objective=sel.config.fields"
        placeholder="姓名,电话,日期">
       <p class="muted small">模型从上游文本中按字段提取结构化参数，缺失字段留空不编造。</p></div>
      <template v-if="sel.type==='doc_extract'">
       <div class="field"><label>文档来源</label>
        <input class="inp num" v-model="sel.config.source"
         @input="sel.objective=sel.config.source" placeholder="文件路径，或连上游文件节点"></div>
       <div class="field"><label>格式</label>
        <select class="inp" v-model="sel.config.format">
         <option value="auto">auto（按扩展名）</option><option value="txt">txt</option>
         <option value="md">md</option><option value="pdf">pdf</option></select></div>
      </template>
      <p v-if="sel.type==='start'" class="muted small">工作流入口：运行输入从这里进入，传给下游节点。</p>
      <p v-if="sel.type==='end'" class="muted small">工作流出口：汇到这里的输出即最终结果。</p>
     </template>
     <template v-if="sel.type==='loop'||sel.type==='condition_loop'">
      <div class="field"><label>子图</label>
       <div class="row"><button class="btn sm" @click="enterSubgraph(sel)">进入子图编辑（双击节点也可）</button>
       <button class="btn sm" @click="exportSubgraph(sel)">导出子图配方</button></div>
       <p class="muted small">子图 {{sel.config?.subgraph?.nodes?.length||0}} 个节点 · 每轮串行执行 · _iteration/_item 注入</p></div>
      <div v-if="sel.type==='loop'" class="field"><label>模式</label>
       <select class="inp" v-model="sel.preset"><option value="count">固定次数</option><option value="each">遍历列表</option></select></div>
      <div v-if="sel.type==='loop'&&sel.preset==='count'" class="field"><label>循环次数（≤100）</label>
       <input class="inp num" type="number" min="1" max="100" v-model.number="sel.config.count" @input="sel.objective=String(sel.config.count)"></div>
      <div v-if="sel.type==='loop'&&sel.preset==='each'" class="field"><label>列表（每行一项）</label>
       <textarea class="inp" :value="(sel.config.items||[]).join('\n')" @input="e=>sel.config.items=e.target.value.split('\n').filter(x=>x.trim())"></textarea></div>
      <div v-if="sel.type==='condition_loop'" class="field"><label>模式 / 最大轮次（防死循环）</label>
       <div class="row"><select class="inp" v-model="sel.preset" style="flex:1"><option value="until">until 条件满足停</option><option value="while">while 条件成立继续</option></select>
       <input class="inp num" type="number" min="1" max="100" v-model.number="sel.config.max_iterations" style="width:90px"></div></div>
     </template>
     <div v-if="['llm','dispatch','tool','skill','mcp','search','fetch','browser','approval','memory','file'].includes(sel.type)" class="field"><label>角色 preset</label>
      <select class="inp" v-model="sel.preset" @change="syncConfig(sel)"><option value="">（无）</option>
       <option v-for="r in ['planner','researcher','analyst','coder','reviewer','operator','writer']" :key="r">{{r}}</option></select>
      <p v-if="sel.type==='dispatch'" class="muted small">每次执行派发一个一次性子 agent（新会话、串行租约、同步等信封）；放进循环容器即每轮一个，互不知情。危险动作仍在任务内等审批。</p></div>
     <label class="row small"><span class="switch"><input type="checkbox" v-model="sel.exposed"><i></i></span>在表单运行中暴露此参数</label>
     <div style="margin-top:14px"><button class="btn sm" @click="delNode">删除节点</button></div>
    </template><p v-else class="muted">点一个节点看参数。</p>
   </div>
  </aside>
  <div v-if="legendOpen" class="legend">连线颜色即数据类型：
   <span v-for="(c,k) in PORT_COLOR" :key="k" class="chip" :style="{color:c}">{{PORT_LABEL[k]}}</span>
   <span class="muted">拖端口连线 · 点连线删除 · 拖入配方 JSON 只预览不执行 · 串行执行</span>
   <button class="legendx" aria-label="关闭图例" title="关闭图例" @click="setLegend(false)">✕</button></div>
  <button v-else class="legendmini" aria-label="显示图例" @click="setLegend(true)">图例</button>
 </div>
 <div v-else class="formarea">
  <div class="formcol">
   <p class="muted small">几十个节点收成一张清爽表单——只露标记「暴露」的关键参数，改动同步回节点。</p>
   <div v-for="n in nodes.filter(n=>n.exposed)" :key="n.id" class="card" style="margin-bottom:12px">
    <div class="row"><span class="dot" :style="{background:NODE_TYPES[n.type]?.color||'var(--muted)'}"></span>
     <b>{{n.name}}</b><span class="muted small">{{t(NODE_TYPES[n.type]?.label||n.type)}}<span v-if="n.preset"> · {{n.preset}}</span></span></div>
    <div class="field" style="margin-top:10px"><label>{{objLabel(n)}}</label>
     <textarea class="inp" :class="{num:n.type==='code'}" v-model="n.objective" @input="syncConfig(n)"></textarea></div>
    <div v-if="n.config&&n.type==='condition'" class="field"><label>所需分支 branch</label>
     <input class="inp num" v-model="n.config.branch"></div>
    <div v-if="n.config&&n.type==='classifier'" class="field"><label>分类 categories（逗号分隔）</label>
     <input class="inp" v-model="n.config.categories"></div>
    <div v-if="n.config&&n.type==='http'" class="field"><label>方法 method</label>
     <select class="inp" v-model="n.config.method">
      <option v-for="m in ['GET','POST','PUT','PATCH','DELETE']" :key="m">{{m}}</option></select></div>
    <div v-if="n.config&&n.type==='knowledge'" class="field"><label>返回条数 top_k</label>
     <input class="inp num" type="number" min="1" max="50" v-model.number="n.config.top_k"></div>
    <div v-if="n.type==='code'" class="field"><label>语言 preset</label>
     <select class="inp" v-model="n.preset" @change="syncConfig(n)">
      <option value="python">python</option><option value="javascript">javascript</option>
      <option value="shell">shell</option></select></div>
   </div>
   <p v-if="!nodes.some(n=>n.exposed)" class="muted">没有暴露参数的节点，去节点图里勾选。</p>
  </div>
  <aside class="card formside"><h3>运行状态</h3>
   <p class="muted small">调整左侧参数后点「运行工作流」，节点状态实时回到节点图与任务中心。缺失能力未补齐时运行禁用。</p>
   <p><span class="chip" :class="missing.length?'err':'ok'">{{missing.length?`缺失 ${missing.length} 项`:'可以运行'}}</span></p>
   <button class="btn primary" :disabled="missing.length>0" @click="emit('run')">{{t('运行工作流')}}</button>
  </aside>
 </div>

 <div v-if="importOpen" class="modal-bg" @click.self="importOpen=false">
  <div class="modal">
   <h3 style="margin-top:0">{{t('导入配方')}}</h3>
   <p class="muted small">选择「导出配方」生成的 recipe.json，或粘贴配方 JSON。导入前会校验版本/节点类型/连线，剥离密钥与 approved 等保留字段，先预览、确认后才载入画布（不自动执行）。</p>
   <div class="field"><label>配方文件（.json，≤1MB）</label>
    <input class="inp" type="file" accept=".json,application/json" @change="onImportFile"></div>
   <div class="field"><label>或粘贴配方 JSON</label>
    <textarea class="inp num" rows="7" v-model="importText" placeholder='{"name":"workflow","version":1,"nodes":[...],"edges":[...]}'></textarea></div>
   <div class="row"><button class="btn" :disabled="importBusy" @click="previewRecipe(importText)">{{importBusy?'校验中…':'解析预览'}}</button>
    <button class="btn" @click="importOpen=false">取消</button></div>
   <p v-if="importErr" class="small" style="color:var(--danger,#c0392b)">{{importErr}}</p>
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
     <button class="btn primary" @click="confirmImport">确认导入到画布</button>
     <button class="btn" @click="importPreview=null">重新选择</button></div>
   </div>
  </div>
 </div>
</div>
</template>
<style scoped>
.canvaswrap{display:flex;flex-direction:column;height:100%;min-height:0;flex:1;position:relative}
/* floating title pill (toolbar row removed: canvas takes the full area) */
.titlepill{position:absolute;top:12px;left:12px;z-index:12;display:flex;align-items:center;gap:10px;
padding:8px 16px;border-radius:999px;background:var(--glass);backdrop-filter:blur(20px) saturate(1.6);
border:1px solid color-mix(in srgb,var(--ink) 10%,transparent);box-shadow:var(--shadow);
animation:pillIn .5s cubic-bezier(.22,1.25,.36,1) both;transition:left .45s cubic-bezier(.22,1,.36,1),top .45s cubic-bezier(.22,1,.36,1)}
.dock-left .titlepill{left:96px}.dock-top .titlepill{top:98px}
@keyframes pillIn{from{opacity:0;transform:translateY(-10px) scale(.96)}}
/* ===== liquid-glass floating dock ===== */
.dock{position:absolute;z-index:30;display:flex;align-items:center;gap:6px;padding:8px;
border-radius:27px;color:var(--ink);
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
.dockbtn{position:relative;flex:none;width:42px;height:42px;border:1px solid transparent;border-radius:15px;
background:transparent;color:var(--ink);display:grid;place-items:center;
transition:background .28s,filter .28s,transform .38s cubic-bezier(.22,1.4,.36,1),box-shadow .28s,color .28s}
.dockbtn svg{width:22px;height:22px;transition:transform .45s cubic-bezier(.22,1.3,.36,1)}
.dockbtn:hover:not(:disabled){background:color-mix(in srgb,var(--ink) 10%,transparent);
filter:brightness(.94);transform:scale(1.08)}
.dockbtn:active:not(:disabled){transform:scale(.92);
box-shadow:inset 0 2px 7px rgba(0,0,0,.30),0 1px 2px rgba(0,0,0,.16)}
.dockbtn:disabled{opacity:.38;cursor:not-allowed}
.dockbtn.grip{height:26px;color:var(--muted);cursor:grab;touch-action:none}
.dockbtn.grip:active{cursor:grabbing}
.dockbtn.chev{height:26px;color:var(--muted)}
.dock:not(.vert) .grip,.dock:not(.vert) .chev{width:26px;height:42px}
.dock:not(.vert) .grip svg,.dock:not(.vert) .chev svg{transform:rotate(90deg)}
.dock.vert.rev .chev svg{transform:rotate(180deg)}
.dock.vert.collapsed .chev svg{transform:rotate(180deg)}
.dock.vert.rev.collapsed .chev svg{transform:none}
.dock:not(.vert).collapsed .chev svg{transform:rotate(-90deg)}
/* add-node: biggest + inverted (black on light, white on dark) */
.dockbtn.add{width:57px;height:57px;border-radius:20px;background:var(--ink);color:var(--bg);
box-shadow:0 10px 24px color-mix(in srgb,var(--ink) 38%,transparent),
 inset 0 1px 0 color-mix(in srgb,var(--bg) 35%,transparent)}
.dockbtn.add svg{width:27px;height:27px}
.dockbtn.add:hover{background:var(--ink);filter:brightness(.86);transform:scale(1.09)}
.dockbtn.add.on{outline:2px solid var(--accent);outline-offset:2px}
.dockbtn.add.on svg{transform:rotate(45deg)}
/* template library: second biggest, right beside add-node */
.dockbtn.tpl{width:50px;height:50px;border-radius:18px;
background:color-mix(in srgb,var(--surface) 62%,transparent);
border-color:color-mix(in srgb,var(--ink) 14%,transparent);
box-shadow:0 6px 16px rgba(10,10,25,.14),inset 0 1px 0 color-mix(in srgb,#fff 50%,transparent)}
.dockbtn.tpl svg{width:25px;height:25px}
.dockbtn.run{width:50px;height:50px;border-radius:18px;background:var(--accent);color:#fff;
box-shadow:0 8px 20px color-mix(in srgb,var(--accent) 45%,transparent),
 inset 0 1px 0 rgba(255,255,255,.35)}
.dockbtn.run:hover:not(:disabled){background:var(--accent);filter:brightness(.92)}
.dockbtn.mode.on,.dockbtn.cap.on{background:color-mix(in srgb,var(--accent) 20%,transparent);color:var(--accent);
border-color:color-mix(in srgb,var(--accent) 35%,transparent)}
.dockbadge{position:absolute;top:-5px;right:-5px;min-width:18px;height:18px;padding:0 5px;border-radius:999px;
background:#e5484d;color:#fff;font-size:11px;font-weight:700;display:grid;place-items:center;z-index:2}
.docksep{flex:none;width:26px;height:1px;background:color-mix(in srgb,var(--ink) 16%,transparent);margin:2px 0}
.dock:not(.vert) .docksep{width:1px;height:26px;margin:0 2px}
/* collapsible middle group: spring grid-rows/columns; side padding gives
   hover tips room to escape the overflow clip without widening the dock */
.dockmore{display:grid;grid-template-rows:1fr;opacity:1;
transition:grid-template-rows .55s cubic-bezier(.22,1.25,.36,1),opacity .35s}
.dockmore-in{display:flex;flex-direction:column;align-items:center;gap:6px;overflow:hidden;
min-height:0;padding:0 130px;margin:0 -130px;pointer-events:none}
.dockmore-in .dockbtn{pointer-events:auto}
.dock.rev .dockmore-in{flex-direction:column-reverse}
.dock:not(.vert) .dockmore{grid-template-rows:none;grid-template-columns:1fr;
transition:grid-template-columns .55s cubic-bezier(.22,1.25,.36,1),opacity .35s}
.dock:not(.vert) .dockmore-in{flex-direction:row;min-width:0;padding:64px 0;margin:-64px 0}
.dock:not(.vert).rev .dockmore-in{flex-direction:row-reverse}
.dock.collapsed .dockmore{grid-template-rows:0fr;opacity:0}
.dock:not(.vert).collapsed .dockmore{grid-template-columns:0fr}
/* hover title: slides in from the dock's inner side */
.tip{position:absolute;z-index:40;white-space:nowrap;pointer-events:none;opacity:0;
background:var(--ink);color:var(--bg);font-size:12px;font-weight:650;padding:5px 11px;border-radius:999px;
box-shadow:0 8px 22px rgba(10,10,25,.28);
transition:opacity .25s,transform .38s cubic-bezier(.22,1.35,.36,1)}
.dock-right .tip{right:calc(100% + 15px);top:50%;transform:translate(7px,-50%) scale(.94)}
.dock-left .tip{left:calc(100% + 15px);top:50%;transform:translate(-7px,-50%) scale(.94)}
.dock-top .tip{top:calc(100% + 15px);left:50%;transform:translate(-50%,-7px) scale(.94)}
.dock-bottom .tip{bottom:calc(100% + 15px);left:50%;transform:translate(-50%,7px) scale(.94)}
.dockbtn:hover .tip{opacity:1;transition-delay:.14s}
.dock-right .dockbtn:hover .tip,.dock-left .dockbtn:hover .tip{transform:translate(0,-50%) scale(1)}
.dock-top .dockbtn:hover .tip,.dock-bottom .dockbtn:hover .tip{transform:translate(-50%,0) scale(1)}
.crumb{position:absolute;top:64px;left:50%;transform:translateX(-50%);z-index:11;
display:flex;align-items:center;gap:12px;padding:7px 14px;border-radius:999px;white-space:nowrap;
background:var(--glass);backdrop-filter:blur(20px) saturate(1.6);
border:1px solid color-mix(in srgb,var(--ink) 10%,transparent);box-shadow:var(--shadow);
animation:pillIn .45s cubic-bezier(.22,1.25,.36,1) both}
.dock-top .crumb{top:150px}
.grapharea{flex:1;min-height:0;position:relative;overflow:hidden}
.grapharea .vue-flow{position:absolute;inset:0}
.palette{position:absolute;top:64px;left:12px;z-index:10;width:300px;max-width:40vw;
transition:left .45s cubic-bezier(.22,1,.36,1),top .45s cubic-bezier(.22,1,.36,1)}
.dock-left .palette{left:96px}.dock-top .palette{top:150px}
.palette .search{border-radius:999px;box-shadow:var(--shadow);
background:color-mix(in srgb,var(--surface) 78%,transparent);backdrop-filter:blur(16px) saturate(1.5)}
.side{position:absolute;top:12px;right:12px;width:330px;max-width:38vw;max-height:calc(100% - 24px);
overflow:auto;z-index:10;animation:sideIn .5s cubic-bezier(.22,1.2,.36,1) both;
transition:right .45s cubic-bezier(.22,1,.36,1),top .45s cubic-bezier(.22,1,.36,1)}
@keyframes sideIn{from{opacity:0;transform:translateX(18px) scale(.98)}}
.dock-right .side{right:96px}.dock-top .side{top:98px;max-height:calc(100% - 110px)}
.dock-bottom .side{max-height:calc(100% - 110px)}
.sidemin{margin-left:auto;flex:none;width:26px;height:26px;border-radius:8px;border:1px solid var(--line);
background:var(--surface);color:var(--muted);font-size:16px;line-height:1;cursor:pointer}
.sidemin:hover{color:var(--ink);border-color:var(--accent)}
.pane{padding:14px 2px;animation:paneIn .4s cubic-bezier(.22,1.15,.36,1) both}
@keyframes paneIn{from{opacity:0;transform:translateY(8px)}}
.miss{border:1px solid var(--line);border-radius:12px;padding:12px;margin-bottom:10px;
transition:border-color .25s,filter .25s}
.miss:hover{filter:brightness(.985)}
:deep(.vue-flow__controls){transition:right .45s,bottom .45s,left .45s;overflow:hidden;border-radius:12px}
.dock-right :deep(.vue-flow__controls){right:96px}
.dock-bottom :deep(.vue-flow__controls){bottom:98px}
.dock-left :deep(.vue-flow__minimap){left:96px}
.dock-bottom :deep(.vue-flow__minimap){bottom:98px}
.legend{position:absolute;left:50%;transform:translateX(-50%);bottom:12px;z-index:10;
display:flex;gap:8px;align-items:center;flex-wrap:nowrap;justify-content:center;max-width:92%;
padding:7px 10px 7px 16px;border:1px solid color-mix(in srgb,var(--ink) 10%,transparent);
border-radius:999px;color:var(--muted);font-size:12px;background:var(--glass);
backdrop-filter:blur(20px) saturate(1.6);white-space:nowrap;overflow-x:auto;box-shadow:var(--shadow);
animation:legendIn .5s cubic-bezier(.22,1.25,.36,1) both}
@keyframes legendIn{from{opacity:0;transform:translate(-50%,14px) scale(.97)}}
.dock-bottom .legend{bottom:98px}
.legendx{flex:none;width:22px;height:22px;border:0;border-radius:50%;display:grid;place-items:center;
background:color-mix(in srgb,var(--ink) 9%,transparent);color:var(--muted);font-size:11px;line-height:1;
transition:background .25s,color .25s,transform .35s cubic-bezier(.22,1.4,.36,1)}
.legendx:hover{background:var(--err);color:#fff;filter:brightness(.94);transform:scale(1.12) rotate(90deg)}
.legendmini{position:absolute;left:50%;transform:translateX(-50%);bottom:12px;z-index:10;
padding:6px 16px;border-radius:999px;border:1px solid color-mix(in srgb,var(--ink) 10%,transparent);
background:var(--glass);backdrop-filter:blur(20px) saturate(1.6);color:var(--muted);
font-size:12px;font-weight:650;box-shadow:var(--shadow);
animation:legendIn .45s cubic-bezier(.22,1.25,.36,1) both;transition:filter .25s,color .25s}
.dock-bottom .legendmini{bottom:98px}
.legendmini:hover{filter:brightness(.94);color:var(--ink)}
.formarea{flex:1;min-height:0;overflow:auto;display:flex;gap:16px;align-items:flex-start;
padding:76px 110px 18px 18px;transition:padding .45s cubic-bezier(.22,1,.36,1)}
.dock-left .formarea{padding-left:110px;padding-right:18px}
.dock-top .formarea{padding-top:150px}
.dock-bottom .formarea{padding-bottom:110px}
.formcol{flex:1;min-width:0;max-width:760px}
.formside{width:300px;flex:none;position:sticky;top:0}
.pickerbg{position:absolute;inset:0;z-index:40}
.picker{position:absolute;z-index:41;width:min(680px,calc(100% - 124px));max-height:calc(100% - 32px);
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
.pickerclose{position:absolute;top:10px;right:14px;border:0;background:none;font-size:20px;color:var(--muted);
transition:transform .35s cubic-bezier(.22,1.4,.36,1),color .25s}
.pickerclose:hover{color:var(--ink);transform:rotate(90deg) scale(1.1)}
.dot{width:9px;height:9px;border-radius:50%;flex:none;display:inline-block}
@media(max-width:900px){
 .grapharea{overflow:auto;display:flex;flex-direction:column}
 .grapharea .vue-flow{position:relative;flex:none;height:55dvh;min-height:380px;width:100%}
 .side{position:static;width:auto;max-width:none;margin:64px 96px 12px 12px;max-height:42dvh}
 .dock-left .side{margin-left:96px;margin-right:12px}
 .legend{position:static;transform:none;margin:0 96px 12px 12px;border-radius:14px;animation:none}
 .legendmini{position:static;transform:none;margin:0 auto 12px;animation:none}
 .palette{width:220px;max-width:52vw}
 .titlepill{max-width:calc(100% - 110px)}
 .titlepill .num{display:none}
 .picker{left:12px!important;right:12px!important;width:auto}
 .formarea{flex-direction:column;padding-right:96px}
 .formside{width:auto;position:static}
}
</style>
