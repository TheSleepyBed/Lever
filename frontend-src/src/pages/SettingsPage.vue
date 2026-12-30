<!-- Settings page: model API, permissions, agent token, interface, dsh auto-start, browser settings. -->
<script setup>
import {onMounted,reactive,ref} from 'vue'
import {api} from '../api.js'
import {lang,setLang,t} from '../i18n.js'
import {DSH_ST,useAppStore} from '../store.js'
const store=useAppStore()
const {S,toast,syncModels,applyModelDTO,font,setFont,fontSize,setFontSize,
 dockScale,setDockScale,dshAutoStartOn}=store
const {dshAutoStart}=store.envActions
async function savePermissions(){
 if(S.permissions.mode==='full'&&!confirm('完全访问权限可以让模型执行任何操作，谨慎打开。确定开启？')){
  S.permissions.mode='approval';return}
 if(S.demo)return toast('演示：权限模式 '+S.permissions.mode)
 const r=await api('/api/settings/permissions',{method:'PUT',body:JSON.stringify(S.permissions)})
 toast(r.ok?'权限模式已保存：'+S.permissions.mode:'保存失败')}
async function revokeWhitelist(i){S.permissions.whitelist.splice(i,1);savePermissions()}
/* settings */
const setForm=reactive({api_key:'',clear_api_key:false})
const setBusy=ref(false),setResult=ref('')
const setPayload=()=>({base_url:S.settings.base_url,model_name:S.settings.model_name,
 api_key:setForm.api_key,clear_api_key:setForm.clear_api_key,
 temperature:+S.settings.temperature,max_input_tokens:+S.settings.max_input_tokens,
 max_output_tokens:+S.settings.max_output_tokens,request_timeout_ms:+S.settings.request_timeout_ms})
async function saveSettings(){
 if(S.demo){if(setForm.clear_api_key)S.settings.api_key_set=false
  else if(setForm.api_key)S.settings.api_key_set=true
  setForm.api_key='';setForm.clear_api_key=false;syncModels()
  setResult='已保存（演示），立即生效';return toast(setResult)}
 setBusy.value=true
 try{const r=await api('/api/settings/model',{method:'PUT',body:JSON.stringify(setPayload())})
  if(r.ok){applyModelDTO(r.data);setForm.api_key='';setForm.clear_api_key=false
   setResult='已保存，立即生效（api_key '+(S.settings.api_key_set?'已设置':'未设置')+'）'}
  else setResult=r.error?.message||'保存失败'
  toast(setResult)}catch(e){setResult='保存失败：后端连接已断开，未保存';toast(setResult)}finally{setBusy.value=false}}
async function testSettings(){
 if(S.demo){setResult='演示：测试连接只查 /models，不生成';return toast(setResult)}
 setBusy.value=true;setResult='测试中（会先保存当前设置，再查 /models，不生成）…'
 try{const r=await api('/api/settings/model/test',{method:'POST',timeoutMs:0,body:JSON.stringify(setPayload())})
  applyModelDTO(r.data,!!(r.data?.test?.ok&&r.data?.test?.model_available))
  if(r.ok){setForm.api_key='';setForm.clear_api_key=false}
  const t=r.data?.test
  setResult=t?(t.ok?`连接正常 · ${t.latency_ms}ms · 模型${t.model_available?'可用':'不在列表'}`
   :(t.error||t.hint||'连接失败')):(r.error?.message||'测试失败')
  toast(setResult)}catch(e){setResult='测试失败：后端连接已断开（设置可能已保存）';toast(setResult)}finally{setBusy.value=false}}
/* Agent token: GET /api/settings/agent-token -> {token},
   POST /api/settings/agent-token/rotate -> {token}. Shown masked by
   default; failures surface as errors, never as a fake token. */
const agentToken=reactive({value:'',shown:false,busy:false,err:''})
async function loadAgentToken(){
 if(S.demo){agentToken.value='';agentToken.err='演示模式没有 agent token（真机在设置页查看）';return}
 agentToken.busy=true;agentToken.err=''
 try{const r=await api('/api/settings/agent-token')
  const tok=r.data?.token||r.data?.agent_token||''
  if(r.ok&&tok){agentToken.value=tok}
  else{agentToken.value='';agentToken.err=r.error?.message||('获取 agent token 失败（HTTP '+r.status+'）')}}
 catch(e){agentToken.value='';agentToken.err='获取 agent token 失败：网络错误（'+e.message+'）'}
 finally{agentToken.busy=false}}
async function rotateAgentToken(){
 if(S.demo)return toast('演示模式不轮换 agent token')
 if(!confirm('轮换后旧 agent token 立即失效，正在用旧 token 的小模型需要换新。确定轮换？'))return
 agentToken.busy=true;agentToken.err=''
 try{const r=await api('/api/settings/agent-token/rotate',{method:'POST',body:'{}'})
  const tok=r.data?.token||r.data?.agent_token||''
  if(r.ok&&tok){agentToken.value=tok;agentToken.shown=false;toast('agent token 已轮换，旧 token 已失效')}
  else agentToken.err=r.error?.message||('轮换失败（HTTP '+r.status+'），旧 token 状态以服务端为准')}
 catch(e){agentToken.err='轮换失败：网络错误（'+e.message+'），结果未知，请重新加载确认'}
 finally{agentToken.busy=false}}
async function copyAgentToken(){
 if(!agentToken.value)return
 try{await navigator.clipboard.writeText(agentToken.value);toast('agent token 已复制')}
 catch(e){const ta2=document.createElement('textarea');ta2.value=agentToken.value
  document.body.appendChild(ta2);ta2.select();document.execCommand('copy');ta2.remove()
  toast('agent token 已复制')}}
async function saveBrowserSettings(){
 if(S.demo)return toast('演示：保存后立即生效，不用重启')
 const r=await api('/api/settings/browser',{method:'PUT',body:JSON.stringify({
  allow_private_hosts:S.browserSettings.allow_private_hosts_text,
  allow_fake_ip:!!S.browserSettings.allow_fake_ip,executable_path:S.browserSettings.executable_path||''})})
 if(r.ok&&r.data?.browser)S.browserSettings={...S.browserSettings,...r.data.browser}
 toast(r.ok?'浏览器设置已保存，立即生效':(r.error?.message||'保存失败'))}
/* Load the agent token on every entry to this page (mount =
   entry: the shell mounts one page at a time; previously a
   view watcher + login/demo special cases in App). */
onMounted(loadAgentToken)
</script>
<template>
<div class="card u-maxw-640 u-pb-76">
 <div class="row"><h3 class="u-flex-1">{{t('模型 API')}}</h3><span class="chip" :class="S.settings.base_url&&S.settings.model_name?'ok':'warn'">{{S.settings.base_url&&S.settings.model_name?(S.settings.api_key_set?'已配置 · api_key 已设置':'已配置 · 无 api_key（本地端点可空）'):'未配置完整：填 base_url 与模型名'}}</span></div><p class="muted small">{{t('保存后立即生效，不用重启。api_key 只写不读，留空=保持原 key。')}}</p>
 <div class="field"><label>base_url</label><input class="inp num" v-model="S.settings.base_url"></div>
 <div class="field"><label>model_name</label><input class="inp num" v-model="S.settings.model_name"></div>
 <div class="field"><label>api_key（{{S.settings.api_key_set?'已设置':'未设置'}}）</label>
  <input class="inp" type="password" v-model="setForm.api_key" :placeholder="S.settings.api_key_set?'留空保持不变':'未设置，可留空（本地端点）'"></div>
 <label v-if="S.settings.api_key_set" class="row small u-mb-14"><input type="checkbox" v-model="setForm.clear_api_key">{{t('清除已存 api_key')}}</label>
 <div class="field"><label>temperature（-1 = 服务端默认）· <span class="num">{{S.settings.temperature}}</span></label>
  <input class="u-w-full" type="range" min="-1" max="2" step="0.05" v-model.number="S.settings.temperature"></div>
 <div class="row">
  <div class="field u-flex-1"><label>max_input_tokens</label><input class="inp num" type="number" v-model.number="S.settings.max_input_tokens"></div>
  <div class="field u-flex-1"><label>{{t('max_output_tokens（0 = 不限）')}}</label><input class="inp num" type="number" v-model.number="S.settings.max_output_tokens"></div>
  <div class="field u-flex-1"><label>{{t('超时 ms')}}</label><input class="inp num" type="number" v-model.number="S.settings.request_timeout_ms"></div>
 </div>
 <div class="savebar"><button class="btn primary" :disabled="setBusy" @click="saveSettings">{{t('保存（立即生效）')}}</button>
  <button class="btn" :disabled="setBusy" @click="testSettings">{{t('测试连接')}}</button>
  <span v-if="setResult" class="small">{{setResult}}</span></div>
 <h3 class="u-mt-22">权限模式</h3>
 <div class="permmode">
  <label><input type="radio" value="readonly" v-model="S.permissions.mode" @change="savePermissions"> 只读模式（只读/搜索/访问网站）</label>
  <label><input type="radio" value="approval" v-model="S.permissions.mode" @change="savePermissions"> 审批模式（默认：删除/修改/写脚本/执行/下载需审批；移动/只读/写代码/搜索/访问网站免批）</label>
  <label><input type="radio" value="full" v-model="S.permissions.mode" @change="savePermissions"> 完全访问</label>
  <p v-if="S.permissions.mode==='full'" class="permwarn">警告：完全访问权限可以让模型执行任何操作，谨慎打开。</p>
 </div>
 <h4>白名单（始终允许，可撤销）</h4>
 <div v-for="(r,i) in S.permissions.whitelist||[]" :key="i" class="row small">
  <span class="num u-flex-1">{{r.action||'任意操作'}} · {{r.path||'任意路径'}}</span>
  <button class="btn sm" @click="revokeWhitelist(i)">撤销</button></div>
 <p v-if="!(S.permissions.whitelist||[]).length" class="muted small">暂无白名单。审批卡上点「始终允许此类」添加。</p>
 <h3 class="u-mt-22">Agent token</h3>
 <p class="muted small">给小模型操作画布用，不能批审批/改权限。轮换后旧 token 立即失效。</p>
 <div class="row">
  <input class="inp num u-flex-1" readonly
   :value="agentToken.value?(agentToken.shown?agentToken.value:'••••••••'+agentToken.value.slice(-4)):(agentToken.busy?'载入中…':'未载入')"
   aria-label="Agent token">
  <button class="btn sm" :disabled="!agentToken.value" @click="agentToken.shown=!agentToken.shown">{{agentToken.shown?'隐藏':'显示'}}</button>
  <button class="btn sm" :disabled="!agentToken.value" @click="copyAgentToken">复制</button>
  <button class="btn sm" :disabled="agentToken.busy" @click="rotateAgentToken">轮换</button>
  <button v-if="agentToken.err" class="btn sm" :disabled="agentToken.busy" @click="loadAgentToken">重新加载</button>
 </div>
 <p v-if="agentToken.err" class="small u-text-err">{{agentToken.err}}</p>
 <h3 class="u-mt-22">{{t('界面')}}</h3>
 <div class="field"><label>{{t('语言')}} / Language</label>
  <select class="inp u-maxw-220" :value="lang" @change="setLang($event.target.value)">
   <option value="zh">中文</option><option value="en">English</option></select></div>
 <div class="field"><label>{{t('字体')}}</label>
  <div class="fontswitch" :class="{pixel:font==='pixel'}" role="switch" :aria-checked="font==='pixel'"
   @click="setFont(font==='pixel'?'default':'pixel')">
   <div class="knob"></div>
   <span :class="{on:font!=='pixel'}">{{t('默认字体')}}</span>
   <span class="px" :class="{on:font==='pixel'}">MINECRAFT</span></div>
  <p class="muted small">{{t('像素字体为开源 Press Start 2P（OFL），中文回退系统字体。')}}</p></div>
 <div class="field"><label>{{t('工作流工具栏大小')}} · <span class="num">{{dockScale.toFixed(2)}}×</span></label>
  <input class="u-w-220" type="range" min="0.7" max="2" step="0.05" :value="dockScale"
   @input="setDockScale(+$event.target.value)">
  <p class="muted small">{{t('画布右侧悬浮工具栏的缩放倍数，默认 1.30×，立即生效。')}}</p></div>
 <div class="field"><label>{{t('字号')}} · <span class="num">{{fontSize}}px</span></label>
  <input class="u-w-220" type="range" min="12" max="18" step="1" :value="fontSize"
   @input="setFontSize(+$event.target.value)"></div>
 <h3 class="u-mt-22">DeepSeek Harness</h3>
 <label class="row small u-mb-8">
  <span class="switch"><input type="checkbox" :checked="dshAutoStartOn"
   @change="dshAutoStart($event.target.checked)"><i></i></span>
  {{t('启动时自动拉起 dsh')}}（当前：{{dshAutoStartOn?'开':'关'}}）</label>
 <p class="muted small">{{t('状态')}}：{{DSH_ST[S.dsh?.state]||S.dsh?.state||'—'}}
  <span v-if="S.dsh?.mode==='direct'"> · {{S.dsh.mode_label}}</span></p>
 <button class="btn sm" @click="S.view='env'">{{t('环境检测')}}</button>
 <h3 class="u-mt-22">{{t('极简浏览器')}}</h3>
 <p class="muted small">独立 profile 有头窗口，不接管日常 Edge/Chrome<span v-if="S.browserSettings.profile_dir">（<span class="num">{{S.browserSettings.profile_dir}}</span>）</span>。保存后立即生效。</p>
 <label class="row small u-mb-8">
  <span class="switch"><input type="checkbox" v-model="S.browserSettings.allow_fake_ip"><i></i></span>
  放行 Clash fake-IP DNS（198.18.0.0/15，默认开）</label>
 <p class="muted small">开 fake-IP 时公网域名会解析到 198.18.x.x，由代理核心拦截转发，不是局域网地址；关掉则这类域名会被私网防护拦截。真私网（192.168/10/127 等）无论开关都拦截，除非加入下面白名单。</p>
 <div class="field"><label>浏览器可执行路径（空=自动检测 Edge/Chrome；找不到浏览器时填 msedge.exe/chrome.exe 全路径）</label>
  <input class="inp num" v-model="S.browserSettings.executable_path" placeholder="如 C:\\Program Files\\Microsoft\\Edge\\Application\\msedge.exe"></div>
 <div class="field"><label>allow_private_hosts（允许访问的本机/局域网 host，逗号分隔，精确匹配）</label>
  <input class="inp num" v-model="S.browserSettings.allow_private_hosts_text" placeholder="如 192.168.1.1, router.local:8080（空=全部拦截）"></div>
 <div class="row"><button class="btn primary" @click="saveBrowserSettings">{{t('保存（立即生效）')}}</button></div>
</div>
</template>
<style scoped>
.savebar{position:sticky;bottom:12px;display:flex;gap:var(--sp-10);align-items:center;flex-wrap:wrap;
 background:var(--glass);backdrop-filter:var(--glass-filter-savebar);border:1px solid var(--line);
 border-radius:var(--radius-14);padding:var(--sp-10) var(--sp-12);margin-top:var(--sp-14);box-shadow:var(--shadow);z-index:var(--z-5)}
</style>
