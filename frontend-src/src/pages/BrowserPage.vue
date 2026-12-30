<!-- Mini browser page: navigate, numbered elements, screenshot. -->
<script setup>
import {ref} from 'vue'
import {api,apiRaw} from '../api.js'
import {t} from '../i18n.js'
import {useAppStore} from '../store.js'
const {S,toast}=useAppStore()
/* browser */
const shot=ref('')
/* Mirror of backend NormalizeNavigationURL: bare domains get
   https:// (localhost/private get http://), empty/garbage gets an
   actionable hint instead of a bare browser_bad_url. */
function normalizeBrowserUrl(raw){
 let v=(raw||'').trim().replace(/^["'<>`]+|["'<>`]+$/g,'').trim()
 if(!v)return{err:'URL 为空：请输入域名或完整地址，例如 example.com 或 https://example.com（无协议会自动补 https://）'}
 if(v==='about:blank')return{url:v}
 if(/\s/.test(v))return{err:'URL 含空格，不是有效地址：请输入域名或完整地址，例如 example.com'}
 if(v.startsWith('//'))v='https:'+v
 else{const m=v.match(/^([a-zA-Z][a-zA-Z0-9+.-]*):(.*)$/)
  if(m){const scheme=m[1].toLowerCase(),rest=m[2]
   if(scheme!=='http'&&scheme!=='https'){
    if(scheme.includes('.')||/^\d{1,5}([/?#]|$)/.test(rest))
     v=(/^(localhost|127\.|10\.|192\.168\.|172\.(1[6-9]|2\d|3[01])\.)/.test(scheme)?'http':'https')+'://'+v
    else return{err:'不允许 '+scheme+': 协议（仅 http/https）：直接输入域名即可，例如 example.com'}}}
  else{const host=v.split(/[/?#]/)[0].split(':')[0].toLowerCase()
   v=((host==='localhost'||host.endsWith('.local')||/^(127\.|10\.|192\.168\.|172\.(1[6-9]|2\d|3[01])\.)/.test(host))?'http':'https')+'://'+v}}
 let u;try{u=new URL(v)}catch(e){return{err:'无法解析 URL：请输入域名或完整地址，例如 example.com 或 https://example.com'}}
 if(!u.hostname||(u.hostname!=='localhost'&&!u.hostname.includes('.')&&!/^\d+\.\d+\.\d+\.\d+$/.test(u.hostname)))
  return{err:'缺少完整域名：请输入例如 example.com（本机服务可用 localhost:端口）'}
 return{url:u.toString()}}
async function navigate(){const n=normalizeBrowserUrl(S.browserUrl)
 if(n.err){S.browserErr=n.err;toast(n.err);return}
 S.browserErr='';S.browserUrl=n.url
 if(S.demo){S.browserLog.push('打开 '+n.url+'（演示）');return}
 const r=await api('/api/browser/navigate',{method:'POST',timeoutMs:0,body:JSON.stringify({url:n.url})})
 const els=r.data?.snapshot?.elements
 if(els){S.browserEls=els;S.browserSnapshotId=r.data?.snapshot?.snapshot_id||r.data?.snapshot?.id||''}
 if(!r.ok){S.browserErr=r.error?.message||'导航失败';toast(S.browserErr)}
 S.browserLog.push(r.ok?'打开 '+n.url:(r.error?.message||'导航失败'))
 const st=await api('/api/browser/status');if(st.ok)S.browserStatus=st.data}
async function clickEl(e){S.browserLog.push('点击 ['+e.n+'] '+e.text)
 if(S.demo)return
 const r=await api('/api/browser/action',{method:'POST',
  body:JSON.stringify({tool:'browser_click',args:{snapshot_id:S.browserSnapshotId||'',ref:e.n},approved:false})})
 if(r.data?.snapshot?.elements){S.browserEls=r.data.snapshot.elements;S.browserSnapshotId=r.data.snapshot.snapshot_id||r.data.snapshot.id||S.browserSnapshotId}
 if(!r.ok)S.browserLog.push(r.error?.message||'动作失败（可能需审批）')}
const shotCoord=ref('')
async function screenshot(grid){if(S.demo)return toast('演示截图：真机点此抓一张，不推流')
 const r=await apiRaw('/api/browser/screenshot'+(grid?'?grid=1':''),{notify:false,timeoutMs:0})
 if(r.ok){shot.value=URL.createObjectURL(await r.blob());shotCoord.value=grid?'网格截图：每 100px 一格，坐标为视口 CSS 像素，悬停图片看坐标':''}
 else toast('截图失败')}
function shotMove(ev){const img=ev.currentTarget,r=img.getBoundingClientRect()
 const x=Math.round((ev.clientX-r.left)/r.width*img.naturalWidth)
 const y=Math.round((ev.clientY-r.top)/r.height*img.naturalHeight)
 shotCoord.value='坐标 x='+x+' y='+y+'（图片 '+img.naturalWidth+'×'+img.naturalHeight+'）'}
</script>
<template>
<div>
 <div class="card u-mb-14"><h3>{{t('极简浏览器')}}</h3>
  <p class="muted small">有头窗口 + 编号元素 + 源码定位 + 坐标鼠标，不推流；截图/网格截图只在你点按钮时抓一张，网格每 100px 标坐标供模型报点。登录/验证码在有头窗口处理。</p>
  <div class="row"><input class="inp num u-flex-1" v-model="S.browserUrl" placeholder="example.com 或 https://…（无协议自动补 https://）" @keyup.enter="navigate">
   <button class="btn primary" @click="navigate">{{t('打开')}}</button>
   <button class="btn" @click="screenshot(false)">{{t('看一眼（截图）')}}</button>
   <button class="btn" @click="screenshot(true)">{{t('网格截图（坐标）')}}</button></div>
  <p v-if="S.browserErr" class="small u-mt-8 u-text-danger">{{S.browserErr}}</p>
  <p class="muted small u-mt-8">独立窗口：使用独立 profile<span v-if="S.browserStatus?.profile_dir"> <span class="num">{{S.browserStatus.profile_dir}}</span></span><span v-if="S.browserStatus?.executable_path"> · <span class="num">{{S.browserStatus.executable_path}}</span></span>，不复用日常 Chrome/Edge 的登录态。局域网地址被拦时去「设置 → 极简浏览器」加 allow_private_hosts。</p>
  <p v-if="shotCoord" class="muted small num u-mt-8">{{shotCoord}}</p>
  <img class="u-preview-img u-mt-12" v-if="shot" :src="shot" @mousemove="shotMove"></div>
 <div class="grid c2">
  <div class="card"><h3>{{t('编号元素')}}</h3>
   <div v-for="e in S.browserEls" :key="e.n" class="row u-rowline-7">
    <span class="chip num">[{{e.n}}]</span><span class="muted small">{{e.role||e.tag}}</span>
    <span class="u-flex-1">{{e.text||e.label||e.href}}</span>
    <button class="btn sm" @click="clickEl(e)">{{t('点击')}}</button></div>
   <p v-if="!S.browserEls.length" class="muted">{{t('打开页面后这里出现编号元素。')}}</p></div>
  <div class="card"><h3>{{t('动作日志')}}</h3><div class="logbox">{{S.browserLog.join('\n')}}</div></div>
 </div>
</div>
</template>
