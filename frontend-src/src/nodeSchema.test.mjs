import {test} from 'node:test'
import assert from 'node:assert/strict'
import {NODE_FIELDS,defaultNode,normalizeNodeParams,portsFor,syncBranchGates,
 validateNodeParams,summaryFor,visibleFields} from './nodeSchema.js'
import {NODE_TYPES} from './lib.js'

test('all 28 builtin node types have a hand-picked field schema',()=>{
 const builtin=Object.keys(NODE_TYPES).filter(t=>t!=='custom')
 assert.equal(builtin.length,28)
 for(const type of builtin){
  assert.ok(NODE_FIELDS[type]?.length>0,type)
  const n=defaultNode(type)
  assert.equal(n.type,type)
  assert.ok(visibleFields(n).length>0,type+' visible fields')}})

test('only prompt-like nodes carry an objective/prompt field',()=>{
 for(const type of Object.keys(NODE_TYPES).filter(t=>t!=='custom')){
  const keys=NODE_FIELDS[type].map(f=>f.k)
  const promptLike=keys.includes('objective')||keys.includes('prompt')
  assert.equal(promptLike,['llm','dispatch','skill','prompt'].includes(type),type)}
 const http=defaultNode('http')
 assert.equal(http.objective,'')
 assert.ok(NODE_FIELDS.http.some(f=>f.k==='url'))
 assert.ok(NODE_FIELDS.http.some(f=>f.k==='method'))
 assert.ok(NODE_FIELDS.file.some(f=>f.k==='path'&&f.kind==='path'))
 assert.ok(NODE_FIELDS.code.some(f=>f.store==='preset'))})

test('legacy objective-as-param nodes migrate into config',()=>{
 const doc=normalizeNodeParams({type:'doc_extract',preset:'',objective:'docs/a.pdf',
  config:{source:'docs/a.pdf',format:'pdf'}})
 assert.equal(doc.config.path,'docs/a.pdf')
 assert.equal(doc.config.source,undefined)
 assert.equal(doc.objective,'')
 const code=normalizeNodeParams({type:'code',preset:'shell',objective:'print(1)',config:{}})
 assert.equal(code.preset,'shell') /* not silently rewritten to python */
 assert.ok(validateNodeParams(code).some(e=>e.includes('不支持')))
 assert.equal(code.config.code,'print(1)')
 const llm=normalizeNodeParams({type:'llm',preset:'coder',objective:'改代码',config:{}})
 assert.equal(llm.preset,'accurate')
 assert.equal(llm.config.role,'coder')
 assert.equal(llm.objective,'改代码')
 const http=normalizeNodeParams({type:'http',preset:'',objective:'https://x.test',
  config:{headers:'Content-Type: application/json'}})
 assert.equal(http.config.url,'https://x.test')
 assert.deepEqual(http.config.headers,{'Content-Type':'application/json'})
 const assigner=normalizeNodeParams({type:'assigner',preset:'',objective:'',
  config:{assignments:'n = 3\ns = {{input}}'}})
 assert.deepEqual(assigner.config.assignments,{n:3,s:'{{input}}'})})

test('multi-branch ports: condition true/false, classifier per category',()=>{
 const cond=defaultNode('condition')
 assert.deepEqual(portsFor(cond).outputs.map(p=>p.id),['true','false'])
 assert.equal(cond.config.expression,'contains:完成')
 const cls=defaultNode('classifier')
 assert.deepEqual(portsFor(cls).outputs.map(p=>p.id),['咨询','投诉','其他'])
 assert.deepEqual(portsFor(defaultNode('start')).inputs,[])
 assert.deepEqual(portsFor(defaultNode('end')).outputs,[])
 assert.equal(portsFor(defaultNode('aggregator')).inputs[0].label,'文本')
 assert.equal(portsFor(defaultNode('aggregator')).inputs[0].kind,'text')})

test('branch edges sync downstream gate and clear when removed',()=>{
 const nodes=[{id:'a',type:'condition',config:{}},
  {id:'b',type:'llm',config:{}},{id:'c',type:'end',config:{}}]
 syncBranchGates(nodes,[{from:'a',to:'b',branch:'true'},
  {from:'a',to:'c',branch:'true'},{from:'a',to:'c',branch:'false'}])
 assert.equal(nodes[1].config.branch,'true')
 assert.deepEqual(nodes[2].config.branches,['true','false'])
 syncBranchGates(nodes,[])
 assert.equal(nodes[1].config.branch,undefined)
 assert.equal(nodes[2].config.branches,undefined)})

test('validation flags missing required params, summary uses real params',()=>{
 const http=defaultNode('http')
 assert.ok(validateNodeParams(http).some(e=>e.includes('URL')))
 http.config.url='https://example.com'
 assert.deepEqual(validateNodeParams(http),[])
 assert.equal(summaryFor(http),'GET https://example.com')
 const cond=defaultNode('condition');cond.config.op='gt';cond.config.arg='abc'
 normalizeNodeParams(cond)
 assert.ok(validateNodeParams(cond).some(e=>e.includes('数字')))})

test('custom node fields and ports come from its definition',()=>{
 const n={type:'custom',preset:'cn_x',objective:'描述',config:{
  custom_node_id:'cn_x',inputs:{topic:'AI'},
  custom_definition:{name:'x',execution:{kind:'prompt'},
   inputs:[{name:'topic',label:'主题',required:true},{name:'count',type:'number'}],
   outputs:[{name:'result'},{name:'raw'}]}}}
 normalizeNodeParams(n)
 assert.deepEqual(visibleFields(n).slice(1).map(f=>f.k),['inputs.topic','inputs.count'])
 assert.deepEqual(portsFor(n).outputs.map(p=>p.id),['result','raw'])
 assert.equal(n.objective,'描述')})

test('validate: number range, param placeholder, search query optional',()=>{
 const b=defaultNode('browser');b.preset='snapshot';b.config.offset=-1
 assert.ok(validateNodeParams(b).some(e=>e.includes('不能小于')))
 const s=defaultNode('search');s.config.query=''
 assert.ok(!validateNodeParams(s).some(e=>e.includes('搜索词')))
 const l=defaultNode('llm');l.objective='处理 {{param.topic}}'
 assert.ok(validateNodeParams(l).some(e=>e.includes('{{param.topic}} 未填')))})

test('canvas schema projects to the committed contract snapshot',async()=>{
 /* Lock with the backend declarative schema
    (internal/workflow/workflow/schema.go): this side asserts
    nodeSchema.js == snapshot, the Go contract test asserts
    backend == snapshot. Regenerate after an intentional change:
    node scripts/dump-node-schema.mjs, then update schema.go. */
 const {readFileSync}=await import('node:fs')
 const {projectNodeSchema}=await import('../../scripts/dump-node-schema.mjs')
 const snap=JSON.parse(readFileSync(new URL('./nodeSchema.snapshot.json',import.meta.url),'utf8'))
 assert.deepEqual(projectNodeSchema(),snap)})
