<script setup>
import {computed} from 'vue'
import {Handle,Position} from '@xyflow/vue'
import {NODE_TYPES,PORT_COLOR,portText,portShort,TASK_ST} from '../lib.js'
import {portsFor,summaryFor,validateNodeParams} from '../nodeSchema.js'
import {t as tr} from '../i18n.js'
const p=defineProps({data:Object,selected:Boolean})
const t=()=>NODE_TYPES[p.data.type]||NODE_TYPES.llm
/* Custom node identity comes from its pinned definition snapshot. */
const cdef=()=>p.data.type==='custom'?p.data.config?.custom_definition:null
const headColor=()=>cdef()?.color||t().color
const headLabel=()=>cdef()?cdef().name+' · '+cdef().execution.kind:tr(t().label)
const ports=computed(()=>portsFor(p.data))
const multi=computed(()=>ports.value.outputs.length>1)
const summary=computed(()=>summaryFor(p.data))
const errors=computed(()=>validateNodeParams(p.data))
const missing=computed(()=>[...(p.data.missingParams||[]).map(m=>'缺失：'+(m.label||m.name)),...errors.value])
/* Handles spread evenly down the card edge; multi-output cards grow
   so each branch handle (condition 真/假, one per classifier
   category) keeps its own labelled row. */
const top=(i,n)=>((i+1)/(n+1)*100)+'%'
const minHeight=computed(()=>{const n=Math.max(ports.value.inputs.length,ports.value.outputs.length)
 return n>2?118+(n-2)*24+'px':undefined})
</script>
<template>
<div class="node" :class="{sel:selected,run:data.status==='running',multi,missing:missing.length}"
 :style="{minHeight}">
 <template v-for="(port,i) in ports.inputs" :key="'in-'+port.id">
  <span class="portlabel in" :style="{top:top(i,ports.inputs.length),color:PORT_COLOR[port.kind]}">{{portShort(port)}}</span>
  <Handle :id="port.id" type="target" :position="Position.Left" class="port"
   :style="{background:PORT_COLOR[port.kind],top:top(i,ports.inputs.length)}"
   :title="portText(port)"/></template>
 <div class="head" :style="{background:headColor()}">
   <span class="type">{{headLabel()}}</span><span class="preset num">{{data.type==='custom'?'':(data.preset||'')}}</span>
 </div>
 <div class="body">
   <div class="name">{{data.name}}</div>
   <div class="obj">{{summary}}</div>
   <div v-if="['loop','condition_loop'].includes(data.type)" class="obj" style="min-height:0">
     子图 {{data.config?.subgraph?.nodes?.length||0}} 节点 · 双击进子图</div>
   <div v-if="missing.length" class="missingtext">{{missing.join('；')}}（点节点在参数里填）</div>
   <div class="foot">
     <span class="chip" :class="(TASK_ST[data.status]||[])[1]">{{tr((TASK_ST[data.status]||[data.status])[0])}}</span>
     <span v-if="missing.length" class="chip err" :title="missing.join('；')">参数未填 {{missing.length}}</span>
     <span class="meta num">{{data.meta}}</span>
   </div>
 </div>
 <template v-for="(port,i) in ports.outputs" :key="'out-'+port.id">
  <span class="portlabel out" :style="{top:top(i,ports.outputs.length),color:PORT_COLOR[port.kind]}">{{portShort(port)}}</span>
  <Handle :id="port.id" type="source" :position="Position.Right" class="port"
   :style="{background:PORT_COLOR[port.kind],top:top(i,ports.outputs.length)}"
   :title="portText(port)"/>
 </template>
</div>
</template>
<style scoped>
.node{width:236px;background:var(--surface);border:1px solid var(--line);border-radius:14px;
 box-shadow:0 2px 6px rgba(20,20,30,.08),0 14px 34px rgba(20,20,30,.10);overflow:visible;position:relative}
.node.missing{border:2px solid var(--err,#d92d20);box-shadow:0 0 0 2px color-mix(in srgb,var(--err,#d92d20) 35%,transparent),0 14px 34px rgba(20,20,30,.12)}
.missingtext{color:var(--err,#d92d20);font-size:11px;line-height:1.45;margin:-4px 0 8px;word-break:break-all}
.node.sel{outline:2px solid var(--accent);outline-offset:2px}
.node.run{box-shadow:0 0 0 2px color-mix(in srgb,var(--warn) 55%,transparent),0 14px 34px rgba(20,20,30,.12)}
.head{display:flex;justify-content:space-between;align-items:center;color:#fff;padding:7px 13px;
 border-radius:13px 13px 0 0;font-size:11.5px;font-weight:700;letter-spacing:.03em}
.preset{opacity:.85;font-weight:500;font-size:11px}
.body{padding:11px 58px 12px 52px}
.node.multi .body{padding-right:76px}
.name{font-weight:750;font-size:14.5px;letter-spacing:-.01em}
.obj{color:var(--muted);font-size:12px;margin:4px 0 10px;display:-webkit-box;-webkit-line-clamp:2;-webkit-box-orient:vertical;overflow:hidden;min-height:34px;word-break:break-all}
.foot{display:flex;justify-content:space-between;align-items:center;gap:8px;flex-wrap:wrap}
.meta{color:var(--muted);font-size:11px}
.portlabel{position:absolute;transform:translateY(-50%);display:inline-flex;align-items:center;gap:3px;
 font-size:10px;font-weight:700;line-height:1;padding:2px 6px 2px 4px;border-radius:999px;
 background:color-mix(in srgb,var(--surface) 88%,transparent);border:1px solid var(--line);
 pointer-events:none;max-width:64px;white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
.portlabel::before{content:"";flex:none;width:5px;height:5px;border-radius:50%;background:currentColor}
.portlabel.in{left:8px;right:auto}
.portlabel.out{right:8px;left:auto}
:deep(.port){width:13px!important;height:13px!important;border:2.5px solid var(--surface)!important;box-shadow:0 1px 4px rgba(0,0,0,.25)}
</style>
