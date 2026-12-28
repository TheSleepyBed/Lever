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
/* Failed: full reason + code live in the params panel; the card chip
   carries them as a tooltip so hovering already tells why. */
const failTitle=computed(()=>{const n=p.data
 if(n.status!=='failed')return undefined
 const err=n.error&&typeof n.error==='object'?n.error:(n.output?.error||{})
 const code=err.code||n.error_code||n.output?.data?.error_code||''
 const msg=err.message||(typeof n.error==='string'?n.error:'')||n.error_message
  ||n.failure_reason||n.output?.summary||n.summary||''
 return('失败'+(code?' ['+code+']':'')+(msg?'：'+msg:'（点节点在参数栏看详情）')).slice(0,500)})
/* Handles spread evenly down the card edge; multi-output cards grow
   so each branch handle (condition 真/假, one per classifier
   category) keeps its own labelled row. */
const top=(i,n)=>((i+1)/(n+1)*100)+'%'
const minHeight=computed(()=>{const n=Math.max(ports.value.inputs.length,ports.value.outputs.length)
 return n>2?118+(n-2)*24+'px':undefined})
</script>
<template>
<div class="node" :class="{sel:selected,run:data.status==='running',done:['completed','succeeded','ok'].includes(data.status),failed:data.status==='failed',waiting:['waiting_approval','awaiting_approval','needs_approval'].includes(data.status),multi,missing:missing.length}"
 :style="{minHeight,'--glow':headColor()}">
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
     <span class="chip" :class="(TASK_ST[data.status]||[])[1]" :title="failTitle">{{tr((TASK_ST[data.status]||[data.status])[0])}}</span>
     <span v-if="missing.length" class="chip err" :title="missing.join('；')">参数未填 {{missing.length}}</span>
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
/* Running: Siri-style rainbow halo — blue/violet/pink/orange
   mixed with white, flowing around the card edge, hazy diffuse.
   NOT the single node head colour. Done settles to a soft green
   halo; failed pulses red. Elapsed time is NOT shown in the
   card (params panel only). */
@property --ga{syntax:'<angle>';initial-value:0deg;inherits:false}
.node.run{border-color:rgba(255,255,255,.85);
 animation:node-breathe 2.4s ease-in-out infinite}
.node.run::before{content:"";position:absolute;inset:-13px;border-radius:27px;z-index:-1;
 background:conic-gradient(from var(--ga),
  #7dd3fc 0deg,#38bdf8 45deg,#ffffff 85deg,#a78bfa 125deg,
  #e879f9 170deg,#ffffff 205deg,#f472b6 240deg,#fb923c 285deg,
  #fde68a 320deg,#ffffff 345deg,#7dd3fc 360deg);
 filter:blur(18px) saturate(1.45);opacity:1;
 animation:node-orbit 3.6s linear infinite}
.node.run::after{content:"";position:absolute;inset:0;border-radius:14px;pointer-events:none;
 padding:2px;background:conic-gradient(from var(--ga),
  #38bdf8,#ffffff,#a78bfa,#f472b6,#ffffff,#fb923c,#fde68a,#38bdf8);
 -webkit-mask:linear-gradient(#000 0 0) content-box,linear-gradient(#000 0 0);
 -webkit-mask-composite:xor;mask-composite:exclude;opacity:.9;
 animation:node-orbit 3.6s linear infinite}
.node.done{border-color:color-mix(in srgb,#22a06b 55%,#fff);
 box-shadow:0 0 0 2px color-mix(in srgb,#22a06b 28%,transparent),0 0 22px color-mix(in srgb,#22a06b 35%,#fff),0 14px 34px rgba(20,20,30,.10)}
.node.failed{border-color:color-mix(in srgb,#d92d20 60%,#fff);
 animation:node-fail 1.6s ease-in-out infinite}
.node.waiting{border-color:color-mix(in srgb,#e8a13a 60%,#fff);
 box-shadow:0 0 0 2px color-mix(in srgb,#e8a13a 30%,transparent),0 0 18px color-mix(in srgb,#e8a13a 32%,#fff),0 14px 34px rgba(20,20,30,.10)}
@keyframes node-orbit{to{--ga:360deg}}
@keyframes node-breathe{
 0%,100%{box-shadow:0 0 0 2px rgba(255,255,255,.75),-14px -8px 34px rgba(56,189,248,.45),14px -6px 34px rgba(167,139,250,.45),12px 12px 38px rgba(244,114,182,.42),-12px 12px 38px rgba(251,146,60,.40),0 14px 34px rgba(20,20,30,.12)}
 50%{box-shadow:0 0 0 3px rgba(255,255,255,.9),-20px -12px 52px rgba(56,189,248,.60),20px -10px 52px rgba(232,121,249,.55),18px 18px 56px rgba(244,114,182,.55),-18px 18px 56px rgba(251,191,36,.52),0 14px 34px rgba(20,20,30,.12)}}
@keyframes node-fail{
 0%,100%{box-shadow:0 0 0 2px color-mix(in srgb,#d92d20 35%,transparent),0 0 14px color-mix(in srgb,#d92d20 30%,#fff),0 14px 34px rgba(20,20,30,.10)}
 50%{box-shadow:0 0 0 3px color-mix(in srgb,#d92d20 55%,transparent),0 0 28px color-mix(in srgb,#d92d20 50%,#fff),0 14px 34px rgba(20,20,30,.10)}}
@media (prefers-reduced-motion:reduce){
 .node.run,.node.failed,.node.run::before,.node.run::after{animation:none}}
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
