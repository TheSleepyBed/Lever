<!-- Settings page (A1 unification + UI review round): every
     config.toml key grouped by section, secrets as write-only
     password boxes paired with their *_env name box, browser
     kernel picker + live detection. Effect chips mark only the
     exceptions (restart / next launch); unmarked = immediate,
     explained in the collapsed head note. Wide screens get a
     fixed left directory + single 640px form column (852px
     centred container: directory 192 + gap 20 + form 640, so
     the head badge, section rules and every input share one
     right edge; fields stack in that column, never forced into
     two columns to fill width), and
     sections are separated by whitespace/hairlines, not cards.
     Narrow screens keep the sticky chip strip. Scrollspy follows the section
     in view. config.toml is the single source of truth; this
     page reads/writes it via /api/settings/config and never
     stores settings locally. -->
<script setup>
import {computed,nextTick,onMounted,onUnmounted,reactive,ref,watch} from 'vue'
import {api} from '../api.js'
import {lang,setLang,t} from '../i18n.js'
import {useAppStore} from '../store.js'
const store=useAppStore()
const {S,toast,applyModelDTO,syncModels}=store

const loading=ref(true),loadErr=ref(''),busy=ref(false),result=ref('')
const configPath=ref(''),sections=ref([]),detection=ref(null)
const values=reactive({})       // editable copy
const original=reactive({})     // last saved snapshot (dirty diff)
const secretForm=reactive({})   // name -> {value,clear,set,source_label,env_name,env_name_key,effect}
const activeSection=ref('')
const query=ref('')

/* Only exceptions get a chip; immediate is the unmarked default
   (stated once in the head note) so the eye lands on the items
   that do NOT take effect right away. */
const EFFECT={next_launch:['下次启动生效','info'],restart:['需重启','warn']}
const effectChip=e=>EFFECT[e]||null
const TEXTAREA_KEYS=new Set(['permissions.whitelist','tools.allowed_programs',
 'browser.extra_args','browser.allow_private_hosts'])
const RANGE_KEYS={'model.temperature':{min:-1,max:2,step:0.05,
  ticks:[[-1,'-1 默认'],[0,'0'],[1,'1'],[2,'2']]},
 'interface.font_size':{min:12,max:18,step:1,ticks:[[12,'12'],[18,'18']]},
 'interface.dock_scale':{min:0.7,max:2,step:0.05,ticks:[[0.7,'0.7'],[2,'2.0']]}}
/* Short = bool/number/select/short text; every control fills
   the 640px column so right edges align;
   urls/paths/textareas/pairs take the full column. */
const SHORT_KEYS=new Set(['model.provider','model.name','dsh.version',
 'dsh.profile','dsh.provider','ui.mode','search.mode','search.username',
 'tools.shell_kind','browser.kernel','browser.runtime','knowledge.embedding_model',
 'notify.telegram_chat_id','approval.on_timeout','interface.language',
 'interface.theme','interface.font'])
const DANGER_BOOL_KEYS=new Set(['security.allow_lan','security.allow_remote',
 'browser.no_sandbox','tools.shell_enabled'])
const OPTION_LABELS={
 'permissions.mode':{readonly:'只读',approval:'审批',full:'完全访问'},
 'browser.kernel':{auto:'自动检测',edge:'Edge',chrome:'Chrome',chromium:'Chromium'},
 'browser.runtime':{playwright:'Playwright（Lifecycle Manager）',cdp:'旧 CDP 回退'},
 'ui.mode':{local:'仅本机',cf:'Cloudflare',both:'两者'},
 'search.mode':{off:'关闭',local:'本机',vps:'VPS'},
 'approval.on_timeout':{reject:'拒绝',pause:'暂停'},
 'interface.language':{zh:'中文',en:'English'},
 'interface.theme':{light:'浅色',dark:'深色'},
 'interface.font':{default:'默认',pixel:'像素'}}
const optionLabel=(f,o)=>{const m=OPTION_LABELS[f.key]?.[o]
 return m&&m!==o?t('{0}（{1}）',t(m),o):o}
/* Catalog DTO carries label_en/help_en (settings/catalog.go);
   English mode picks them, missing ones fall back to Chinese. */
const loc=(o,k)=>lang.value==='en'&&o?.[k+'_en']?o[k+'_en']:o?.[k]
const isEnvKey=k=>/_env$/.test(k||'')
const isShort=f=>!TEXTAREA_KEYS.has(f.key)&&!RANGE_KEYS[f.key]&&
 (f.type==='int'||f.type==='float'||f.type==='bool'||!!f.options?.length||
  SHORT_KEYS.has(f.key))

function applyDTO(dto){
 configPath.value=dto?.config_path||''
 sections.value=dto?.sections||[]
 detection.value=dto?.browser_detection||null
 for(const k of Object.keys(values))delete values[k]
 for(const k of Object.keys(original))delete original[k]
 Object.assign(values,dto?.values||{})
 Object.assign(original,dto?.values||{})
 for(const sec of sections.value)for(const sec2 of sec.secrets||[])
  secretForm[sec2.name]={value:'',clear:false,set:sec2.set,source:sec2.source,
   source_label:sec2.source_label,source_label_en:sec2.source_label_en,
   env_name:sec2.env_name,
   env_name_key:sec2.env_name_key||'',effect:sec2.effect,label:sec2.label}
 // keep shell state in sync (model list, permissions, browser)
 S.settings={...S.settings,base_url:values['model.base_url'],
  model_name:values['model.name'],temperature:values['model.temperature'],
  max_input_tokens:values['model.max_input_tokens'],
  max_output_tokens:values['model.max_output_tokens'],
  request_timeout_ms:values['model.request_timeout_ms'],
  api_key_set:!!secretForm.model_api_key?.set}
 syncModels()
 S.permissions={mode:values['permissions.mode']||'approval',
  whitelist:decodeWhitelist(values['permissions.whitelist']||'')}
 S.browserSettings={...S.browserSettings,
  allow_private_hosts_text:values['browser.allow_private_hosts']||'',
  allow_fake_ip:!!values['browser.allow_fake_ip'],
  executable_path:values['browser.executable']||'',
  kernel:values['browser.kernel']||'auto'}
}
async function load(){
 result.value=''
 if(S.demo){loading.value=false;return}
 loading.value=true;loadErr.value=''
 try{
  const r=await api('/api/settings/config')
  if(r.ok)applyDTO(r.data)
  else loadErr.value=r.error?.message||t('读取设置失败（HTTP {0}）',r.status)
 }catch(e){loadErr.value=t('读取设置失败：后端连接已断开')}
 finally{loading.value=false;nextTick(setupSpy)}
}
const dirtyKeys=computed(()=>Object.keys(values)
 .filter(k=>values[k]!==original[k]))
const secretDirty=name=>{const v=secretForm[name]
 return !!v&&(v.clear||v.value.trim()!=='')}
const dirtySecrets=computed(()=>Object.keys(secretForm).filter(secretDirty))
const dirtyCount=computed(()=>dirtyKeys.value.length+dirtySecrets.value.length)
const effectOfKey=computed(()=>{const m={}
 for(const sec of sections.value){
  for(const f of sec.fields||[])m[f.key]=f.effect
  for(const s of sec.secrets||[])m['secret:'+s.name]=s.effect}
 return m})
const dirtyByEffect=e=>dirtyKeys.value.filter(k=>effectOfKey.value[k]===e).length+
 dirtySecrets.value.filter(n=>effectOfKey.value['secret:'+n]===e).length
const dirtyRestart=computed(()=>dirtyByEffect('restart'))
const dirtyNext=computed(()=>dirtyByEffect('next_launch'))
function sectionDirty(sec){
 let n=(sec.fields||[]).filter(f=>values[f.key]!==original[f.key]).length
 n+=(sec.secrets||[]).filter(s=>secretDirty(s.name)).length
 return n}
watch(dirtyCount,n=>{if(n>0)result.value=''})

async function save(){
 if(S.demo)return toast(t('演示模式不保存设置'))
 if(values['permissions.mode']==='full'&&original['permissions.mode']!=='full'&&
  !confirm(t('完全访问权限可以让模型执行任何操作，谨慎打开。确定开启？'))){
  values['permissions.mode']=original['permissions.mode'];return}
 const changed={}
 for(const k of dirtyKeys.value)changed[k]=values[k]
 const secrets={}
 for(const name of dirtySecrets.value){
  const f=secretForm[name]
  secrets[name]=f.clear?{clear:true}:{value:f.value}}
 // base_url origin moved with a stored key: ask before keeping it
 let keepModelKey=false
 try{
  const oldOrigin=new URL(original['model.base_url']).origin
  const newOrigin=new URL(values['model.base_url']).origin
  if(oldOrigin!==newOrigin&&secretForm.model_api_key?.set&&
   !secrets.model_api_key)
   keepModelKey=confirm(t('模型 base_url 换了域名：已存的 api_key 默认会被清除，避免把旧 key 发给新端点。确定=保留旧 key，取消=清除。'))
 }catch(e){/* invalid URL: server validation reports it */}
 busy.value=true;result.value=''
 try{
  const r=await api('/api/settings/config',{method:'PUT',
   body:JSON.stringify({values:changed,secrets,keep_model_key:keepModelKey})})
  if(r.ok){
   applyDTO(r.data.config)
   // interface prefs apply live
   store.applyInterface(r.data.config?.values)
   if(r.data.config?.values?.['interface.language'])
    setLang(r.data.config.values['interface.language'])
   const parts=[]
   if(r.data.immediate?.length)parts.push(t('立即生效 {0} 项',r.data.immediate.length))
   if(r.data.next_launch?.length)parts.push(t('下次启动生效：{0}',r.data.next_launch.join('、')))
   if(r.data.restart_required?.length)
    parts.push(t('需重启 Lever：{0}',r.data.restart_required.join('、')))
   result.value=parts.length?t('已保存到 config.toml。{0}',parts.join('；')):t('已保存（无变化）')
  }else result.value=t('保存失败（未写入）：{0}',r.error?.message||('HTTP '+r.status))
  toast(result.value)
 }catch(e){result.value=t('保存失败：后端连接已断开，未保存');toast(result.value)}
 finally{busy.value=false}
}
async function testModel(){
 if(dirtyCount.value)await save()
 busy.value=true
 try{
  const r=await api('/api/settings/model/test',{method:'POST',timeoutMs:0,body:'{}'})
  applyModelDTO(r.data,!!(r.data?.test?.ok&&r.data?.test?.model_available))
  const tt=r.data?.test
  result.value=tt?(tt.ok?t('连接正常 · {0}ms · 模型{1}',tt.latency_ms,
     t(tt.model_available?'可用':'不在列表'))
   :(tt.error||tt.hint||t('连接失败'))):(r.error?.message||t('测试失败'))
  toast(result.value)
 }catch(e){result.value=t('测试失败：后端连接已断开');toast(result.value)}
 finally{busy.value=false}
}
/* whitelist encode/decode mirrors app/settings.EncodeWhitelist */
function decodeWhitelist(raw){
 if(!raw)return[]
 return raw.split(';').filter(Boolean).map(entry=>{
  const i=entry.indexOf('|')
  const dec=s=>{try{return decodeURIComponent(s.replace(/\+/g,' '))}catch(e){return s}}
  return{action:dec(entry.slice(0,i<0?entry.length:i)),
   path:i<0?'':dec(entry.slice(i+1))}})}
function encodeWhitelist(rules){
 const enc=s=>encodeURIComponent(s||'').replace(/%20/g,'+')
 return rules.map(r=>enc(r.action)+'|'+enc(r.path)).join(';')}
const whitelist=computed(()=>decodeWhitelist(values['permissions.whitelist']||''))
function revokeWhitelist(i){
 const rules=whitelist.value.slice();rules.splice(i,1)
 values['permissions.whitelist']=encodeWhitelist(rules)}
/* Full-access is confirmed at selection time (not only at save),
   so the dangerous state is never entered by a stray click;
   the save-time confirm stays as a backstop. */
function setPermMode(v){
 if(v===values['permissions.mode'])return
 if(v==='full'&&!confirm(t('完全访问：模型执行任何操作都不再审批。确定开启？')))return
 values['permissions.mode']=v}
function clampRange(f){
 const r=RANGE_KEYS[f.key],v=values[f.key]
 if(typeof v==='number'&&Number.isFinite(v))
  values[f.key]=Math.min(r.max,Math.max(r.min,v))}
async function copyText(text,label){
 if(!text)return
 try{await navigator.clipboard.writeText(text)}
 catch(e){const ta=document.createElement('textarea');ta.value=text
  document.body.appendChild(ta);ta.select();document.execCommand('copy');ta.remove()}
 toast(t('{0} 已复制',t(label)))}
function focusSecret(name){
 document.getElementById('secret-'+name)?.focus()}

/* ---- search filter ---- */
const norm=s=>String(s||'').toLowerCase()
function fieldMatches(f,q){
 return norm(f.label).includes(q)||norm(f.label_en).includes(q)||
  norm(f.key).includes(q)||norm(f.help).includes(q)||norm(f.help_en).includes(q)||
  (f.options||[]).some(o=>norm(o).includes(q)||norm(optionLabel(f,o)).includes(q))}
function secretMatches(s,q){
 return norm(s.label).includes(q)||norm(s.label_en).includes(q)||
  norm(s.name).includes(q)||norm(s.help).includes(q)||
  norm(s.help_en).includes(q)||norm(s.env_name).includes(q)||
  norm(secretForm[s.name]?.env_name).includes(q)}
/* Render items per section: a secret and its *_env name field
   become one paired block at the env field's position; a secret
   with a fixed env name (model key) pairs with a read-only env
   box and sits after the model name field. */
function sectionItems(sec){
 const q=norm(query.value.trim())
 const secHit=!q||norm(sec.label).includes(q)||norm(sec.label_en).includes(q)||norm(sec.id).includes(q)
 const byEnvKey={}
 for(const s of sec.secrets||[])if(s.env_name_key)byEnvKey[s.env_name_key]=s
 const paired=new Set(Object.values(byEnvKey).map(s=>s.name))
 const items=[]
 for(const f of sec.fields||[]){
  const sec2=byEnvKey[f.key]
  if(sec2){
   if(secHit||fieldMatches(f,q)||secretMatches(sec2,q))
    items.push({kind:'pair',secret:sec2,envField:f})
  }else if(secHit||fieldMatches(f,q))items.push({kind:'field',f})
  if(sec.id==='model'&&f.key==='model.name')
   for(const s of sec.secrets||[])if(!paired.has(s.name))
    if(secHit||secretMatches(s,q))items.push({kind:'pair',secret:s,envField:null})
 }
 for(const s of sec.secrets||[])
  if(!paired.has(s.name)&&sec.id!=='model'&&(secHit||secretMatches(s,q)))
   items.push({kind:'pair',secret:s,envField:null})
 return items}
const visibleSections=computed(()=>sections.value
 .map(sec=>({sec,items:sectionItems(sec)}))
 .filter(x=>x.items.length||!query.value.trim()))
const matchCount=computed(()=>visibleSections.value
 .reduce((n,x)=>n+x.items.length,0))
const agentTokenVisible=computed(()=>{const q=norm(query.value.trim())
 return !q||'agent token 令牌'.includes(q)})
watch(query,()=>nextTick(setupSpy))

/* ---- scrollspy + sticky measurements ---- */
const rootEl=ref(null),navEl=ref(null),savebarEl=ref(null)
const navH=ref(52),savebarH=ref(64),navStuck=ref(false)
const navFadeL=ref(false),navFadeR=ref(true)
const wide=()=>matchMedia('(min-width:1024px)').matches
const scrollMargin=computed(()=>(wide()?16:navH.value+16)+'px')
let spy=null,suppressUntil=0,scroller=null,ro=null
function measure(){
 if(navEl.value){navH.value=navEl.value.offsetHeight
  const n=navEl.value
  navFadeL.value=n.scrollLeft>4
  navFadeR.value=n.scrollLeft<n.scrollWidth-n.clientWidth-4}
 if(savebarEl.value)savebarH.value=savebarEl.value.offsetHeight}
function setupSpy(){
 spy?.disconnect();spy=null
 const root=rootEl.value;if(!root)return
 scroller=root.closest('.content')
 const offset=wide()?16:navH.value+16
 spy=new IntersectionObserver(entries=>{
  if(Date.now()<suppressUntil)return
  const hits=entries.filter(e=>e.isIntersecting)
   .sort((a,b)=>a.boundingClientRect.top-b.boundingClientRect.top)
  if(hits.length)activeSection.value=hits[0].target.dataset.sec||''
 },{root:scroller||null,rootMargin:`-${offset}px 0px -60% 0px`,threshold:0})
 root.querySelectorAll('.set-card[data-sec]').forEach(el=>spy.observe(el))
 measure()}
function onScroll(){
 measure()
 if(navEl.value&&scroller)
  navStuck.value=navEl.value.getBoundingClientRect().top<=
   scroller.getBoundingClientRect().top+1
 if(scroller&&Date.now()>=suppressUntil&&
  scroller.scrollTop+scroller.clientHeight>=scroller.scrollHeight-2){
  const cards=rootEl.value?.querySelectorAll('.set-card[data-sec]')
  if(cards?.length)activeSection.value=cards[cards.length-1].dataset.sec||''}}
function scrollToSection(id){
 activeSection.value=id
 suppressUntil=Date.now()+1100
 document.getElementById('set-'+(id||'top'))
  ?.scrollIntoView({behavior:'smooth',block:'start'})}
watch(activeSection,id=>{
 const nav=navEl.value;if(!nav)return
 const btn=nav.querySelector(`[data-nav="${CSS.escape(id||'top')}"]`)
 if(!btn)return
 if(nav.scrollWidth>nav.clientWidth+4)
  nav.scrollTo({left:btn.offsetLeft-nav.clientWidth/2+btn.clientWidth/2,
   behavior:'smooth'})
 else if(nav.scrollHeight>nav.clientHeight+4){
  const top=btn.offsetTop,bot=top+btn.offsetHeight
  if(top<nav.scrollTop||bot>nav.scrollTop+nav.clientHeight)
   nav.scrollTo({top:top-nav.clientHeight/2,behavior:'smooth'})}})
const onResize=()=>{measure();setupSpy()}

/* Agent token: separate scoped credential (data/agent-token,
   0600), owner-session only; not a config value. */
const agentToken=reactive({value:'',shown:false,busy:false,err:''})
async function loadAgentToken(){
 if(S.demo){agentToken.err=t('演示模式没有 agent token（真机在设置页查看）');return}
 agentToken.busy=true;agentToken.err=''
 try{const r=await api('/api/settings/agent-token')
  const tok=r.data?.token||''
  if(r.ok&&tok)agentToken.value=tok
  else{agentToken.value='';agentToken.err=r.error?.message||t('获取 agent token 失败（HTTP {0}）',r.status)}}
 catch(e){agentToken.value='';agentToken.err=t('获取 agent token 失败：网络错误（{0}）',e.message)}
 finally{agentToken.busy=false}}
async function rotateAgentToken(){
 if(S.demo)return toast(t('演示模式不轮换 agent token'))
 if(!confirm(t('轮换后旧 agent token 立即失效，正在用旧 token 的小模型需要换新。确定轮换？')))return
 agentToken.busy=true;agentToken.err=''
 try{const r=await api('/api/settings/agent-token/rotate',{method:'POST',body:'{}'})
  const tok=r.data?.token||''
  if(r.ok&&tok){agentToken.value=tok;agentToken.shown=false;toast(t('agent token 已轮换，旧 token 已失效'))}
  else agentToken.err=r.error?.message||t('轮换失败（HTTP {0}）',r.status)}
 catch(e){agentToken.err=t('轮换失败：网络错误（{0}），结果未知，请重新加载确认',e.message)}
 finally{agentToken.busy=false}}
onMounted(async()=>{
 await load();loadAgentToken()
 scroller=rootEl.value?.closest('.content')
 scroller?.addEventListener('scroll',onScroll,{passive:true})
 addEventListener('resize',onResize)
 ro=new ResizeObserver(measure)
 if(navEl.value)ro.observe(navEl.value)
 setupSpy();measure()})
onUnmounted(()=>{
 spy?.disconnect();ro?.disconnect()
 scroller?.removeEventListener('scroll',onScroll)
 removeEventListener('resize',onResize)})
</script>
<template>
<div ref="rootEl" class="settings"
 :style="{'--set-scroll-margin':scrollMargin,
  '--set-savebar-h':savebarH+'px'}">
 <div class="set-head">
  <div class="row head-row">
   <details class="head-details">
    <summary>{{t('配置来源：config.toml（点击查看详情）')}}</summary>
    <p class="muted small">{{t('全部非密钥设置的唯一事实源是')}}
     <span class="num break">{{configPath||'config.toml'}}</span>
     <button v-if="configPath" class="btn sm" @click="copyText(configPath,'路径')">{{t('复制路径')}}</button>{{t('，本页直接读写它（保留注释、保存前校验、原子写）。未标注生效方式的项保存后')}}{{t('立即生效')}}{{t('；标注「需重启 / 下次启动生效」的为例外。密钥在密码框填入后存')}}
     <span class="num">data/secrets.json</span>{{t('（0600，只写不回显）；带')}}
     <span class="num">$</span>{{t('的框只是环境变量')}}{{t('名')}}{{t('、不是 key 本身，环境变量有值时作兜底来源，密码框里已存的 key 优先。')}}</p>
   </details>
   <span v-if="dirtyCount" class="chip warn">{{t('{0} 项未保存',dirtyCount)}}</span>
   <span v-else class="chip ok">{{t('已与 config.toml 一致')}}</span>
  </div>
  <div class="row search-row">
   <input class="inp search-inp" type="search" v-model="query"
    :placeholder="t('搜索设置（名称 / key / 说明）')" :aria-label="t('搜索设置')">
   <span v-if="query.trim()" class="muted small">{{t('找到 {0} 项',matchCount)}}</span>
   <button v-if="query.trim()" class="btn sm" @click="query=''">{{t('清除搜索')}}</button>
  </div>
  <p v-if="S.demo" class="muted small">{{t('演示模式：设置页为只读说明，真机显示全部配置项。')}}</p>
  <p v-if="loadErr" class="small u-text-err">{{loadErr}}
   <button class="btn sm" @click="load">{{t('重试')}}</button></p>
  <p v-if="loading&&!S.demo" class="muted small">{{t('载入设置中…')}}</p>
  <p v-if="query.trim()&&!matchCount&&!agentTokenVisible" class="muted small">
   {{t('没有匹配「{0}」的设置项。',query.trim())}}</p>
 </div>

 <div class="set-layout">
  <nav v-if="sections.length" ref="navEl" class="set-nav"
   :class="{stuck:navStuck,'fade-l':navFadeL,'fade-r':navFadeR}"
   :aria-label="t('设置分类')" @scroll.passive="measure">
   <button v-for="sec in sections" :key="sec.id||'top'" class="btn sm nav-item"
    :data-nav="sec.id||'top'"
    :class="{primary:activeSection===sec.id}"
    :aria-current="activeSection===sec.id?'true':undefined"
    :disabled="!!query.trim()&&!visibleSections.some(x=>x.sec===sec)"
    @click="scrollToSection(sec.id)">
    <span v-if="sec.id==='security'||sec.id==='permissions'"
     class="warn-dot" :title="t('安全相关')"></span>{{loc(sec,'label')}}
    <span v-if="sectionDirty(sec)" class="nav-dirty num">{{sectionDirty(sec)}}</span>
   </button>
   <button class="btn sm nav-item" data-nav="agent-token"
    :class="{primary:activeSection==='agent-token'}"
    :aria-current="activeSection==='agent-token'?'true':undefined"
    :disabled="!!query.trim()&&!agentTokenVisible"
    @click="scrollToSection('agent-token')">Agent token</button>
  </nav>

  <div class="set-main">
  <div class="set-grid">
  <section v-for="{sec,items} in visibleSections" :key="sec.id||'top'"
   :id="'set-'+(sec.id||'top')" :data-sec="sec.id" class="set-card"
   :class="{'danger-card':(sec.id==='permissions'&&values['permissions.mode']==='full')||
    (sec.id==='security'&&(values['security.allow_lan']||values['security.allow_remote']))}">
   <h3>{{loc(sec,'label')}}<span v-if="sec.id" class="sec-id num">{{sec.id}}</span></h3>

   <div v-if="sec.id==='browser'&&detection" class="detect"
    :class="detection.error?'err':'ok'">
    <template v-if="!detection.error">
     {{t('当前实际内核：')}}<strong>{{detection.actual_name}}</strong>
     <div class="row path-row">
      <span class="num path-ellipsis" :title="detection.path">{{detection.path}}</span>
      <button class="btn sm path-copy" @click="copyText(detection.path,'内核路径')">{{t('复制')}}</button>
     </div>
     <span class="muted small">{{t('（选择：{0}；保存后下次启动浏览器生效）',detection.kernel)}}</span>
    </template>
    <template v-else>
     <strong>{{t('未检测到可用浏览器内核。')}}</strong>{{detection.error}}
     <div class="small">{{detection.hint}}</div>
     <details v-if="detection.searched?.length" class="small">
      <summary>{{t('已搜索的路径（{0}）',detection.searched.length)}}</summary>
      <div v-for="p in detection.searched" :key="p"
       class="num path-ellipsis" :title="p">{{p}}</div></details>
    </template>
   </div>
   <p v-if="sec.id==='dsh'" class="muted small">{{t('状态：{0}',S.dsh?.state||'—')}}
    <button class="btn sm" @click="S.view='env'">{{t('环境检测')}}</button></p>

   <div class="fields">
   <template v-for="item in items"
    :key="item.kind==='pair'?'pair:'+item.secret.name:item.f.key">
   <!-- paired secret + env-name block -->
   <div v-if="item.kind==='pair'" class="field full pair">
    <div class="pair-box pair-secret">
     <label>
      <svg class="lock-ic" viewBox="0 0 24 24" aria-hidden="true"><path d="M7 11V8a5 5 0 0110 0v3M6 11h12v9H6zM12 15v2"/></svg>
      {{loc(item.secret,'label')}}
      <span class="chip" :class="secretForm[item.secret.name]?.set?'ok':''">
       {{t(secretForm[item.secret.name]?.set?'已设置':'未设置')}}</span>
      <span v-if="effectChip(item.secret.effect)" class="chip"
       :class="effectChip(item.secret.effect)[1]">{{t(effectChip(item.secret.effect)[0])}}</span>
      <span v-if="secretDirty(item.secret.name)" class="chip warn">{{t('未保存')}}</span>
     </label>
     <div class="row">
      <input :id="'secret-'+item.secret.name" class="inp u-flex-1"
       type="password" autocomplete="off"
       :disabled="secretForm[item.secret.name]?.clear"
       v-model="secretForm[item.secret.name].value"
       :placeholder="t(secretForm[item.secret.name]?.clear?'保存后清除已存密钥':
        secretForm[item.secret.name]?.set?'留空保持不变，填入即更换':'直接填 key 本身')">
      <button v-if="secretForm[item.secret.name]?.set&&!secretForm[item.secret.name]?.clear"
       class="btn sm" @click="focusSecret(item.secret.name)">{{t('更换')}}</button>
      <button v-if="secretForm[item.secret.name]?.set&&!secretForm[item.secret.name]?.clear"
       class="btn sm danger-o"
       @click="secretForm[item.secret.name].clear=true;secretForm[item.secret.name].value=''">{{t('清除')}}</button>
      <button v-if="secretForm[item.secret.name]?.clear" class="btn sm"
       @click="secretForm[item.secret.name].clear=false">{{t('撤销清除')}}</button>
     </div>
     <p class="muted small help">{{loc(item.secret,'help')}}
      {{t('当前来源：{0}',loc(secretForm[item.secret.name],'source_label')||'')}}</p>
    </div>
    <div class="pair-box pair-env">
     <label>{{t('环境变量名（兜底）')}}
      <span v-if="item.envField" class="fkey num">{{item.envField.key}}</span>
      <span v-if="item.envField&&values[item.envField.key]!==original[item.envField.key]"
       class="chip warn">{{t('未保存')}}</span>
      <span v-if="item.envField&&effectChip(item.envField.effect)" class="chip"
       :class="effectChip(item.envField.effect)[1]">{{t(effectChip(item.envField.effect)[0])}}</span>
     </label>
     <div class="env-wrap">
      <span class="env-prefix num" aria-hidden="true">$</span>
      <input v-if="item.envField" class="inp num env-inp"
       v-model="values[item.envField.key]"
       :placeholder="t('变量名，如 {0}',secretForm[item.secret.name]?.env_name||'API_KEY')"
       :aria-label="t('{0}（环境变量名）',loc(item.envField,'label'))">
      <input v-else class="inp num env-inp" readonly
       :value="secretForm[item.secret.name]?.env_name||''"
       :aria-label="t('固定环境变量名')">
     </div>
     <p class="muted small help">{{t(item.envField?
      '只写变量名、不要填 key 本身；该变量有值时作兜底，上方已存 key 优先。':
      '固定变量名，不可改；该变量有值时作兜底，上方已存 key 优先。')}}</p>
    </div>
   </div>

   <!-- regular field -->
   <div v-else class="field" :class="{full:!isShort(item.f),
     'danger-field':(item.f.key==='permissions.mode'&&values[item.f.key]==='full')||
      (DANGER_BOOL_KEYS.has(item.f.key)&&values[item.f.key])}">
    <label>{{loc(item.f,'label')}}<span class="fkey num">{{item.f.key}}</span>
     <span v-if="effectChip(item.f.effect)" class="chip"
      :class="effectChip(item.f.effect)[1]">{{t(effectChip(item.f.effect)[0])}}</span>
     <span v-if="values[item.f.key]!==original[item.f.key]" class="chip warn">{{t('未保存')}}</span></label>

    <div v-if="item.f.key==='permissions.mode'" class="seg" role="group"
     :aria-label="t('权限模式')">
     <button v-for="o in item.f.options" :key="o"
      :class="{on:values[item.f.key]===o,'seg-danger':o==='full'}"
      @click="setPermMode(o)">{{t(OPTION_LABELS['permissions.mode'][o])}}</button>
    </div>
    <p v-if="item.f.key==='permissions.mode'&&values[item.f.key]==='full'"
     class="permwarn">{{t('警告：完全访问可以让模型执行任何操作，不再逐项审批，谨慎打开。')}}</p>

    <div v-else-if="item.f.key==='browser.headless'" class="seg" role="group"
     :aria-label="t('浏览器窗口模式')">
     <button :class="{on:!values[item.f.key]}"
      @click="values[item.f.key]=false">{{t('有头窗口')}}</button>
     <button :class="{on:!!values[item.f.key]}"
      @click="values[item.f.key]=true">{{t('无头')}}</button>
    </div>
    <label v-else-if="item.f.type==='bool'" class="row small bool-row">
     <span class="switch"><input type="checkbox" v-model="values[item.f.key]"><i></i></span>
     {{t(values[item.f.key]?'开':'关')}}</label>
    <select v-else-if="item.f.options?.length" class="inp" v-model="values[item.f.key]">
     <option v-for="o in item.f.options" :key="o" :value="o">{{optionLabel(item.f,o)}}</option></select>
    <template v-else-if="RANGE_KEYS[item.f.key]">
     <div class="row range-row">
      <input class="range-inp u-flex-1" type="range"
       :min="RANGE_KEYS[item.f.key].min" :max="RANGE_KEYS[item.f.key].max"
       :step="RANGE_KEYS[item.f.key].step" v-model.number="values[item.f.key]"
       :aria-label="loc(item.f,'label')">
      <input class="inp num range-num" type="number"
       :min="RANGE_KEYS[item.f.key].min" :max="RANGE_KEYS[item.f.key].max"
       :step="RANGE_KEYS[item.f.key].step" v-model.number="values[item.f.key]"
       @change="clampRange(item.f)" :aria-label="t('{0}数值',loc(item.f,'label'))">
     </div>
     <div class="range-ticks num" aria-hidden="true">
      <span v-for="[v,lab] in RANGE_KEYS[item.f.key].ticks" :key="v"
       :style="{left:((v-RANGE_KEYS[item.f.key].min)/
        (RANGE_KEYS[item.f.key].max-RANGE_KEYS[item.f.key].min)*100)+'%'}">{{t(lab)}}</span>
     </div>
    </template>
    <textarea v-else-if="TEXTAREA_KEYS.has(item.f.key)" class="inp num" rows="2"
     v-model="values[item.f.key]"></textarea>
    <div v-else-if="isEnvKey(item.f.key)" class="env-wrap">
     <span class="env-prefix num" aria-hidden="true">$</span>
     <input class="inp num env-inp" v-model="values[item.f.key]"
      :placeholder="t('变量名，如 {0}',values[item.f.key]||'API_KEY')"
      :aria-label="t('{0}（环境变量名）',loc(item.f,'label'))">
    </div>
    <div v-else-if="item.f.key==='browser.executable'" class="row">
     <input class="inp num u-flex-1" v-model="values[item.f.key]"
      :title="values[item.f.key]||''" :placeholder="t('空 = 按内核自动检测')">
     <button v-if="values[item.f.key]" class="btn sm"
      @click="copyText(values[item.f.key],'可执行路径')">{{t('复制')}}</button>
    </div>
    <input v-else-if="item.f.type==='int'||item.f.type==='float'" class="inp num"
     type="number" :step="item.f.type==='float'?'any':'1'" v-model.number="values[item.f.key]">
    <input v-else class="inp num" v-model="values[item.f.key]"
     :title="values[item.f.key]||''">
    <p v-if="item.f.help" class="muted small help">{{loc(item.f,'help')}}</p>
   </div>
   </template>
   </div>

   <template v-if="sec.id==='model'&&!query.trim()">
    <div class="row"><button class="btn" :disabled="busy" @click="testModel">
     {{t('测试连接（先保存）')}}</button></div>
   </template>
   <template v-if="sec.id==='permissions'&&!query.trim()">
    <h4>{{t('始终允许规则（可撤销）')}}</h4>
    <div v-for="(r,i) in whitelist" :key="i" class="row small">
     <span class="num u-flex-1 break">{{r.action||t('任意操作')}} · {{r.path||t('任意路径')}}</span>
     <button class="btn sm" @click="revokeWhitelist(i)">{{t('撤销')}}</button></div>
    <p v-if="!whitelist.length" class="muted small">{{t('暂无白名单。审批卡上点「始终允许此类」添加。')}}</p>
   </template>
  </section>

  <section v-if="agentTokenVisible" id="set-agent-token" data-sec="agent-token"
   class="set-card">
   <h3>Agent token</h3>
   <p class="muted small">{{t('给小模型操作画布用，不能批审批/改权限/改设置。独立密钥文件')}}
    <span class="num">data/agent-token</span>{{t('（0600），轮换后旧 token 立即失效。')}}</p>
   <div class="row">
    <input class="inp num u-flex-1" readonly
     :value="agentToken.value?(agentToken.shown?agentToken.value:'••••••••'+agentToken.value.slice(-4)):t(agentToken.busy?'载入中…':'未载入')"
     aria-label="Agent token">
    <button class="btn sm" :disabled="!agentToken.value"
     @click="agentToken.shown=!agentToken.shown">{{t(agentToken.shown?'隐藏':'显示')}}</button>
    <button class="btn sm" :disabled="!agentToken.value"
     @click="copyText(agentToken.value,'agent token')">{{t('复制')}}</button>
    <button class="btn sm" :disabled="agentToken.busy" @click="rotateAgentToken">{{t('轮换')}}</button>
    <button v-if="agentToken.err" class="btn sm" :disabled="agentToken.busy"
     @click="loadAgentToken">{{t('重新加载')}}</button>
   </div>
   <p v-if="agentToken.err" class="small u-text-err">{{agentToken.err}}</p>
  </section>
  </div>

  <div v-if="dirtyCount||result" ref="savebarEl" class="savebar" role="status">
   <template v-if="dirtyCount">
    <span class="small u-flex-1">{{t('{0} 项未保存，其中 {1} 项需重启',dirtyCount,dirtyRestart)}}<template
     v-if="dirtyNext">{{t('，{0} 项下次启动生效',dirtyNext)}}</template></span>
    <button class="btn" :disabled="busy" @click="load">{{t('放弃修改')}}</button>
    <button class="btn primary" :disabled="busy" @click="save">
     {{busy?t('保存中…'):t('保存（{0} 项）',dirtyCount)}}</button>
   </template>
   <template v-else>
    <span class="small break u-flex-1">{{result}}</span>
    <button class="btn sm" @click="result=''">{{t('关闭')}}</button>
   </template>
  </div>
  </div>
 </div>
</div>
</template>
<style scoped>
/* --content-pad mirrors .content padding so the sticky nav /
   savebar can sit flush against the topbar / statusbar with no
   gap for scrolled text to peek through (sticky offsets are
   measured from the scroll container's padding edge). */
.settings{--content-pad:20px;max-width:852px;margin:0 auto;width:100%;
 min-width:0;padding-bottom:calc(var(--set-savebar-h,64px) + 24px)}
.set-head{margin-bottom:var(--sp-20)}
.head-row{align-items:flex-start}
.head-details{flex:1 1 300px;min-width:min(300px,100%)}
.head-details summary{cursor:pointer;font-weight:650;font-size:var(--text-13)}
.head-details p{margin:var(--sp-8) 0 0}
.search-row{margin-top:var(--sp-10)}
.search-inp{flex:1;min-width:0;border-radius:var(--radius-999)}
.set-layout{display:flex;flex-direction:column;gap:var(--sp-14);min-width:0}
.set-main{flex:1;min-width:0;max-width:640px;width:100%;margin:0 auto}
.set-nav{position:sticky;top:calc(-1 * var(--content-pad));z-index:var(--z-5);
 display:flex;gap:var(--sp-8);flex-wrap:wrap;
 padding:var(--sp-10) var(--sp-0);
 background:color-mix(in srgb,var(--bg) 88%,transparent);
 backdrop-filter:var(--glass-filter-savebar)}
.set-nav .nav-item{border-color:transparent;background:transparent}
.set-nav .nav-item:hover{background:var(--surface2)}
.set-nav .nav-item.primary{background:color-mix(in srgb,var(--accent) 13%,transparent);
 border-color:transparent;color:var(--accent);box-shadow:none}
.nav-item{display:inline-flex;align-items:center;gap:var(--sp-6);min-height:40px}
.nav-item:disabled{opacity:.4}
.warn-dot{flex:none;width:8px;height:8px;border-radius:var(--radius-round);
 background:var(--warn);box-shadow:0 0 0 2px color-mix(in srgb,var(--warn) 25%,transparent)}
.nav-dirty{flex:none;min-width:18px;height:18px;padding:0 var(--sp-5);
 border-radius:var(--radius-99);display:grid;place-items:center;
 background:color-mix(in srgb,var(--warn) 20%,transparent);color:var(--warn);
 font-size:var(--text-11);font-weight:700}
.set-grid{display:grid;grid-template-columns:1fr;gap:var(--sp-36);min-width:0}
.set-card{min-width:0;scroll-margin-top:var(--set-scroll-margin,76px);
 border-top:1px solid color-mix(in srgb,var(--line) 80%,transparent);
 padding-top:var(--sp-26)}
.set-card:first-child{border-top:0;padding-top:var(--sp-0)}
.set-card>h3{margin:var(--sp-0) var(--sp-0) var(--sp-16);font-size:var(--text-17);
 letter-spacing:-.01em}
.set-card.danger-card{border-left:3px solid var(--warn);
 padding-left:var(--sp-14)}
.set-card h4{margin:var(--sp-14) 0 var(--sp-8)}
.sec-id{margin-left:var(--sp-8);font-size:var(--text-11);font-weight:500;
 color:var(--muted);opacity:.75}
/* Every input fills the 640px column: one shared right edge
   with the section rules above and the head badge. */
.fields{display:grid;grid-template-columns:minmax(0,1fr);min-width:0}
.field{min-width:0}
.field.full{grid-column:1/-1}
.field .chip{margin-left:var(--sp-6);vertical-align:1px}
.fkey{margin-left:var(--sp-6);font-size:var(--text-11);font-weight:500;
 color:var(--muted);opacity:.75;overflow-wrap:anywhere}
/* .field label{display:block} outranks .row{display:flex}; bool
   switch rows must stay flex or the switch collapses */
.set-card .field label.row{display:flex;align-items:center}
.help{margin:var(--sp-4) 0 0}
.break{overflow-wrap:anywhere;word-break:break-word}
.detect{border-left:3px solid var(--line);
 padding:var(--sp-2) var(--sp-0) var(--sp-2) var(--sp-12);margin-bottom:var(--sp-18);
 overflow-wrap:anywhere}
.detect.ok{border-left-color:var(--ok)}
.detect.err{border-left-color:var(--err)}
.path-row{margin:var(--sp-4) 0;align-items:center;flex-wrap:nowrap}
.path-ellipsis{flex:1;min-width:0;white-space:nowrap;overflow:hidden;
 text-overflow:ellipsis}
.path-copy{flex:none}
/* paired secret / env-name: one stacked group marked by a
   hairline, not two boxes; the env-name input keeps a dashed
   border so "name, not the key" reads at a glance */
.pair{display:grid;grid-template-columns:minmax(0,1fr);gap:var(--sp-14);
 align-items:start;border-left:2px solid color-mix(in srgb,var(--accent) 35%,transparent);
 padding-left:var(--sp-14)}
.pair-box{min-width:0}
.lock-ic{width:14px;height:14px;vertical-align:-2px;margin-right:var(--sp-4);
 fill:none;stroke:var(--accent);stroke-width:2;stroke-linecap:round;
 stroke-linejoin:round}
.env-wrap{position:relative}
.env-prefix{position:absolute;left:12px;top:50%;transform:translateY(-50%);
 color:var(--muted);font-weight:700;pointer-events:none}
.env-inp{padding-left:28px;background:transparent}
.pair-env .env-inp{background:transparent;border-style:dashed}
/* dangerous states: amber left border, never just colour text */
.danger-field{border-left:3px solid var(--warn);
 padding-left:var(--sp-10)}
.seg button.seg-danger.on{background:color-mix(in srgb,var(--err) 14%,var(--surface));
 color:var(--err);box-shadow:inset 0 0 0 1px color-mix(in srgb,var(--err) 45%,transparent)}
.permwarn{margin:var(--sp-8) 0 0}
/* range: theme-coloured slider + editable number + ticks */
.range-inp{accent-color:var(--accent);min-width:0}
.range-num{width:84px;flex:none}
.range-ticks{position:relative;height:18px;margin:2px 92px 0 0;
 font-size:var(--text-11);color:var(--muted)}
.range-ticks span{position:absolute;transform:translateX(-50%);white-space:nowrap}
.range-ticks span:first-child{transform:none}
.range-ticks span:last-child{transform:translateX(-100%)}
.savebar{position:sticky;bottom:calc(12px - var(--content-pad));
 display:flex;gap:var(--sp-10);align-items:center;flex-wrap:wrap;
 background:color-mix(in srgb,var(--surface) 94%,transparent);
 backdrop-filter:var(--glass-filter-savebar);
 border:1px solid var(--line);border-radius:var(--radius-14);
 padding:var(--sp-10) var(--sp-12);margin-top:var(--sp-14);
 box-shadow:var(--shadow);z-index:var(--z-5)}
/* wide: fixed left directory, single right column; the chip
   strip below stays for narrow screens only */
@media(min-width:1024px){
 .set-layout{flex-direction:row;align-items:flex-start;gap:var(--sp-20)}
 .set-nav{flex:none;width:192px;flex-direction:column;flex-wrap:nowrap;
  top:calc(16px - var(--content-pad));max-height:calc(100dvh - 140px);
  overflow-y:auto;scrollbar-width:thin}
 .set-nav{background:transparent;backdrop-filter:none;padding:var(--sp-0)}
 .set-nav{gap:var(--sp-3)}
 .nav-item{justify-content:flex-start;text-align:left;width:100%;min-height:34px;
  border-color:transparent;background:transparent}
 .nav-item:hover{background:var(--surface2)}
 .nav-item.primary{background:color-mix(in srgb,var(--accent) 15%,transparent);
  border-color:transparent;color:var(--accent);box-shadow:none}
 .nav-dirty{margin-left:auto}
 .set-main{margin:0}
}
@media(max-width:1023px){
 .settings{max-width:640px}}
@media(max-width:820px){
 .settings{--content-pad:14px}
 .set-nav{flex-wrap:nowrap;overflow-x:auto;scrollbar-width:none;
  margin:0 calc(-1 * var(--content-pad));padding:var(--sp-8) var(--content-pad)}
 .set-nav.fade-r{-webkit-mask-image:linear-gradient(90deg,var(--black) calc(100% - 36px),transparent);
  mask-image:linear-gradient(90deg,var(--black) calc(100% - 36px),transparent)}
 .set-nav.fade-l{-webkit-mask-image:linear-gradient(90deg,transparent,var(--black) 36px);
  mask-image:linear-gradient(90deg,transparent,var(--black) 36px)}
 .set-nav.fade-l.fade-r{-webkit-mask-image:linear-gradient(90deg,transparent,var(--black) 36px,var(--black) calc(100% - 36px),transparent);
  mask-image:linear-gradient(90deg,transparent,var(--black) 36px,var(--black) calc(100% - 36px),transparent)}
 .set-nav::-webkit-scrollbar{display:none}
 .nav-item{flex:none}
 .search-inp{max-width:none;flex:1}
}
@media(max-width:640px){
 .head-row{flex-direction:column;flex-wrap:nowrap;gap:var(--sp-8)}
 .head-details{flex:none;width:100%}
}
@media(max-width:480px){
 .settings{--content-pad:10px}
}
</style>
