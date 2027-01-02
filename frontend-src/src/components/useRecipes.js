/* Saved-recipe library domain: state + CRUD + save/export,
 * shared via the canvas store (store.recipes) so the dock,
 * RecipesPanel, CustomNodePanel (package source) and Canvas
 * import all talk to one instance instead of props/emits.
 * Registers the 'recipes' panel with the panel manager.
 * Backend: /api/recipes CRUD (see contract). Demo mode mirrors
 * it in localStorage, storing the same preview shape the
 * backend returns. currentRecipe remembers which library entry
 * the canvas came from (loaded / first saved / imported) so
 * Save overwrites it in place.
 * ctx: {store, props, emit, buildRecipe, applyPreview,
 *       stackLength, measureDock} — canvas-owned helpers. */
import {nextTick,reactive,ref,watch} from 'vue'
import {api,apiRaw} from '../api.js'
import {STORAGE_KEYS,storageGet,storageSetJSON} from '../storage.js'
import {clone} from '../canvasStore.js'
import {t} from '../i18n.js'

export function useRecipes({store,props,emit,buildRecipe,
 applyPreview,stackLength,measureDock}){
 const panels=store.panels
 const recipesOpen=ref(false)
 function exportCurrent(){
  if(stackLength())return emit('toast',t('先返回上层保存子图再导出当前画布'))
  const recipe=buildRecipe(currentRecipe.value?.name||'workflow')
  const a=document.createElement('a')
  a.href=URL.createObjectURL(new Blob([JSON.stringify(recipe,null,2)],{type:'application/json'}))
  a.download=(recipe.name||'workflow').replace(/[\\/:*?"<>|]/g,'_')+'.json';a.click();emit('toast',t('当前画布配方已导出'))}
 async function exportRecipe(){exportMode.value=true;exportSel.value=new Set()
  if(!recipesOpen.value)panels.open('recipes');else loadRecipes()
  emit('toast',t('勾选已保存工作流后点「导出所选 zip」，或导出当前画布'))}
 function toggleExportSel(id){const n=new Set(exportSel.value)
  n.has(id)?n.delete(id):n.add(id);exportSel.value=n}
 async function exportSelectedZip(){
  const ids=[...exportSel.value]
  if(!ids.length)return emit('toast',t('请先勾选要导出的工作流'))
  exportBusy.value=true
  try{
   if(props.demo){emit('toast',t('演示模式：已选 {0} 个（真机打包 zip）',ids.length));return}
   const r=await apiRaw('/api/recipes/export-zip',{method:'POST',notify:false,timeoutMs:0,
    headers:{'Content-Type':'application/json'},body:JSON.stringify({ids})})
   if(!r.ok)throw new Error('HTTP '+r.status)
   const blob=await r.blob(),a=document.createElement('a')
   a.href=URL.createObjectURL(blob);a.download='lever-workflows.zip';a.click()
   emit('toast',t('已导出 {0} 个工作流 zip',ids.length))
  }catch(e){emit('toast',t('导出失败：{0}',e.message))}
  finally{exportBusy.value=false}}
 /* ===== Saved-recipe library =====
    Backend: /api/recipes CRUD (see contract). Demo mode mirrors it in
    localStorage, storing the same preview shape the backend returns.
    currentRecipe remembers which library entry the canvas came from
    (loaded / first saved / imported) so Save overwrites it in place. */
 const recipes=ref([]),recipesBusy=ref(false),recipesErr=ref('')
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
 const panelEl=ref(null)
 function demoStore(){
  const raw=storageGet(STORAGE_KEYS.recipesDemo)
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
   storageSetJSON(STORAGE_KEYS.recipesDemo,seed)
   return seed}
  try{const v=JSON.parse(raw);return Array.isArray(v)?v:[]}catch(_){return[]}}
 function demoWrite(list){storageSetJSON(STORAGE_KEYS.recipesDemo,list)}
 const recipeMeta=r=>({id:r.id,name:r.name,
  node_count:r.node_count??r.preview?.nodes?.length??0,
  edge_count:r.edge_count??r.preview?.edges?.length??0,
  created_at:r.created_at,updated_at:r.updated_at})
 /* One entry point for both backends; returns {ok,data|err}. */
 async function recipesCall(method,path,body,signal){
  if(props.demo){
   const list=demoStore(),id=path.split('/')[3]
   const find=()=>list.find(r=>String(r.id)===String(id))
   if(method==='GET'&&!id)return{ok:true,data:{recipes:list.map(recipeMeta)}}
   if(method==='GET'){const r=find();return r?{ok:true,data:{recipe:{...recipeMeta(r),preview:clone(r.preview)}}}:{ok:false,err:t('配方不存在')}}
   if(method==='POST'&&!id){const now=Date.now()
    const r={id:'demo-'+now.toString(36),name:body.name,created_at:now,updated_at:now,
     preview:clone(body.recipe)}
    list.unshift(r);demoWrite(list);return{ok:true,data:{recipe:{...recipeMeta(r),preview:r.preview}}}}
   if(method==='POST'){const src=find();if(!src)return{ok:false,err:t('配方不存在')}
    const now=Date.now(),copy=clone(src)
    copy.id='demo-'+now.toString(36);copy.name=src.name+t(' 副本')
    copy.created_at=now;copy.updated_at=now
    if(copy.preview)copy.preview.name=copy.name
    list.unshift(copy);demoWrite(list);return{ok:true,data:{recipe:recipeMeta(copy)}}}
   const r=find();if(!r)return{ok:false,err:t('配方不存在')}
   if(method==='PATCH'){r.name=body.name;if(r.preview)r.preview.name=body.name}
   if(method==='PUT'){if(body.name)r.name=body.name;r.preview=clone(body.recipe)}
   if(method==='DELETE'){demoWrite(list.filter(x=>x!==r));return{ok:true,data:{}}}
   r.updated_at=Date.now();demoWrite(list);return{ok:true,data:{recipe:recipeMeta(r)}}}
  try{const r=await api(path,{method,body:body?JSON.stringify(body):undefined,signal})
   return r.ok&&r.data?.ok!==false?{ok:true,data:r.data}
    :{ok:false,err:r.error?.message||t('请求失败（{0}）',r.status)}}
  catch(e){return{ok:false,err:t('网络错误：{0}（后端可能已断开，恢复后重试）',e.message)}}}
 async function loadRecipes(){
  recipesBusy.value=true;recipesErr.value=''
  let r;try{r=await recipesCall('GET','/api/recipes')}finally{recipesBusy.value=false}
  if(r?.ok)recipes.value=(r.data.recipes||[]).map(recipeMeta)
  else recipesErr.value=typeof r.err==='string'?r.err:t('配方库载入失败')}
 function fmtWhen(ts){
  if(!ts)return''
  const d=new Date(ts);if(isNaN(d))return''
  const mins=Math.floor((Date.now()-d)/6e4)
  if(mins<1)return t('刚刚');if(mins<60)return t('{0} 分钟前',mins)
  if(mins<1440)return t('{0} 小时前',Math.floor(mins/60))
  if(mins<10080)return t('{0} 天前',Math.floor(mins/1440))
  return d.toLocaleDateString()}
 async function useRecipe(r){
  if(recipeBusyId.value)return
  recipeBusyId.value=r.id
  let res;try{res=await recipesCall('GET','/api/recipes/'+encodeURIComponent(r.id))}
  finally{recipeBusyId.value=null}
  const p=res.data?.recipe?.preview
  if(!res.ok||!p)return emit('toast',t('载入失败：{0}',res.err||t('配方内容缺失')))
  applyPreview(p)
  store.custom?.registerPreviewCustomNodes(p)
  currentRecipe.value={id:r.id,name:res.data.recipe.name||r.name}
  panels.close('recipes')
  emit('toast',t('已载入配方「{0}」（未运行）',currentRecipe.value.name))}
 function openMenu(r,ev){
  if(menuFor.value===r.id){menuFor.value=null;return}
  renameId.value=null;deleteId.value=null;menuFor.value=r.id
  const btn=ev.currentTarget.getBoundingClientRect()
  const panel=panelEl.value?.getBoundingClientRect()
  if(panel){const below=btn.bottom-panel.top+4
   menuPos.value={top:below+138>panel.height?Math.max(8,btn.top-panel.top-142):below}}}
 async function renameRecipe(r){
  const name=renameText.value.trim();if(!name)return emit('toast',t('名称不能为空'))
  recipeBusyId.value=r.id
  let res;try{res=await recipesCall('PATCH','/api/recipes/'+encodeURIComponent(r.id),{name})}
  finally{recipeBusyId.value=null}
  if(!res.ok)return emit('toast',t('改名失败：{0}',res.err))
  r.name=name;renameId.value=null
  if(currentRecipe.value?.id===r.id)currentRecipe.value.name=name
  emit('toast',t('已改名为「{0}」',name))}
 async function deleteRecipe(r){
  recipeBusyId.value=r.id
  let res;try{res=await recipesCall('DELETE','/api/recipes/'+encodeURIComponent(r.id))}
  finally{recipeBusyId.value=null}
  if(!res.ok)return emit('toast',t('删除失败：{0}',res.err))
  recipes.value=recipes.value.filter(x=>x.id!==r.id);deleteId.value=null;menuFor.value=null
  if(currentRecipe.value?.id===r.id)currentRecipe.value=null
  emit('toast',t('已删除配方「{0}」',r.name))}
 async function duplicateRecipe(r){
  menuFor.value=null;if(!r)return;recipeBusyId.value=r.id
  let res;try{res=await recipesCall('POST','/api/recipes/'+encodeURIComponent(r.id)+'/duplicate')}
  finally{recipeBusyId.value=null}
  if(!res.ok)return emit('toast',t('增加副本失败：{0}',res.err))
  if(res.data?.recipe)recipes.value.unshift(recipeMeta(res.data.recipe));else loadRecipes()
  emit('toast',t('已增加副本「{0}」',res.data?.recipe?.name||r.name+t(' 副本')))}
 /* Save icon: first save asks for a name, later saves overwrite the
    current library entry. */
 function onSaveClick(){
  if(!props.nodes.length)return emit('toast',t('画布为空，先添加节点再保存'))
  if(stackLength())return emit('toast',t('先返回上层保存子图再保存配方'))
  if(currentRecipe.value)saveCurrent()
  else{saveNameText.value=t('未命名配方');saveNameOpen.value=true
   nextTick(()=>document.getElementById('pa-save-name')?.select())}}
 async function saveCurrent(){
  if(saveBusy.value)return
  saveBusy.value=true
  const{name,id}=currentRecipe.value
  let res;try{res=await recipesCall('PUT','/api/recipes/'+encodeURIComponent(id),
   {name,recipe:buildRecipe(name)})}finally{saveBusy.value=false}
  if(!res.ok){
   if(/不存在|not found|404/i.test(String(res.err))){currentRecipe.value=null
    emit('toast',t('原配方已不在库中，请重新命名保存'));onSaveClick();return}
   return emit('toast',t('保存失败：{0}',res.err))}
  const i=recipes.value.findIndex(x=>x.id===id)
  if(i>=0&&res.data?.recipe)recipes.value[i]={...recipes.value[i],...recipeMeta(res.data.recipe)}
  emit('toast',t('已保存配方「{0}」',name))}
 async function confirmSaveName(){
  const name=saveNameText.value.trim();if(!name)return emit('toast',t('名称不能为空'))
  if(saveBusy.value)return
  saveBusy.value=true
  let res;try{res=await recipesCall('POST','/api/recipes',{name,recipe:buildRecipe(name)})}
  finally{saveBusy.value=false}
  if(!res.ok)return emit('toast',t('保存失败：{0}',res.err))
  const saved=res.data?.recipe
  currentRecipe.value={id:saved?.id,name:saved?.name||name}
  saveNameOpen.value=false
  if(saved)recipes.value.unshift(recipeMeta(saved))
  emit('toast',t('已保存配方「{0}」到配方库',currentRecipe.value.name))}

  /* Menu row actions (template used to inline these). */
  function startRename(r){renameId.value=menuFor.value
   renameText.value=recipes.value.find(x=>x.id===menuFor.value)?.name||''
   menuFor.value=null
   nextTick(()=>panelEl.value?.querySelector('.recipe-rename')?.select())}
  function startDelete(){deleteId.value=menuFor.value;menuFor.value=null}
  function cancelExport(){exportMode.value=false;exportSel.value=new Set()}
  /* Import paths (Canvas) register a just-saved library entry. */
  function noteSaved(saved){if(saved)recipes.value.unshift(recipeMeta(saved))}
  panels.register('recipes',{isOpen:()=>recipesOpen.value,
   setOpen:v=>recipesOpen.value=v,
   onOpen:()=>{nextTick(measureDock);loadRecipes()},
   onClose:()=>{menuFor.value=null}})
 return reactive({
  open:recipesOpen,list:recipes,busy:recipesBusy,err:recipesErr,
  exportMode,exportSel,exportBusy,currentRecipe,menuFor,menuPos,
  renameId,renameText,deleteId,busyId:recipeBusyId,saveBusy,
  saveNameOpen,saveNameText,panelEl,
  load:loadRecipes,use:useRecipe,openMenu,startRename,startDelete,
  rename:renameRecipe,remove:deleteRecipe,duplicate:duplicateRecipe,
  onSaveClick,confirmSaveName,exportCurrent,exportRecipe,
  toggleExportSel,exportSelectedZip,cancelExport,fmtWhen,
  call:recipesCall,meta:recipeMeta,noteSaved,
  toggle:()=>panels.toggle('recipes'),
 })}
