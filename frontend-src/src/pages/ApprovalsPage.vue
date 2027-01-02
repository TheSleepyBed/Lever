<!-- Approval centre page: pending cards + decision history. Decision state/actions are shared with the canvas approval card via store.approvals. -->
<script setup>
import {fmtTime,detailText,shortHash,riskLabel,riskClass,riskChip,expiryText,locField} from '../approvalFormat.js'
import {t} from '../i18n.js'
import {useAppStore} from '../store.js'
const store=useAppStore()
const {S}=store
const {decide,decideBusy,rejectReasons}=store.approvals
</script>
<template>
<div>
 <div class="grid">
  <div v-for="a in S.approvals" :key="a.id" class="card approval-item">
   <div class="row approval-head"><h3>{{locField(a,'title')}}</h3>
    <span class="chip" :class="riskClass(a.risk)">{{riskLabel(a.risk)}}</span>
    <span class="muted small">{{t(a.reversible===false?'不可逆':'可逆')}}</span></div>
   <div class="muted small num approval-meta">{{a.id}}<span v-if="a.task_id||a.task"> · {{t('任务')}} {{a.task_id||a.task}}</span><span v-if="a.role"> · {{a.role}}</span><span v-if="a.workflow_id"> · {{a.workflow_id}}/{{a.node_id}}</span></div>
   <div class="approval-body">
    <details v-if="detailText(a)" class="codebox approval-detail">
     <summary>{{t('详情')}}</summary><pre class="approval-pre">{{detailText(a)}}</pre></details>
    <div class="approval-block"><span class="approval-label">{{t('范围')}}</span>
     <span class="small">{{locField(a,'scope')||t('未声明')}}</span></div>
    <div class="approval-block"><span class="approval-label">{{t('预算')}}</span>
     <span class="small">{{locField(a,'budget')||t('挂起不占模型租约、不堵队列')}}</span></div>
    <div class="approval-block"><span class="approval-label">{{t('文件清单')}}</span>
     <ul v-if="a.files?.length" class="num small approval-list">
      <li v-for="f in a.files" :key="f">{{f}}</li></ul>
     <span v-else class="muted small">{{t('未声明具体文件（按范围执行）')}}</span></div>
    <div class="approval-block"><span class="approval-label">{{t('命令')}}</span>
     <ul v-if="a.commands?.length" class="num small approval-list">
      <li v-for="c in a.commands" :key="c">{{c}}</li></ul>
     <span v-else class="muted small">{{t('无直接命令')}}</span></div>
    <div v-if="a.content_hash||a.hash" class="approval-block">
     <span class="approval-label">{{t('内容哈希')}}</span>
     <span class="small num" :title="a.content_hash||a.hash">{{shortHash(a.content_hash||a.hash)}}</span></div>
    <details v-if="a.code||a.diff||a.risk==='L3'" class="codebox"><summary>{{t('查看代码 / diff（批准前必看）')}}</summary>
     <pre>{{a.diff||a.code||t('（后端未附代码文本：请按文件清单与哈希核对，改一字需重新审批）')}}</pre></details>
    <p class="muted small approval-times">{{t('发起')}} {{fmtTime(a.created_at||a.since)}} · {{t('过期')}} {{expiryText(a)}}</p>
   </div>
   <div class="approval-decide">
    <div class="field"><label>{{t('拒绝原因（拒绝时必填，记入历史）')}}</label>
     <input class="inp" v-model="rejectReasons[a.id]" :placeholder="t('例如：范围太大，先缩小到单个文件')"></div>
    <div class="row"><button class="btn" :class="a.risk==='L3'?'danger':'primary'" :disabled="a.expired||decideBusy[a.id]" @click="decide(a,true)">{{a.risk==='L3'?t('批准一次（高风险）'):t('批准一次')}}</button>
     <button class="btn" :disabled="a.expired||decideBusy[a.id]" @click="decide(a,true,true)">{{t('始终允许此类')}}</button>
     <button class="btn" :disabled="a.expired||decideBusy[a.id]" @click="decide(a,false)">{{t('拒绝')}}</button></div>
   </div>
  </div>
 </div>
 <p v-if="!S.approvals.length" class="muted">{{t('没有待审批。审批挂起不占模型租约、不堵队列。')}}</p>
 <div class="card u-mt-14"><h3>{{t('审批历史（{0}）',S.approvalHistory.length)}}</h3>
  <div v-for="h in S.approvalHistory" :key="h.id+h.decided_at" class="row u-rowline-8"
  >
   <span class="chip" :class="h.status==='approved'?'ok':h.status==='rejected'?'err':'warn'">
    {{t(({approved:'已批准',rejected:'已拒绝',expired:'已过期',cancelled:'已取消'})[h.status]||h.status)}}</span>
   <div class="u-flex-1 u-minw-200"><b>{{locField(h,'title')}}</b>
    <div class="muted small">{{fmtTime(h.decided_at)}} · {{h.decided_by||'—'}}<span v-if="h.reason"> · {{t('原因：')}}{{h.reason}}</span></div>
    <div v-if="h.content_hash||h.hash" class="muted small num" :title="h.content_hash||h.hash">{{shortHash(h.content_hash||h.hash)}}</div></div>
   <span class="chip" :class="riskChip(h.risk)">{{h.risk||'L2'}}</span></div>
  <p v-if="!S.approvalHistory.length" class="muted small">{{t('暂无历史决定。')}}</p></div>
</div>
</template>
<style scoped>
/* Grouping by indent + left rule + spacing, not cards: title
   (risk pill beside it) > meta > indented detail blocks with
   standalone labels > decision zone set apart by a hairline. */
.approval-head{align-items:center}
.approval-head h3{margin:var(--sp-0)}
.approval-meta{margin-top:var(--sp-4)}
.approval-body{margin:var(--sp-14) var(--sp-0) var(--sp-0) var(--sp-14);
 padding-left:var(--sp-16);
 border-left:2px solid color-mix(in srgb,var(--line) 90%,transparent)}
.approval-block{margin-top:var(--sp-12)}
.approval-block:first-child{margin-top:var(--sp-0)}
.approval-label{display:block;font-size:var(--text-11);font-weight:700;
 letter-spacing:.04em;color:var(--muted);margin-bottom:var(--sp-3)}
.approval-list{margin:var(--sp-0);padding-left:var(--sp-18)}
.approval-times{margin:var(--sp-14) var(--sp-0) var(--sp-0)}
.approval-decide{margin-top:var(--sp-24);padding-top:var(--sp-18);
 border-top:1px solid color-mix(in srgb,var(--line) 80%,transparent)}
.approval-decide .field{margin-bottom:var(--sp-12)}
@media(max-width:640px){.approval-body{margin-left:var(--sp-6);
 padding-left:var(--sp-12)}}
</style>
