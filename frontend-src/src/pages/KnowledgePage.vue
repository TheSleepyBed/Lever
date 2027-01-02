<!-- Knowledge base / Wiki page: search, document import, wiki entries and candidates. -->
<script setup>
import {computed,reactive,ref} from 'vue'
import {api} from '../api.js'
import {t} from '../i18n.js'
import {renderMd} from '../markdown.js'
import {useAppStore} from '../store.js'
const {S,toast,applyKnowledge}=useAppStore()
async function refreshKnowledge(){if(S.demo)return
 const r=await api('/api/knowledge');if(r.ok)applyKnowledge(r.data)}
const tagList=t=>Array.isArray(t)?t:(t?String(t).split(/[,，]/).map(x=>x.trim()).filter(Boolean):[])
const splitTags=s=>String(s||'').split(/[,，]/).map(x=>x.trim()).filter(Boolean)
const chunkCount=d=>Array.isArray(d.chunks)?d.chunks.length:(d.chunks??d.chunk_count??d.chunks_count??'—')
const kbQ=ref(''),kbHits=ref([]),kbSearching=ref(false)
const kbImport=reactive({title:'',source:'',category:'',tags:'',content:'',content_base64:'',fileName:''})
const wikiForm=reactive({id:'',title:'',category:'',tags:'',content:''})
const wikiCat=ref(''),wikiTag=ref('')
const wikiCats=computed(()=>[...new Set(S.kbWiki.map(w=>w.category).filter(Boolean))])
const wikiTags=computed(()=>[...new Set(S.kbWiki.flatMap(w=>tagList(w.tags)))])
const wikiShown=computed(()=>S.kbWiki.filter(w=>
 (!wikiCat.value||w.category===wikiCat.value)&&(!wikiTag.value||tagList(w.tags).includes(wikiTag.value))))
async function kbFile(ev){const f=ev.target.files[0];if(!f)return
 kbImport.fileName=f.name;kbImport.source=f.name
 if(!kbImport.title)kbImport.title=f.name.replace(/\.[^.]+$/,'')
 if(/\.pdf$/i.test(f.name)){const buf=new Uint8Array(await f.arrayBuffer());let bin=''
  for(let i=0;i<buf.length;i+=0x8000)bin+=String.fromCharCode(...buf.subarray(i,i+0x8000))
  kbImport.content_base64=btoa(bin);kbImport.content=''}
 else{kbImport.content=await f.text();kbImport.content_base64=''}
 toast(t('已读取文件 {0}',f.name))}
async function kbDoImport(){
 if(!kbImport.title.trim())return toast(t('先填标题'))
 if(!kbImport.content.trim()&&!kbImport.content_base64)return toast(t('粘贴文本或选择 txt/md/pdf 文件'))
 const payload={title:kbImport.title.trim(),source:kbImport.source||kbImport.fileName||'手动导入',
  category:kbImport.category.trim(),tags:splitTags(kbImport.tags)}
 if(kbImport.content_base64)payload.content_base64=kbImport.content_base64
 else payload.content=kbImport.content
 if(S.demo){S.kbDocs.unshift({id:'kb'+Date.now().toString(36),...payload,
   chunks:Math.max(1,Math.ceil((payload.content||'').length/500)),content:payload.content||''})
  toast(t('已导入（演示）'))}
 else{const r=await api('/api/knowledge/import',{method:'POST',timeoutMs:0,body:JSON.stringify(payload)})
  if(!r.ok)return toast(r.error?.message||t('导入失败'))
  toast(t('已导入并切块'));await refreshKnowledge()}
 Object.assign(kbImport,{title:'',source:'',category:'',tags:'',content:'',content_base64:'',fileName:''})}
async function kbDelDoc(d){if(!confirm(t('删除文档「{0}」及其全部块？',d.title)))return
 if(S.demo){S.kbDocs=S.kbDocs.filter(x=>x.id!==d.id);return toast(t('已删除（演示）'))}
 const r=await api('/api/knowledge/'+encodeURIComponent(d.id),{method:'DELETE'})
 toast(r.ok?t('已删除'):(r.error?.message||t('删除失败')));if(r.ok)refreshKnowledge()}
async function kbSearch(){const q=kbQ.value.trim();if(!q)return kbHits.value=[]
 kbSearching.value=true
 try{
  if(S.demo){const pool=[...S.kbDocs.map(d=>({doc_id:d.id,title:d.title,source:d.source,chunk:0,text:d.content||''})),
    ...S.kbWiki.map(w=>({doc_id:w.id,title:w.title,source:'Wiki',chunk:0,text:w.content||''}))]
   kbHits.value=pool.filter(h=>(h.title+h.text).includes(q))
    .map(h=>({...h,score:1,text:h.text.slice(0,220)}))}
  else{const r=await api('/api/knowledge/search?q='+encodeURIComponent(q)+'&top_k=10')
   kbHits.value=r.ok?(r.data?.hits||[]):[]
   if(!r.ok)toast(r.error?.message||t('搜索失败'))}
 }finally{kbSearching.value=false}}
function wikiEdit(w){Object.assign(wikiForm,{id:w.id,title:w.title||'',category:w.category||'',
 tags:tagList(w.tags).join(','),content:w.content||''})}
function wikiReset(){Object.assign(wikiForm,{id:'',title:'',category:'',tags:'',content:''})}
async function wikiSave(){if(!wikiForm.title.trim())return toast(t('先填 Wiki 标题'))
 const payload={title:wikiForm.title.trim(),category:wikiForm.category.trim(),
  tags:splitTags(wikiForm.tags),content:wikiForm.content}
 if(S.demo){if(wikiForm.id){const w=S.kbWiki.find(x=>x.id===wikiForm.id);if(w)Object.assign(w,payload)}
  else S.kbWiki.unshift({id:'w'+Date.now().toString(36),...payload})
  toast(t('已保存（演示）'));return wikiReset()}
 const r=wikiForm.id
  ?await api('/api/wiki/'+encodeURIComponent(wikiForm.id),{method:'PUT',body:JSON.stringify(payload)})
  :await api('/api/wiki',{method:'POST',body:JSON.stringify(payload)})
 toast(r.ok?t('已保存'):(r.error?.message||t('保存失败')))
 if(r.ok){wikiReset();refreshKnowledge()}}
async function wikiDel(w){if(!confirm(t('删除 Wiki 条目「{0}」？',w.title)))return
 if(S.demo){S.kbWiki=S.kbWiki.filter(x=>x.id!==w.id);return toast(t('已删除（演示）'))}
 const r=await api('/api/wiki/'+encodeURIComponent(w.id),{method:'DELETE'})
 toast(r.ok?t('已删除'):(r.error?.message||t('删除失败')));if(r.ok)refreshKnowledge()}
async function kbCandDecide(c,ok){
 if(S.demo){S.kbCandidates=S.kbCandidates.filter(x=>x.id!==c.id)
  if(ok)S.kbWiki.unshift({id:'w'+Date.now().toString(36),title:c.title,category:c.category||'',
   tags:tagList(c.tags),content:c.content||''})
  return toast(t(ok?'已确认写入 Wiki（演示）':'已丢弃（演示）'))}
 const r=await api(`/api/wiki/candidates/${encodeURIComponent(c.id)}/${ok?'confirm':'reject'}`,
  {method:'POST',body:'{}'})
 toast(r.ok?t(ok?'已确认写入 Wiki':'已丢弃'):(r.error?.message||t('操作失败')))
 if(r.ok)refreshKnowledge()}
</script>
<template>
<div>
 <div class="card u-mb-14"><h3>{{t('全文搜索')}}</h3>
  <div class="row"><input class="inp u-flex-1" v-model="kbQ"
    :placeholder="t('搜文档块与 Wiki 条目…')" @keyup.enter="kbSearch">
   <button class="btn primary" :disabled="kbSearching" @click="kbSearch">{{t(kbSearching?'搜索中…':'搜索')}}</button></div>
  <div class="u-rowline-10" v-for="(h,i) in kbHits" :key="i">
   <div class="row"><b>{{h.title}}</b><span class="chip">{{h.source||'—'}}</span>
    <span class="muted small num">{{t('块')}} {{h.chunk??'—'}}<span v-if="h.score!=null"> · {{t('分')}} {{(+h.score).toFixed(3)}}</span></span></div>
   <div class="small md u-m-6-0-0" v-html="renderMd(h.text)"></div></div>
  <p v-if="kbQ&&!kbHits.length&&!kbSearching" class="muted small">{{t('无命中（或尚未搜索）。')}}</p></div>
 <div class="u-mb-14">
  <div class="card"><h3>{{t('导入文档')}}</h3>
   <div class="field"><label>{{t('标题')}}</label><input class="inp" v-model="kbImport.title" :placeholder="t('文档标题')"></div>
   <div class="row">
    <div class="field u-flex-1"><label>{{t('分类')}}</label><input class="inp" v-model="kbImport.category" :placeholder="t('如 产品 / 运维')"></div>
    <div class="field u-flex-1"><label>{{t('标签（逗号分隔）')}}</label><input class="inp" v-model="kbImport.tags" :placeholder="t('手册,入门')"></div>
    <div class="field u-flex-1"><label>{{t('来源')}}</label><input class="inp" v-model="kbImport.source" :placeholder="t('文件名 / URL / 手动')"></div>
   </div>
   <div class="field"><label>{{t('文件（txt / md / pdf）')}}</label>
    <input class="inp" type="file" accept=".txt,.md,.pdf,text/plain,text/markdown,application/pdf" @change="kbFile">
    <p v-if="kbImport.fileName" class="muted small">{{t('已选')}} {{kbImport.fileName}}{{t(kbImport.content_base64?'（PDF 将以 base64 上传，后端提取文本）':'（文本已读入下方，可编辑）')}}</p></div>
   <div class="field"><label>{{t('或粘贴文本')}}</label>
    <textarea class="inp" rows="6" v-model="kbImport.content" :placeholder="t('粘贴要入库的文本，导入后自动切块…')"></textarea></div>
   <button class="btn primary" @click="kbDoImport">{{t('导入并切块')}}</button></div>
  <div class="card"><h3>{{t('候选区（确认才写入 Wiki）')}}</h3>
   <div class="u-rowline-10" v-for="c in S.kbCandidates" :key="c.id">
    <div class="row"><b class="u-flex-1">{{c.title}}</b>
     <span v-if="c.category" class="chip info">{{c.category}}</span>
     <span v-for="tag in tagList(c.tags)" :key="tag" class="chip">{{tag}}</span></div>
    <div v-if="c.source" class="muted small">{{t('来源：')}}{{t(c.source)}}</div>
    <p class="small u-pre-wrap">{{c.content}}</p>
    <div class="row"><button class="btn sm primary" @click="kbCandDecide(c,true)">{{t('确认写入')}}</button>
     <button class="btn sm" @click="kbCandDecide(c,false)">{{t('丢弃')}}</button></div></div>
   <p v-if="!S.kbCandidates.length" class="muted small">{{t('暂无候选。对话/任务沉淀出的条目会先到这里，你确认后才进 Wiki。')}}</p></div>
 </div>
 <div class="card u-mb-14"><h3>{{t('文档库（{0}）',S.kbDocs.length)}}</h3>
  <div v-for="d in S.kbDocs" :key="d.id" class="row u-rowline-10">
   <div class="u-flex-1 u-minw-200"><b>{{d.title}}</b>
    <div class="muted small">{{t('来源：')}}{{t(d.source||'—')}}<span v-if="d.category"> · {{d.category}}</span></div></div>
   <span v-for="tag in tagList(d.tags)" :key="tag" class="chip">{{tag}}</span>
   <span class="chip num">{{chunkCount(d)}} {{t('块')}}</span>
   <button class="btn sm" @click="kbDelDoc(d)">{{t('删除')}}</button></div>
  <p v-if="!S.kbDocs.length" class="muted small">{{t('还没有文档，在上方导入 txt/md/pdf 或粘贴文本。')}}</p></div>
 <div class="card u-mb-14"><h3>{{t(wikiForm.id?'编辑 Wiki 条目':'新建 Wiki 条目')}}</h3>
  <div class="row">
   <div class="field u-flex-2"><label>{{t('标题')}}</label><input class="inp" v-model="wikiForm.title"></div>
   <div class="field u-flex-1"><label>{{t('分类')}}</label><input class="inp" v-model="wikiForm.category"></div>
   <div class="field u-flex-1"><label>{{t('标签（逗号分隔）')}}</label><input class="inp" v-model="wikiForm.tags"></div>
  </div>
  <div class="field"><label>{{t('内容')}}</label><textarea class="inp" rows="5" v-model="wikiForm.content"></textarea></div>
  <div class="row"><button class="btn primary" @click="wikiSave">{{t(wikiForm.id?'保存修改':'新建条目')}}</button>
   <button v-if="wikiForm.id" class="btn" @click="wikiReset">{{t('取消编辑')}}</button></div></div>
 <div class="row u-mb-14">
  <b>{{t('Wiki 条目（{0}/{1}）',wikiShown.length,S.kbWiki.length)}}</b><div class="u-flex-1"></div>
  <select class="inp u-w-170" v-model="wikiCat">
   <option value="">{{t('全部分类')}}</option><option v-for="c in wikiCats" :key="c" :value="c">{{c}}</option></select>
  <select class="inp u-w-170" v-model="wikiTag">
   <option value="">{{t('全部标签')}}</option><option v-for="tag in wikiTags" :key="tag" :value="tag">{{tag}}</option></select>
 </div>
 <div class="grid u-grid-autofit-340">
  <div v-for="w in wikiShown" :key="w.id" class="card">
   <div class="row"><b class="u-flex-1">{{w.title}}</b>
    <span v-if="w.category" class="chip info">{{w.category}}</span>
    <span v-for="tag in tagList(w.tags)" :key="tag" class="chip">{{tag}}</span></div>
   <p class="small u-pre-wrap">{{w.content}}</p>
   <div class="row"><button class="btn sm" @click="wikiEdit(w)">{{t('编辑')}}</button>
    <button class="btn sm" @click="wikiDel(w)">{{t('删除')}}</button></div></div>
 </div>
 <p v-if="!wikiShown.length" class="muted">{{t('没有符合筛选的 Wiki 条目。')}}</p>
</div>
</template>
