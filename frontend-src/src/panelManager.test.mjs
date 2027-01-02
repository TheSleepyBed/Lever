import {test} from 'node:test'
import assert from 'node:assert/strict'
import {effect} from 'vue'
import {createPanelManager,PANEL_DURATIONS,durationMs,
 dockPanelStyle,pickerPanelStyle,pickerL3Width} from './panelManager.js'

const wait=ms=>new Promise(r=>setTimeout(r,ms))
/* closeMs is the token fallback; in Node there is no document,
   so tokenMs returns it verbatim. */
const fast={closeMs:5,closeToken:'--dur-test'}

test('durations mirror tokens.css values',()=>{
 assert.equal(PANEL_DURATIONS.close.token,'--dur-200')
 assert.equal(durationMs('close'),200)
 assert.equal(durationMs('l3Close'),180)
 assert.equal(durationMs('pickerLeave'),500)
 assert.equal(durationMs('hoverTip'),2000)})

test('mutual exclusion: opening one shrinks the other first',async()=>{
 const p=createPanelManager(),events=[]
 p.register('picker',{...fast,onOpen:()=>events.push('picker-open'),
  onClose:()=>events.push('picker-closed')})
 p.register('recipes',{...fast,onOpen:()=>events.push('recipes-open')})
 p.open('picker');assert.equal(p.isOpen('picker'),true)
 p.open('recipes')
 /* picker still open (shrinking), recipes not yet */
 assert.equal(p.isOpen('picker'),true)
 assert.equal(p.closing('picker'),true)
 assert.equal(p.isOpen('recipes'),false)
 await wait(20)
 assert.equal(p.isOpen('picker'),false)
 assert.equal(p.isOpen('recipes'),true)
 assert.deepEqual(events,['picker-open','picker-closed','recipes-open'])})

test('close callback fires after animation; immediate if closed',async()=>{
 const p=createPanelManager();let n=0
 p.register('cap',fast)
 p.close('cap',()=>n++);assert.equal(n,1)
 p.open('cap');p.close('cap',()=>n++)
 assert.equal(n,1);await wait(20);assert.equal(n,2)
 assert.equal(p.isOpen('cap'),false)})

test('toggle + external open-state adapter (cap/sideOpen shape)',async()=>{
 const p=createPanelManager();let side=false
 p.register('cap',{...fast,isOpen:()=>side,setOpen:v=>side=v})
 p.toggle('cap');assert.equal(side,true)
 p.toggle('cap');await wait(20);assert.equal(side,false)})

test('newer open supersedes a pending open (last wins)',async()=>{
 const p=createPanelManager()
 p.register('a',fast);p.register('b',fast);p.register('c',fast)
 p.open('a');p.open('b');p.open('c')
 await wait(30)
 assert.equal(p.isOpen('a'),false)
 assert.equal(p.isOpen('b'),false)
 assert.equal(p.isOpen('c'),true)})

test('sub-group panel does not exclude dock panels (picker L3)',async()=>{
 const p=createPanelManager();let cat=null
 p.register('picker',fast)
 p.register('picker-l3',{...fast,group:'picker-sub',
  isOpen:()=>!!cat,setOpen:v=>{if(!v)cat=null}})
 p.open('picker');cat='reasoning'
 p.close('picker-l3');await wait(20)
 assert.equal(cat,null);assert.equal(p.isOpen('picker'),true)})

test('a new panel only registers; coordinator unchanged',async()=>{
 const p=createPanelManager()
 p.register('picker',fast);p.open('picker')
 p.register('brand-new',fast);p.open('brand-new')
 await wait(20)
 assert.equal(p.isOpen('picker'),false)
 assert.equal(p.isOpen('brand-new'),true)
 assert.throws(()=>p.open('nope'),/unknown panel/)})

test('manager-owned open state is reactive (templates re-render)',async()=>{
 const p=createPanelManager(),seen=[]
 p.register('picker',fast)
 effect(()=>seen.push(p.isOpen('picker')))
 p.open('picker');p.close('picker');await wait(20)
 assert.deepEqual(seen,[false,true,false])})

test('anchors + geometry helpers keep dock-hugging layout',()=>{
 const p=createPanelManager()
 p.setAnchor('picker-l3',{y:123});assert.equal(p.anchor('picker-l3').y,123)
 const wrap={w:1200,h:700},dockRect={left:1100,top:60,width:48,height:400}
 const s=dockPanelStyle({wrap,dockRect,edge:'right'})
 assert.equal(s.right,'105px');assert.equal(s.width,'260px')
 assert.equal(s.transformOrigin,'right center')
 const cap=dockPanelStyle({wrap,dockRect,edge:'right',
  maxWidth:320,minWidthVert:170,minWidthHoriz:190})
 assert.equal(cap.width,'320px')
 assert.equal(pickerL3Width('custom',1200),580)
 assert.equal(pickerL3Width('reasoning',1200),320)
 const l3=pickerPanelStyle({level:3,wrap,dockRect,edge:'right',
  l3Width:320,anchorY:123})
 assert.equal(l3.transformOrigin,'right 123px')
 assert.equal(l3.right,'263px')})
