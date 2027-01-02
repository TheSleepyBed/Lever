<!-- Saved-recipes panel (配方面板): library list, rename/delete/
     duplicate menu, batch-export selection, save-name modal.
     State/actions: store.recipes (useRecipes.js); open/close and
     geometry: panel manager + dockPanelStyle anchor helper. -->
<script setup>
import {computed} from 'vue'
import {useCanvasStore} from '../canvasStore.js'
import {dockPanelStyle} from '../panelManager.js'
import {t} from '../i18n.js'
import './panelShell.css'
const store=useCanvasStore(),panels=store.panels,R=store.recipes
const style=computed(()=>dockPanelStyle({wrap:store.wrapSize,
 dockRect:store.dockRect,edge:store.dock.edge}))
</script>
<template>
 <div v-if="R.open" class="recipesbg" @click="panels.close('recipes')"></div>
 <section v-if="R.open" class="recipes dockpanel glass" :class="{closing:panels.closing('recipes')}"  :ref="el=>R.panelEl=el" :style="style"
  :aria-label="t('已保存配方')">
  <header class="dockpanel-head">
   <b>{{t('已保存配方')}}</b>
   <span class="chip num">{{R.list.length}}</span>
   <span v-if="R.currentRecipe" class="muted small recipes-cur">{{t('当前')}}：{{R.currentRecipe.name}}</span>
   <button class="dockpanel-x" :aria-label="t('关闭')" @click="panels.close('recipes')">×</button>
  </header>
  <div v-if="R.exportMode" class="exportbar">
   <button class="btn sm primary" :disabled="R.exportBusy||!R.exportSel.size" @click="R.exportSelectedZip">{{t('导出所选 zip（{0}）',R.exportSel.size)}}</button>
   <button class="btn sm" @click="R.exportCurrent">{{t('导出当前画布')}}</button>
   <button class="btn sm" @click="R.cancelExport">{{t('取消')}}</button>
  </div>
  <div class="recipes-list" @scroll="R.menuFor=null">
   <p v-if="R.busy" class="recipes-note">{{t('载入中…')}}</p>
   <div v-else-if="R.err" class="recipes-note">
    <p>{{t('配方库载入失败')}}：{{R.err}}</p>
    <button class="btn sm" @click="R.load">{{t('重试')}}</button></div>
   <div v-else-if="!R.list.length" class="recipes-empty">
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><path d="M12 3.5 21 8l-9 4.5L3 8Z"/><path d="m3.5 12.5 8.5 4.2 8.5-4.2"/><path d="m3.5 16.8 8.5 4.2 8.5-4.2"/></svg>
    <b>{{t('还没有已保存配方')}}</b>
    <p class="muted small">{{t('点工具列的保存图标，把当前画布存成配方；导入的配方也会自动存进来。')}}</p>
    <button class="btn sm primary" @click="R.onSaveClick">{{t('保存当前画布')}}</button>
   </div>
   <template v-else>
    <div v-for="(r,i) in R.list" :key="r.id" class="recipe-row"
     :class="{cur:R.currentRecipe?.id===r.id,busy:R.busyId===r.id}"
     :style="{animationDelay:Math.min(i,10)*35+'ms'}">
     <template v-if="R.renameId===r.id">
      <input class="inp recipe-rename" v-model="R.renameText" :aria-label="t('改名')"
       @keyup.enter="R.rename(r)" @keyup.esc="R.renameId=null">
      <button class="btn sm primary" :disabled="R.busyId===r.id" @click="R.rename(r)">{{t('确认')}}</button>
      <button class="btn sm" @click="R.renameId=null">{{t('取消')}}</button>
     </template>
     <template v-else-if="R.deleteId===r.id">
      <span class="recipe-del">{{t('删除')}}「{{r.name}}」？</span>
      <button class="btn sm danger" :disabled="R.busyId===r.id" @click="R.remove(r)">{{t('删除')}}</button>
      <button class="btn sm" @click="R.deleteId=null">{{t('取消')}}</button>
     </template>
     <template v-else>
      <input v-if="R.exportMode" type="checkbox" class="exportchk" :checked="R.exportSel.has(r.id)"
       :aria-label="t('选择导出 {0}',r.name)" @change="R.toggleExportSel(r.id)">
      <button class="recipe-main" :title="t('点击载入画布（不自动运行）')" @click="R.exportMode?R.toggleExportSel(r.id):R.use(r)">
       <span class="recipe-name"><i v-if="R.currentRecipe?.id===r.id" class="recipe-dot"></i>{{r.name}}</span>
       <span class="recipe-meta num">{{r.node_count}} {{t('节点')}} · {{r.edge_count}} {{t('连线')}}<template v-if="r.updated_at"> · {{R.fmtWhen(r.updated_at)}}</template></span>
      </button>
      <button class="recipe-more" :class="{on:R.menuFor===r.id}" :aria-label="t('配方操作')"
       @click.stop="R.openMenu(r,$event)">
       <svg viewBox="0 0 24 24" fill="currentColor"><circle cx="5" cy="12" r="1.9"/><circle cx="12" cy="12" r="1.9"/><circle cx="19" cy="12" r="1.9"/></svg>
      </button>
     </template>
    </div>
   </template>
  </div>
  <template v-if="R.menuFor">
   <div class="recipes-menubg" @click="R.menuFor=null"></div>
   <div class="recipes-menu glass-menu" :style="{top:R.menuPos.top+'px'}" role="menu">
    <button @click="R.startRename">{{t('改名')}}</button>
    <button @click="R.duplicate(R.list.find(x=>x.id===R.menuFor))">{{t('增加副本')}}</button>
    <button class="danger" @click="R.startDelete">{{t('删除')}}</button>
   </div>
  </template>
 </section>
 <div v-if="R.saveNameOpen" class="modal-bg" @click.self="R.saveNameOpen=false">
  <div class="modal savemodal">
   <h3 class="u-mt-0">{{t('保存配方')}}</h3>
   <p class="muted small">{{t('给当前画布起个名字存入配方库，之后点保存图标会直接覆盖这一份。')}}</p>
   <div class="field"><label>{{t('配方名称')}}</label>
    <input id="pa-save-name" class="inp" v-model="R.saveNameText" maxlength="80"
     @keyup.enter="R.confirmSaveName" @keyup.esc="R.saveNameOpen=false"></div>
   <div class="row u-justify-end">
    <button class="btn" @click="R.saveNameOpen=false">{{t('取消')}}</button>
    <button class="btn primary" :disabled="R.saveBusy" @click="R.confirmSaveName">{{R.saveBusy?t('保存中…'):t('保存到配方库')}}</button>
   </div>
  </div>
 </div>
</template>
<style scoped>
.recipes{z-index:var(--z-29)}
.recipesbg{position:absolute;inset:0;z-index:var(--z-28)}
.recipes-cur{flex:1;min-width:0;white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
.recipes-list{position:relative;flex:1;min-height:0;overflow-y:auto;padding:var(--sp-8);
display:flex;flex-direction:column;gap:var(--sp-4);scrollbar-width:thin}
.recipes-note{color:var(--muted);font-size:var(--text-13);text-align:center;padding:var(--sp-18) var(--sp-10);margin:var(--sp-0)}
.recipes-empty{display:flex;flex-direction:column;align-items:center;gap:var(--sp-8);text-align:center;
padding:var(--sp-26) var(--sp-16);color:var(--muted);animation:paneIn var(--dur-450) var(--spring-115) both}
.recipes-empty svg{width:34px;height:34px;opacity:.55}
.recipes-empty b{color:var(--ink)}
.recipes-empty p{margin:var(--sp-0)}
.recipe-row{position:relative;display:flex;align-items:center;gap:var(--sp-6);border-radius:var(--radius-12);padding:var(--sp-3);
animation:recipeRowIn var(--dur-450) var(--apple) both;transition:background var(--dur-250),filter var(--dur-250),opacity var(--dur-250)}
@keyframes recipeRowIn{from{opacity:0;transform:translateY(9px) scale(.97)}}
.recipe-row:hover{background:color-mix(in srgb,var(--ink) 7%,transparent);filter:brightness(.985)}
.recipe-row.cur{background:color-mix(in srgb,var(--accent) 12%,transparent)}
.recipe-row.busy{opacity:.55;pointer-events:none}
.recipe-main{flex:1;min-width:0;display:flex;flex-direction:column;align-items:flex-start;gap:var(--sp-1);
border:0;background:transparent;color:var(--ink);text-align:left;padding:var(--sp-6) var(--sp-8);border-radius:var(--radius-9);
transition:filter var(--dur-250),transform var(--dur-350) var(--spring-140)}
.recipe-main:hover{filter:brightness(.94)}
.recipe-main:active{transform:scale(.97);box-shadow:var(--shadow-press-inset-24)}
.recipe-name{display:flex;align-items:center;gap:var(--sp-6);max-width:100%;font-weight:650;font-size:var(--text-13-5);
white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
.recipe-dot{flex:none;width:7px;height:7px;border-radius:var(--radius-round);background:var(--accent)}
.recipe-meta{color:var(--muted);font-size:var(--text-11);white-space:nowrap}
.recipe-more{flex:none;width:28px;height:32px;border:0;border-radius:var(--radius-9);display:grid;place-items:center;
background:transparent;color:var(--muted);
transition:background var(--dur-250),color var(--dur-250),filter var(--dur-250),transform var(--dur-350) var(--spring-140)}
.recipe-more svg{width:17px;height:17px}
.recipe-more:hover,.recipe-more.on{background:color-mix(in srgb,var(--ink) 11%,transparent);
color:var(--ink);filter:brightness(.94)}
.recipe-more:active{transform:scale(.9);box-shadow:var(--shadow-press-inset-28)}
.recipe-rename{flex:1;min-width:0;padding:var(--sp-6) var(--sp-9);border-radius:var(--radius-9);font-size:var(--text-13)}
.recipe-del{flex:1;min-width:0;font-size:var(--text-12-5);font-weight:600;color:var(--err);
white-space:nowrap;overflow:hidden;text-overflow:ellipsis;padding-left:var(--sp-6)}
.recipes-menubg{position:absolute;inset:0;z-index:var(--z-5)}
.recipes-menu{position:absolute;right:10px;z-index:var(--z-6);width:138px;padding:var(--sp-5);border-radius:var(--radius-14);
display:flex;flex-direction:column;
transform-origin:top right;animation:menuIn var(--dur-380) var(--spring-135) both}
@keyframes menuIn{from{opacity:0;transform:scale(.8) translateY(-5px)}}
.recipes-menu button{border:0;background:transparent;color:var(--ink);text-align:left;
padding:var(--sp-8) var(--sp-11);border-radius:var(--radius-9);font-size:var(--text-13);font-weight:600;
transition:background var(--dur-220),filter var(--dur-220),transform var(--dur-300) var(--spring-140)}
.recipes-menu button:hover{background:color-mix(in srgb,var(--ink) 9%,transparent);filter:brightness(.95)}
.recipes-menu button:active{transform:scale(.96);box-shadow:var(--shadow-press-inset-26)}
.recipes-menu button.danger{color:var(--err)}
.savemodal{max-width:400px}
@media(max-width:820px){
 .recipe-more{width:34px;height:38px}
 .recipes-menu button{padding:var(--sp-10) var(--sp-11)}
}
</style>
