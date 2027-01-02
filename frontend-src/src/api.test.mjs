import {test} from 'node:test'
import assert from 'node:assert/strict'
import {createApiClient,normalizeApiError,apiErrorText,
 DEFAULT_TIMEOUT_MS} from './api.js'
import {setLang} from './i18n.js'

const jsonRes=(status,data)=>({ok:status>=200&&status<300,status,
 json:async()=>data})
function harness(handler){
 const events=[],calls=[]
 const client=createApiClient({
  fetchImpl:async(path,opts)=>{calls.push([path,opts]);return handler(path,opts)},
  dispatch:name=>events.push(name)})
 return{client,events,calls}}

test('api: cookie auth, JSON header, normalised error, backend-up',async()=>{
 const{client,events,calls}=harness(async()=>
  jsonRes(403,{error:{code:'forbidden',message:'不许'}}))
 const r=await client.api('/api/tasks',{method:'POST',body:'{}'})
 assert.equal(calls[0][1].credentials,'same-origin')
 assert.equal(calls[0][1].headers['Content-Type'],'application/json')
 assert.deepEqual(r.error,{code:'forbidden',message:'不许'})
 assert.equal(r.data.error.code,'forbidden') /* raw payload untouched */
 assert.deepEqual(events,['lever:backend-up'])})

test('api: error shapes (string / message / none)',()=>{
 assert.deepEqual(normalizeApiError({error:'坏了'}),{code:'',message:'坏了'})
 assert.deepEqual(normalizeApiError({message:'提示'}),{code:'',message:'提示'})
 assert.equal(normalizeApiError({ok:true}),null)
 assert.equal(apiErrorText({error:{message:'x'}},'fb'),'x')
 assert.equal(apiErrorText({error:null,status:500},'fb'),'fb')})

test('api: FormData body gets no JSON content type',async()=>{
 const{client,calls}=harness(async()=>jsonRes(200,{ok:true}))
 await client.api('/api/import',{method:'POST',body:new FormData()})
 assert.equal(calls[0][1].headers['Content-Type'],undefined)})

test('api: network failure raises backend-down and rethrows',async()=>{
 const{client,events}=harness(async()=>{throw new TypeError('fetch failed')})
 await assert.rejects(client.api('/api/tasks'),/fetch failed/)
 assert.deepEqual(events,['lever:backend-down'])})

test('api: notify:false stays silent (health/report/blob paths)',async()=>{
 const{client,events}=harness(async()=>{throw new TypeError('down')})
 await assert.rejects(client.api('/api/x',{notify:false}))
 assert.deepEqual(events,[])})

test('api: default timeout applies without caller signal',async()=>{
 const{client,calls}=harness(async(path,opts)=>{
  assert.ok(opts.signal) /* composed timeout signal */
  return jsonRes(200,{})})
 await client.api('/api/tasks')
 assert.ok(DEFAULT_TIMEOUT_MS>0)
 assert.equal(calls.length,1)})

test('api: timeout throws TimeoutError, no backend-down',async()=>{
 const{client,events}=harness((path,opts)=>new Promise((_,rej)=>{
  opts.signal.addEventListener('abort',()=>rej(opts.signal.reason))}))
 await assert.rejects(client.api('/api/slow',{timeoutMs:10}),
  e=>e.name==='TimeoutError'&&e.code==='timeout')
 assert.deepEqual(events,[])})

test('api: caller signal owns deadline, abort reason preserved',async()=>{
 const ctl=new AbortController()
 const{client,events,calls}=harness((path,opts)=>new Promise((_,rej)=>{
  opts.signal.addEventListener('abort',()=>rej(opts.signal.reason))}))
 const p=client.api('/api/chat',{method:'POST',body:'{}',signal:ctl.signal})
 assert.equal(calls[0][1].signal,ctl.signal) /* no layered default */
 ctl.abort(new Error('import-timeout'))
 await assert.rejects(p,/import-timeout/)
 assert.deepEqual(events,[]) /* caller abort is not backend-down */})

test('api: timeoutMs:0 disables the deadline',async()=>{
 const{client,calls}=harness(async()=>jsonRes(200,{}))
 await client.api('/api/backup',{method:'POST',body:'{}',timeoutMs:0})
 assert.equal(calls[0][1].signal,undefined)})

test('health: uncached, silent, no JSON header',async()=>{
 const{client,events,calls}=harness(async()=>({ok:true,status:200}))
 const r=await client.health()
 assert.equal(r.ok,true)
 assert.equal(calls[0][0],'/healthz')
 assert.equal(calls[0][1].cache,'no-store')
 assert.equal(calls[0][1].headers['Content-Type'],undefined)
 assert.deepEqual(events,[])})

test('api: error language follows interface language',()=>{
 const payload={error:{code:'x',message:'Incorrect credentials',
  user_message:'凭据不正确'}}
 setLang('zh')
 assert.equal(normalizeApiError(payload).message,'凭据不正确')
 setLang('en')
 assert.equal(normalizeApiError(payload).message,'Incorrect credentials')
 setLang('zh')})
