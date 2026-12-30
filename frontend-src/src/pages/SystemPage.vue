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
async function addCron(){if(S.demo)return toast('演示定时任务')
 const r=await api('/api/cron',{method:'POST',body:JSON.stringify({...cronForm,enabled:true})})
 toast(r.ok?'已添加':'添加失败');loadLive()}
async function cronToggle(c){c.enabled=!c.enabled
 if(!S.demo){await api('/api/cron/'+encodeURIComponent(c.id)+'/toggle',
  {method:'POST',body:JSON.stringify({enabled:c.enabled})});loadLive()}}
async function cronDel(c){if(!S.demo)await api('/api/cron/'+encodeURIComponent(c.id),{method:'DELETE'});loadLive()}
async function enroll2fa(){if(S.demo)return toast('演示 2FA')
 const r=await api('/api/auth/2fa/enroll',{method:'POST',body:'{}'})
 if(r.data?.secret){const code=prompt('把密钥加入验证器后输入 6 位码确认：\n'+r.data.secret)
  if(code){const rr=await api('/api/auth/2fa/confirm',{method:'POST',body:JSON.stringify({code})})
   alert('恢复码（只显示一次）：\n'+(rr.data?.recovery_codes||[]).join('\n'));loadLive()}}}
async function revokeRemote(){if(S.demo)return toast('演示撤销')
 const r=await api('/api/auth/sessions/revoke-remote',{method:'POST',body:'{}'})
 toast('已撤销远程会话 '+(r.data?.revoked??0)+' 个')}
</script>
<template>
<div class="grid c2">
 <div class="card"><h3>{{t('系统')}}</h3>
  <p class="small">版本 <span class="num">{{S.system.version||'—'}}</span><br>{{S.system.os||''}}<br>
  模型租约：<span class="num">{{lease}}</span></p>
  <div class="row"><button class="btn" @click="enroll2fa">{{S.twofa?.enrolled?'2FA 已启用':'注册 TOTP 2FA'}}</button>
   <button class="btn" @click="revokeRemote">{{t('踢远程会话')}}</button></div>
  <p class="muted small">{{t('远程默认关闭；开 CF Tunnel 前必须先注册 TOTP。')}}</p></div>
 <div class="card"><h3>DeepSeek Harness</h3>
  <p class="small">{{t('状态')}}：<b>{{DSH_ST[S.dsh?.state]||S.dsh?.state||'—'}}</b>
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
    :checked="dshAutoStartOn" @change="dshAutoStart($event.target.checked)"><i></i></span>{{t('自动拉起')}}（{{dshAutoStartOn?'开':'关'}}）</label>
   <button class="btn sm" @click="S.view='env'">{{t('环境检测')}}</button></div></div>
 <div class="card"><h3>{{t('备份')}}</h3>
  <p class="small">上次快照：<b>{{S.lastBackup?fmtTime(S.lastBackup.created_at):'无'}}</b>
   <span v-if="S.lastBackup" class="muted">（{{({daily:'每日',weekly:'每周',manual:'手动','pre-change':'修改前','pre-restore':'恢复前'})[S.lastBackup.kind]||S.lastBackup.kind}} · {{S.lastBackup.files?.length??'—'}} 个文件 · {{fmtSize(S.lastBackup.total_size)}}）</span></p>
  <button class="btn primary" @click="backupNow('manual')">{{t('立即快照')}}</button>
  <div v-for="b in S.backups" :key="b.id||b" class="row u-rowline-8">
   <div class="u-flex-1 u-minw-180">
    <span class="chip">{{({daily:'每日',weekly:'每周',manual:'手动','pre-change':'修改前','pre-restore':'恢复前'})[b.kind]||b.kind||'快照'}}</span>
    <span class="small"> {{fmtTime(b.created_at)}}</span>
    <div class="muted small num u-break-all">{{b.id||b}} · {{b.files?.length??'—'}} 个文件 · {{fmtSize(b.total_size)}}</div></div>
   <button class="btn sm" @click="restore(b)">{{t('恢复')}}</button></div>
  <p v-if="!S.backups.length" class="muted small">暂无快照。每日+每周+修改前会自动快照，也可立即手动快照。</p></div>
 <div class="card"><h3>{{t('定时任务')}}</h3>
  <div class="row"><input class="inp num u-w-150" v-model="cronForm.expr">
   <input class="inp u-flex-1" v-model="cronForm.objective" placeholder="目标">
   <button class="btn primary" @click="addCron">{{t('添加')}}</button></div>
  <div v-for="c in S.cron" :key="c.id" class="row u-rowline-8">
   <span class="num small">{{c.expr}}</span><span class="small u-flex-1">{{c.objective}}</span>
   <button class="btn sm" @click="cronToggle(c)">{{c.enabled?'停用':'启用'}}</button>
   <button class="btn sm" @click="cronDel(c)">删</button></div></div>
</div>
</template>
