> **历史文档（2026-12-27 并行开发期契约快照）**：节点类型/API/路径等
> 已与现状脱节，仅保留备查，**不要当现状引用**。现状以 `HANDOVER.md`、
> `README.zh-CN.md`、`API.md` 为准。

# P0 模块契约（并行开发，勿改他人包）
module lever, go 1.23. 依赖仅: modernc.org/sqlite, golang.org/x/crypto, golang.org/x/sys.
Go: ~/workspace/tools/go/bin/go ; GOPATH/GOCACHE 放 ~/workspace/Lever/.gocache 等本地目录, GOFLAGS=-mod=mod, GOPROXY 默认.
## internal/obs
type Logger interface{ Info/Warn/Error(event string, kv ...any) } // JSONL落盘+stderr, kv成对
func NewLogger(path string, maxBytes int64, keep int) (*FileLogger,error) // 轮转
type Metrics struct{...}; func NewMetrics() *Metrics
  Inc(name string, labels map[string]string); Observe(name string, v float64, labels map[string]string)
  Snapshot() map[string]any // 含 process_rss_bytes(读/proc或runtime), uptime_s, counters, histograms(count,sum,avg,p90近似桶)
type Event struct{Type string; WorkflowID,NodeID string; At time.Time; Data map[string]any}
type Bus struct{...}; func NewBus() *Bus; Publish(Event); Subscribe() <-chan Event (缓冲64, 慢订阅丢弃计数)
## internal/config
type Config struct{ Model{Provider,BaseURL,Name string; RequestTimeoutMs,MaxInputTokens,MaxOutputTokens int}
 UI{Mode,Listen,CFOrigin string}; Search{Mode,VPSURL string; TimeoutMs,Retries,MaxResults int}
 Limits{DaemonRSSHardMB,NormalTaskHardMB,MaxLLMJobs,MaxBrowserInstances,MaxToolProcesses int}
 Security{DefaultDeny,AllowLAN,AllowRemote bool}; DataDir,WorkspaceDir string }
func Load(path string) (*Config,error) // 手写极简TOML子集解析(section/key=string|int|bool), 缺文件返回Default()
func Default() *Config // ui.mode=local listen=127.0.0.1:8787 search.mode=off
func (c *Config) Validate() error // cf模式P0只预留: mode=cf返回明确错误"cf mode reserved for P1"除非AllowRemote且CFOrigin非空仍报错预留
## internal/state
type NodeType string; const NodeLLM,NodeTool,NodeApproval,NodeMemory,NodeSearch,NodeFetch,NodeBrowser,NodeMCP (后四P1预留)
type NodeStatus string; pending/ready/running/awaiting_approval/succeeded/failed/skipped/cancelled/unknown
type WorkflowStatus string; draft/awaiting_approval/ready/running/paused/failed/completed/cancelled
type SideEffect string; read_only/write/external/destructive
type Node struct{ID string; Type NodeType; Preset string; Inputs,Config map[string]any; Permissions []string; SuccessCriteria []string; TimeoutMs int; SideEffect SideEffect; DependsOn []string}
type Envelope struct{Status string `json:"status"`; Summary string; Artifacts []string; Data map[string]any; Error *ErrInfo; NextHint string}
type ErrInfo struct{Code,Message string}
type Workflow struct{ID,Title string; Status WorkflowStatus; Nodes []Node; CreatedAt,UpdatedAt time.Time}
type NodeRun struct{RunID,WorkflowID,NodeID string; Attempt int; Status NodeStatus; StartedAt,FinishedAt *time.Time; InputHash string; Output *Envelope; ErrorCode,SideEffectState string}
状态机: func ValidNodeTransition(from,to NodeStatus) bool; ValidWorkflowTransition(...)
  running->unknown, unknown->failed/cancelled/ready(人工核对后) ; succeeded/failed/cancelled终态
type Store struct; func Open(path string, log obs.Logger) (*Store,error) // WAL,busy_timeout=5000,page_cache=-2000,synchronous=NORMAL, 单写者mutex
  CreateWorkflow(w *Workflow) error; GetWorkflow(id) (*Workflow,error); ListWorkflows(limit int) ([]*Workflow,error)
  SetWorkflowStatus(id string, s WorkflowStatus) error // 校验转移
  StartNodeRun(r *NodeRun) error; FinishNodeRun(runID string, s NodeStatus, out *Envelope, errCode string) error
  NodeRuns(workflowID string) ([]*NodeRun,error); RecoverRunning() (int,error) // running->unknown, 返回数
  AppendEvent(workflowID,nodeID,kind,detail string) error; Events(workflowID string, limit int) ([]map[string]any,error)
  Close() error
func AcquireInstanceLock(dir string) (release func(), err error) // 文件锁 flock(Linux)/LockFileEx替代: 用O_CREATE|O_EXCL+pid文件, 已存在且进程存活则报错
## internal/policy
type Level int; L0..L4
type Decision struct{Allow,NeedApproval bool; Level Level; Reason string}
func Decide(n state.Node) Decision // read_only工具=L0/L1自动; write=L2审批; external=L3审批; destructive=L4默认禁止(NeedApproval且Reason含L4, Allow=false除非config? P0一律禁止执行)
func Capabilities() []map[string]any // capability短清单: file_list,file_read,llm,approval,memory + P1预留标注
func ValidateNode(n state.Node) error // type/preset枚举: llm preset∈{fast,accurate,long}; tool preset∈{file_list,file_read}; approval/memory preset任意空; search/fetch/browser/mcp返回"reserved for P1"错误
func ParseEnvelope(raw string) (*state.Envelope, error) // 程序侧容错: 提取首个JSON块, 枚举近似匹配(status), 补缺失可选字段, summary截断200字(rune)
## internal/provider
type Client struct; func New(baseURL, model string, timeout time.Duration, log obs.Logger, m *obs.Metrics) *Client
func (c *Client) Chat(ctx context.Context, system, user string, maxOut int) (string, error) // OpenAI兼容 /chat/completions, 计时指标, ctx取消
func (c *Client) Probe(ctx) map[string]any // GET /models 探活, 返回{reachable, models, constrained_decoding:"unknown", kv_cleanup:"unknown"}
## internal/tools
type Runner struct; func NewRunner(workspace string, log obs.Logger, m *obs.Metrics) *Runner
func (r *Runner) Run(ctx context.Context, preset string, inputs map[string]any) (*state.Envelope, error)
  file_list{path} file_read{path,max_bytes} 只读, 路径规范化防穿越(真实路径必须在workspace内), 输出截断
func RunLimited(ctx context.Context, name string, args []string, dir string, timeout time.Duration) (stdout string, err error)
  Linux进程组整树kill; Windows Job Object(build tag, x/sys/windows, 挂起创建入Job恢复, 整树回收); 输出上限256KB
## internal/scheduler
type Executor interface{ Execute(ctx context.Context, wf *state.Workflow, n state.Node, upstream map[string]*state.Envelope) (*state.Envelope,error) }
type Scheduler struct; func New(store *state.Store, exec Executor, log obs.Logger, m *obs.Metrics, bus *obs.Bus) *Scheduler
  Submit(wf *state.Workflow) error // 校验节点+落盘+入队
  Run(ctx context.Context) // 串行循环: 取ready工作流, 按依赖执行节点, approval节点挂起本工作流跳过其他, 心跳超时=节点TimeoutMs
  Approve(workflowID,nodeID string, ok bool) error; PendingApprovals() []map[string]any
  QueueDepth() int
准入控制: 派单前查 obs 内存指标, 超硬上限暂停派单并记事件(阈值参数传入)
## internal/api
type Server struct; func New(cfg *config.Config, store *state.Store, sched *scheduler.Scheduler, log obs.Logger, m *obs.Metrics, bus *obs.Bus, dataDir string) *Server
  Handler() http.Handler // 路由: GET / (UI), POST /api/login, POST /api/logout, GET /api/me, GET/POST /api/workflows, GET /api/workflows/{id}, POST /api/approve, GET /api/metrics, GET /healthz(免鉴权仅ok), GET /api/diagnostics(鉴权, zip诊断包)
  鉴权: argon2id m=16MiB t=3 p=2 串行校验(mutex), 密码哈希存 dataDir/auth.json(0600), 未设密码: 仅允许本机初始化 POST /api/setup(需一次性码文件 dataDir/setup-code.txt 内容), 其余API 403 setup_required
  会话cookie HttpOnly SameSite=Strict, 12h, 内存map可撤销; Host/Origin白名单 localhost/127.0.0.1(+cfg.CFOrigin); 登录渐进退避限流
  UI: go:embed 静态单页 MD3风: 登录页/任务列表时间线/审批卡片/资源仪表, 中文
## cmd/agent
main: flags -config -data -workspace -set-password(控制台设密码后退出) ; 单实例锁; RecoverRunning; 组装各模块; Executor实现(llm->provider, tool->tools, approval->挂起, memory->读写workspace/memory.md候选); GOMEMLIMIT默认128MiB(debug.SetMemoryLimit); 优雅关停
