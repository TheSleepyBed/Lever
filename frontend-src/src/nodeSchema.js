/* Node parameter schema: the single hand-authored definition of what
   each of the 28 node types actually takes. Fields mirror the Go
   handlers (internal/compose/handlers*.go) — config is the canonical
   store; internal/api/convert.go lifts config keys the handlers read
   from inputs. Only llm / dispatch / skill / prompt carry a prompt-like
   objective; every other node gets its real parameters (path, url,
   method, language, expression, ...) and no prompt field. */
import {NODE_TYPES,NODE_PORTS,PORT_LABEL} from './lib.js'
import {t} from './i18n.js'

export const ROLES=['researcher','analyst','coder','reviewer','planner','operator','writer']
const roleOpts=ROLES.map(r=>[r,r])
const preset=(options,label='模式 preset')=>({k:'preset',store:'preset',label,kind:'select',options})
const role={k:'role',label:'角色 role',kind:'select',options:roleOpts}
const objective=(label,help)=>({k:'objective',store:'objective',label,kind:'textarea',rows:4,req:1,help})
const textIn={k:'text',label:'输入文本 text（可选）',kind:'textarea',rows:3,
 help:'留空则用上游节点输出；填了则固定用这段文本求值/分类/提取。'}
const useModel={k:'use_model',label:'规则未命中时用模型 use_model',kind:'switch',
 help:'关：只走确定性规则（不占模型租约）；开：规则未命中才调模型，结果仍校验在给定集合内。'}
const timeout=(def)=>({k:'timeout_ms',label:'超时 timeout_ms（毫秒）',kind:'number',min:0,step:1000,
 help:def?`0 或留空用默认 ${def}。`:'0 或留空不设超时。'})
const pathF=(label,help,req=1)=>({k:'path',label,kind:'path',req,mono:1,
 ph:'如 docs/report.md（工作区相对路径）',help:help||'只能是工作区内的相对路径，绝对路径与 ../ 会被后端拒绝。'})
const whenPreset=(...ps)=>n=>ps.includes(n.preset)

/* Field kinds: text | textarea | number | select | switch | path |
   url | kv (map, one "键 = 值" per line) | kvlist (map of lists) |
   list (array, one per line) | tags (array, comma separated) |
   json (map as JSON text). Dotted k (args.url) nests into config. */
export const NODE_FIELDS={
 llm:[preset([['accurate','accurate（准确）'],['fast','fast（快速）'],['long','long（长输出）']],'模式 preset'),
  role,
  objective('任务目标','上游结果与 Prompt 节点叠加的提示词会自动拼进模型输入，这里只写本节点要做的事。')],
 tool:[preset([['file_list','file_list 列目录'],['file_read','file_read 读文件'],
   ['run_command','run_command 受控命令'],['shell','shell 脚本']],'工具 preset'),
  {...pathF('目录路径 path'),when:whenPreset('file_list')},
  {...pathF('文件路径 path'),when:whenPreset('file_read')},
  {k:'max_bytes',label:'最多读取字节 max_bytes',kind:'number',min:0,step:1024,
   when:whenPreset('file_read'),help:'0 或留空用后端默认上限。'},
  {k:'program',label:'程序 program',kind:'text',mono:1,req:1,when:whenPreset('run_command'),
   ph:'如 go / git / python3',help:'必须在 config [tools] allowed_programs 白名单内，否则 fail-closed 拒绝。'},
  {k:'args',label:'参数 args（每行一个）',kind:'list',mono:1,when:whenPreset('run_command'),
   ph:'test\n./...'},
  {k:'script',label:'脚本 script',kind:'textarea',rows:6,mono:1,req:1,when:whenPreset('shell'),
   help:'需 config [tools] shell_enabled=true 且显式选择 shell_kind 后才可用。'},
  {k:'dir',label:'工作目录 dir（可选）',kind:'path',mono:1,when:whenPreset('run_command','shell'),
   ph:'工作区相对目录，留空为工作区根'}],
 skill:[{k:'preset',store:'preset',label:'Skill ID',kind:'text',mono:1,req:1,
   ph:'已批准并启用的 skill id',help:'在 Skills-MCP 页批准（哈希锁定）并启用后才能运行。'},
  role,
  objective('任务说明','Skill 说明书会作为上下文注入子 agent，这里写本次要它做的事。')],
 mcp:[{k:'preset',store:'preset',label:'MCP 服务名',kind:'text',mono:1,req:1,
   ph:'已批准并启用的 MCP 服务名'},
  {k:'tool',label:'工具名 tool（留空只列工具）',kind:'text',mono:1,ph:'如 search / read_file'},
  {k:'args',label:'工具参数 args（JSON 对象）',kind:'json',rows:4,mono:1,ph:'{"query": "..."}'}],
 search:[{k:'query',label:'搜索词 query',kind:'text',ph:'留空则用上游输入作搜索词'},
  {k:'language',label:'语言 language',kind:'select',
   options:[['','不限'],['zh-CN','zh-CN 中文'],['en','en 英文']]},
  {k:'time_range',label:'时间范围 time_range',kind:'select',
   options:[['','不限'],['day','近一天'],['week','近一周'],['month','近一月'],['year','近一年']]},
  {k:'categories',label:'分类 categories（可选）',kind:'text',mono:1,ph:'如 general / news'}],
 fetch:[{k:'url',label:'URL',kind:'url',req:1,ph:'https://…'},
  {k:'urls',label:'更多 URL（每行一个，可选）',kind:'list',mono:1,
   help:'含上方 URL 总共最多抓 3 个，串行抓取。'}],
 browser:[preset([['open_page','open_page 打开页面'],['snapshot','snapshot 页面快照'],
   ['act','act 执行动作']],'浏览器 preset'),
  {k:'url',label:'URL',kind:'url',req:1,when:whenPreset('open_page'),ph:'https://…'},
  {k:'offset',label:'起始元素 offset',kind:'number',min:0,when:whenPreset('snapshot')},
  {k:'limit',label:'元素数 limit',kind:'number',min:0,when:whenPreset('snapshot'),
   help:'0 或留空用后端默认。'},
  {k:'action',label:'动作 action',kind:'select',when:whenPreset('act'),options:[
   ['navigate','navigate 打开 URL'],['snapshot','snapshot 快照'],['click','click 点击元素'],
   ['type','type 输入文本'],['press','press 按键'],['scroll','scroll 滚动'],
   ['wait','wait 等待文本'],['screenshot','screenshot 截图'],
   ['source','source 查 DOM 源码'],['mouse','mouse 坐标鼠标'],
   ['screenshot_grid','screenshot_grid 网格截图']]},
  {k:'args.url',label:'URL',kind:'url',req:1,mono:1,
   when:n=>n.preset==='act'&&n.config?.action==='navigate',ph:'https://…'},
  {k:'args.ref',label:'元素编号 ref',kind:'number',min:0,
   when:n=>n.preset==='act'&&['click','type'].includes(n.config?.action),
   help:'快照里带编号的元素，如点击 [7] 就填 7。'},
  {k:'args.text',label:'文本 text',kind:'text',
   when:n=>n.preset==='act'&&['type','wait','source'].includes(n.config?.action)},
  {k:'args.key',label:'按键 key',kind:'text',mono:1,ph:'如 Enter / Tab / Escape',
   when:n=>n.preset==='act'&&n.config?.action==='press'},
  {k:'args.dy',label:'滚动像素 dy（负数向上）',kind:'number',step:100,
   when:n=>n.preset==='act'&&n.config?.action==='scroll'},
  {k:'args.selector',label:'CSS 选择器 selector（可选）',kind:'text',mono:1,
   when:n=>n.preset==='act'&&n.config?.action==='source'},
  {k:'args',label:'其余参数 args（JSON 对象，可选）',kind:'json',rows:3,mono:1,
   when:whenPreset('act'),ph:'如 {"x":100,"y":200}（mouse 坐标等）'}],
 approval:[{k:'title',label:'审批标题',kind:'text',req:1,ph:'如 批准后才允许写入 internal/auth/'},
  {k:'detail',label:'审批说明 detail',kind:'textarea',rows:3,
   help:'审批人看到的完整说明；批准走「批准」出口，拒绝则整个工作流失败（无拒绝分支）。'},
  {k:'scope',label:'影响范围 scope（可选）',kind:'text',ph:'如 写：internal/auth/*.go · 网络：无'},
  {k:'files',label:'涉及文件（每行一个，可选）',kind:'list',mono:1},
  {k:'commands',label:'涉及命令（每行一个，可选）',kind:'list',mono:1}],
 memory:[preset([['memory_read','memory_read 读记忆'],['memory_propose','memory_propose 提议记忆']],
   '记忆 preset'),
  {k:'query',label:'检索词 query',kind:'text',when:whenPreset('memory_read'),
   ph:'按相关性取记忆片段；与下方路径二选一'},
  {...pathF('记忆文件路径 path（可选）','填了则精确读该记忆文件，不再按检索词取片段。',0),
   when:whenPreset('memory_read')},
  {k:'key',label:'键 key（可选）',kind:'text',when:whenPreset('memory_propose')},
  {k:'content',label:'要记住的内容 content',kind:'textarea',rows:4,req:1,
   when:whenPreset('memory_propose'),help:'只生成待确认候选，不直接写入记忆。'}],
 file:[preset([['file_list','file_list 列目录'],['file_read','file_read 读文件'],
   ['file_write','file_write 写文件'],['file_move','file_move 移动'],
   ['file_copy','file_copy 复制'],['file_walk','file_walk 遍历目录'],
   ['file_trash','file_trash 移入回收站']],'文件操作 preset'),
  {...pathF('目录路径 path'),when:whenPreset('file_list','file_walk')},
  {...pathF('文件路径 path'),when:whenPreset('file_read','file_write','file_trash')},
  {k:'content',label:'文件内容 content',kind:'textarea',rows:6,mono:1,req:1,
   when:whenPreset('file_write'),
   help:'可用 {{节点id.output}} 绑定上游输出；纯文本则原样写入。'},
  {k:'from',label:'源路径 from',kind:'path',mono:1,req:1,when:whenPreset('file_move','file_copy')},
  {k:'to',label:'目标路径 to',kind:'path',mono:1,req:1,when:whenPreset('file_move','file_copy')},
  {k:'overwrite',label:'允许覆盖已存在文件 overwrite',kind:'switch',
   when:whenPreset('file_write','file_move','file_copy'),
   help:'关：目标已存在则失败，不会静默覆盖。'},
  {k:'max_bytes',label:'最多读取字节 max_bytes',kind:'number',min:0,step:1024,
   when:whenPreset('file_read'),help:'0 或留空用后端默认上限。'},
  {k:'max_entries',label:'最多条目 max_entries',kind:'number',min:0,step:100,
   when:whenPreset('file_walk'),help:'0 或留空用后端默认（上限 2000）。'}],
 timer:[{k:'delay_seconds',label:'延时秒数 delay_seconds',kind:'number',min:0,step:0.5,req:1,
   help:'等这么久再放行下游；等待期间不占模型租约。'}],
 schedule:[preset([['cron','cron 定时表达式'],['at_time','at_time 指定时间']],'触发方式 preset'),
  {k:'cron',label:'cron 表达式（5 段）',kind:'text',mono:1,req:1,when:whenPreset('cron'),
   ph:'0 9 * * *（每天 9 点）'},
  {k:'at',label:'指定时间 at',kind:'text',mono:1,req:1,when:whenPreset('at_time'),
   ph:'HH:MM 或 2006-01-02 15:04',help:'HH:MM 已过则顺延到明天。'}],
 prompt:[{k:'prompt',label:'Prompt（叠加进下游模型输入）',kind:'textarea',rows:5,req:1,
   help:'按链路顺序叠加，越靠后优先级越高；只影响下游模型节点。'}],
 loop:[preset([['count','count 固定次数'],['each','each 遍历列表']],'循环模式 preset'),
  {k:'count',label:'循环次数 count（1–100）',kind:'number',min:1,max:100,req:1,
   when:whenPreset('count')},
  {k:'items',label:'遍历列表 items（每行一项）',kind:'list',rows:5,req:1,when:whenPreset('each'),
   help:'每轮子图可见 {{_item}} 与 {{_iteration}}；也可连上游 file_walk 的条目。'},
  {k:'extensions',label:'文件扩展名过滤 extensions（可选）',kind:'tags',mono:1,
   when:whenPreset('each'),ph:'.mp4, .mov'},
  {k:'batch_size',label:'每轮批量 batch_size（可选）',kind:'number',min:1,when:whenPreset('each'),
   help:'>1 时每轮把多项打包成一组（如每轮一个子 agent 处理 4 个文件）。'}],
 condition_loop:[preset([['until','until 条件满足停'],['while','while 条件成立继续']],
   '循环模式 preset'),
  {k:'op',label:'条件运算符',kind:'select',options:COND_OPS()},
  {k:'arg',label:'条件参数',kind:'text',mono:1,ph:'contains 填文本，gt/lt 填数字',
   when:n=>n.config?.op!=='status_ok'},
  {k:'max_iterations',label:'最大轮次 max_iterations（1–100，防死循环）',
   kind:'number',min:1,max:100,req:1}],
 knowledge:[preset([['search','search 知识检索'],['read','read 读 Wiki 条目'],
   ['write_candidate','write_candidate 提议 Wiki 候选']],'知识 preset'),
  {k:'query',label:'检索词 query',kind:'text',when:whenPreset('search'),
   ph:'留空则用上游输入检索'},
  {k:'top_k',label:'返回条数 top_k',kind:'number',min:1,max:50,when:whenPreset('search')},
  {k:'id',label:'Wiki 条目 id',kind:'text',mono:1,req:1,when:whenPreset('read')},
  {k:'title',label:'候选标题 title',kind:'text',req:1,when:whenPreset('write_candidate')},
  {k:'content',label:'候选内容 content',kind:'textarea',rows:5,when:whenPreset('write_candidate'),
   help:'留空则用上游文本；只生成待人工确认的候选，不直接写入。'},
  {k:'category',label:'分类 category（可选）',kind:'text',when:whenPreset('write_candidate')},
  {k:'tags',label:'标签 tags（可选）',kind:'tags',when:whenPreset('write_candidate')}],
 condition:[{k:'op',label:'条件运算符',kind:'select',options:COND_OPS()},
  {k:'arg',label:'条件参数',kind:'text',mono:1,req:1,ph:'contains 填文本，gt/lt 填数字',
   when:n=>n.config?.op!=='status_ok'},
  textIn],
 classifier:[{k:'categories',label:'分类 categories（逗号分隔，每类一个出口）',kind:'tags',req:1,
   ph:'咨询,投诉,其他',help:'改分类名会同步增删右侧出口端口；已连的线按旧分类名保留。'},
  {k:'rules',label:'关键词规则 rules（每行 分类 = 词1,词2）',kind:'kvlist',rows:4,
   help:'按分类顺序先命中先得；不填规则时用分类名本身作关键词。'},
  useModel,textIn],
 code:[preset([['python','python'],['javascript','javascript']],'语言 language'),
  {k:'code',label:'代码 code',kind:'textarea',rows:8,mono:1,req:1,
   ph:'# 上游输入以 JSON 经 stdin 传入，stdout 即结果',
   help:'执行前需审批；临时目录 + PATH-only 环境 + 超时，受控执行非强沙箱。'},
  timeout('10s，上限 60s')],
 template:[{k:'template',label:'模板 template',kind:'textarea',rows:5,mono:1,req:1,
   ph:'{{input}}',help:'{{变量}} 从上游输入与下方默认值替换；缺失变量原样保留并报告。'},
  {k:'variables',label:'默认变量 variables（每行 键 = 值）',kind:'kv',rows:3,jsonValues:1}],
 aggregator:[{k:'mode',label:'聚合模式 mode',kind:'select',options:[
   ['','merge 合并全部上游'],['concat_items','concat_items 拼接条目数组']]},
  ],
 assigner:[{k:'assignments',label:'赋值 assignments（每行 变量名 = 值）',kind:'kv',rows:5,
   mono:1,req:1,jsonValues:1,ph:'result = {{input}}',
   help:'值可用 {{变量}} 引用上游与先前赋值；数字/布尔/JSON 会按类型解析。'}],
 extractor:[{k:'fields',label:'提取字段 fields（逗号分隔）',kind:'tags',req:1,ph:'姓名,电话,日期'},
  {k:'patterns',label:'正则 patterns（每行 字段 = 正则，可选）',kind:'kv',rows:3,mono:1,
   help:'先查上游字段与文本内 JSON，再走正则（第一个捕获组），最后才考虑模型。'},
  useModel,textIn],
 doc_extract:[pathF('文档路径 path','工作区相对路径，仅 txt/md/pdf，格式按扩展名识别；上限 32MB / 20 万字。')],
 http:[{k:'method',label:'方法 method',kind:'select',options:
   ['GET','POST','PUT','PATCH','DELETE','HEAD'].map(m=>[m,m])},
  {k:'url',label:'URL',kind:'url',req:1,ph:'https://…'},
  {k:'headers',label:'请求头 headers（每行 名: 值，可选）',kind:'kv',rows:3,mono:1,colon:1,
   ph:'Content-Type: application/json',
   help:'密钥类请求头在导出配方时会被剔除。'},
  {k:'body',label:'请求体 body（GET/HEAD 可留空）',kind:'textarea',rows:4,mono:1,
   help:'JSON 体会自动带 Content-Type: application/json（未手填时）。'},
  timeout('后端默认上限'),
  {k:'allow_private',label:'允许私网目标 allow_private',kind:'switch',
   help:'默认拒绝私网/回环地址（防 SSRF）；打开仍需审批，且重定向逐跳复检。'}],
 start:[{k:'variables',label:'入口变量 variables（每行 键 = 值）',kind:'kv',rows:4,jsonValues:1,
   help:'下游用 {{变量名}} 或绑定引用；无输入端口，是工作流入口。'}],
 end:[{k:'output_keys',label:'收集的输出键 output_keys（逗号分隔，可选）',kind:'tags',
   help:'留空收集全部上游输出；多条分支汇入时只收集实际运行的那条。无输出端口。'}],
 dispatch:[objective('子任务目标','每轮都是新子 agent、独立上下文；可用 {{_item}} / {{iteration}}，每轮替换。'),
  role,
  {k:'context',label:'附加上下文 context（可选）',kind:'textarea',rows:3},
  {k:'title',label:'任务标题 title（可选）',kind:'text'},
  timeout('')],
}
function COND_OPS(){return [['contains','contains 包含文本'],['not_contains','not_contains 不包含'],
 ['equals','equals 全文等于'],['gt','gt 数字大于'],['lt','lt 数字小于'],
 ['gte','gte 数字大于等于'],['lte','lte 数字小于等于'],['status_ok','status_ok 上游状态 ok']]}

export const DEFAULT_PRESET={llm:'accurate',tool:'file_list',skill:'',mcp:'',search:'web_search',
 fetch:'fetch_url',browser:'open_page',approval:'approve',memory:'memory_read',file:'file_list',
 timer:'delay',schedule:'cron',prompt:'prompt',loop:'count',condition_loop:'until',
 knowledge:'search',condition:'if_else',classifier:'classify',code:'python',template:'render',
 aggregator:'aggregate',assigner:'assign',extractor:'extract',doc_extract:'extract',
 http:'request',start:'start',end:'end',dispatch:'dispatch'}
const DEFAULT_CONFIG={
 llm:{role:'researcher'},tool:{path:'.'},skill:{role:'operator'},mcp:{tool:'',args:{}},
 search:{query:'',language:'',time_range:'',categories:''},fetch:{url:'',urls:[]},
 browser:{url:'',action:'navigate',args:{}},approval:{title:'',detail:'',scope:'',files:[],commands:[]},
 memory:{query:'',path:'',key:'',content:''},
 file:{path:'',content:'',from:'',to:'',overwrite:false},
 timer:{delay_seconds:60},schedule:{cron:'0 9 * * *',at:'09:00'},prompt:{prompt:''},
 loop:{count:3,items:[],extensions:[],batch_size:1,subgraph:{nodes:[
   {id:'inner1',type:'llm',name:'子图 LLM',x:80,y:140,status:'queued',
    objective:'处理第 {{_iteration}} 轮',preset:'accurate',config:{role:'researcher'},
    exposed:true,meta:''}],edges:[]}},
 condition_loop:{op:'contains',arg:'完成',condition:'contains:完成',max_iterations:10,
  subgraph:{nodes:[{id:'inner1',type:'llm',name:'子图 LLM',x:80,y:140,status:'queued',
   objective:'推进任务，完成时输出「完成」',preset:'accurate',config:{role:'researcher'},
   exposed:true,meta:''}],edges:[]}},
 knowledge:{query:'',top_k:5,id:'',title:'',content:'',category:'',tags:[]},
 condition:{op:'contains',arg:'完成',expression:'contains:完成',text:''},
 classifier:{categories:['咨询','投诉','其他'],rules:{},use_model:false,text:''},
 code:{code:'',timeout_ms:10000},template:{template:'{{input}}',variables:{}},
 aggregator:{mode:''},assigner:{assignments:{}},
 extractor:{fields:[],patterns:{},use_model:false,text:''},
 doc_extract:{path:''},http:{url:'',method:'GET',headers:{},body:'',timeout_ms:0,allow_private:false},
 start:{variables:{}},end:{output_keys:[]},
 dispatch:{objective:'处理 {{_item}}（第 {{iteration}} 轮）',role:'researcher',context:'',title:'',timeout_ms:0}}
const DEFAULT_OBJECTIVE={llm:'',skill:'',dispatch:'处理 {{_item}}（第 {{iteration}} 轮）'}

export function defaultNode(type){
 const n={type,preset:DEFAULT_PRESET[type]||'',objective:DEFAULT_OBJECTIVE[type]||'',
  config:JSON.parse(JSON.stringify(DEFAULT_CONFIG[type]||{})),exposed:true}
 return normalizeNodeParams(n)
}

const splitList=v=>Array.isArray(v)?v.map(x=>String(x).trim()).filter(Boolean)
 :String(v||'').split(/[,;，、\n]/).map(x=>x.trim()).filter(Boolean)
export function parseKV(text,{colon=false,jsonValues=false,listValues=false}={}){
 const out={}
 for(const line of String(text||'').split('\n')){
  const s=line.trim();if(!s)continue
  const i=colon?s.indexOf(':'):s.search(/=|:/);if(i<=0)continue
  const k=s.slice(0,i).trim();let v=s.slice(i+1).trim()
  if(listValues)v=splitList(v)
  else if(jsonValues&&v){try{v=JSON.parse(v)}catch(_){}}
  if(k)out[k]=v}
 return out}
export function formatKV(map,{colon=false,listValues=false}={}){
 if(!map||typeof map!=='object')return typeof map==='string'?map:''
 return Object.entries(map).map(([k,v])=>k+(colon?': ':' = ')
  +(listValues?splitList(v).join(','):typeof v==='string'?v:JSON.stringify(v))).join('\n')}

function parseExpression(expr){
 const s=String(expr||'').trim()
 if(s==='status_ok')return{op:'status_ok',arg:''}
 const i=s.indexOf(':')
 if(i>0){const op=s.slice(0,i).trim().toLowerCase()
  if(COND_OPS().some(([v])=>v===op))return{op,arg:s.slice(i+1)}}
 return{op:'contains',arg:s}}
export const composeExpression=(op,arg)=>op==='status_ok'?'status_ok':`${op||'contains'}:${arg??''}`

/* Idempotent migration of legacy canvas nodes (objective-as-param,
   role-as-preset, string maps, doc_extract.source, code shell, ...)
   into the schema shape, then defaults + derived objective. */
export function normalizeNodeParams(n){
 if(!n)return n
 /* Form exposure defaults ON for every node (new / template /
    imported): only an explicit false (user switched it off, or a
    saved recipe recorded false) stays off. */
 if(n.exposed===undefined)n.exposed=true
 if(!NODE_TYPES[n.type])return n
 n.config=n.config||{};const c=n.config,obj=String(n.objective||'')
 if(ROLES.includes(n.preset)&&!['skill','mcp','custom'].includes(n.type)){
  if(!c.role)c.role=n.preset;n.preset=''}
 switch(n.type){
  case 'prompt':if(!c.prompt&&obj)c.prompt=obj;break
  case 'timer':if(c.delay_seconds===undefined&&obj&&!isNaN(parseFloat(obj)))
    c.delay_seconds=parseFloat(obj);break
  case 'schedule':if(!c.cron&&!c.at&&obj){
    if(obj.trim().split(/\s+/).length===5){c.cron=obj;n.preset='cron'}
    else{c.at=obj;n.preset='at_time'}}break
  case 'loop':if(n.preset!=='each'&&c.count===undefined&&obj&&!isNaN(parseInt(obj)))
    c.count=parseInt(obj)
   if(typeof c.items==='string')c.items=c.items.split('\n').map(x=>x.trim()).filter(Boolean)
   c.extensions=splitList(c.extensions);break
  case 'condition_loop':{const e=parseExpression(c.condition||obj)
   if(c.op===undefined){c.op=e.op;c.arg=e.arg}break}
  case 'condition':{const e=parseExpression(c.expression||c.condition||obj)
   if(c.op===undefined){c.op=e.op;c.arg=e.arg}
   delete c.condition;delete c.branch;delete c.branches;break}
  case 'classifier':c.categories=splitList(c.categories)
   if(typeof c.rules==='string')c.rules=parseKV(c.rules,{listValues:true})
   delete c.instruction;delete c.branch;delete c.branches;break
  case 'code':if(c.language&&!n.preset)n.preset=c.language
   if(n.preset==='shell')c._unsupported_language='shell';delete c.language
   if(!c.code&&obj)c.code=obj;break
  case 'template':if(!c.template&&obj)c.template=obj
   if(typeof c.variables==='string')c.variables=parseKV(c.variables,{jsonValues:true});break
  case 'aggregator':delete c.variables;break
  case 'assigner':if(typeof c.assignments==='string')
    c.assignments=parseKV(c.assignments,{jsonValues:true});break
  case 'extractor':c.fields=splitList(c.fields)
   if(typeof c.patterns==='string')c.patterns=parseKV(c.patterns);break
  case 'doc_extract':if(!c.path)c.path=c.source||obj||''
   delete c.source;delete c.format;break
  case 'http':if(!c.url&&obj)c.url=obj
   if(typeof c.headers==='string')c.headers=parseKV(c.headers,{colon:true})
   c.method=String(c.method||'GET').toUpperCase();break
  case 'knowledge':if(!c.query&&obj)c.query=obj;c.tags=splitList(c.tags);break
  case 'search':if(!c.query&&obj&&!/^https?:\/\//.test(obj))c.query=obj;break
  case 'fetch':case 'browser':if(!c.url&&/^https?:\/\//.test(obj))c.url=obj;break
  case 'file':case 'tool':if(!c.path&&obj&&!obj.includes(' '))c.path=obj;break
  case 'approval':if(!c.title&&obj)c.title=obj;break
  case 'memory':if(n.preset==='memory_propose'){if(!c.content&&obj)c.content=obj}
   else if(!c.query&&obj)c.query=obj;break
  case 'start':if(typeof c.variables==='string')
    c.variables=parseKV(c.variables,{jsonValues:true});break
  case 'end':c.output_keys=splitList(c.output_keys);break
  case 'dispatch':if(!c.objective&&obj)c.objective=obj;break
 }
 const def=DEFAULT_CONFIG[n.type]||{}
 for(const[k,v]of Object.entries(def))
  if(c[k]===undefined)c[k]=JSON.parse(JSON.stringify(v))
 const fields=NODE_FIELDS[n.type]||[]
 const presetField=fields.find(f=>f.store==='preset'&&f.kind==='select')
 if(presetField&&!presetField.options.some(([v])=>v===n.preset)
   &&!c._unsupported_language)
  n.preset=DEFAULT_PRESET[n.type]||presetField.options[0][0]
 if(!presetField&&!n.preset)n.preset=DEFAULT_PRESET[n.type]||''
 if(n.type==='condition')c.expression=composeExpression(c.op,c.arg)
 if(n.type==='condition_loop')c.condition=composeExpression(c.op,c.arg)
 if(n.type==='dispatch'){if(obj&&obj!==c.objective&&!c._objSynced)c.objective=obj
  n.objective=c.objective||''}
 else if(!['llm','skill','custom'].includes(n.type))n.objective=''
 return n}

/* Ports: condition true/false and one handle per classifier category
   are real branch ports (edge.branch gates the downstream node);
   start has no input, end no output; aggregator/end accept many
   inputs on one handle. Everything else is one typed in / one out. */
export function portsFor(n){
 const t=NODE_TYPES[n?.type]||NODE_TYPES.llm
 const spec=NODE_PORTS[n?.type]||{inn:[t.inn],out:[t.out]}
 const mk=(kind)=>({id:kind,label:PORT_LABEL[kind]||kind,kind})
 let inn=spec.inn.map(mk),out
 if(n?.type==='condition')
  out=[{id:'true',label:'真',kind:'envelope'},{id:'false',label:'假',kind:'envelope'}]
 else if(n?.type==='classifier'){
  const cats=splitList(n.config?.categories)
  out=(cats.length?cats:['分类']).map(cat=>({id:cat,label:cat,kind:'text'}))}
 else if(n?.type==='custom'){
  const def=n.config?.custom_definition
  const kindOf=f=>PORT_LABEL[f?.kind]?f.kind:(PORT_LABEL[f?.type]?f.type:'text')
  if(def?.inputs?.length)inn=def.inputs.map(f=>({id:f.name||f,
   label:f.label||f.name||f,kind:kindOf(f)}))
  const outs=(def?.outputs||[]).map(o=>typeof o==='string'?{name:o}:o)
  out=outs.length?outs.map(o=>({id:o.name,label:o.label||o.name,kind:kindOf(o)}))
   :spec.out.map(mk)}
 else out=spec.out.map(mk)
 return{inputs:inn,outputs:out}}
export const isBranchSource=n=>['condition','classifier'].includes(n?.type)
export function edgeBranch(sourceNode,sourceHandle){
 return isBranchSource(sourceNode)&&sourceHandle&&sourceHandle!=='out'?sourceHandle:''}
/* Keep downstream config.branch(es) in sync with branch edges so the
   gate is visible in the form and old backends still route; the Go
   convert layer re-derives it from edge.branch authoritatively. */
export function syncBranchGates(nodes,edges){
 for(const n of nodes){n.config=n.config||{}
  const branches=[...new Set(edges.filter(e=>e.to===n.id&&e.branch).map(e=>e.branch))]
  if(branches.length){n.config._branch_gate=true
   if(branches.length===1){n.config.branch=branches[0];delete n.config.branches}
   else{n.config.branches=branches;delete n.config.branch}}
  else if(n.config._branch_gate){delete n.config.branch;delete n.config.branches
   delete n.config._branch_gate}}
 return nodes}

export function visibleFields(n){
 if(n?.type==='custom'){
  /* Declared inputs of the pinned definition snapshot become the
     parameter form; values live in config.inputs.<name>. */
  const def=n.config?.custom_definition
  if(!def)return[{k:'custom_node_id',label:t('自定义节点定义 id'),kind:'text',mono:1,req:1,
   help:t('该节点没有定义快照，按 id 从节点库加载；或从节点库「自定义」分类重新拖入。')}]
  const kindLabel=t({prompt:'Prompt 模型',agent:'子 Agent 任务',template:'纯提示词模板',code:'脚本命令（需审批）',http:'HTTP 请求（需审批）',subgraph:'Package 子图（双击进入）'}[def.execution?.kind]||def.execution?.kind||'')
  const fields=[{k:'_custom_kind',label:t('执行方式'),kind:'text',
   help:t('「{0}」· {1} · 输出端口：{2}。定义在节点库「自定义」分类里编辑；已拖入画布的节点用快照，改定义不影响它。',def.name,kindLabel,(def.outputs||[]).map(o=>o.name||o).join(' / '))}]
  for(const f of def.inputs||[]){
   const name=f.name||f
   fields.push({k:'inputs.'+name,label:(f.label||name)+' '+name,req:f.required?1:0,
    kind:f.type==='number'?'number':f.type==='boolean'?'switch':f.type==='json'?'textarea':'text',
    mono:f.type==='json'?1:0,rows:3,help:f.description||undefined})}
  /* Declared parameter table: auto-generated form, values in
     config.params.<name>; select renders a dropdown. */
  for(const f of def.params||[]){
   fields.push({k:'params.'+f.name,label:t('参数 · {0}',f.label||f.name),req:f.required?1:0,
    kind:f.type==='select'?'select':f.type==='number'?'number':f.type==='boolean'?'switch':'text',
    options:(f.options||[]).map(o=>[o,o]),help:f.description||undefined})}
  return fields}
 return(NODE_FIELDS[n?.type]||[]).filter(f=>!f.when||f.when(n))}
export function getFieldValue(n,f){
 if(f.k==='_custom_kind'){const d=n.config?.custom_definition
  return d?d.name+' · '+(d.execution?.kind||t('定义不完整')):''}
 if(f.store==='preset')return n.preset
 if(f.store==='objective')return n.objective
 return f.k.split('.').reduce((o,k)=>o?.[k],n.config)}
export function setFieldValue(n,f,v){
 if(f.store==='preset')n.preset=v
 else if(f.store==='objective'){n.objective=v
  if(n.type==='dispatch'){n.config.objective=v;n.config._objSynced=true}}
 else{const parts=f.k.split('.');let o=n.config
  for(const k of parts.slice(0,-1))o=o[k]=o[k]&&typeof o[k]==='object'?o[k]:{}
  o[parts.at(-1)]=v}
 if(n.type==='condition')n.config.expression=composeExpression(n.config.op,n.config.arg)
 if(n.type==='condition_loop')n.config.condition=composeExpression(n.config.op,n.config.arg)
 return n}

/* Path fields filled with a sentence ("帮我把桌面那个文件…") used
   to pass the canvas and only fail at execution. Conservative
   heuristic: bindings/placeholders and real paths (separator,
   drive letter, extension) never flag; sentence punctuation or
   instruction phrasing without any path shape does. Existence is
   checked server-side in canvas problems (bad_path). */
export function looksLikeNaturalLanguagePath(v){
 const t=v.trim()
 if(!t||t.includes('{{')||t.includes('${'))return false
 if(/[\n\r]/.test(t))return true
 const pathLike=/[\\/]/.test(t)||/^[a-zA-Z]:/.test(t)||
  /\.[a-zA-Z0-9]{1,8}$/.test(t)||t.startsWith('~')||t.startsWith('.')
 if(pathLike&&!/[。？！；]/.test(t))return false
 return /[。？！；]/.test(t)||
  /(请|帮我|麻烦|把.+?(移动|删除|复制|整理|打开)|这个文件|那个文件|桌面上|文件夹里)/.test(t)}
export function validateNodeParams(n){
 const errs=[]
 for(const f of visibleFields(n)){
  const v=getFieldValue(n,f)
  const empty=v===undefined||v===null||(typeof v==='string'&&!v.trim())
   ||(Array.isArray(v)&&!v.length)||(v&&typeof v==='object'&&!Object.keys(v).length)
  if(f.req&&empty)errs.push(t('「{0}」未填',t(f.label)))
  if(f.kind==='url'&&v&&!/^https?:\/\/\S+$/.test(String(v).trim()))
   errs.push(t('「{0}」不是 http(s) URL',t(f.label)))
  if(f.kind==='path'&&v&&looksLikeNaturalLanguagePath(String(v)))
   errs.push(t('「{0}」看起来是自然语言，不是路径（填具体文件/目录路径）',t(f.label)))
  if(f.kind==='number'&&v!==undefined&&v!==null&&v!==''&&isNaN(Number(v)))
   errs.push(t('「{0}」须是数字',t(f.label)))
  if(f.kind==='number'&&v!==undefined&&v!==null&&v!==''&&!isNaN(Number(v))){
   if(f.min!==undefined&&Number(v)<f.min)errs.push(t('「{0}」不能小于 {1}',t(f.label),f.min))
   if(f.max!==undefined&&Number(v)>f.max)errs.push(t('「{0}」不能大于 {1}',t(f.label),f.max))}}
 const c=n.config||{}
 if(c._unsupported_language)
  errs.push(t('code 节点语言「{0}」不支持（仅 python/javascript），请改语言或改用 tool shell 节点',c._unsupported_language))
 const{custom_definition:_snap,...cNoSnap}=c
 const phText=JSON.stringify([n.name,n.objective,cNoSnap,n.inputs||{}])
 for(const m of phText.matchAll(/\{\{param\.([\w-]+)\}\}/g))
  errs.push(t('参数 {{param.{0}}} 未填',m[1]))
 if(n.type==='schedule'&&n.preset==='cron'&&c.cron&&c.cron.trim().split(/\s+/).length!==5)
  errs.push(t('cron 须为 5 段表达式'))
 if(n.type==='classifier'&&splitList(c.categories).length===1)
  errs.push(t('分类只有一类，分支没有意义'))
 if((n.type==='condition'||n.type==='condition_loop')
   &&['gt','lt','gte','lte'].includes(c.op)&&isNaN(parseFloat(c.arg)))
  errs.push(t('数值条件的参数须是数字'))
 return errs}

/* One-line card summary from the node's real parameters (objective
   is empty for non-prompt nodes by design). */
export function summaryFor(n){
 const c=n?.config||{},s=v=>String(v??'').trim()
 const byType={
  llm:()=>s(n.objective),dispatch:()=>s(c.objective||n.objective),skill:()=>s(n.objective),
  prompt:()=>s(c.prompt),tool:()=>s(c.program||c.script||c.path),
  mcp:()=>s(c.tool?`${n.preset}.${c.tool}`:n.preset),search:()=>s(c.query),
  fetch:()=>s(c.url),browser:()=>s(c.url||c.action),approval:()=>s(c.title),
  memory:()=>s(c.query||c.path||c.content),file:()=>s(c.path||(c.from&&`${c.from} → ${c.to}`)),
  timer:()=>c.delay_seconds!==undefined?t('延时 {0} 秒',c.delay_seconds):'',
  schedule:()=>s(n.preset==='cron'?c.cron:c.at),
  loop:()=>n.preset==='each'?t('遍历 {0} 项',splitList(c.items).length):t('循环 {0} 次',c.count??''),
  condition_loop:()=>s(c.condition),knowledge:()=>s(c.query||c.id||c.title),
  condition:()=>s(c.expression),classifier:()=>splitList(c.categories).join(' / '),
  code:()=>s(c.code),template:()=>s(c.template),
  aggregator:()=>t(c.mode==='concat_items'?'拼接条目数组':'合并全部上游'),
  assigner:()=>Object.keys(c.assignments||{}).join(', '),
  extractor:()=>splitList(c.fields).join(', '),doc_extract:()=>s(c.path),
  http:()=>s(`${c.method||'GET'} ${c.url||''}`.trim()),
  start:()=>Object.keys(c.variables||{}).join(', '),
  end:()=>splitList(c.output_keys).join(', ')||t('收集全部上游'),
  custom:()=>s(c.custom_definition?.description||c.custom_definition?.execution?.prompt||
   c.custom_definition?.execution?.url||n?.objective)}
 return(byType[n?.type]?.()||s(n?.objective)).slice(0,160)}
