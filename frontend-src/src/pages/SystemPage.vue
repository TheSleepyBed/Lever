<!-- System / backup page: version, dsh status, snapshots, cron, 2FA/session actions. -->
<script setup>
import {reactive} from 'vue'
import {api} from '../api.js'
import {fmtTime} from '../approvalFormat.js'
import {t} from '../i18n.js'
import {DSH_ST,useAppStore} from '../store.js'
const store=useAppStore()
const {S,toast,loadLive,lease,dshAutoStartOn}=store
const {dshAutoStart}=store.envActions
const {backupNow,restore}=store.backupActions
const fmtSize=n=>{if(n==null)return '—';if(n<1024)return n+' B';if(n<1048576)return (n/1024).toFixed(1)+' KiB';return (n/1048576).toFixed(1)+' MiB'}
/* system */
const cronForm=reactive({expr:'0 9 * * *',objective:''})
async function addCron(){if(S.demo)return toast(t('演示定时任务'))
 const r=await api('/api/cron',{method:'POST',body:JSON.stringify({...cronForm,enabled:true})})
 toast(t(r.ok?'已添加':'添加失败'));loadLive()}
async function cronToggle(c){c.enabled=!c.enabled
 if(!S.demo){await api('/api/cron/'+encodeURIComponent(c.id)+'/toggle',
  {method:'POST',body:JSON.stringify({enabled:c.enabled})});loadLive()}}
async function cronDel(c){if(!S.demo)await api('/api/cron/'+encodeURIComponent(c.id),{method:'DELETE'});loadLive()}
async function enroll2fa(){if(S.demo)return toast(t('演示 2FA'))
 const r=await api('/api/auth/2fa/enroll',{method:'POST',body:'{}'})
 if(r.data?.secret){const code=prompt(t('把密钥加入验证器后输入 6 位码确认：\n{0}',r.data.secret))
  if(code){const rr=await api('/api/auth/2fa/confirm',{method:'POST',body:JSON.stringify({code})})
   alert(t('恢复码（只显示一次）：\n{0}',(rr.data?.recovery_codes||[]).join('\n')));loadLive()}}}
async function revokeRemote(){if(S.demo)return toast(t('演示撤销'))
 const r=await api('/api/auth/sessions/revoke-remote',{method:'POST',body:'{}'})
 toast(t('已撤销远程会话 {0} 个',r.data?.revoked??0))}
</script>
<template>
<div class="grid sysgrid">
 <div class="card"><h3>{{t('系统')}}</h3>
  <p class="small">{{t('版本')}} <span class="num">{{S.system.version||'—'}}</span><br>{{t(S.system.os||'')}}<br>
  {{t('模型租约：')}}<span class="num">{{t(lease)}}</span></p>
  <div class="row"><button class="btn" @click="enroll2fa">{{t(S.twofa?.enrolled?'2FA 已启用':'注册 TOTP 2FA')}}</button>
   <button class="btn" @click="revokeRemote">{{t('踢远程会话')}}</button></div>
  <p class="muted small">{{t('远程默认关闭；开 CF Tunnel 前必须先注册 TOTP。')}}</p></div>
 <div class="card"><h3>DeepSeek Harness</h3>
  <p class="small">{{t('状态')}}：<b>{{t(DSH_ST[S.dsh?.state]||S.dsh?.state||'—')}}</b>
   <span v-if="S.dsh?.pid" class="num"> · PID {{S.dsh.pid}}</span>
   <span v-if="S.dsh?.version" class="num"> · {{S.dsh.version}}</span><br>
   <span v-if="S.dsh?.path" class="num muted u-break-all">{{S.dsh.path}}</span><br>
   {{t('自动拉起')}}：{{dshAutoStartOn?t('开'):t('关')}}
   <span v-if="S.dsh?.restarts"> · {{t('已重启')}} {{S.dsh.restarts}}/{{S.dsh.max_restarts}}</span></p>
  <p v-if="S.dsh?.mode==='direct'" class="small">{{S.dsh.mode_label}}</p>
  <p v-if="S.dsh?.last_error" class="muted small">{{S.dsh.last_error}}</p>
  <p v-if="S.dsh?.log_path" class="muted small num">{{t('日志')}}：{{S.dsh.log_path}}</p>
  <div class="row">
   <label class="row small"><span class="switch"><input type="checkbox"
    :checked="dshAutoStartOn" @change="dshAutoStart($event.target.checked)"><i></i></span>{{t('自动拉起')}}（{{t(dshAutoStartOn?'开':'关')}}）</label>
   <button class="btn sm" @click="S.view='env'">{{t('环境检测')}}</button></div></div>
 <div class="card"><h3>{{t('备份')}}</h3>
  <p class="small">{{t('上次快照：')}}<b>{{S.lastBackup?fmtTime(S.lastBackup.created_at):t('无')}}</b>
   <span v-if="S.lastBackup" class="muted">（{{t(({daily:'每日',weekly:'每周',manual:'手动','pre-change':'修改前','pre-restore':'恢复前'})[S.lastBackup.kind]||S.lastBackup.kind)}} · {{S.lastBackup.files?.length??'—'}} {{t('个文件')}} · {{fmtSize(S.lastBackup.total_size)}}）</span></p>
  <button class="btn primary" @click="backupNow('manual')">{{t('立即快照')}}</button>
  <div v-for="b in S.backups" :key="b.id||b" class="row u-rowline-8">
   <div class="u-flex-1 u-minw-0">
    <span class="chip">{{t(({daily:'每日',weekly:'每周',manual:'手动','pre-change':'修改前','pre-restore':'恢复前'})[b.kind]||b.kind||'快照')}}</span>
    <span class="small"> {{fmtTime(b.created_at)}}</span>
    <div class="muted small num u-break-all">{{b.id||b}} · {{b.files?.length??'—'}} {{t('个文件')}} · {{fmtSize(b.total_size)}}</div></div>
   <button class="btn sm" @click="restore(b)">{{t('恢复')}}</button></div>
  <p v-if="!S.backups.length" class="muted small">{{t('暂无快照。每日+每周+修改前会自动快照，也可立即手动快照。')}}</p></div>
 <div class="card"><h3>{{t('定时任务')}}</h3>
  <div class="row cronform"><input class="inp num cronexpr" v-model="cronForm.expr"
    :aria-label="t('cron 表达式')">
   <input class="inp cronobj" v-model="cronForm.objective" :placeholder="t('定时任务目标')">
   <button class="btn primary cronbtn" @click="addCron">{{t('添加')}}</button></div>
  <div v-for="c in S.cron" :key="c.id" class="row cronrow u-rowline-8">
   <span class="num small cronexpr-txt">{{c.expr}}</span>
   <span class="small cronobj-txt">{{c.objective}}</span>
   <button class="btn sm cronbtn" @click="cronToggle(c)">{{t(c.enabled?'停用':'启用')}}</button>
   <button class="btn sm cronbtn" @click="cronDel(c)">{{t('删')}}</button></div></div>
</div>
</template>
<style scoped>
/* Two columns max (one on narrow): four squeezed columns clipped
   the cron delete button at the page edge. */
.sysgrid{grid-template-columns:repeat(2,minmax(0,1fr));align-items:start}
.cronform,.cronrow{flex-wrap:nowrap}
.cronexpr{width:118px;flex:none}
.cronobj{flex:1;min-width:0}
.cronexpr-txt{flex:none}
.cronobj-txt{flex:1;min-width:0;overflow-wrap:anywhere}
.cronbtn{flex:none}
@media(max-width:860px){.sysgrid{grid-template-columns:minmax(0,1fr)}}
@media(max-width:480px){.cronexpr{width:96px}}
</style>
