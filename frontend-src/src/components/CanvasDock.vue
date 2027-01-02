<!-- Canvas dock (dock 工具栏): floating liquid-glass toolbar.
     Drag by the grip, snaps to the nearest canvas edge on
     release; expands downward from the grip in the upper half
     and upward in the lower half (left/right when docked
     top/bottom). Dock state lives in the canvas store; panel
     toggles go through the panel manager (mutual exclusion). -->
<script setup>
import {computed,nextTick,onBeforeUnmount} from 'vue'
import {useCanvasStore} from '../canvasStore.js'
import {t} from '../i18n.js'
const props=defineProps({missingCount:Number,sideOpen:Boolean,
 stackLength:Number})
const emit=defineEmits(['templates','example','run','toast','import'])
const store=useCanvasStore(),panels=store.panels,dock=store.dock
const dockVertical=computed(()=>dock.edge==='left'||dock.edge==='right')
const expandBack=computed(()=>dockVertical.value
 ?dock.along>store.wrapSize.h*.55:dock.along>store.wrapSize.w*.55)
/* Dock scale: settings slider (default 1.3), live via window event. */
const onDockScale=e=>{store.dockScale=e.detail;nextTick(store.measureDock)}
addEventListener('pa-dock-scale',onDockScale)
onBeforeUnmount(()=>removeEventListener('pa-dock-scale',onDockScale))
const dockStyle=computed(()=>{
 if(store.dragging)return{left:store.dragging.x+'px',top:store.dragging.y+'px',
  transform:'translate(-50%,-'+(17*store.dockScale/1.3)+'px)'}
 const lim=(dockVertical.value?store.wrapSize.h:store.wrapSize.w)-24
 const a=Math.max(24,Math.min(dock.along,lim)),s={[dock.edge]:'12px'}
 if(dockVertical.value){if(expandBack.value)s.bottom=(store.wrapSize.h-a-17*store.dockScale/1.3)+'px';else s.top=(a-17*store.dockScale/1.3)+'px'}
 else if(expandBack.value)s.right=(store.wrapSize.w-a-17*store.dockScale/1.3)+'px';else s.left=(a-17*store.dockScale/1.3)+'px'
 return s})
function toggleDock(){dock.collapsed=!dock.collapsed;store.persistDock()
 if(panels.isOpen('recipes')||props.sideOpen)
  {nextTick(store.measureDock);setTimeout(store.measureDock,600)}}
function dockDragStart(e){
 if(e.button!==undefined&&e.button!==0)return
 e.preventDefault()
 if(panels.isOpen('recipes'))panels.close('recipes')
 if(panels.isOpen('picker'))panels.close('picker')
 /* capability panel is a hard switch: dragging the dock does not
    close it; it re-hugs the dock on drop (measureDock in `up`) */
 const r=store.wrapEl.getBoundingClientRect()
 const move=ev=>{store.dragging={
  x:Math.max(20,Math.min(r.width-20,ev.clientX-r.left)),
  y:Math.max(20,Math.min(r.height-20,ev.clientY-r.top))}}
 move(e)
 const up=()=>{removeEventListener('pointermove',move)
  removeEventListener('pointerup',up)
  const p=store.dragging;store.dragging=null;if(!p)return
  const d={left:p.x,right:r.width-p.x,top:p.y,bottom:r.height-p.y}
  dock.edge=Object.entries(d).sort((x,y)=>x[1]-y[1])[0][0]
  dock.along=(dock.edge==='left'||dock.edge==='right')?p.y:p.x
  store.persistDock();if(props.sideOpen)nextTick(store.measureDock)}
 addEventListener('pointermove',move);addEventListener('pointerup',up)}
</script>
<template>
 <nav class="dock glass" :ref="el=>store.dockEl=el" :class="{vert:dockVertical,rev:expandBack,collapsed:dock.collapsed,dragging:!!dragging}"
   :style="dockStyle" :aria-label="t('工作流工具')">
  <button class="dockbtn grip" :aria-label="t('拖动工具列（松手吸附边框）')" @pointerdown="dockDragStart">
   <svg viewBox="0 0 24 24" fill="currentColor"><circle cx="9" cy="5" r="1.7"/><circle cx="15" cy="5" r="1.7"/><circle cx="9" cy="12" r="1.7"/><circle cx="15" cy="12" r="1.7"/><circle cx="9" cy="19" r="1.7"/><circle cx="15" cy="19" r="1.7"/></svg>
   <span class="tip">{{t('拖动 · 松手吸附边框')}}</span></button>
  <button class="dockbtn add" :class="{on:panels.isOpen('picker')}" :aria-label="t('添加节点')"
   @click="panels.toggle('picker')">
   <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.6" stroke-linecap="round"><path d="M12 4.5v15M4.5 12h15"/></svg>
   <span class="tip">{{t('添加节点')}}</span></button>
  <button class="dockbtn tpl" :aria-label="t('模板库')" @click="store.recipes.currentRecipe=null;if(panels.isOpen('picker'))panels.close('picker');emit('templates')">
   <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M8.5 3.5h11a1 1 0 0 1 1 1v11"/><rect x="3.5" y="8.5" width="13" height="12" rx="2.5"/><path d="M7 12.5h6M7 16h4"/></svg>
   <span class="tip">{{t('模板库')}}</span></button>
  <button class="dockbtn cap" :class="{on:sideOpen}" :aria-label="sideOpen?t('最小化能力面板'):t('打开能力面板')"
   @click="panels.toggle('cap')">
   <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><rect x="3.5" y="4.5" width="17" height="15" rx="2.5"/><path d="M15 4.5v15"/></svg>
   <span v-if="missingCount" class="dockbadge num">{{missingCount}}</span>
   <span class="tip">{{sideOpen?t('最小化能力面板'):t('打开能力面板')}}</span></button>
  <button class="dockbtn save" :class="{on:!!store.recipes.currentRecipe,busy:store.recipes.saveBusy}"
   :aria-label="t('保存配方')" @click="store.recipes.onSaveClick">
   <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M5 3.5h11L20.5 8v12a1 1 0 0 1-1 1h-14a1 1 0 0 1-1-1v-15.5a1 1 0 0 1 .5-1Z"/><path d="M8 3.5v5h8v-5"/><rect x="7.5" y="13.5" width="9" height="7" rx="1"/></svg>
   <span v-if="store.recipes.currentRecipe" class="dockdot"></span>
   <span class="tip">{{store.recipes.currentRecipe?t('保存配方')+'「'+store.recipes.currentRecipe.name+'」':t('保存配方')}}</span></button>
  <button class="dockbtn lib" :class="{on:panels.isOpen('recipes')}" :aria-label="t('已保存配方')" @click="panels.toggle('recipes')">
   <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M12 3.5 21 8l-9 4.5L3 8Z"/><path d="m3.5 12.5 8.5 4.2 8.5-4.2"/><path d="m3.5 16.8 8.5 4.2 8.5-4.2"/></svg>
   <span class="tip">{{t('已保存配方')}}</span></button>
  <div class="dockmore"><div class="dockmore-in">
   <button class="dockbtn" :aria-label="t('一键示例')" @click="store.recipes.currentRecipe=null;if(panels.isOpen('picker'))panels.close('picker');emit('example')">
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linejoin="round"><path d="M11 3.5 12.8 9 18.5 11 12.8 13 11 18.5 9.2 13 3.5 11 9.2 9Z"/><path d="M18.5 15.5l.8 2.2 2.2.8-2.2.8-.8 2.2-.8-2.2-2.2-.8 2.2-.8Z" fill="currentColor" stroke="none"/></svg>
    <span class="tip">{{t('一键示例')}}</span></button>
   <button class="dockbtn" :aria-label="t('导出配方')" @click="store.recipes.exportRecipe">
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M12 15V4M7.5 8 12 3.5 16.5 8"/><path d="M4 15.5v3A2.5 2.5 0 0 0 6.5 21h11A2.5 2.5 0 0 0 20 18.5v-3"/></svg>
    <span class="tip">{{t('导出配方')}}</span></button>
   <button class="dockbtn" :aria-label="t('导入配方')" @click="emit('import')">
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M12 4v11M7.5 10.5 12 15l4.5-4.5"/><path d="M4 15.5v3A2.5 2.5 0 0 0 6.5 21h11A2.5 2.5 0 0 0 20 18.5v-3"/></svg>
    <span class="tip">{{t('导入配方')}}</span></button>
   <span class="docksep"></span>
   <button class="dockbtn store.mode" :class="{on:store.mode==='graph'}" :aria-label="t('节点图与检查')" @click="store.mode='graph'">
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round"><circle cx="6" cy="6" r="2.8"/><circle cx="18" cy="9" r="2.8"/><circle cx="9" cy="18" r="2.8"/><path d="M8.5 7.2 15.4 8.4M7.3 8.6l1 6.6M15.8 11.4l-4.3 4.4"/></svg>
    <span class="tip">{{t('节点图与检查')}}</span></button>
   <button class="dockbtn store.mode" :class="{on:store.mode==='form'}" :aria-label="t('表单运行')" @click="store.mode='form'">
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round"><path d="M9 5.5h11M9 12h11M9 18.5h11"/><circle cx="4.8" cy="5.5" r="1.3" fill="currentColor" stroke="none"/><circle cx="4.8" cy="12" r="1.3" fill="currentColor" stroke="none"/><circle cx="4.8" cy="18.5" r="1.3" fill="currentColor" stroke="none"/></svg>
    <span class="tip">{{t('表单运行')}}</span></button>
  </div></div>
  <button class="dockbtn run" :disabled="missingCount>0" :aria-label="t('运行工作流')"
   @click="stackLength?emit('toast',t('先返回上层保存子图再运行')):emit('run')">
   <svg viewBox="0 0 24 24" fill="currentColor"><path d="M8 5.2v13.6c0 .9 1 1.5 1.8 1L20 13a1.15 1.15 0 0 0 0-2L9.8 4.2C9 3.7 8 4.3 8 5.2Z"/></svg>
   <span class="tip">{{missingCount?t('缺失能力补齐后可运行'):t('运行工作流')}}</span></button>
  <button class="dockbtn chev" :aria-label="dock.collapsed?t('展开工具列'):t('收起工具列')" @click="toggleDock">
   <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><path d="M6 9.5 12 15.5 18 9.5"/></svg>
   <span class="tip">{{dock.collapsed?t('展开工具列'):t('收起工具列')}}</span></button>
 </nav>
</template>
<style scoped>
/* ===== liquid-glass floating dock ===== */
.dock{position:absolute;z-index:var(--z-30);display:flex;align-items:center;gap:var(--dgap);padding:var(--dpad);
border-radius:var(--dr);
transition:top var(--dur-550) var(--apple),bottom var(--dur-550) var(--apple),
 left var(--dur-550) var(--apple),right var(--dur-550) var(--apple),box-shadow var(--dur-300)}
.dock.vert{flex-direction:column}.dock.vert.rev{flex-direction:column-reverse}
.dock:not(.vert){flex-direction:row}.dock:not(.vert).rev{flex-direction:row-reverse}
.dock.dragging{transition:box-shadow var(--dur-200);box-shadow:var(--shadow-dock-drag);cursor:grabbing}
.dockbtn{position:relative;flex:none;width:var(--db);height:var(--db);border:1px solid transparent;border-radius:var(--radius-8);
background:transparent;color:var(--ink);display:grid;place-items:center;
transition:background var(--dur-280),filter var(--dur-280),transform var(--dur-380) var(--spring-140),box-shadow var(--dur-280),color var(--dur-280)}
.dockbtn svg{width:calc(13px*var(--dockscale,1.3));height:calc(13px*var(--dockscale,1.3));transition:transform var(--dur-450) var(--spring-130)}
.dockbtn:hover:not(:disabled){background:color-mix(in srgb,var(--ink) 10%,transparent);
filter:brightness(.94);transform:scale(1.08)}
.dockbtn:active:not(:disabled){transform:scale(.92);
box-shadow:var(--shadow-dock-btn-press)}
.dockbtn:disabled{opacity:.38;cursor:not-allowed}
.dockbtn.grip{height:var(--dgrip);color:var(--muted);cursor:grab;touch-action:none}
.dockbtn.grip:active{cursor:grabbing}
.dockbtn.chev{height:var(--dgrip);color:var(--muted)}
.dock:not(.vert) .grip,.dock:not(.vert) .chev{width:var(--dgrip);height:var(--db)}
.dock:not(.vert) .grip svg,.dock:not(.vert) .chev svg{transform:rotate(90deg)}
.dock.vert.rev .chev svg{transform:rotate(180deg)}
.dock.vert.collapsed .chev svg{transform:rotate(180deg)}
.dock.vert.rev.collapsed .chev svg{transform:none}
.dock:not(.vert).collapsed .chev svg{transform:rotate(-90deg)}
/* add-node: biggest + inverted (black on light, white on dark) */
.dockbtn.add{width:var(--da);height:var(--da);border-radius:var(--radius-11);background:var(--ink);color:var(--bg);
box-shadow:var(--shadow-dock-add)}
.dockbtn.add svg{width:calc(16px*var(--dockscale,1.3));height:calc(16px*var(--dockscale,1.3))}
.dockbtn.add:hover{background:var(--ink);filter:brightness(.86);transform:scale(1.09)}
.dockbtn.add.on{outline:2px solid var(--accent);outline-offset:2px}
.dockbtn.add.on svg{transform:rotate(45deg)}
/* template library: second biggest, right beside add-node */
.dockbtn.tpl{width:var(--dt);height:var(--dt);border-radius:var(--radius-10);
background:color-mix(in srgb,var(--surface) 62%,transparent);
border-color:color-mix(in srgb,var(--ink) 14%,transparent);
box-shadow:var(--shadow-dock-tpl)}
.dockbtn.tpl svg{width:calc(15px*var(--dockscale,1.3));height:calc(15px*var(--dockscale,1.3))}
.dockbtn.run{width:var(--dt);height:var(--dt);border-radius:var(--radius-10);background:var(--accent);color:var(--accent-ink);
box-shadow:var(--shadow-dock-run)}
.dockbtn.run:hover:not(:disabled){background:var(--accent);filter:brightness(.92)}
.dockbtn.mode.on,.dockbtn.cap.on,.dockbtn.save.on,.dockbtn.lib.on{background:color-mix(in srgb,var(--accent) 20%,transparent);color:var(--accent);
border-color:color-mix(in srgb,var(--accent) 35%,transparent)}
.dockbadge{position:absolute;top:-5px;right:-5px;min-width:13px;height:13px;padding:var(--sp-0) var(--sp-3);border-radius:var(--radius-999);
background:var(--danger-badge);color:var(--white);font-size:var(--text-9);font-weight:700;display:grid;place-items:center;z-index:var(--z-2)}
.docksep{flex:none;width:14px;height:1px;background:color-mix(in srgb,var(--ink) 16%,transparent);margin:var(--sp-2) var(--sp-0)}
.dock:not(.vert) .docksep{width:1px;height:14px;margin:var(--sp-0) var(--sp-2)}
/* collapsible middle group: spring grid-rows/columns; side padding gives
   hover tips room to escape the overflow clip without widening the dock */
.dockmore{display:grid;grid-template-rows:1fr;opacity:1;
transition:grid-template-rows var(--dur-550) var(--apple),opacity var(--dur-350)}
.dockmore-in{display:flex;flex-direction:column;align-items:center;gap:var(--dgap);overflow:hidden;
min-height:0;padding:var(--sp-0) var(--sp-130);margin:var(--sp-0) var(--sp-neg-130);pointer-events:none}
.dockmore-in .dockbtn{pointer-events:auto}
.dock.rev .dockmore-in{flex-direction:column-reverse}
.dock:not(.vert) .dockmore{grid-template-rows:none;grid-template-columns:1fr;
transition:grid-template-columns var(--dur-550) var(--apple),opacity var(--dur-350)}
.dock:not(.vert) .dockmore-in{flex-direction:row;min-width:0;padding:var(--sp-44) var(--sp-0);margin:var(--sp-neg-44) var(--sp-0)}
.dock:not(.vert).rev .dockmore-in{flex-direction:row-reverse}
.dock.collapsed .dockmore{grid-template-rows:0fr;opacity:0}
.dock:not(.vert).collapsed .dockmore{grid-template-columns:0fr}
/* hover title: slides in from the dock's inner side */
.tip{position:absolute;z-index:var(--z-40);white-space:nowrap;pointer-events:none;opacity:0;
background:var(--ink);color:var(--bg);font-size:var(--text-11);font-weight:650;padding:var(--sp-4) var(--sp-9);border-radius:var(--radius-999);
box-shadow:var(--shadow-tip);
transition:opacity var(--dur-250),transform var(--dur-380) var(--spring-135)}
.dock-right .tip{right:calc(100% + 9px);top:50%;transform:translate(7px,-50%) scale(.94)}
.dock-left .tip{left:calc(100% + 9px);top:50%;transform:translate(-7px,-50%) scale(.94)}
.dock-top .tip{top:calc(100% + 9px);left:50%;transform:translate(-50%,-7px) scale(.94)}
.dock-bottom .tip{bottom:calc(100% + 9px);left:50%;transform:translate(-50%,7px) scale(.94)}
.dockbtn:hover .tip{opacity:1;transition-delay:var(--dur-140)}
.dock-right .dockbtn:hover .tip,.dock-left .dockbtn:hover .tip{transform:translate(0,-50%) scale(1)}
.dock-top .dockbtn:hover .tip,.dock-bottom .dockbtn:hover .tip{transform:translate(-50%,0) scale(1)}
.dockdot{position:absolute;top:2px;right:2px;width:6px;height:6px;border-radius:var(--radius-round);
background:var(--accent);box-shadow:var(--shadow-dock-dot-ring);z-index:var(--z-2)}
.dockbtn.save.busy svg{animation:savePulse var(--dur-700) var(--ease) infinite alternate}
@keyframes savePulse{from{opacity:.45;transform:scale(.9)}to{opacity:1;transform:scale(1.08)}}
@media(max-width:820px){
 .dockbtn svg{width:calc(16px*var(--dockscale,1.3));height:calc(16px*var(--dockscale,1.3))}
 .dockbtn.add svg{width:calc(19px*var(--dockscale,1.3));height:calc(19px*var(--dockscale,1.3))}
 .dockbtn.tpl svg{width:calc(18px*var(--dockscale,1.3));height:calc(18px*var(--dockscale,1.3))}
}
</style>
