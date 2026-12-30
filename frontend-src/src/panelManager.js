/* Panel manager: the single coordinator for dock secondary panels.
 *
 * A panel registers itself once ({group, isOpen, setOpen, onOpen,
 * onClose, closeMs}); the manager owns everything cross-panel:
 *  - mutual exclusion inside a group: opening one panel first
 *    shrinks the open sibling(s) back into their dock icon
 *    (close animation), then springs the new one out. A newer
 *    open() supersedes a still-pending one (last request wins,
 *    the same outcome the old shared close timer produced).
 *  - closing state + close timers (one timer per panel; the old
 *    code shared a single timer, so a second closePanel() call
 *    silently cancelled the first panel's close + callback).
 *  - anchors: where a panel springs from (dock rect, category
 *    capsule centre, …) plus the pure geometry helpers that turn
 *    an anchor into panel position/transform-origin styles.
 *  - animation durations: JS timers read the same design tokens
 *    the CSS animations use (tokens.css --dur-*), with the token
 *    value mirrored here as the fallback for non-DOM contexts.
 *
 * Adding a panel = one register() call; the coordinator itself
 * does not change. Panels whose open state lives elsewhere
 * (e.g. the capability panel, owned by App via sideOpen) register
 * isOpen/setOpen adapters; the rest let the manager own the flag.
 */
import {reactive} from 'vue'

/* Interaction/animation durations. `token` is the tokens.css
   variable the matching CSS animation/transition-delay uses;
   `ms` mirrors its value. JS timers resolve the token at call
   time, so retiming a token retimes both sides together. */
export const PANEL_DURATIONS={
 close:{token:'--dur-200',ms:200},       /* panelOut shrink */
 l3Close:{token:'--dur-180',ms:180},     /* picker level-3 removal */
 pickerLeave:{token:'--dur-500',ms:500}, /* pointer-leave grace, L3 only */
 longPress:{token:'--dur-500',ms:500},   /* node long-press -> jiggle */
 hoverTip:{token:'--dur-2000',ms:2000},  /* node-card hover简介 delay (CSS) */
}
export function tokenMs(token,fallback){
 if(typeof document==='undefined')return fallback
 const raw=getComputedStyle(document.documentElement)
  .getPropertyValue(token).trim()
 const v=parseFloat(raw)
 if(!Number.isFinite(v))return fallback
 return raw.endsWith('ms')?v:v*1000}
export function durationMs(name){
 const d=PANEL_DURATIONS[name]
 return d?tokenMs(d.token,d.ms):0}

export function createPanelManager(){
 const registry=new Map() /* name -> registration */
 const state=reactive({closing:{},anchors:{}})
 const timers=new Map()   /* name -> timeout id */
 const waiters=new Map()  /* name -> [done callbacks] */
 let openSeq=0            /* supersedes pending open() calls */

 function reg(name){
  const r=registry.get(name)
  if(!r)throw new Error('unknown panel: '+name)
  return r}
 function isOpen(name){return !!reg(name).isOpen()}
 function closing(name){return !!state.closing[name]}

 function register(name,opts={}){
  if(registry.has(name))throw new Error('duplicate panel: '+name)
  const owned=reactive({open:false}) /* reactive: templates track isOpen() */
  const r={
   group:opts.group||'dock',
   closeMs:opts.closeMs??PANEL_DURATIONS.close.ms,
   closeToken:opts.closeToken||PANEL_DURATIONS.close.token,
   isOpen:opts.isOpen||(()=>owned.open),
   setOpen:opts.setOpen||(v=>{owned.open=v}),
   onOpen:opts.onOpen,onClose:opts.onClose,
  }
  registry.set(name,r)
  state.closing[name]=false
  return ()=>{cancelClose(name);registry.delete(name)
   delete state.closing[name]}}

 /* Abort a pending close (panel re-opened / category switched
    mid-shrink): the panel stays open, queued close callbacks
    are dropped — the newer request supersedes them. */
 function cancelClose(name){
  clearTimeout(timers.get(name));timers.delete(name)
  waiters.delete(name)
  if(state.closing[name])state.closing[name]=false}

 function close(name,done){
  const r=reg(name)
  if(!r.isOpen()){done?.();return}
  if(state.closing[name]){ /* already shrinking: queue, don't restart */
   if(done)(waiters.get(name)||waiters.set(name,[]).get(name)).push(done)
   return}
  state.closing[name]=true
  if(done)waiters.set(name,[done])
  timers.set(name,setTimeout(()=>{
   timers.delete(name)
   state.closing[name]=false
   r.setOpen(false);r.onClose?.()
   const cbs=waiters.get(name)||[];waiters.delete(name)
   cbs.forEach(cb=>cb())
  },tokenMs(r.closeToken,r.closeMs)))}

 function open(name){
  const r=reg(name),seq=++openSeq
  cancelClose(name)
  const go=()=>{if(seq!==openSeq)return
   r.setOpen(true);r.onOpen?.()}
  const others=[...registry.entries()]
   .filter(([n,o])=>n!==name&&o.group===r.group&&o.isOpen())
   .map(([n])=>n)
  if(!others.length){go();return}
  let left=others.length
  others.forEach(n=>close(n,()=>{if(--left===0)go()}))}

 function toggle(name){if(isOpen(name))close(name);else open(name)}

 /* Anchors: the point/rect a panel springs from. Stored here so
    geometry helpers and panels share one source. */
 function setAnchor(name,value){state.anchors[name]=value}
 function anchor(name){return state.anchors[name]}

 function dispose(){
  openSeq++
  for(const id of timers.values())clearTimeout(id)
  timers.clear();waiters.clear()}

 return{state,register,isOpen,closing,open,close,toggle,
  cancelClose,setAnchor,anchor,dispose,
  names:()=>[...registry.keys()]}}

/* ===== Anchor geometry (pure; verbatim from the old Canvas) =====
   Panels hug the dock's inner side with a 5px gap; a vertical
   dock gives them the dock's height, a horizontal dock stacks
   them inward with a capped height. transform-origin points at
   the dock so panelIn springs out of the dock icon. */
export function dockPanelStyle({wrap,dockRect,edge,
 maxWidth=260,minWidthVert=150,minWidthHoriz=170}){
 const{w,h}=wrap,d=dockRect,s={}
 if(!d)return{right:'58px',top:'12px',width:'min(260px,calc(100% - 76px))',
  height:'min(420px,calc(100% - 24px))'}
 if(edge==='left'||edge==='right'){
  const width=Math.max(minWidthVert,Math.min(maxWidth,w-d.width-12-5-10))
  const height=Math.min(d.height,h-16)
  s.width=width+'px';s.height=height+'px'
  s.top=Math.max(8,Math.min(d.top,h-height-8))+'px'
  if(edge==='right')s.right=(w-d.left+5)+'px';else s.left=(d.left+d.width+5)+'px'
  s.transformOrigin=(edge==='right'?'right':'left')+' center'
 }else{
  const width=Math.max(minWidthHoriz,Math.min(maxWidth,w-16))
  s.width=width+'px'
  s.left=Math.max(8,Math.min(d.left,w-width-8))+'px'
  if(edge==='top'){s.top=(d.top+d.height+5)+'px'
   s.height=Math.min(380,Math.max(160,h-d.top-d.height-17))+'px'
   s.transformOrigin='center top'}
  else{s.bottom=(h-d.top+5)+'px'
   s.height=Math.min(380,Math.max(160,d.top-17))+'px'
   s.transformOrigin='center bottom'}
 }
 return s}

/* Node-library geometry: level 2 (categories) hugs the dock like
   the other panels; level 3 sits beside level 2, its
   transform-origin anchored at the hovered category capsule. */
export const PICKER_L2_W=150
export function pickerL3Width(cat,wrapW){
 return cat==='custom'
  ?Math.min(580,Math.max(320,wrapW-260))
  :Math.max(260,Math.min(320,wrapW-220))}
export function pickerPanelStyle({level,wrap,dockRect,edge,l3Width,anchorY}){
 const{w,h}=wrap,d=dockRect
 const width=level===2?PICKER_L2_W:l3Width
 const s={width:width+'px'}
 if(!d){s.right=(level===2?58:58+PICKER_L2_W+8)+'px';s.top='12px'
  s.maxHeight='calc(100% - 24px)';s.transformOrigin='right center';return s}
 const height=Math.min(Math.max(d.height,340),h-16)
 s.height=height+'px'
 s.top=Math.max(8,Math.min(d.top,h-height-8))+'px'
 const off2=5,off3=5+PICKER_L2_W+8
 if(edge==='right'){s.right=(w-d.left+(level===2?off2:off3))+'px'
  s.transformOrigin='right center'}
 else if(edge==='left'){s.left=(d.left+d.width+(level===2?off2:off3))+'px'
  s.transformOrigin='left center'}
 else{ /* horizontal dock: panels stack inward, L3 beside L2 */
  s.left=Math.max(8,Math.min(d.left,w-width-8))+'px'
  if(edge==='top'){s.top=(d.top+d.height+5)+'px';s.transformOrigin='center top'}
  else{s.top=undefined;s.bottom=(h-d.top+5)+'px';s.transformOrigin='center bottom'}
  s.height=Math.min(420,Math.max(220,h-d.height-40))+'px'}
 if(level===3&&(edge==='left'||edge==='right'))
  s.transformOrigin=(edge==='right'?'right ':'left ')+anchorY+'px'
 return s}
