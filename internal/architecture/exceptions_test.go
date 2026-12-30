package architecture_test

// Registered architecture exceptions: the stock of violating
// production edges at the time the architecture test landed
// (migration M1+M2 cleared domain->api and API bare SQL first;
// those rules are non-exceptable). One entry per exact edge —
// no wildcards, a new edge never inherits an old entry. Every
// entry carries the rule it breaks, why it still exists, who
// owns clearing it, and an expiry date: expired or stale
// entries fail the test, and the list is a ratchet
// (exceptionBaseline only ever goes down; clearing an edge
// means deleting its entry and lowering the baseline in the
// same change).
//
// Formal allowances (ADR-0011 leaves, observability recording
// edges, registrystore interface implementations, embedded
// assets) are encoded in architecture_test.go, not listed
// here, per docs/architecture/ARCHITECTURE_RULES.md.

type exception struct {
	From, To string // exact package edge, no wildcards
	Rule     string // rule name from architecture_test.go
	Reason   string // why this edge still exists / migration item
	Owner    string // module responsible for clearing it
	Expires  string // YYYY-MM-DD; past this the test goes red
}

// exceptionBaseline is the ratchet: len(exceptions) must never
// exceed it. Lower it whenever an entry is cleared.
const exceptionBaseline = 32

var exceptions = []exception{
	// API 绕过 Application 直连 domain/非叶 infra（M7/M8 逐域清除；含 M1 新增的 api->task/cron DTO 别名边）
	// Application 直连非叶 infrastructure（M12）
	{From: "lever/internal/app/system", To: "lever/internal/infrastructure/backup", Rule: "app-no-nonleaf-infrastructure",
		Reason: "app/system 直连具体 backup 管理器（原 api 直连边下沉一层），Repository 接口层不存在；M12 评估消费方接口", Owner: "app/system", Expires: "2027-12-31"},
	{From: "lever/internal/app/system", To: "lever/internal/infrastructure/resource", Rule: "app-no-nonleaf-infrastructure",
		Reason: "app/system 直读具体 resource 门决策（原 api 直连边下沉一层），Repository 接口层不存在；M12 评估消费方接口", Owner: "app/system", Expires: "2027-12-31"},
	{From: "lever/internal/app/tasks", To: "lever/internal/infrastructure/storage", Rule: "app-no-nonleaf-infrastructure",
		Reason: "任务 DTO 直读 storage.Task 行结构（原 api 直连边下沉一层；事件/审批行已改消费方接口）；M12 数据所有权评估", Owner: "app/tasks", Expires: "2027-12-31"},
	// Domain -> 非叶 Infrastructure（M12 为主）
	{From: "lever/internal/agent/acp", To: "lever/internal/infrastructure/config", Rule: "domain-no-nonleaf-infrastructure",
		Reason: "domain 直读全局 config 结构，待 compose 注入窄配置", Owner: "agent/acp", Expires: "2027-12-31"},
	{From: "lever/internal/agent/daemon", To: "lever/internal/infrastructure/config", Rule: "domain-no-nonleaf-infrastructure",
		Reason: "domain 直读全局 config 结构，待 compose 注入窄配置", Owner: "agent/daemon", Expires: "2027-12-31"},
	{From: "lever/internal/agent/daemon", To: "lever/internal/infrastructure/storage", Rule: "domain-no-nonleaf-infrastructure",
		Reason: "具体 *storage.DB 与行结构外泄到 domain；M12 数据所有权/Repository 接口评估", Owner: "agent/daemon", Expires: "2027-12-31"},
	{From: "lever/internal/observability/patrol", To: "lever/internal/infrastructure/backup", Rule: "domain-no-nonleaf-infrastructure",
		Reason: "巡逻/看门狗为应用服务性质代码住 domain，自然触 infra，归属迁移待排", Owner: "observability/patrol", Expires: "2027-06-30"},
	{From: "lever/internal/observability/patrol", To: "lever/internal/infrastructure/resource", Rule: "domain-no-nonleaf-infrastructure",
		Reason: "巡逻/看门狗为应用服务性质代码住 domain，自然触 infra，归属迁移待排", Owner: "observability/patrol", Expires: "2027-06-30"},
	{From: "lever/internal/observability/watchdog", To: "lever/internal/infrastructure/resource", Rule: "domain-no-nonleaf-infrastructure",
		Reason: "巡逻/看门狗为应用服务性质代码住 domain，自然触 infra，归属迁移待排", Owner: "observability/watchdog", Expires: "2027-06-30"},
	{From: "lever/internal/task/cron", To: "lever/internal/infrastructure/registrystore", Rule: "domain-no-nonleaf-infrastructure",
		Reason: "cron 注册表借 registrystore 的 JSON 读写，归属迁移待排", Owner: "task/cron", Expires: "2027-06-30"},
	{From: "lever/internal/task/scheduler", To: "lever/internal/infrastructure/storage", Rule: "domain-no-nonleaf-infrastructure",
		Reason: "具体 *storage.DB 与行结构外泄到 domain；M12 数据所有权/Repository 接口评估", Owner: "task/scheduler", Expires: "2027-12-31"},
	{From: "lever/internal/task/task", To: "lever/internal/infrastructure/storage", Rule: "domain-no-nonleaf-infrastructure",
		Reason: "具体 *storage.DB 与行结构外泄到 domain；M12 数据所有权/Repository 接口评估", Owner: "task/task", Expires: "2027-12-31"},
	{From: "lever/internal/workflow/handlers/nodekit", To: "lever/internal/infrastructure/storage", Rule: "domain-no-nonleaf-infrastructure",
		Reason: "具体 *storage.DB 与行结构外泄到 domain；M12 数据所有权/Repository 接口评估", Owner: "workflow/handlers/nodekit", Expires: "2027-12-31"},
	// 跨业务模块摸内部实现（handlers/daemon 为主，M14）
	{From: "lever/internal/agent/daemon", To: "lever/internal/model/lease", Rule: "no-cross-module-internals",
		Reason: "daemon 兼任装配根（开 storage/组装 task 服务）；装配职责移回 compose 后清除（M8/M14）", Owner: "agent/daemon", Expires: "2027-09-30"},
	{From: "lever/internal/agent/daemon", To: "lever/internal/task/scheduler", Rule: "no-cross-module-internals",
		Reason: "daemon 兼任装配根（开 storage/组装 task 服务）；装配职责移回 compose 后清除（M8/M14）", Owner: "agent/daemon", Expires: "2027-09-30"},
	{From: "lever/internal/agent/daemon", To: "lever/internal/task/task", Rule: "no-cross-module-internals",
		Reason: "daemon 兼任装配根（开 storage/组装 task 服务）；装配职责移回 compose 后清除（M8/M14）", Owner: "agent/daemon", Expires: "2027-09-30"},
	{From: "lever/internal/agent/daemon", To: "lever/internal/tools/browser", Rule: "no-cross-module-internals",
		Reason: "daemon 兼任装配根（开 storage/组装 task 服务）；装配职责移回 compose 后清除（M8/M14）", Owner: "agent/daemon", Expires: "2027-09-30"},
	{From: "lever/internal/task/cron", To: "lever/internal/observability/watchdog", Rule: "no-cross-module-internals",
		Reason: "cron 借 watchdog 调度器/workflow 模板类型，待接口收窄", Owner: "task/cron", Expires: "2027-06-30"},
	{From: "lever/internal/task/scheduler", To: "lever/internal/agent/runtime", Rule: "no-cross-module-internals",
		Reason: "经 runtime.Runtime 接口触达 dsh，接口定义在 agent 侧，待消费方接口收窄", Owner: "task/scheduler", Expires: "2027-06-30"},
	{From: "lever/internal/task/task", To: "lever/internal/model/lease", Rule: "no-cross-module-internals",
		Reason: "模型租约归属 task/model 两处，待所有权收口", Owner: "task/task", Expires: "2027-06-30"},
	{From: "lever/internal/tools/adapter", To: "lever/internal/policy/policy", Rule: "no-cross-module-internals",
		Reason: "跨模块直调具体实现，待改持消费方接口", Owner: "tools/adapter", Expires: "2027-06-30"},
	{From: "lever/internal/tools/capabilities", To: "lever/internal/agent/runtime", Rule: "no-cross-module-internals",
		Reason: "经 runtime.Runtime 接口触达 dsh，接口定义在 agent 侧，待消费方接口收窄", Owner: "tools/capabilities", Expires: "2027-06-30"},
	{From: "lever/internal/workflow/handlers/nodekit", To: "lever/internal/knowledge/memory", Rule: "no-cross-module-internals",
		Reason: "M14 拆分后类别包只依赖 nodekit，跨模块边收敛到 nodekit 单一接缝（facade.go）；后续以消费方接口逐条消除", Owner: "workflow/handlers/nodekit", Expires: "2027-09-30"},
	{From: "lever/internal/workflow/handlers/nodekit", To: "lever/internal/knowledge/retrieval", Rule: "no-cross-module-internals",
		Reason: "M14 拆分后类别包只依赖 nodekit，跨模块边收敛到 nodekit 单一接缝（facade.go）；后续以消费方接口逐条消除", Owner: "workflow/handlers/nodekit", Expires: "2027-09-30"},
	{From: "lever/internal/workflow/handlers/nodekit", To: "lever/internal/knowledge/wiki", Rule: "no-cross-module-internals",
		Reason: "M14 拆分后类别包只依赖 nodekit，跨模块边收敛到 nodekit 单一接缝（facade.go）；后续以消费方接口逐条消除", Owner: "workflow/handlers/nodekit", Expires: "2027-09-30"},
	{From: "lever/internal/workflow/handlers/nodekit", To: "lever/internal/model/gateway", Rule: "no-cross-module-internals",
		Reason: "M14 拆分后类别包只依赖 nodekit，跨模块边收敛到 nodekit 单一接缝（facade.go）；后续以消费方接口逐条消除", Owner: "workflow/handlers/nodekit", Expires: "2027-09-30"},
	{From: "lever/internal/workflow/handlers/nodekit", To: "lever/internal/model/provider", Rule: "no-cross-module-internals",
		Reason: "M14 拆分后类别包只依赖 nodekit，跨模块边收敛到 nodekit 单一接缝（facade.go）；后续以消费方接口逐条消除", Owner: "workflow/handlers/nodekit", Expires: "2027-09-30"},
	{From: "lever/internal/workflow/handlers/nodekit", To: "lever/internal/observability/watchdog", Rule: "no-cross-module-internals",
		Reason: "M14 拆分后类别包只依赖 nodekit，跨模块边收敛到 nodekit 单一接缝（facade.go）；后续以消费方接口逐条消除", Owner: "workflow/handlers/nodekit", Expires: "2027-09-30"},
	{From: "lever/internal/workflow/handlers/nodekit", To: "lever/internal/policy/approval", Rule: "no-cross-module-internals",
		Reason: "M14 拆分后类别包只依赖 nodekit，跨模块边收敛到 nodekit 单一接缝（facade.go）；后续以消费方接口逐条消除", Owner: "workflow/handlers/nodekit", Expires: "2027-09-30"},
	{From: "lever/internal/workflow/handlers/nodekit", To: "lever/internal/policy/policy", Rule: "no-cross-module-internals",
		Reason: "M14 拆分后类别包只依赖 nodekit，跨模块边收敛到 nodekit 单一接缝（facade.go）；后续以消费方接口逐条消除", Owner: "workflow/handlers/nodekit", Expires: "2027-09-30"},
	{From: "lever/internal/workflow/handlers/nodekit", To: "lever/internal/task/task", Rule: "no-cross-module-internals",
		Reason: "M14 拆分后类别包只依赖 nodekit，跨模块边收敛到 nodekit 单一接缝（facade.go）；后续以消费方接口逐条消除", Owner: "workflow/handlers/nodekit", Expires: "2027-09-30"},
	{From: "lever/internal/workflow/handlers/nodekit", To: "lever/internal/tools/adapter", Rule: "no-cross-module-internals",
		Reason: "M14 拆分后类别包只依赖 nodekit，跨模块边收敛到 nodekit 单一接缝（facade.go）；后续以消费方接口逐条消除", Owner: "workflow/handlers/nodekit", Expires: "2027-09-30"},
}
