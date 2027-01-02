/* Custom node library （自定义节点） domain: definitions, review
 * of external definitions, the embedded studio form state, and
 * instantiating type=custom nodes. Shared via the canvas store
 * (store.custom) so NodeLibraryPanel (counts, category cards),
 * CustomNodePanel (studio) and Canvas (import/exit-subgraph)
 * use one instance. Definitions live server-side (GET/POST/PUT/
 * DELETE /api/custom-nodes, dataDir/custom-nodes.json); demo
 * mode mirrors them in localStorage. Adding one instantiates a
 * type=custom node with the definition snapshot pinned in
 * config, so later edits to the library entry never change
 * nodes already on the canvas.
 * ctx: {store, props, emit, buildRecipe}. */
import {computed,reactive,ref,watch} from 'vue'
import {PORT_COLOR,CUSTOM_NODE_COLOR} from '../lib.js'
import {api,apiRaw} from '../api.js'
import {STORAGE_KEYS,storageGet,storageSetJSON} from '../storage.js'
import {clone} from '../canvasStore.js'
import {collectCustomDefs,downloadJSON} from '../recipeCodec.js'
import {t} from '../i18n.js'

export function useCustomNodes({store,props,emit,buildRecipe}){
 const panels=store.panels
 const customDefs=ref([]),customBusy=ref(false),customErr=ref('')
 const customEditId=ref('')
 /* Embedded custom-node studio: list on top, form below, always
    visible. Selecting a definition fills the form; selecting it
    again (or none) means a new definition. No separate 新增 step. */
 const PORT_KINDS=Object.keys(PORT_COLOR)
 const blankCustomForm=()=>({name:'',description:'',category:'custom',icon:'',
  color:CUSTOM_NODE_COLOR,kind:'prompt',prompt:'',role:'researcher',
  language:'python',code:'',method:'GET',url:'',body:'',
  workflow:null,workflowName:'',timeout_ms:0,retries:0,
  inputs:[{name:'text',label:t('输入文本'),kind:'text',type:'text',required:true,default:'',description:''}],
  outputs:[{name:'result',label:t('结果'),kind:'text'}],params:[]})
 const customForm=ref(blankCustomForm())
 function customDemoStore(){
  const raw=storageGet(STORAGE_KEYS.customNodesDemo)
  if(raw===null){
   const seed=[{id:'demo-summarize',name:'示例 · 一句话总结',description:'把输入文本总结成一句话',
    color:'#00897b' /* stored demo def: hex data, mirrors --node-custom */,inputs:[{name:'text',label:'输入文本',type:'text',required:true}],
    outputs:[{name:'summary',label:'总结'}],created_by:'user',version:1,hash:'',
    execution:{kind:'prompt',role:'writer',prompt:'用一句话总结下面的文本，只输出总结本身：\n{{text}}'}}]
   storageSetJSON(STORAGE_KEYS.customNodesDemo,seed)
   return seed}
  try{const v=JSON.parse(raw);return Array.isArray(v)?v:[]}catch(_){return[]}}
 function customDemoWrite(list){storageSetJSON(STORAGE_KEYS.customNodesDemo,list)}
 async function loadCustomDefs(){
  customBusy.value=true;customErr.value=''
  try{
   if(props.demo){customDefs.value=customDemoStore();return}
   const r=await api('/api/custom-nodes')
   if(!r.ok)throw new Error(r.error?.message||t('加载失败 {0}',r.status))
   customDefs.value=r.data.custom_nodes||[]
  }catch(e){customErr.value=e.message}finally{customBusy.value=false}}
 watch(()=>panels.isOpen('picker'),v=>{if(v)loadCustomDefs()})
 /* Own definitions are ordinary nodes (no approval). Only external
    ones (agent-registered / file / workflow imported) need one
    review of the exact hash before they can be added or run. */
 const customNeedsReview=def=>['agent','import'].includes(def.created_by)&&def.approved_hash!==def.hash
 const customPendingDefs=computed(()=>customDefs.value.filter(customNeedsReview))
 const customViewId=ref('')
 async function approveCustomDef(def){
  customBusy.value=true;customErr.value=''
  try{
   if(props.demo){const list=customDemoStore();const d=list.find(x=>x.id===def.id)
    if(d){d.approved_hash=d.hash||'demo'}customDemoWrite(list);customDefs.value=list}
   else{const r=await api('/api/custom-nodes/'+encodeURIComponent(def.id)+'/approve',{method:'POST'})
    if(!r.ok)throw new Error(r.error?.message||t('审核失败 {0}',r.status))
    await loadCustomDefs()}
   /* clear the red frame on canvas nodes waiting for this review */
   if(props.nodes.some(n=>n.customPending&&n.preset===def.id))
    emit('update:nodes',props.nodes.map(n=>n.preset===def.id?{...n,customPending:false}:n))
   emit('toast',t('已通过审核「{0}」，可以正常使用',def.name))
  }catch(e){customErr.value=e.message}finally{customBusy.value=false}}
 function addCustomNode(def){
  if(customNeedsReview(def)){emit('toast',t('「{0}」是外部导入的自定义节点，先在待审核列表里看过定义并通过',def.name));return}
  const id='n'+Date.now().toString(36)
  const inputs={},params={}
  for(const f of def.inputs||[])inputs[f.name||f]=f.default??''
  for(const f of def.params||[])params[f.name]=f.default??(f.type==='boolean'?false:'')
  panels.close('picker',()=>{store.tab='params';panels.open('cap')})
  emit('update:nodes',[...props.nodes,{id,type:'custom',name:def.name,
   x:120+Math.random()*260,y:120+Math.random()*220,status:'queued',
   objective:def.description||def.name,preset:def.id,
   outputs:(def.outputs||[]).map(o=>o.name||o),
   config:{custom_node_id:def.id,custom_hash:def.hash||'',
    custom_definition:clone(def),inputs,params},
   exposed:true,meta:''}])
  emit('select',id)}
 function selectCustomDef(def){
  if(!def||customEditId.value===def.id){customEditId.value='';customForm.value=blankCustomForm();return}
  customEditId.value=def.id
  const ex=def.execution||{}
  customForm.value={name:def.name,description:def.description||'',
   category:def.category||'custom',icon:def.icon||'',color:def.color||CUSTOM_NODE_COLOR,
   kind:ex.kind||'prompt',prompt:ex.prompt||'',role:ex.role||'researcher',
   language:ex.language||'python',code:ex.code||'',method:ex.method||'GET',
   url:ex.url||'',body:ex.body||'',workflow:clone(ex.workflow||null),
   workflowName:ex.workflow?.name||'',timeout_ms:def.timeout_ms||0,retries:def.retries||0,
   inputs:(def.inputs||[]).map(f=>typeof f==='string'
    ?{name:f,label:f,kind:'text',type:'text',required:false,default:'',description:''}
    :{name:f.name,label:f.label||'',kind:f.kind||'text',type:f.type||'text',
      required:!!f.required,default:f.default??'',description:f.description||''}),
   outputs:(def.outputs||[]).map(o=>typeof o==='string'
    ?{name:o,label:o,kind:'text'}:{name:o.name,label:o.label||'',kind:o.kind||'text'}),
   params:clone(def.params||[])}
  customErr.value=''}
 function addPortRow(which){customForm.value[which].push(which==='inputs'
  ?{name:'',label:'',kind:'text',type:'text',required:false,default:'',description:''}
  :{name:'',label:'',kind:'text'})}
 function addParamRow(){customForm.value.params.push(
  {name:'',label:'',type:'text',required:false,default:'',description:'',options:[]})}
 /* Package source: an existing saved workflow, or the current
    canvas. The whole workflow (plus its custom definitions) is
    embedded; outside only ports + params show. */
 async function packageFromRecipe(id){
  if(!id)return
  customBusy.value=true;customErr.value=''
  try{const res=await store.recipes.call('GET','/api/recipes/'+encodeURIComponent(id))
   const pv=res.data?.recipe?.preview
   if(!res.ok||!pv)throw new Error(res.err||t('配方内容缺失'))
   customForm.value.workflow={name:pv.name||res.data.recipe.name,nodes:clone(pv.nodes||[]),
    edges:clone(pv.edges||[]),params:clone(pv.params||[]),
    custom_nodes:clone(pv.custom_nodes||collectCustomDefs(pv.nodes||[]))}
   customForm.value.workflowName=customForm.value.workflow.name
   if(!customForm.value.name)customForm.value.name=customForm.value.workflowName
   if(pv.params?.length&&!customForm.value.params.length)
    customForm.value.params=clone(pv.params)
   emit('toast',t('已打包工作流「{0}」（{1} 节点），保存后即成 package 节点',customForm.value.workflowName,pv.nodes.length))
  }catch(e){customErr.value=t('打包失败：{0}',e.message)}finally{customBusy.value=false}}
 function packageFromCanvas(){
  if(!props.nodes.length)return emit('toast',t('画布为空，先搭一个工作流再打包'))
  const r=buildRecipe(customForm.value.name||'package')
  customForm.value.workflow={name:r.name,nodes:r.nodes,edges:r.edges,
   params:r.params||[],custom_nodes:r.custom_nodes||[]}
  customForm.value.workflowName=r.name+t('（当前画布）')
  if(r.params?.length&&!customForm.value.params.length)customForm.value.params=clone(r.params)
  emit('toast',t('已打包当前画布（{0} 节点）',r.nodes.length))}
 async function saveCustomDef(){
  const f=customForm.value
  const execution={kind:f.kind}
  if(f.kind==='prompt'||f.kind==='agent'||f.kind==='template'){
   execution.prompt=f.prompt;if(f.kind!=='template')execution.role=f.role}
  if(f.kind==='code'){execution.language=f.language;execution.code=f.code}
  if(f.kind==='http'){execution.method=f.method;execution.url=f.url;execution.body=f.body}
  if(f.kind==='subgraph'){
   if(!f.workflow?.nodes?.length){customErr.value=t('package 节点先选一个已有工作流打包，或打包当前画布');return}
   execution.workflow=clone(f.workflow)}
  const cleanPorts=rows=>rows.filter(r=>r.name.trim()).map(r=>({...r,name:r.name.trim()}))
  const def={name:f.name.trim(),description:f.description.trim(),created_by:'user',
   category:f.category,icon:f.icon.trim(),color:f.color,
   timeout_ms:+f.timeout_ms||0,retries:+f.retries||0,
   inputs:cleanPorts(f.inputs),outputs:cleanPorts(f.outputs),
   params:f.params.filter(r=>r.name.trim()).map(r=>({...r,name:r.name.trim(),
    options:r.type==='select'?(Array.isArray(r.options)?r.options:
     String(r.options||'').split(/[,，、\n]/).map(x=>x.trim()).filter(Boolean)):undefined})),
   execution}
  if(!def.name){customErr.value=t('名称不能为空');return}
  if(!def.outputs.length){customErr.value=t('至少声明 1 个输出端口');return}
  customBusy.value=true;customErr.value=''
  try{
   if(props.demo){
    const list=customDemoStore()
    if(customEditId.value){const i=list.findIndex(d=>d.id===customEditId.value)
     if(i>=0)list[i]={...list[i],...def,version:(list[i].version||1)+1}}
    else list.unshift({id:'demo-'+Date.now().toString(36),version:1,hash:'',...def})
    customDemoWrite(list);customDefs.value=list
   }else{
    const r=customEditId.value
     ?await api('/api/custom-nodes/'+encodeURIComponent(customEditId.value),
       {method:'PUT',body:JSON.stringify(def)})
     :await api('/api/custom-nodes',{method:'POST',body:JSON.stringify(def)})
    if(!r.ok)throw new Error(r.error?.message||t('保存失败 {0}',r.status))
    await loadCustomDefs()
    const saved=customDefs.value.find(d=>d.name===def.name)
    if(saved)customEditId.value=saved.id
   }
   emit('toast',t(customEditId.value?'自定义节点已保存（画布上已拖入的节点仍用旧快照）':'自定义节点已注册，直接可用'))
  }catch(e){customErr.value=e.message}finally{customBusy.value=false}}
 async function deleteCustomDef(def){
  if(!confirm(t('从节点库删除自定义节点「{0}」？画布上已拖入的节点带快照，不受影响。',def.name)))return
  customBusy.value=true;customErr.value=''
  try{
   if(props.demo){const list=customDemoStore().filter(d=>d.id!==def.id)
    customDemoWrite(list);customDefs.value=list}
   else{const r=await api('/api/custom-nodes/'+encodeURIComponent(def.id),{method:'DELETE'})
    if(!r.ok)throw new Error(r.error?.message||t('删除失败 {0}',r.status))
    await loadCustomDefs()}
   emit('toast',t('已删除自定义节点「{0}」',def.name))
  }catch(e){customErr.value=e.message}finally{customBusy.value=false}}
 async function exportCustomDefs(def){
  try{
   if(props.demo){downloadJSON(def?def.id+'.json':'custom-nodes.json',
     {custom_nodes:def?[def]:customDefs.value});return}
   if(!def){const r=await apiRaw('/api/custom-nodes/export?format=zip',{notify:false,timeoutMs:0})
    if(!r.ok)throw new Error(t('导出失败 {0}',r.status))
    const a=document.createElement('a');a.href=URL.createObjectURL(await r.blob())
    a.download='lever-custom-nodes.zip';a.click()
    emit('toast',t('自定义节点已导出 zip（导入方需审核一次）'));return}
   const r=await api('/api/custom-nodes/export?id='+encodeURIComponent(def.id))
   if(!r.ok)throw new Error(r.error?.message||t('导出失败 {0}',r.status))
   downloadJSON(def.id+'.json',{custom_nodes:r.data.custom_nodes})
   emit('toast',t('自定义节点已导出 JSON'))
  }catch(e){customErr.value=e.message}}
 async function importCustomDefs(ev){
  const file=ev.target.files?.[0];ev.target.value=''
  if(!file)return
  customBusy.value=true;customErr.value=''
  try{
   const isZip=/\.zip$/i.test(file.name)||file.type==='application/zip'
   if(props.demo){
    if(isZip)throw new Error(t('演示模式不支持 zip 导入'))
    const parsed=JSON.parse(await file.text())
    const list=Array.isArray(parsed)?parsed:(parsed.custom_nodes||[parsed])
    const cur=customDemoStore()
    for(const d of list)if(d&&d.name&&!cur.some(x=>x.id===d.id))
     cur.unshift({...d,created_by:'import',approved_hash:''})
    customDemoWrite(cur);customDefs.value=cur
    emit('toast',t('已导入 {0} 个自定义节点，待审核（演示）',list.length))
   }else{
    let r
    if(isZip){const fd=new FormData();fd.append('file',file)
     r=await api('/api/custom-nodes/import',{method:'POST',body:fd,notify:false,timeoutMs:0})}
    else{const parsed=JSON.parse(await file.text())
     r=await api('/api/custom-nodes/import',{method:'POST',timeoutMs:0,body:JSON.stringify(parsed)})}
    if(!r.ok)throw new Error(r.error?.message||t('导入失败 {0}',r.status))
    await loadCustomDefs()
    const errs=(r.data.results||[]).filter(x=>x.status==='error'||x.status==='skipped').length
    emit('toast',t('已导入 {0} 个自定义节点',r.data.imported)+
     (r.data.pending_review?t('，{0} 个待审核（看过定义再通过）',r.data.pending_review):'')+
     (errs?t('，{0} 项跳过/失败',errs):''))
   }
  }catch(e){customErr.value=t('导入失败：{0}',e.message)}finally{customBusy.value=false}}
 /* Workflow import: bundled custom definitions register as pending
    review (exact-hash duplicates skip re-review); canvas nodes using
    a still-pending definition get the red frame until approved. */
 async function registerPreviewCustomNodes(p){
  const defs=p?.custom_nodes||[]
  if(!defs.length||props.demo)return []
  try{const r=await api('/api/custom-nodes/import',{method:'POST',timeoutMs:0,
    body:JSON.stringify({custom_nodes:defs})})
   if(!r.ok)return[]
   const pending=new Set((r.data.results||[])
    .filter(x=>x.status==='pending_review'||x.status==='existing_pending').map(x=>x.id))
   if(pending.size){
    emit('update:nodes',props.nodes.map(n=>n.type==='custom'&&pending.has(n.preset)
     ?{...n,customPending:true}:n))
    emit('toast',t('工作流带了 {0} 个外部自定义节点，已红框标出，审核通过后可运行（节点库→自定义节点）',pending.size))}
   loadCustomDefs()
   return r.data.results||[]
  }catch(e){return[]}}

 return reactive({
  defs:customDefs,busy:customBusy,err:customErr,editId:customEditId,
  form:customForm,viewId:customViewId,pendingDefs:customPendingDefs,
  portKinds:PORT_KINDS,needsReview:customNeedsReview,
  load:loadCustomDefs,approve:approveCustomDef,add:addCustomNode,
  select:selectCustomDef,addPortRow,addParamRow,
  packageFromRecipe,packageFromCanvas,save:saveCustomDef,
  remove:deleteCustomDef,exportDefs:exportCustomDefs,
  importDefs:importCustomDefs,registerPreviewCustomNodes,
 })}
