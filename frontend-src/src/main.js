import {createApp} from 'vue'
import App from './App.vue'
import './tokens.css'
import './style.css'
import './katex.css'
import {startAgentUiBridge} from './agentUi.js'
createApp(App).mount('#app')
startAgentUiBridge()

/* Sliding indicators for .seg / .tabs: a pill (or underline) glides to
   the active button with a spring; its translucent border/glow shows
   while moving and fades away once settled (see style.css .moving). */
const settleTimers=new WeakMap()
function slideInd(box,indClass){
 let ind=box.querySelector(':scope > .'+indClass)
 const on=box.querySelector(':scope > button.on')
 if(!on){ind?.remove();box.classList.remove('has-ind','moving');return}
 const fresh=!ind
 if(fresh){ind=document.createElement('span');ind.className=indClass+' noanim'
  box.prepend(ind);box.classList.add('has-ind')}
 const x=on.offsetLeft,w=on.offsetWidth
 if(ind.dataset.x==String(x)&&ind.dataset.w==String(w))return
 ind.dataset.x=x;ind.dataset.w=w
 ind.style.width=w+'px';ind.style.transform=`translateX(${x}px)`
 if(fresh){requestAnimationFrame(()=>ind.classList.remove('noanim'));return}
 box.classList.add('moving')
 clearTimeout(settleTimers.get(box))
 settleTimers.set(box,setTimeout(()=>box.classList.remove('moving'),560))}
function slideAll(){
 document.querySelectorAll('.seg').forEach(b=>slideInd(b,'seg-ind'))
 document.querySelectorAll('.tabs').forEach(b=>slideInd(b,'tab-ind'))}
let slideQueued=false
function queueSlide(){if(slideQueued)return;slideQueued=true
 requestAnimationFrame(()=>{slideQueued=false;slideAll()})}
new MutationObserver(muts=>{
 if(muts.some(m=>m.type==='childList'
   ?[...m.addedNodes,...m.removedNodes].some(n=>n.nodeType===1
     &&!n.classList?.contains('seg-ind')&&!n.classList?.contains('tab-ind'))
   :m.target.classList?.contains('on')||m.oldValue?.includes('on')))queueSlide()
}).observe(document.body,{subtree:true,childList:true,attributes:true,
 attributeFilter:['class'],attributeOldValue:true})
addEventListener('resize',queueSlide)
queueSlide()
