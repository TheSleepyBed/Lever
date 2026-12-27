<script setup>
import {Handle,Position} from '@xyflow/vue'
import {NODE_TYPES,PORT_COLOR,PORT_LABEL,TASK_ST} from '../lib.js'
import {t as tr} from '../i18n.js'
const p=defineProps({data:Object,selected:Boolean})
const t=()=>NODE_TYPES[p.data.type]||NODE_TYPES.llm
</script>
<template>
<div class="node" :class="{sel:selected,run:data.status==='running'}">
 <Handle type="target" :position="Position.Left" class="port"
   :style="{background:PORT_COLOR[t().inn]}" :title="PORT_LABEL[t().inn]"/>
 <div class="head" :style="{background:t().color}">
   <span class="type">{{tr(t().label)}}</span><span class="preset num">{{data.preset||''}}</span>
 </div>
 <div class="body">
   <div class="name">{{data.name}}</div>
   <div class="obj">{{data.objective}}</div>
   <div v-if="['loop','condition_loop'].includes(data.type)" class="obj" style="min-height:0">
     子图 {{data.config?.subgraph?.nodes?.length||0}} 节点 · 双击进子图</div>
   <div class="foot">
     <span class="chip" :class="(TASK_ST[data.status]||[])[1]">{{tr((TASK_ST[data.status]||[data.status])[0])}}</span>
     <span class="meta num">{{data.meta}}</span>
   </div>
 </div>
 <Handle type="source" :position="Position.Right" class="port"
   :style="{background:PORT_COLOR[t().out]}" :title="PORT_LABEL[t().out]"/>
</div>
</template>
<style scoped>
.node{width:236px;background:var(--surface);border:1px solid var(--line);border-radius:14px;
 box-shadow:0 2px 6px rgba(20,20,30,.08),0 14px 34px rgba(20,20,30,.10);overflow:visible;position:relative}
.node.sel{outline:2px solid var(--accent);outline-offset:2px}
.node.run{box-shadow:0 0 0 2px color-mix(in srgb,var(--warn) 55%,transparent),0 14px 34px rgba(20,20,30,.12)}
.head{display:flex;justify-content:space-between;align-items:center;color:#fff;padding:7px 13px;
 border-radius:13px 13px 0 0;font-size:11.5px;font-weight:700;letter-spacing:.03em}
.preset{opacity:.85;font-weight:500;font-size:11px}
.body{padding:11px 14px 12px}
.name{font-weight:750;font-size:14.5px;letter-spacing:-.01em}
.obj{color:var(--muted);font-size:12px;margin:4px 0 10px;display:-webkit-box;-webkit-line-clamp:2;-webkit-box-orient:vertical;overflow:hidden;min-height:34px}
.foot{display:flex;justify-content:space-between;align-items:center;gap:8px}
.meta{color:var(--muted);font-size:11px}
:deep(.port){width:13px!important;height:13px!important;border:2.5px solid var(--surface)!important;box-shadow:0 1px 4px rgba(0,0,0,.25)}
</style>
