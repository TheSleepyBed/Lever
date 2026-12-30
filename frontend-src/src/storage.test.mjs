import {test} from 'node:test'
import assert from 'node:assert/strict'
import {STORAGE_KEYS,SESSION_KEYS,storageGet,storageSet,
 storageRemove,storageGetJSON,storageSetJSON} from './storage.js'

function fakeStore(seed={}){
 const map=new Map(Object.entries(seed))
 return{getItem:k=>map.has(k)?map.get(k):null,
  setItem:(k,v)=>map.set(k,String(v)),
  removeItem:k=>map.delete(k),map}}

test('keys are the historical pa-* strings (no orphaned state)',()=>{
 assert.equal(STORAGE_KEYS.theme,'pa-theme')
 assert.equal(STORAGE_KEYS.dockScale,'pa-dock-scale')
 assert.equal(STORAGE_KEYS.chatSessions,'pa-chat-sessions-v1')
 assert.equal(STORAGE_KEYS.chatLegacy,'pa-chat-v1')
 assert.equal(SESSION_KEYS.dshPrompted,'pa-dsh-prompted')
 const all=[...Object.values(STORAGE_KEYS),...Object.values(SESSION_KEYS)]
 assert.equal(new Set(all).size,all.length) /* no duplicate keys */})

test('get/set/remove round-trip with fallback',()=>{
 const b=fakeStore()
 assert.equal(storageGet('k','fb',b),'fb')
 assert.equal(storageSet('k',42,b),true)
 assert.equal(storageGet('k',null,b),'42') /* string coercion, as setItem */
 storageRemove('k',b)
 assert.equal(storageGet('k',null,b),null)})

test('JSON round-trip; corrupt JSON returns fallback, never throws',()=>{
 const b=fakeStore({bad:'{oops',nul:'null'})
 assert.equal(storageSetJSON('obj',{a:1},b),true)
 assert.deepEqual(storageGetJSON('obj',null,b),{a:1})
 assert.deepEqual(storageGetJSON('bad',{fb:1},b),{fb:1})
 assert.equal(storageGetJSON('missing','fb',b),'fb')
 assert.equal(storageGetJSON('nul','fb',b),null) /* stored null is a value */})

test('quota failure returns false (chat shrink-and-retry branch)',()=>{
 const b={getItem:()=>null,removeItem:()=>{},
  setItem:()=>{throw new Error('QuotaExceededError')}}
 assert.equal(storageSet('k','v',b),false)
 assert.equal(storageSetJSON('k',{a:1},b),false)})

test('throwing backend (private mode) reads as fallback',()=>{
 const b={getItem:()=>{throw new Error('denied')},
  setItem:()=>{throw new Error('denied')},
  removeItem:()=>{throw new Error('denied')}}
 assert.equal(storageGet('k','fb',b),'fb')
 assert.deepEqual(storageGetJSON('k',[],b),[])})
