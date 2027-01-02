/* API client: the single exit point for every backend request.
 *
 * Before this module, ~97 call sites shared one JSON helper in
 * lib.js while streaming / zip / blob / health / upload / SSE
 * paths each hand-rolled fetch() with their own header, cookie
 * and error handling. Everything now goes through here:
 *
 *  - auth cookie: credentials:'same-origin' on fetch, XHR and
 *    EventSource alike (the session cookie is the only auth).
 *  - error shape: api() always resolves {ok,status,data,error}
 *    where error is the normalised {code,message} from the
 *    payload (data.error object / string, or data.message),
 *    or null. data is the raw payload, unchanged, so existing
 *    data.* reads keep working. Network failures still throw,
 *    as before; callers distinguish them from HTTP errors.
 *  - timeout: one mechanism. Default DEFAULT_TIMEOUT_MS when
 *    the caller passes no AbortSignal; a caller signal means
 *    the caller owns the deadline (canvas import stages, chat
 *    wait watchdog) and no default is layered on top.
 *    timeoutMs:0 disables, an explicit timeoutMs composes with
 *    a caller signal. A timeout throws {name:'TimeoutError',
 *    code:'timeout'} and does NOT raise backend-down (a slow
 *    endpoint is not a dead daemon); a caller abort rethrows
 *    the caller's reason untouched.
 *  - backend up/down events: lever:backend-up on any response,
 *    lever:backend-down on a network-level failure — the App
 *    shell banner contract. Callers that historically stayed
 *    silent (health probe, agent-ui report, blob downloads)
 *    pass notify:false to keep that behaviour.
 *
 * Long-running calls opt out explicitly at the call site
 * (timeoutMs:0): chat send, model test, browser navigate /
 * screenshot, env fix, backup / restore, capability and
 * knowledge imports — their server-side deadlines (or the
 * user's configured request_timeout_ms) govern instead. */

import {t,lang} from './i18n.js'

export const DEFAULT_TIMEOUT_MS=120000

export function normalizeApiError(data){
 const e=data?.error
 if(typeof e==='string'&&e)return{code:'',message:e}
 if(e&&typeof e==='object'&&(e.message||e.code))
  /* user_message is the Chinese UI wording; message is the
     English text. Render by interface language. */
  return{code:e.code||'',message:(lang.value==='en'
   ?(e.message||e.user_message):(e.user_message||e.message))||''}
 if(typeof data?.message==='string'&&data.message)
  return{code:'',message:data.message}
 return null}

/* Human text for a failed api() result, with the caller's
   fallback when the payload carried no message. */
export const apiErrorText=(r,fallback)=>
 r?.error?.message||(fallback?t(fallback):'')||('HTTP '+(r?.status??'?'))

const isFormBody=b=>
 (typeof FormData!=='undefined'&&b instanceof FormData)||
 (typeof Blob!=='undefined'&&b instanceof Blob)||
 (typeof URLSearchParams!=='undefined'&&b instanceof URLSearchParams)

export function createApiClient(deps={}){
 const fetchImpl=deps.fetchImpl||((...a)=>fetch(...a))
 const dispatch=deps.dispatch||(name=>{
  if(typeof dispatchEvent==='function')
   dispatchEvent(new CustomEvent(name))})

 /* Compose caller signal + optional timeout into one signal.
    Returns {signal, timedOut(), cleanup()}; signal is
    undefined when neither applies (plain fetch, as before). */
 function composeSignal(opts){
  const caller=opts.signal||null
  const timeoutMs=opts.timeoutMs!==undefined?opts.timeoutMs
   :(caller?0:DEFAULT_TIMEOUT_MS)
  if(!caller&&!timeoutMs)
   return{signal:undefined,timedOut:()=>false,cleanup(){}}
  if(caller&&!timeoutMs)
   return{signal:caller,timedOut:()=>false,cleanup(){}}
  const ctl=new AbortController()
  let timedOut=false,timer=null
  const onCallerAbort=()=>ctl.abort(caller.reason)
  if(caller){
   if(caller.aborted)ctl.abort(caller.reason)
   else caller.addEventListener('abort',onCallerAbort,{once:true})}
  if(timeoutMs>0)timer=setTimeout(()=>{
   timedOut=true
   const err=new Error(t('请求超时（{0} 秒无响应）',Math.round(timeoutMs/1000)))
   err.name='TimeoutError';err.code='timeout';err.timeoutMs=timeoutMs
   ctl.abort(err)},timeoutMs)
  return{signal:ctl.signal,timedOut:()=>timedOut,
   cleanup(){clearTimeout(timer)
    caller?.removeEventListener?.('abort',onCallerAbort)}}}

 async function raw(path,opts={}){
  const{timeoutMs,signal,notify=true,headers,json,...rest}=opts
  const composed=composeSignal({timeoutMs,signal})
  /* JSON content type by default (the old lib.js helper sent
     it on every call, GET included); FormData/Blob bodies let
     the browser set the type; json:false / apiRaw callers
     that historically sent none opt out explicitly. */
  const wantJson=json!==undefined?json:!isFormBody(rest.body)
  const finalHeaders={...(wantJson?{'Content-Type':'application/json'}:{}),
   ...(headers||{})}
  let r
  try{
   r=await fetchImpl(path,{credentials:'same-origin',...rest,
    headers:finalHeaders,signal:composed.signal})
  }catch(e){
   composed.cleanup()
   if(composed.timedOut())throw e
   if(signal?.aborted)throw e /* caller abort: not a backend failure */
   if(notify)dispatch('lever:backend-down')
   throw e}
  composed.cleanup()
  if(notify)dispatch('lever:backend-up')
  return r}

 /* JSON request -> {ok,status,data,error}; never throws on an
    HTTP error status, throws on network failure / timeout /
    caller abort exactly like the old helper. */
 async function api(path,opts={}){
  const r=await raw(path,opts)
  let data=null;try{data=await r.json()}catch(e){
   if(opts.signal?.aborted)throw e}
  return{ok:r.ok,status:r.status,data,error:normalizeApiError(data)}}

 /* Raw response for streaming (chat SSE) and blob downloads. */
 const apiRaw=(path,opts={})=>raw(path,{json:false,...opts})

 /* Health probe: silent, uncached, short deadline; resolves
    the Response (or throws on network failure) like the raw
    fetch it replaces. */
 const health=()=>raw('/healthz',
  {cache:'no-store',notify:false,json:false,timeoutMs:10000})

 /* Multipart upload with progress (chat attachments). XHR is
    the only API with upload progress; no timeout, matching
    the original (large attachments on slow links). Resolves
    {ok,status,data,error}; rejects only on network error. */
 function apiUpload(path,body,{onProgress}={}){
  return new Promise((resolve,reject)=>{
   const xhr=new XMLHttpRequest()
   xhr.open('POST',path)
   xhr.withCredentials=true
   if(onProgress)xhr.upload.onprogress=e=>{
    if(e.lengthComputable)onProgress(e.loaded,e.total)}
   xhr.onload=()=>{
    let data=null;try{data=JSON.parse(xhr.responseText)}catch(e){}
    resolve({ok:xhr.status>=200&&xhr.status<300,
     status:xhr.status,data,error:normalizeApiError(data)})}
   xhr.onerror=()=>reject(new Error(t('上传失败（网络）')))
   xhr.send(body)})}

 /* Server-sent events (task/approval stream, agent-ui bridge):
    same-origin cookie auth, caller owns onmessage/onerror. */
 const openEvents=(path='/api/events')=>
  new EventSource(path,{withCredentials:true})

 return{api,apiRaw,health,apiUpload,openEvents}}

export const apiClient=createApiClient()
export const api=apiClient.api
export const apiRaw=apiClient.apiRaw
export const health=apiClient.health
export const apiUpload=apiClient.apiUpload
export const openEvents=apiClient.openEvents
