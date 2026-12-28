<!-- Per-node parameter form rendered from nodeSchema.js: every node
     type shows its own hand-picked fields (path picker, url/method,
     language, condition operator+argument, ...). Only llm/dispatch/
     skill/prompt have a prompt-like field. -->
<script setup>
import {computed,reactive,watch} from 'vue'
import {visibleFields,getFieldValue,setFieldValue,validateNodeParams,
 portsFor,parseKV,formatKV,normalizeNodeParams} from '../nodeSchema.js'
import {PORT_COLOR,portText} from '../lib.js'
import {t} from '../i18n.js'
const props=defineProps({node:Object,compact:Boolean})
const emit=defineEmits(['delete','enter-subgraph','export-subgraph','change'])
normalizeNodeParams(props.node)
watch(()=>props.node?.id,()=>{normalizeNodeParams(props.node);draftsClear()})
const fields=computed(()=>visibleFields(props.node))
const errors=computed(()=>validateNodeParams(props.node))
const ports=computed(()=>portsFor(props.node))
const gate=computed(()=>{const c=props.node.config||{}
 return c.branch||(Array.isArray(c.branches)?c.branches.join(' / '):'')})
/* Text drafts for structured fields (kv/list/tags/json): parsing on
   every keystroke would eat trailing newlines, so keep the raw text
   locally and write the parsed value into config. */
const drafts=reactive({})
function draftsClear(){for(const k of Object.keys(drafts))delete drafts[k]}
const isDraft=f=>['kv','kvlist','list','tags','json'].includes(f.kind)
function draftText(f){
 if(drafts[f.k]!==undefined)return drafts[f.k]
 const v=getFieldValue(props.node,f)
 if(f.kind==='kv')return formatKV(v,{colon:f.colon})
 if(f.kind==='kvlist')return formatKV(v,{listValues:true})
 if(f.kind==='list')return Array.isArray(v)?v.join('\n'):String(v||'')
 if(f.kind==='tags')return Array.isArray(v)?v.join(', '):String(v||'')
 if(f.kind==='json')return v&&Object.keys(v).length?JSON.stringify(v,null,1):''
 return ''}
function onDraft(f,text){
 drafts[f.k]=text
 let v
 if(f.kind==='kv')v=parseKV(text,{colon:f.colon,jsonValues:f.jsonValues})
 else if(f.kind==='kvlist')v=parseKV(text,{listValues:true})
 else if(f.kind==='list')v=text.split('\n').map(x=>x.trim()).filter(Boolean)
 else if(f.kind==='tags')v=text.split(/[,;，、\n]/).map(x=>x.trim()).filter(Boolean)
 else{try{v=text.trim()?JSON.parse(text):{}}catch(_){return} /* keep last good */
  if(!v||typeof v!=='object'||Array.isArray(v))return}
 setFieldValue(props.node,f,v);emit('change',props.node)}
function onValue(f,v){setFieldValue(props.node,f,v);if(!validateNodeParams(props.node).length)delete props.node.missingParams;emit('change',props.node)}
/* Path picker: the backend only accepts workspace-relative paths and
   there is no workspace browse API, so picking a local file fills its
   name and the user prefixes the workspace directory. */
function pickPath(f,ev){const file=ev.target.files?.[0];ev.target.value=''
 if(file)onValue(f,file.name)}
const isLoop=computed(()=>['loop','condition_loop'].includes(props.node.type))
</script>
<template>
<div class="nodeparams">
 <div v-if="!compact" class="field"><label>{{t('名称')}}</label>
  <input class="inp" v-model="node.name"></div>
 <div v-for="f in fields" :key="f.k+f.label" class="field">
  <label>{{f.label}}<span v-if="f.req" class="req"> *</span></label>
  <select v-if="f.kind==='select'" class="inp" :value="getFieldValue(node,f)"
   @change="onValue(f,$event.target.value)">
   <option v-for="[v,label] in f.options" :key="v" :value="v">{{label}}</option></select>
  <label v-else-if="f.kind==='switch'" class="row small switchrow">
   <span class="switch"><input type="checkbox" :checked="!!getFieldValue(node,f)"
    @change="onValue(f,$event.target.checked)"><i></i></span>
   <span class="muted">{{getFieldValue(node,f)?'开':'关'}}</span></label>
  <input v-else-if="f.kind==='number'" class="inp num" type="number"
   :min="f.min" :max="f.max" :step="f.step||1" :value="getFieldValue(node,f)"
   @input="onValue(f,$event.target.value===''?undefined:+$event.target.value)">
  <div v-else-if="f.kind==='path'" class="row pathrow">
   <input class="inp num" style="flex:1;min-width:0" :value="getFieldValue(node,f)||''"
    :placeholder="f.ph" @input="onValue(f,$event.target.value)">
   <label class="btn sm pathpick">{{t('选择…')}}
    <input type="file" hidden @change="pickPath(f,$event)"></label></div>
  <textarea v-else-if="isDraft(f)" class="inp" :class="{num:f.mono||f.kind!=='list'}"
   :rows="f.rows||3" :placeholder="f.ph" :value="draftText(f)"
   @input="onDraft(f,$event.target.value)"></textarea>
  <textarea v-else-if="f.kind==='textarea'" class="inp" :class="{num:f.mono}"
   :rows="f.rows||4" :placeholder="f.ph" :value="getFieldValue(node,f)||''"
   @input="onValue(f,$event.target.value)"></textarea>
  <input v-else class="inp" :class="{num:f.mono||f.kind==='url'}"
   :type="f.kind==='url'?'url':'text'" :placeholder="f.ph"
   :value="getFieldValue(node,f)||''" @input="onValue(f,$event.target.value)">
  <p v-if="f.help" class="muted small help">{{f.help}}</p>
 </div>
 <div v-if="isLoop" class="field"><label>{{t('子图')}}</label>
  <div class="row"><button class="btn sm" @click="emit('enter-subgraph',node)">进入子图编辑（双击节点也可）</button>
  <button class="btn sm" @click="emit('export-subgraph',node)">导出子图配方</button></div>
  <p class="muted small help">子图 {{node.config?.subgraph?.nodes?.length||0}} 个节点 · 每轮串行执行 · _iteration/_item 注入</p></div>
 <div v-if="!compact" class="ports">
  <span v-for="p in ports.inputs" :key="'i'+p.id" class="chip">
   <i class="pdot" :style="{background:PORT_COLOR[p.kind]}"></i>入 · {{portText(p)}}</span>
  <span v-for="p in ports.outputs" :key="'o'+p.id" class="chip">
   <i class="pdot" :style="{background:PORT_COLOR[p.kind]}"></i>出 · {{portText(p)}}</span>
  <span v-if="gate" class="chip warn">分支闸门：{{gate}} 才运行</span>
 </div>
 <p v-for="e in errors" :key="e" class="small err">{{e}}</p>
 <template v-if="!compact">
  <label class="row small" style="margin-top:10px">
   <span class="switch"><input type="checkbox" v-model="node.exposed"><i></i></span>
   在表单运行中暴露此节点参数</label>
  <div style="margin-top:14px"><button class="btn sm" @click="emit('delete',node)">删除节点</button></div>
 </template>
</div>
</template>
<style scoped>
.nodeparams .field{margin-bottom:12px}
.nodeparams label{display:block;font-size:12.5px;font-weight:650;margin-bottom:5px}
.nodeparams .req{color:var(--err,#c0392b)}
.nodeparams .help{margin:5px 0 0;line-height:1.45}
.nodeparams .switchrow{display:flex;align-items:center;gap:8px}
.nodeparams .pathrow{display:flex;gap:6px;align-items:center}
.nodeparams .pathpick{cursor:pointer;flex:none}
.nodeparams .ports{display:flex;flex-wrap:wrap;gap:6px;margin:4px 0 8px}
.nodeparams .pdot{width:8px;height:8px;border-radius:50%;display:inline-block;margin-right:5px}
.nodeparams .err{color:var(--err,#c0392b);margin:3px 0}
</style>
