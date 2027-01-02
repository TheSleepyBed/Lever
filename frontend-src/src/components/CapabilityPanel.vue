<!-- Capability panel （能力面板）: missing capabilities / models /
     selected-node params, in the same liquid-glass shell as
     recipes. Hard switch: once open it stays pinned — no
     backdrop, so clicking the canvas / other nodes / other
     dock buttons never closes it (node clicks just re-target
     the params tab via `sel`). Only its dock toggle, its x,
     another dock panel (panel-manager mutual exclusion), or
     leaving the canvas view closes it. Open state is owned by
     App (sideOpen prop, registered as the 'cap' panel). -->
<script setup>
import {computed} from 'vue'
import {useCanvasStore} from '../canvasStore.js'
import {dockPanelStyle} from '../panelManager.js'
import {t} from '../i18n.js'
import NodeParams from './NodeParams.vue'
import './panelShell.css'
defineProps({open:Boolean,missing:Array,models:Array,sel:Object})
const emit=defineEmits(['install','make','toast','delete',
 'fill-param','enter-subgraph','export-subgraph','change'])
const store=useCanvasStore(),panels=store.panels
const style=computed(()=>dockPanelStyle({wrap:store.wrapSize,
 dockRect:store.dockRect,edge:store.dock.edge,
 maxWidth:320,minWidthVert:170,minWidthHoriz:190}))
async function copyMissingName(m){
 try{await navigator.clipboard.writeText(m.name)
  emit('toast',t('已复制名称，去市场搜索：{0}',m.name))}
 catch(e){emit('toast',t('复制失败，请手动复制：{0}',m.name))}}
</script>
<template>
 <!-- no backdrop: hard switch, clicks elsewhere (canvas, nodes,
      dock) must not close the pinned capability panel -->
 <section v-if="open" class="cappanel dockpanel glass" :class="{closing:panels.closing('cap')}" :style="style"
  :aria-label="t('能力面板')">
  <header class="dockpanel-head">
   <b>{{t('能力面板')}}</b>
   <span class="chip num" :class="missing.length?'err':'ok'">{{missing.length?t('缺失')+' '+missing.length:t('均已加载')}}</span>
   <button class="dockpanel-x" :aria-label="t('关闭')" @click="panels.close('cap')">×</button>
  </header>
  <div class="captabs">
    <button :class="{on:store.tab==='missing'}" @click="store.tab='missing'">{{t('缺失能力')}}({{missing.length}})</button>
    <button :class="{on:store.tab==='models'}" @click="store.tab='models'">{{t('引用模型')}}({{models.length}})</button>
    <button :class="{on:store.tab==='params'}" @click="store.tab='params'">{{t('节点参数')}}</button>
  </div>
  <div class="cappane">
   <div v-if="store.tab==='missing'" class="pane">
    <p v-if="!missing.length"><span class="chip ok">{{t('所需节点均已加载')}}</span></p>
    <p v-if="!missing.length" class="muted small">{{t('图引用的 skill / MCP / preset / 模型与本机清单核对无缺失，运行已解锁。')}}</p>
    <div v-for="m in missing" :key="m.name" class="miss">
      <b>{{m.name}}</b><span class="chip warn">{{t('引用')}} ×{{m.refs}}</span>
      <div class="muted small">{{m.kind}}<span v-if="m.version"> · {{m.version}}</span><span v-if="m.source"> · {{m.source}}</span></div>
      <div class="row u-mt-8">
       <button v-if="m.source" class="btn sm" @click="emit('install',m)">{{t('一键安装')}}</button>
       <button class="btn sm" @click="copyMissingName(m)">{{t('复制名称')}}</button>
       <button class="btn sm dark" @click="emit('make',m)">{{t('让模型现做')}}</button>
      </div>
    </div>
   </div>
   <div v-else-if="store.tab==='models'" class="pane">
    <div v-for="m in models" :key="m.name" class="miss"><b class="num">{{m.name}}</b>
     <span class="chip" :class="m.available?'ok':'err'">{{t(m.available?'可用':'缺失')}}</span>
     <div class="muted small">{{t(m.where)}} · {{t('引用')}} ×{{m.refs}}</div></div>
    <p v-if="!models.length" class="muted">{{t('尚未配置模型，去设置侧栏填 API。')}}</p>
   </div>
   <div v-else class="pane">
    <NodeParams v-if="sel" :key="sel.id" :node="sel" @delete="emit('delete')" @fill-param="emit('fill-param',$event)"
     @enter-subgraph="emit('enter-subgraph',$event)" @export-subgraph="emit('export-subgraph',$event)"
     @change="emit('change')"/>
    <p v-else class="muted">{{t('点一个节点看参数。')}}</p>
   </div>
  </div>
 </section>
</template>
<style scoped>
.pane{padding:var(--sp-14) var(--sp-2);animation:paneIn var(--dur-400) var(--spring-115) both}
.miss{border-top:1px solid color-mix(in srgb,var(--line) 80%,transparent);padding:var(--sp-12) var(--sp-0);margin-bottom:var(--sp-4)}
.cappanel{z-index:var(--z-27);
 /* near-opaque, barely-saturated backdrop: the liquid-glass
    saturate(1.8) recipe turned nodes behind the panel into a
    decorative pink/green gradient wash at its foot */
 background:color-mix(in srgb,var(--surface) 96%,transparent);
 backdrop-filter:blur(18px) saturate(1.05);
 -webkit-backdrop-filter:blur(18px) saturate(1.05)}
.cappanel::before{display:none}
.captabs{position:relative;display:flex;gap:var(--sp-4);padding:var(--sp-8) var(--sp-10) var(--sp-0);flex:none}
.captabs button{flex:1;border:0;background:transparent;color:var(--muted);font-size:var(--text-12);
font-weight:650;padding:var(--sp-6) var(--sp-2);border-radius:var(--radius-9);white-space:nowrap;
transition:background var(--dur-250),color var(--dur-250),filter var(--dur-250),transform var(--dur-350) var(--spring-140)}
.captabs button:hover{filter:brightness(.94);color:var(--ink)}
.captabs button.on{background:color-mix(in srgb,var(--ink) 10%,transparent);color:var(--ink)}
.captabs button:active{transform:scale(.96)}
.cappane{position:relative;flex:1;min-height:0;overflow-y:auto;padding:var(--sp-4) var(--sp-12) var(--sp-12);scrollbar-width:thin}
.cappanel .miss:first-child{border-top:0}
</style>
