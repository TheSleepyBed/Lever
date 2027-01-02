<!-- Environment check page: dsh/Node/browser/model detection and fixes. Actions are shared via store.envActions. -->
<script setup>
import {t,lang} from '../i18n.js'
const loc=(it,k)=>lang.value==='en'&&it[k+'_en']?it[k+'_en']:it[k]
import {ENV_ST,useAppStore} from '../store.js'
const store=useAppStore()
const {S}=store
const {envAction,loadEnv,dshDownload,dshDecline,dshSavePath,dshSyncConfig}=store.envActions
</script>
<template>
<div>
 <div class="card u-mb-14"><h3>{{t('环境检测')}}</h3>
  <p class="muted small">{{t('检测 dsh / Node / 浏览器 / 模型端点 / 目录权限。能自动补全的一键补全；dsh 缺失会询问是否下载，拒绝则降级直连。')}}</p>
  <div class="row"><button class="btn primary" :disabled="S.envBusy" @click="loadEnv">{{t('重新检测')}}</button>
   <button class="btn" :disabled="S.envBusy" @click="dshSyncConfig">{{t('一键同步 dsh 配置')}}</button>
   <span v-if="S.env" class="chip" :class="S.env.all_ok?'ok':'warn'">{{S.env.all_ok?t('环境完整'):t('有缺失项')}}</span>
   <span v-if="S.env?.install?.running" class="chip info">dsh {{S.env.install.stage}}…</span></div>
  <p v-if="S.env?.install?.error" class="small u-text-danger">{{S.env.install.error}}</p>
 </div>
 <div class="grid c2">
  <div v-for="it in (S.env?.items||[])" :key="it.id" class="card">
   <div class="row"><b class="u-flex-1">{{loc(it,'name')}}</b>
    <span class="chip" :class="it.status==='ok'?'ok':it.status==='warn'?'warn':''">{{t(ENV_ST[it.status]||it.status)}}</span></div>
   <p class="small">{{loc(it,'detail')}}</p>
   <p v-if="it.path" class="muted small num u-break-all">{{it.path}}<span v-if="it.version"> · {{it.version}}</span></p>
   <p v-if="it.hint" class="muted small">{{loc(it,'hint')}}</p>
   <div class="u-mt-8" v-if="it.id==='dsh'">
    <p class="muted small">{{t('已有 dsh？手动填路径（优先于自动检测，保存后持久化）：')}}</p>
    <div class="row"><input id="dsh-path-input" class="inp num u-flex-1" v-model="S.dshPathInput"
     :placeholder="t('如 C:\\Users\\你\\AppData\\Roaming\\npm\\dsh.cmd 或所在目录')">
    <button class="btn sm primary" :disabled="S.envBusy" @click="dshSavePath">{{t('验证并保存')}}</button></div>
    <p v-if="S.dsh?.searched&&it.status==='missing'" class="muted small">{{S.dsh.searched}}</p></div>
   <div class="row" v-if="it.id==='dsh'&&it.status==='missing'">
    <button class="btn sm primary" @click="dshDownload">{{t('下载 dsh 固定版')}}</button>
    <button class="btn sm" @click="dshDecline">{{t('不下载，用直连模式')}}</button></div>
   <button v-else-if="it.status!=='ok'" class="btn sm primary" :disabled="S.envBusy"
    @click="envAction(it)">{{loc(it,'action_label')||loc(it,'fix_label')||t('一键补全')}}</button>
   <span v-else class="chip ok">{{t('无需处理')}}</span>
  </div>
 </div>
 <p v-if="!S.env" class="muted">{{t('尚未检测，点重新检测。')}}</p>
</div>
</template>
