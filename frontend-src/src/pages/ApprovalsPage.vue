<!-- Approval centre page: pending cards + decision history. Decision state/actions are shared with the canvas approval card via store.approvals. -->
<script setup>
import {fmtTime,detailText,shortHash,riskLabel,riskClass,riskChip,expiryText} from '../approvalFormat.js'
import {t} from '../i18n.js'
import {useAppStore} from '../store.js'
const store=useAppStore()
const {S}=store
const {decide,decideBusy,rejectReasons}=store.approvals
</script>
<template>
<div>
 <div class="grid c2">
  <div v-for="a in S.approvals" :key="a.id" class="card">
   <div class="row"><h3 class="u-flex-1">{{a.title}}</h3>
    <span class="chip" :class="riskClass(a.risk)">{{riskLabel(a.risk)}}</span>
    <span class="chip">{{a.reversible===false?'不可逆':'可逆'}}</span></div>
   <div class="muted small num">{{a.id}}<span v-if="a.task_id||a.task"> · 任务 {{a.task_id||a.task}}</span><span v-if="a.role"> · {{a.role}}</span><span v-if="a.workflow_id"> · {{a.workflow_id}}/{{a.node_id}}</span></div>
   <details v-if="detailText(a)" class="codebox approval-detail">
    <summary>详情</summary><pre class="approval-pre">{{detailText(a)}}</pre></details>
   <p class="small"><b>{{t('范围')}}</b> {{a.scope||'未声明'}}<br><b>{{t('预算')}}</b> {{a.budget||'挂起不占模型租约、不堵队列'}}</p>
   <div class="small"><b>文件清单</b>
    <ul v-if="a.files?.length" class="num u-m-4-0 u-pl-18">
     <li v-for="f in a.files" :key="f">{{f}}</li></ul>
    <span v-else class="muted"> 未声明具体文件（按范围执行）</span></div>
   <div class="small"><b>命令</b>
    <ul v-if="a.commands?.length" class="num u-m-4-0 u-pl-18">
     <li v-for="c in a.commands" :key="c">{{c}}</li></ul>
    <span v-else class="muted"> 无直接命令</span></div>
   <p v-if="a.content_hash||a.hash" class="small num"><b>内容哈希</b>
    <span :title="a.content_hash||a.hash">{{shortHash(a.content_hash||a.hash)}}</span></p>
   <details v-if="a.code||a.diff||a.risk==='L3'" class="codebox"><summary>{{t('查看代码 / diff（批准前必看）')}}</summary>
    <pre>{{a.diff||a.code||'（后端未附代码文本：请按文件清单与哈希核对，改一字需重新审批）'}}</pre></details>
   <p class="muted small">发起 {{fmtTime(a.created_at||a.since)}} · 过期 {{expiryText(a)}}</p>
   <div class="field"><label>拒绝原因（拒绝时必填，记入历史）</label>
    <input class="inp" v-model="rejectReasons[a.id]" placeholder="例如：范围太大，先缩小到单个文件"></div>
   <div class="row"><button class="btn" :class="a.risk==='L3'?'danger':'primary'" :disabled="a.expired||decideBusy[a.id]" @click="decide(a,true)">{{a.risk==='L3'?t('批准一次（高风险）'):t('批准一次')}}</button>
    <button class="btn" :disabled="a.expired||decideBusy[a.id]" @click="decide(a,true,true)">始终允许此类</button>
    <button class="btn" :disabled="a.expired||decideBusy[a.id]" @click="decide(a,false)">{{t('拒绝')}}</button></div>
  </div>
 </div>
 <p v-if="!S.approvals.length" class="muted">{{t('没有待审批。审批挂起不占模型租约、不堵队列。')}}</p>
 <div class="card u-mt-14"><h3>审批历史（{{S.approvalHistory.length}}）</h3>
  <div v-for="h in S.approvalHistory" :key="h.id+h.decided_at" class="row u-rowline-8"
  >
   <span class="chip" :class="h.status==='approved'?'ok':h.status==='rejected'?'err':'warn'">
    {{({approved:'已批准',rejected:'已拒绝',expired:'已过期',cancelled:'已取消'})[h.status]||h.status}}</span>
   <div class="u-flex-1 u-minw-200"><b>{{h.title}}</b>
    <div class="muted small">{{fmtTime(h.decided_at)}} · {{h.decided_by||'—'}}<span v-if="h.reason"> · 原因：{{h.reason}}</span></div>
    <div v-if="h.content_hash||h.hash" class="muted small num" :title="h.content_hash||h.hash">{{shortHash(h.content_hash||h.hash)}}</div></div>
   <span class="chip" :class="riskChip(h.risk)">{{h.risk||'L2'}}</span></div>
  <p v-if="!S.approvalHistory.length" class="muted small">暂无历史决定。</p></div>
</div>
</template>
