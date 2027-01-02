<!-- Memory management page: entries + candidates awaiting confirmation. -->
<script setup>
import {reactive,ref} from 'vue'
import {api} from '../api.js'
import {t} from '../i18n.js'
import {useAppStore} from '../store.js'
const {S,toast,loadLive}=useAppStore()
/* memory */
const memQ=ref(''),memForm=reactive({key:'',value:''})
async function addMemory(){if(!memForm.key.trim())return
 const item={id:'m'+Date.now().toString(36),key:memForm.key,value:memForm.value,updated:'刚刚',source:'手动'}
 S.memory.unshift(item);memForm.key='';memForm.value=''
 if(!S.demo)await api('/api/memory',{method:'POST',body:JSON.stringify(item)})}
async function delMemory(m){S.memory=S.memory.filter(x=>x.id!==m.id)
 if(!S.demo){await api('/api/memory/'+encodeURIComponent(m.id),{method:'DELETE'});loadLive()}}
async function candDecide(c,ok){
 let r=await api(`/api/memory/candidates/${encodeURIComponent(c.id)}/${ok?'confirm':'reject'}`,
  {method:'POST',body:'{}'})
 if(!r.ok&&ok&&confirm(t('与旧记忆冲突，强制覆盖？')))
  r=await api(`/api/memory/candidates/${encodeURIComponent(c.id)}/confirm`,
   {method:'POST',body:JSON.stringify({force:true})})
 toast(r.ok?t('已处理'):(r.error?.message||t('失败')));loadLive()}
</script>
<template>
<div>
 <div class="card u-mb-14"><h3>{{t('新增记忆')}}</h3>
  <div class="row"><input class="inp u-flex-1" v-model="memForm.key" :placeholder="t('键')">
   <input class="inp u-flex-2" v-model="memForm.value" :placeholder="t('值')">
   <button class="btn primary" @click="addMemory">{{t('记住')}}</button></div></div>
 <div v-if="S.candidates.length" class="card u-mb-14"><h3>{{t('候选记忆（确认才写入）')}}</h3>
  <div v-for="c in S.candidates" :key="c.id" class="row u-rowline-8">
   <div class="u-flex-1"><b>{{c.key}}</b><div class="small">{{c.value}}</div></div>
   <button class="btn sm primary" @click="candDecide(c,true)">{{t('确认')}}</button>
   <button class="btn sm" @click="candDecide(c,false)">{{t('丢弃')}}</button></div></div>
 <input class="inp u-mb-14" v-model="memQ" :placeholder="t('搜索记忆…')">
 <div class="grid c2">
  <div v-for="m in S.memory.filter(m=>!memQ||(m.key+m.value).includes(memQ))" :key="m.id" class="card">
   <div class="row"><b class="u-flex-1">{{m.key}}</b><span class="muted small">{{t(m.updated)}} · {{t(m.source)}}</span></div>
   <p class="small">{{m.value}}</p>
   <button class="btn sm" @click="delMemory(m)">{{t('删除')}}</button></div>
 </div>
</div>
</template>
