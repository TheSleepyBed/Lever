<!-- Approval card （审批卡）: pops up at the canvas bottom
     (Muse style, spring rise --dur-550) where the workflow is
     running; queue head only + count, full blast-radius info.
     Decision state/API stays in App; this is the card view. -->
<script setup>
import {riskLabel,riskClass,detailText,shortHash,canAlways,
 approvalSource,expiryText,locField} from '../approvalFormat.js'
import {t} from '../i18n.js'
defineProps({approval:Object,count:Number,busy:Boolean,reason:String})
const emit=defineEmits(['decide','centre','update:reason'])
</script>
<template>
  <div class="approval-dock">
   <div class="approval-card glass-approval"
    :class="'risk-'+riskClass(approval.risk)" role="alertdialog" :aria-label="t('待审批：{0}',locField(approval,'title'))">
    <div class="row">
     <svg class="approval-shield" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true"><path d="M12 3l7 3v6c0 4.4-3 7.4-7 9-4-1.6-7-4.6-7-9V6z"/><path d="M9 12l2 2 4-4"/></svg>
     <h3>{{locField(approval,'title')}}</h3>
     <span class="chip" :class="riskClass(approval.risk)">{{riskLabel(approval.risk)}}</span>
     <span v-if="count>1" class="chip">1 / {{count}}</span>
     <span class="muted small">{{t(approval.reversible===false?'不可逆':'可逆')}}</span></div>
    <div class="muted small">{{approvalSource(approval)}}<span v-if="approval.role"> · {{approval.role}}</span></div>
    <details v-if="detailText(approval)" class="codebox approval-detail">
     <summary>{{t('详情')}}</summary><pre class="approval-pre">{{detailText(approval)}}</pre></details>
    <p class="small u-m-4-0"><b>{{t('范围')}}</b> {{locField(approval,'scope')||t('未声明')}} · {{t('过期')}} {{expiryText(approval)}}</p>
    <ul v-if="approval.files?.length" class="files num"><li v-for="f in approval.files" :key="f">{{f}}</li></ul>
    <ul v-if="approval.commands?.length" class="files num"><li v-for="c in approval.commands" :key="c">{{c}}</li></ul>
    <p v-if="approval.content_hash||approval.hash" class="small num muted u-m-2-0">{{t('哈希')}}
     <span :title="approval.content_hash||approval.hash">{{shortHash(approval.content_hash||approval.hash)}}</span></p>
    <p v-if="approval.expired" class="small u-text-err">{{t('已过期（fail-closed）：不能批准，请拒绝或让 agent 重新发起。')}}</p>
    <div class="field"><input class="inp" :value="reason" @input="emit('update:reason',$event.target.value)"
     :placeholder="t('拒绝原因（拒绝时必填）')" :aria-label="t('拒绝原因')"></div>
    <div class="row">
     <button class="btn sm" :class="approval.risk==='L3'||approval.risk==='L4'?'danger':'primary'"
      :disabled="approval.expired||busy" @click="emit('decide',true)">{{t(approval.risk==='L3'||approval.risk==='L4'?'批准一次（高风险）':'批准一次')}}</button>
     <button v-if="canAlways(approval)" class="btn sm" :disabled="approval.expired||busy"
      @click="emit('decide',true,true)">{{t('始终允许此类')}}</button>
     <button class="btn sm danger-o" :disabled="busy" @click="emit('decide',false)">{{t('拒绝')}}</button>
     <button class="btn sm" @click="emit('centre')">{{t('审批中心')}}</button></div>
   </div>
  </div>
</template>
<style scoped>
/* Approval card docked at canvas bottom (Muse style): pops up
   where the workflow is running, no trip to the approval centre. */
.approval-dock{position:fixed;left:50%;bottom:46px;
 transform:translateX(-50%);z-index:var(--z-60);
 width:min(400px,calc(100vw - 32px));max-height:min(72dvh,560px);overflow:visible}
/* Liquid-glass material: .glass-approval in tokens.css. */
.approval-card{position:relative;overflow:hidden;
 background-clip:padding-box;transform-origin:50% 100%;
 border-radius:var(--radius-21);padding:var(--sp-14) var(--sp-16);
 animation:approval-rise var(--dur-550) var(--apple) both}
@keyframes approval-rise{0%{opacity:0;transform:translateY(56px) scale(.94)}
 60%{opacity:1;transform:translateY(-6px) scale(1.01)}
 100%{opacity:1;transform:translateY(0) scale(1)}}
.approval-card h3{margin:var(--sp-0);font-size:var(--text-14);line-height:1.35;overflow-wrap:anywhere}
.approval-shield{width:28px;height:28px;flex:none;padding:var(--sp-6);border-radius:var(--radius-9);
 background:var(--ink);color:var(--bg)}
.approval-card .files{margin:var(--sp-4) var(--sp-0);padding-left:var(--sp-16);font-size:var(--text-12);
 max-height:72px;overflow:auto;overflow-wrap:anywhere}
.approval-card .approval-detail{margin:var(--sp-6) var(--sp-0)}
.approval-card .approval-detail pre{max-height:140px;overflow:auto;font-size:var(--text-11-5)}
.approval-card .field{margin:var(--sp-8) var(--sp-0)}
.approval-card .btn{border-radius:var(--radius-999)}
@media(max-width:760px){.approval-dock{bottom:calc(104px + env(safe-area-inset-bottom))}}
</style>
