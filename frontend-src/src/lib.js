/* Colours are design tokens (src/tokens.css); JS holds var()
   references, applied through style bindings. Exception:
   CUSTOM_NODE_COLOR is persisted in custom-node definitions
   and fed to <input type="color">, so it stays a hex string
   mirroring --cat-custom. */
import {t} from './i18n.js'
export const CUSTOM_NODE_COLOR="#38bdf8";
export const NODE_TYPES={
 llm:{label:"LLM 推理",desc:"调用模型推理/生成文本",color:"var(--node-llm)",out:"envelope",inn:"text"},
 tool:{label:"工具直调",desc:"直接调用一个工具",color:"var(--node-tool)",out:"tool",inn:"text"},
 skill:{label:"Skill",desc:"运行已批准的 Skill",color:"var(--node-skill)",out:"envelope",inn:"text"},
 mcp:{label:"MCP 工具",desc:"调用 MCP 服务器工具",color:"var(--node-mcp)",out:"tool",inn:"text"},
 search:{label:"联网搜索",desc:"联网搜索资料",color:"var(--node-search)",out:"text",inn:"text"},
 fetch:{label:"网页抓取",desc:"抓取网页正文",color:"var(--node-fetch)",out:"text",inn:"text"},
 browser:{label:"极简浏览器",desc:"用极简浏览器打开/操作网页",color:"var(--node-browser)",out:"text",inn:"text"},
 approval:{label:"人工审批",desc:"暂停等人工批准后继续",color:"var(--node-approval)",out:"approval",inn:"envelope"},
 memory:{label:"记忆读写",desc:"读写长期记忆",color:"var(--node-memory)",out:"text",inn:"envelope"},
 file:{label:"文件产物",desc:"生成或整理文件产物",color:"var(--node-file)",out:"file",inn:"envelope"},
 timer:{label:"定时器",desc:"等待一段时间",color:"var(--node-timer)",out:"envelope",inn:"envelope"},
 schedule:{label:"定时任务",desc:"按计划定时触发",color:"var(--node-schedule)",out:"envelope",inn:"envelope"},
 prompt:{label:"Prompt",desc:"固定提示词/文本模板",color:"var(--node-prompt)",out:"text",inn:"text"},
 loop:{label:"循环容器",desc:"循环执行子图",color:"var(--node-loop)",out:"envelope",inn:"envelope"},
 condition_loop:{label:"条件循环",desc:"条件成立时重复子图",color:"var(--node-condition_loop)",out:"envelope",inn:"envelope"},
 knowledge:{label:"知识检索",desc:"检索知识库文档",color:"var(--node-knowledge)",out:"text",inn:"text"},
 condition:{label:"条件分支",desc:"按条件走真/假分支",color:"var(--node-condition)",out:"envelope",inn:"envelope"},
 classifier:{label:"问题分类器",desc:"把输入分类到不同出口",color:"var(--node-classifier)",out:"text",inn:"text"},
 code:{label:"代码执行",desc:"执行一段代码",color:"var(--node-code)",out:"text",inn:"text"},
 template:{label:"模板转换",desc:"模板拼接转换文本",color:"var(--node-template)",out:"text",inn:"text"},
 aggregator:{label:"变量聚合",desc:"聚合多个上游变量",color:"var(--node-aggregator)",out:"text",inn:"text"},
 assigner:{label:"变量赋值",desc:"给变量赋值",color:"var(--node-assigner)",out:"envelope",inn:"envelope"},
 extractor:{label:"参数提取器",desc:"从文本提取结构化参数",color:"var(--node-extractor)",out:"text",inn:"text"},
 doc_extract:{label:"文档提取器",desc:"提取文档文本",color:"var(--node-doc_extract)",out:"text",inn:"file"},
 http:{label:"HTTP 请求",desc:"发送 HTTP 请求",color:"var(--node-http)",out:"text",inn:"text"},
 start:{label:"开始",desc:"工作流入口",color:"var(--node-start)",out:"envelope",inn:"envelope"},
 end:{label:"结束",desc:"工作流出口",color:"var(--node-end)",out:"envelope",inn:"envelope"},
 dispatch:{label:"派发子 Agent",desc:"派发子 Agent 执行任务",color:"var(--node-dispatch)",out:"envelope",inn:"text"},
 custom:{label:"自定义节点",desc:"你定义的自定义节点",color:"var(--node-custom)",out:"envelope",inn:"envelope"}};
export const NODE_CATEGORIES=[
 {id:"trigger",label:"触发",color:"var(--cat-trigger)",types:["start","schedule","timer"]},
 {id:"reasoning",label:"推理",color:"var(--cat-reasoning)",types:["llm","dispatch","classifier","extractor","prompt"]},
 {id:"control",label:"控制流",color:"var(--cat-control)",types:["condition","loop","condition_loop","approval","end"]},
 {id:"data",label:"数据处理",color:"var(--cat-data)",types:["template","aggregator","assigner","doc_extract"]},
 {id:"execution",label:"执行",color:"var(--cat-execution)",types:["tool","code","http","browser","skill","mcp","search","fetch"]},
 {id:"storage",label:"存储",color:"var(--cat-storage)",types:["knowledge","memory","file"]},
 /* custom: types is a placeholder; the picker lists registered
    definitions from GET /api/custom-nodes instead. */
 {id:"custom",label:"自定义",color:"var(--cat-custom)",types:["custom"]}];
export const PORT_COLOR={envelope:"var(--port-envelope)",text:"var(--port-text)",image:"var(--port-image)",file:"var(--port-file)",url:"var(--port-url)",json:"var(--port-json)",code:"var(--port-code)",approval:"var(--port-approval)",tool:"var(--port-tool)"};
export const PORT_LABEL={envelope:"信封",text:"文本",image:"图片",file:"文件",url:"URL",json:"JSON",code:"代码",approval:"审批",tool:"工具结果"};
/* Port caption shown once: typed ports are already named by their
   type (label === PORT_LABEL[kind]), so appending the type again
   rendered 文本·文本 / JSON·JSON. Only distinct labels (branch
   真/假, classifier categories, custom fields) get label·type. */
export function portText(port){
 const type=PORT_LABEL[port?.kind]||port?.kind||''
 const label=String(port?.label||'').trim()
 if(!label||label===type||label===type+'·'+type||label===type+' · '+type)return t(type)||label
 if(label.endsWith('·'+type)||label.endsWith(' · '+type))
  return label.slice(0,label.length-type.length)+t(type)
 return t(label)+'·'+t(type)}
/* Canvas port pill: one character per type keeps rows aligned and
   uncrowded; the full name stays in the title tooltip and in the
   parameter panel (portText). Distinct labels (真/假, categories,
   custom fields) are shown as-is. */
export const PORT_SHORT={envelope:"封",text:"文",image:"图",file:"件",url:"链",json:"J",code:"码",approval:"审",tool:"工"};
export function portShort(port){
 const type=PORT_LABEL[port?.kind]||port?.kind||''
 const label=String(port?.label||'').trim()
 if(!label||label===type||label===type+'·'+type)
  return t(PORT_SHORT[port?.kind]||type)
 return t(label)}
/* Independent typed ports per node type: text / image / file /
   url / json / code are separate handles, never fused into one.
   A line only connects same-kind ports (envelope to envelope). */
export const NODE_PORTS={
 llm:{inn:["text","image","file","json"],out:["text","json","envelope"]},
 dispatch:{inn:["text","file","json","approval"],out:["text","json","envelope"]},
 skill:{inn:["text","file","json"],out:["text","json","envelope"]},
 mcp:{inn:["text","json"],out:["text","json","tool"]},
 tool:{inn:["text","json","code","approval"],out:["text","json","tool"]},
 search:{inn:["text"],out:["text","url","json"]},
 fetch:{inn:["url","text"],out:["text","json"]},
 browser:{inn:["url","text"],out:["text","image","json"]},
 approval:{inn:["envelope","text","file"],out:["approval","envelope"]},
 memory:{inn:["text","json","envelope"],out:["text","json"]},
 file:{inn:["text","file","json","envelope","approval"],out:["file","text"]},
 timer:{inn:["envelope"],out:["envelope"]},
 schedule:{inn:["envelope"],out:["envelope"]},
 prompt:{inn:["text","json"],out:["text"]},
 loop:{inn:["envelope","json","text","file"],out:["envelope","json"]},
 condition_loop:{inn:["envelope","json","text"],out:["envelope","json"]},
 knowledge:{inn:["text","file"],out:["text","json"]},
 condition:{inn:["envelope","json","text"],out:["envelope"]},
 classifier:{inn:["text","json"],out:["text"]},
 code:{inn:["code","text","json","file"],out:["text","json","code"]},
 template:{inn:["text","json"],out:["text","json"]},
 aggregator:{inn:["text","json","file","image","url"],out:["text","json"]},
 assigner:{inn:["json","envelope"],out:["json","envelope"]},
 extractor:{inn:["text","json"],out:["json","text"]},
 doc_extract:{inn:["file"],out:["text","json"]},
 http:{inn:["url","text","json"],out:["text","json"]},
 start:{inn:[],out:["text","file","image","url","json","envelope"]},
 end:{inn:["text","file","image","url","json","envelope"],out:[]},
 custom:{inn:["envelope","text","json"],out:["envelope","text","json"]}};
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
/* Backend requests live in api.js (single client: cookie auth,
   normalised errors, unified timeout). lib.js keeps node/port
   metadata, demo data and recipe parsing only. */
export const asList=(d,k)=>Array.isArray(d)?d:(d&&Array.isArray(d[k])?d[k]:(d&&Array.isArray(d.items)?d.items:null));
export const DEMO={
 workflowName:"探索→改码→验证.json",
 nodes:[
  {id:"n1",type:"llm",name:"规划拆解",x:30,y:190,status:"completed",objective:"把一句话目标拆成可派发的子任务清单",preset:"planner",exposed:true,meta:"步数 3/8",duration_ms:12000},
  {id:"n2",type:"search",name:"联网查资料",x:330,y:40,status:"completed",objective:"搜索 refreshToken 轮换的官方说明",preset:"researcher",exposed:false,meta:"步数 5/10",duration_ms:41000},
  {id:"n3",type:"browser",name:"浏览器核实",x:330,y:360,status:"running",objective:"打开文档页核对参数名（编号元素点击）",preset:"researcher",exposed:false,meta:"步数 4/12 · 正在点击 [7]",started_at:new Date(Date.now()-65000).toISOString()},
  {id:"n4",type:"dispatch",name:"子 agent 代码探索",x:630,y:200,status:"completed",objective:"定位 refreshToken 的全部调用点",preset:"researcher",exposed:true,meta:"命中 14 处",duration_ms:38000},
  {id:"n5",type:"approval",name:"改码前审批",x:930,y:200,status:"waiting_approval",objective:"批准后才允许写入 internal/auth/",preset:"operator",exposed:true,meta:"不占模型租约"},
  {id:"n6",type:"dispatch",name:"子 agent 改码",x:1230,y:60,status:"queued",objective:"子 agent 串行改码，主 agent 休眠等待信封",preset:"dispatch",exposed:false,meta:"排位 2"},
  {id:"n7",type:"tool",name:"跑测试 go test",x:1230,y:350,status:"failed",duration_ms:8300,objective:"确定性工具直调，不经模型",preset:"operator",exposed:false,meta:"排位 3"},
  {id:"n8",type:"file",name:"产出报告",x:1530,y:205,status:"queued",objective:"汇总信封写成 Markdown 报告",preset:"writer",exposed:true,meta:"排位 4"}],
 edges:[{from:"n1",to:"n2",kind:"envelope"},{from:"n1",to:"n3",kind:"envelope"},
  {from:"n2",to:"n4",kind:"text"},{from:"n3",to:"n7",kind:"text"},
  {from:"n4",to:"n5",kind:"envelope"},{from:"n5",to:"n6",kind:"approval"},
  {from:"n6",to:"n7",kind:"tool"},{from:"n7",to:"n8",kind:"tool"},{from:"n6",to:"n8",kind:"envelope"}],
 missing:[],
 models:[{name:"qwen4-35B-A3B-Uncensored",where:"本机 Strata",available:true,refs:1},
  {name:"qwen3-embedding-0.6B",where:"未安装（记忆向量检索用）",available:false,refs:1}],
 tasks:[
  {id:"sub_8f31",title:"定位 refreshToken 调用点",role:"researcher",status:"running",queue:0,elapsed:"1m 12s",tokens:"8.2k",action:"正在搜索 refreshToken"},
  {id:"sub_8f32",title:"改码：令牌轮换",role:"coder",status:"waiting_approval",queue:1,elapsed:"—",tokens:"0",action:"等你批准写入 internal/auth/"},
  {id:"sub_8f33",title:"跑全量测试并汇总",role:"reviewer",status:"queued",queue:2,elapsed:"—",tokens:"0",action:"排队中（串行，一次只跑一个）"},
  {id:"sub_8f35",title:"现做 skill: code-explore",role:"coder",status:"waiting_approval",queue:3,elapsed:"2m 05s",tokens:"9.4k",action:"沙箱自测 6/6 通过，等你批准装入（哈希锁定）"},
  {id:"sub_8f20",title:"调研 SearXNG 本地部署",role:"researcher",status:"completed",queue:0,elapsed:"3m 40s",tokens:"21k",action:"结论：本地单容器即可，见报告"},
  {id:"sub_8f18",title:"抓取价格页",role:"operator",status:"failed",queue:0,elapsed:"48s",tokens:"3.1k",action:"失败信封：目标站返回验证码，已停手"}],
 approvals:[
  {id:"ap_1",title:"允许写入 internal/auth/ 并运行 go test",task:"sub_8f32",task_id:"sub_8f32",role:"coder",
   scope:"写：internal/auth/*.go（3 个文件）· 读：全仓库 · 网络：无",budget:"最多 25 步 / 10 分钟",risk:"L2",reversible:true,
   files:["internal/auth/token.go","internal/auth/refresh.go","internal/auth/refresh_test.go"],
   commands:["go test ./internal/auth/..."],hash:"",
   created_at:new Date(Date.now()-12*60000).toISOString(),
   expires_at:new Date(Date.now()+108*60000).toISOString(),
   detail:"批准后子 agent 将修改令牌轮换逻辑并跑测试；不会提交 git，不会联网。"},
  {id:"ap_2",title:"装入模型现做的节点 skill: code-explore",task:"sub_8f35",task_id:"sub_8f35",role:"coder",
   scope:"读：工作目录 · 写：extensions/code-explore/ · 网络：无",budget:"哈希锁定，改一字需重新审批",risk:"L3",reversible:true,
   files:["extensions/code-explore/SKILL.md"],commands:[],
   hash:"sha256:9be2c41a00000000000000000000000000000000000000000000000000000000",
   created_at:new Date(Date.now()-5*60000).toISOString(),
   expires_at:new Date(Date.now()+115*60000).toISOString(),
   detail:"沙箱自测 6/6 通过。批准的是这份哈希锁定的代码，改一字需重新审批。",diff:"--- /dev/null\n+++ extensions/code-explore/SKILL.md\n+# code-explore\n+定位 refreshToken 调用点，只读不写。"}],
 approvalHistory:[
  {id:"ap_0",title:"允许联网查 refreshToken 轮换官方说明",status:"approved",risk:"L2",
   decided_by:"你",reason:"",decided_at:new Date(Date.now()-55*60000).toISOString(),files:[],commands:[],hash:""},
  {id:"ap_00",title:"删除旧日志目录 logs/2025/",status:"rejected",risk:"L3",
   decided_by:"你",reason:"先归档再删，不要直接删",decided_at:new Date(Date.now()-26*3600000).toISOString(),
   files:["logs/2025/"],commands:["rm -rf logs/2025"],hash:""}],
 memory:[
  {id:"m1",key:"模型端点",value:"Strata 本机，一次只服务一个上下文",updated:"今天 03:12",source:"设置"},
  {id:"m2",key:"串行原则",value:"主 agent 派单后休眠，子 agent 串行跑、独立上下文、结构化回收",updated:"昨天 22:40",source:"对话"},
  {id:"m3",key:"审批偏好",value:"写文件/联网必须先审批；只读探索可直接跑",updated:"昨天 21:05",source:"审批中心"}],
 skills:[
  {id:"video-understanding",name:"video-understanding",kind:"Skill",source:"github.com/TheSleepyBed/skill-video-understanding",version:"v2.0",hash:"sha256:71aa…09f3",enabled:true,manual_enabled:true,dsh_synced:true,approval:"已批准",perm:"file_read · run_command",risk:"L3",description:"视频理解：抽帧+转写后结构化汇总"},
  {id:"collaboration",name:"collab（协作 MCP）",kind:"MCP",source:"本机内置",version:"v0.1.0",hash:"sha256:3c9d…b812",enabled:true,manual_enabled:true,dsh_synced:true,approval:"已批准",perm:"派发子任务 · 队列",risk:"L3",command:"agent",args:["collab-mcp"]},
  {id:"code-explore",name:"code-explore",kind:"Skill",source:"模型现做 · 任务 sub_8f35",version:"1.0.0",hash:"sha256:9be2c41a00000000000000000000000000000000000000000000000000000000",enabled:false,manual_enabled:false,dsh_synced:false,approval:"待审批",perm:"read_only",risk:"L0",generated:true,description:"定位符号全部调用点（只读）"},
  {id:"searxng-search",name:"searxng-search",kind:"MCP",source:"github.com/searxng/searxng",version:"2026.12.1",hash:"sha256:e540…77d0",enabled:false,manual_enabled:false,dsh_synced:false,approval:"已批准",perm:"联网搜索（本机实例）",risk:"L3",command:"searxng-mcp",args:["--local"]}],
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
 metrics:{rss_mb:29.6,queue_depth:3,pending_approvals:2,uptime:"3h 12m",tokens_today:"182k",avg_latency:"1.9s/步"},
 system:{version:"2.0 Vue",os:"Windows / Linux 同一份代码",lease:"sub_8f31（浏览器核实）",model:"qwen4-35B-A3B-Uncensored",busy:true},
 backups:[
  {id:"20261227-030000-daily",kind:"daily",created_at:new Date(Date.now()-5*3600000).toISOString(),
   files:[{path:"state.db"},{path:"memory"},{path:"skills.json"},{path:"mcp.json"}],total_size:5242880},
  {id:"20261226-221500-manual",kind:"manual",created_at:new Date(Date.now()-29*3600000).toISOString(),
   files:[{path:"state.db"},{path:"memory"}],total_size:4194304}],
 cron:[{id:"cron1",expr:"0 9 * * *",objective:"汇总昨日任务并写晨报",enabled:true}],
 dsh:{state:"running",auto_start:true,pid:4242,version:"0.3.0-rc.5",path:"data/tools/dsh/node_modules/.bin/dsh",restarts:0,max_restarts:5,found:true},
 env:{all_ok:true,checked_at:new Date().toISOString(),install:{running:false},dsh:null,items:[
  {id:"dsh",name:"DeepSeek Harness (dsh)",status:"ok",detail:"运行中（ACP 已初始化）",path:"data/tools/dsh/node_modules/.bin/dsh",version:"0.3.0-rc.5",fixable:false},
  {id:"node",name:"Node.js / npm",status:"ok",detail:"满足 dsh 运行要求",path:"node",version:"v24.22.3",fixable:false},
  {id:"model",name:"模型端点连通",status:"ok",detail:"端点可达，模型在列表中",path:"http://127.0.0.1:18200/v1",version:"qwen4-35B-A3B-Uncensored",fixable:false},
  {id:"browser",name:"极简浏览器（Edge/Chromium）",status:"ok",detail:"已找到",path:"msedge",fixable:false},
  {id:"dirs",name:"数据/工作区目录权限",status:"ok",detail:"data/workspace/logs/tools/knowledge 均可写",fixable:false},
  {id:"dsh_profile",name:"dsh profile 配置",status:"ok",detail:"已生成（provider/串行/协作 MCP）",path:"data/dsh-home/profiles/default/cordis.patch.yml",fixable:false}]},
 settings:{base_url:"http://127.0.0.1:18200/v1",model_name:"qwen4-35B-A3B-Uncensored",api_key_set:false,
  temperature:0.4,max_input_tokens:32768,max_output_tokens:0,request_timeout_ms:0}};

/* Recipe import local validation (demo/offline fallback; the
   backend POST /api/workflows/import-recipe is authoritative).
   Mirrors its contract: version, node types, edges, secret and
   reserved-field (approved etc.) stripping, preview only. */
export function parseRecipeLocal(text){
 let root;try{root=JSON.parse(text)}catch(e){return{err:t('不是合法的配方 JSON：{0}',e.message)}}
 if(root&&!Array.isArray(root.nodes)){const inner=root.recipe||root.workflow;if(inner)root=inner}
 if(!root||!Array.isArray(root.nodes)||!root.nodes.length)
  return{err:t('配方没有 nodes：请确认这是「导出配方」生成的 JSON（需含 nodes 数组）')}
 const warnings=[],stripped=[]
 if(root.version===undefined)warnings.push(t('配方未标注 version，按 v1 导入'))
 else if(+root.version!==1)return{err:t('配方 version={0} 不受支持（本机支持 v1）',root.version)}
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
  if(!NODE_TYPES[n.type])return{err:t('第 {0} 个节点 type={1} 不是已知节点类型，已拒绝导入',i+1,JSON.stringify(n.type))}
  const id=n.id||('n'+(i+1));if(!n.id)warnings.push(t('第 {0} 个节点缺 id，已自动编号 {1}',i+1,id))
  if(ids.has(id))return{err:t('节点 id {0} 重复，已拒绝导入',JSON.stringify(id))};ids.add(id)
  nodes.push({id,type:n.type,name:n.name||n.title||id,x:n.x??40+i*300,y:n.y??160,
   status:'queued',objective:n.objective||n.goal||n.config?.prompt||'',preset:n.preset||'',
   config:n.config||{},outputs:n.outputs||undefined,exposed:n.exposed!==false,meta:'',error_code:n.error_code||n.error?.code||'',error_message:n.error_message||n.error?.message||'',next_hint:n.next_hint||'',
   /* template-style params live in inputs; dropping them ran the
      imported workflow on goal text alone (mirror of recipe.go) */
   ...(n.inputs&&Object.keys(n.inputs).length?{inputs:n.inputs}:{}),
   ...(n.role?{role:n.role}:{}),
   ...(n.timeout_ms?{timeout_ms:n.timeout_ms}:{})})}
 const edges=[],seen=new Set()
 /* Template files carry depends_on instead of edges: derive links. */
 const rawEdges=(root.edges&&root.edges.length)?root.edges:
  root.nodes.flatMap(n=>(n.depends_on||[]).map(d=>({from:d,to:n.id})))
 for(const e of rawEdges){const from=e.from||e.source,to=e.to||e.target
  if(!ids.has(from)||!ids.has(to))return{err:t('连线 {0} → {1} 指向不存在的节点，已拒绝导入',from,to)}
  if(from===to)return{err:t('节点 {0} 不能连自己',from)}
  /* Only condition/classifier handles are routing branches;
     typed ports (text/envelope/...) must not become branch gates
     or the downstream node waits forever for a branch value. */
  const srcType=nodes.find(n=>n.id===from)?.type
  const branch=(srcType==='condition'||srcType==='classifier')
   ?(e.branch||e.source_port||(e.sourceHandle&&e.sourceHandle!=='out'?e.sourceHandle:'')):''
  const key=from+'→'+to+'→'+branch+'→'+(e.kind||'')+'→'+(e.sourceHandle||'')+'→'+(e.targetHandle||'')
  if(seen.has(key)){warnings.push(t('重复连线 {0}→{1} 已忽略',from,to));continue}
  seen.add(key);edges.push({from,to,kind:e.kind||'',
   ...(branch?{branch,source_port:branch}:{}),
   ...(e.sourceHandle?{sourceHandle:e.sourceHandle}:branch?{sourceHandle:branch}:{}),
   ...(e.targetHandle?{targetHandle:e.targetHandle}:{})})}
 /* Param definitions ride along (mirror of recipe.go): dropping
    them left exported-then-reimported templates with literal
    {{param.x}} placeholders and no red-frame missing marks. */
 const params=(Array.isArray(root.params)?root.params:[])
  .filter(p=>p&&typeof p.name==='string'&&p.name.trim())
  .map(p=>({name:p.name,...(p.label?{label:p.label}:{}),
   ...(p.type?{type:p.type}:{}),...(p.required?{required:true}:{}),
   ...(p.description?{description:p.description}:{}),
   ...(p.default!==undefined?{default:strip(p.default,'params.'+p.name+'.default')}:{}),
   ...(Array.isArray(p.enum)?{enum:p.enum.filter(e=>typeof e==='string')}:{})}))
 return{preview:{name:root.name||root.title||t('导入的配方'),version:1,nodes,edges,
  ...(params.length?{params}:{}),
  models:(root.models||[]).filter(m=>typeof m==='string'),
  dependencies:root.dependencies||[],warnings,stripped}}}

/* Template -> canvas, no parameter prompt: defaults are filled in,
   required params without a default become empty and are recorded
   per node as missingParams so the card can show a red frame plus
   small "missing X" text; the user fills them in node params. */
export function templateToCanvas(tpl){
 const params=tpl?.params||[]
 const byName={}
 for(const p of params)byName[p.name]=p
 const missingByNode={}
 const sub=(v,nodeId)=>{
  if(typeof v==='string')return v.replace(/\{\{param\.([\w-]+)\}\}/g,(m,name)=>{
   const p=byName[name]
   if(p&&p.default!==undefined&&p.default!==null)return String(p.default)
   if(!p||p.required){(missingByNode[nodeId]??=[]).push({name,label:p?.label||name})
    return m} /* keep placeholder: one fill in the params panel
    replaces it across every node; run paths reject it until then */
   return ''})
  if(Array.isArray(v))return v.map(x=>sub(x,nodeId))
  if(v&&typeof v==='object'){const o={}
   for(const[k,val]of Object.entries(v))o[k]=sub(val,nodeId);return o}
  return v}
 const nodes=(tpl?.nodes||[]).map(n=>{
  const m=sub(JSON.parse(JSON.stringify(n)),n.id)
  /* template inputs -> config so fields are visible/editable and
     required-empty validation fires; upstream refs stay in inputs */
  m.config=m.config||{}
  for(const[k,v]of Object.entries(m.inputs||{}))
   if(typeof v!=='string'||!v.includes('{{'))
    if(m.config[k]===undefined)m.config[k]=v
  return m})
 const parsed=parseRecipeLocal(JSON.stringify({version:1,
  name:tpl?.name||tpl?.title||tpl?.id||t('模板'),nodes,edges:tpl?.edges||[],params}))
 if(parsed.err)return parsed
 for(const n of parsed.preview.nodes){
  const miss=missingByNode[n.id]
  if(miss?.length)n.missingParams=[...new Map(miss.map(x=>[x.name,x])).values()]}
 parsed.preview.missingParams=parsed.preview.nodes
  .flatMap(n=>(n.missingParams||[]).map(m=>({...m,node:n.id,nodeName:n.name})))
 return parsed}

/* Imported template-as-recipe: preview may carry params definitions
   and/or literal {{param.x}} placeholders. Route through the same
   direct-load path as templates (defaults filled, required params
   red-framed as missingParams) instead of running placeholders.
   Plain recipes pass through unchanged. */
export function previewToCanvas(p){
 if(!p||!Array.isArray(p.nodes))return{preview:p}
 const hasPlaceholder=JSON.stringify(p.nodes).includes('{{param.')
 if(!hasPlaceholder&&!(p.params||[]).length)return{preview:p}
 return templateToCanvas({name:p.name,params:p.params||[],nodes:p.nodes,edges:p.edges||[]})}
