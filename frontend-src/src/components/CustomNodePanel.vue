<!-- Custom-node panel （自定义节点面板）: the studio embedded in
     node-library level 3 — import/export, pending-review list,
     definition list, and the full definition form (always
     visible; selecting a definition fills the form, selecting
     it again means a new definition). State/actions:
     store.custom (useCustomNodes.js). -->
<script setup>
import {useCanvasStore} from '../canvasStore.js'
import {NODE_CATEGORIES,PORT_LABEL} from '../lib.js'
import {t} from '../i18n.js'
const store=useCanvasStore(),C=store.custom
/* Brace placeholders live in script constants: literal {{ }} inside
   a template mustache would end the expression early. */
const phHint='（{{字段名}} / {{param.参数}}）*'
const urlHint='URL / 方法（可用 {{字段名}}）*'
</script>
<template>
   <!-- Custom-node studio: import/export on top, definition list,
        then the full form — always embedded, never blank. -->
   <div class="picker-tools">
    <label class="btn sm picker-import">{{t('导入 zip/JSON')}}
     <input type="file" accept=".json,.zip,application/json,application/zip" hidden @change="C.importDefs"></label>
    <button class="btn sm" :disabled="!C.defs.length" @click="C.exportDefs(null)">{{t('导出全部 zip')}}</button>
    <span class="muted small">{{t('点一个定义填入表单编辑，再点一次取消选择＝新建')}}</span>
   </div>
   <p v-if="C.err" class="small errtext">{{C.err}}</p>
   <div v-if="C.pendingDefs.length" class="custompending">
    <div class="small u-font-bold u-mb-6">{{t('待审核（外部导入 {0} 个，看过定义再通过）',C.pendingDefs.length)}}</div>
    <div v-for="def in C.pendingDefs" :key="'pend-'+def.id" class="pendrow">
     <span class="dot" :style="{background:def.color||'var(--cat-custom)'}"></span>
     <span class="pendname">{{def.name}}<span class="muted small"> · {{def.execution.kind}} · {{t(def.created_by==='agent'?'agent 注册':'文件导入')}}</span></span>
     <button class="btn sm" @click="C.viewId=C.viewId===def.id?'':def.id">{{t('看定义')}}</button>
     <button class="btn sm primary" :disabled="C.busy" @click="C.approve(def)">{{t('通过')}}</button>
     <button class="btn sm" :disabled="C.busy" @click="C.remove(def)">{{t('删除')}}</button>
     <pre v-if="C.viewId===def.id" class="penddef num">{{JSON.stringify(def,null,2)}}</pre>
    </div>
   </div>
   <div class="customlist">
    <div v-for="def in C.defs" :key="def.id" class="customrow"
     :class="{sel:C.editId===def.id,pending:C.needsReview(def)}"
     @click="C.select(def)">
     <span class="dot" :style="{background:def.color||'var(--cat-custom)'}"></span>
     <span class="customrow-main"><b>{{def.icon?def.icon+' ':''}}{{def.name}}</b>
      <span class="muted small">{{def.execution.kind}} · {{t('入')}} {{(def.inputs||[]).length}} {{t('出')}} {{(def.outputs||[]).length}}{{C.needsReview(def)?' · '+t('待审核'):''}}</span></span>
     <button class="btn sm" :disabled="C.needsReview(def)" @click.stop="C.add(def)">{{t('加入画布')}}</button>
     <button class="customicon" :title="t('导出此节点')" @click.stop="C.exportDefs(def)">⇩</button>
     <button class="customicon" :title="t('删除定义')" @click.stop="C.remove(def)">×</button>
    </div>
    <p v-if="!C.defs.length&&!C.busy" class="muted small">
     {{t('还没有自定义节点，在下方表单定义第一个（自己建的直接能用）；导入的外部节点需审核一次。')}}</p>
   </div>
   <form class="customform" @submit.prevent="C.save">
    <div class="formgrid">
     <div class="field u-flex-2"><label>{{t('名称')}} *</label>
      <input class="inp" v-model="C.form.name" :placeholder="t('如 价格格式化')"></div>
     <div class="field"><label>{{t('类别')}}</label>
      <select class="inp" v-model="C.form.category">
       <option v-for="c in NODE_CATEGORIES" :key="c.id" :value="c.id">{{t(c.label)}}</option></select></div>
     <div class="field u-flex-06"><label>{{t('图标')}}</label>
      <input class="inp" v-model="C.form.icon" maxlength="4" placeholder="◆"></div>
     <div class="field u-flex-06"><label>{{t('颜色')}}</label>
      <input class="inp colorinp" type="color" v-model="C.form.color"></div>
    </div>
    <div class="field"><label>{{t('简介（悬浮 2 秒显示）')}}</label>
     <input class="inp" v-model="C.form.description" :placeholder="t('一句话说明这个节点做什么')"></div>
    <div class="formgrid">
     <div class="field"><label>{{t('执行方式')}} *</label>
      <select class="inp" v-model="C.form.kind">
       <option value="agent">{{t('子 Agent 任务')}}</option>
       <option value="code">{{t('脚本命令（需审批）')}}</option>
       <option value="http">{{t('HTTP 请求（需审批）')}}</option>
       <option value="template">{{t('纯提示词模板')}}</option>
       <option value="prompt">{{t('Prompt 模型')}}</option>
       <option value="subgraph">{{t('Package 子图（已有工作流）')}}</option></select></div>
     <div class="field"><label>{{t('超时 ms（0＝不限）')}}</label>
      <input class="inp num" type="number" min="0" v-model.number="C.form.timeout_ms"></div>
     <div class="field"><label>{{t('失败重试')}}</label>
      <input class="inp num" type="number" min="0" max="5" v-model.number="C.form.retries"></div>
    </div>
    <template v-if="['agent','template','prompt'].includes(C.form.kind)">
     <div class="field"><label>{{t(C.form.kind==='agent'?'子任务目标':C.form.kind==='template'?'模板文本':'Prompt')}}{{t(phHint)}}</label>
      <textarea class="inp" rows="4" v-model="C.form.prompt"
       :placeholder="t('把下面的文本改写成正式语气：{{text}}')"></textarea></div>
     <div v-if="C.form.kind!=='template'" class="field"><label>{{t('角色 role')}}</label>
      <select class="inp" v-model="C.form.role">
       <option v-for="r in ['researcher','analyst','coder','reviewer','planner','operator','writer']" :key="r">{{r}}</option>
      </select></div>
    </template>
    <template v-if="C.form.kind==='code'">
     <div class="field"><label>{{t('语言')}}</label>
      <select class="inp" v-model="C.form.language">
       <option value="python">python</option><option value="javascript">javascript</option>
      </select></div>
     <div class="field"><label>{{t('代码（stdin JSON 输入，stdout JSON 按端口名输出）*')}}</label>
      <textarea class="inp num" rows="5" v-model="C.form.code"
       placeholder="import sys, json; d=json.load(sys.stdin); print(json.dumps({'result': d}))"></textarea></div>
    </template>
    <template v-if="C.form.kind==='http'">
     <div class="field"><label>{{t(urlHint)}}</label>
      <div class="row"><input class="inp num u-flex-1" v-model="C.form.url" placeholder="https://…">
       <select class="inp u-w-110" v-model="C.form.method">
        <option v-for="m in ['GET','POST','PUT','PATCH','DELETE']" :key="m">{{m}}</option></select></div></div>
     <div class="field"><label>{{t('请求体 body（可留空）')}}</label>
      <textarea class="inp num" rows="3" v-model="C.form.body"></textarea></div>
    </template>
    <template v-if="C.form.kind==='subgraph'">
     <div class="field"><label>{{t('打包已有工作流')}} *</label>
      <div class="row u-gap-8 u-wrap">
       <select class="inp u-flex-1 u-minw-180" @focus="store.recipes.load"
        @change="C.packageFromRecipe($event.target.value);$event.target.value=''">
        <option value="">{{t('选择已保存工作流…')}}</option>
        <option v-for="r in store.recipes.list" :key="r.id" :value="r.id">{{r.name}}{{t('（{0} 节点）',r.node_count)}}</option>
       </select>
       <button type="button" class="btn sm" @click="C.packageFromCanvas">{{t('打包当前画布')}}</button>
      </div>
      <p class="muted small" v-if="C.form.workflow">
       {{t('已打包「{0}」：内部 {1} 节点 · 自定义节点 {2} 个随包走 · 对外只露下方端口与参数，双击节点进内部',C.form.workflowName,C.form.workflow.nodes?.length||0,C.form.workflow.custom_nodes?.length||0)}}</p>
      <p class="muted small" v-else>{{t('还没选工作流；打包后内部细节隐藏，只暴露端口和参数表。')}}</p>
     </div>
    </template>
    <div class="field"><label>{{t('输入端口')}}</label>
     <div v-for="(r,i) in C.form.inputs" :key="'in'+i" class="portrow">
      <input class="inp num" v-model="r.name" placeholder="name">
      <input class="inp" v-model="r.label" :placeholder="t('标签')">
      <select class="inp" v-model="r.kind">
       <option v-for="k in C.portKinds" :key="k" :value="k">{{t(PORT_LABEL[k])}}</option></select>
      <select class="inp" v-model="r.type">
       <option value="text">{{t('文本')}}</option><option value="number">{{t('数字')}}</option>
       <option value="boolean">{{t('开关')}}</option><option value="json">JSON</option></select>
      <label class="reqchk"><input type="checkbox" v-model="r.required">{{t('必填')}}</label>
      <input class="inp" v-model="r.default" :placeholder="t('默认值')">
      <button type="button" class="customicon" @click="C.form.inputs.splice(i,1)">×</button>
     </div>
     <button type="button" class="btn sm" @click="C.addPortRow('inputs')">{{t('＋ 输入端口')}}</button></div>
    <div class="field"><label>{{t('输出端口')}} *</label>
     <div v-for="(r,i) in C.form.outputs" :key="'out'+i" class="portrow">
      <input class="inp num" v-model="r.name" placeholder="name">
      <input class="inp" v-model="r.label" :placeholder="t('标签')">
      <select class="inp" v-model="r.kind">
       <option v-for="k in C.portKinds" :key="k" :value="k">{{t(PORT_LABEL[k])}}</option></select>
      <button type="button" class="customicon" @click="C.form.outputs.splice(i,1)">×</button>
     </div>
     <button type="button" class="btn sm" @click="C.addPortRow('outputs')">{{t('＋ 输出端口')}}</button></div>
    <div class="field"><label>{{t('参数表（画布上自动生成填参表单）')}}</label>
     <div v-for="(r,i) in C.form.params" :key="'pa'+i" class="portrow paramrow">
      <input class="inp num" v-model="r.name" placeholder="name">
      <input class="inp" v-model="r.label" :placeholder="t('标签')">
      <select class="inp" v-model="r.type">
       <option value="text">{{t('文本')}}</option><option value="number">{{t('数字')}}</option>
       <option value="boolean">{{t('开关')}}</option><option value="select">{{t('下拉选项')}}</option></select>
      <label class="reqchk"><input type="checkbox" v-model="r.required">{{t('必填')}}</label>
      <input class="inp" v-model="r.default" :placeholder="t('默认值')">
      <input v-if="r.type==='select'" class="inp" :placeholder="t('选项，逗号分隔')"
       :value="Array.isArray(r.options)?r.options.join(', '):r.options"
       @input="r.options=$event.target.value">
      <input class="inp" v-model="r.description" :placeholder="t('说明')">
      <button type="button" class="customicon" @click="C.form.params.splice(i,1)">×</button>
     </div>
     <button type="button" class="btn sm" @click="C.addParamRow">{{t('＋ 参数')}}</button></div>
    <div class="row u-justify-end u-gap-8">
     <button type="button" class="btn" @click="C.select(null)">{{t('清空表单')}}</button>
     <button class="btn primary" :disabled="C.busy">
      {{t(C.editId?'保存修改':'注册到节点库')}}</button>
    </div>
   </form>
</template>
<style scoped>
.picker-tools{display:flex;gap:var(--sp-8);flex-wrap:wrap;align-items:center;margin-bottom:var(--sp-12);position:relative}
.picker-import{cursor:pointer}
.errtext{color:var(--err)}
.custompending{border-left:3px solid var(--err);padding:var(--sp-4) var(--sp-0) var(--sp-4) var(--sp-12);margin-bottom:var(--sp-12);position:relative}
.pendrow{display:flex;align-items:center;gap:var(--sp-7);flex-wrap:wrap;padding:var(--sp-5) var(--sp-0)}
.pendname{flex:1;min-width:120px;font-weight:650;font-size:var(--text-13)}
.penddef{flex-basis:100%;max-height:220px;overflow:auto;font-size:var(--text-11);background:color-mix(in srgb,var(--ink) 5%,transparent);padding:var(--sp-9);white-space:pre-wrap;word-break:break-all}
.customlist{display:flex;flex-direction:column;gap:var(--sp-6);position:relative}
.customrow{display:flex;align-items:center;gap:var(--sp-8);padding:var(--sp-9) var(--sp-10);border-radius:var(--radius-12);
 cursor:pointer;transition:background var(--dur-250)}
.customrow:hover{background:color-mix(in srgb,var(--ink) 5%,transparent)}
.customrow.sel{background:color-mix(in srgb,var(--cat-custom) 14%,transparent)}
.customrow.pending{box-shadow:inset 3px 0 0 var(--err)}
.customrow-main{flex:1;min-width:0;display:flex;flex-direction:column}
.customicon{border:0;background:color-mix(in srgb,var(--ink) 8%,transparent);
 color:var(--muted);cursor:pointer;width:24px;height:24px;border-radius:var(--radius-round);flex:none;
 display:grid;place-items:center;font-size:var(--text-13);line-height:1;
 transition:background var(--dur-250),color var(--dur-250),transform var(--dur-300) var(--apple)}
.customicon:hover{background:var(--err);color:var(--white);transform:scale(1.12)}
.customform{margin-top:var(--sp-14);border-top:1px solid var(--line);padding-top:var(--sp-12);position:relative}
.customform .field{margin-bottom:var(--sp-10)}
.customform label{display:block;font-size:var(--text-12-5);font-weight:650;margin-bottom:var(--sp-5)}
.formgrid{display:flex;gap:var(--sp-10);flex-wrap:wrap}
.formgrid .field{flex:1;min-width:120px}
.colorinp{padding:var(--sp-2);height:36px}
.portrow{display:flex;gap:var(--sp-6);align-items:center;margin-bottom:var(--sp-6);flex-wrap:wrap}
.portrow .inp{flex:1;min-width:76px;padding:var(--sp-6) var(--sp-8)}
.portrow select.inp{flex:.8}
.reqchk{display:inline-flex;align-items:center;gap:var(--sp-4);font-size:var(--text-12);font-weight:600;flex:none}
.dot{width:9px;height:9px;border-radius:var(--radius-round);flex:none;display:inline-block}
</style>
