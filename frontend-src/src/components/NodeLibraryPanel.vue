<!-- Node library panel （节点库二三级）: level 2 = categories
     hugging the dock, level 3 = node selection beside it
     (canvas NodeCard in preview mode; hover 2s shows the简介
     tip via --dur-2000). Pointer leaving both levels >0.5s
     closes ONLY level 3; level 2 stays until + or Esc.
     Custom category embeds CustomNodePanel. Open/close,
     anchors and durations: panel manager. -->
<script setup>
import {computed} from 'vue'
import {useCanvasStore,isEditable} from '../canvasStore.js'
import {durationMs,pickerPanelStyle,pickerL3Width} from '../panelManager.js'
import {NODE_TYPES,NODE_CATEGORIES} from '../lib.js'
import {t} from '../i18n.js'
import NodeCard from './NodeCard.vue'
import CustomNodePanel from './CustomNodePanel.vue'
import './panelShell.css'
const store=useCanvasStore(),panels=store.panels
const types=computed(()=>NODE_CATEGORIES
 .find(c=>c.id===store.pickerCat)?.types||[])
const styleFor=level=>pickerPanelStyle({level,wrap:store.wrapSize,
 dockRect:store.dockRect,edge:store.dock.edge,
 l3Width:pickerL3Width(store.pickerCat,store.wrapSize.w),
 anchorY:panels.anchor('picker-l3')?.y??60})
const l2Style=computed(()=>styleFor(2))
const l3Style=computed(()=>styleFor(3))
let leaveTimer=null
function pickerEnter(){clearTimeout(leaveTimer)}
function pickerLeave(){clearTimeout(leaveTimer)
 leaveTimer=setTimeout(()=>{
  const ae=document.activeElement
  if(ae&&ae.closest?.('.picker-l3')&&isEditable(ae))return
  panels.close('picker-l3')},durationMs('pickerLeave'))}
function pickCategory(id,ev){
 pickerEnter()
 const el=ev?.currentTarget
 if(el)panels.setAnchor('picker-l3',
  {y:el.offsetTop+el.offsetHeight/2})
 if(store.pickerCat!==id){panels.cancelClose('picker-l3');store.pickerCat=id}
 if(id==='custom')store.custom?.load()}
</script>
<template>
 <!-- Level 2: node categories, hugging the dock. Level 3: node
      selection beside it at capability-panel width; node cards are
      the canvas NodeCard itself in preview mode. -->
 <nav v-if="panels.isOpen('picker')" class="picker-l2 glass" :class="{closing:panels.closing('picker')}"
  :style="l2Style" :aria-label="t('节点类别')"
  @mouseenter="pickerEnter" @mouseleave="pickerLeave">
  <button v-for="c in NODE_CATEGORIES.filter(c=>c.id!=='custom')" :key="c.id"
   class="catcapsule" :class="{on:store.pickerCat===c.id}"
   :style="{'--cat':c.color}"
   @click="pickCategory(c.id,$event)" @mouseenter="pickCategory(c.id,$event)">
   <i class="catdot"></i>{{t(c.label)}}<span class="num">{{c.types.length+store.custom.defs.filter(d=>d.category===c.id).length}}</span></button>
  <button class="catcapsule catcustom u-cat-custom" :class="{on:store.pickerCat==='custom'}"
  
   @click="pickCategory('custom',$event)" @mouseenter="pickCategory('custom',$event)">
   <i class="catdot"></i>{{t('自定义节点')}}<span class="num">{{store.custom.defs.length}}</span></button>
 </nav>
 <section v-if="panels.isOpen('picker')&&store.pickerCat" class="picker-l3 glass"
  :class="{closing:panels.closing('picker-l3'),custom:store.pickerCat==='custom'}"
  :style="l3Style" :aria-label="t('节点选择')"
  @mouseenter="pickerEnter" @mouseleave="pickerLeave">
  <template v-if="store.pickerCat!=='custom'">
   <div class="pickerlist">
    <div v-for="k in types" :key="k" class="pickwrap" :data-tip="t(NODE_TYPES[k].desc)"
     @click="store.actions.addNode(k)">
     <NodeCard preview :data="{id:'pick-'+k,type:k,name:t(NODE_TYPES[k].label),
      objective:t(NODE_TYPES[k].desc),status:'queued',preset:'',config:{}}"/></div>
    <div v-for="def in store.custom.defs.filter(d=>d.category===store.pickerCat)" :key="def.id"
     class="pickwrap" :data-tip="def.description||def.name" @click="store.custom.add(def)">
     <NodeCard preview :data="{id:'pick-'+def.id,type:'custom',name:def.name,
      objective:def.description||def.name,status:'queued',preset:def.id,
      config:{custom_definition:def}}"/></div>
   </div>
  </template>
  <template v-else><CustomNodePanel/></template>
 </section>
</template>
<style scoped>
.picker-l2{position:absolute;z-index:var(--z-41);display:flex;flex-direction:column;gap:var(--sp-8);
 padding:var(--sp-12);border-radius:var(--r-panel);overflow-y:auto;scrollbar-width:thin;
 animation:panelIn var(--dur-280) var(--apple) both}
.picker-l3{position:absolute;z-index:var(--z-40);padding:var(--sp-14);border-radius:var(--r-panel);
 overflow-y:auto;scrollbar-width:thin;animation:panelIn var(--dur-240) var(--apple) both}
/* Custom-node studio is a form panel: raise glass opacity so the
   canvas colour-glow blobs behind it don't bleed through dirty. */
.picker-l3.custom{background:var(--glass-liquid-bg-custom)}
.catcapsule{display:flex;align-items:center;gap:var(--sp-7);width:100%;
 border:1px solid color-mix(in srgb,var(--ink) 10%,transparent);
 background:color-mix(in srgb,var(--surface) 55%,transparent);color:var(--muted);
 border-radius:var(--r-pill);padding:var(--sp-9) var(--sp-14);font-weight:650;font-size:var(--text-13);cursor:pointer;
 transition:background var(--dur-300),color var(--dur-300),transform var(--dur-350) var(--apple),box-shadow var(--dur-300)}
.catcapsule .num{margin-left:auto;font-size:var(--text-11);opacity:.75}
.catdot{flex:none;width:8px;height:8px;border-radius:var(--radius-round);background:var(--cat)}
.catcapsule:hover{transform:translateY(-1px) scale(1.03);color:var(--ink);
 box-shadow:0 6px 16px color-mix(in srgb,var(--cat) 35%,transparent)}
.catcapsule.on{background:var(--cat);color:var(--white);border-color:transparent;
 transform:scale(1.04);box-shadow:0 8px 20px color-mix(in srgb,var(--cat) 45%,transparent)}
.catcapsule.on .catdot{background:var(--white)}
.catcustom{margin-top:auto;background:var(--cat-custom);color:var(--white);border-color:transparent}
.catcustom.on{background:var(--cat-custom-strong)}
.catcustom .catdot{background:var(--white)}
.pickerlist{display:flex;flex-direction:column;align-items:center;gap:var(--sp-12);padding:var(--sp-4) var(--sp-2)}
.pickwrap{position:relative;cursor:pointer;border-radius:var(--r-card);
 transition:transform var(--dur-350) var(--apple)}
.pickwrap:hover{transform:translateY(-3px) scale(1.02)}
.pickwrap:hover .node{border-color:var(--accent);
 box-shadow:var(--shadow-pick-hover)}
.pickwrap:active{transform:scale(.97)}
.pickwrap::after{content:attr(data-tip);position:absolute;left:50%;bottom:calc(100% + 8px);
 transform:translateX(-50%) translateY(4px);width:max-content;max-width:220px;
 padding:var(--sp-7) var(--sp-11);border-radius:var(--radius-10);font-size:var(--text-12);line-height:1.45;pointer-events:none;
 background:color-mix(in srgb,var(--ink) 88%,transparent);color:var(--bg);
 opacity:0;z-index:var(--z-5);transition:opacity var(--dur-250),transform var(--dur-250)}
.pickwrap:hover::after{opacity:1;transform:translateX(-50%);transition-delay:var(--dur-2000)}
@media(max-width:900px){.picker-l3{max-width:calc(100% - 190px)}}
@media(max-width:820px){.picker-l2{padding:var(--sp-8)}}
</style>
