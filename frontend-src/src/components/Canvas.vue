<script setup>
import {computed,ref,watch} from 'vue'
import {VueFlow,Background,Controls,MiniMap} from '@xyflow/vue'
import '@xyflow/vue/dist/style.css'
import NodeCard from './NodeCard.vue'
import {NODE_TYPES,NODE_CATEGORIES,PORT_COLOR,PORT_LABEL,api,parseRecipeLocal} from '../lib.js'
import {t} from '../i18n.js'
const props=defineProps({nodes:Array,edges:Array,selected:String,missing:Array,models:Array,demo:Boolean})
const emit=defineEmits(['update:nodes','update:edges','select','run','toast','install','make','templates','example'])
const mode=ref(new URLSearchParams(location.search).get('mode')==='form'?'form':'graph')
const tab=ref(new URLSearchParams(location.search).get('tab')||'missing')
const search=ref('')
const pickerOpen=ref(false),pickerCat=ref(NODE_CATEGORIES[0].id)
const sideCollapsed=ref(new URLSearchParams(location.search).get('side')==='collapsed'||localStorage.getItem('pa-side-collapsed')==='1')
function setSideCollapsed(v){sideCollapsed.value=v;localStorage.setItem('pa-side-collapsed',v?'1':'0')}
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
function doSearch(){const q=search.value.trim();if(!q)return
 const n=props.nodes.find(n=>n.name.includes(q)||(NODE_TYPES[n.type]?.label||n.type).includes(q))
 if(n){emit('select',n.id);flowApi?.fitView({nodes:[n.id],padding:.6,duration:400})}
 else emit('toast','没找到节点')}
</script>
<template>
<div class="canvaswrap">
 <div class="toolbar">
  <div class="title"><b>{{nodes.length?'工作流':''}}</b><span class="muted small num">{{stats}}</span>
   <span class="chip" :class="missing.length?'err':'ok'">{{missing.length?`缺失 ${missing.length}`:'所需能力均已加载'}}</span></div>
  <div class="seg"><button :class="{on:mode==='graph'}" @click="mode='graph'">{{t('节点图与检查')}}</button>
   <button :class="{on:mode==='form'}" @click="mode='form'">{{t('表单运行')}}</button></div>
  <div class="pickerwrap">
   <button class="btn sm" @click="pickerOpen=!pickerOpen">{{t('+ 添加节点')}}</button>
  </div>
  <button class="btn sm" @click="emit('example')">{{t('一键示例')}}</button>
  <button class="btn sm" @click="emit('templates')">{{t('模板库')}}</button>
  <button class="btn sm" @click="exportRecipe">{{t('导出配方')}}</button>
  <button class="btn sm" @click="importOpen=true;importErr='';importPreview=null">{{t('导入配方')}}</button>
  <button class="btn sm" @click="setSideCollapsed(!sideCollapsed)">{{sideCollapsed?t('展开面板'):t('折叠面板')}}</button>
  <button class="btn primary" :disabled="missing.length>0" @click="stack.length?emit('toast','先返回上层保存子图再运行'):emit('run')">{{t('运行工作流')}}</button>
 </div>
 <div v-if="pickerOpen" class="pickerbg" @click="pickerOpen=false"></div>
 <div v-if="pickerOpen" class="picker card">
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
    @init="i=>{flowApi=i;setTimeout(()=>i.fitView({padding:.05,maxZoom:.6}),60)}" @connect="onConnect" @node-drag-stop="onDragStop" @node-click="e=>emit('select',e.node.id)"
    @node-double-click="e=>enterSubgraph(props.nodes.find(n=>n.id===e.node.id))" @edge-click="e=>emit('update:edges',edges.filter((_,i)=>'e'+i!==e.edge.id))">
   <Background :gap="24" :size="1.3" pattern-color="var(--line)"/>
   <Controls position="bottom-right"/>
   <MiniMap position="bottom-left" pannable zoomable/>
  </VueFlow>
  <button v-if="sideCollapsed" class="sidefab" :title="t('展开面板')" :aria-label="t('展开面板')" @click="setSideCollapsed(false)">
   <svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><rect x="3" y="4" width="18" height="16" rx="3"/><path d="M15 4v16"/></svg>
   <span v-if="missing.length" class="sidebadge">{{missing.length}}</span>
  </button>
  <aside v-else class="side card">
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
  <div class="legend">连线颜色即数据类型：
   <span v-for="(c,k) in PORT_COLOR" :key="k" class="chip" :style="{color:c}">{{PORT_LABEL[k]}}</span>
   <span class="muted">拖端口连线 · 点连线删除 · 拖入配方 JSON 只预览不执行 · 串行执行</span></div>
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
.canvaswrap{display:flex;flex-direction:column;height:100%;min-height:0;flex:1}
.toolbar{flex:none;display:flex;align-items:center;gap:10px;flex-wrap:wrap;padding:12px 16px;
background:var(--glass);backdrop-filter:blur(18px);border-bottom:1px solid var(--line);z-index:15}
.toolbar .title{display:flex;align-items:center;gap:10px;margin-right:auto}
.crumb{flex:none;display:flex;align-items:center;gap:12px;padding:8px 16px;border-bottom:1px solid var(--line)}
.grapharea{flex:1;min-height:440px;position:relative;overflow:hidden}
.grapharea .vue-flow{position:absolute;inset:0;min-height:440px}
.palette{position:absolute;top:12px;left:12px;z-index:10;width:300px;max-width:40vw}
.palette .search{border-radius:999px}
.palette .search{box-shadow:var(--shadow)}
.side{position:absolute;top:12px;right:12px;width:330px;max-width:38vw;max-height:calc(100% - 24px);overflow:auto;z-index:10}
.sidefab{position:absolute;top:12px;right:12px;z-index:10;width:46px;height:46px;border-radius:14px;
display:grid;place-items:center;border:1px solid var(--line);background:var(--glass);
backdrop-filter:blur(18px);color:var(--ink);box-shadow:var(--shadow);cursor:pointer}
.sidefab:hover{border-color:var(--accent)}
.sidebadge{position:absolute;top:-6px;right:-6px;min-width:19px;height:19px;padding:0 5px;border-radius:999px;
background:#e5484d;color:#fff;font-size:11px;font-weight:700;display:grid;place-items:center}
.sidemin{margin-left:auto;flex:none;width:26px;height:26px;border-radius:8px;border:1px solid var(--line);
background:var(--surface);color:var(--muted);font-size:16px;line-height:1;cursor:pointer}
.sidemin:hover{color:var(--ink);border-color:var(--accent)}
.pane{padding:14px 2px}
.miss{border:1px solid var(--line);border-radius:12px;padding:12px;margin-bottom:10px}
.legend{position:absolute;left:50%;transform:translateX(-50%);bottom:12px;z-index:10;
display:flex;gap:8px;align-items:center;flex-wrap:nowrap;justify-content:center;max-width:92%;
padding:7px 16px;border:1px solid var(--line);border-radius:999px;color:var(--muted);font-size:12px;
background:var(--glass);backdrop-filter:blur(18px);white-space:nowrap;overflow-x:auto}
.formarea{flex:1;min-height:0;overflow:auto;display:flex;gap:16px;padding:18px;align-items:flex-start}
.formcol{flex:1;min-width:0;max-width:760px}
.formside{width:300px;flex:none;position:sticky;top:0}
.pickerbg{position:fixed;inset:0;z-index:40}
.picker{position:fixed;top:118px;left:50%;transform:translateX(-50%);z-index:41;width:min(680px,92vw);
max-height:70dvh;overflow:auto}
.pickercats{display:flex;gap:6px;flex-wrap:wrap;margin-bottom:12px}
.pickercats button{border:1px solid var(--line);background:var(--surface);color:var(--muted);
border-radius:999px;padding:5px 14px;font-weight:650;font-size:13px}
.pickercats button.on{background:var(--ink);color:var(--bg);border-color:var(--ink)}
.pickergrid{display:grid;grid-template-columns:repeat(auto-fill,minmax(180px,1fr));gap:8px}
.pickernode{display:flex;align-items:center;gap:8px;text-align:left;border:1px solid var(--line);
background:var(--surface);color:var(--ink);border-radius:12px;padding:10px 12px;font-weight:600}
.pickernode:hover{border-color:var(--accent)}
.pickerclose{position:absolute;top:10px;right:14px;border:0;background:none;font-size:20px;color:var(--muted)}
.dot{width:9px;height:9px;border-radius:50%;flex:none;display:inline-block}
@media(max-width:900px){
 .grapharea{min-height:0;overflow:auto;display:flex;flex-direction:column}
 .grapharea .vue-flow{position:relative;flex:none;height:55dvh;min-height:380px;width:100%}
 .side{position:static;width:auto;max-width:none;margin:0 12px 12px;max-height:42dvh}
 .legend{position:static;transform:none;margin:0 12px 12px;border-radius:14px}
 .formarea{flex-direction:column}
 .formside{width:auto;position:static}
}
</style>
