export const NODE_TYPES={
 llm:{label:"LLM 推理",color:"#7b4fd0",out:"envelope",inn:"text"},
 tool:{label:"工具直调",color:"#1f9d63",out:"tool",inn:"text"},
 skill:{label:"Skill",color:"#0e9594",out:"envelope",inn:"text"},
 mcp:{label:"MCP 工具",color:"#5b5bd6",out:"tool",inn:"text"},
 search:{label:"联网搜索",color:"#2f6fd0",out:"text",inn:"text"},
 fetch:{label:"网页抓取",color:"#3a86c8",out:"text",inn:"text"},
 browser:{label:"极简浏览器",color:"#b0529e",out:"text",inn:"text"},
 approval:{label:"人工审批",color:"#c9a100",out:"approval",inn:"envelope"},
 memory:{label:"记忆读写",color:"#8a6d3b",out:"text",inn:"envelope"},
 file:{label:"文件产物",color:"#d97a1f",out:"file",inn:"envelope"},
 timer:{label:"定时器",color:"#0e7c86",out:"envelope",inn:"envelope"},
 schedule:{label:"定时任务",color:"#5b5bd6",out:"envelope",inn:"envelope"},
 prompt:{label:"Prompt",color:"#c2185b",out:"text",inn:"text"},
 loop:{label:"循环容器",color:"#00838f",out:"envelope",inn:"envelope"},
 condition_loop:{label:"条件循环",color:"#6a1b9a",out:"envelope",inn:"envelope"},
 knowledge:{label:"知识检索",color:"#2e7d5b",out:"text",inn:"text"},
 condition:{label:"条件分支",color:"#ad6800",out:"envelope",inn:"envelope"},
 classifier:{label:"问题分类器",color:"#7b1fa2",out:"text",inn:"text"},
 code:{label:"代码执行",color:"#37474f",out:"text",inn:"text"},
 template:{label:"模板转换",color:"#00897b",out:"text",inn:"text"},
 aggregator:{label:"变量聚合",color:"#5d4037",out:"text",inn:"text"},
 assigner:{label:"变量赋值",color:"#6d4c41",out:"envelope",inn:"envelope"},
 extractor:{label:"参数提取器",color:"#8e24aa",out:"text",inn:"text"},
 doc_extract:{label:"文档提取器",color:"#ef6c00",out:"text",inn:"file"},
 http:{label:"HTTP 请求",color:"#1565c0",out:"text",inn:"text"},
 start:{label:"开始",color:"#2e7d32",out:"envelope",inn:"envelope"},
 end:{label:"结束",color:"#c62828",out:"envelope",inn:"envelope"},
 dispatch:{label:"派发子 Agent",color:"#4527a0",out:"envelope",inn:"text"}};
export const NODE_CATEGORIES=[
 {id:"trigger",label:"触发",types:["start","schedule","timer"]},
 {id:"reasoning",label:"推理",types:["llm","dispatch","classifier","extractor","prompt"]},
 {id:"control",label:"控制流",types:["condition","loop","condition_loop","approval","end"]},
 {id:"data",label:"数据处理",types:["template","aggregator","assigner","doc_extract"]},
 {id:"execution",label:"执行",types:["tool","code","http","browser","skill","mcp","search","fetch"]},
 {id:"storage",label:"存储",types:["knowledge","memory","file"]}];
export const PORT_COLOR={envelope:"#7b4fd0",text:"#2f6fd0",file:"#d97a1f",approval:"#c9a100",tool:"#1f9d63"};
export const PORT_LABEL={envelope:"信封",text:"文本",file:"文件",approval:"审批",tool:"工具结果"};
// Status labels for every backend enum that can reach the canvas or
// task list: node states (internal/state NodeStatus: pending, ready,
// running, awaiting_approval, succeeded, failed, skipped, cancelled,
// unknown), workflow states (draft, paused, completed, ...), task
// states (queued, planning, waiting_approval, ...) and envelope
// states (ok, needs_approval). unknown means the outcome needs a
// human check, so it reads 待确认, not 状态未知.
export const TASK_ST={queued:["排队中","info"],pending:["待运行","info"],ready:["就绪","info"],
 planning:["规划中","info"],running:["运行中","warn"],draft:["草稿",""],paused:["已暂停","warn"],
 waiting_approval:["等审批","warn"],awaiting_approval:["等审批","warn"],needs_approval:["等审批","warn"],
 completed:["已完成","ok"],succeeded:["已完成","ok"],ok:["已完成","ok"],
 failed:["失败","err"],skipped:["已跳过",""],cancelled:["已取消",""],unknown:["待确认","err"]};
export async function api(path,opts={}){
 const r=await fetch(path,{headers:{"Content-Type":"application/json"},...opts});
 let data=null;try{data=await r.json()}catch(e){}
 return{ok:r.ok,status:r.status,data};}
export const asList=(d,k)=>Array.isArray(d)?d:(d&&Array.isArray(d[k])?d[k]:(d&&Array.isArray(d.items)?d.items:null));
export const DEMO={
 workflowName:"探索→改码→验证.json",
 nodes:[
  {id:"n1",type:"llm",name:"规划拆解",x:30,y:190,status:"completed",objective:"把一句话目标拆成可派发的子任务清单",preset:"planner",exposed:true,meta:"步数 3/8 · 12s"},
  {id:"n2",type:"search",name:"联网查资料",x:330,y:40,status:"completed",objective:"搜索 refreshToken 轮换的官方说明",preset:"researcher",exposed:false,meta:"步数 5/10 · 41s"},
  {id:"n3",type:"browser",name:"浏览器核实",x:330,y:360,status:"running",objective:"打开文档页核对参数名（编号元素点击）",preset:"researcher",exposed:false,meta:"步数 4/12 · 正在点击 [7]"},
  {id:"n4",type:"skill",name:"代码探索 Skill",x:630,y:200,status:"queued",objective:"定位 refreshToken 的全部调用点",preset:"researcher",exposed:true,meta:"排位 1"},
  {id:"n5",type:"approval",name:"改码前审批",x:930,y:200,status:"waiting_approval",objective:"批准后才允许写入 internal/auth/",preset:"operator",exposed:true,meta:"不占模型租约"},
  {id:"n6",type:"mcp",name:"collab.dispatch 改码",x:1230,y:60,status:"queued",objective:"子 agent 串行改码，主 agent 休眠等待信封",preset:"coder",exposed:false,meta:"排位 2"},
  {id:"n7",type:"tool",name:"跑测试 go test",x:1230,y:350,status:"queued",objective:"确定性工具直调，不经模型",preset:"operator",exposed:false,meta:"排位 3"},
  {id:"n8",type:"file",name:"产出报告",x:1530,y:205,status:"queued",objective:"汇总信封写成 Markdown 报告",preset:"writer",exposed:true,meta:"排位 4"}],
 edges:[{from:"n1",to:"n2",kind:"envelope"},{from:"n1",to:"n3",kind:"envelope"},
  {from:"n2",to:"n4",kind:"text"},{from:"n3",to:"n4",kind:"text"},
  {from:"n4",to:"n5",kind:"envelope"},{from:"n5",to:"n6",kind:"approval"},
  {from:"n6",to:"n7",kind:"tool"},{from:"n7",to:"n8",kind:"tool"},{from:"n6",to:"n8",kind:"envelope"}],
 missing:[{name:"browser preset（极简浏览器执行体）",kind:"preset",refs:1,source:"github.com/example/browser-preset",version:"v0.3.1"},
  {name:"skill: code-explore",kind:"skill",refs:2,source:"",version:""}],
 models:[{name:"qwen4-35B-A3B-Uncensored",where:"本机 Strata",available:true,refs:3},
  {name:"qwen3-embedding-0.6B",where:"未安装（记忆向量检索用）",available:false,refs:1}],
 tasks:[
  {id:"sub_8f31",title:"定位 refreshToken 调用点",role:"researcher",status:"running",queue:0,elapsed:"1m 12s",tokens:"8.2k",action:"正在搜索 refreshToken"},
  {id:"sub_8f32",title:"改码：令牌轮换",role:"coder",status:"waiting_approval",queue:1,elapsed:"—",tokens:"0",action:"等你批准写入 internal/auth/"},
  {id:"sub_8f33",title:"跑全量测试并汇总",role:"reviewer",status:"queued",queue:2,elapsed:"—",tokens:"0",action:"排队中（串行，一次只跑一个）"},
  {id:"sub_8f20",title:"调研 SearXNG 本地部署",role:"researcher",status:"completed",queue:0,elapsed:"3m 40s",tokens:"21k",action:"结论：本地单容器即可，见报告"},
  {id:"sub_8f18",title:"抓取价格页",role:"operator",status:"failed",queue:0,elapsed:"48s",tokens:"3.1k",action:"失败信封：目标站返回验证码，已停手"}],
 approvals:[
  {id:"ap_1",title:"允许写入 internal/auth/ 并运行 go test",task:"sub_8f32",role:"coder",
   scope:"写：internal/auth/*.go（3 个文件）· 读：全仓库 · 网络：无",budget:"最多 25 步 / 10 分钟",
   detail:"批准后子 agent 将修改令牌轮换逻辑并跑测试；不会提交 git，不会联网。"},
  {id:"ap_2",title:"装入模型现做的节点 skill: code-explore",task:"sub_8f35",role:"coder",
   scope:"读：工作目录 · 写：extensions/code-explore/ · 网络：无",budget:"哈希锁定 sha256:9be2…c41a",
   detail:"沙箱自测 6/6 通过。批准的是这份哈希锁定的代码，改一字需重新审批。"}],
 memory:[
  {id:"m1",key:"模型端点",value:"Strata 本机，一次只服务一个上下文",updated:"今天 03:12",source:"设置"},
  {id:"m2",key:"串行原则",value:"主 agent 派单后休眠，子 agent 串行跑、独立上下文、结构化回收",updated:"昨天 22:40",source:"对话"},
  {id:"m3",key:"审批偏好",value:"写文件/联网必须先审批；只读探索可直接跑",updated:"昨天 21:05",source:"审批中心"}],
 skills:[
  {id:"sk1",name:"video-understanding",kind:"Skill",source:"github.com/TheSleepyBed/skill-video-understanding",version:"v2.0",hash:"sha256:71aa…09f3",enabled:true,approval:"已批准",perm:"读文件 · 跑 ffmpeg"},
  {id:"sk2",name:"collab（协作 MCP）",kind:"MCP",source:"本机内置",version:"v0.1.0",hash:"sha256:3c9d…b812",enabled:true,approval:"已批准",perm:"派发子任务 · 队列"},
  {id:"sk3",name:"code-explore",kind:"Skill",source:"模型现做 · 任务 sub_8f35",version:"—",hash:"sha256:9be2…c41a",enabled:false,approval:"待审批",perm:"只读工作目录",generated:true},
  {id:"sk4",name:"searxng-search",kind:"MCP",source:"github.com/searxng/searxng",version:"2026.12.1",hash:"sha256:e540…77d0",enabled:false,approval:"已批准",perm:"联网搜索（本机实例）"}],
 knowledge:{
  docs:[{id:"kb1",title:"产品使用手册（演示）",source:"manual.md",category:"产品",tags:["手册","入门"],chunks:12,
    content:"本地模型一次只服务一个上下文，子 agent 串行执行；写文件与联网必须先审批。"},
   {id:"kb2",title:"运维笔记（演示）",source:"ops.txt",category:"运维",tags:["备份"],chunks:5,
    content:"每日快照与修改前快照自动保留，恢复前会先快照当前状态。"}],
  wiki:[{id:"w1",title:"串行执行原则",category:"架构",tags:["租约","队列"],
    content:"主 agent 派单后休眠，子 agent 串行跑、独立上下文、结构化信封回收；审批挂起不占模型租约。"},
   {id:"w2",title:"审批偏好",category:"偏好",tags:["安全"],
    content:"写文件、联网、装入新能力必须先审批；只读探索可直接跑。"}],
  candidates:[{id:"kc1",title:"模型端点说明（候选）",category:"架构",tags:["模型"],source:"对话沉淀",
    content:"模型 API 在设置侧栏填写，保存后立即生效，不用重启。"}]},
 browserEls:[{n:1,role:"链接",text:"文档首页"},{n:2,role:"搜索框",text:"搜索参数…"},{n:3,role:"按钮",text:"登录"},
  {n:4,role:"链接",text:"refresh_token 轮换"},{n:5,role:"链接",text:"过期与撤销"},{n:6,role:"按钮",text:"复制代码"},
  {n:7,role:"链接",text:"安全最佳实践"},{n:8,role:"输入框",text:"client_id"}],
 logs:["04:12:03 任务 sub_8f31 开始（租约 → sub_8f31）","04:12:41 搜索 refreshToken，命中 14 处",
  "04:13:02 审批 ap_1 已挂起，释放租约，队列继续","04:13:15 浏览器节点点击元素 [7]",
  "04:13:40 模型网关：并发请求恒为 1，无拒绝"],
 metrics:{rss_mb:29.6,queue_depth:2,pending_approvals:2,uptime:"3h 12m",tokens_today:"182k",avg_latency:"1.9s/步"},
 system:{version:"2.0 Vue",os:"Windows / Linux 同一份代码",lease:"sub_8f31（浏览器核实）",model:"qwen4-35B-A3B-Uncensored",busy:true},
 settings:{base_url:"http://127.0.0.1:18200/v1",model_name:"qwen4-35B-A3B-Uncensored",api_key_set:false,
  temperature:0.4,max_input_tokens:32768,max_output_tokens:0,request_timeout_ms:0}};

/* Recipe import local validation (demo/offline fallback; the
   backend POST /api/workflows/import-recipe is authoritative).
   Mirrors its contract: version, node types, edges, secret and
   reserved-field (approved etc.) stripping, preview only. */
export function parseRecipeLocal(text){
 let root;try{root=JSON.parse(text)}catch(e){return{err:'不是合法的配方 JSON：'+e.message}}
 if(root&&!Array.isArray(root.nodes)){const inner=root.recipe||root.workflow;if(inner)root=inner}
 if(!root||!Array.isArray(root.nodes)||!root.nodes.length)
  return{err:'配方没有 nodes：请确认这是「导出配方」生成的 JSON（需含 nodes 数组）'}
 const warnings=[],stripped=[]
 if(root.version===undefined)warnings.push('配方未标注 version，按 v1 导入')
 else if(+root.version!==1)return{err:'配方 version='+root.version+' 不受支持（本机支持 v1）'}
 const secret=/api[_-]?key|password|passwd|secret|token|authorization|cookie|private[_-]?key|access[_-]?key|credential/i
 const reserved=new Set(['approved','_approved','_loop_depth','_prompt_stack','_workflow_id','permissions','side_effect','sideeffect','status'])
 const strip=(v,path)=>{if(Array.isArray(v))return v.map((x,i)=>strip(x,path+'['+i+']'))
  if(v&&typeof v==='object'){const o={};for(const[k,val]of Object.entries(v)){
   if(reserved.has(k.toLowerCase())||secret.test(k)){stripped.push(path+'.'+k);continue}
   if(k.toLowerCase()==='headers'&&typeof val==='string'){
    o[k]=val.split('\n').filter(l=>{if(secret.test(l)){stripped.push(path+'.'+k+' (secret header line)');return false}return true}).join('\n');continue}
   o[k]=strip(val,path+'.'+k)}return o}return v}
 const ids=new Set(),nodes=[]
 for(let i=0;i<root.nodes.length;i++){const n=strip(root.nodes[i],'nodes['+i+']')
  if(!NODE_TYPES[n.type])return{err:'第 '+(i+1)+' 个节点 type='+JSON.stringify(n.type)+' 不是已知节点类型，已拒绝导入'}
  const id=n.id||('n'+(i+1));if(!n.id)warnings.push('第 '+(i+1)+' 个节点缺 id，已自动编号 '+id)
  if(ids.has(id))return{err:'节点 id '+JSON.stringify(id)+' 重复，已拒绝导入'};ids.add(id)
  nodes.push({id,type:n.type,name:n.name||n.title||n.type,x:n.x??40+i*300,y:n.y??160,
   status:'queued',objective:n.objective||n.goal||n.config?.prompt||'',preset:n.preset||'',
   config:n.config||{},exposed:!!n.exposed,meta:''})}
 const edges=[],seen=new Set()
 for(const e of(root.edges||[])){const from=e.from||e.source,to=e.to||e.target
  if(!ids.has(from)||!ids.has(to))return{err:'连线 '+from+' → '+to+' 指向不存在的节点，已拒绝导入'}
  if(from===to)return{err:'节点 '+from+' 不能连自己'}
  if(seen.has(from+'→'+to)){warnings.push('重复连线 '+from+'→'+to+' 已忽略');continue}
  seen.add(from+'→'+to);edges.push({from,to,kind:e.kind||''})}
 return{preview:{name:root.name||root.title||'导入的配方',version:1,nodes,edges,
  models:(root.models||[]).filter(m=>typeof m==='string'),
  dependencies:root.dependencies||[],warnings,stripped}}}
