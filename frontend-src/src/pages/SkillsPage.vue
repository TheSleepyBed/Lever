<!-- Skills-MCP page: capability list, approval/hash lock, import preview modal. -->
<script setup>
import {computed,reactive} from 'vue'
import {api} from '../api.js'
import {t} from '../i18n.js'
import {useAppStore} from '../store.js'
const store=useAppStore()
const {S,toast,loadLive}=store
const {backupNow}=store.backupActions
/* skills */
const capState=s=>t(s.approval!=='已批准'?(s.approval==='已拒绝'?'已拒绝，不可用':'待审批，不可启用')
 :(s.manual_enabled??s.enabled)?(s.dsh_synced?'已启用 · dsh 已同步':'已启用 · 同步到 dsh 中'):'已批准 · 未启用（手动开关关闭）')
async function toggleSkill(s){const on=s.manual_enabled??s.enabled
 if(on&&s.approval!=='已批准'){s.manual_enabled=false;s.enabled=false
  return toast(t('未批准不能启用：先批准锁定哈希，再手动打开开关'))}
 if(S.demo){s.enabled=on;s.dsh_synced=on&&s.approval==='已批准'
  return toast(t(on?'已启用并同步到 dsh（演示）':'已关闭并从 dsh 移除（演示）'))}
 const r=await api(`/api/capabilities/${encodeURIComponent(s.id)}/toggle`,
  {method:'POST',body:JSON.stringify({enabled:on,kind:String(s.kind).toLowerCase()})})
 if(!r.ok){s.manual_enabled=!on;toast(r.error?.message||t('切换失败'))}
 else toast(t(on?'已启用，正在同步到 dsh':'已关闭，已从 dsh 移除'))
 loadLive()}
async function skillDecide(s,ok){
 if(S.demo){s.approval=ok?'已批准':'已拒绝';if(!ok){s.manual_enabled=false;s.enabled=false;s.dsh_synced=false}
  return toast(t(ok?'已批准锁定哈希，手动打开开关才启用（演示）':'已拒绝（演示）'))}
 const r=await api(`/api/capabilities/${encodeURIComponent(s.id)}/${ok?'approve':'reject'}`,
  {method:'POST',body:JSON.stringify({kind:String(s.kind).toLowerCase()})})
 toast(r.ok?t(ok?'已批准锁定哈希，手动打开开关才启用并同步 dsh':'已拒绝'):(r.error?.message||t('失败')));loadLive()}
async function capDelete(s){if(!confirm(t('删除 {0}？会同时从 dsh 移除。',s.name)))return
 if(S.demo){S.skills=S.skills.filter(x=>x.id!==s.id);return toast(t('已删除（演示）'))}
 const r=await api('/api/capabilities/'+encodeURIComponent(s.id),{method:'DELETE',
  body:JSON.stringify({kind:String(s.kind).toLowerCase()})})
 toast(r.ok?t('已删除并从 dsh 移除'):(r.error?.message||t('删除失败')));loadLive()}
/* capability import: file/paste -> preview -> confirm */
const capImport=reactive({open:false,kind:'skill',name:'',content:'',fileName:'',zipBase64:'',preview:null,err:'',busy:false})
const capPlaceholder=computed(()=>capImport.kind==='mcp'
 ?JSON.stringify({mcpServers:{'my-mcp':{command:'npx',args:['-y','pkg']}}})
 :t('---\nname: my-skill\ndescription: 做什么\npermissions: read_only\n---\n正文…'))
function capImportOpen(kind){Object.assign(capImport,{open:true,kind:kind||'skill',name:'',content:'',fileName:'',zipBase64:'',preview:null,err:''})}
async function capFile(ev){const f=ev.target.files[0];ev.target.value='';if(!f)return
 capImport.fileName=f.name;capImport.preview=null;capImport.zipBase64='';capImport.err='';capImport.busy=true
 try{await capReadFile(f)}catch(e){capImport.err=t('读取文件失败：{0}',e.message)}finally{capImport.busy=false}}
async function capReadFile(f){
 capImport.name=capImport.kind==='skill'?f.name.replace(/\.(md|json|txt|zip)$/i,'').replace(/^SKILL$/i,''):''
 const head=new Uint8Array(await f.slice(0,4).arrayBuffer())
 const isZip=/\.zip$/i.test(f.name)||(head[0]===0x50&&head[1]===0x4b&&head[2]===0x03&&head[3]===0x04)
 if(isZip){
  if(f.size>20*1024*1024){capImport.err=t('zip 包超过 20MB 上限');return}
  const buf=new Uint8Array(await f.arrayBuffer());let bin=''
  for(let i=0;i<buf.length;i+=32768)bin+=String.fromCharCode(...buf.subarray(i,i+32768))
  capImport.zipBase64=btoa(bin);capImport.content=''
  if(/mcp/i.test(f.name))capImport.kind='mcp'
  toast(t('已读取 zip 包 {0}，点预览解析（后端解包校验，不执行包内文件）',f.name));return}
 const raw=await f.arrayBuffer()
 try{capImport.content=new TextDecoder('utf-8',{fatal:true}).decode(raw)}
 catch{capImport.content=new TextDecoder('gbk').decode(raw)}
 if(/mcp/i.test(f.name)||capImport.content.includes('mcpServers'))capImport.kind='mcp'
 toast(t('已读取 {0}，点预览解析',f.name))}
function capPayload(){return{kind:capImport.kind,name:capImport.name,
 content:capImport.content,content_base64:capImport.zipBase64,
 filename:capImport.fileName,source:capImport.fileName||'手动导入'}}
async function capPreview(){
 if(!capImport.content.trim()&&!capImport.zipBase64)return capImport.err=t('先选择文件（含 .zip 包）或粘贴内容')
 capImport.err='';capImport.busy=true
 try{
  if(S.demo){capImport.preview={kind:capImport.kind,id:capImport.name||'demo-skill',
   name:capImport.name||'demo-skill',version:'1.0.0',hash:t('sha256:演示哈希（真机由后端计算）'),
   risk:'L1',perm:'read_only',warnings:[t('演示预览：真机由后端解析 frontmatter/JSON 并算哈希')],
   content_preview:capImport.zipBase64?t('zip 包 {0}（演示：真机由后端解包校验）',capImport.fileName):capImport.content.slice(0,600)};return}
  const r=await api('/api/capabilities/preview',{method:'POST',timeoutMs:0,body:JSON.stringify(capPayload())})
  if(r.ok)capImport.preview=r.data.preview
  else capImport.err=r.error?.message||t('预览失败')
 }finally{capImport.busy=false}}
async function capDoImport(){
 if(!capImport.preview)return toast(t('先预览，确认无误再导入'))
 capImport.busy=true
 try{
  if(S.demo){const pv=capImport.preview
   S.skills.unshift({id:pv.id,name:pv.name,kind:pv.kind==='mcp'?'MCP':'Skill',source:'导入（演示）',
    version:pv.version||'',hash:pv.hash,enabled:false,manual_enabled:false,dsh_synced:false,
    approval:'待审批',perm:pv.perm||'',risk:pv.risk,description:pv.description||''})
   capImport.open=false;return toast(t('已导入为待审批（演示）'))}
  const r=await api('/api/capabilities/import',{method:'POST',timeoutMs:0,body:JSON.stringify(capPayload())})
  if(r.ok){capImport.open=false;toast(t('已导入为待审批：批准锁定哈希后，手动打开开关才同步到 dsh'));loadLive()}
  else capImport.err=r.error?.message||t('导入失败')
 }finally{capImport.busy=false}}
</script>
<template>
<div>
 <div class="row u-mb-14">
  <button class="btn primary" @click="capImportOpen('skill')">{{t('导入 Skill')}}</button>
  <button class="btn primary" @click="capImportOpen('mcp')">{{t('导入 MCP')}}</button>
  <button class="btn" @click="backupNow('extensions-snapshot')">{{t('环境快照')}}</button>
  <span class="muted small">{{t('导入先预览 → 待审批 → 批准锁定哈希 → 手动打开开关启用并同步到 dsh；关闭开关即从 dsh 移除。')}}</span></div>
 <div v-if="S.dshSync" class="card u-mb-14">
  <div class="row"><b>{{t('dsh 同步')}}</b>
   <span class="chip" :class="S.dshSync.ok?'ok':'warn'">{{t(S.dshSync.ok?'已同步':'未完全同步')}}</span>
   <span class="muted small">MCP：{{(S.dshSync.mcp||[]).join('、')||t('无')}} · Skill：{{(S.dshSync.skills||[]).join('、')||t('无')}}</span></div>
  <p class="muted small u-m-6-0-0">{{S.dshSync.note}}</p></div>
 <div class="skill-list">
  <div v-for="s in S.skills" :key="s.kind+s.id" class="card skill-row">
   <div class="row"><b class="skill-name">{{s.name}}</b>
    <span class="muted small">{{s.kind}}<span v-if="s.generated"> · {{t('模型生成')}}</span></span>
    <span class="chip" :class="s.approval==='已批准'?'ok':s.approval==='已拒绝'?'err':'warn'">{{t(s.approval)}}</span>
    <div class="u-flex-1"></div>
    <label class="row small u-gap-6">{{t((s.manual_enabled??s.enabled)?'启用':'关闭')}}
     <span class="switch"><input type="checkbox" :checked="s.manual_enabled??s.enabled"
      @change="s.manual_enabled=$event.target.checked;toggleSkill(s)"><i></i></span></label></div>
   <div class="muted small skill-ellipsis" :title="(s.version||'—')+' · '+(s.source||'—')">{{s.version||'—'}} · {{t(s.source||'—')}}</div>
   <p v-if="s.description" class="small">{{s.description}}</p>
   <div class="small">{{t('权限：')}}{{t(s.perm||'—')}}<span v-if="s.risk"> · {{t('风险')}} {{s.risk}}</span></div>
   <div v-if="s.command" class="small num skill-ellipsis"
    :title="t('命令：')+s.command+' '+(s.args||[]).join(' ')">{{t('命令：')}}{{s.command}} {{(s.args||[]).join(' ')}}</div>
   <div class="small num muted skill-ellipsis" :title="s.hash">{{s.hash}}</div>
   <div class="row u-mt-8">
    <span class="small" :class="s.dsh_synced?'skill-on':'muted'">{{capState(s)}}</span><div class="u-flex-1"></div>
    <button v-if="s.approval!=='已批准'" class="btn sm primary" @click="skillDecide(s,true)">{{t('批准锁定')}}</button>
    <button v-if="s.approval==='已批准'" class="btn sm danger-o" @click="skillDecide(s,false)">{{t('撤销批准')}}</button>
    <button v-else-if="s.approval!=='已拒绝'" class="btn sm" @click="skillDecide(s,false)">{{t('拒绝')}}</button>
    <button class="btn sm" @click="capDelete(s)">{{t('删除')}}</button></div>
  </div>
 </div>
 <p v-if="!S.skills.length" class="muted">{{t('还没有 Skill/MCP，点上方「导入」添加（先预览，不会直接执行）。')}}</p>
</div>
<div v-if="capImport.open" class="modal-bg" @click.self="capImport.open=false">
 <div class="modal"><h3 class="u-mt-0">{{t('导入')}} {{capImport.kind==='mcp'?'MCP':'Skill'}}</h3>
  <div class="row u-mb-12">
   <button class="btn sm" :class="{primary:capImport.kind==='skill'}" @click="capImport.kind='skill';capImport.preview=null">Skill（SKILL.md / zip）</button>
   <button class="btn sm" :class="{primary:capImport.kind==='mcp'}" @click="capImport.kind='mcp';capImport.preview=null">{{t('MCP（JSON/命令 / zip）')}}</button></div>
  <div class="field"><label>{{t('文件（默认 .zip 包，内含 SKILL.md 或 mcp.json 即可；也兼容 .md / .json / .txt）')}}</label>
   <input class="inp" type="file" accept=".zip,application/zip,.md,.json,.txt,text/markdown,application/json,text/plain" @change="capFile">
   <p v-if="capImport.fileName" class="muted small">{{t('已选')}} {{capImport.fileName}}</p></div>
  <div class="field"><label>{{t('名称（可选，文件里有则自动识别）')}}</label>
   <input class="inp" v-model="capImport.name" @input="capImport.preview=null" :placeholder="t('可选；MCP 以包内名称为准')"></div>
  <div class="field"><label>{{t(capImport.kind==='mcp'?'粘贴 MCP JSON（{name,command,args} 或 mcpServers 格式）或命令行':'粘贴 SKILL.md（frontmatter + 正文）或 JSON')}}</label>
   <textarea class="inp num" rows="8" v-model="capImport.content" @input="capImport.preview=null;capImport.zipBase64=''"
    :placeholder="capPlaceholder"></textarea></div>
  <p v-if="capImport.err" class="small u-text-err">{{capImport.err}}</p>
  <div v-if="capImport.preview" class="card u-mb-12">
   <div class="row"><b class="u-flex-1">{{t('预览：')}}{{capImport.preview.name}}</b>
    <span class="chip warn">{{t('待审批')}}</span><span class="chip">{{t('风险')}} {{capImport.preview.risk||'—'}}</span></div>
   <p class="small num u-break-all">id {{capImport.preview.id}}<span v-if="capImport.preview.version"> · v{{capImport.preview.version}}</span><br>{{capImport.preview.hash}}</p>
   <p v-if="capImport.preview.description" class="small">{{capImport.preview.description}}</p>
   <p class="small">{{t('权限：')}}{{t(capImport.preview.perm||'—')}}</p>
   <p v-if="capImport.preview.command" class="small num u-break-all">{{t('命令：')}}{{capImport.preview.command}} {{(capImport.preview.args||[]).join(' ')}}</p>
   <p v-if="capImport.preview.env_allowlist?.length" class="small">{{t('env 白名单（只传变量名，值不保存）：')}}{{capImport.preview.env_allowlist.join('、')}}</p>
   <p v-if="capImport.preview.files?.length" class="small num u-break-all">{{t('包内文件（{0}）：',capImport.preview.files.length)}}{{capImport.preview.files.join('、')}}<br>{{t('清单入口：')}}{{capImport.preview.entry}}<br>{{t('包哈希：')}}{{capImport.preview.package_hash}}</p>
   <p v-for="w in (capImport.preview.warnings||[])" :key="w" class="small u-text-warn">⚠ {{w}}</p>
   <div v-if="capImport.preview.content_preview" class="logbox">{{capImport.preview.content_preview}}</div>
   <p class="muted small">{{t('预览未注册、未执行。确认导入后进待审批，批准锁定哈希后手动打开开关才启用并同步到 dsh。')}}</p></div>
  <div class="row"><button class="btn" :disabled="capImport.busy" @click="capPreview">{{t('预览解析')}}</button>
   <button class="btn primary" :disabled="capImport.busy||!capImport.preview" @click="capDoImport">{{t('确认导入（待审批）')}}</button>
   <button class="btn" @click="capImport.open=false">{{t('取消')}}</button></div></div>
</div>
</template>
<style scoped>
/* List rows, not a forced column grid: name/approval/switch on
   the head row, meta lines below, actions at the row foot. */
.skill-row{padding:var(--sp-14) var(--sp-0) var(--sp-16)}
.skill-name{overflow-wrap:anywhere}
.skill-ellipsis{white-space:nowrap;overflow:hidden;text-overflow:ellipsis;
 max-width:100%}
.skill-on{color:var(--ok);font-weight:650}
</style>
