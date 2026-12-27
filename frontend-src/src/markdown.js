// Safe Markdown renderer: HTML is escaped first, then a small subset
// (headings, lists, bold/italic, code, blockquote, hr, links) is applied
// on the escaped text, so raw HTML/script can never reach the DOM.
// Links only allow http/https/mailto and open with noopener.
// LaTeX via locally bundled KaTeX (trust:false), $..$ inline, $$..$$ block.
import katex from 'katex'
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
 s=s.replace(/\u0001(\d+)\u0001/g,(m,i)=>`<code>${codes[+i]}</code>`)
 return s}
export function renderMd(src){
 const maths=[]
 const stash=(tex,display)=>{let html
  try{html=katex.renderToString(tex,{displayMode:display,trust:false,throwOnError:false})}
  catch(e){html='<code>'+esc(tex)+'</code>'}
  maths.push(display?`<div class="math-block">${html}</div>`:html)
  return '\u0002'+(maths.length-1)+'\u0002'}
 let text=String(src??'')
 text=text.replace(/\$\$([\s\S]+?)\$\$/g,(m,t)=>stash(t.trim(),true))
 text=text.replace(/(^|[^\\$])\$([^$\n]+?)\$/g,(m,p,t)=>
  /^\s|\s$/.test(t)?m:p+stash(t,false))
 const lines=esc(text).split(/\r?\n/),out=[]
 let list=null,code=null,codeLang='',quote=[]
 const codeBlock=(lines,lang)=>`<div class="codeblock"><div class="codehead"><span>${lang||'code'}</span><button type="button" class="codecopy" title="复制代码">复制</button></div><pre><code>${lines.join('\n')}</code></pre></div>`
 const closeList=()=>{if(list){out.push(`</${list}>`);list=null}}
 const closeQuote=()=>{if(quote.length){out.push(`<blockquote>${quote.map(inline).join('<br>')}</blockquote>`);quote=[]}}
 for(const raw of lines){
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
 return out.join('\n').replace(/\u0002(\d+)\u0002/g,(m,i)=>maths[+i])}
