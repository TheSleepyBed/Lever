// Minimal i18n: Chinese is the source language; t(zh) returns the
// English string when lang=en and a translation exists, otherwise
// falls back to the Chinese original (never blank).
import {ref} from 'vue'
const params=new URLSearchParams(location.search)
export const lang=ref(params.get('lang')||localStorage.getItem('pa-lang')||'zh')
export function setLang(l){lang.value=l==='en'?'en':'zh';localStorage.setItem('pa-lang',lang.value);
 document.documentElement.lang=lang.value==='en'?'en':'zh-CN'}
setLang(lang.value)
export const EN={
 '对话中心':'Chat','能力面板':'Capabilities','打开能力面板':'Open capability panel','最小化能力面板':'Minimize capability panel','工作流画布':'Workflow Canvas','任务中心':'Tasks','审批中心':'Approvals',
 '记忆管理':'Memory','知识库/Wiki':'Knowledge / Wiki','诊断':'Diagnostics','设置':'Settings',
 '极简浏览器':'Mini Browser','系统/备份':'System / Backup','浅色模式':'Light','深色模式':'Dark',
 '退出登录':'Log out','演示数据模式':'Demo data','登录':'Log in','首次初始化':'First-time setup',
 '密码':'Password','一次性码':'One-time code','发送':'Send','取消':'Cancel','删除':'Delete',
 '拒绝':'Reject','丢弃':'Discard','标题':'Title','分类':'Category','确认':'Confirm','编辑':'Edit',
 '刷新':'Refresh','打开':'Open','关闭':'Close','添加':'Add','恢复':'Restore','系统':'System',
 '备份':'Backup','定时任务':'Scheduled tasks','事件日志':'Event log','模型 API':'Model API',
 '保存（立即生效）':'Save (applies now)','测试连接':'Test connection','超时 ms':'Timeout ms (0 = none)',
 '清除已存 api_key':'Clear stored api_key','新增记忆':'Add memory','记住':'Remember',
 '候选记忆（确认才写入）':'Memory candidates (confirm to write)','全文搜索':'Full-text search',
 '导入文档':'Import document','来源':'Source','或粘贴文本':'Or paste text','导入并切块':'Import & chunk',
 '候选区（确认才写入 Wiki）':'Candidates (confirm to write to Wiki)','确认写入':'Confirm write',
 '内容':'Content','取消编辑':'Cancel edit','全部分类':'All categories','全部标签':'All tags',
 '常驻内存':'Resident memory','队列深度':'Queue depth','待审批':'Pending approvals',
 '运行时间':'Uptime','今日 token':'Tokens today','平均时延':'Avg latency',
 '下载诊断包（脱敏）':'Download diagnostics (redacted)','环境快照':'Environment snapshot',
 '模型生成':'Model-generated','批准锁定':'Approve & lock','编号元素':'Numbered elements',
 '点击':'Click','动作日志':'Action log','版本':'Version','踢远程会话':'Kick remote sessions',
 '立即快照':'Snapshot now','模板库':'Templates','运行工作流':'Run workflow','预览运行':'Preview run',
 '批准一次':'Approve once','范围':'Scope','预算':'Budget','缩小范围重试':'Narrow scope & retry',
 '暂无任务，去对话中心说个目标。':'No tasks yet — state a goal in Chat.',
 '没有待审批。审批挂起不占模型租约、不堵队列。':'No pending approvals. Paused approvals hold no model lease.',
 '无命中（或尚未搜索）。':'No hits (or not searched yet).','文件（txt / md / pdf）':'File (txt / md / pdf)',
 '暂无候选。对话/任务沉淀出的条目会先到这里，你确认后才进 Wiki。':'No candidates yet. Distilled entries land here for your confirmation.',
 '还没有文档，在上方导入 txt/md/pdf 或粘贴文本。':'No documents yet — import txt/md/pdf or paste text above.',
 '没有符合筛选的 Wiki 条目。':'No Wiki entries match the filter.',
 '保存后立即生效，不用重启。api_key 只写不读，留空=保持原 key。':'Applies immediately, no restart. api_key is write-only; blank keeps the current key.',
 '注册后必须批准并锁定哈希才能启用；更新哈希变化自动待复审。':'New capabilities must be approved and hash-locked; hash changes trigger re-review.',
 '看一眼（截图）':'Screenshot','网格截图（坐标）':'Grid screenshot (coords)',
 '打开页面后这里出现编号元素。':'Numbered elements appear here after opening a page.',
 '远程默认关闭；开 CF Tunnel 前必须先注册 TOTP。':'Remote access is off by default; register TOTP before enabling a CF Tunnel.',
 '每日+每周+修改前自动快照。':'Automatic daily, weekly and pre-change snapshots.',
 '暂无模板（演示模式不拉取）。':'No templates (not fetched in demo mode).',
 '节点图与检查':'Graph & checks','表单运行':'Form run','+ 添加节点':'+ Add node','一键示例':'Example',
 '导出配方':'Export recipe','导入配方':'Import recipe','← 返回上层（保存子图）':'← Back (save subgraph)','节点参数':'Node settings',
 '所需节点均已加载':'All required nodes loaded','一键安装':'Install','跳转搜索':'Search instead',
 '让模型现做':'Let the model build it','尚未配置模型，去设置侧栏填 API。':'Model not configured — fill the API in Settings.',
 '名称':'Name','延时（秒）':'Delay (seconds)','代码':'Code','模板':'Template',
 '图引用的 skill / MCP / preset / 模型与本机清单核对无缺失，运行已解锁。':'All referenced skills / MCP / presets / models are present; run unlocked.',
 '一句话生成工作流 = 选模板 + 填槽 + 人话预览，你确认后才运行。':'One sentence = pick template + fill slots + plain preview; runs only after you confirm.',
 // node types & categories
 'LLM 推理':'LLM','工具直调':'Tool','MCP 工具':'MCP Tool','联网搜索':'Web Search','网页抓取':'Fetch Page',
 '人工审批':'Approval','记忆读写':'Memory','文件产物':'File','定时器':'Timer','循环容器':'Loop',
 '条件循环':'Conditional Loop','知识检索':'Knowledge Search','条件分支':'Condition',
 '问题分类器':'Classifier','代码执行':'Code','模板转换':'Template','变量聚合':'Aggregator',
 '变量赋值':'Assigner','参数提取器':'Extractor','文档提取器':'Doc Extractor','HTTP 请求':'HTTP Request',
 '开始':'Start','结束':'End','派发子 Agent':'Dispatch Sub-Agent','触发':'Trigger','推理':'Reasoning','控制流':'Control',
 '数据处理':'Data','执行':'Execution','存储':'Storage','信封':'Envelope','文本':'Text',
 '文件':'File','审批':'Approval','工具结果':'Tool result',
 // statuses
 '排队中':'Queued','待运行':'Pending','就绪':'Ready','规划中':'Planning','运行中':'Running',
 '草稿':'Draft','已暂停':'Paused','等审批':'Awaiting approval','已完成':'Done','失败':'Failed',
 '已跳过':'Skipped','已取消':'Cancelled','待确认':'Needs review',
 // settings / font / language
 '界面':'Interface','语言':'Language','中文':'中文','字体':'Font','默认字体':'Default',
 'Minecraft 像素风':'Minecraft pixel','字号':'Font size',
 '像素字体为开源 Press Start 2P（OFL），中文回退系统字体。':'Pixel font is open-source Press Start 2P (OFL); Chinese falls back to system fonts.',
 'max_output_tokens（0 = 不限）':'max_output_tokens (0 = unlimited)',
 '演示模式':'Demo','已连接后端':'Connected','模型租约：':'Model lease: ','队列：':'Queue: ',
 '个排队/等审批':' queued/awaiting','待审批：':'Approvals: ','模型：':'Model: ','空闲':'idle','无':'none',
 '环境检测':'Environment','重新检测':'Re-check','环境完整':'Environment complete','有缺失项':'Missing items',
 '下载 dsh 固定版':'Download pinned dsh','不下载，用直连模式':'Skip, use direct mode','一键补全':'Fix automatically',
 '尚未检测，点重新检测。':'Not checked yet — run a check.','状态':'Status','自动拉起':'Auto-start',
 '启动时自动拉起 dsh':'Auto-launch dsh at startup','已重启':'Restarts','日志':'Log','开':'On','关':'Off',
 '未找到 DeepSeek Harness':'DeepSeek Harness not found','下载并安装':'Download & install',
 '检测 dsh / Node / 浏览器 / 模型端点 / 目录权限。能自动补全的一键补全；dsh 缺失会询问是否下载，拒绝则降级直连。':'Checks dsh / Node / browser / model endpoint / directory permissions. Fixable items get one-click repair; missing dsh prompts for download, declining uses direct mode.',
 '子 agent / dispatch 需要 dsh。是否下载固定版 0.3.0-rc.5 并安装到 data/tools/dsh？下载会校验 sha512 哈希。':'Sub-agents / dispatch need dsh. Download pinned 0.3.0-rc.5 into data/tools/dsh? The sha512 hash is verified.',
 '不下载也可以：进入降级直连模式，llm 节点直连模型，子 agent 不可用。之后可在环境检测页再装。':'Or skip: direct mode runs llm nodes against the model; sub-agents stay unavailable. Install later from Environment.',
}

export function t(zh){return lang.value==='en'?(EN[zh]??zh):zh}
