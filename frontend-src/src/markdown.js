// Safe Markdown renderer: HTML is escaped first, then a small subset
// (headings, lists, tables, bold/italic, code, blockquote, hr, links) is applied
// on the escaped text, so raw HTML/script can never reach the DOM.
// Links only allow http/https/mailto and open with noopener.
// LaTeX via locally bundled KaTeX (trust:false), $..$ inline, $$..$$ block.
import katex from 'katex'
import {t,lang} from './i18n.js'
function esc(s){return String(s??'').replace(/&/g,'&amp;').replace(/</g,'&lt;')
 .replace(/>/g,'&gt;').replace(/"/g,'&quot;').replace(/'/g,'&#39;')}
function inline(s){
 const codes=[]
 s=s.replace(/`([^`\n]+)`/g,(m,c)=>{codes.push(c);return '\u0001'+(codes.length-1)+'\u0001'})
 s=s.replace(/\[([^\]]+)\]\((https?:\/\/[^\s)]+|mailto:[^\s)]+)\)/g,
  (m,t,u)=>`<a href="${u}" target="_blank" rel="noopener noreferrer">${t}</a>`)
 s=s.replace(/(^|[\s(])((?:https?:\/\/)[^\s<)]+)/g,
  (m,p,u)=>`${p}<a href="${u}" target="_blank" rel="noopener noreferrer">${u}</a>`)
 s=s.replace(/\*\*([^*]+)\*\*/g,'<strong>$1</strong>')
 s=s.replace(/__([^_]+)__/g,'<strong>$1</strong>')
 s=s.replace(/(^|[^*])\*([^*\n]+)\*/g,'$1<em>$2</em>')
 s=s.replace(/~~([^~]+)~~/g,'<del>$1</del>')
 s=s.replace(/\u0001(\d+)\u0001/g,(m,i)=>codes[+i]!==undefined?`<code>${codes[+i]}</code>`:'')
 return s}
export function prettyJsonText(src){
 const t=String(src??'').trim()
 if(!((t.startsWith('{')&&t.endsWith('}'))||(t.startsWith('[')&&t.endsWith(']'))))return null
 try{return JSON.stringify(JSON.parse(t),null,2)}catch(e){return null}}
/* Humanize agent envelopes: {status,summary,next_hint,artifacts}
   becomes readable Markdown (summary + next_hint), raw JSON kept
   pretty-printed in a collapsible fence below. */
export function humanizeText(src){
 const t=String(src??'')
 const pretty=prettyJsonText(t)
 if(pretty===null)return t
 let obj;try{obj=JSON.parse(t.trim())}catch(e){return t}
 if(obj&&typeof obj==='object'&&!Array.isArray(obj)&&(obj.summary||obj.next_hint||obj.content||obj.text)){
  const parts=[]
  if(obj.summary)parts.push(String(obj.summary))
  if(obj.content&&obj.content!==obj.summary)parts.push(String(obj.content))
  if(obj.text&&obj.text!==obj.summary)parts.push(String(obj.text))
  if(obj.next_hint)parts.push(String(obj.next_hint))
  if(Array.isArray(obj.artifacts)&&obj.artifacts.length)
   parts.push('**'+t('产物')+'**\n'+obj.artifacts.map(a=>'- '+(typeof a==='string'?a:(a.path||a.name||JSON.stringify(a)))).join('\n'))
  parts.push('```json\n'+pretty+'\n```')
  return parts.join('\n\n')}
 return '```json\n'+pretty+'\n```'}
const mdCache=new Map()
export function renderMd(src){
 const key=lang.value+'\u0000'+String(src??'')
 const hit=mdCache.get(key);if(hit!==undefined)return hit
 const html=renderMdUncached(key)
 if(mdCache.size>300)mdCache.clear()
 mdCache.set(key,html);return html}
function renderMdUncached(src){
 const maths=[]
 const stash=(tex,display)=>{let html
  try{html=katex.renderToString(tex,{displayMode:display,trust:false,throwOnError:false})}
  catch(e){html='<code>'+esc(tex)+'</code>'}
  maths.push(display?`<div class="math-block">${html}</div>`:html)
  return '\u0002'+(maths.length-1)+'\u0002'}
 let text=humanizeText(src).replace(/[\u0001\u0002]/g,'') /* user text must not forge stash sentinels */
 text=text.replace(/\$\$([\s\S]+?)\$\$/g,(m,t)=>stash(t.trim(),true))
 text=text.replace(/(^|[^\\$])\$([^$\n]+?)\$/g,(m,p,t)=>
  /^\s|\s$/.test(t)?m:p+stash(t,false))
 const lines=esc(text).split(/\r?\n/),out=[]
 let list=null,code=null,codeLang='',quote=[]
 const codeBlock=(lines,lang)=>{if((lang||'').toLowerCase()==='json'){const p=prettyJsonText(lines.join('\n'));if(p!==null)lines=p.split('\n')}return `<div class="codeblock"><div class="codehead"><span>${lang||'code'}</span><button type="button" class="codecopy" title="${t('复制代码')}">${t('复制')}</button></div><pre><code>${lines.join('\n')}</code></pre></div>`}
 const closeList=()=>{if(list){out.push(`</${list}>`);list=null}}
 const closeQuote=()=>{if(quote.length){out.push(`<blockquote>${quote.map(inline).join('<br>')}</blockquote>`);quote=[]}}
 // GFM table: header row, |---| separator (optional : alignment), body rows.
 const splitRow=r=>{let t=r.trim();if(t.startsWith('|'))t=t.slice(1)
  if(t.endsWith('|')&&!t.endsWith('\\|'))t=t.slice(0,-1)
  return t.split(/(?<!\\)\|/).map(c=>c.trim().replace(/\\\|/g,'|'))}
 const isSep=r=>{if(!r||!r.includes('-'))return null
  const cells=splitRow(r)
  if(!cells.length||!cells.every(c=>/^:?-{1,}:?$/.test(c)))return null
  return cells.map(c=>c.startsWith(':')&&c.endsWith(':')?'center':c.endsWith(':')?'right':'left')}
 for(let li=0;li<lines.length;li++){const raw=lines[li]
  if(code!==null){
   if(/^```/.test(raw)){out.push(codeBlock(code,codeLang));code=null}
   else code.push(raw)
   continue}
  const fence=raw.match(/^```\s*([\w+-]*)/);if(fence){closeList();closeQuote();code=[];codeLang=fence[1];continue}
  const h=raw.match(/^(#{1,6})\s+(.*)$/)
  if(h){closeList();closeQuote();const n=h[1].length;out.push(`<h${n}>${inline(h[2])}</h${n}>`);continue}
  if(/^\s*(-{3,}|\*{3,}|_{3,})\s*$/.test(raw)){closeList();closeQuote();out.push('<hr>');continue}
  const q=raw.match(/^\s*&gt;\s?(.*)$/)
  if(q){closeList();quote.push(q[1]);continue}
  closeQuote()
  const aligns=raw.includes('|')?isSep(lines[li+1]):null
  if(aligns){closeList();const head=splitRow(raw),n=Math.max(head.length,aligns.length)
   const cell=(tag,c,i)=>`<${tag}${aligns[i]&&aligns[i]!=='left'?` class="u-align-${aligns[i]}"`:''}>${inline(c??'')}</${tag}>`
   let html='<div class="mdtable"><table><thead><tr>'
   for(let i=0;i<n;i++)html+=cell('th',head[i],i)
   html+='</tr></thead><tbody>';li+=2
   for(;li<lines.length&&lines[li].trim()&&lines[li].includes('|');li++){
    const row=splitRow(lines[li]);html+='<tr>'
    for(let i=0;i<n;i++)html+=cell('td',row[i],i)
    html+='</tr>'}
   li--;out.push(html+'</tbody></table></div>');continue}
  const ul=raw.match(/^\s*[-*+]\s+(.*)$/)
  const ol=raw.match(/^\s*\d+[.)]\s+(.*)$/)
  if(ul||ol){const want=ul?'ul':'ol'
   if(list!==want){closeList();out.push(`<${want}>`);list=want}
   out.push(`<li>${inline((ul||ol)[1])}</li>`);continue}
  closeList()
  if(!raw.trim())continue
  out.push(`<p>${inline(raw)}</p>`)}
 if(code!==null)out.push(codeBlock(code,codeLang))
 closeList();closeQuote()
 return out.join('\n').replace(/\u0002(\d+)\u0002/g,(m,i)=>maths[+i]??'')}
