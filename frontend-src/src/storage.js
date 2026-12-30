/* Browser storage: every localStorage / sessionStorage key the
 * frontend owns is declared here once, and all reads/writes go
 * through the safe accessors below (quota / private-mode /
 * corrupt-JSON failures return the fallback instead of throwing
 * into component setup). Key strings are the historical ones —
 * renaming a value would orphan existing users' saved state. */

export const STORAGE_KEYS=Object.freeze({
 theme:'pa-theme',
 font:'pa-font',
 fontSize:'pa-fs',
 dockScale:'pa-dock-scale',
 dock:'pa-dock',
 legend:'pa-legend',
 lang:'pa-lang',
 lastWorkflow:'pa-last-workflow',
 chatPending:'pa-chat-pending-v1',
 chatSessions:'pa-chat-sessions-v1',
 chatLegacy:'pa-chat-v1', /* pre-sessions shape, read-only migration */
 recipesDemo:'pa-recipes-demo-v1',
 customNodesDemo:'pa-custom-nodes-demo-v1',
})

export const SESSION_KEYS=Object.freeze({
 dshPrompted:'pa-dsh-prompted',
 agentUiClient:'pa-agent-ui-client',
 agentUiDone:'pa-agent-ui-done',
})

/* The backing store is resolved lazily (and injectable for tests)
   so importing this module never touches the DOM. */
function backend(kind,override){
 if(override)return override
 try{return kind==='session'?sessionStorage:localStorage}catch(_){return null}}

function makeAccessors(kind){
 const get=(key,fallback=null,store)=>{
  const b=backend(kind,store);if(!b)return fallback
  try{const v=b.getItem(key);return v===null?fallback:v}catch(_){return fallback}}
 /* Returns false on quota/private-mode failure instead of
    throwing, so callers with a shrink-and-retry fallback
    (chat sessions) can branch on the result. */
 const set=(key,value,store)=>{
  const b=backend(kind,store);if(!b)return false
  try{b.setItem(key,String(value));return true}catch(_){return false}}
 const remove=(key,store)=>{
  const b=backend(kind,store);if(!b)return false
  try{b.removeItem(key);return true}catch(_){return false}}
 const getJSON=(key,fallback=null,store)=>{
  const raw=get(key,null,store)
  if(raw===null)return fallback
  try{return JSON.parse(raw)}catch(_){return fallback}}
 const setJSON=(key,value,store)=>{
  let raw;try{raw=JSON.stringify(value)}catch(_){return false}
  return set(key,raw,store)}
 return{get,set,remove,getJSON,setJSON}}

const local=makeAccessors('local')
const session=makeAccessors('session')

export const storageGet=local.get
export const storageSet=local.set
export const storageRemove=local.remove
export const storageGetJSON=local.getJSON
export const storageSetJSON=local.setJSON

export const sessionGet=session.get
export const sessionSet=session.set
export const sessionRemove=session.remove
export const sessionGetJSON=session.getJSON
export const sessionSetJSON=session.setJSON
