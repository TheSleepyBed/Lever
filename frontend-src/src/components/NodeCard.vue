<script setup>
import {computed} from 'vue'
import {Handle,Position} from '@xyflow/vue'
import {NODE_TYPES,PORT_COLOR,portText,portShort,TASK_ST} from '../lib.js'
import {portsFor,summaryFor,validateNodeParams} from '../nodeSchema.js'
import {t as tr} from '../i18n.js'
const p=defineProps({data:Object,selected:Boolean,preview:Boolean})
const t=()=>NODE_TYPES[p.data.type]||NODE_TYPES.llm
/* Custom node identity comes from its pinned definition snapshot. */
const cdef=()=>p.data.type==='custom'?p.data.config?.custom_definition:null
const headColor=()=>cdef()?.color||t().color
const headLabel=()=>cdef()?((cdef().icon?cdef().icon+' ':'')+cdef().name||'custom')+' · '+(cdef().execution?.kind||tr('定义不完整')):tr(t().label)
const ports=computed(()=>portsFor(p.data))
const multi=computed(()=>ports.value.outputs.length>1)
const summary=computed(()=>summaryFor(p.data))
const errors=computed(()=>validateNodeParams(p.data))
const missing=computed(()=>p.preview?[]:[...(p.data.customPending?[tr('自定义节点待审核（节点库→自定义节点里通过）')]:[]),...(p.data.missingParams||[]).map(m=>tr('缺失：{0}',tr(m.label||m.name))),...errors.value])
/* Failed: full reason + code live in the params panel; the card chip
   carries them as a tooltip so hovering already tells why. */
const failTitle=computed(()=>{const n=p.data
 if(n.status!=='failed')return undefined
 const err=n.error&&typeof n.error==='object'?n.error:(n.output?.error||{})
 const code=err.code||n.error_code||n.output?.data?.error_code||''
 const msg=err.message||(typeof n.error==='string'?n.error:'')||n.error_message
  ||n.failure_reason||n.output?.summary||n.summary||''
 return(tr('失败')+(code?' ['+code+']':'')+(msg?'：'+msg:tr('（点节点在参数栏看详情）'))).slice(0,500)})
/* Handles spread evenly down the card edge; multi-output cards grow
   so each branch handle (condition 真/假, one per classifier
   category) keeps its own labelled row. */
const del=()=>dispatchEvent(new CustomEvent('lever-node-delete',{detail:p.data.id}))
const top=(i,n)=>((i+1)/(n+1)*100)+'%'
const minHeight=computed(()=>{const n=Math.max(ports.value.inputs.length,ports.value.outputs.length)
 return n>2?118+(n-2)*24+'px':undefined})
</script>
<template>
<div class="node" :data-desc="cdef()?.description||tr(t().desc)" :class="{preview,sel:selected&&!preview,jiggle:data.__jiggle&&!preview,run:!preview&&data.status==='running',done:!preview&&['completed','succeeded','ok'].includes(data.status),failed:!preview&&data.status==='failed',waiting:!preview&&['waiting_approval','awaiting_approval','needs_approval'].includes(data.status),multi,missing:!preview&&missing.length}"
 :style="{minHeight:preview?undefined:minHeight,'--glow':headColor()}">
 <template v-for="(port,i) in ports.inputs" :key="'in-'+port.id">
  <span v-if="!preview" class="portlabel in" :style="{top:top(i,ports.inputs.length),color:PORT_COLOR[port.kind]}">{{portShort(port)}}</span>
  <span v-if="preview" class="portdot in" :style="{background:PORT_COLOR[port.kind],top:top(i,ports.inputs.length)}" :title="portText(port)"></span>
  <Handle v-else :id="port.id" type="target" :position="Position.Left" class="port"
   :style="{background:PORT_COLOR[port.kind],top:top(i,ports.inputs.length)}"
   :title="portText(port)"/></template>
 <button v-if="data.__jiggle" class="node-del" :aria-label="tr('删除节点')"
  @pointerdown.stop @click.stop="del">✕</button>
 <div class="head" :style="{background:headColor()}">
   <span class="type">{{headLabel()}}</span><span class="preset num">{{data.type==='custom'?'':(data.preset||'')}}</span>
 </div>
 <div class="body">
   <div class="name">{{data.name}}</div>
   <!-- Preview (picker L3): compact — name + one-line intro only,
        no status pill / elapsed / missing-params. -->
   <div v-if="preview" class="obj preview-obj">{{cdef()?.description||tr(t().desc)||summary}}</div>
   <template v-else>
   <div class="obj">{{summary}}</div>
   <div v-if="['loop','condition_loop'].includes(data.type)" class="obj u-minh-0">
     {{tr('子图 {0} 节点 · 双击进子图',data.config?.subgraph?.nodes?.length||0)}}</div>
   <div v-if="cdef()?.execution?.kind==='subgraph'" class="obj u-minh-0">
     {{tr('Package · 内部 {0} 节点 · 双击进入',cdef().execution.workflow?.nodes?.length||0)}}</div>
   <div v-if="missing.length" class="missingtext">{{missing.join('；')}}{{data.customPending?'':tr('（点节点在参数里填）')}}</div>
   <div class="foot">
     <span class="chip" :class="(TASK_ST[data.status]||[])[1]" :title="failTitle">{{tr((TASK_ST[data.status]||[data.status])[0])}}</span>
     <span v-if="missing.length" class="chip err" :title="missing.join('；')">{{data.customPending?tr('待审核'):tr('参数未填 {0}',missing.length)}}</span>
   </div>
   </template>
 </div>
 <template v-for="(port,i) in ports.outputs" :key="'out-'+port.id">
  <span v-if="!preview" class="portlabel out" :style="{top:top(i,ports.outputs.length),color:PORT_COLOR[port.kind]}">{{portShort(port)}}</span>
  <span v-if="preview" class="portdot out" :style="{background:PORT_COLOR[port.kind],top:top(i,ports.outputs.length)}" :title="portText(port)"></span>
  <Handle v-else :id="port.id" type="source" :position="Position.Right" class="port"
   :style="{background:PORT_COLOR[port.kind],top:top(i,ports.outputs.length)}"
   :title="portText(port)"/>
 </template>
</div>
</template>
<style scoped>
.node{width:236px;background:var(--surface);border:1px solid var(--line);border-radius:var(--radius-14);
 box-shadow:var(--shadow-node);overflow:visible;position:relative;isolation:isolate}
.node.missing{border:2px solid var(--err);box-shadow:var(--shadow-node-missing)}
.missingtext{color:var(--err);font-size:var(--text-11);line-height:1.45;margin:var(--sp-neg-4) var(--sp-0) var(--sp-8);word-break:break-all}
.node{transition:transform var(--dur-350) var(--apple),box-shadow var(--dur-300)}
.node:hover{transform:translateY(-2px);
 box-shadow:0 0 0 2px color-mix(in srgb,var(--glow) 35%,transparent),0 16px 36px var(--shadow-ink-16)}
.node::after{content:attr(data-desc);position:absolute;left:50%;bottom:calc(100% + 10px);
 transform:translateX(-50%) translateY(4px);width:max-content;max-width:240px;
 padding:var(--sp-7) var(--sp-11);border-radius:var(--radius-10);font-size:var(--text-12);line-height:1.45;pointer-events:none;
 background:color-mix(in srgb,var(--ink) 88%,transparent);color:var(--bg);
 opacity:0;z-index:var(--z-8);transition:opacity var(--dur-250),transform var(--dur-250)}
.node:hover::after{opacity:1;transform:translateX(-50%);transition-delay:var(--dur-2000)}
.node.sel{outline:2px solid var(--accent);outline-offset:2px;
 animation:node-selpop var(--dur-450) var(--spring-140)}
@keyframes node-selpop{0%{transform:scale(1)}40%{transform:scale(1.045)}100%{transform:scale(1)}}
.node.jiggle{animation:node-jiggle var(--dur-280) ease-in-out infinite alternate}
@keyframes node-jiggle{from{transform:rotate(-1.1deg)}to{transform:rotate(1.1deg)}}
.node-del{position:absolute;top:-11px;right:-11px;z-index:var(--z-6);width:24px;height:24px;
 border:2px solid var(--white);border-radius:var(--radius-round);background:var(--danger-bright);color:var(--white);
 font-size:var(--text-12);font-weight:800;line-height:1;display:grid;place-items:center;
 cursor:pointer;box-shadow:var(--shadow-node-del);
 animation:node-delpop var(--dur-350) var(--spring-150) both}
.node-del:hover{transform:scale(1.18)}
@keyframes node-delpop{from{transform:scale(0)}}
/* Running: Siri-style rainbow halo — blue/cyan/pink/orange
   mixed with white, flowing around the card edge, hazy diffuse.
   NOT the single node head colour. Done settles to a soft green
   halo; failed pulses red. Elapsed time is NOT shown in the
   card (params panel only). */
@property --ga{syntax:'<angle>';initial-value:0deg;inherits:false}
.node.run{border-color:var(--white-85);
 animation:node-breathe var(--dur-2400) ease-in-out infinite}
.node.run::before{content:"";position:absolute;inset:-13px;border-radius:var(--radius-27);z-index:var(--z-neg-1);
 background:conic-gradient(from var(--ga),
  var(--halo-sky-light) 0deg,var(--cat-custom) 45deg,var(--white) 85deg,var(--halo-blue) 125deg,
  var(--halo-cyan) 170deg,var(--white) 205deg,var(--halo-pink) 240deg,var(--halo-orange) 285deg,
  var(--halo-amber-pale) 320deg,var(--white) 345deg,var(--halo-sky-light) 360deg);
 filter:blur(18px) saturate(1.45);opacity:1;
 animation:node-orbit var(--dur-3600) linear infinite}
.node.run::after{content:"";position:absolute;inset:0;left:0;bottom:auto;width:auto;max-width:none;
 transform:none;transition:none;z-index:var(--z-2);border-radius:var(--radius-14);pointer-events:none;
 padding:var(--sp-2);background:conic-gradient(from var(--ga),
  var(--cat-custom),var(--white),var(--halo-blue),var(--halo-pink),var(--white),var(--halo-orange),var(--halo-amber-pale),var(--cat-custom));
 -webkit-mask:linear-gradient(var(--black) 0 0) content-box,linear-gradient(var(--black) 0 0);
 -webkit-mask-composite:xor;mask-composite:exclude;opacity:.9;
 animation:node-orbit var(--dur-3600) linear infinite}
.node.done{border-color:color-mix(in srgb,var(--status-done) 55%,var(--white));
 box-shadow:var(--shadow-node-done)}
.node.failed{border-color:color-mix(in srgb,var(--danger-strong) 60%,var(--white));
 animation:node-fail var(--dur-1600) ease-in-out infinite}
.node.waiting{border-color:color-mix(in srgb,var(--status-waiting) 60%,var(--white));
 box-shadow:var(--shadow-node-waiting)}
@keyframes node-orbit{to{--ga:360deg}}
@keyframes node-breathe{
 0%,100%{box-shadow:var(--shadow-node-run-a)}
 50%{box-shadow:var(--shadow-node-run-b)}}
@keyframes node-fail{
 0%,100%{box-shadow:var(--shadow-node-fail-a)}
 50%{box-shadow:var(--shadow-node-fail-b)}}
@media (prefers-reduced-motion:reduce){
 .node.run,.node.failed,.node.run::before,.node.run::after,.node.jiggle,.node.sel{animation:none}}
/* head colour bar desaturated; white label text is unaffected */
.head{filter:saturate(.68);position:relative;z-index:var(--z-1);display:flex;justify-content:space-between;align-items:center;color:var(--white);padding:var(--sp-7) var(--sp-13);
 border-radius:var(--radius-13) var(--radius-13) var(--radius-none) var(--radius-none);font-size:var(--text-11-5);font-weight:700;letter-spacing:.03em}
.preset{opacity:.85;font-weight:500;font-size:var(--text-11)}
.body{position:relative;z-index:var(--z-1);background:var(--surface);
 border-radius:var(--radius-none) var(--radius-none) var(--radius-13) var(--radius-13);
 padding:var(--sp-11) var(--sp-58) var(--sp-12) var(--sp-52)}
.node.multi .body{padding-right:var(--sp-76)}
.name{font-weight:750;font-size:var(--text-14-5);letter-spacing:-.01em}
.obj{color:var(--muted);font-size:var(--text-12);margin:var(--sp-4) var(--sp-0) var(--sp-10);display:-webkit-box;-webkit-line-clamp:2;-webkit-box-orient:vertical;overflow:hidden;min-height:34px;word-break:break-all}
.foot{display:flex;justify-content:space-between;align-items:center;gap:var(--sp-8);flex-wrap:wrap}
.meta{color:var(--muted);font-size:var(--text-11)}
.portlabel{position:absolute;z-index:var(--z-3);transform:translateY(-50%);display:inline-flex;align-items:center;gap:var(--sp-3);
 font-size:var(--text-10);font-weight:700;line-height:1;padding:var(--sp-2) var(--sp-6) var(--sp-2) var(--sp-4);border-radius:var(--radius-999);
 background:color-mix(in srgb,var(--surface) 88%,transparent);border:1px solid var(--line);
 pointer-events:none;max-width:64px;white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
.portlabel::before{content:"";flex:none;width:5px;height:5px;border-radius:var(--radius-round);background:currentColor}
.portlabel.in{left:8px;right:auto}
.portlabel.out{right:8px;left:auto}
.portdot.in{left:var(--sp-neg-7)}.portdot.out{right:var(--sp-neg-7)}
.portdot{position:absolute;width:13px;height:13px;border-radius:var(--radius-round);transform:translateY(-50%);border:2.5px solid var(--surface);box-shadow:var(--shadow-knob);z-index:var(--z-3)}
/* Preview (picker L3): about half the canvas card height —
   title bar, name, one-line intro, port dots only. */
.node.preview{width:264px;box-shadow:var(--shadow-node-preview)}
.node.preview .head{padding:var(--sp-5) var(--sp-12);font-size:var(--text-11)}
.node.preview .body{padding:var(--sp-7) var(--sp-30) var(--sp-8) var(--sp-18)}
.node.preview.multi .body{padding-right:var(--sp-30)}
.node.preview .name{font-size:var(--text-13);white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
.node.preview .preview-obj{margin:var(--sp-2) var(--sp-0) var(--sp-0);min-height:0;font-size:var(--text-11-5);line-height:1.4;
 -webkit-line-clamp:1;white-space:nowrap;text-overflow:ellipsis}
.node.preview .portdot{width:11px;height:11px;border-width:2px}
:deep(.port){z-index:var(--z-3);width:13px!important;height:13px!important;border:2.5px solid var(--surface)!important;box-shadow:var(--shadow-knob)}
</style>
