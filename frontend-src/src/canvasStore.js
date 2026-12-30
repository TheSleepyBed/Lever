/* Per-mount canvas store: cross-component canvas state shared by
 * Canvas and its dock/panels (CanvasDock, NodeLibraryPanel,
 * CustomNodePanel, RecipesPanel, CapabilityPanel) via
 * provide/inject, instead of props drilling through Canvas.
 *
 * Created fresh in Canvas setup() and provided to descendants, so
 * leaving the canvas view drops it exactly like the old
 * component-local state did (picker/recipes/currentRecipe reset
 * on return; sideOpen and the subgraph stack stay in App).
 *
 * Shape:
 *  - ui state: mode/tab, pickerCat (node-library level 3 target)
 *  - dock geometry: dock {edge,along,collapsed}, dockScale,
 *    dragging, wrapSize, dockRect, wrapEl/dockEl (set by Canvas /
 *    CanvasDock), measureDock()
 *  - panels: the panelManager instance (mutual exclusion,
 *    anchors, durations — see panelManager.js)
 *  - domain APIs registered by Canvas at setup: recipes
 *    (useRecipes), custom (useCustomNodes); each is a reactive
 *    object of state + actions, so panels call store.recipes.*
 *    instead of receiving a dozen props/emits.
 *  - actions: canvas-owned callbacks panels/dock need
 *    (addNode, toast, run, …), registered by Canvas.
 */
import {inject,reactive} from 'vue'
import {createPanelManager} from './panelManager.js'
import {STORAGE_KEYS,storageGet,storageGetJSON,storageSetJSON} from './storage.js'

export const CanvasStoreKey=Symbol('canvasStore')

/* JSON clone: structuredClone throws DataCloneError on Vue
   reactive proxies (import preview, props). */
export const clone=v=>v===undefined?undefined:JSON.parse(JSON.stringify(v))
export const isEditable=el=>!!el?.closest?.(
 'input,textarea,select,[contenteditable]:not([contenteditable="false"])')

export function createCanvasStore(){
 const params=new URLSearchParams(location.search)
 const savedDock=storageGetJSON(STORAGE_KEYS.dock,{})||{}
 const store=reactive({
  mode:params.get('mode')==='form'?'form':'graph',
  tab:params.get('tab')||'params',
  pickerCat:null,
  dock:{edge:['left','right','top','bottom'].includes(savedDock.edge)
    ?savedDock.edge:'right',
   along:typeof savedDock.along==='number'?savedDock.along:92,
   collapsed:!!savedDock.collapsed},
  dockScale:Math.min(2,Math.max(.7,
   parseFloat(storageGet(STORAGE_KEYS.dockScale))||1.3)),
  dragging:null,
  wrapSize:{w:1200,h:700},
  dockRect:null,
  wrapEl:null,
  dockEl:null,
  panels:createPanelManager(),
  recipes:null,
  custom:null,
  actions:{},
 })
 /* Panel anchor rect: dock position inside the canvas wrap.
    Panels hug this rect (panelManager geometry helpers). */
 store.measureDock=()=>{
  if(!store.dockEl||!store.wrapEl)return
  const d=store.dockEl.getBoundingClientRect()
  const w=store.wrapEl.getBoundingClientRect()
  store.dockRect={left:d.left-w.left,top:d.top-w.top,
   width:d.width,height:d.height}}
 store.persistDock=()=>{
  storageSetJSON(STORAGE_KEYS.dock,store.dock)}
 return store}

export function useCanvasStore(){
 const store=inject(CanvasStoreKey)
 if(!store)throw new Error('canvas store not provided (outside Canvas?)')
 return store}
